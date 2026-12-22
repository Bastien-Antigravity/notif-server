package core

/*
ESSENTIAL PROCESS:
Validates the concurrent behavior and isolation of platform-specific worker pools.
Ensures that slow workers do not impact the throughput of fast workers.

DATA FLOW:
1. Setup multiple worker pools (Fast vs. Slow).
2. Burst messages across both pools.
3. Verify processed counts using atomic counters.
4. Validate that isolation holds under load.
*/

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Bastien-Antigravity/universal-logger/src/utils"
	"github.com/stretchr/testify/assert"
)

// -----------------------------------------------------------------------------

type counterMockSender struct {
	count int32
}

func (m *counterMockSender) SendMessage(ctx context.Context, msg, to, subject string) error {
	atomic.AddInt32(&m.count, 1)
	// Simulate some work
	time.Sleep(10 * time.Millisecond)
	return nil
}
func (m *counterMockSender) GetTag() string      { return "fast" } // Changed to match test usage
func (m *counterMockSender) GetLogLevel() string { return "INFO" }

// -----------------------------------------------------------------------------

func TestWorkerPoolDispatch(t *testing.T) {
	n := NewNotifier(testAppConfig, testLogger, "PoolTest")

	sender := &counterMockSender{}
	n.RegisterSender(sender)

	// Burst of 50 messages
	msg := &utils.NotifMessage{Message: "Log", Tags: []string{"fast"}}
	for i := 0; i < 50; i++ {
		_ = n.Notify(msg)
	}

	// Wait for workers to drain the queue
	assert.Eventually(t, func() bool {
		return atomic.LoadInt32(&sender.count) == 50
	}, 3*time.Second, 20*time.Millisecond, "All 50 messages should have been processed by the pool")
}

// -----------------------------------------------------------------------------

func TestWorkerPoolIsolation(t *testing.T) {
	n := NewNotifier(testAppConfig, testLogger, "IsolationTest")

	fastSender := &counterMockSender{}
	slowSender := &blockingMockSender{delay: 500 * time.Millisecond}

	// Register with specific tags if needed, but here we just register them
	// Note: counterMockSender.GetTag returns "fast"
	// blockingMockSender.GetTag returns "blockTag" (from notifier_test.go)
	n.RegisterSender(fastSender)
	n.RegisterSender(slowSender)

	// Send messages to both
	msgBoth := &utils.NotifMessage{Message: "Sync", Tags: []string{"fast", "blockTag"}}
	for i := 0; i < 10; i++ {
		_ = n.Notify(msgBoth)
	}

	// Fast pool should be done, slow pool should still be working
	assert.Eventually(t, func() bool {
		return atomic.LoadInt32(&fastSender.count) == 10
	}, 2*time.Second, 20*time.Millisecond, "Fast sender should have finished all 10")
	assert.True(t, atomic.LoadInt32(&slowSender.calledCount) <= 5, "Slow sender should not have finished everything")
}

// -----------------------------------------------------------------------------

func TestCoalesceQueuedBurst_DeduplicatesAndPreservesAttachments(t *testing.T) {
	// 1. Deduplicates identical alerts and stops at attachment carryover without losing ordering
	q := make(chan *utils.NotifMessage, 16)
	first := &utils.NotifMessage{Message: "DB ON CONFLICT failed", Level: "ERROR"}
	q <- &utils.NotifMessage{Message: "DB ON CONFLICT failed", Level: "ERROR"}
	q <- &utils.NotifMessage{Message: "DB ON CONFLICT failed", Level: "ERROR"}
	q <- &utils.NotifMessage{Message: "Worker queue pressure", Level: "ERROR"}
	attMsg := &utils.NotifMessage{Message: "Heap dump", Attachment: "/tmp/dump.txt", Level: "ERROR"}
	q <- attMsg

	merged, carryover := coalesceQueuedBurst(first, q, 10, 3500)
	assert.Contains(t, merged.Message, "[Burst Summary: 4 notifications]")
	assert.Contains(t, merged.Message, "DB ON CONFLICT failed (x3)")
	assert.Contains(t, merged.Message, "Worker queue pressure")
	assert.Equal(t, attMsg, carryover)

	// 2. Respects maxChars boundary by leaving oversize item as carryover
	q2 := make(chan *utils.NotifMessage, 4)
	msgA := &utils.NotifMessage{Message: strings.Repeat("A", 30), Level: "ERROR"}
	msgB := &utils.NotifMessage{Message: strings.Repeat("B", 30), Level: "ERROR"}
	q2 <- msgB
	merged2, carry2 := coalesceQueuedBurst(msgA, q2, 10, 45)
	assert.Equal(t, msgA, merged2)
	assert.Equal(t, msgB, carry2)

	// 3. Never coalesces FALLBACK or attachment-bearing first items
	q3 := make(chan *utils.NotifMessage, 2)
	q3 <- &utils.NotifMessage{Message: "other", Level: "ERROR"}
	fb := &utils.NotifMessage{Message: "fallback", Level: "FALLBACK"}
	merged3, carry3 := coalesceQueuedBurst(fb, q3, 10, 3500)
	assert.Equal(t, fb, merged3)
	assert.Nil(t, carry3)
	assert.Equal(t, 1, len(q3))
}
