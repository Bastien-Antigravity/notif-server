package interfaces

// =============================================================================
// ESSENTIAL PROCESS:
// Defines the unified NotifController management contract for notif-server,
// decoupling REST, gRPC, and Tele-Remote adapters from the internal Notifier engine.
//
// DATA FLOW:
// 1. External adapters invoke status, test-dispatch, and alerting mutation methods.
// 2. Concrete core.Controller executes transactional updates on the Notifier engine.
//
// KEY PARAMETERS:
// - NotifController: Management interface for provider inspection and hot-reload.
// =============================================================================

import (
	"github.com/Bastien-Antigravity/notif-server/src/models"
)

// -----------------------------------------------------------------------------

// NotifController defines the unified interface for notification management.
type NotifController interface {
	ListNotifiers() []models.NotifierInfo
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
