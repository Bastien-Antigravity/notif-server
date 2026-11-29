package notifier

// =============================================================================
// ESSENTIAL PROCESS:
// Manages the core notification dispatch logic, isolated sequential per-provider
// worker queues, staged hot-reload validation, and asynchronous delivery.
// Failure Policy: Retry-Backoff (3 attempts with 8s HTTP timeout within 30s budget),
// tracked Drop-Newest + WARNING on queue saturation, and sequential fallback to
// DefaultTag on auxiliary provider failure.
//
// DATA FLOW:
// 1. Ingestion layers (TCP/gRPC/controller) push messages to NotifChan.
// 2. Router resolves target platforms using explicit tags, implicit log-level mapping,
//    or DefaultTag fallback.
// 3. Messages are dispatched into platform-specific buffered worker queues.
// 4. Dedicated sequential workers deliver messages to external sinks and record wiretap
//    and health telemetry.
//
// KEY PARAMETERS:
// - NotifChan: Primary ingestion channel for structured notification messages.
// - senderQueues: Map of provider tags to their sequential worker channels.
// - levelToTags: Mapping of canonical log levels to target provider tags.
// =============================================================================

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Bastien-Antigravity/notif-server/src/interfaces"
	"github.com/Bastien-Antigravity/notif-server/src/notifiers"
	proto_msg "github.com/Bastien-Antigravity/notif-server/src/schemas/protobuf"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	toolbox_wiretap "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/wiretap"
	log_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
	"github.com/Bastien-Antigravity/universal-logger/src/utils"
)

// -----------------------------------------------------------------------------

var supportedPlatformTypes = map[string]bool{
	"TELEGRAM": true,
	"DISCORD":  true,
	"MATRIX":   true,
	"GMAIL":    true,
}

// -----------------------------------------------------------------------------

// senderMetrics tracks delivery health and backpressure telemetry for a single provider.
type senderMetrics struct {
	mu                  sync.RWMutex
	delivered           uint64
	failed              uint64
	dropped             uint64
	consecutiveFailures int64
	lastSuccess         time.Time
	lastError           string
}

func (m *senderMetrics) recordSuccess() {
	m.mu.Lock()
	m.delivered++
	m.consecutiveFailures = 0
	m.lastSuccess = time.Now()
	m.lastError = ""
	m.mu.Unlock()
}

func (m *senderMetrics) recordFailure(err error) {
	m.mu.Lock()
	m.failed++
	m.consecutiveFailures++
	if err != nil {
		m.lastError = err.Error()
	}
	m.mu.Unlock()
}

func (m *senderMetrics) recordDrop() {
	m.mu.Lock()
	m.dropped++
	m.mu.Unlock()
}

func (m *senderMetrics) snapshot() (delivered, failed, dropped uint64, consecFail int64, lastSuccess time.Time, lastErr string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.delivered, m.failed, m.dropped, m.consecutiveFailures, m.lastSuccess, m.lastError
}

// -----------------------------------------------------------------------------

// Notifier is the concrete implementation of the notification service.
type Notifier struct {
	proto_msg.UnimplementedNotifServiceServer
	Name                 string
	appConfig            *toolbox_config.AppConfig
	Logger               log_interfaces.Logger
	TagToSenderMap       map[string]interfaces.NotifSender
	DefaultSender        interfaces.NotifSender
	DefaultTag           string
	NotifChan            chan *utils.NotifMessage
	senderQueues         map[string]chan *utils.NotifMessage
	senderMetrics        map[string]*senderMetrics
	workerDone           map[string]chan struct{}
	currentConf          map[string]map[string]string
	defaultBootstrapConf map[string]string
	levelToTags          map[string][]string
	mu                   sync.RWMutex
	shutdown             chan struct{}
	stopOnce             sync.Once
	isStopping           bool
	droppedIngestion     atomic.Uint64
	dispatchTimeout      time.Duration
	processWg            sync.WaitGroup
	workersWg            sync.WaitGroup
	OnUpdate             func()
}

// -----------------------------------------------------------------------------

// NewNotifier creates a new instance of the notification service.
func NewNotifier(appConfig *toolbox_config.AppConfig, logger log_interfaces.Logger, parentName string) *Notifier {
	curNotifier := &Notifier{
		Name:            parentName,
		appConfig:       appConfig,
		Logger:          logger,
		NotifChan:       make(chan *utils.NotifMessage, 100),
		TagToSenderMap:  make(map[string]interfaces.NotifSender),
		senderQueues:    make(map[string]chan *utils.NotifMessage),
		senderMetrics:   make(map[string]*senderMetrics),
		workerDone:      make(map[string]chan struct{}),
		currentConf:     make(map[string]map[string]string),
		levelToTags:     make(map[string][]string),
		shutdown:        make(chan struct{}),
		dispatchTimeout: 30 * time.Second,
	}

	curNotifier.Logger.AddMetadata("component", "notifier")

	// 1. Initial Load from LiveConfig if present (filtering strictly to alerting provider sections)
	if appConfig != nil && appConfig.Config != nil {
		if liveConf := appConfig.Config.LiveConfig.Load(); liveConf != nil {
			curNotifier.ReloadFromLiveConfig(*liveConf)
		}
	}

	// 2. Initialize default providers from static capabilities (e.g. standalone execution)
	curNotifier.InitDefaultProviders()

	// 3. Register for Live Updates
	if appConfig != nil && appConfig.Config != nil {
		appConfig.Config.OnLiveConfUpdate(func(newConf map[string]map[string]string) {
			curNotifier.Logger.Info("Live configuration update received. Reloading senders...")
			curNotifier.ReloadFromLiveConfig(newConf)
			curNotifier.InitDefaultProviders()
		})
	}

	curNotifier.processWg.Add(1)
	go curNotifier.processMessage()

	return curNotifier
}

