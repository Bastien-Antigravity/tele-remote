---
microservice: tele-remote
type: session-state
status: active
tags:
  - '#service/tele-remote'
  - '#type/session-state'
  - '#state/active'
  - '#zone/3-fleet'
---

# AI Session State: tele-remote

Mission-ID: MISSION-AUTONOMOUS-001
Trace-ID: TRACE-AUTONOMOUS-001
Status: Active / Ready

## 2026-12-03 — Wave 1 SoC Architecture Restructuring
- Extracted `src/models/config.go` (`TeleRemoteCap`, `ParseCapBool`) and `src/contracts/` (`BuildExchangeContracts`) from `cmd/tele-remote/`, slimming `cmd/tele-remote/main.go` to cold bootstrap.
- Renamed `src/telegram/core/` -> `src/telegram/bot/` (`bot.go`, `middleware.go`, `rate_limiter.go`) and split `src/telegram/ui/menus.go` (917L) into `registry.go`, `menu_renderer.go`, `confirmations.go`, and `conversation.go`.
- Introduced top-level `src/core/controller.go` (+ `controller_test.go`) encapsulating secret decryption, TLS policy binding, live hot-reload, and lifecycle orchestration.
- Verified: `go vet ./...`, `go test -race ./...`, `make build`, `GOWORK=off go build ./...`, `validate-compliance tele-remote --strict-imports --strict-lean` (`ALL CLEAR`).
