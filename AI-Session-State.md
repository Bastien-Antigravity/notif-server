---
microservice: notif-server
type: session-state
status: active
tags:
  - '#service/notif-server'
  - '#type/session-state'
  - '#state/active'
  - '#zone/3-fleet'
---

# AI Session State: notif-server

Mission-ID: MISSION-AUTONOMOUS-001
Trace-ID: TRACE-AUTONOMOUS-001
Status: Active / Ready

## 2026-12-03 — Wave 1 SoC Architecture Restructuring
- Aligned `src/core/` to canonical `package core` (`notifier.go`, `provider_registry.go`, `worker_pool.go`, `controller.go`, `capnp_codec.go`), removing `facade.go` and `request_handler.go`.
- Extracted `NotifController` into `src/interfaces/controller.go` and DTOs into `src/models/` (`status.go`, `metrics.go`), eliminating `I*` alias shims.
- Moved gRPC `NotifServiceServer` adapter (`GRPCIngestServer`) into `src/server/grpc_ingest.go` and relocated integration test from `cmd/test/` to `tests/integration_test.go`.
- Verified: `go vet ./...`, `go test -race ./...`, `make build`, `GOWORK=off go build ./...`, `validate-compliance notif-server --strict-imports --strict-lean` (`ALL CLEAR`).
