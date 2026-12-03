# Design Specification: muse-bridge (Lightweight Single-Account Muse.ai Gateway for Termux)

Date: 2026-12-03
Status: Draft for Approval

## 1. Intent and Why

`muse-bridge` is a personal, single-account OpenAI-compatible HTTP gateway for `muse.ai`, designed to run reliably and lightweight on a headless Android/Termux home server (`lyravein-sv-hp` with a broken screen) and serve clients on a PC over HTTPS (LAN TLS or Tailscale Serve) or an encrypted loopback tunnel (`ssh -L`, `adb forward`):

1. A **Discord bot** (chat, text-to-image, and optional bot tools).
2. **VS Code coding agents** (e.g., Cline, Roo Code, Continue, OpenCode, or Codex-style `/v1/responses` clients) that require reliable multi-turn sessions, streaming responses, and dependable `tool_calls`.

Existing gateways such as `www222fff/muse2api` and `czg86389-hub/muse2api` rely on headless Chromium + CDP (~600 to 870 MB RAM), multi-account pools, and brittle prompt-injected tool calling (disabled by default in `czg86389-hub` due to upstream model refusals). `muse-bridge` replaces Chromium with `muse.ai` direct protocol (HTTPS bootstrap with Chrome TLS fingerprint + `Noise_XX_25519_AESGCM_SHA256` WebSocket + Protobuf envelopes, proven in `nikships/muse-cli`), written in **Pure Go** so it compiles cleanly on Termux with minimal RAM (~25 to 45 MB) and zero Python/Rust/Chromium dependency friction.

## 2. Goals, Non-Goals, and Anti-Goals

### Goals
- **Termux-native & lightweight**: Single Go binary (`pkg install golang && go build`), no CGO required, Android/Termux DNS fallback (`$PREFIX/etc/resolv.conf`), headless `start.sh`/`stop.sh` scripts with `termux-wake-lock` support.
- **Single-account reliability**: Persistent Noise-XX tunnel with auto-reconnect, `/api/session` keepalive, `/api/hatch/vm/wake`, serialized single-account conversation turn gate + Noise FIFO worker, crash-safe in-flight turn tracking, plus an embedded **Chrome Extension (MV3)** for PC that automatically pushes fresh `muse.ai` cookies over HTTPS or an encrypted loopback tunnel to the Termux gateway while Chrome stays logged in.
- **1-to-1 Side-Chat Isolation**: Keep the personal `main chat` on `muse.ai` clean. Isolate Discord and VS Code conversations into individual Muse side chats (`session.start`), continuing in the same side chat (delta turns only) when scoped identity, baked top-level instructions, and exact history prefix match.
- **OpenAI API compatibility**:
  - `GET /healthz`, `GET /readyz`, `GET /v1/models`
  - `POST /v1/chat/completions` (streaming SSE and non-streaming JSON)
  - `POST /v1/responses` (streaming and non-streaming, including `previous_response_id` continuation without inheriting per-request `instructions`)
  - `POST /v1/images/generations` (URL or `b64_json`)
  - `POST /v1/images/edits` (best-effort; subject to live verification of workspace upload over Noise)
  - `GET /v1/media/{filename}` (local generated image serving with retention cleanup)
- **Two operational modes (`chat` vs `code`)**: Separate prompt behavior so coding clients use local client tools without interference from Muse cloud VM tools, while chat clients can still use Muse capabilities.
- **Significantly stronger emulated tool calling**: Execution-bridge framing, dedicated `<muse_tool_call>` tag delimiter, Turn-1 schema injection per side chat, JSON repair + type coercion, strict post-parse validation for `tool_choice` and `parallel_tool_calls`, 1x automatic internal retry on policy/validation failure or refusal, and smart streaming that streams prose live.
- **Embedded Web Dashboard (Option A: Compact Tabbed Console)**: Single-binary static UI served at `/dashboard` for PC browser administration.

### Non-Goals
- Multi-account pooling, load balancing, or per-account proxy rotation.
- Chromium, Playwright, or CDP browser fallback driver.
- Video generation (`/v1/videos`).
- Local background matting (`rembg` / BiRefNet).
- Multi-tenant SaaS billing, user signup, or complex per-key rate-limit quotas.

