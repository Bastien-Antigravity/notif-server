package telegram

// =============================================================================
// ESSENTIAL PROCESS:
// Orchestrates deterministic, secret-masked interactive Telegram menus and
// telemetry streaming for notif-server via Tele-Remote.
// Allows operators to trigger test alerts, reload senders, and configure alerting
// providers remotely without exposing plaintext secrets in Telegram buttons.
//
// DATA FLOW:
// 1. Pulls alerting configuration from NotifController, sorts sections/keys, and masks secrets.
// 2. Registers action tree with TeleClient over gRPC.
// 3. Handles Telegram user button clicks and input prompts, delegating to NotifController.
//
// KEY PARAMETERS:
// - tc: TeleClient connected to tele-remote daemon.
// - controller: NotifController instance managing alerting state.
// - logger: Unified logger instance.
// =============================================================================

import (
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/Bastien-Antigravity/notif-server/src/core"
	notif_interfaces "github.com/Bastien-Antigravity/notif-server/src/interfaces"
	"github.com/Bastien-Antigravity/notif-server/src/sanitizer"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	toolbox_lifecycle "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/lifecycle"
	toolbox_teleclient "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/teleremote"
	unilog_ifaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
)

// -----------------------------------------------------------------------------

// MenuManager orchestrates the rebuild operations of the Telegram interactive menus.
type MenuManager struct {
	tc         *toolbox_teleclient.TeleClient
	controller notif_interfaces.NotifController
	logger     unilog_ifaces.Logger
}

// -----------------------------------------------------------------------------

// NewMenuManager creates a new MenuManager.
func NewMenuManager(tc *toolbox_teleclient.TeleClient, controller notif_interfaces.NotifController, logger unilog_ifaces.Logger) *MenuManager {
	return &MenuManager{
		tc:         tc,
		controller: controller,
		logger:     logger,
	}
}

// -----------------------------------------------------------------------------

