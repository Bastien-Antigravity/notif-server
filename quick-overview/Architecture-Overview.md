---
microservice: notif-server
type: overview
status: active
tags:
- '#service/notif-server'
- '#type/overview'
- '#state/active'
- '#ai/ignore'
- '#zone/3-fleet'
---
# 🏗️ Architecture Overview

The `notif-server` follows a **Centralized Aggregator / Isolated Sequential Dispatch** pattern.

## Key Design Pillars

1. **Multi-Protocol Ingestion & Control**:
   * **TCP (Cap'n Proto)**: High-performance binary streaming with `safe-socket` (`10m` idle timeout), canonical `LOGON`/`LOGOUT` session logging, active connection tracking on `Stop()`, pointer-presence optimized `DeserializeNotifMsg`, and `wiretap.IsEnabled()` guarded instrumentation. Connected directly to `universal-logger` / `flexible-logger` `RemoteNotifier` across the fleet, while `notif-server` unbinds its own local notification channel (`uniLog.SetLocalNotifQueue(nil)`) to avoid feedback recursion or unread buffer saturation.
   * **gRPC (Protobuf)**: Dual service hosting `NotifService` (ingestion) and `NotifControlService` (management).
   * **HTTP REST & OpenMFE**: Management endpoints (`/api/v1/*`, 1 MB body limit, strict method enforcement), self-describing `/api/v1/contracts`, and embedded `<notif-server-mfe>` web component served at `/static/js/mfe-loader.js` and `/static/mfe.js` (published via `ServiceSpec.URL` with `ResolveMFEURL`).
2. **Isolated Sequential Provider Workers**:
   * Each configured provider instance (including multiple instances of the same platform type, keyed by canonical tag) owns **1 dedicated sequential worker goroutine** and **1 buffered queue (capacity 100)**.
   * Preserves strict message ordering, avoids external API rate-limit bursts, and isolates slow providers (e.g., SMTP/Gmail) from fast providers (e.g., Telegram).
3. **Immutable Senders, Staged Transactional Hot-Reload & Queue Draining**:
   * The gateway is stateless and in-memory by design (no on-disk queue persistence). "Zero-loss" refers specifically to **live hot-reload and graceful shutdown queue draining** of in-memory channels.
   * Credentials (`ENC(...)` or plaintext) are decrypted **once at instantiation** in `New...Sender()` (failing fast on corrupt ciphertext). Senders are immutable and lock-free on the hot dispatch path.
   * `Controller` mutations (`SetAlertingConfig`, `AddProvider`, `RemoveProvider`) execute atomically under `Notifier.mu` using **staged validation and sender instantiation** (`ReloadWithError`): if a new parameter or credential is invalid or fails decryption, the update is rejected with an explicit error before the previous working sender is stopped.
   * `Notifier.Stop()` is idempotent (`sync.Once`), rejects new `Notify()`/`Reload()`/`RegisterSender()` calls, drains `NotifChan` (`processWg`) with bounded backpressure waiting, closes all provider queues, and awaits worker termination (`workersWg`).
4. **Resilient Delivery & Security**:
   * **Exponential Backoff**: 3 delivery attempts (`500ms -> 1s -> 2s`) using reusable per-sender `8s` timeout-guarded `*http.Client` instances (`27.5s` worst-case budget) fitting cleanly inside the `30s` worker context deadline.
   * **Sequential Universal Fallback**: Auxiliary provider failures enqueue a `FALLBACK`-level alert into `DefaultTag` (Telegram)'s sequential worker queue, which dispatches it using a fresh, independent `20s` context budget; Telegram itself is terminal (loop-breaker).
   * **Centralized Sanitization (`src/sanitizer`)**: Deny-by-default config masking for `web-interface` and Tele-Remote interactive menus, MIME header/filename sanitization, kernel-confined Gmail attachments (`os.OpenRoot`, 10 MB cap), and exhaustive secret redaction in startup verification, logs, and status errors.
5. **Real-Time Telemetry**:
   * Live provider states (`Initialized`, `Operational`, `Degraded`, `Unavailable`, `Stopped`), queue depths, delivered/failed/dropped counters, and redacted `last_error` surfaced via `/api/v1/status` and gRPC `GetStatus`.

## Data Flow Diagram
```mermaid
graph LR
    Fleet[Fleet Services] -->|gRPC / TCP Capnp| Ingress[NotifChan cap 100]
    Ingress --> Router[processMessage Tag/Level Router]
    Router -->|Per-Provider Queue cap 100| Workers[1 Sequential Worker / Provider]
    Workers -->|HTTP 8s / 30s Budget / SMTP TLS| External[Telegram / Discord / Matrix / Gmail]
    WebUI[web-interface / OpenMFE / Tele-Remote] -->|Masked Transactional Control| Control[Controller & Sanitizer]
```
