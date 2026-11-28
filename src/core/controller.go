package notifier

// =============================================================================
// ESSENTIAL PROCESS:
// Provides unified management, status reporting, and transactional alerting
// configuration updates for notif-server. Decouples external control planes
// (REST, gRPC, Tele-Remote) from the internal Notifier engine.
// Failure Policy: Rollback + ERROR on invalid provider mutations so existing
// working providers are never destroyed by bad configuration updates.
//
// DATA FLOW:
// 1. REST/gRPC/Tele-Remote calls Controller management methods.
// 2. Controller executes atomic read-modify-validate-commit transitions under
//    Notifier's write lock.
// 3. Active sender states and worker pools are hot-swapped only when validation
//    and credential decryption succeed.
//
// KEY PARAMETERS:
// - Notifier: Pointer to the core Notifier engine.
// - NotifierInfo: Public struct describing active sender tag, type, and health.
// =============================================================================

import (
	"errors"
	"fmt"
	"strings"
	"time"

	toolbox_version "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/version"
	unilog_utils "github.com/Bastien-Antigravity/universal-logger/src/utils"
)

// -----------------------------------------------------------------------------

// ServerVersion defines the fallback release version resolved from VERSION.txt.
// At runtime, Controller and Notifier prefer appConfig.GetVersion().
var ServerVersion = toolbox_version.Get()

// -----------------------------------------------------------------------------
// Models & Interfaces
// -----------------------------------------------------------------------------

// NotifierInfo provides a summary of an active notifier including real-time health metrics.
type NotifierInfo struct {
	Name                string
	Type                string
	Healthy             bool
	State               string
	QueueDepth          int
	DeliveredCount      uint64
	FailedCount         uint64
	DroppedCount        uint64
	ConsecutiveFailures int64
	LastSuccess         time.Time
	LastError           string
}

// NotifController defines the unified interface for notification management.
type NotifController interface {
	ListNotifiers() []NotifierInfo
	SendTestNotification(level, title, message string) error
	SendTestNotificationToTag(tag, level, title, message string) error
	ReloadConfig() error
	GetStatus() (map[string]string, error)

	// Alerting Configuration
	GetAlertingConfig() map[string]map[string]string
	SetAlertingConfig(platform, key, value string) error
	AddProvider(tag, platType string) error
	RemoveProvider(tag string) error
	GetSupportedTypes() []string
}

// Controller implements the NotifController interface.
type Controller struct {
	notifier *Notifier
}

// -----------------------------------------------------------------------------

// NewController creates a new Controller instance.
func NewController(n *Notifier) *Controller {
	if n != nil && n.appConfig != nil {
		if v := n.appConfig.GetVersion(); v != "" {
			ServerVersion = v
		}
	}
	return &Controller{notifier: n}
}

// -----------------------------------------------------------------------------

// ListNotifiers returns the list of configured notifiers with live health telemetry.
func (c *Controller) ListNotifiers() []NotifierInfo {
	notifiers := c.notifier.GetActiveNotifiers()
	res := make([]NotifierInfo, 0, len(notifiers))
	for _, n := range notifiers {
		res = append(res, NotifierInfo{
			Name:                n.Name,
			Type:                n.Type,
			Healthy:             n.Healthy,
			State:               n.State,
			QueueDepth:          n.QueueDepth,
			DeliveredCount:      n.DeliveredCount,
			FailedCount:         n.FailedCount,
			DroppedCount:        n.DroppedCount,
			ConsecutiveFailures: n.ConsecutiveFailures,
			LastSuccess:         n.LastSuccess,
			LastError:           n.LastError,
		})
	}
	return res
}

// -----------------------------------------------------------------------------

// SendTestNotification triggers a test notification through the engine and logger.
func (c *Controller) SendTestNotification(level, title, message string) error {
	lvl := unilog_utils.GetLogLevel(level)
	finalMsg := message
	if title != "" {
		finalMsg = fmt.Sprintf("[%s] %s", title, message)
	}

	// Populate target tags with all active notifiers to guarantee delivery of test messages
	activeNotifs := c.notifier.GetActiveNotifiers()
	tags := make([]string, 0, len(activeNotifs))
	for _, an := range activeNotifs {
		tags = append(tags, an.Name)
	}

	msg := &unilog_utils.NotifMessage{
		Level:   lvl.String(),
		Message: finalMsg,
		Tags:    tags,
	}

	if err := c.notifier.Notify(msg); err != nil {
		c.notifier.Logger.Error("NotifChan buffer full! Dropped test notification message: %s", finalMsg)
		return err
	}
	return nil
}

