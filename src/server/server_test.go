package server

// =============================================================================
// ESSENTIAL PROCESS:
// Unit tests for the notification server core.
// Verifies listener startup, client connection, canonical LOGON/LOGOUT logging,
// and graceful shutdown using self-contained temporary configuration fixtures.
//
// DATA FLOW:
// 1. Initialize self-contained test configuration and mock dependencies.
// 2. Start the server in a background goroutine on a dynamically allocated port.
// 3. Simulate a client connection via safe-socket.
// 4. Validate server state and log output.
// 5. Signal shutdown and verify deterministic termination.
//
// KEY PARAMETERS:
// - t: Testing context.
// =============================================================================

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	notifier "github.com/Bastien-Antigravity/notif-server/src/core"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	factory "github.com/Bastien-Antigravity/safe-socket"
	"github.com/Bastien-Antigravity/universal-logger/src/logger"
	"github.com/Bastien-Antigravity/universal-logger/src/utils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------

func allocateFreePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	_ = ln.Close()
	return port
}

func newServerTestConfig(t *testing.T, tcpPort string) *toolbox_config.AppConfig {
	t.Helper()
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
	return ac
}

// -----------------------------------------------------------------------------

// mockLogger implements the underlying logger interface for UniLog.
type mockLogger struct {
	mu           sync.Mutex
	CapturedLogs []string
}

func (m *mockLogger) record(msg string) {
	m.mu.Lock()
	m.CapturedLogs = append(m.CapturedLogs, msg)
	m.mu.Unlock()
}

func (m *mockLogger) getLogs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.CapturedLogs))
	copy(out, m.CapturedLogs)
	return out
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
func (m *mockLogger) AddMetadata(key string, value any)   {}
func (m *mockLogger) Log(lvl utils.Level, format string, args ...any) {
	m.record(fmt.Sprintf(format, args...))
}
func (m *mockLogger) LogWithCaller(level utils.Level, msg, file, line, function, module string) {
	m.record(msg)
}

// -----------------------------------------------------------------------------

func TestServerConnection(t *testing.T) {
	port := allocateFreePort(t)
	addr := "127.0.0.1:" + port
	ac := newServerTestConfig(t, port)

	ml := &mockLogger{}
	ul := logger.NewUniLog(ml)
	nt := notifier.NewNotifier(ac, ul, "TestServer")
	defer nt.Stop()
	srv := NewServer(ac, ul, nt, nil)

	done := make(chan error, 1)
	go func() {
		done <- srv.Start()
	}()

	require.Eventually(t, func() bool {
		for _, l := range ml.getLogs() {
			if strings.Contains(l, "listening on "+addr) {
				return true
			}
		}
		return false
	}, 3*time.Second, 20*time.Millisecond, "Logger should have recorded the TCP listening address")

	client, err := factory.Create("tcp-hello", addr, "127.0.0.1", "client", true)
	require.NoError(t, err, "Failed to connect to test server")
	defer client.Close()

	require.Eventually(t, func() bool {
		for _, l := range ml.getLogs() {
			if strings.Contains(l, "Client identified:") {
				return true
			}
		}
		return false
	}, 2*time.Second, 20*time.Millisecond, "Server should log client LOGON identification")

	srv.Stop()

	select {
	case err := <-done:
		assert.NoError(t, err, "Server should have shut down gracefully")
	case <-time.After(3 * time.Second):
		t.Fatal("Server timed out during shutdown")
	}
}