### Anti-Goals
- Posting Discord or VS Code traffic into the user personal `main chat` on `muse.ai`.
- Cross-contaminating Discord conversations or independent chats that happen to share an end-user `body.user` string or concurrent prefixes.
- Continuing a desynchronized Muse side chat after a write-attempted failure, mid-flight cancellation, persistence error, or process crash mid-turn.
- Emitting invalid `tool_calls` or fake success `[DONE]` after SSE headers already flushed when final validation fails.
- Requiring Rust, `pip`, `curl_cffi`, or Chromium compilation on Termux.
- Exposing `/admin/*` endpoints or cookies without `ADMIN_KEY`, or placing secrets in URL query parameters.

## 3. Constraints and Known Risks

1. **Termux / Android runtime**:
   - Standard Android lacks `/etc/resolv.conf`. Compiling natively in Termux uses Termux patched Go (`$PREFIX/etc/resolv.conf`), and the gateway will additionally configure a fallback Go `net.Resolver` pointing at `$PREFIX/etc/resolv.conf` (and `1.1.1.1`/`8.8.8.8` only if no resolv.conf is present) so cross-compiled binaries also work.
   - Android kills idle background processes when the screen is off (especially on a broken-screen headless server `lyravein-sv-hp`). Startup scripts must acquire `termux-wake-lock` when available and log clearly to `data/gateway.log`.
2. **Upstream `muse.ai` direct protocol**:
   - `muse.ai` internal routes and protobuf descriptors (`desc0.bin`, `desc1.bin`, `routes.json`, sourced from MIT-licensed `nikships/muse-cli`) are unversioned and reverse-engineered. Loading `desc0.bin`/`desc1.bin` via `protodesc` + `dynamicpb` and `routes.json` as embedded assets makes future protocol updates drop-in without `protoc`.
   - `hatch.metaaivm.com` requires Chrome-like TLS fingerprinting (`refraction-networking/utls`, forcing HTTP/1.1 ALPN for the WebSocket upgrade) and `Sec-Fetch-*` headers on `POST` bootstrap endpoints.
   - Noise-XX decryption is stateful; concurrent reads corrupt transport state (`BAD_DECRYPT`), and a single VM slows down under concurrent load. A single-account transaction turn lock plus Noise worker serializes both session state transitions and Noise frames safely.
   - `chat.history` polling (~1.2s interval while active) is the authoritative source for side-chat replies because `chat.subscribe` live deltas only stream main-chat traffic (`nikships/muse-cli` protocol findings).
3. **Unverified image input upload over direct protocol**:
   - Text-to-image generation (`chat.stream` prompt -> `delta.presentation` -> `GET /media/raw/workspace/...` over Noise) is documented in `muse-cli`.
   - Uploading user input images (for vision chat `image_url` or `/v1/images/edits`) via `/fs/write` + attachment metadata in `chat.stream` is **not yet verified live**. Implementation includes a live smoke test script; if upstream rejects workspace attachments via direct protocol, vision/edit endpoints must fail explicitly with a clear HTTP 501/502 error explaining the limitation rather than silently dropping images.

## 4. Approaches Considered

1. **Chromium + CDP (Rejected)**: Too heavy (~600 to 870 MB RAM) and fragile on Termux.
2. **Python Zero-Rust (`aiohttp` + `python-cryptography` + `curl_cffi`) (Rejected)**: `curl_cffi` and `pydantic-core` have fragile Android `aarch64` build/wheel support on Termux.
3. **Hybrid Direct + Optional Browser CDP (Rejected for initial build)**: Doubles driver complexity for a single-account Termux server where Chromium should stay off.
4. **Pure Go Direct Protocol + Embedded Dashboard (Selected)**: Single lightweight binary (~25 to 45 MB RAM), clean concurrency, zero CGO/Rust/Python traps on Termux, and drop-in descriptor framing.

## 5. System Architecture and Design

### 5.1 Module Layout

Following modular single-responsibility design (target under ~500 lines per file, thin entrypoint, explicit interfaces):