// -----------------------------------------------------------------------------

// SetOnUpdate safely registers a callback invoked whenever alerting configuration reloads.
func (notifier *Notifier) SetOnUpdate(cb func()) {
	notifier.mu.Lock()
	notifier.OnUpdate = cb
	notifier.mu.Unlock()
}

// -----------------------------------------------------------------------------

// GetVersion returns the canonical service version from AppConfig (VERSION.txt SSoT).
func (notifier *Notifier) GetVersion() string {
	if notifier != nil && notifier.appConfig != nil {
		return notifier.appConfig.GetVersion()
	}
	return ServerVersion
}

// -----------------------------------------------------------------------------

// InitDefaultProviders initializes baseline providers (like telegram) from static capabilities
// if no dynamic providers have been registered for them.
func (notifier *Notifier) InitDefaultProviders() {
	notifier.mu.Lock()
	defer notifier.mu.Unlock()

	if notifier.isStopping || notifier.appConfig == nil {
		return
	}

	if _, exists := notifier.TagToSenderMap["telegram"]; exists {
		return
	}

	var token, chatID, url string
	var notifCap struct {
		Token  string `json:"token"`
		ChatID string `json:"chat_id"`
		ChatId string `json:"chatid"`
		URL    string `json:"url"`
	}
	if err := notifier.appConfig.GetCapability("notif_server", &notifCap); err == nil {
		token = notifCap.Token
		if notifCap.ChatID != "" {
			chatID = notifCap.ChatID
		} else {
			chatID = notifCap.ChatId
		}
		url = notifCap.URL
	}

	if token == "" || chatID == "" {
		notifier.Logger.Debug("No static Telegram credentials (token/chat_id) in capabilities.notif_server; skipping default provider bootstrap")
		return
	}

	if url == "" {
		url = "https://api.telegram.org"
	}
	conf := map[string]string{
		"TYPE":     "TELEGRAM",
		"TAG":      "telegram",
		"TOKEN":    token,
		"CHATID":   chatID,
		"URL":      url,
		"LOGLEVEL": "CRITICAL,ERROR,WARNING",
	}
	notifier.startSenderLocked("TELEGRAM", "telegram", conf, nil)

	// Designate Telegram as the authoritative main default provider and universal fallback
	if tele, ok := notifier.TagToSenderMap["telegram"]; ok {
		notifier.DefaultSender = tele
		notifier.DefaultTag = "telegram"
		notifier.defaultBootstrapConf = cloneSectionMap(conf)
		if _, exists := notifier.currentConf["telegram"]; !exists {
			notifier.currentConf["telegram"] = cloneSectionMap(conf)
		}
		for _, lvl := range []string{"CRITICAL", "ERROR", "WARNING"} {
			notifier.addLevelTagLocked(lvl, "telegram")
		}
		notifier.Logger.Info("Default main Telegram notification provider mounted from static capabilities (routing: CRITICAL,ERROR,WARNING)")
	}
}

// -----------------------------------------------------------------------------

func (notifier *Notifier) addLevelTagLocked(level, tag string) {
	for _, existing := range notifier.levelToTags[level] {
		if existing == tag {
			return
		}
	}
	notifier.levelToTags[level] = append(notifier.levelToTags[level], tag)
}

// -----------------------------------------------------------------------------

// Reload compares the new configuration with the current state and hot-swaps
// senders that have changed or were added/removed.
func (notifier *Notifier) Reload(newConf map[string]map[string]string) {
	_ = notifier.ReloadWithError(newConf, false)
}

// -----------------------------------------------------------------------------

// ReloadFromLiveConfig ingests a full ecosystem LiveConfig broadcast from distributed-config,
// extracting ONLY valid alerting provider sections (TELEGRAM, DISCORD, MATRIX, GMAIL) while
// preserving runtime-added providers and never polluting currentConf with unrelated service sections.
func (notifier *Notifier) ReloadFromLiveConfig(liveConf map[string]map[string]string) {
	notifier.mu.Lock()
	var onUpdate func()
	defer func() {
		notifier.mu.Unlock()
		if onUpdate != nil {
			go onUpdate()
		}
	}()

	if notifier.isStopping {
		return
	}

	// Start with existing alerting providers so runtime-added providers are not wiped by unrelated config-server pushes
	merged := cloneConfig(notifier.currentConf)
	for sectionName, sectionConf := range liveConf {
		if _, ok := resolvePlatformType(sectionName, sectionConf); ok {
			merged[sectionName] = cloneSectionMap(sectionConf)
		}
	}

	if err := notifier.applyReloadLocked(merged, false); err == nil {
		onUpdate = notifier.OnUpdate
	}
}

