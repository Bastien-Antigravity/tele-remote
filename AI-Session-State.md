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

## 2026-12-09 — Reproducible Lockfile-Exact Docker Build
- Refactored `Dockerfile` to drop floating `git clone -b develop` sibling clones, `ARG FLEET_SYNC_SHA`, and `go work init`, building directly from committed `go.mod`/`go.sum` with `ENV GOPRIVATE="github.com/Bastien-Antigravity/*" GOWORK=off`, `go mod download && go mod verify`, optional BuildKit `fleet_token` secret mount, and `CGO_ENABLED=0 GOOS=linux go build -trimpath`.
