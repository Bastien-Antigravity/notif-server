package core

// =============================================================================
// ESSENTIAL PROCESS:
// Core Notifier engine lifecycle, state container, and live health telemetry
// accessors for notif-server. Coordinates configuration binding, graceful worker
// drain on Stop(), and per-provider health snapshots.
// Failure Policy: Fail-Fast on shutdown ingestion; deterministic WaitGroup drain
// of NotifChan and per-provider sequential queues on Stop().
//
// DATA FLOW:
// 1. NewNotifier initializes NotifChan, loads live/default providers, and starts processMessage.
// 2. Exposes status, queue depth, drop counter, and version accessors to Controller.
// 3. Stop() closes shutdown channel, drains NotifChan, closes sender queues, and waits.
//
// KEY PARAMETERS:
// - NotifChan: Primary ingestion channel for structured notification messages.
// - senderQueues: Map of provider tags to their sequential worker channels.
// =============================================================================

import (
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Bastien-Antigravity/notif-server/src/interfaces"
	"github.com/Bastien-Antigravity/notif-server/src/models"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	log_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
	"github.com/Bastien-Antigravity/universal-logger/src/utils"
)

// -----------------------------------------------------------------------------

// Re-export core interfaces and models for external callers.
type NotifierInfo = models.NotifierInfo
type NotifierStatus = models.NotifierStatus
type NotifController = interfaces.NotifController

// -----------------------------------------------------------------------------

// Notifier is the concrete implementation of the notification dispatching engine.
type Notifier struct {
	Name                 string
	appConfig            *toolbox_config.AppConfig
	Logger               log_interfaces.Logger
	TagToSenderMap       map[string]interfaces.NotifSender
	DefaultSender        interfaces.NotifSender
	DefaultTag           string
	NotifChan            chan *utils.NotifMessage
	senderQueues         map[string]chan *utils.NotifMessage
	senderMetrics        map[string]*models.SenderMetrics
	workerDone           map[string]chan struct{}
	currentConf          map[string]map[string]string
	defaultBootstrapConf map[string]string
	levelToTags          map[string][]string
	mu                   sync.RWMutex
	shutdown             chan struct{}
	stopOnce             sync.Once
	isStopping           bool
	droppedIngestion     atomic.Uint64
	lastDropWarnUnixNano atomic.Int64
	suppressedDropWarns  atomic.Uint64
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
		senderMetrics:   make(map[string]*models.SenderMetrics),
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

// GetActiveNotifiers returns dynamic health and telemetry about all active notification senders.
func (notifier *Notifier) GetActiveNotifiers() []models.NotifierStatus {
	notifier.mu.RLock()
	defer notifier.mu.RUnlock()

	result := make([]models.NotifierStatus, 0, len(notifier.TagToSenderMap))
	for tag, sender := range notifier.TagToSenderMap {
		status := models.NotifierStatus{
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
			delivered, failed, dropped, consecFail, lastSuccess, lastErr := m.Snapshot()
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
