---
microservice: tele-remote
type: note
status: active
tags:
- '#service/tele-remote'
- '#type/note'
- '#state/active'
- '#zone/3-fleet'
---

# Tele-Remote Architecture

Tele-Remote is the primary operator gateway for the Bastien-Antigravity ecosystem, providing a dynamic command-and-control and telemetry bridge via Telegram.

## 1. High-Level Data Flow

```text
         [ TELEGRAM APP ]           [ TELE-REMOTE SERVER (GO) ]        [ CLIENT COMPONENTS ]
                |                             |                             |
                | (1) Command (Reply Button)  |                             |
                |---------------------------->| [Auth -> RateLimit -> Log]  |
                |                             | (2) PublishCommand (ctx)    |
                |                             |---------------------------->|
                |                             | [Option A TLS/mTLS +        |
                |                             |  x-tele-auth + 1st-Frame]   |
                |                             | (3) Telemetry (chan cap 256)|
                |<----------------------------|<----------------------------|
```

## 2. Component Registration (Atomic Menu-on-the-Fly)

When a client microservice connects via `microservice-toolbox/teleremote` (`TeleClient`), it performs a **Registration** handshake on the first gRPC stream frame:
- Component Name, Host & Port
- Registration Metadata (optional `priority` / `order` / `component_priority`)
- **Menu JSON**: A recursive tree of rows, buttons, commands, and sub-menus (capped at **64 KB** / `maxMenuJSONBytes = 65536` and **8 nesting levels** / `maxMenuDepth = 8`).

Tele-Remote validates size, nesting depth, and JSON structure before acquiring `bot.Mu.Lock()`, ensuring malformed JSON never clobbers an existing valid menu, increments `ComponentMenu.Revision`, maps the component session directly to its stream `interfaces.Publisher`, and orders components (OpenMFE priority + deterministic tie-breaking) and rows/buttons numerically with duplicate-order tolerance.

## 3. Standardized Toolbox Integration

Tele-Remote follows the ecosystem's **Unified Microservice Architecture**:

- **Configuration & Versioning**: Uses `microservice-toolbox/go/pkg/config` (`AppConfig`), `appConfig.GetVersion()` (`VERSION.txt` SSoT), and live config reload (`OnLiveConfUpdate`) for runtime TLS/mTLS, `auth_token`, and rate-limit updates.
- **Cold-Path Fail-Fast & Deterministic Lifecycle**: Synchronously validates fail-closed non-loopback transport security, binds the gRPC TCP socket (`grpcSub.Bind()`), and fails fast if `PublishWithLifecycle` rejects the `ServiceSpec`. Registers `Telegram_Bot` and `gRPC_Subscriber` in LIFO order with `toolbox_lifecycle.Manager` so gRPC ingress stops first (cancelling startup timers and bounding `GracefulStop` to 5s) before `Telegram_Bot` deterministically drains `telemetryChan`.
- **Logging**: Uses `universal-logger` with canonical levels (`INFO` for lifecycle checkpoints, `LOGON`/`LOGOUT` for gRPC peer sessions, `WARNING` for recoverable anomalies, `ERROR`/`CRITICAL` for failures).
- **Connectivity**: Uses gRPC bidirectional streaming (`teleremote.TeleRemoteService/Connect`) with `DynamicTransportCredentials` and WireTap interceptors.

## 4. Package Structure

- `cmd/tele-remote/`: Minimal cold-path entrypoint (`main.go`) that bootstraps `AppConfig`, initializes `core.Controller`, fails fast on `ServiceSpec` publication errors, and awaits `lifecycle.Manager` shutdown.
- `src/core/`: Core orchestration controller (`controller.go`) handling cold-path secret decryption, fail-closed non-loopback transport security validation, synchronous gRPC listener binding, live TLS/auth/burst-limit hot-reloads, and LIFO lifecycle registration.
- `src/contracts/`: `ExchangeContract` metadata builder (`contracts.go`) reflecting `teleremote.proto` and Telegram Bot API contracts for `web-interface`.
- `src/telegram/bot/`: Telegram Bot state machine (`bot.go`), token-redacting per-call bounded HTTP transport (10s unary / 25s `/getUpdates`), in-place thread-safe sliding-window `RateLimiter` with isolated unauthorized-reply cooldowns (`rate_limiter.go`), strict `AuthMiddleware`, `RateLimitMiddleware`, pending-input redacting `LoggingMiddleware` (`middleware.go`), throttled telemetry overflow reporting with deterministic channel drain, and session-safe disconnect cleanup.
- `src/telegram/routes/`: Registers `AuthMiddleware`, `RateLimitMiddleware`, `LoggingMiddleware`, and Telegram command handlers (`/start`, `/menu`, emergency confirmation triggers).
- `src/telegram/ui/`: Parses/validates JSON menu trees (strict non-empty button labels rejecting binary control chars while normalizing `\r`/`\n`/`\t` to spaces for multi-line config browser values, array objects, and `cmd_type` bounds), closes superseded same-`clientID` publishers, sorts OpenMFE priorities and numeric row/button orders, renders dynamic `ReplyKeyboardMarkup` menus, executes parallel emergency broadcasts, evicts expired prompts/confirmations, and dispatches button actions directly.
- `src/subscribers/`: gRPC Transport listener (`GrpcSubscriber`) with Option A runtime-toggleable TLS/mTLS, `x-tele-auth` token verification, strict first-frame registration & control-character gating, stalled-stream abort handling, and bounded 5s shutdown.
- `src/publishers/`: Context-aware gRPC Transport sender (`GrpcPublisher`) that serializes commands/refreshes and aborts stalled streams on write timeout so semaphores never wedge.
- `src/interfaces/`: Unprefixed transport contracts (`Publisher`, `Subscriber`, `SubscriberCallbacks`).
- `src/models/`: Shared in-memory UI types (`ComponentMenu` with `Priority`/`Revision`), `ConversationKey`, `PendingInput` (with `MenuRevision`), `PendingConfirmation`, and `TeleRemoteCap` structures.

