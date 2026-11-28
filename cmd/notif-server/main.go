package main

// =============================================================================
// ESSENTIAL PROCESS:
// Application entry point for the notif-server daemon.
// Initializes configuration, logging, pre-flight Telegram token verification,
// and the core notification engine. Manages the dual-protocol server lifecycle
// and graceful shutdown.
// Failure Policy: Fail-Fast at cold boot on invalid configuration or rejected
// credentials; redact secrets on all transport error logs.
//
// DATA FLOW:
// 1. Bootstrap AppConfig and Universal Logger via microservice-toolbox.
// 2. Verify Telegram Bot Token with secret-redacted error reporting.
// 3. Initialize Notifier engine, Controller, TCP/gRPC Server, REST API, and Tele-Remote.
// 4. Publish ServiceSpec and ExchangeContracts to web-interface and await shutdown signal.
//
// KEY PARAMETERS:
// - appConfig: Validated ecosystem configuration (VERSION.txt SSoT).
// - uniLog: Unified logger instance.
// =============================================================================

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	notif_core "github.com/Bastien-Antigravity/notif-server/src/core"
	"github.com/Bastien-Antigravity/notif-server/src/rest"
	"github.com/Bastien-Antigravity/notif-server/src/sanitizer"
	"github.com/Bastien-Antigravity/notif-server/src/server"
	"github.com/Bastien-Antigravity/notif-server/src/telegram"

	toolbox_bootstrap "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/bootstrap"
	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	toolbox_lifecycle "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/lifecycle"
	toolbox_spec "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/spec"
	log_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
)

// -----------------------------------------------------------------------------
// Main Entry Point
// -----------------------------------------------------------------------------

func main() {
	// 1. Initialize Service via Unified Ecosystem Bootstrapper
	appConfig, uniLog := toolbox_bootstrap.BootstrapService("notif-server", "store")
	defer uniLog.Close()

	uniLog.Info("Starting Notif Server v%s...", appConfig.GetVersion())

	// 2. Pre-flight check: verify Telegram token before starting listeners
	verifyTelegramConfig(appConfig, uniLog)

	// 3. Create Notifier with injected logger and toolbox AppConfig
	// Explicitly unbind the local notification queue on notif-server's own logger to prevent
	// an infinite feedback recursion loop [NS-1] or unread local channel saturation.
	uniLog.SetLocalNotifQueue(nil)
	notifObject := notif_core.NewNotifier(appConfig, uniLog, "notif-server")
	uniLog.Info("Notifier '%s' initialized", notifObject.Name)

	controller := notif_core.NewController(notifObject)

	// 4. Initialize Notification Server (TCP Cap'n Proto + gRPC Protobuf)
	srv := server.NewServer(appConfig, uniLog, notifObject, controller)

	// 5. Start Management Interfaces (REST + OpenMFE)
	restAddr, err := appConfig.GetRESTAddr("notif_server")
	if err != nil {
		uniLog.Critical("Failed to resolve REST address for notif_server: %v", err)
		os.Exit(1)
	}

	restHandler := rest.NewRESTHandler(controller, uniLog)
	restHandler.SetAppConfig(appConfig)
	go func() {
		if err := restHandler.StartServer(restAddr); err != nil {
			uniLog.Error("REST management server failed: %v", err)
		}
	}()

	// 6. Initialize Lifecycle Manager & Publish Service Specification (with OpenMFE bundle URL)
	lm := toolbox_lifecycle.NewManagerWithLogger(uniLog)

	_ = toolbox_spec.PublishWithLifecycle(appConfig, uniLog, lm, "notif_server", toolbox_spec.ServiceSpec{
		Name:        "Notif Server",
		Tag:         "notif-server-mfe",
		URL:         toolbox_spec.ResolveMFEURL(appConfig, fmt.Sprintf("http://%s/static/js/mfe-loader.js", restAddr)),
		NavTitle:    "Notif Server",
		Layer:       "L1",
		Category:    "Base Fleet",
		Priority:    30,
		Icon:        "fa-bell",
		Description: "Multi-channel alerting daemon dispatching events across Telegram, Discord, Matrix, and Gmail via TCP, gRPC, and REST.",
		Protocol:    "TCP, gRPC & REST",
		Framing:     "Port %s TCP / Port %s REST / Port %s gRPC",
		DocLink:     "obsidian-brain/06-Microservices/Notif-Server-Hub.md",
		Contracts:   rest.BuildExchangeContracts(appConfig, nil, []string{"telegram", "discord", "gmail", "matrix"}),
	})

	// 7. Bind Tele-Remote dynamic control menus via thread-safe SetOnUpdate
	telegram.SetupTelegram(appConfig, controller, uniLog, func(cb func()) {
		notifObject.SetOnUpdate(cb)
	}, lm)

	// 8. Start TCP & gRPC Ingestion Server
	go func() {
		if err := srv.Start(); err != nil {
			uniLog.Critical("Server failed: %v", err)
		}
	}()

	lm.Register("NotificationServer", func() error {
		uniLog.Info("Shutting down Notification Server...")
		srv.Stop()
		if restHandler != nil {
			_ = restHandler.Stop(context.Background())
		}
		if notifObject != nil {
			notifObject.Stop()
		}
		return nil
	})

	lm.Wait(context.Background())
}

