package notifiers

// =============================================================================
// ESSENTIAL PROCESS:
// Implements the Telegram notification sender.
// Handles authentication with the Telegram Bot API and executes message delivery.
// Dispatches operational and delivery messages through the ecosystem Universal Logger.
// Failure Policy: Retry-Backoff (3 attempts with 8s HTTP timeout); redact bot token
// on all transport errors.
//
// DATA FLOW:
// 1. NewTelegramSender parses and decrypts credentials once at instantiation.
// 2. Formats payload and delivers to the Telegram sendMessage endpoint with exponential backoff.
// 3. Automatically redacts bot token from transport errors to prevent credential leaks.
//
// KEY PARAMETERS:
// - token: Decrypted Telegram Bot API Token.
// - chatId: Decrypted target Telegram Chat ID.
// - baseURL: Telegram API base URL (defaults to https://api.telegram.org).
// =============================================================================

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Bastien-Antigravity/notif-server/src/sanitizer"

	log_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
)

const telegramMaxRetryAfter = 15 * time.Second

type TelegramSender struct {
	tag      string
	baseURL  string
	token    string
	chatId   string
	logLevel string
	logger   log_interfaces.Logger
	client   *http.Client
}

// -----------------------------------------------------------------------------

// NewTelegramSender initializes a Telegram notification sender.
// Decrypts credentials once at instantiation. Returns (nil, nil) if unconfigured,
// or (nil, error) if decryption fails.
func NewTelegramSender(telegramConf map[string]string, confName string, logger log_interfaces.Logger, decrypt func(string) (string, error)) (*TelegramSender, error) {
	tag := getOption(telegramConf, "TAG", "tag")
	if tag == "" {
		tag = confName
	}

	token := getOption(telegramConf, "TOKEN", "token")
	chatId := getOption(telegramConf, "CHATID", "chatid", "chat_id")

	var missing []string
	if token == "" {
		missing = append(missing, "'TOKEN'")
	}
	if chatId == "" {
		missing = append(missing, "'CHATID'")
	}
	if len(missing) > 0 {
		logger.Warning("[%s] Telegram provider configuration incomplete: missing required parameter(s) %s", tag, strings.Join(missing, ", "))
		logger.Debug("[%s] Telegram provider not configured: missing %s; skipping", tag, strings.Join(missing, ", "))
		return nil, nil
	}

	baseURL := getOption(telegramConf, "URL", "url")
	if baseURL == "" {
		baseURL = "https://api.telegram.org"
	}

	// Decrypt credentials once at instantiation
	if decrypt != nil {
		if decURL, err := decrypt(baseURL); err == nil {
			baseURL = decURL
		} else {
			logger.Warning("[%s] Failed to decrypt Telegram URL: %v", tag, err)
		}

		decToken, err := decrypt(token)
		if err != nil {
			return nil, fmt.Errorf("failed to decrypt telegram bot token: %w", err)
		}
		token = decToken

		decChatId, err := decrypt(chatId)
		if err != nil {
			return nil, fmt.Errorf("failed to decrypt telegram chat id: %w", err)
		}
		chatId = decChatId
	}

	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		logger.Warning("[%s] Telegram provider configuration invalid: 'URL' must start with 'http://' or 'https://'", tag)
		return nil, nil
	}
	baseURL = strings.TrimRight(baseURL, "/")

	logLevel := getOption(telegramConf, "LOGLEVEL", "loglevel")
	if logLevel == "" {
		logLevel = "INFO"
	}

	logger.Info("[%s] Telegram notification provider initialized", tag)

	return &TelegramSender{
		tag:      tag,
		baseURL:  baseURL,
		token:    token,
		chatId:   chatId,
		logLevel: logLevel,
		logger:   logger,
		client:   &http.Client{Timeout: 8 * time.Second},
	}, nil
}

// -----------------------------------------------------------------------------

// redactError strips bot token and any other secrets from error messages via the standard sanitizer [NS-4].
func (ts *TelegramSender) redactError(err error) error {
	if err == nil {
		return nil
	}
	errStr := err.Error()
	if ts.token != "" {
		errStr = strings.ReplaceAll(errStr, ts.token, "[REDACTED_BOT_TOKEN]")
	}
	return fmt.Errorf("%s", sanitizer.RedactSecrets(errStr))
}

// -----------------------------------------------------------------------------