## 5. Stateless In-Memory Registry & Security Hardening

- **Purely In-Memory Live Registry**: Tele-Remote is stateless by design and builds UI state strictly from active gRPC streams (`DynamicMenus` and `Publishers`).
- **Option A Runtime-Toggleable & Fail-Closed Remote gRPC TLS/mTLS**: `DynamicTransportCredentials` peeks the first byte (`0x16`) to detect TLS `ClientHello` and evaluates `tls_enabled`, `tls_mode` (`auto` | `strict` | `remote_only` | `disabled`, honoring `BASTIEN_TLS_MODE`), and service-private `local.tele_remote.tls` (`ca_file`, `cert_file`, `key_file`, `verify_client`) live via `OnLiveConfUpdate`. Non-loopback bindings (and remotely exposed Docker `public_ip` configurations) fail closed unless TLS/mTLS or `auth_token` is active, both at startup and on live reload.
- **gRPC Token & Strict First-Frame Registration Gate**: When `auth_token` is configured, streams must present matching `x-tele-auth` (or `authorization` bearer) metadata; the first frame must be a valid `Registration` message (non-empty component name ≤ 64 chars without control chars, host ≤ 255 chars without control chars, valid port `0–65535`) and component identity is pinned for the stream lifetime, rejecting violations with `codes.PermissionDenied` (`"⛔ Unauthorized access: ..."`).
- **Strict Telegram Sender Authorization & Isolated Unauth Throttling**: `AuthMiddleware` runs ahead of `RateLimitMiddleware` and checks `c.Sender().ID` against `AuthorizedIDs` (`chat_id` + decrypted `allowed_users`) before falling back to private `c.Chat().ID > 0`, preventing unauthorized users inside authorized group chats from issuing commands or consuming authorized sliding-window capacity; repeated unauthorized rejection notices are throttled in an isolated per-conversation cooldown map.
- **Pending-Input & Bot-Token Log Redaction**: `LoggingMiddleware` replaces message text with `[REDACTED_PENDING_INPUT]` whenever `PendingInputs` is active for that `ConversationKey`, and `keepAliveTransport` + `Bot.RedactErr` strip the Telegram bot token from all HTTP transport error logs (`[REDACTED_BOT_TOKEN]`).
- **Bounded Delivery Timeouts & Throttled Telemetry Overflow**: `keepAliveTransport` applies a 10s per-request deadline to unary Telegram API calls while preserving 25s headroom for `/getUpdates` long polling. `OnTelemetry` coordinates non-blocking admission (`cap 256`) with `Stop()` for deterministic channel drain and aggregates queue-saturation drops into rate-limited `WARNING` summaries (5s cooldown).
- **Bounded Sliding-Window Rate Limiter**: `RateLimitMiddleware` enforces per-`ConversationKey` sliding-window flood protection for authorized operators (default burst **60** requests / **2s**, updated in-place via `SetMaxRequests` on live `burst_limit` reloads without resetting histories, 3s warning cooldown) capped at `MaxTrackedClients = 4096`.
- **2-Step Emergency Confirmation & Parallel Broadcast**: Critical fleet broadcast (`🆘 power off !`) requires explicit confirmation within 60 seconds (`✅ CONFIRM POWER OFF` / `❌ Cancel`) and fans out `PublishCommand` in parallel across connected components with per-component delivery reporting.
- **Stalled-Stream Write Eviction**: If `GrpcPublisher.PublishCommand` or `RequestRefresh` exceeds its context deadline on a stalled HTTP/2 stream, `GrpcPublisher` marks itself aborted and triggers `GrpcSubscriber`'s stream abort hook, immediately evicting the dead session and failing fast on subsequent writes.
