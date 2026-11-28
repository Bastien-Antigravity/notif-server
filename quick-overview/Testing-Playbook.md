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
# 🧪 Testing Playbook

The `notif-server` maintains a 100% pass rate across all packages under Go's race detector and is 100% standalone-CI isolated (zero external `standalone.yaml` symlink dependencies).

## 🛠️ Running Tests & Benchmarks
```bash
go test -race -v ./...
go test -bench=. -benchmem ./src/core/
cd notif/rust && cargo test
```

## 🏗️ Test Architecture
1. **Core & Controller Tests (`src/core/`)**: Validates tag/level/fallback routing, worker isolation, staged transactional hot-reload rollback on invalid updates (`TestStagedReloadPreservesWorkingSenderOnInvalidUpdate`), concurrent controller updates (`TestConcurrentControllerUpdatesPreserveAllProviders`), default provider preservation (`TestInitDefaultProvidersPreservedAcrossControllerUpdates`), multiple same-type senders, `RegisterSender` deduplication, idempotent draining `Stop()`, dynamic health state transitions, drop counters under backpressure, and Cap'n Proto serialization benchmarks (`BenchmarkNotifNcapSerialize`, `BenchmarkDeserializeNotifMsg`).
2. **Notifier Tests (`src/notifiers/`)**: Verifies instantiation-time decryption (plaintext & `ENC(...)`, fail-fast on bad ciphertext), concurrent dispatch safety, Gmail `os.OpenRoot` attachment confinement + 10 MB limit + CRLF sanitization, and bot token / webhook URL error redaction.
3. **Sanitizer Tests (`src/sanitizer/`)**: Verifies deny-by-default `IsPublicField`, ASCII/C1/Unicode header & filename sanitization, and exhaustive secret pattern redaction.
4. **REST & OpenMFE Tests (`src/rest/`)**: Verifies `/api/v1/contracts`, zero secret leakage in `/api/v1/config/alerting/get`, masked placeholder rejection & log redaction in `SetAlertingConfig`, targeted single-provider testing (`POST /api/v1/notif/test`), `POST` enforcement on `/api/v1/config/reload`, and 1 MB body limit enforcement.
5. **Tele-Remote Menu Tests (`src/telegram/`)**: Verifies deterministic alphabetical sorting of provider sections/keys and deny-by-default secret masking in Telegram action menus (`TestMenuManager_BuildActionsDeterministicAndMasksSecrets`).
6. **Server, Pre-Flight & E2E Tests (`src/server/`, `cmd/notif-server/`, `cmd/test/`)**: Verifies TCP/gRPC listeners on ephemeral ports, `LOGON`/`LOGOUT` session logging, 10m idle timeout refresh, Telegram pre-flight token check and connection error token redaction (`TestVerifyTelegramTokenRedactsSecretOnConnectionError`), and full E2E dispatch flow.

## 🧱 Mocking & Isolation Standards
- Always create self-contained temporary YAML configs via `newIsolatedTestConfig(t)` / `t.TempDir()` (`AGENTS.md` Invariant 9).
- Use `nt.RegisterSender(ms)` with thread-safe mock senders (protect shared assertion state with `sync.RWMutex` so tests stay clean under `go test -race`).
