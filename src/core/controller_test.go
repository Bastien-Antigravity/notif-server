package notifier

// =============================================================================
// ESSENTIAL PROCESS:
// Unit tests for NotifController implementation.
// Validates dynamic provider addition, removal, configuration updates,
// staged validation rollback on invalid mutations, concurrent update safety,
// deep-copy immutability, and template generation for all supported provider types.
//
// DATA FLOW:
// 1. Initialize Notifier with self-contained in-memory config fixture.
// 2. Invoke controller mutation methods (AddProvider, RemoveProvider, SetAlertingConfig).
// 3. Verify that Reload detects state transitions and preserves working senders on error.
// 4. Verify that mutations to external map references do not corrupt controller state.
//
// KEY PARAMETERS:
// - c: NotifController instance being tested.
// - n: Underlying Notifier instance.
// =============================================================================

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Bastien-Antigravity/universal-logger/src/utils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------

func TestControllerAddProviderDetectsChange(t *testing.T) {
	ac := newIsolatedTestConfig(t)
	n := NewNotifier(ac, &testNotifierLogger{}, "ControllerTest")
	defer n.Stop()

	c := NewController(n)

	// Verify initial state is empty
	initialConfig := c.GetAlertingConfig()
	assert.Empty(t, initialConfig)

	// Add Telegram provider template
	err := c.AddProvider("tg-alert", "TELEGRAM")
	require.NoError(t, err)

	// Configure valid credentials
	err = c.SetAlertingConfig("tg-alert", "TOKEN", "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11")
	require.NoError(t, err)
	err = c.SetAlertingConfig("tg-alert", "CHATID", "987654321")
	require.NoError(t, err)

	// Verify provider was registered in alerting config
	currentConfig := c.GetAlertingConfig()
	assert.Contains(t, currentConfig, "tg-alert")
	assert.Equal(t, "TELEGRAM", currentConfig["tg-alert"]["TYPE"])
	assert.Equal(t, "987654321", currentConfig["tg-alert"]["CHATID"])
	assert.Equal(t, "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11", currentConfig["tg-alert"]["TOKEN"])

	// Verify that provider is active in Notifier
	activeNotifiers := n.GetActiveNotifiers()
	found := false
	for _, notif := range activeNotifiers {
		if notif.Name == "tg-alert" {
			found = true
			break
		}
	}
	assert.True(t, found, "tg-alert should be an active notifier in worker pool")
}

// -----------------------------------------------------------------------------

func TestControllerRemoveProvider(t *testing.T) {
	ac := newIsolatedTestConfig(t)
	n := NewNotifier(ac, &testNotifierLogger{}, "ControllerTest")
	defer n.Stop()

	c := NewController(n)

	// Add provider first
	err := c.AddProvider("tg-temp", "TELEGRAM")
	require.NoError(t, err)
	assert.Contains(t, c.GetAlertingConfig(), "tg-temp")

	// Remove provider
	err = c.RemoveProvider("tg-temp")
	require.NoError(t, err)

	// Verify removed from config and active notifiers
	assert.NotContains(t, c.GetAlertingConfig(), "tg-temp")
	for _, notif := range n.GetActiveNotifiers() {
		assert.NotEqual(t, "tg-temp", notif.Name, "tg-temp should no longer be active")
	}
}

// -----------------------------------------------------------------------------

func TestControllerDeepCopyImmutability(t *testing.T) {
	ac := newIsolatedTestConfig(t)
	n := NewNotifier(ac, &testNotifierLogger{}, "ControllerTest")
	defer n.Stop()

	c := NewController(n)

	err := c.AddProvider("tg-immutable", "TELEGRAM")
	require.NoError(t, err)

	err = c.SetAlertingConfig("tg-immutable", "TOKEN", "initial-token")
	require.NoError(t, err)

	// Mutate the returned config map from GetAlertingConfig
	cfg := c.GetAlertingConfig()
	require.NotNil(t, cfg["tg-immutable"])
	assert.Equal(t, "initial-token", cfg["tg-immutable"]["TOKEN"])
	cfg["tg-immutable"]["TOKEN"] = "mutated-after-get"
	cfg["new-provider"] = map[string]string{"TYPE": "DISCORD"}

	// Verify controller state was NOT corrupted by external mutations
	cfg2 := c.GetAlertingConfig()
	assert.Equal(t, "initial-token", cfg2["tg-immutable"]["TOKEN"])
	assert.NotContains(t, cfg2, "new-provider")
}

// -----------------------------------------------------------------------------

