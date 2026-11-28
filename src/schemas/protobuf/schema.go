package protobuf

// =============================================================================
// ESSENTIAL PROCESS:
// Embeds the canonical NotifService Protobuf IDL for live contract reflection.
//
// DATA FLOW:
// notif_service.proto (go:embed) -> NotifServiceProtoSchema -> BuildExchangeContracts
//
// KEY PARAMETERS:
// - NotifServiceProtoSchema: Embedded Protobuf IDL text.
// =============================================================================

import (
	_ "embed"
)

// -----------------------------------------------------------------------------

// NotifServiceProtoSchema embeds the canonical NotifService gRPC ingestion definition.
//
//go:embed notif_service.proto
var NotifServiceProtoSchema string