- `cmd/muse-bridge/main.go`: Thin entrypoint; loads config, applies DNS fallback, initializes store, media manager, upstream client, tool engine, HTTP server, and graceful signal shutdown.
- `internal/config/`: Env/file configuration (`data/config.json` + `.env` + env vars), default loopback bind (`127.0.0.1:18610`), optional TLS (`MUSE_TLS_CERT`/`MUSE_TLS_KEY`) required for any non-loopback bind, auto-generation of `API_KEY` (`m2a_...`) and `ADMIN_KEY` (`m2a_adm_...`) on first start, model-to-mode registry (`chat` vs `code` vs `image`).
- `internal/dnsfix/`: Termux/Android DNS resolver helper reading `$PREFIX/etc/resolv.conf` when `/etc/resolv.conf` is absent.
- `internal/store/`: Atomic JSON persistence (`data/account.json`, `data/sessions.json`, bounded `data/responses.json` capped at 500 entries) and bounded JSONL request ring-log (`data/requests.jsonl`, max 500 entries). Zero CGO.
- `internal/muse/`: Upstream interface (`Client` interface so tests run offline with mocks) plus direct implementation:
  - `assets/`: Embedded `desc0.bin`, `desc1.bin`, `routes.json` (from `nikships/muse-cli`, MIT) loaded via `google.golang.org/protobuf/types/dynamicpb` (`NoiseTransportFrame`, `ServiceRequest`, `ServiceResponse`, `ServiceFrame`, `ApplicationRequest`).
  - `auth.go`: Chrome-TLS HTTP client (`utls`) for `POST /api/auth/check`, `GET /api/session`, `POST /api/hatch/token`, `POST /api/hatch/vm/wake`, cookie parsing (header string / JSON dict / EditThisCookie JSON array) and `Set-Cookie` rotation merging.
  - `noise.go`: WebSocket dialer over `utls` (with `NextProtos: []string{"http/1.1"}` so ALPN does not negotiate HTTP/2 on WebSocket upgrade), `Noise_XX_25519_AESGCM_SHA256` handshake (`github.com/flynn/noise`, ephemeral X25519 static key, empty handshake payloads), multi-chunk `NoiseTransportFrame` reassembly by `chunk_id`, and `ServiceRequest`/`ServiceResponse` stream multiplexing.
  - `session_ops.go`: `session.start` (`{"origin":"fresh","lifecycle":"persistent"}`), `session.rename` (`{"session_id":...,"title":...}`), `session.delete`, `chat.history` (GET query with `limit` and `session_id`, omitting `transcript_mode`), `chat.stream` (invoking `onBeforeSend` strictly prior to writing `chat.stream` to the WebSocket), `chat.cancel`, `egress.approval.decide`, `GET /media/raw/<path>` download, and experimental `/fs/write` upload helper. Separate polling loops for chat (`SendChat`) and image presentations (`GenerateImage`).
  - `worker.go`: Single-account serial FIFO worker queue, auto-reconnect only before `onBeforeSend` (never auto-replaying prompts once `chat.stream` write has been attempted), request cancellation (`chat.cancel` when HTTP client aborts), background keepalive loop (`MUSE_KEEPALIVE_INTERVAL`, default 15 min) + VM wake.
- `internal/session/`: Side-chat transaction coordinator, registry, and matcher:
  - Provides a context-aware single-account turn gate (`WithTurnLock`) so the entire transaction (`Resolve -> BeginDispatch -> SendChat/retry -> Commit/Invalidate`) executes atomically with respect to session state and concurrent requests.
  - Scopes side chats by conversation/client identity (`X-Session-Id` / `X-Conversation-Id`, `previous_response_id` scope, `body.user`, or `anon`), and **always** requires exact history-prefix verification (`len(turns) > len(prev) && turns[:len(prev)] == prev && mode == prev.mode && topInstructionsHash == prev.TopInstructionsHash`) before continuing a `muse_session_id`.
  - Stores `(id, scope, muse_session_id, mode, top_instructions_hash, tool_schema_hash, turns[], in_flight, tainted, last_used_at)`.
  - Persists `in_flight=true` via `BeginDispatch` before `chat.stream` writes; on startup (`NewManager`), any record left `in_flight=true` from an unclean crash or failed disk write is automatically retired (`tainted=true, in_flight=false`).
  - `Commit` and `Invalidate` both return `error` on persistence failure while immediately retiring tainted/desynced sessions in memory so they are never reused.
  - Branches cleanly to a new `session.start` whenever history diverges, mode or top-level instructions change, a session was invalidated, or `len(incomingTurns) >= MAX_THREAD_TURNS` (default 30).
  - Background sweeper deletes idle ephemeral side chats on Muse after `SESSION_IDLE_TTL` (default 24h; configurable).