func TestControllerProviderTemplates(t *testing.T) {
	ac := newIsolatedTestConfig(t)
	n := NewNotifier(ac, &testNotifierLogger{}, "ControllerTest")
	defer n.Stop()

	c := NewController(n)

	// Test template for MATRIX
	err := c.AddProvider("matrix-prod", "MATRIX")
	require.NoError(t, err)
	cfg := c.GetAlertingConfig()
	require.Contains(t, cfg, "matrix-prod")
	assert.Contains(t, cfg["matrix-prod"], "URL", "MATRIX template must supply URL parameter")

	// Test template for GMAIL
	err = c.AddProvider("gmail-prod", "GMAIL")
	require.NoError(t, err)
	cfg = c.GetAlertingConfig()
	require.Contains(t, cfg, "gmail-prod")
	gmailSettings := cfg["gmail-prod"]
	assert.Contains(t, gmailSettings, "FROM", "GMAIL template must supply FROM")
	assert.Contains(t, gmailSettings, "PASSWD", "GMAIL template must supply PASSWD")
	assert.Contains(t, gmailSettings, "SMTP_HOST", "GMAIL template must supply SMTP_HOST")
	assert.Contains(t, gmailSettings, "SMTP_PORT", "GMAIL template must supply SMTP_PORT")

	// Test duplicate provider error
	err = c.AddProvider("matrix-prod", "MATRIX")
	assert.Error(t, err, "Adding existing provider tag should return an error")
}

// -----------------------------------------------------------------------------

func TestSendTestNotificationRoutesToActiveSenders(t *testing.T) {
	ac := newIsolatedTestConfig(t)
	n := NewNotifier(ac, &testNotifierLogger{}, "ControllerTest")
	defer n.Stop()

	mock := &mockSender{tag: "telegram"}
	n.RegisterSender(mock)

	c := NewController(n)

	err := c.SendTestNotification("ERROR", "test", "hello from test")
	require.NoError(t, err)

	assert.Eventually(t, func() bool {
		return mock.isCalled()
	}, 2*time.Second, 20*time.Millisecond, "Mock sender should receive the test notification")

	assert.Equal(t, "[test] hello from test", mock.getLastMsg())
}

// -----------------------------------------------------------------------------

func TestStagedReloadPreservesWorkingSenderOnInvalidUpdate(t *testing.T) {
	var hitCount atomic.Int32
	goodServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer goodServer.Close()

	ac := newIsolatedTestConfig(t)
	n := NewNotifier(ac, &testNotifierLogger{}, "StagedReloadTest")
	defer n.Stop()

	c := NewController(n)

	// 1. Add and activate a working Discord provider
	require.NoError(t, c.AddProvider("discord_ops", "DISCORD"))
	require.NoError(t, c.SetAlertingConfig("discord_ops", "URL", goodServer.URL))

	// 2. Attempt an invalid update (invalid URL scheme) — must return an error!
	err := c.SetAlertingConfig("discord_ops", "URL", "ftp://invalid-scheme.local/webhook")
	require.Error(t, err)

	// 3. Attempt an update that empties the required URL on an already-active provider — must return an error!
	err = c.SetAlertingConfig("discord_ops", "URL", "")
	require.Error(t, err)

	// 4. Verify the original config and working sender are still intact and delivering alerts
	assert.Equal(t, goodServer.URL, c.GetAlertingConfig()["discord_ops"]["URL"])

	require.NoError(t, n.Notify(&utils.NotifMessage{
		Message: "still alive after bad update",
		Tags:    []string{"discord_ops"},
	}))
	assert.Eventually(t, func() bool {
		return hitCount.Load() == 1
	}, 2*time.Second, 20*time.Millisecond, "Working sender must remain active and deliver after rejected reconfiguration")
}

// -----------------------------------------------------------------------------

func TestConcurrentControllerUpdatesPreserveAllProviders(t *testing.T) {
	ac := newIsolatedTestConfig(t)
	n := NewNotifier(ac, &testNotifierLogger{}, "ConcurrentControllerTest")
	defer n.Stop()

	c := NewController(n)

	const numProviders = 12
	var wg sync.WaitGroup
	wg.Add(numProviders)

	for i := 0; i < numProviders; i++ {
		idx := i
		go func() {
			defer wg.Done()
			tag := fmt.Sprintf("discord_%d", idx)
			url := fmt.Sprintf("https://discord.com/api/webhooks/%d/tok_%d", idx, idx)
			require.NoError(t, c.AddProvider(tag, "DISCORD"))
			require.NoError(t, c.SetAlertingConfig(tag, "URL", url))
			require.NoError(t, c.SetAlertingConfig(tag, "LOGLEVEL", "CRITICAL"))
		}()
	}

	wg.Wait()

	cfg := c.GetAlertingConfig()
	require.Len(t, cfg, numProviders, "All concurrently added providers must be preserved without overwriting each other")
	for i := 0; i < numProviders; i++ {
		tag := fmt.Sprintf("discord_%d", i)
		expectedURL := fmt.Sprintf("https://discord.com/api/webhooks/%d/tok_%d", i, i)
		require.Contains(t, cfg, tag)
		assert.Equal(t, expectedURL, cfg[tag]["URL"])
		assert.Equal(t, "CRITICAL", cfg[tag]["LOGLEVEL"])
	}
}

