---
microservice: notif-server
type: task
status: active
tags:
- '#service/notif-server'
- '#type/task'
- '#state/active'
- '#zone/3-fleet'
---

# TODO List: notif-server

- [x] Initial service structure and configuration
- [x] Main Notification Provider Standard (FEAT-001 & FEAT-002: DefaultSender Telegram fallback, default level routing, transparent message banner)
- [x] CGO Shared Library Bridge (`libnotif`) and polyglot packages (`cpp`, `vba`, `python`, `rust`)
- [x] 3-Tier Testing Consolidation: Cleaned up redundant client test folders; client facade tests consolidated in microservice-toolbox and E2E in sandbox-testing
- [x] Fallback Context Isolation & Retry Budget Alignment: Fresh 20s fallback context when primary provider times out; 8s per-attempt HTTP timeout so 3 retries + backoff fit within the 30s worker deadline; clarified stateless in-memory queue draining guarantees
- [x] Staged Transactional Hot-Reload, Sequential Fallback Queueing, Pre-Flight Token Redaction, Tele-Remote Secret Masking, Zone 1 Standalone Unit Test Isolation & Polyglot SDK Compliance
- [ ] Maintenance and continuous compliance checks
