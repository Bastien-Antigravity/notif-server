# AGENTS.md: notif-server

## Service Mission & Architecture Role
`notif-server` is the multi-channel notification and alerting hub for the Bastien-Antigravity fleet. It consumes alert requests from microservices and dispatches them across Telegram, Discord, Email, and Webhook sinks. It also exports an OpenMFE micro-frontend that dynamically registers with `web-interface`.

- **Exposed Capability**: `notif_server`
  - **TCP Ingestion Protocol**: (`appConfig.GetListenAddr("notif_server")`) — framed TCP ingestion via `safe-socket`
  - **gRPC Service & Control**: (`appConfig.GetGRPCListenAddr("notif_server")`) — Protobuf ingestion and management
  - **REST & OpenMFE**: (`appConfig.GetRESTAddr("notif_server")`) — HTTP REST management (`/api/v1/contracts`), embedded `.proto` schemas (`notif_service.proto`, `notif_server.proto`) + canonical `notifier.capnp` SSoT (`microservice-toolbox/go/pkg/schemas/notifier`), and OpenMFE host (`#notif-tabs-bar`)
- **Downstream Integrations**: `web-interface`, Telegram, Discord APIs
- **Libraries**: `microservice-toolbox`, `universal-logger`, `distributed-config`
- **Configuration Link**: `standalone.yaml -> ../docker-deployment/modes/local/config/native.yaml`

## Key Build & Test Commands
```bash
# Build binary
go build -o bin/notif-server ./cmd/notif-server

# Run tests
go test -v ./...

# Run service
./bin/notif-server
```

## AI Development & Integration Guidelines
1. **Dynamic Web Registration**: OpenMFE UI registers with `web-interface` resolved dynamically via `appConfig.GetListenAddr("web_interface")` (`http://<webAddr>/api/v1/register`). Zero hardcoded fallback addresses (fail fast if capability is unconfigured).
2. **Credentials & Immutable Senders**: Provider secrets (`ENC(...)` or plaintext) are decrypted **once at sender instantiation** via `appConfig.DecryptSecret()` inside `New...Sender()` (failing fast on corrupt ciphertext). Once constructed, sender instances are immutable and thread-safe without lazy caches or mutexes on the hot dispatch path.
3. **Resilient Dispatch, Sanitization & Secret Isolation**:
   - Outgoing HTTP calls use per-sender reusable timeout-guarded `*http.Client` instances (`15s` timeout) with exponential retry backoff.
   - All security sanitization is centralized in `src/sanitizer` (`IsPublicField`, `SanitizeHeader`, `SanitizeFilename`, `RedactSecrets`):
     - **Deny-by-Default `web-interface` Secret Isolation**: `GetAlertingConfig` exposes ONLY explicitly allowlisted public fields (`sanitizer.IsPublicField`); everything else (including Discord/Matrix `URL`, `TOKEN`, `PASSWD`, unknown keys, and `ENC(...)` blobs) is masked as `"********"`. `SetAlertingConfig` redacts secret values in logs and rejects `"********"` overwrites (`MASKED_VALUE_REJECTED`).
     - **Error & Telemetry Scrubbing**: All notifiers scrub bot tokens, webhook URLs, passwords, basic-auth/Bearer headers, query secrets, JSON secret fields, and `ENC(...)` blobs via `sanitizer.RedactSecrets` before errors reach logs or `/api/v1/status`.
     - **Gmail Attachment Confinement**: Attachments are kernel-confined via Go stdlib `os.OpenRoot` to `ATTACHMENT_DIR` / `ATTACHMENT_ROOT` (default `<TempDir>/notif-attachments`), capped at 10 MB via `io.LimitReader`, headers stripped via `sanitizer.SanitizeHeader`, and MIME `Content-Disposition`/`Content-Type` formatted with `mime.FormatMediaType` + `sanitizer.SanitizeFilename`.
4. **Header Ritual**: All Go source files MUST begin with the Triple-Block header (`ESSENTIAL PROCESS`, `DATA FLOW`, `KEY PARAMETERS`).
5. **Section Dividers**: Use `// -----------------------------------------------------------------------------` between exported methods and major blocks.
6. **Main Notification Provider Standard**:
   - **Mandatory Default**: Telegram (`capabilities.notif_server`) is the authoritative primary notification provider (`DefaultSender` / `DefaultTag`), initialized on startup.
   - **4 Invariant Roles of the Main Provider**:
     1. **Default Ingestion Sink** (BDD `FEAT-001`): Untagged messages, unmapped tags, or unmapped levels route directly to `DefaultSender`. To make fallback transparent, the message content is prefixed with `⚠️ [Default Fallback - <Reason>]` so it is clearly visible in the delivered alert. Never broadcast untagged alerts to all providers.
     2. **System Error Sink**: Internal operational logs and daemon errors route exclusively to `DefaultSender`, never to secondary domain channels (e.g. Discord, client emails).
     3. **Universal Fallback Sink** (BDD `FEAT-002`): When an auxiliary provider (Discord, Matrix, Gmail) fails to deliver, worker logs standard `Logger.Error(...)` and dispatches the fallback alert directly to `DefaultSender`.
     4. **Terminal Sink (Loop-Breaker)**: The main provider is terminal. If it fails, it logs to disk/stderr and halts fallback. A provider's own dispatch failure log is never routed back into its own queue.
     5. **Default Severity Routing**: On startup, only `CRITICAL`, `ERROR`, and `WARNING` map implicitly to `DefaultSender` (`telegram`). `INFO` and lower levels are not routed to Telegram unless explicitly configured or tagged.
   - **No Unnecessary Fallback Wrapping**: Providers are registered directly into `TagToSenderMap`. Do not wrap providers in redundant nested fallback decorators.
