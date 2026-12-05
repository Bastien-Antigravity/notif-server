package core

// =============================================================================
// ESSENTIAL PROCESS:
// Manages provider registration, staged hot-reload validation, default Telegram
// capability mounting, and safe worker replacement for notif-server.
// Failure Policy: Rollback + ERROR on strict validation failures so previously
// active senders are never disrupted by malformed live updates.
//
// DATA FLOW:
// 1. LiveConfig / static capabilities / RegisterSender supply provider configs.
// 2. Stage 1 validates URLs/ports/emails and constructs candidate NotifSenders.
// 3. Stage 2 stops replaced/removed workers and mounts validated senders atomically.
//
// KEY PARAMETERS:
// - supportedPlatformTypes: TELEGRAM, DISCORD, MATRIX, GMAIL.
// - levelToTags: Level-to-tag routing map rebuilt atomically on each reload.
// =============================================================================

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/Bastien-Antigravity/notif-server/src/interfaces"
	"github.com/Bastien-Antigravity/notif-server/src/notifiers"
)

type stagedProvider struct {
	PlatType string
	Changed  bool
	Existed  bool
	Sender   interfaces.NotifSender
}

// -----------------------------------------------------------------------------

var supportedPlatformTypes = map[string]bool{
	"TELEGRAM": true,
	"DISCORD":  true,
	"MATRIX":   true,
	"GMAIL":    true,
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

// LoadNotifSender is a wrapper around Reload for backward compatibility.
func (notifier *Notifier) LoadNotifSender(notifiersConf map[string]map[string]string) map[string][]string {
	notifier.Reload(notifiersConf)
	return nil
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

	if tag == "telegram" || notifier.DefaultSender == nil {
		notifier.DefaultSender = sender
		notifier.DefaultTag = tag
	}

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

// -----------------------------------------------------------------------------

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

// -----------------------------------------------------------------------------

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

// -----------------------------------------------------------------------------

func (notifier *Notifier) applyReloadLocked(newConf map[string]map[string]string, strict bool) error {
	staged := make(map[string]stagedProvider, len(newConf))
	activeTags := make(map[string]bool, len(newConf))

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
				PlatType: platType,
				Changed:  false,
				Existed:  existed,
				Sender:   notifier.TagToSenderMap[sectionName],
			}
			continue
		}

		if err := notifier.validateSectionLocked(platType, sectionName, sectionConf); err != nil {
			notifier.Logger.Error("Validation failed for %s (%s): %v", platType, sectionName, err)
			if strict || wasActive {
				return err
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

		if strict && wasActive && isNilSender(sender) {
			return fmt.Errorf("reconfiguration of active provider %q (%s) produced an incomplete sender", sectionName, platType)
		}

		staged[sectionName] = stagedProvider{
			PlatType: platType,
			Changed:  true,
			Existed:  existed,
			Sender:   sender,
		}
	}

	newLevelToTags := make(map[string][]string)

	for sectionName, sp := range staged {
		sectionConf := newConf[sectionName]
		if sp.Changed {
			var prevDone chan struct{}
			if sp.Existed {
				notifier.Logger.Info("Updating configuration for notifier: %s", sectionName)
				prevDone = notifier.stopSenderLocked(sectionName)
			} else {
				notifier.Logger.Info("Initializing new notifier: %s (Type: %s)", sectionName, sp.PlatType)
			}
			if !isNilSender(sp.Sender) {
				notifier.mountSenderLocked(sectionName, sp.Sender, prevDone)
			}
		}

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

	for existingTag := range notifier.currentConf {
		if !activeTags[existingTag] {
			if !strict && existingTag == "telegram" && notifier.defaultBootstrapConf != nil {
				continue
			}
			notifier.Logger.Info("Removing notifier: %s", existingTag)
			notifier.stopSenderLocked(existingTag)
		}
	}

	nextConf := make(map[string]map[string]string, len(activeTags))
	for sectionName := range activeTags {
		secCopy := cloneSectionMap(newConf[sectionName])
		if sp, ok := staged[sectionName]; ok && secCopy["TYPE"] == "" && secCopy["type"] == "" {
			secCopy["TYPE"] = sp.PlatType
		}
		nextConf[sectionName] = secCopy
	}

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

	if tag == "telegram" || notifier.DefaultSender == nil {
		notifier.DefaultSender = sender
		notifier.DefaultTag = tag
	}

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
