package telegram

// =============================================================================
// ESSENTIAL PROCESS:
// Unit tests for Tele-Remote MenuManager in notif-server.
// Verifies deterministic section/key sorting and deny-by-default secret masking
// in generated Telegram button labels.
//
// DATA FLOW:
// mockController -> MenuManager.BuildActions() -> action tree inspection
//
// KEY PARAMETERS:
// - t: Testing context.
// =============================================================================

import (
	"strings"
	"testing"

	notif_core "github.com/Bastien-Antigravity/notif-server/src/core"
	"github.com/Bastien-Antigravity/notif-server/src/sanitizer"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------

type mockMenuController struct {
	config map[string]map[string]string
}

func (m *mockMenuController) ListNotifiers() []notif_core.NotifierInfo                          { return nil }
func (m *mockMenuController) SendTestNotification(level, title, message string) error           { return nil }
func (m *mockMenuController) SendTestNotificationToTag(tag, level, title, message string) error { return nil }
func (m *mockMenuController) ReloadConfig() error                                               { return nil }
func (m *mockMenuController) GetStatus() (map[string]string, error) {
	return map[string]string{"active_notifiers": "2"}, nil
}
func (m *mockMenuController) GetAlertingConfig() map[string]map[string]string { return m.config }
func (m *mockMenuController) SetAlertingConfig(platform, key, value string) error {
	m.config[platform][key] = value
	return nil
}
func (m *mockMenuController) AddProvider(tag, platType string) error { return nil }
func (m *mockMenuController) RemoveProvider(tag string) error        { return nil }
func (m *mockMenuController) GetSupportedTypes() []string {
	return []string{"TELEGRAM", "DISCORD", "MATRIX", "GMAIL"}
}

// -----------------------------------------------------------------------------

func TestMenuManager_BuildActionsDeterministicAndMasksSecrets(t *testing.T) {
	ctrl := &mockMenuController{
		config: map[string]map[string]string{
			"z_telegram": {
				"TYPE":     "TELEGRAM",
				"TOKEN":    "123456:SUPER_SECRET_TELE_TOKEN",
				"CHATID":   "-100123",
				"LOGLEVEL": "CRITICAL",
			},
			"a_discord": {
				"TYPE": "DISCORD",
				"URL":  "https://discord.com/api/webhooks/999/DISCORD_WEBHOOK_SECRET",
			},
		},
	}

	mgr := NewMenuManager(nil, ctrl, nil)
	actions := mgr.BuildActions()
	require.Len(t, actions, 3)

	configMenu := actions[1]
	assert.Equal(t, "🔍 Alerting Configuration", configMenu.Label)
	require.Len(t, configMenu.SubMenu, 3) // a_discord, z_telegram, Add Provider

	// 1. Verify alphabetical section ordering
	assert.Equal(t, "📁 a_discord", configMenu.SubMenu[0].Label)
	assert.Equal(t, "📁 z_telegram", configMenu.SubMenu[1].Label)

	// 2. Verify zero secret leakage across all button labels
	var collectLabels func(items []string, sub interface{})
	_ = collectLabels
	var allLabels []string
	for _, sec := range configMenu.SubMenu {
		allLabels = append(allLabels, sec.Label)
		for _, kAct := range sec.SubMenu {
			allLabels = append(allLabels, kAct.Label)
			for _, leaf := range kAct.SubMenu {
				allLabels = append(allLabels, leaf.Label)
			}
		}
	}
	joined := strings.Join(allLabels, "\n")
	assert.NotContains(t, joined, "SUPER_SECRET_TELE_TOKEN")
	assert.NotContains(t, joined, "DISCORD_WEBHOOK_SECRET")
	assert.Contains(t, joined, "Value: "+sanitizer.MaskedPlaceholder)
	assert.Contains(t, joined, "Value: -100123")
}