// -----------------------------------------------------------------------------

func TestInitDefaultProvidersPreservedAcrossControllerUpdates(t *testing.T) {
	ac := newIsolatedTestConfig(t)
	ac.Capabilities["notif_server"] = map[string]interface{}{
		"ip":        "127.0.0.1",
		"port":      "1026",
		"grpc_ip":   "127.0.0.1",
		"grpc_port": "1027",
		"rest_port": "1029",
		"token":     "123456:DEFAULT_TELEGRAM_TOKEN",
		"chat_id":   "-100999888777",
		"url":       "https://api.telegram.org",
	}

	n := NewNotifier(ac, &testNotifierLogger{}, "DefaultProviderPreserveTest")
	defer n.Stop()

	c := NewController(n)

	// 1. Default telegram must be visible in GetAlertingConfig
	cfg := c.GetAlertingConfig()
	require.Contains(t, cfg, "telegram")
	assert.Equal(t, "TELEGRAM", cfg["telegram"]["TYPE"])
	assert.Equal(t, "-100999888777", cfg["telegram"]["CHATID"])

	// 2. Adding a secondary provider must NOT wipe default telegram
	require.NoError(t, c.AddProvider("discord_aux", "DISCORD"))
	require.NoError(t, c.SetAlertingConfig("discord_aux", "URL", "https://discord.com/api/webhooks/1/abc"))

	// 3. Updating LOGLEVEL on default telegram must retain its TOKEN/CHATID/TYPE and keep it active
	require.NoError(t, c.SetAlertingConfig("telegram", "LOGLEVEL", "CRITICAL"))

	_, ok := findNotifierStatus(n.GetActiveNotifiers(), "telegram")
	assert.True(t, ok, "Default telegram sender must remain mounted after controller mutations")
}

// -----------------------------------------------------------------------------

func TestLiveConfigWithEcosystemSectionsDoesNotPolluteAlertingConfigOrBlockAddProvider(t *testing.T) {
	ac := newIsolatedTestConfig(t)
	// Simulate config-server populating LiveConfig with general ecosystem sections
	ecosystemLiveConf := map[string]map[string]string{
		"common": {
			"name":      "common",
			"public_ip": "127.0.0.1",
		},
		"local": {
			"log_level": "INFO",
		},
		"config_server": {
			"ip":        "127.0.0.1",
			"port":      "3306",
			"rest_port": "3308",
		},
		"timescale_db": {
			"ip":   "127.0.0.1",
			"port": "5432",
			"user": "dbuser",
		},
		"watchdog_agent": {
			"ip":   "127.0.0.1",
			"port": "9090",
		},
	}
	ac.Config.LiveConfig.Store(&ecosystemLiveConf)

	n := NewNotifier(ac, &testNotifierLogger{}, "LiveConfigFilterTest")
	defer n.Stop()

	c := NewController(n)

	// 1. GetAlertingConfig() must NOT contain unrelated ecosystem sections (common, local, config_server, etc.)
	cfg := c.GetAlertingConfig()
	assert.Empty(t, cfg, "Unrelated ecosystem configuration sections must never pollute alerting provider config")

	// 2. Adding a new provider via OpenMFE / Controller must succeed cleanly
	require.NoError(t, c.AddProvider("discord_alerts", "DISCORD"))
	require.NoError(t, c.SetAlertingConfig("discord_alerts", "URL", "https://discord.com/api/webhooks/123/abc"))

	// 3. Subsequent LiveConfig broadcast from config-server must neither pollute currentConf nor wipe runtime providers
	n.ReloadFromLiveConfig(ecosystemLiveConf)

	cfgAfter := c.GetAlertingConfig()
	require.Len(t, cfgAfter, 1, "Only the alerting provider section should exist in GetAlertingConfig")
	require.Contains(t, cfgAfter, "discord_alerts")
	assert.Equal(t, "DISCORD", cfgAfter["discord_alerts"]["TYPE"])
	assert.NotContains(t, cfgAfter, "common")
	assert.NotContains(t, cfgAfter, "config_server")
	assert.NotContains(t, cfgAfter, "timescale_db")
}
