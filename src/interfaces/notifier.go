package interfaces

// =============================================================================
// ESSENTIAL PROCESS:
// Defines the core Notifier ingestion and configuration interfaces for notif-server.
// Supports both structured NotifMessage and packed Cap'n Proto binary ingestion.
//
// DATA FLOW:
// 1. External sources call Notify or SendRaw.
// 2. Ingestion layer validates state and queues the message into NotifChan.
//
// KEY PARAMETERS:
// - msg: Structured notification message with level, tags, and attachment.
// - data: Raw binary payload (packed Cap'n Proto NotifierMsg).
// =============================================================================

import (
	"github.com/Bastien-Antigravity/universal-logger/src/utils"
)

// -----------------------------------------------------------------------------

// Notifier defines the interface for a notification service capable of queuing alerts.
type Notifier interface {
	// Notify queues a structured notification message for asynchronous delivery.
	Notify(msg *utils.NotifMessage) error

	// SendRaw deserializes a packed Cap'n Proto binary payload and queues it.
	SendRaw(data []byte) error
}

// ConfigurableNotifier defines a notifier that can reload its sender configuration.
type ConfigurableNotifier interface {
	Notifier
	// LoadNotifSender loads sender configurations and returns the active level-to-tags map.
	LoadNotifSender(notifiersConf map[string]map[string]string) map[string][]string
}

// INotifier and IConfigurableNotifier are retained as type aliases for backward compatibility.
type INotifier = Notifier
type IConfigurableNotifier = ConfigurableNotifier
