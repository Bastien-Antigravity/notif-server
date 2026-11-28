package main

// =============================================================================
// ESSENTIAL PROCESS:
// Full End-to-End integration test for the notification server pipeline.
// Verifies the complete flow from SafeSocket TCP Cap'n Proto ingestion to
// worker queue routing and provider delivery using a self-contained config fixture.
//
// DATA FLOW:
// 1. Setup a full server instance on a free ephemeral port with a mock notifier.
// 2. Register a mock sender worker.
// 3. Connect an external SafeSocket client and send a packed Cap'n Proto message.
// 4. Verify the message is routed and delivered to the mock sender.
//
// KEY PARAMETERS:
// - t: Testing context.
// =============================================================================

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	notifie "github.com/Bastien-Antigravity/notif-server/src/core"
	"github.com/Bastien-Antigravity/notif-server/src/server"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	factory "github.com/Bastien-Antigravity/safe-socket"
	"github.com/Bastien-Antigravity/universal-logger/src/logger"
	"github.com/Bastien-Antigravity/universal-logger/src/utils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------

type mockLogger struct {
	mu   sync.Mutex
	logs []string
}

func (m *mockLogger) record(msg string) {
	m.mu.Lock()
	m.logs = append(m.logs, msg)
	m.mu.Unlock()
}

func (m *mockLogger) hasLog(sub string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.logs {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

func (m *mockLogger) Debug(format string, args ...any)    { m.record(fmt.Sprintf(format, args...)) }
func (m *mockLogger) Info(format string, args ...any)     { m.record(fmt.Sprintf(format, args...)) }
func (m *mockLogger) Warning(format string, args ...any)  { m.record(fmt.Sprintf(format, args...)) }
func (m *mockLogger) Error(format string, args ...any)    { m.record(fmt.Sprintf(format, args...)) }
func (m *mockLogger) Critical(format string, args ...any) { m.record(fmt.Sprintf(format, args...)) }
func (m *mockLogger) Logon(format string, args ...any)    { m.record(fmt.Sprintf(format, args...)) }
func (m *mockLogger) Logout(format string, args ...any)   { m.record(fmt.Sprintf(format, args...)) }
func (m *mockLogger) Trade(format string, args ...any)    { m.record(fmt.Sprintf(format, args...)) }
func (m *mockLogger) Schedule(format string, args ...any) { m.record(fmt.Sprintf(format, args...)) }
func (m *mockLogger) Report(format string, args ...any)   { m.record(fmt.Sprintf(format, args...)) }
func (m *mockLogger) Stream(format string, args ...any)   { m.record(fmt.Sprintf(format, args...)) }
func (m *mockLogger) SetLevel(level utils.Level)          {}
func (m *mockLogger) GetLevel() utils.Level               { return utils.LevelInfo }
func (m *mockLogger) SetCallerSkip(skip int)              {}
func (m *mockLogger) Close()                              {}
func (m *mockLogger) Log(lvl utils.Level, format string, args ...any) {
	m.record(fmt.Sprintf(format, args...))
}
func (m *mockLogger) LogWithCaller(level utils.Level, msg, file, line, function, module string) {
	m.record(msg)
}
func (m *mockLogger) AddMetadata(key string, value any) {}

// -----------------------------------------------------------------------------

type mockSender struct {
	received chan string
}

func (m *mockSender) SendMessage(ctx context.Context, msg, to, subject string) error {
	m.received <- msg
	return nil
}

func (m *mockSender) GetTag() string      { return "alert" }
func (m *mockSender) GetLogLevel() string { return "INFO" }

// -----------------------------------------------------------------------------

func TestE2EFlow(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, tcpPort, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	_ = ln.Close()

	pInt, _ := strconv.Atoi(tcpPort)
	grpcPort := strconv.Itoa(pInt + 100)
	yamlContent := fmt.Sprintf(`common:
  name: common
  public_ip: 127.0.0.1
local:
  log_level: INFO
capabilities:
  notif_server:
    ip: 127.0.0.1
    port: "%s"
    grpc_ip: 127.0.0.1
    grpc_port: "%s"
    rest_port: "1029"
  log_server:
    ip: 127.0.0.1
    port: "9020"
    grpc_ip: 127.0.0.1
    grpc_port: "9021"
  config_server:
    ip: 127.0.0.1
    port: "3306"
    grpc_ip: 127.0.0.1
    grpc_port: "3307"
    rest_port: "3308"
`, tcpPort, grpcPort)

	yamlPath := t.TempDir() + "/standalone.yaml"
	require.NoError(t, os.WriteFile(yamlPath, []byte(yamlContent), 0600))
	t.Setenv("CONFIG_PATH", yamlPath)
	ac, err := toolbox_config.LoadConfig("standalone", nil)
	require.NoError(t, err)

	ml := &mockLogger{}
	ul := logger.NewUniLog(ml)
	nt := notifie.NewNotifier(ac, ul, "E2E-Integration")
	defer nt.Stop()

	ms := &mockSender{received: make(chan string, 1)}
	nt.RegisterSender(ms)

	ctrl := notifie.NewController(nt)
	srv := server.NewServer(ac, ul, nt, ctrl)

	addr := "127.0.0.1:" + tcpPort
	go func() {
		_ = srv.Start()
	}()
	defer srv.Stop()

	require.Eventually(t, func() bool {
		return ml.hasLog("listening on " + addr)
	}, 3*time.Second, 20*time.Millisecond)

	client, err := factory.Create("tcp-hello", addr, "127.0.0.1", "client", true)
	require.NoError(t, err)
	defer client.Close()

	handler := notifie.NewNotifHandler("ClientSimulator")
	testMsg := &utils.NotifMessage{
		Message: "CRITICAL: Reactor Leak Detected!",
		Tags:    []string{"alert"},
	}
	serialized := handler.NotifNcapSerialize(testMsg)

	err = client.Send(serialized)
	assert.NoError(t, err)

	select {
	case received := <-ms.received:
		assert.Equal(t, "CRITICAL: Reactor Leak Detected!", received)
	case <-time.After(5 * time.Second):
		t.Fatal("Timeout: Message never reached mock sender")
	}
}