// -----------------------------------------------------------------------------

// ReloadWithError performs staged validation and construction of changed senders
// before replacing existing working providers. When strict is true (control-plane
// updates), validation or decryption failures abort the reload and return an error
// while keeping all previously running senders intact.
func (notifier *Notifier) ReloadWithError(newConf map[string]map[string]string, strict bool) error {
	notifier.mu.Lock()
	var onUpdate func()
	defer func() {
		notifier.mu.Unlock()
		if onUpdate != nil {
			go onUpdate()
		}
	}()

	if notifier.isStopping {
		return errors.New("notifier is shutting down")
	}

	err := notifier.applyReloadLocked(newConf, strict)
	if err == nil {
		onUpdate = notifier.OnUpdate
	}
	return err
}

// -----------------------------------------------------------------------------

type stagedProvider struct {
	platType string
	changed  bool
	existed  bool
	sender   interfaces.NotifSender
}

func resolvePlatformType(sectionName string, sectionConf map[string]string) (string, bool) {
	platType, ok := sectionConf["TYPE"]
	if !ok || strings.TrimSpace(platType) == "" {
		platType, ok = sectionConf["type"]
	}
	if !ok || strings.TrimSpace(platType) == "" {
		upperName := strings.ToUpper(strings.TrimSpace(sectionName))
		if supportedPlatformTypes[upperName] {
			return upperName, true
		}
		return "", false
	}
	platType = strings.ToUpper(strings.TrimSpace(platType))
	return platType, supportedPlatformTypes[platType]
}

func (notifier *Notifier) validateSectionLocked(platType, tag string, conf map[string]string) error {
	if !supportedPlatformTypes[platType] {
		return fmt.Errorf("unsupported notification platform %q for provider %q", platType, tag)
	}
	var decrypt func(string) (string, error)
	if notifier.appConfig != nil {
		decrypt = notifier.appConfig.DecryptSecret
	}

	checkURL := func(raw string) error {
		val := strings.TrimSpace(raw)
		if val == "" {
			return nil
		}
		if decrypt != nil {
			dec, err := decrypt(val)
			if err != nil {
				return fmt.Errorf("failed to decrypt URL for %s (%s): %w", platType, tag, err)
			}
			val = strings.TrimSpace(dec)
		}
		if !strings.HasPrefix(val, "http://") && !strings.HasPrefix(val, "https://") {
			return fmt.Errorf("%s provider %q configuration invalid: 'URL' must start with 'http://' or 'https://'", platType, tag)
		}
		return nil
	}

	switch platType {
	case "TELEGRAM", "DISCORD", "MATRIX":
		for k, v := range conf {
			if strings.EqualFold(k, "URL") {
				if err := checkURL(v); err != nil {
					return err
				}
			}
		}
	case "GMAIL":
		for k, v := range conf {
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				continue
			}
			switch strings.ToUpper(k) {
			case "FROM", "NOTIF_GMAIL_FROM", "GMAIL_FROM":
				if !strings.Contains(trimmed, "@") {
					return fmt.Errorf("GMAIL provider %q configuration invalid: 'FROM' must be a valid email address", tag)
				}
			case "SMTP_PORT", "PORT", "NOTIF_GMAIL_SMTP_PORT":
				p, err := strconv.Atoi(trimmed)
				if err != nil || p <= 0 || p > 65535 {
					return fmt.Errorf("GMAIL provider %q configuration invalid: 'SMTP_PORT' must be between 1 and 65535", tag)
				}
			}
		}
	}
	return nil
}

func (notifier *Notifier) buildSenderLocked(platform, tag string, conf map[string]string) (interfaces.NotifSender, error) {
	var decrypt func(string) (string, error)
	if notifier.appConfig != nil {
		decrypt = notifier.appConfig.DecryptSecret
	}

	switch platform {
	case "TELEGRAM":
		s, err := notifiers.NewTelegramSender(conf, tag, notifier.Logger, decrypt)
		if s != nil {
			return s, err
		}
		return nil, err
	case "DISCORD":
		s, err := notifiers.NewDiscordSender(conf, tag, notifier.Logger, decrypt)
		if s != nil {
			return s, err
		}
		return nil, err
	case "MATRIX":
		s, err := notifiers.NewMatrixSender(conf, tag, notifier.Logger, decrypt)
		if s != nil {
			return s, err
		}
		return nil, err
	case "GMAIL":
		s, err := notifiers.NewGmailSender(conf, tag, notifier.Logger, decrypt)
		if s != nil {
			return s, err
		}
		return nil, err
	default:
		return nil, fmt.Errorf("unsupported notification platform %q for provider %q", platform, tag)
	}
}