- `internal/tools/`: Improved emulated tool-calling engine:
  - Separate system framing for `code` mode vs `chat` mode.
  - Prompt builder: injects `topInstructions` and full tool schemas on Turn 1 (or when `tool_schema_hash` changes) and concise reminder + `[Tool Output (<name>)]` blocks on subsequent turns.
  - Streaming state machine (`StreamFilter`): streams plain assistant text immediately when prose is allowed; buffers candidate `<muse_tool_call`, `<tool_call`, and candidate fenced JSON blocks (` ```json` or ` ```\n{`, while immediately flushing non-JSON code fences such as ` ```go`) until closed or disproven.
  - Tolerant parser + JSON repair: strips trailing commas, converts single-quoted keys/strings when safe, escapes unescaped raw newlines/tabs inside JSON string literals (critical for `write_file`/`apply_diff` code payloads), unwraps double-encoded `arguments` strings, normalizes tool name aliases, and coerces primitive parameter types against JSON Schema.
  - Strict policy validator & recovery: enforces `tool_choice` (`none`, `auto`, `required`, named function) and `parallel_tool_calls` after parsing and before emission/commit. Triggers at most 1 internal correction turn only when policy validation fails or Muse emitted a refusal without valid calls; rejects cleanly if violation persists.
- `internal/media/`: Saves generated images to `data/media/`, derives public URLs from `PUBLIC_BASE` or `X-Forwarded-Proto`/`Host` headers, serves `/v1/media/{file}`, and runs hourly cleanup (`MEDIA_RETENTION_DAYS`, default 7).
- `internal/api/`: Go 1.22+ `net/http` handlers for OpenAI endpoints (`/v1/models`, `/v1/chat/completions`, `/v1/responses`, `/v1/images/generations`, `/v1/images/edits`, `/v1/media/*`), health endpoints, and TLS/loopback-restricted `/admin/*` endpoints for the dashboard & Chrome extension (`GET /admin/account/status`, `POST /admin/account/cookies`, `POST /admin/account/wake`, `POST /admin/account/test`, `GET/DELETE /admin/sessions`, `GET /admin/logs`, `GET /admin/media`, `DELETE /admin/media/{name}`, `POST /admin/keys/rotate`, `GET /admin/extension.zip`).
- `web/`:
  - `dashboard/`: Embedded vanilla HTML/CSS/JS SPA (Option A: Compact Tabbed Console with 5 tabs: Overview & Akun, Side Chats, Log & Tool Calls, Galeri Gambar, Tester & Extension).
  - `extension/`: Manifest V3 Chrome Extension packaged into a zip served at `/admin/extension.zip` (`host_permissions: ["https://muse.ai/*"]`, `optional_host_permissions: ["https://*/*", "http://127.0.0.1/*", "http://localhost/*"]`), enforcing HTTPS or loopback tunnel URLs (`https:`, `127.0.0.1`, `localhost`) before requesting permissions or pushing cookies and `X-Admin-Key` via `chrome.cookies.onChanged` (debounced 5s) + `chrome.alarms` (default 30m) + manual 1-click sync to `/admin/account/cookies`.
- `scripts/`: `start.sh`, `stop.sh`, `termux-boot.sh` for headless Termux operation.

### 5.2 Key Behavioral Flows

#### Request Authentication & Routing
- `/v1/*` requires `Authorization: Bearer <API_KEY>` (also accepts `ADMIN_KEY` for convenience in dashboard Playground).
- `/v1/media/*` is intentionally readable via GET without Bearer header (capability-style random filename) so Discord embeds and image viewers can fetch generated images directly; filenames use high-entropy random IDs.
- `/admin/*` requires `Authorization: Bearer <ADMIN_KEY>` or `X-Admin-Key` **and** an encrypted or loopback-terminated transport (`r.TLS != nil`, or loopback `RemoteAddr` from an SSH/`adb forward` tunnel or local HTTPS proxy without `X-Forwarded-Proto: http`). Remote cleartext HTTP requests to `/admin/*` are rejected with HTTP `403`. `/dashboard` serves static shell HTML without auth and prompts once in browser UI to save `ADMIN_KEY` in `localStorage` (never passed via `?key=` URL query).

#### Chat & Code Modes
- Models are mapped in config (gateway behavioral modes only; does not invoke unverified `model.set` upstream unless explicitly added later):
  - **`code` mode** (`muse-code`, `claude-sonnet-4`, `claude`, `gpt-5`, `codex`): Prepends strict execution-bridge instructions telling Muse it is connected to the user local VS Code environment via `<muse_tool_call>` tools, must NOT run commands or read/write files inside its own cloud VM sandbox, and must return `<muse_tool_call>` JSON whenever local actions are needed.
  - **`chat` mode** (`muse-chat`, `muse-spark`, `muse-spark-1.3`, `gpt-4o`, `gpt-4o-mini`, `deepseek-chat`): Normal assistant behavior; if `tools` are supplied (e.g., Discord bot tools), encourages using matching client tools when appropriate without blocking built-in capabilities.
  - **`image` mode** (`muse-image`, `dall-e-3`, `gpt-image-1`): Routes to image generation flow (`Generate an image ...`) with its own presentation-aware polling loop (below).

#### `/v1/responses` Normalization and `previous_response_id` Continuation
- Accepts OpenAI Responses API requests (`instructions`, `input` as string or array of `message`, `function_call`, and `function_call_output` items, `previous_response_id`, `tools`, `tool_choice`, `parallel_tool_calls`, `stream`).
- Every completed `/v1/responses` call receives a `resp_<hex>` ID and stores a bounded lineage record (`data/responses.json`, max 500 entries) containing `(response_id, session_scope, muse_session_id, mode, top_instructions_hash, turns_snapshot, created_at)`.
- **OpenAI `instructions` semantics**: Top-level `instructions` is per-request only and is **never** persisted as text or inherited across `previous_response_id`. Only `developer` and `system` messages explicitly inside `input` belong to persistent `turns_snapshot`.
- When `previous_response_id` is supplied:
  - Look up the prior lineage record. If missing or expired, return HTTP `400` (`code: "previous_response_not_found"`) rather than silently dropping prior context.
  - Reconstruct persistent turns by prepending `turns_snapshot` before the newly submitted `input` items, and use the request's own `instructions` (empty if omitted) as `topInstructions`.
  - Pass `session_scope` to `session.Resolve`. If `topInstructions` matches what was already baked into the existing side chat (`topInstructionsHash == record.TopInstructionsHash`, e.g., both empty or the caller re-sent the same `instructions`), the side chat continues with delta turns only. If `topInstructions` differs from the prior request (e.g., Turn 1 had `"Be terse"` and Turn 2 omitted `instructions` or changed it), `session.Resolve` automatically opens a fresh `session.start` side chat and replays persistent `Turns` under the new `topInstructions` so old `instructions` never bleed into the new response.
- For non-streaming, returns standard Response object with `id`, `output` (`message` / `function_call` items); for streaming, emits standard SSE events (`response.created`, `response.output_item.added`, `response.output_text.delta` / `response.function_call_arguments.delta`, `response.output_item.done`, `response.completed`), or terminal `event: error` + `event: response.failed` if post-header failure occurs.

#### Atomic Turn Transaction, Crash-Safe In-Flight Marker, and Invalidation
1. Every chat/image request acquires the single-account turn lock (`session.WithTurnLock(ctx, ...)`), respecting `ctx.Done()` while waiting. No request reads or resolves `sessions` for continuation until the preceding turn has finished `Commit` or `Invalidate`.
2. Determine scope:
   - If `X-Session-Id` (or `X-Conversation-Id`) header is present, `scope = "conv:" + headerValue`.
   - Else if `previous_response_id` resolved to a `session_scope`, use that `scope`.
   - Else if `body.user` is present, `scope = "user:" + body.user` (used strictly as an end-user isolation namespace, never as a single-slot override).
   - Else `scope = "anon"`.
3. Candidate matching **always** verifies exact history prefix and top-level instructions compatibility:
   - If `len(incomingTurns) >= MAX_THREAD_TURNS`, branch directly to a fresh `session.start` side chat without continuing an old record. Otherwise, search non-tainted, non-in-flight active sessions within `scope` where `mode == req.mode`, `topInstructionsHash == record.TopInstructionsHash`, `len(incomingTurns) > len(record.Turns)`, `len(incomingTurns) < MAX_THREAD_TURNS` (which guarantees `len(record.Turns) < MAX_THREAD_TURNS`), and `incomingTurns[:len(record.Turns)] == record.Turns` (exact role + normalized text match). Pick the longest unambiguous prefix match.
4. If matched: append only trailing `DeltaTurns` (`incomingTurns[len(record.Turns):]`) to `muse_session_id` (re-including `[Available Tools]` only if `tool_schema_hash` changed). Otherwise: call `session.start` (+ `session.rename`) and send the full flattened prompt.
5. **Pre-send vs Possibly-Dispatched boundary (`BeginDispatch`)**:
   - Connection/dial and baseline `chat.history` read happen **before** `onBeforeSend` (`BeginDispatch`); if they fail, no prompt write was attempted, so the session stays valid and pre-send reconnect/retry is safe.
   - Right before the first byte of `chat.stream` is written to the WebSocket, `SendChat` calls `onBeforeSend()`, which calls `sessions.BeginDispatch(res)` to persist `in_flight=true` to `data/sessions.json`.
   - If `BeginDispatch` fails to persist, abort **before** sending `chat.stream` (return HTTP 500; session untouched).
   - Once `BeginDispatch` succeeds, the turn is marked `possiblyDispatched=true`: the worker **never** auto-replays `chat.stream` on write/EOF errors, and any failure, disconnect, post-retry validation failure, or `ctx.Done()` cancellation immediately calls `sessions.Invalidate(res)`.
6. **Persistence error & restart recovery**:
   - `Commit` and `Invalidate` both return `error`.
   - `Invalidate` marks `Tainted=true, InFlight=false` in memory **before** saving to disk, so even on disk failure the running process immediately retires that session (and `in_flight=true` on disk already ensures a restart also taints it).
   - If `Commit` fails disk persistence, it marks `Tainted=true` in memory and returns the error so the caller surfaces a failure instead of continuing out-of-sync state.
   - On startup, `session.NewManager` scans `data/sessions.json` and immediately transitions every leftover `in_flight=true` record to `tainted=true, in_flight=false`.

#### Tool Calling Reliability, Policy Validation, Streaming Error Contract, and Polling (`SendChat`)
1. Connect/verify tunnel and read `baseline = max(seq)` from `chat.history`; if that read fails, abort before `BeginDispatch`.
2. Call `onBeforeSend` (`BeginDispatch`) and write `chat.stream` with persistent `node_id` UUID and `session_id`.
3. Poll `chat.history` (`limit=20`, scoped to `session_id`) every ~1.2s:
   - Filter events with `seq > baseline`, `event_name == "message.assistant"`, and empty `reply_to_message_id` (to ignore proactive background pushes).
   - If `tool_choice` is `"auto"` (or no tools are active), stream non-tag prose deltas (`display_text` / `content`) through `StreamFilter` immediately; `StreamFilter` holds candidate `<muse_tool_call`, `<tool_call`, and ` ```json` / ` ```\n{` blocks until closed or disproven (flushing non-JSON fences such as ` ```go` immediately).
   - If `tool_choice` is `"required"` or a specific function, buffer output until tool validation succeeds so speculative prose from a failed attempt is not emitted before an internal retry or pre-header HTTP `502`.
   - Treat assistant turn as finalized when `payload.status` is non-empty (or quiet settle timeout passes after content stabilizes).
   - If the HTTP client cancels mid-flight (`ctx.Done()`), trigger `chat.cancel` for the session, invalidate the side chat, and release the turn lock/worker promptly.
4. Post-parse policy validation (before emission or commit):
   - Extract `<muse_tool_call>...</muse_tool_call>` (fallback `<tool_call>` or fenced JSON matching known tool names).
   - Run JSON repair -> tool alias normalization -> parameter coercion against JSON Schema -> `required` field validation.
   - Enforce `tool_choice` + `parallel_tool_calls`:
     - `tool_choice == "none"`: strip/reject tool calls (if `calls` found and `remainingText == ""`, trigger correction or error; never emit `tool_calls`).
     - `tool_choice == "function"` (`ForcedName = X`): **require `len(validCalls) == 1 && validCalls[0].Name == X`** (extra calls `[X, Y]` or duplicates `[X, X]` fail validation).
     - `parallel_tool_calls == false`: **require `len(validCalls) <= 1`** (multiple calls fail validation).
     - `tool_choice == "required"`: **require `len(validCalls) >= 1`** (and `== 1` if `parallel_tool_calls == false`).
   - Retry predicate (**at most 1** internal correction turn in the same side chat, recording `retried=true`): trigger ONLY when:
     - a tool-call block was emitted but failed JSON repair / `required` schema validation, OR
     - `tool_choice` / `parallel_tool_calls` policy validation failed (including `tool_choice == "none"` returning only tool calls with no prose), OR
     - `len(validCalls) == 0` and output contains a local-sandbox refusal phrase while `tools` are active.
5. **Failure & Streaming Error Contract** (if validation, upstream call, or persistence still fails after retry):
   - Call `session.Invalidate(res)` (never `Commit`, never emit invalid `tool_calls`).
   - **If HTTP response headers have NOT been flushed yet** (non-streaming, `tool_choice` forced, or no prose emitted before error): respond with **HTTP `502`** (or `500` on storage error) OpenAI JSON error body.
   - **If SSE streaming headers (`200 OK`) have ALREADY been flushed** (prose was emitted in `auto` mode before final failure): emit a terminal OpenAI SSE error event (`data: {"error":{"message":"...","type":"server_error","code":"tool_validation_failed"}}\n\n` on `/v1/chat/completions`; `event: error` + `event: response.failed` on `/v1/responses`), emit NO `finish_reason: "stop"`/`tool_calls`, NO `[DONE]`, NO `response.completed`, and close the stream.

#### Image Presentation Polling Loop (`GenerateImage`)
1. Under `session.WithTurnLock`, call `sessions.Resolve` with `mode = "image"` to open a fresh `session.start` side chat (`mode == "image"` is never matched for multi-turn continuation), read `baseline = max(seq)` from `chat.history`, then invoke `onBeforeSend` (`sessions.BeginDispatch`, persisting `in_flight=true`) right before writing `chat.stream` with `Generate an image (aspect ratio ...): <prompt>`.
2. Poll `chat.history` (`limit=20`, scoped to `session_id`) every ~1.2s up to `ImageTimeout`, inspecting ALL events with `seq > baseline` and empty `reply_to_message_id`:
   - Collect `event_name == "delta.presentation"` where `payload.kind == "image"` and `len(payload.data.images) > 0` (extracting `variants.original` or `sandbox://` path).
   - Do **not** terminate early when an accompanying `message.assistant` text bubble finishes ("Generating your image..." / caption); upstream emits `delta.presentation` ~10 to 30 seconds after the text message.
   - If `message.assistant` finished with no `delta.presentation` yet, continue polling through a post-text grace window (default 60s, capped by `ImageTimeout`). Fail cleanly with an explicit upstream error if the text reply is an explicit refusal/quota notice or if the grace window expires with no image presentation.
3. Download image bytes over Noise (`GET /media/raw/<path>`), save via `internal/media`, and finalize the image turn before returning URL or `b64_json`:
   - **On success**: call `sessions.Commit(res, "image", "", "", [userTurn, assistantImageTurn])` to clear `in_flight=false` (`tainted=false`) in memory and on disk so gateway restart (`NewManager`) does not taint succeeded image turns. If `Commit` disk persistence fails, surface HTTP `500` and retire `res` in memory. (`Resolve` ignores `mode == "image"` records for continuation, and `SweepIdle` cleans them up after `SESSION_IDLE_TTL`.)
   - **On any post-`BeginDispatch` failure** (write disconnect, cancel, timeout, upstream refusal, media download/save error): call `sessions.Invalidate(res)` (`tainted=true, in_flight=false`) and return HTTP `502` (or `500` on storage error).

#### Cookie Auto-Keepalive & Chrome Extension Auto-Sync
- **Gateway side**: Periodic keepalive calls `GET /api/session` (rotates cookies when upstream sends `Set-Cookie`, checks `vm_state`, wakes VM if idle). Saves updated cookies atomically to `data/account.json` (`0600`).
- **PC Chrome Extension (MV3)**:
  - Stores `gatewayUrl`, `adminKey`, and `autoSync` settings in `chrome.storage.local`.
  - **Encrypted transport guard**: Both `popup.js` and `background.js` enforce `isAllowedGatewayURL(gatewayUrl)`, allowing only `https://...` (e.g., Tailscale Serve `https://<node>.ts.net` or LAN TLS via `MUSE_TLS_CERT`/`MUSE_TLS_KEY`) or loopback `http://127.0.0.1` / `http://localhost` (backed by an encrypted SSH / `adb forward` tunnel). Plain non-loopback `http://` URLs are rejected before saving settings or sending cookies/`X-Admin-Key`.
  - Fixed host permission for `https://muse.ai/*`; `optional_host_permissions` is restricted to `["https://*/*", "http://127.0.0.1/*", "http://localhost/*"]` and requests origin permission for the validated gateway URL on Save via `chrome.permissions.request`.
  - Listens to `chrome.cookies.onChanged` for `muse.ai` domain cookies (`hatch_sess`, `hatch_native_auth_device`, `hatch_vml`, `hatch_gw`, `__Host-*`), debounces 5s, and reads all `muse.ai` cookies (including `__Host-` and `HttpOnly`) via `chrome.cookies.getAll`.
  - Runs `chrome.alarms` every 30 min to sync proactively and pings `GET /admin/account/status` to show gateway sync state in popup.

### 5.3 Builder Calls Made (Defaults Chosen)
- **Storage**: Atomic JSON files (`data/account.json`, `data/sessions.json`, bounded `data/responses.json` capped at 500 entries) + bounded JSONL log (`data/requests.jsonl`, capped at 500 entries) instead of SQLite, eliminating CGO/large-binary overhead on Termux.
- **Protobuf handling**: Embedded `desc0.bin`/`desc1.bin` + `routes.json` (MIT assets from `nikships/muse-cli`) parsed at runtime via `dynamicpb` instead of static codegen, making upstream descriptor updates trivial.
- **Mode Routing**: `chat` vs `code` modes control gateway prompt framing, tool priority, and approval handling without sending unverified `model.set` payloads upstream.
- **Turn Gate, Crash Marker & Cancellation**: Single-account conversation turn gate around `Resolve -> BeginDispatch -> SendChat/retry -> Commit/Invalidate` with persistent `in_flight` marker before write, retiring on restart or persistence error, plus Noise `chat.cancel`.
- **Default Ports, Binding & Transport Security**: Listen `127.0.0.1:18610` by default so credentials never cross LAN/Wi-Fi in cleartext; access from PC via encrypted tunnel (`tailscale serve https`, `ssh -L`, `adb forward`, or local HTTPS reverse proxy) or enable native HTTPS (`MUSE_TLS_CERT`/`MUSE_TLS_KEY`) when binding non-loopback (startup rejects non-loopback binds without TLS), protected by auto-generated `API_KEY` and `ADMIN_KEY`.
- **Media Retention**: 7 days default (configurable) to conserve phone storage.
- **Dashboard Stack**: Vanilla HTML/CSS/JS embedded with `go:embed` (zero Node build step required on Termux).

## 6. Verification Strategy

1. **Offline Unit & Contract Tests (CI/Local, no network)**:
   - Mock `muse.Client` / transport tests for Noise transport chunk reassembly, pre-send vs post-write disconnect handling (never replaying possibly-dispatched prompts), OpenAI `/v1/chat/completions` & `/v1/responses` (including `previous_response_id` without leaking per-request `instructions` and terminal SSE error events after prose flush), concurrent turn locking preventing `Resolve` races on shared prefixes, crash-safe `in_flight` restart recovery and persistence error reporting, successful image turn `Commit` clearing `in_flight=false` across restarts, TLS/loopback credential transport enforcement (config, `/admin/*`, and extension URL/manifest checks), side-chat invalidation after failed retry or post-dispatch cancel, image presentation polling separated from text completion, tool-call JSON repair + schema coercion + strict `tool_choice`/`parallel_tool_calls` policy validation + 1x retry + fenced-JSON-aware smart streaming, and admin/auth middleware.
2. **Termux Build Verification**:
   - Verify pure-Go build (`GOOS=linux GOARCH=arm64 CGO_ENABLED=0` and native `go build` check) and `$PREFIX/etc/resolv.conf` DNS fallback unit tests.
3. **Live Smoke Test (with User Cookie)**:
   - Verify bootstrap (`/api/auth/check`, `/api/session`, `/api/hatch/token`), Noise-XX handshake, `session.start` + `chat.stream` + `chat.history` in both `chat` and `code` modes, text-to-image `/v1/images/generations` download, and probe `/fs/write` image upload feasibility.

## 7. Left to the Builder

- Exact Go module name (`muse-bridge`) and dependency versions in `go.mod`.
- Exact Go HTTP router structure using standard library `net/http` (Go 1.22+ pattern routing).
- Exact UI CSS palette, spacing, and interactive DOM details within the Option A 5-tab layout.
- Exact refusal phrase patterns and JSON repair edge-case heuristics (backed by unit tests).
