package models

// =============================================================================
// ESSENTIAL PROCESS:
// Defines notification provider status and health telemetry structures shared
// across core dispatchers, controllers, and external adapters.
//
// DATA FLOW:
// 1. Notifier aggregates live sender queue depths and delivery counters into NotifierStatus.
// 2. Controller maps NotifierStatus slices into NotifierInfo snapshots for REST/gRPC.
//
// KEY PARAMETERS:
// - NotifierStatus: Internal engine provider telemetry snapshot.
// - NotifierInfo: Public control-plane summary of an active notifier.
// =============================================================================

import (
	"time"
)

// -----------------------------------------------------------------------------

// NotifierInfo provides a summary of an active notifier including real-time health metrics.
type NotifierInfo struct {
	Name                string
	Type                string
	Healthy             bool
	State               string
	QueueDepth          int
	DeliveredCount      uint64
	FailedCount         uint64
	DroppedCount        uint64
	ConsecutiveFailures int64
	LastSuccess         time.Time
	LastError           string
}

// -----------------------------------------------------------------------------

// NotifierStatus contains health and telemetry info about an active provider.
type NotifierStatus struct {
	Name                string
	Type                string
	Healthy             bool
	State               string
	QueueDepth          int
	DeliveredCount      uint64
	FailedCount         uint64
	DroppedCount        uint64
	ConsecutiveFailures int64
	LastSuccess         time.Time
	LastError           string
}