func (notifier *Notifier) applyReloadLocked(newConf map[string]map[string]string, strict bool) error {
	staged := make(map[string]stagedProvider, len(newConf))
	activeTags := make(map[string]bool, len(newConf))

	// Stage 1: Validate & construct any new/changed senders BEFORE stopping active workers
	for sectionName, sectionConf := range newConf {
		platType, ok := resolvePlatformType(sectionName, sectionConf)
		if !ok {
			if strict {
				return fmt.Errorf("unsupported or missing provider TYPE for section %q", sectionName)
			}
			continue
		}

		activeTags[sectionName] = true
		oldConf, existed := notifier.currentConf[sectionName]
		_, wasActive := notifier.TagToSenderMap[sectionName]
		changed := !existed || !reflect.DeepEqual(sectionConf, oldConf)

		if !changed {
			staged[sectionName] = stagedProvider{
				platType: platType,
				changed:  false,
				existed:  existed,
				sender:   notifier.TagToSenderMap[sectionName],
			}
			continue
		}

		if err := notifier.validateSectionLocked(platType, sectionName, sectionConf); err != nil {
			notifier.Logger.Error("Validation failed for %s (%s): %v", platType, sectionName, err)
			if strict || wasActive {
				return err
			}
			// Keep previous active sender if any when non-strict live reload supplies bad update
			if wasActive {
				staged[sectionName] = stagedProvider{
					platType: platType,
					changed:  false,
					existed:  existed,
					sender:   notifier.TagToSenderMap[sectionName],
				}
			}
			continue
		}

		sender, err := notifier.buildSenderLocked(platType, sectionName, sectionConf)
		if err != nil {
			notifier.Logger.Error("Failed to initialize %s (%s): %v", platType, sectionName, err)
			if strict || wasActive {
				return err
			}
			continue
		}

		// If an already-active provider was reconfigured in strict mode and became nil (incomplete),
		// reject the mutation so the working sender is not destroyed.
		if strict && wasActive && isNilSender(sender) {
			return fmt.Errorf("reconfiguration of active provider %q (%s) produced an incomplete sender", sectionName, platType)
		}

		staged[sectionName] = stagedProvider{
			platType: platType,
			changed:  true,
			existed:  existed,
			sender:   sender,
		}
	}

	// Stage 2: Commit staged changes — stop replaced/removed workers and start new ones
	newLevelToTags := make(map[string][]string)

	for sectionName, sp := range staged {
		sectionConf := newConf[sectionName]
		if sp.changed {
			var prevDone chan struct{}
			if sp.existed {
				notifier.Logger.Info("Updating configuration for notifier: %s", sectionName)
				prevDone = notifier.stopSenderLocked(sectionName)
			} else {
				notifier.Logger.Info("Initializing new notifier: %s (Type: %s)", sectionName, sp.platType)
			}
			if !isNilSender(sp.sender) {
				notifier.mountSenderLocked(sectionName, sp.sender, prevDone)
			}
		}

		// Only register level routing for sections with an active mounted sender
		if _, isMounted := notifier.TagToSenderMap[sectionName]; isMounted {
			if logLevels, ok := sectionConf["LOGLEVEL"]; ok {
				for _, level := range strings.Split(logLevels, ",") {
					level = strings.TrimSpace(strings.ToUpper(level))
					if level != "" {
						newLevelToTags[level] = append(newLevelToTags[level], sectionName)
					}
				}
			}
		}
	}

	// Stop Notifiers that were in currentConf but removed from newConf
	for existingTag := range notifier.currentConf {
		if !activeTags[existingTag] {
			// If this was a non-strict live reload from config-server and default telegram
			// was mounted from static capabilities, preserve it below in Stage 3.
			if !strict && existingTag == "telegram" && notifier.defaultBootstrapConf != nil {
				continue
			}
			notifier.Logger.Info("Removing notifier: %s", existingTag)
			notifier.stopSenderLocked(existingTag)
		}
	}

	// Only persist valid alerting provider sections in currentConf — never store unrelated
	// microservice sections (e.g. common, local, config_server, timescale_db) from LiveConfig.
	nextConf := make(map[string]map[string]string, len(activeTags))
	for sectionName := range activeTags {
		secCopy := cloneSectionMap(newConf[sectionName])
		if sp, ok := staged[sectionName]; ok && secCopy["TYPE"] == "" && secCopy["type"] == "" {
			secCopy["TYPE"] = sp.platType
		}
		nextConf[sectionName] = secCopy
	}

	// Stage 3: Preserve default telegram provider if it's active and not overridden in newConf
	if _, hasTelegram := activeTags["telegram"]; !hasTelegram && !strict {
		if tele, isDefaultMounted := notifier.TagToSenderMap["telegram"]; isDefaultMounted {
			if notifier.DefaultSender == nil {
				notifier.DefaultSender = tele
				notifier.DefaultTag = "telegram"
			}
			if notifier.defaultBootstrapConf != nil {
				nextConf["telegram"] = cloneSectionMap(notifier.defaultBootstrapConf)
			}
			for _, lvl := range []string{"CRITICAL", "ERROR", "WARNING"} {
				newLevelToTags[lvl] = append(newLevelToTags[lvl], "telegram")
			}
		}
	}

	notifier.currentConf = nextConf
	notifier.levelToTags = newLevelToTags
	notifier.Logger.Info("Notifier routing map updated: %v", notifier.levelToTags)
	return nil
}

