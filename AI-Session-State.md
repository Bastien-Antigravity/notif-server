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

---

## 2026-12-06 — Hybrid Distributed Security Phase 3 (`auto-hello`, gRPC mTLS & REST Guard)
- Switched `src/server/server.go` (`:1026`) to dual-mode `"auto-hello:notif-server"` and wired `network.NewDynamicTransportCredentials` onto gRPC (`:1027`).
- Added constant-time Bearer/`X-API-Key`/mTLS authorization guard to `src/rest/rest_handler.go` (`:1029`) while keeping `/static/*`, `/api/v1/status`, and `/api/v1/contracts` public; added `TestNotifHandlerBearerAuthGuard`.
- Verified `go test -race ./...` and `validate-compliance notif-server --strict-imports --strict-lean` (`ALL CLEAR`, 0 removed tests).

## 2026-12-07 — Native `auto` Mode Pre-Populated TLS Keypair Existence Check
- Updated `src/server/server.go` (`hasProvisionedNotifTLSKeypair`) so gRPC `DynamicTransportCredentials` sets `Enabled: true` only when pre-populated `local.notif_server.tls` files exist on disk in `auto` mode (while `strict`/`remote_only` still fail fast), and rebuilt `bin/notif-server`.

## 2026-12-09 — Reproducible Lockfile-Exact Docker Build
- Refactored `Dockerfile` to drop floating `git clone -b develop` sibling clones, `ARG FLEET_SYNC_SHA`, and `go work init`, building directly from committed `go.mod`/`go.sum` with `ENV GOPRIVATE="github.com/Bastien-Antigravity/*" GOWORK=off`, `go mod download && go mod verify`, optional BuildKit `fleet_token` secret mount, and `CGO_ENABLED=0 GOOS=linux go build -trimpath` (preserving `ServerVersion` ldflag).


## 2026-12-22 — Telegram HTTP 429 Retry-After, Burst Coalescing & Shared gRPC TLS Helper (Mission: `ECOSYSTEM-STABILIZATION-2026-12-22`)
- Added `parseTelegramRetryAfter` (honoring `Retry-After` header and JSON `parameters.retry_after`, capped at `15s`) in `src/notifiers/telegram.go`, high-watermark (`>= 60`) `coalesceQueuedBurst` deduplication and 5s drop-warning throttling in `src/core/worker_pool.go` / `notifier.go`, and adopted `network.ResolveAppConfigTLSPolicy` / `network.NewAppConfigServerCredentialsOption` in `src/server/server.go` (`go test -race` green across `notifiers`, `core`, and `server`).