// parseTelegramRetryAfter inspects HTTP Retry-After headers and Telegram JSON
// parameters.retry_after on HTTP 429 responses, clamping waits to telegramMaxRetryAfter.
func parseTelegramRetryAfter(resp *http.Response, body []byte) (time.Duration, bool) {
	if resp != nil {
		if rawHeader := strings.TrimSpace(resp.Header.Get("Retry-After")); rawHeader != "" {
			if secs, err := strconv.Atoi(rawHeader); err == nil && secs > 0 {
				wait := time.Duration(secs) * time.Second
				if wait > telegramMaxRetryAfter {
					wait = telegramMaxRetryAfter
				}
				return wait, true
			}
		}
	}

	if len(body) > 0 {
		var payload struct {
			Parameters struct {
				RetryAfter int `json:"retry_after"`
			} `json:"parameters"`
		}
		if err := json.Unmarshal(body, &payload); err == nil && payload.Parameters.RetryAfter > 0 {
			wait := time.Duration(payload.Parameters.RetryAfter) * time.Second
			if wait > telegramMaxRetryAfter {
				wait = telegramMaxRetryAfter
			}
			return wait, true
		}
	}

	return 0, false
}

// -----------------------------------------------------------------------------

func (ts *TelegramSender) SendMessage(ctx context.Context, msg, notUsed, notUsedAlso string) error {
	ts.logger.Debug("[%s] Sending notification to Telegram...", ts.tag)

	apiURL := fmt.Sprintf("%s/bot%s/sendMessage", ts.baseURL, ts.token)

	payload := map[string]string{
		"chat_id": ts.chatId,
		"text":    msg,
	}
	jsonByteMessage, err := json.Marshal(payload)
	if err != nil {
		ts.logger.Error("[%s] Failed to marshal message (telegram): %v", ts.tag, err)
		return fmt.Errorf("failed to marshal message (telegram): %w", err)
	}

	maxRetries := 3
	backoff := 500 * time.Millisecond

	var lastErr error

	for i := 0; i < maxRetries; i++ {
		req, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewBuffer(jsonByteMessage))
		if err != nil {
			ts.logger.Error("[%s] Failed to create HTTP request (telegram): %v", ts.tag, err)
			return fmt.Errorf("failed to create request (telegram): %w", err)
		}
		req.Header.Set("Content-Type", "application/json")

		waitDur := backoff
		httpsResp, err := ts.client.Do(req)
		if err == nil && httpsResp != nil {
			if httpsResp.StatusCode == http.StatusOK {
				_, _ = io.Copy(io.Discard, httpsResp.Body)
				httpsResp.Body.Close()
				ts.logger.Info("[%s] Notification delivered successfully to Telegram", ts.tag)
				return nil
			}
			bodyBytes, _ := io.ReadAll(io.LimitReader(httpsResp.Body, 4096))
			_, _ = io.Copy(io.Discard, httpsResp.Body)
			httpsResp.Body.Close()

			lastErr = fmt.Errorf("unexpected http status (telegram): %d", httpsResp.StatusCode)

			if httpsResp.StatusCode >= 400 && httpsResp.StatusCode < 500 && httpsResp.StatusCode != http.StatusTooManyRequests {
				ts.logger.Error("[%s] Non-retryable HTTP error from Telegram: %d", ts.tag, httpsResp.StatusCode)
				return lastErr
			}
			if httpsResp.StatusCode == http.StatusTooManyRequests {
				if retryAfter, ok := parseTelegramRetryAfter(httpsResp, bodyBytes); ok && retryAfter > waitDur {
					waitDur = retryAfter
				}
			}
		} else {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = ts.redactError(fmt.Errorf("failed to post http request (telegram): %w", err))
		}

		ts.logger.Warning("[%s] Telegram delivery attempt %d failed: %v. Retrying in %v...", ts.tag, i+1, lastErr, waitDur)

		if i < maxRetries-1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(waitDur):
				backoff *= 2
			}
		}
	}

	ts.logger.Error("[%s] Telegram send failed after %d retries: %v", ts.tag, maxRetries, lastErr)
	return fmt.Errorf("telegram send failed after %d retries: %w", maxRetries, lastErr)
}

// -----------------------------------------------------------------------------

func (ts *TelegramSender) GetTag() string {
	return ts.tag
}

// -----------------------------------------------------------------------------

func (ts *TelegramSender) GetLogLevel() string {
	return ts.logLevel
}
