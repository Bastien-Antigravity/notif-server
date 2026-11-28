package interfaces

// =============================================================================
// ESSENTIAL PROCESS:
// Defines the standard interface for notification senders (e.g., Telegram, Discord,
// Matrix, Gmail). Ensures that all notification platforms implement a unified,
// context-bounded dispatch method.
//
// DATA FLOW:
// 1. Core dispatcher dequeues a notification for a target provider tag.
// 2. Resolves the target NotifSender implementation.
// 3. Invokes SendMessage with a deadline-bounded context and payload.
//
// KEY PARAMETERS:
// - ctx: Execution context with per-dispatch timeout.
// - msg: The primary notification body text.
// - attachment: Optional attachment path or target recipient metadata.
// - source: Originating service or fallback label.
// =============================================================================

import (
	"context"
)

// -----------------------------------------------------------------------------

// NotifSender defines the contract implemented by every outbound notification driver.
type NotifSender interface {
	SendMessage(ctx context.Context, msg, attachment, source string) error
	GetTag() string
	GetLogLevel() string
}

// INotifSender is retained as a type alias for backward compatibility.
type INotifSender = NotifSender
