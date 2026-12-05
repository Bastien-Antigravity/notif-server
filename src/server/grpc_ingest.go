// =============================================================================
// FILE: notif-server/src/server/grpc_ingest.go
//
// ESSENTIAL PROCESS:
// Transport adapter exposing the NotifService protobuf RPC endpoint over gRPC
// and translating validated requests into internal core.Notifier dispatches.
//
// DATA FLOW:
// proto_msg.NotifRequest -> Context/Nil Validation -> Wiretap -> core.Notifier
//
// KEY PARAMETERS:
// - notifier: Core notification dispatcher receiving translated payloads.
// =============================================================================

package server

import (
	"context"

	"github.com/Bastien-Antigravity/notif-server/src/core"
	notif_interfaces "github.com/Bastien-Antigravity/notif-server/src/interfaces"
	proto_msg "github.com/Bastien-Antigravity/notif-server/src/schemas/protobuf"

	toolbox_wiretap "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/wiretap"
	unilog_utils "github.com/Bastien-Antigravity/universal-logger/src/utils"
)

// GRPCIngestServer adapts protobuf NotifServiceServer calls onto core.Notifier.
type GRPCIngestServer struct {
	proto_msg.UnimplementedNotifServiceServer
	notifier notif_interfaces.Notifier
}

// -----------------------------------------------------------------------------

// NewGRPCIngestServer constructs a gRPC notification ingestion adapter.
func NewGRPCIngestServer(notifier *core.Notifier) *GRPCIngestServer {
	return &GRPCIngestServer{notifier: notifier}
}

// -----------------------------------------------------------------------------

// SendNotification implements proto_msg.NotifServiceServer by validating context
// cancellation, recording ingress telemetry, and forwarding to core.Notifier.
func (g *GRPCIngestServer) SendNotification(ctx context.Context, req *proto_msg.NotifRequest) (*proto_msg.NotifResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req == nil || g.notifier == nil {
		return &proto_msg.NotifResponse{Success: false}, nil
	}

	msg := &unilog_utils.NotifMessage{
		Message:    req.GetMessage(),
		Tags:       req.GetTags(),
		Attachment: req.GetAttachment(),
		Level:      req.GetLevel(),
	}

	if toolbox_wiretap.IsEnabled() {
		toolbox_wiretap.RecordEvent(
			"grpc_client",
			"notif_server",
			"GRPC",
			"NotifService.SendNotification",
			"SendNotification",
			"rpc",
			"inbound",
			msg.Level,
			len(msg.Message),
			0,
			false,
			true,
		)
	}

	if err := g.notifier.Notify(msg); err != nil {
		return &proto_msg.NotifResponse{Success: false}, err
	}

	return &proto_msg.NotifResponse{Success: true}, nil
}
