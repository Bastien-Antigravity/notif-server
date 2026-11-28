package server

// =============================================================================
// ESSENTIAL PROCESS:
// Verifies the IdleTimeout refresh and framing behavior of the notification server.
// Ensures that the server maintains persistent connections and receives sequential
// packed Cap'n Proto frames without relying on external config symlinks.
//
// DATA FLOW:
// 1. Initialize a test server on an ephemeral port with a mock notifier.
// 2. Establish a SafeSocket client connection.
// 3. Send sequential Cap'n Proto frames across time intervals.
// 4. Verify that the server maintains the connection and receives all payloads.
//
// KEY PARAMETERS:
// - t: Testing context.
// =============================================================================

import (
	"strings"
	"testing"
	"time"

	notifier "github.com/Bastien-Antigravity/notif-server/src/core"
	notifier_interfaces "github.com/Bastien-Antigravity/notif-server/src/interfaces"

	factory "github.com/Bastien-Antigravity/safe-socket"
	"github.com/Bastien-Antigravity/universal-logger/src/logger"
	"github.com/Bastien-Antigravity/universal-logger/src/utils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------

func TestIdleTimeoutFix(t *testing.T) {
	port := allocateFreePort(t)
	addr := "127.0.0.1:" + port
	ac := newServerTestConfig(t, port)

	ml := &mockLogger{}
	ul := logger.NewUniLog(ml)
	nt := &notifier.Notifier{
		Name:           "TimeoutTest",
		NotifChan:      make(chan *utils.NotifMessage, 10),
		TagToSenderMap: make(map[string]notifier_interfaces.NotifSender),
	}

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
	require.NoError(t, err, "Failed to connect")
	defer client.Close()
	_ = client.SetIdleTimeout(0)

	handler := notifier.NewNotifHandler("test")

	time.Sleep(200 * time.Millisecond)
	msg1 := &utils.NotifMessage{Message: "Tick", Tags: []string{"TEST"}}
	testData1 := handler.NotifNcapSerialize(msg1)
	require.NoError(t, client.Send(testData1), "First send should succeed")

	time.Sleep(200 * time.Millisecond)
	msg2 := &utils.NotifMessage{Message: "Tock", Tags: []string{"TEST"}}
	testData2 := handler.NotifNcapSerialize(msg2)
	require.NoError(t, client.Send(testData2), "Second send should succeed")

	for i := 0; i < 2; i++ {
		select {
		case msg := <-nt.NotifChan:
			if i == 0 {
				assert.Equal(t, "Tick", msg.Message)
			} else {
				assert.Equal(t, "Tock", msg.Message)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Server did not receive all messages")
		}
	}

	srv.Stop()
	<-done
}