// -----------------------------------------------------------------------------

// NotifierStatus contains health and telemetry info about an active provider.
type NotifierStatus struct {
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

// -----------------------------------------------------------------------------

// GetActiveNotifiers returns dynamic health and telemetry about all active notification senders.
func (notifier *Notifier) GetActiveNotifiers() []NotifierStatus {
	notifier.mu.RLock()
	defer notifier.mu.RUnlock()

	result := make([]NotifierStatus, 0, len(notifier.TagToSenderMap))
	for tag, sender := range notifier.TagToSenderMap {
		status := NotifierStatus{
			Name:  tag,
			Type:  reflect.TypeOf(sender).String(),
			State: "Initialized",
		}

		queueDepth := 0
		queueCap := 0
		if q, ok := notifier.senderQueues[tag]; ok {
			queueDepth = len(q)
			queueCap = cap(q)
		}
		status.QueueDepth = queueDepth

		if m, ok := notifier.senderMetrics[tag]; ok {
			delivered, failed, dropped, consecFail, lastSuccess, lastErr := m.snapshot()
			status.DeliveredCount = delivered
			status.FailedCount = failed
			status.DroppedCount = dropped
			status.ConsecutiveFailures = consecFail
			status.LastSuccess = lastSuccess
			status.LastError = lastErr
		}

		switch {
		case notifier.isStopping:
			status.State = "Stopped"
			status.Healthy = false
		case status.ConsecutiveFailures >= 3:
			status.State = "Unavailable"
			status.Healthy = false
		case status.ConsecutiveFailures > 0 || (queueCap > 0 && queueDepth*100/queueCap >= 80):
			status.State = "Degraded"
			status.Healthy = false
		case status.DeliveredCount > 0:
			status.State = "Operational"
			status.Healthy = true
		default:
			status.State = "Initialized"
			status.Healthy = true
		}

		result = append(result, status)
	}
	return result
}

// -----------------------------------------------------------------------------

// GetDroppedIngestionCount returns the total number of notifications dropped because NotifChan was full.
func (notifier *Notifier) GetDroppedIngestionCount() uint64 {
	return notifier.droppedIngestion.Load()
}

// -----------------------------------------------------------------------------

// GetIngestionQueueDepth returns the current number of pending notifications in NotifChan.
func (notifier *Notifier) GetIngestionQueueDepth() int {
	return len(notifier.NotifChan)
}

// -----------------------------------------------------------------------------

func (notifier *Notifier) stopSenderLocked(tag string) chan struct{} {
	var prevDone chan struct{}
	if done, ok := notifier.workerDone[tag]; ok {
		prevDone = done
		delete(notifier.workerDone, tag)
	}
	if queue, ok := notifier.senderQueues[tag]; ok {
		close(queue)
		delete(notifier.senderQueues, tag)
	}
	delete(notifier.senderMetrics, tag)
	delete(notifier.TagToSenderMap, tag)

	if notifier.DefaultTag == tag {
		notifier.DefaultSender = nil
		notifier.DefaultTag = ""
	}

	for lvl, tags := range notifier.levelToTags {
		var filtered []string
		for _, t := range tags {
			if t != tag {
				filtered = append(filtered, t)
			}
		}
		notifier.levelToTags[lvl] = filtered
	}
	return prevDone
}

// -----------------------------------------------------------------------------

func isNilSender(sender interfaces.NotifSender) bool {
	if sender == nil {
		return true
	}
	val := reflect.ValueOf(sender)
	return val.Kind() == reflect.Ptr && val.IsNil()
}

// -----------------------------------------------------------------------------

func (notifier *Notifier) mountSenderLocked(tag string, sender interfaces.NotifSender, prevDone chan struct{}) {
	if isNilSender(sender) {
		return
	}
	if prevDone == nil {
		if _, exists := notifier.senderQueues[tag]; exists {
			prevDone = notifier.stopSenderLocked(tag)
		}
	}

	notifier.TagToSenderMap[tag] = sender

	// Designate as default main provider if it is telegram or if no default provider is set yet
	if tag == "telegram" || notifier.DefaultSender == nil {
		notifier.DefaultSender = sender
		notifier.DefaultTag = tag
	}

	// Single worker per sender ensures sequential message ordering and avoids rate-limit violations
	notifier.startSenderWorkerLocked(tag, sender, prevDone)
}

// -----------------------------------------------------------------------------

func (notifier *Notifier) startSenderLocked(platform, tag string, conf map[string]string, prevDone chan struct{}) {
	sender, err := notifier.buildSenderLocked(platform, tag, conf)
	if err != nil {
		notifier.Logger.Error("Failed to initialize %s (%s): %v", platform, tag, err)
		return
	}
	if isNilSender(sender) {
		return
	}
	notifier.mountSenderLocked(tag, sender, prevDone)
}

// -----------------------------------------------------------------------------

func (notifier *Notifier) startSenderWorkerLocked(tag string, sender interfaces.NotifSender, prevDone chan struct{}) {
	if isNilSender(sender) {
		return
	}
	if tag == "" {
		tag = sender.GetTag()
	}
	queue := make(chan *utils.NotifMessage, 100)
	notifier.senderQueues[tag] = queue

	metrics := &senderMetrics{}
	notifier.senderMetrics[tag] = metrics

	currentDone := make(chan struct{})
	notifier.workerDone[tag] = currentDone

	notifier.workersWg.Add(1)
	go func() {
		defer notifier.workersWg.Done()
		defer close(currentDone)

		// Wait for any prior worker for this tag to finish draining before starting
		if prevDone != nil {
			<-prevDone
		}

		notifier.startSenderWorker(tag, sender, queue, metrics)
	}()
}

// -----------------------------------------------------------------------------

// Notify sends a structured notification message.
func (notifier *Notifier) Notify(msg *utils.NotifMessage) error {
	notifier.mu.RLock()
	defer notifier.mu.RUnlock()

	if notifier.isStopping {
		return errors.New("notifier is shutting down; rejecting new notifications")
	}

	select {
	case notifier.NotifChan <- msg:
		return nil
	default:
		notifier.droppedIngestion.Add(1)
		return context.DeadlineExceeded
	}
}

// -----------------------------------------------------------------------------

// SendRaw deserializes a binary Cap'n Proto notification frame and queues it.
func (notifier *Notifier) SendRaw(data []byte) error {
	msg, err := DeserializeNotifMsg(data)
	if err != nil {
		notifier.Logger.Error("SendRaw: error deserializing message: %v", err)
		return err
	}
	return notifier.Notify(msg)
}

// -----------------------------------------------------------------------------

// SendNotification implements proto_msg.NotifServiceServer (gRPC).
func (notifier *Notifier) SendNotification(ctx context.Context, req *proto_msg.NotifRequest) (*proto_msg.NotifResponse, error) {
	notifier.mu.RLock()
	defer notifier.mu.RUnlock()

	if notifier.isStopping {
		return &proto_msg.NotifResponse{Success: false}, errors.New("notifier is shutting down; rejecting new notifications")
	}

	msg := &utils.NotifMessage{
		Message:    req.Message,
		Tags:       req.Tags,
		Attachment: req.Attachment,
		Level:      req.Level,
	}

	if toolbox_wiretap.IsEnabled() {
		toolbox_wiretap.RecordEvent(
			"grpc-peer",
			"notif_server",
			"GRPC",
			"Protobuf/NotifService",
			"SendNotification",
			"rpc",
			"inbound",
			req.Level,
			len(req.Message),
			0,
			false,
			false,
		)
	}

	select {
	case notifier.NotifChan <- msg:
		return &proto_msg.NotifResponse{Success: true}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
		notifier.droppedIngestion.Add(1)
		return &proto_msg.NotifResponse{Success: false}, nil
	}
}

// -----------------------------------------------------------------------------

// LoadNotifSender is a wrapper around Reload for backward compatibility.
func (notifier *Notifier) LoadNotifSender(notifiersConf map[string]map[string]string) map[string][]string {
	notifier.Reload(notifiersConf)
	return nil
}

// -----------------------------------------------------------------------------

// Stop shuts down the notifier, drains all queues, and awaits worker termination cleanly.
// It is fully idempotent and safe to call multiple times.
func (notifier *Notifier) Stop() {
	notifier.stopOnce.Do(func() {
		notifier.mu.Lock()
		notifier.isStopping = true
		notifier.mu.Unlock()

		// 1. Signal processMessage to finish draining NotifChan into sender queues and exit
		close(notifier.shutdown)
		notifier.processWg.Wait()

		// 2. Close each sender queue so workers drain their pending notifications
		notifier.mu.Lock()
		for tag := range notifier.senderQueues {
			notifier.stopSenderLocked(tag)
		}
		notifier.mu.Unlock()

		// 3. Wait for all sender workers to deliver and exit
		notifier.workersWg.Wait()
	})
}

// -----------------------------------------------------------------------------

// RegisterSender registers a custom or programmatic notification sender with its dedicated worker.
func (notifier *Notifier) RegisterSender(sender interfaces.NotifSender) {
	if isNilSender(sender) {
		notifier.Logger.Error("RegisterSender called with nil sender")
		return
	}

	notifier.mu.Lock()
	defer notifier.mu.Unlock()

	if notifier.isStopping {
		return
	}

	tag := sender.GetTag()
	var prevDone chan struct{}
	if _, exists := notifier.senderQueues[tag]; exists {
		notifier.Logger.Info("Sender '%s' already registered. Gracefully replacing previous worker...", tag)
		prevDone = notifier.stopSenderLocked(tag)
	}

	notifier.TagToSenderMap[tag] = sender

	// Designate as default main provider if it is telegram or if no default provider is set yet
	if tag == "telegram" || notifier.DefaultSender == nil {
		notifier.DefaultSender = sender
		notifier.DefaultTag = tag
	}

	// Automatically map the sender's default log level to levelToTags
	if lvl := sender.GetLogLevel(); lvl != "" {
		for _, l := range strings.Split(lvl, ",") {
			l = strings.TrimSpace(strings.ToUpper(l))
			if l != "" {
				notifier.addLevelTagLocked(l, tag)
			}
		}
	}

	notifier.startSenderWorkerLocked(tag, sender, prevDone)
}

// -----------------------------------------------------------------------------

func (notifier *Notifier) startSenderWorker(tag string, sender interfaces.NotifSender, queue chan *utils.NotifMessage, metrics *senderMetrics) {
	if isNilSender(sender) {
		return
	}
	if tag == "" {
		tag = sender.GetTag()
	}
	notifier.mu.RLock()
	timeout := notifier.dispatchTimeout
	notifier.mu.RUnlock()
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	for msg := range queue {
		isFallbackMsg := msg.Level == "FALLBACK"
		attemptTimeout := timeout
		sourceName := notifier.Name
		if isFallbackMsg {
			// Fresh 20s fallback budget so an expired primary context never starves fallback delivery
			attemptTimeout = 20 * time.Second
			sourceName = "fallback"
		}

		ctx, cancel := context.WithTimeout(context.Background(), attemptTimeout)
		err := sender.SendMessage(ctx, msg.Message, msg.Attachment, sourceName)
		cancel()

		if err != nil {
			if metrics != nil {
				metrics.recordFailure(err)
			}
			if isFallbackMsg {
				notifier.Logger.Error("[%s] Fallback alert delivery failed: %v", tag, err)
				continue
			}
			notifier.Logger.Error("[%s] Dispatch failed: %v", tag, err)
			notifier.enqueueFallbackAlert(tag, msg, err)
		} else {
			if metrics != nil {
				metrics.recordSuccess()
			}
			if toolbox_wiretap.IsEnabled() {
				toolbox_wiretap.RecordEvent(
					"notif_server",
					tag,
					"HTTP",
					"ProviderDispatch",
					"SendMessage",
					"external",
					"outbound",
					msg.Level,
					len(msg.Message),
					0,
					false,
					true,
				)
			}
		}
	}
}

// -----------------------------------------------------------------------------

// enqueueFallbackAlert routes a failed auxiliary provider alert through the default provider's
// sequential worker queue so single-worker ordering and rate limits are strictly preserved.
func (notifier *Notifier) enqueueFallbackAlert(failedTag string, origMsg *utils.NotifMessage, cause error) {
	notifier.mu.RLock()
	defaultSender := notifier.DefaultSender
	defaultTag := notifier.DefaultTag
	defaultQueue := notifier.senderQueues[defaultTag]
	defaultMetrics := notifier.senderMetrics[defaultTag]
	stopping := notifier.isStopping
	notifier.mu.RUnlock()

	if defaultSender == nil || failedTag == defaultTag || origMsg.Level == "FALLBACK" {
		return
	}

	fallbackText := fmt.Sprintf("⚠️ [Notification Fallback] Provider '%s' failed to deliver alert: %v\nOriginal message: %s", failedTag, cause, origMsg.Message)
	fbMsg := &utils.NotifMessage{
		Message:    fallbackText,
		Attachment: origMsg.Attachment,
		Level:      "FALLBACK",
		Tags:       []string{defaultTag},
	}

	// Route through defaultTag's sequential worker queue when available
	if defaultQueue != nil && !stopping {
		select {
		case defaultQueue <- fbMsg:
			notifier.Logger.Info("Queued fallback alert to %s for failed provider '%s'", defaultTag, failedTag)
			return
		default:
			if defaultMetrics != nil {
				defaultMetrics.recordDrop()
			}
			notifier.Logger.Warning("[%s] Default fallback queue (%s) full! Dropping fallback alert.", failedTag, defaultTag)
			return
		}
	}

	// If shutting down and defaultQueue is already closed, dispatch with a fresh 20s context
	fbCtx, fbCancel := context.WithTimeout(context.Background(), 20*time.Second)
	fbErr := defaultSender.SendMessage(fbCtx, fallbackText, origMsg.Attachment, "fallback")
	fbCancel()
	if fbErr != nil {
		if defaultMetrics != nil {
			defaultMetrics.recordFailure(fbErr)
		}
		notifier.Logger.Error("[%s] Fallback alert delivery to %s failed: %v", failedTag, defaultTag, fbErr)
	} else {
		if defaultMetrics != nil {
			defaultMetrics.recordSuccess()
		}
		notifier.Logger.Info("Dispatched fallback alert to %s for failed provider '%s'", defaultTag, failedTag)
	}
}

// -----------------------------------------------------------------------------

func (notifier *Notifier) processMessage() {
	defer notifier.processWg.Done()
	for {
		select {
		case recvNotifMessage := <-notifier.NotifChan:
			if recvNotifMessage != nil {
				notifier.dispatchMessage(recvNotifMessage, false)
			}
		case <-notifier.shutdown:
			// Drain remaining messages in NotifChan into per-platform queues before exiting
			for {
				select {
				case recvNotifMessage := <-notifier.NotifChan:
					if recvNotifMessage != nil {
						notifier.dispatchMessage(recvNotifMessage, true)
					}
				default:
					return
				}
			}
		}
	}
}

// -----------------------------------------------------------------------------

func addUniqueTag(tags []string, candidate string) []string {
	for _, existing := range tags {
		if existing == candidate {
			return tags
		}
	}
	return append(tags, candidate)
}

func hasBracketTagPrefix(msg, tag string) bool {
	n := len(tag)
	return len(msg) >= n+2 && msg[0] == '[' && msg[n+1] == ']' && msg[1:1+n] == tag
}

func (notifier *Notifier) dispatchMessage(recvNotifMessage *utils.NotifMessage, draining bool) {
	// Recursion prevention: Never process internal drop/failure logs as alerts [NS-1]
	if strings.Contains(recvNotifMessage.Message, "Notification dropped:") || strings.Contains(recvNotifMessage.Message, "No worker queue found") {
		return
	}

	msgToSend := recvNotifMessage

	notifier.mu.RLock()
	defer notifier.mu.RUnlock()

	debugEnabled := notifier.Logger != nil && notifier.Logger.GetLevel() == log_interfaces.LevelDebug

	// Stack-allocated small slice avoids heap map allocation on every routed notification
	var tagBuf [8]string
	targetTags := tagBuf[:0]

	// 1. Explicit tags (only include tags that have active senders)
	for _, tag := range msgToSend.Tags {
		if _, ok := notifier.TagToSenderMap[tag]; ok {
			targetTags = addUniqueTag(targetTags, tag)
		}
	}

	// 2. Implicit tags from Level (only include tags that have active senders)
	if msgToSend.Level != "" {
		tags, ok := notifier.levelToTags[msgToSend.Level]
		if !ok {
			tags, ok = notifier.levelToTags[strings.ToUpper(msgToSend.Level)]
		}
		if ok {
			if debugEnabled {
				notifier.Logger.Debug("Level-based implicit routing: %s -> %v", msgToSend.Level, tags)
			}
			for _, tag := range tags {
				if _, ok := notifier.TagToSenderMap[tag]; ok {
					targetTags = addUniqueTag(targetTags, tag)
				}
			}
		}
	}

	// 3. Default routing (FEAT-001 Scenario 3):
	// If no routing tags matched (e.g. untagged alert, unmapped level, or unmapped tags),
	// route solely to the default main provider and visually mark the fallback directly in the message.
	if len(targetTags) == 0 {
		if notifier.DefaultTag != "" {
			notifier.Logger.Info("No specific provider match for message (level: '%s', tags: %v); routing to default provider '%s'", msgToSend.Level, msgToSend.Tags, notifier.DefaultTag)
			targetTags = append(targetTags, notifier.DefaultTag)

			reason := "Untagged Alert"
			if len(msgToSend.Tags) > 0 {
				reason = fmt.Sprintf("Unmapped Tags: %v", msgToSend.Tags)
			} else if msgToSend.Level != "" {
				reason = fmt.Sprintf("Unmapped Level: %s", msgToSend.Level)
			}
			if !strings.HasPrefix(msgToSend.Message, "⚠️ [Default Fallback") {
				msgCopy := *msgToSend
				msgCopy.Message = fmt.Sprintf("⚠️ [Default Fallback - %s]\n%s", reason, msgCopy.Message)
				msgToSend = &msgCopy
			}
		} else {
			notifier.Logger.Warning("Notification dropped: no active default sender configured to receive alert: %s", msgToSend.Message)
		}
	}

	// Loop prevention: Never route a provider's own dispatch failure log back to that provider
	filteredTags := targetTags[:0]
	for _, tag := range targetTags {
		if !hasBracketTagPrefix(msgToSend.Message, tag) {
			filteredTags = append(filteredTags, tag)
		}
	}
	targetTags = filteredTags

	if debugEnabled {
		notifier.Logger.Debug("Processing message with final tags: %s", strings.Join(targetTags, ","))
	}

	// 4. Dispatch to per-platform worker queues
	for _, tag := range targetTags {
		if queue, ok := notifier.senderQueues[tag]; ok {
			if draining {
				// During controlled shutdown drain, allow up to 2s for worker to free a slot before shedding
				select {
				case queue <- msgToSend:
				case <-time.After(2 * time.Second):
					if m, ok := notifier.senderMetrics[tag]; ok {
						m.recordDrop()
					}
					notifier.Logger.Warning("[%s] Worker queue saturated during shutdown drain! Dropping notification.", tag)
				}
			} else {
				select {
				case queue <- msgToSend:
				default:
					if m, ok := notifier.senderMetrics[tag]; ok {
						m.recordDrop()
					}
					notifier.Logger.Warning("[%s] Worker queue full! Dropping notification to prevent OOM.", tag)
				}
			}
		} else {
			notifier.Logger.Warning("No worker queue found for tag: %s", tag)
		}
	}
}

// -----------------------------------------------------------------------------

// GetDefaultSender returns the primary/default notification sender.
func (notifier *Notifier) GetDefaultSender() interfaces.NotifSender {
	notifier.mu.RLock()
	defer notifier.mu.RUnlock()
	return notifier.DefaultSender
}

// -----------------------------------------------------------------------------

// GetDefaultTag returns the tag of the primary/default notification sender.
func (notifier *Notifier) GetDefaultTag() string {
	notifier.mu.RLock()
	defer notifier.mu.RUnlock()
	return notifier.DefaultTag
}