// -----------------------------------------------------------------------------

// SendTestNotificationToTag triggers a test notification exclusively targeting a single active provider tag.
func (c *Controller) SendTestNotificationToTag(tag, level, title, message string) error {
	targetTag := strings.TrimSpace(tag)
	if targetTag == "" {
		return c.SendTestNotification(level, title, message)
	}

	found := false
	for _, an := range c.notifier.GetActiveNotifiers() {
		if an.Name == targetTag {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("provider '%s' is not active or not configured", targetTag)
	}

	lvl := unilog_utils.GetLogLevel(level)
	finalMsg := message
	if title != "" {
		finalMsg = fmt.Sprintf("[%s] %s", title, message)
	}

	// Leave Level empty so implicit level routing does not broadcast to unrelated providers
	msg := &unilog_utils.NotifMessage{
		Level:   "",
		Message: fmt.Sprintf("[%s] %s", lvl.String(), finalMsg),
		Tags:    []string{targetTag},
	}

	if err := c.notifier.Notify(msg); err != nil {
		c.notifier.Logger.Error("NotifChan buffer full! Dropped targeted test notification for '%s'", targetTag)
		return err
	}
	return nil
}

// -----------------------------------------------------------------------------

// ReloadConfig triggers a manual reload of the configuration.
func (c *Controller) ReloadConfig() error {
	return c.notifier.appConfig.Reload()
}

// -----------------------------------------------------------------------------

// GetStatus returns server health and real-time delivery/backpressure telemetry.
func (c *Controller) GetStatus() (map[string]string, error) {
	details := make(map[string]string)
	notifiers := c.notifier.GetActiveNotifiers()

	var healthyCount, degradedCount int
	var totalDelivered, totalFailed, totalDropped uint64
	droppedIngestion := c.notifier.GetDroppedIngestionCount()

	for _, n := range notifiers {
		if n.Healthy {
			healthyCount++
		} else {
			degradedCount++
		}
		totalDelivered += n.DeliveredCount
		totalFailed += n.FailedCount
		totalDropped += n.DroppedCount

		details[fmt.Sprintf("provider_%s_state", n.Name)] = n.State
		details[fmt.Sprintf("provider_%s_queue_depth", n.Name)] = fmt.Sprintf("%d", n.QueueDepth)
		if n.DroppedCount > 0 {
			details[fmt.Sprintf("provider_%s_dropped", n.Name)] = fmt.Sprintf("%d", n.DroppedCount)
		}
		if n.LastError != "" {
			details[fmt.Sprintf("provider_%s_last_error", n.Name)] = n.LastError
		}
	}

	details["active_notifiers"] = fmt.Sprintf("%d", len(notifiers))
	details["healthy_notifiers"] = fmt.Sprintf("%d", healthyCount)
	details["degraded_notifiers"] = fmt.Sprintf("%d", degradedCount)
	details["ingestion_queue_depth"] = fmt.Sprintf("%d", c.notifier.GetIngestionQueueDepth())
	details["dropped_ingestion"] = fmt.Sprintf("%d", droppedIngestion)
	details["total_delivered"] = fmt.Sprintf("%d", totalDelivered)
	details["total_failed"] = fmt.Sprintf("%d", totalFailed)
	details["total_dropped"] = fmt.Sprintf("%d", totalDropped+droppedIngestion)
	return details, nil
}

// -----------------------------------------------------------------------------

// GetAlertingConfig returns a deep copy of the current internal configuration of notification providers.
func (c *Controller) GetAlertingConfig() map[string]map[string]string {
	c.notifier.mu.RLock()
	defer c.notifier.mu.RUnlock()
	return cloneConfig(c.notifier.currentConf)
}

// -----------------------------------------------------------------------------

// updateConfigAtomic serializes read-modify-validate-commit operations under notifier.mu
// so concurrent SetAlertingConfig, AddProvider, and RemoveProvider calls never overwrite one another.
func (c *Controller) updateConfigAtomic(mutate func(conf map[string]map[string]string) error) error {
	c.notifier.mu.Lock()
	var onUpdate func()
	defer func() {
		c.notifier.mu.Unlock()
		if onUpdate != nil {
			go onUpdate()
		}
	}()

	if c.notifier.isStopping {
		return errors.New("notifier is shutting down")
	}

	newConf := cloneConfig(c.notifier.currentConf)
	if err := mutate(newConf); err != nil {
		return err
	}

	if err := c.notifier.applyReloadLocked(newConf, true); err != nil {
		return err
	}
	onUpdate = c.notifier.OnUpdate
	return nil
}

// -----------------------------------------------------------------------------

// SetAlertingConfig updates a specific setting for a notification provider atomically.
func (c *Controller) SetAlertingConfig(tag, key, value string) error {
	tag = strings.TrimSpace(tag)
	key = strings.TrimSpace(key)
	if tag == "" || key == "" {
		return errors.New("provider tag and setting key cannot be empty")
	}

	return c.updateConfigAtomic(func(newConf map[string]map[string]string) error {
		if _, ok := newConf[tag]; !ok {
			newConf[tag] = make(map[string]string)
		}
		newConf[tag][key] = value
		return nil
	})
}

// -----------------------------------------------------------------------------

// AddProvider initializes a new provider section with default template atomically.
func (c *Controller) AddProvider(tag, platType string) error {
	tag = strings.TrimSpace(tag)
	pType := strings.ToUpper(strings.TrimSpace(platType))
	if tag == "" {
		return errors.New("provider tag cannot be empty")
	}
	if !supportedPlatformTypes[pType] {
		return fmt.Errorf("unsupported provider type '%s'", platType)
	}

	return c.updateConfigAtomic(func(newConf map[string]map[string]string) error {
		if _, ok := newConf[tag]; ok {
			return fmt.Errorf("provider with tag '%s' already exists", tag)
		}

		template := map[string]string{
			"TYPE":     pType,
			"LOGLEVEL": "INFO",
			"TAG":      tag,
		}

		switch pType {
		case "TELEGRAM":
			template["TOKEN"] = ""
			template["CHATID"] = ""
			template["URL"] = "https://api.telegram.org"
		case "DISCORD":
			template["URL"] = ""
		case "MATRIX":
			template["URL"] = ""
		case "GMAIL":
			template["FROM"] = ""
			template["TO"] = ""
			template["PASSWD"] = ""
			template["SMTP_HOST"] = "smtp.gmail.com"
			template["SMTP_PORT"] = "587"
			template["ATTACHMENT_DIR"] = ""
		}

		newConf[tag] = template
		return nil
	})
}

// -----------------------------------------------------------------------------

// RemoveProvider deletes a provider section atomically.
func (c *Controller) RemoveProvider(tag string) error {
	tag = strings.TrimSpace(tag)
	return c.updateConfigAtomic(func(newConf map[string]map[string]string) error {
		if _, ok := newConf[tag]; !ok {
			return fmt.Errorf("provider with tag '%s' not found", tag)
		}
		delete(newConf, tag)
		return nil
	})
}

// -----------------------------------------------------------------------------

// GetSupportedTypes returns the list of available drivers.
func (c *Controller) GetSupportedTypes() []string {
	return []string{"TELEGRAM", "DISCORD", "MATRIX", "GMAIL"}
}

// -----------------------------------------------------------------------------
// Helper Functions
// -----------------------------------------------------------------------------

func cloneSectionMap(kv map[string]string) map[string]string {
	if kv == nil {
		return make(map[string]string)
	}
	sectionClone := make(map[string]string, len(kv))
	for k, v := range kv {
		sectionClone[k] = v
	}
	return sectionClone
}

func cloneConfig(original map[string]map[string]string) map[string]map[string]string {
	if original == nil {
		return make(map[string]map[string]string)
	}
	clone := make(map[string]map[string]string, len(original))
	for section, kv := range original {
		clone[section] = cloneSectionMap(kv)
	}
	return clone
}
