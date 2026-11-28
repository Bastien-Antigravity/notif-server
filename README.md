---
microservice: notif-server
type: repository
status: active
language: go
tags:
- '#service/notif-server'
- '#domain/observability'
- '#domain/networking'
- '#zone/3-fleet'
- '#type/repository'
- '#state/active'
---

# Notif Server

**Notif Server** is a high-performance notification gateway written in Go. It acts as the centralized hub for the Bastien-Antigravity fleet, dispatching critical alerts and logs to platforms like Telegram, Discord, Matrix, and Gmail.

## 🚀 Key Features

- **Multi-Protocol Ingress**: Simultaneous support for **gRPC (Protobuf)** and **Hardened SafeSocket TCP (Cap'n Proto)** with `wiretap` telemetry and canonical `LOGON`/`LOGOUT` session tracking.
- **Resilient Dispatch**:
    - **Isolated Provider Workers**: 1 dedicated sequential worker and buffered queue (capacity 100) per configured provider (preserves strict message ordering, avoids API rate-limit violations, and isolates slow endpoints).
    - **Sequential Default Fallback**: Auxiliary provider failures queue fallback alerts into the default provider's sequential worker queue (`DefaultTag`, Telegram) with a fresh 20s context budget and loop-breaker protection.
    - **Staged Transactional Hot-Reload**: Control-plane mutations (`SetAlertingConfig`, `AddProvider`, `RemoveProvider`) validate and instantiate replacement senders under an atomic lock before stopping existing workers, ensuring invalid updates or decryption failures never destroy a working provider.
    - **Exponential Backoff**: Smart retries (`500ms -> 1s -> 2s`) with reusable `8s` timeout-bounded HTTP clients inside a `30s` per-message worker budget.
    - **Zero Backpressure & Controlled Shutdown Drain**: Non-blocking ingestion with tracked load-shedding during steady-state spikes and bounded blocking drain during graceful `Stop()`.
    - **Real-Time Telemetry**: Dynamic provider health states (`Initialized`, `Operational`, `Degraded`, `Unavailable`, `Stopped`), queue depth, delivery/failure counts, and drop counters via `/api/v1/status` and gRPC `GetStatus`.
- **Architectural Hardening**:
    - **OpenMFE Web Component Integration**: Publishes `notif-server-mfe` (`http://<restAddr>/static/js/mfe-loader.js` & `/static/mfe.js`) via `PublishWithLifecycle` + `ResolveMFEURL` for dynamic mounting in `web-interface`.
    - **Universal Logger & Flexible Logger Integration**: Peer microservices stream `WARNING`/`ERROR`/`CRITICAL` alerts asynchronously via `RemoteNotifier` (SafeSocket TCP + packed Cap'n Proto `NotifierMsg`), while `notif-server` explicitly unbinds its own local notification queue (`uniLog.SetLocalNotifQueue(nil)`) to prevent feedback loops and unread local channel saturation.
    - **Hot-Path Optimization**: Stack-allocated tag routing (`[8]string` buffer in `dispatchMessage`), pointer-presence checks in Cap'n Proto `NotifNcapSerialize` / `DeserializeNotifMsg` (skipping empty optional text/list allocations), and `wiretap.IsEnabled()` fast-path guards (`BenchmarkNotifNcapSerialize`, `BenchmarkDeserializeNotifMsg`, `BenchmarkDispatchMessage_HotPath`).
    - **Stable Identity**: Host-based tracking (strips dynamic ports).
    - **Secret Isolation & Sanitization**: Instantiation-time credential decryption (immutable senders), pre-flight Telegram token verification with transport error redaction, deny-by-default config masking for `web-interface`/OpenMFE and Tele-Remote menus, kernel-confined Gmail attachments (`os.OpenRoot`), and centralized secret redaction (`src/sanitizer`).
    - **Resource Protection**: 10-minute idle pruning, 1 MB REST JSON body limits, and tracked load-shedding during spikes.
- **Universal Standards**: Adheres strictly to ecosystem Triple-Block headers, 4-block imports, unprefixed interfaces (`NotifSender`, `Notifier`, `ConfigurableNotifier`), and `VERSION.txt` single-source versioning via `appConfig.GetVersion()`.

## 🏗️ Architecture

For architecture details, behavior, and testing guides, refer to [quick-overview/Architecture-Overview.md](quick-overview/Architecture-Overview.md) and [AGENTS.md](AGENTS.md).

## 🛠️ Usage

### Prerequisites
- Go 1.25+
- External API credentials configured in `distributed-config`.

### Run
```bash
go run cmd/notif-server/main.go
```

### Test & Benchmark
```bash
go test -race -v ./...
go test -bench=. -benchmem ./src/core/
```

## 📂 Project Structure

- `cmd/notif-server/`: Main daemon entrypoint and secret-redacted Telegram pre-flight verification.
- `cmd/libnotif/`: CGO shared library bridge (`libnotif`) with automatic broken-channel eviction for polyglot fleet bindings under `notif/`.
- `notif/`: Polyglot client wrappers for C++ (`NotificationClient.hpp`), Python (`NotifClient`), Rust (`notif-rs`), and VBA (`NotificationClient.cls`).
- `src/server/`: Hardened dual-protocol (TCP & gRPC) server orchestration, active client connection tracking, and identity resolution.
- `src/core/`: The `Notifier` hub, staged transactional hot-reload, tag/level router, controller, and live metrics.
- `src/notifiers/`: Immutable, timeout-guarded provider integrations (Telegram, Discord, Matrix, Gmail).
- `src/sanitizer/`: Deny-by-default secret masking, MIME header/filename sanitization, and error redaction.
- `src/rest/`: HTTP REST management API, `/api/v1/contracts`, and embedded OpenMFE (`mfe.js`).
- `src/grpc_control/`: gRPC control plane (`NotifControlService`) with masked config exposure.
- `src/telegram/`: Deterministic, secret-masked interactive Tele-Remote bot control menus.
- `src/interfaces/`: Canonical unprefixed contract definitions (`Notifier`, `NotifSender`, `ConfigurableNotifier`).
- `src/schemas/`: Serialization contracts (Protobuf).

## 📜 Governance
This project follows the **Squad Protocol** for Go Systems. Every file includes mandatory **Triple-Block Headers** and organized **4-Block Imports**.