// BuildActions constructs the deterministic, secret-masked action tree for Tele-Remote.
func (m *MenuManager) BuildActions() []toolbox_teleclient.Action {
	var actions []toolbox_teleclient.Action

	// 1. Actions Menu
	actions = append(actions, toolbox_teleclient.Action{
		Label: "🛠 Actions",
		SubMenu: []toolbox_teleclient.Action{
			{
				Label:       "✉️ Send Test Notification",
				InputPrompt: "Enter the message to send as an INFO test notification:",
				Callback: func(input string) error {
					if input == "" {
						return nil
					}
					return m.controller.SendTestNotification("INFO", "Tele-Remote Test", input)
				},
			},
			{
				Label: "🔄 Reload Senders",
				Callback: func(input string) error {
					return m.controller.ReloadConfig()
				},
			},
		},
	})

	// 2. Alerting Config Browser (Add/Edit/Remove) — sorted deterministically & secret-masked
	config := m.controller.GetAlertingConfig()
	platformNames := make([]string, 0, len(config))
	for platform := range config {
		platformNames = append(platformNames, platform)
	}
	sort.Strings(platformNames)

	var sections []toolbox_teleclient.Action

	// A. Manage Existing Providers
	for _, platform := range platformNames {
		tag := platform
		settings := config[platform]

		platType := settings["TYPE"]
		if platType == "" {
			platType = settings["type"]
		}
		if platType == "" {
			platType = tag
		}

		keys := make([]string, 0, len(settings))
		for key := range settings {
			keys = append(keys, key)
		}
		sort.Strings(keys)

		var keyActions []toolbox_teleclient.Action

		// List Keys for Editing
		for _, key := range keys {
			kName := key
			vVal := settings[key]
			displayVal := vVal
			if !sanitizer.IsPublicField(platType, kName, vVal) {
				if vVal != "" {
					displayVal = sanitizer.MaskedPlaceholder
				} else {
					displayVal = ""
				}
			}

			keyActions = append(keyActions, toolbox_teleclient.Action{
				Label: fmt.Sprintf("🔑 %s", kName),
				SubMenu: []toolbox_teleclient.Action{
					{
						Label:    fmt.Sprintf("Value: %s", displayVal),
						Callback: func(string) error { return nil },
					},
					{
						Label:       fmt.Sprintf("✏️ Edit %s", kName),
						InputPrompt: fmt.Sprintf("Enter new value for [%s] %s:", tag, kName),
						Callback: func(input string) error {
							trimmed := strings.TrimSpace(input)
							if trimmed == "" || trimmed == sanitizer.MaskedPlaceholder {
								return nil
							}
							err := m.controller.SetAlertingConfig(tag, kName, input)
							if err == nil {
								m.RebuildMenu()
							}
							return err
						},
					},
				},
			})
		}

		// Add "Delete Provider" Button
		keyActions = append(keyActions, toolbox_teleclient.Action{
			Label: fmt.Sprintf("🗑 Delete %s", tag),
			Callback: func(input string) error {
				err := m.controller.RemoveProvider(tag)
				if err == nil {
					m.RebuildMenu()
				}
				return err
			},
		})

		sections = append(sections, toolbox_teleclient.Action{
			Label:   fmt.Sprintf("📁 %s", tag),
			SubMenu: keyActions,
		})
	}

	// B. Add New Provider Logic
	types := m.controller.GetSupportedTypes()
	var addActions []toolbox_teleclient.Action
	for _, t := range types {
		platType := t
		addActions = append(addActions, toolbox_teleclient.Action{
			Label:       fmt.Sprintf("➕ New %s", platType),
			InputPrompt: fmt.Sprintf("Enter a UNIQUE TAG name for this %s instance:", platType),
			Callback: func(input string) error {
				if strings.TrimSpace(input) == "" {
					return nil
				}
				err := m.controller.AddProvider(input, platType)
				if err == nil {
					m.RebuildMenu()
				}
				return err
			},
		})
	}
	sections = append(sections, toolbox_teleclient.Action{
		Label:   "➕ Add Provider",
		SubMenu: addActions,
	})

	actions = append(actions, toolbox_teleclient.Action{
		Label:   "🔍 Alerting Configuration",
		SubMenu: sections,
	})

	// 3. Status
	actions = append(actions, toolbox_teleclient.Action{
		Label: "📊 Status",
		Callback: func(input string) error {
			details, err := m.controller.GetStatus()
			if err != nil {
				return err
			}
			msg := fmt.Sprintf("Notif Server Status: Operational\nActive Notifiers: %s\nVersion: %s",
				details["active_notifiers"], core.ServerVersion)
			if m.tc != nil {
				return m.tc.SendTelemetry(msg)
			}
			return nil
		},
	})

	return actions
}

// -----------------------------------------------------------------------------

// RebuildMenu dynamically pulls the configuration map and registers it with the TeleClient.
func (m *MenuManager) RebuildMenu() {
	actions := m.BuildActions()
	if m.tc != nil {
		m.tc.UpdateActions(actions)
		m.tc.PushMenuUpdate()
	}
}

// -----------------------------------------------------------------------------

// SetupTelegram initializes the Tele-Remote client, binds dynamic updates, and registers with Lifecycle Manager.
func SetupTelegram(appConfig *toolbox_config.AppConfig, controller notif_interfaces.NotifController, logger unilog_ifaces.Logger, onUpdateRegistry func(func()), lm *toolbox_lifecycle.Manager) {
	addr, err := appConfig.GetGRPCListenAddr("tele_remote")
	if err != nil || addr == "" {
		addr, err = appConfig.GetListenAddr("tele_remote")
	}
	if err != nil || addr == "" {
		logger.Warning("Tele-Remote capability address could not be resolved: %v", err)
		return
	}

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		logger.Warning("Invalid tele_remote address format resolved: %s (%v)", addr, err)
		return
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		logger.Warning("Invalid tele_remote port resolved: %s (%v)", portStr, err)
		return
	}

	teleClient := toolbox_teleclient.NewTeleClient("Notif Server", host, port, logger)
	if cfgErr := teleClient.ConfigureFromAppConfig(appConfig, "notif_server"); cfgErr != nil {
		logger.Warning("TeleClient policy configuration warning: %v", cfgErr)
	}
	mgr := NewMenuManager(teleClient, controller, logger)

	mgr.RebuildMenu()

	onUpdateRegistry(func() {
		mgr.RebuildMenu()
	})

	teleClient.Start()

	lm.Register("TeleClient", func() error {
		teleClient.Close()
		return nil
	})
}