// -----------------------------------------------------------------------------

// verifyTelegramConfig tests and verifies the configured Telegram bot token against the Telegram Bot API.
// Fails fast if the token is missing, cannot be decrypted, or fails Telegram API verification.
func verifyTelegramConfig(appConfig *toolbox_config.AppConfig, logger log_interfaces.Logger) {
	var token, url string
	var notifCap struct {
		Token string `json:"token"`
		URL   string `json:"url"`
	}
	if err := appConfig.GetCapability("notif_server", &notifCap); err == nil {
		token = notifCap.Token
		url = notifCap.URL
	}
	if token == "" {
		logger.Critical("No Telegram bot token configured in capabilities.notif_server; failing fast")
		os.Exit(1)
	}
	if url == "" {
		url = "https://api.telegram.org"
	}

	plainToken, err := appConfig.DecryptSecret(token)
	if err != nil {
		logger.Critical("Failed to decrypt Telegram bot token: %s; failing fast", sanitizer.RedactSecrets(err.Error(), token))
		os.Exit(1)
	}

	logger.Info("Verifying Telegram Bot Token...")
	ok, username, err := verifyTelegramToken(url, plainToken)
	if err != nil {
		logger.Warning("Telegram token verification connection error: %s", sanitizer.RedactSecrets(err.Error(), plainToken))
		return
	}
	if !ok {
		logger.Critical("Telegram API verification failed: %s; failing fast", sanitizer.RedactSecrets(username, plainToken))
		os.Exit(1)
	}
	logger.Info("Telegram Bot Token verified successfully (%s)!", username)
}

// -----------------------------------------------------------------------------

var telegramVerifyClient = &http.Client{
	Timeout: 8 * time.Second,
}

// verifyTelegramToken validates a Telegram bot token against the getMe endpoint.
// Any transport or URL error is scrubbed via sanitizer.RedactSecrets so the bot token never leaks.
func verifyTelegramToken(baseURL, token string) (bool, string, error) {
	trimmedToken := strings.TrimSpace(token)
	if trimmedToken == "" {
		return false, "", fmt.Errorf("telegram bot token cannot be empty")
	}

	apiURL := fmt.Sprintf("%s/bot%s/getMe", strings.TrimRight(baseURL, "/"), trimmedToken)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
	if err != nil {
		return false, "", fmt.Errorf("failed to create request: %s", sanitizer.RedactSecrets(err.Error(), trimmedToken))
	}
	req.Header.Set("User-Agent", "Bastien-Antigravity/NotifServer")

	resp, err := telegramVerifyClient.Do(req)
	if err != nil {
		return false, "", fmt.Errorf("connection error: %s", sanitizer.RedactSecrets(err.Error(), trimmedToken))
	}
	if resp == nil {
		return false, "", fmt.Errorf("empty response received")
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, "", fmt.Errorf("failed to read response: %s", sanitizer.RedactSecrets(err.Error(), trimmedToken))
	}

	var res struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
		Result      struct {
			Username string `json:"username"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return false, "", fmt.Errorf("failed to parse response (HTTP %d): %s", resp.StatusCode, sanitizer.RedactSecrets(string(body), trimmedToken))
	}

	if res.OK {
		return true, fmt.Sprintf("@%s", res.Result.Username), nil
	}

	return false, sanitizer.RedactSecrets(res.Description, trimmedToken), nil
}