7. **Pre-flight Bot Token Verification & Fail-Fast**:
   - On daemon startup, `verifyTelegramConfig()` queries Telegram `getMe` to validate the bot token strictly in `capabilities.notif_server` (no fallback to other services like `tele_remote`).
   - If the token is missing, un-decryptable, or rejected by the Telegram API (`ok == false`), the daemon fails fast immediately (`Logger.Critical(...)` and `os.Exit(1)`).
   - Authoritative primary Telegram configuration parameters (`chat_id`, `token`, `url`) belong directly inside the `notif_server:` capability block in ecosystem manifests (`native.yaml`, `notif-server.yaml`). Separate `primary: "true"` attributes are strictly unnecessary and deprecated.
8. **Polyglot Client & CGO Shared Library (`libnotif`)**:
   - `notif-server` provides the authoritative CGO shared library bridge (`cmd/libnotif/main.go` -> `notif/libnotif/libnotif.{dylib,so,h}`), exporting C ABI functions (`Notif_Send`, `Notif_SendWithTimeout`, `Notif_GetLastError`, `Notif_FreeString`, `Notif_Close`).
   - Polyglot bindings and client wrappers reside under `notif/` (`notif/libnotif/`, `notif/cpp/`, `notif/vba/`, `notif/python/`, `notif/rust/`), adhering to the exact same architectural pattern as `universal-logger` (`libunilog` / `unilog/`) and `distributed-config` (`libdistconf` / `distconf/`).
   - Downstream facades across the fleet (such as `microservice-toolbox`) bind to `libnotif` to dispatch direct gRPC alerts without redundant gRPC client compilation overhead.
   - **Testing Boundary Standard**: In accordance with the 3-Tier Testing Pyramid, `notif-server` tests its internal Go daemon (`go test ./...`) and compiles `libnotif`. Comprehensive end-user polyglot client testing is centrally owned by `microservice-toolbox` (`tests/` across Go, Python, Rust, C++), and multi-service E2E scenario validation is owned by `sandbox-testing`. Redundant sub-tests are not maintained inside `notif-server/notif/`.
9. **Worker Lifecycle, Live Hot-Reload & Health Telemetry**:
   - **Single Sequential Worker per Provider**: Each configured provider (including multiple instances of the same platform type) owns 1 isolated buffered queue (cap 100) and 1 dedicated worker goroutine (`for msg := range queue`), preserving delivery order and avoiding rate-limit bursts.
   - **Zero-Loss Live Hot-Reload**: `Notifier.Reload(newConf)` diffs cloned config snapshots, closes replaced sender queues so old workers finish draining (`<-prevDone`), and mounts freshly instantiated immutable senders with updated credentials on the fly.
   - **Controlled Idempotent Shutdown**: `Notifier.Stop()` (guarded by `sync.Once`) sets `isStopping`, rejects new `Notify()` / `Reload()` / `RegisterSender()` calls, drains `NotifChan` into provider queues (`processWg`), closes all provider queues, and awaits full worker termination (`workersWg`).
   - **Real-Time Health & Drop Metrics**: `GetActiveNotifiers()` computes live states (`Initialized`, `Operational`, `Degraded`, `Unavailable`, `Stopped`) from consecutive delivery failures and queue saturation (>=80%), and exposes `delivered`, `failed`, `dropped`, and `queue_depth` counters through `Controller.GetStatus()` and gRPC/REST `/api/v1/status`.
   - **OpenMFE Management UI (`src/rest/mfe.js`)**: Renders live status/telemetry, per-worker health badges, write-only password inputs for masked secrets, rate-throttled inline toast notifications (auto-pausing non-error toasts during >5/10s bursts), and targeted single-provider testing (`POST /api/v1/notif/test` with optional `"tag"` routed exclusively without triggering level broadcasts).
10. **Canonical Platform Schemas SSoT & Contract Reflection**: `notifier.capnp` (and `logger.capnp`) are owned exclusively by `microservice-toolbox` (`go/pkg/schemas/notifier` -> `NotifierCapnpSchema`, `schemas/platform/notifier.capnp`). Always consume `NotifierCapnpSchema` via `spec.ExtractCapnpOperations(...)` for `GET /api/v1/contracts` and `ServiceSpec` publication; never duplicate `notifier.capnp` locally or import `notif-server/src/schemas/capnp`.

