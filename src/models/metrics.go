package models

// =============================================================================
// ESSENTIAL PROCESS:
// Thread-safe per-provider delivery health and backpressure metrics tracker for
// notif-server worker pools.
//
// DATA FLOW:
// 1. Sequential provider workers record delivery successes, failures, and drops.
// 2. Telemetry snapshots read counters safely under RWMutex.
//
// KEY PARAMETERS:
// - SenderMetrics: Mutex-guarded delivery counter and last error state.
// =============================================================================

import (
	"sync"
	"time"
)

// -----------------------------------------------------------------------------

// SenderMetrics tracks delivery health and backpressure telemetry for a single provider.
type SenderMetrics struct {
	mu                  sync.RWMutex
	delivered           uint64
	failed              uint64
	dropped             uint64
	consecutiveFailures int64
	lastSuccess         time.Time
	lastError           string
}

// -----------------------------------------------------------------------------

// RecordSuccess increments delivery counters and resets consecutive failure tracking.
func (m *SenderMetrics) RecordSuccess() {
	m.mu.Lock()
	m.delivered++
	m.consecutiveFailures = 0
	m.lastSuccess = time.Now().UTC()
	m.lastError = ""
	m.mu.Unlock()
}

// -----------------------------------------------------------------------------

// RecordFailure increments failure counters and captures the latest error description.
func (m *SenderMetrics) RecordFailure(err error) {
	m.mu.Lock()
	m.failed++
	m.consecutiveFailures++
	if err != nil {
		m.lastError = err.Error()
	}
	m.mu.Unlock()
}

// -----------------------------------------------------------------------------

// RecordDrop increments the dropped message counter on queue saturation.
func (m *SenderMetrics) RecordDrop() {
	m.mu.Lock()
	m.dropped++
	m.mu.Unlock()
}

// -----------------------------------------------------------------------------

// Snapshot returns a consistent read of all delivery counters and error telemetry.
func (m *SenderMetrics) Snapshot() (delivered, failed, dropped uint64, consecFail int64, lastSuccess time.Time, lastErr string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.delivered, m.failed, m.dropped, m.consecutiveFailures, m.lastSuccess, m.lastError
}
