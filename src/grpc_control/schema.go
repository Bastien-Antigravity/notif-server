package grpc_control

// =============================================================================
// ESSENTIAL PROCESS:
// Embeds the canonical NotifControlService Protobuf IDL for live contract reflection.
//
// DATA FLOW:
// notif_server.proto (go:embed) -> NotifServerProtoSchema -> BuildExchangeContracts
//
// KEY PARAMETERS:
// - NotifServerProtoSchema: Embedded Protobuf IDL text.
// =============================================================================

import (
	_ "embed"
)

// -----------------------------------------------------------------------------

// NotifServerProtoSchema embeds the canonical NotifControlService gRPC definition.
//
//go:embed notif_server.proto
var NotifServerProtoSchema string
