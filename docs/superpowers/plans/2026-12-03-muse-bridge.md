# muse-bridge Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build `muse-bridge`, a lightweight Pure-Go single-account OpenAI-compatible gateway for `muse.ai` running natively on headless Termux (`lyravein-sv-hp`), with 1-to-1 side-chat isolation, `chat` vs `code` tool-calling modes, image generation, an embedded Option A web dashboard, and an auto-sync Chrome Extension (MV3).

**Architecture:** One Go HTTP server (`net/http`, Go 1.22+ pattern routing) sits in front of an atomic single-account conversation turn gate (`WithTurnLock`) and Noise FIFO worker managing one `Noise_XX_25519_AESGCM_SHA256` WebSocket tunnel (`refraction-networking/utls` + `flynn/noise` + `dynamicpb`) to `hatch.metaaivm.com`. Conversations are isolated into Muse side chats (`session.start`) matched by scoped identity, top-level instructions hash, and mandatory history-prefix verification (persisting an `in_flight` marker prior to write and invalidating tainted sessions on write-attempted error, cancel, persistence failure, or restart), while an emulated tool-calling layer handles `chat`/`code` framing, JSON repair, strict `tool_choice`/`parallel_tool_calls` policy validation, 1x internal retry, and prose-first SSE streaming with clean terminal error events.

**Tech Stack:** Go 1.22+ (Pure Go, `CGO_ENABLED=0`), `github.com/refraction-networking/utls`, `github.com/gorilla/websocket`, `github.com/flynn/noise`, `google.golang.org/protobuf`, vanilla HTML/CSS/JS (`go:embed`), Chrome Extension Manifest V3.

**Spec:** `docs/superpowers/specs/2026-12-03-muse-bridge-design.md`

## Global Constraints

- Single account only; no multi-account pool, no proxy rotation, no Chromium/CDP fallback, no `/v1/videos`, no `rembg`.
- Pure Go with `CGO_ENABLED=0` compatibility (no SQLite C dependencies, no Rust/Python runtime deps on Termux).
- Modular layout: single-responsibility packages/files under ~500 lines per file, thin `cmd/muse-bridge/main.go` entrypoint, `docs/ARCHITECTURE.md` kept in sync on every module change.
- Never write traffic to personal `main chat`; always target a `session.start` side chat.
- Separate `API_KEY` (`m2a_...` for `/v1/*`) and `ADMIN_KEY` (`m2a_adm_...` for `/admin/*`); never pass keys in URL query parameters; store `data/account.json` with mode `0600` and mask cookies in logs/UI.
- No em dashes (`\u2014`) in code comments, docs, or UI copy.

## Review Focus

- **Unescaped multiline code inside JSON tool arguments**: VS Code `write_file` / `apply_diff` outputs often contain literal newlines or tabs inside JSON strings; parser repair must escape control characters inside string literals cleanly (pinned in Task 6 `TestRepairJSON_ControlCharsAndTrailingCommas`).
- **Mid-flight client cancellation and mid-send disconnects**: Aborting a slow VS Code SSE request or dropping the socket right after writing `chat.stream` must mark the turn possibly-dispatched beforehand (`onBeforeSend`/`BeginDispatch`), never replay `chat.stream`, trigger `chat.cancel` when cancelled, invalidate the tainted side chat (surviving restarts via `InFlight`), and unblock queued requests (pinned in Task 4 `TestWorker_NoAutoReplayWhenSendWriteFails`, Task 5 `TestManager_BeginDispatchAndRestartTaintsInFlight`, and Task 7 `TestChatCompletions_DisconnectDuringSendInvalidatesAndNeverReplays`).
- **Interleaved multi-chunk `NoiseTransportFrame` packets**: Replies >64 KB split across frames with different `chunk_id`s interleaved must reassemble per `chunk_id` without corrupting payloads (pinned in Task 3 `TestReassembler_InterleavedChunks`).
- **Streaming `<muse_tool_call` and candidate ` ```json` fences without breaking prose `<` or code fences**: Text like `a < b` and ` ```go` code blocks must flush right away while partial `<muse_tool_call` or ` ```json` across poll boundaries stays buffered until confirmed or disproven; post-flush failure must emit terminal SSE error events instead of HTTP 502 or fake `[DONE]` (pinned in Task 6 and Task 7 `TestChatCompletions_SSEErrorEventAfterProseFlushed`).
- **Path traversal on `/v1/media/{name}` and query-param admin key rejection**: Media serving must block `..` or `/` segments and `/admin/*` must reject `?key=` query auth while accepting `Bearer` / `X-Admin-Key` (pinned in Task 2 `TestMedia_PathTraversalBlocked` and Task 7 `TestAuth_RejectsQueryKey`).
- **Encrypted credential transport and image `InFlight` finalization**: Gateway binds `127.0.0.1:18610` by default, rejects non-loopback binds without `MUSE_TLS_CERT`/`MUSE_TLS_KEY`, rejects remote cleartext HTTP on `/admin/*`, restricts MV3 `optional_host_permissions` to `https://*/*` + loopback, and finalizes succeeded image turns with `Commit` so `InFlight` clears cleanly without triggering taint on restart (pinned in Task 1 `TestLoad_RejectsNonLoopbackWithoutTLS`, Task 7 `TestAuth_AdminRejectsRemoteCleartextHTTP` and `TestImagesGenerations_URLAndB64`, and Task 8 `TestWebAssets_DashboardAndExtensionZip`).

---

### Task 1: Project Scaffolding, Termux DNS Resolver, and Config

**Files:**
- Create: `go.mod`, `.gitignore`, `docs/ARCHITECTURE.md`
- Create: `internal/dnsfix/dnsfix.go`, `internal/dnsfix/dnsfix_test.go`
- Create: `internal/config/config.go`, `internal/config/config_test.go`

**Interfaces:**
- Produces (`internal/dnsfix`):
  - `func ParseResolvConf(path string) ([]string, error)`
  - `func NewResolver(resolvPath string) *net.Resolver`
  - `func InstallDefaultResolver(resolvPath string)`
- Produces (`internal/config`):
  - `type Mode string` (`ModeChat`, `ModeCode`, `ModeImage`)
  - `type ModelSpec struct { ID string; Mode Mode; Description string }`
  - `type Config struct { Host string; Port int; TLSCertFile string; TLSKeyFile string; DataDir string; PublicBase string; APIKey string; AdminKey string; KeepaliveInterval time.Duration; PollInterval time.Duration; ChatTimeout time.Duration; ImageTimeout time.Duration; SessionIdleTTL time.Duration; MaxThreadTurns int; MediaRetentionDays int; MaxLogEntries int }`
  - `func Load(dataDir string) (*Config, error)`
  - `func IsLoopbackHost(host string) bool`
  - `func (c *Config) SaveKeys(apiKey, adminKey string) error`
  - `func ResolveModel(name string) ModelSpec`
  - `func AllModels() []ModelSpec`

- [x] **Step 1: Initialize `go.mod`, `.gitignore`, and `docs/ARCHITECTURE.md`**
  Initialize git (`git init` if not already a repo), create `go.mod` (`module muse-bridge`, `go 1.22`), create `.gitignore` ignoring `.superpowers/`, `data/`, `.env`, and compiled binary `muse-bridge`, and initialize `docs/ARCHITECTURE.md` with one-line descriptions for `internal/dnsfix` and `internal/config`.

- [x] **Step 2: Write failing tests for `internal/dnsfix`**
  In `internal/dnsfix/dnsfix_test.go`, write:
  - `TestParseResolvConf_ReadsNameservers`: writes temp resolv.conf with comments, `options`, IPv4 `nameserver 1.1.1.1`, IPv6 `nameserver 2606:4700:4700::1111`, asserts parsed server list `["1.1.1.1:53", "[2606:4700:4700::1111]:53"]`.
  - `TestNewResolver_FallsBackToDefaultDNSWhenMissing`: calls `ParseResolvConf` on nonexistent path and verifies `NewResolver` falls back cleanly without error (uses `1.1.1.1:53`, `8.8.8.8:53`).

- [x] **Step 3: Run `internal/dnsfix` tests to verify failure**
  Run: `go test ./internal/dnsfix/...`
  Expected: FAIL (`no Go files` or undefined symbols).

- [x] **Step 4: Implement `internal/dnsfix/dnsfix.go`**
  Implement `ParseResolvConf`, `NewResolver`, and `InstallDefaultResolver` (checks `/etc/resolv.conf`, `$PREFIX/etc/resolv.conf`, or explicit `resolvPath`, configures `net.DefaultResolver.PreferGo = true` and `Dial` only when standard `/etc/resolv.conf` is missing).

- [x] **Step 5: Run `internal/dnsfix` tests to verify pass**
  Run: `go test -v ./internal/dnsfix/...`
  Expected: PASS.

- [x] **Step 6: Write failing tests for `internal/config`**
  In `internal/config/config_test.go`, write:
  - `TestLoad_GeneratesAndPersistsKeys`: loads into temp dir, asserts `APIKey` starts with `m2a_`, `AdminKey` starts with `m2a_adm_`, `Host == "127.0.0.1"`, `Port == 18610`, `MediaRetentionDays == 7`, and reloading returns identical persisted keys.
  - `TestLoad_RejectsNonLoopbackWithoutTLS`: sets `MUSE_HOST=0.0.0.0` without `MUSE_TLS_CERT`/`MUSE_TLS_KEY` -> asserts `Load` returns an explicit TLS requirement error.
  - `TestLoad_AllowsNonLoopbackWithTLS`: sets `MUSE_HOST=0.0.0.0` with `MUSE_TLS_CERT` and `MUSE_TLS_KEY` -> succeeds cleanly.
  - `TestLoad_EnvOverridesPersistedAndDotEnv`: sets `.env` and `os.Setenv("MUSE_PORT", "19000")` and asserts env var wins.
  - `TestResolveModel_ChatCodeAndImageModes`: asserts `"muse-code"`, `"claude-sonnet-4"`, `"gpt-5"` -> `ModeCode`; `"muse-chat"`, `"gpt-4o"`, unknown name -> `ModeChat`; `"muse-image"`, `"dall-e-3"` -> `ModeImage`.

- [x] **Step 7: Run `internal/config` tests to verify failure**
  Run: `go test ./internal/config/...`
  Expected: FAIL.

- [x] **Step 8: Implement `internal/config/config.go`**
  Implement `.env` loader (without overwriting existing process env), `data/config.json` atomic persistence (`0600`), crypto-random key generation, enforces `127.0.0.1` default host and `IsLoopbackHost` validation requiring `TLSCertFile` + `TLSKeyFile` on any non-loopback bind, and env var overrides (`MUSE_HOST`, `MUSE_PORT`, `MUSE_TLS_CERT`, `MUSE_TLS_KEY`, `MUSE_DATA_DIR`, `MUSE_PUBLIC_BASE`, `MUSE_API_KEY`, `MUSE_ADMIN_KEY`, `MUSE_KEEPALIVE_INTERVAL`, `MUSE_POLL_INTERVAL`, `MUSE_CHAT_TIMEOUT`, `MUSE_IMAGE_TIMEOUT`, `MUSE_SESSION_IDLE_TTL`, `MUSE_MAX_THREAD_TURNS`, `MUSE_MEDIA_RETENTION_DAYS`), and `ResolveModel` / `AllModels`.

- [x] **Step 9: Run `internal/config` tests and commit**
  Run: `go test -v ./internal/dnsfix/... ./internal/config/...`
  Expected: PASS.
  ```bash
  git add go.mod .gitignore docs/ARCHITECTURE.md internal/dnsfix internal/config
  git commit -m "feat: scaffold project with Termux DNS resolver and config"
  ```

---

### Task 2: Atomic Storage, Request Ring-Log, Response Lineage, and Media Manager

**Files:**
- Create: `internal/store/store.go`, `internal/store/store_test.go`
- Create: `internal/media/media.go`, `internal/media/media_test.go`
- Modify: `docs/ARCHITECTURE.md`

**Interfaces:**
- Produces (`internal/store`):
  - `type AccountState struct { Cookies map[string]string; CookieExpires map[string]int64; NodeID string; VMID string; VMState string; SessionStatus string; LastRenewedAt time.Time; LastExtSyncAt time.Time; LastError string }`
  - `type SessionRecord struct { ID string; Scope string; MuseSessionID string; Title string; Mode string; TopInstructionsHash string; SchemaHash string; InFlight bool; Tainted bool; Turns []TurnRecord; UpdatedAt time.Time }`
  - `type TurnRecord struct { Role string; Text string; ToolCallID string; ToolCallsRaw string }`
  - `type ResponseRecord struct { ID string; SessionScope string; MuseSessionID string; Mode string; TopInstructionsHash string; Turns []TurnRecord; CreatedAt time.Time }`
  - `type RequestLog struct { ID string; Timestamp time.Time; Path string; Model string; Mode string; SessionKey string; Status int; LatencyMs int64; ToolCalls int; Repaired bool; Retried bool; Error string; Detail *RequestDetail }`
  - `type RequestDetail struct { PromptPreview string; RawReply string; ParsedTools []string }`
  - `type SessionStore interface { Sessions() []SessionRecord; SaveSessions(list []SessionRecord) error }` (implemented by `*Store`, allowing write-failure fault injection in tests)
  - `type Store struct { ... }`
  - `func Open(dataDir string, maxLogs int) (*Store, error)`
  - `func (s *Store) Account() AccountState`
  - `func (s *Store) SaveAccount(st AccountState) error`
  - `func (s *Store) Sessions() []SessionRecord`
  - `func (s *Store) SaveSessions(list []SessionRecord) error`
  - `func (s *Store) SaveResponse(rec ResponseRecord) error`
  - `func (s *Store) GetResponse(id string) (ResponseRecord, bool)`
  - `func (s *Store) AppendLog(entry RequestLog) error`
  - `func (s *Store) ListLogs(limit int) ([]RequestLog, error)`
- Produces (`internal/media`):
  - `type MediaItem struct { Name string; MIME string; Bytes int64; CreatedAt time.Time }`
  - `type Manager struct { ... }`
  - `func NewManager(mediaDir string, retention time.Duration) (*Manager, error)`
  - `func (m *Manager) Save(data []byte, mime string) (MediaItem, error)`
  - `func (m *Manager) ResolvePath(name string) (string, error)`
  - `func (m *Manager) List() ([]MediaItem, error)`
  - `func (m *Manager) Delete(name string) error`
  - `func (m *Manager) PruneExpired(now time.Time) (int, error)`
  - `func PublicURL(r *http.Request, publicBase, filename string) string`

- [x] **Step 1: Write failing tests for `internal/store`**
  In `internal/store/store_test.go`:
  - `TestStore_AccountPermissionsAndAtomicSave`: saves `AccountState` with `hatch_sess`, checks file mode is `0600`, reloads from disk and verifies equality.
  - `TestStore_RingLogCapsAtMaxEntries`: initializes store with `maxLogs=5`, appends 8 `RequestLog` records, asserts `ListLogs(10)` returns newest 5 records in reverse-chronological order.
  - `TestStore_ResponsesLineageBoundedAndLookup`: saves 8 `ResponseRecord`s with `maxLogs=5`, verifies only newest 5 remain on disk (`data/responses.json`), `GetResponse` finds newest and returns `false` for evicted/missing ID.

- [x] **Step 2: Run `internal/store` tests to verify failure**
  Run: `go test ./internal/store/...`
  Expected: FAIL.

- [x] **Step 3: Implement `internal/store/store.go`**
  Use `sync.RWMutex` + write-to-temp-then-rename (`os.CreateTemp` + `os.Chmod(0600)` + `os.Rename`) for `account.json`, `sessions.json`, and `responses.json` (bounded at `maxLogs`), and JSONL append with automatic truncation/rewrite when line count exceeds `maxLogs * 2` (returning newest `limit`). Auto-generate and persist a stable `NodeID` UUID if empty.

- [x] **Step 4: Run `internal/store` tests to verify pass**
  Run: `go test -v ./internal/store/...`
  Expected: PASS.

- [x] **Step 5: Write failing tests for `internal/media`**
  In `internal/media/media_test.go`:
  - `TestMedia_PathTraversalBlocked` (Review Focus): calls `ResolvePath("../secret.txt")`, `ResolvePath("a/b.png")`, `ResolvePath("")` -> expects error.
  - `TestMedia_SaveListPruneAndPublicURL`: saves PNG bytes -> verifies random `img_<hex>.png` filename, tests `PruneExpired` deletes files older than retention while keeping recent ones, and tests `PublicURL` with both explicit `publicBase` and `X-Forwarded-Proto` + `Host` headers.

- [x] **Step 6: Run `internal/media` tests to verify failure**
  Run: `go test ./internal/media/...`
  Expected: FAIL.

- [x] **Step 7: Implement `internal/media/media.go`**
  Implement safe filename validation (`^[a-zA-Z0-9._-]+$` and no `..` or path separators), MIME-to-extension mapping, atomic write, `PruneExpired`, and `PublicURL`.

- [x] **Step 8: Update `docs/ARCHITECTURE.md`, run tests, and commit**
  Run: `go test -v ./internal/store/... ./internal/media/...`
  Expected: PASS.
  ```bash
  git add internal/store internal/media docs/ARCHITECTURE.md
  git commit -m "feat: add atomic JSON/JSONL store, response lineage, and media manager"
  ```

---

### Task 3: Muse Protocol Assets & Dynamic Protobuf Framing

**Files:**
- Create: `internal/muse/assets/desc0.bin`, `internal/muse/assets/desc1.bin`, `internal/muse/assets/routes.json`, `internal/muse/assets/NOTICE`
- Create: `internal/muse/proto.go`, `internal/muse/proto_test.go`
- Modify: `go.mod`, `docs/ARCHITECTURE.md`

**Interfaces:**
- Produces (`internal/muse`):
  - `type Route struct { Method string; HTTP string; Path string; Service string; RequestBody string; RequestTimeoutMs int }`
  - `type Codec struct { ... }`
  - `func LoadCodec() (*Codec, error)`
  - `func (c *Codec) LookupRoute(method string) (Route, bool)`
  - `func (c *Codec) BuildTransportFrame(chunkID int64, serviceID int32, streamID int32, verb, path string, body []byte) ([]byte, error)`
  - `type Reassembler struct { ... }`
  - `func NewReassembler() *Reassembler`
  - `func (r *Reassembler) Feed(plaintext []byte) (*DecodedFrame, error)` (returns `nil, nil` while waiting for remaining chunks of a `chunk_id`)
  - `type DecodedFrame struct { StreamID int32; Kind string; Status int32; Headers map[string]string; Data []byte; EndBody bool; ResetCode int32; ResetReason string }`

- [x] **Step 1: Add MIT protocol assets from `nikships/muse-cli` and `google.golang.org/protobuf` dependency**
  Download `desc0.bin`, `desc1.bin`, `routes.json` (commit `e476cd8dcf8f43f1303da7cc590982073d4510ca` from `https://raw.githubusercontent.com/nikships/muse-cli/e476cd8dcf8f43f1303da7cc590982073d4510ca/src/muse_cli/`) into `internal/muse/assets/`, include MIT attribution in `internal/muse/assets/NOTICE`, and run `go get google.golang.org/protobuf@latest`.

- [x] **Step 2: Write failing tests in `internal/muse/proto_test.go`**
  - `TestLoadCodec_LoadsDescriptorsAndRoutes`: calls `LoadCodec()`, asserts `LookupRoute("chat.stream")` returns `POST /chat/stream`, `LookupRoute("chat.history")` returns `GET /chat/history`, and `LookupRoute("session.start")` exists.
  - `TestBuildTransportFrame_RoundTripResponse`: constructs a dynamic `ServiceResponse` wrapping a `ServiceFrame` (`stream_id=7`, `response.status=200`, `body="hello"`, `end_body=true`), feeds serialized `NoiseTransportFrame` to `Reassembler.Feed`, asserts `DecodedFrame` matches.
  - `TestReassembler_InterleavedChunks` (Review Focus): splits two `ServiceResponse` payloads across 3 chunks each (`chunk_id=101` and `chunk_id=202`) and feeds them interleaved (`101[0], 202[0], 101[2], 202[1], 101[1], 202[2]`); asserts `Feed` returns `nil` until each `chunk_id` completes and then returns the exact reassembled `DecodedFrame`s without mixing chunks.

- [x] **Step 3: Run tests to verify failure**
  Run: `go test ./internal/muse/...`
  Expected: FAIL.

- [x] **Step 4: Implement `internal/muse/proto.go`**
  Embed `assets/desc0.bin`, `assets/desc1.bin`, and `assets/routes.json` via `go:embed`. Parse `descriptorpb.FileDescriptorProto` into `protodesc.NewFiles` -> `dynamicpb.NewTypes` to resolve `ingress_rev_proxy.NoiseTransportFrame`, `hatch.noise.ServiceRequest`, `hatch.noise.ServiceResponse`, `hatch.noise.ServiceFrame`, `hatch.noise.ApplicationRequest`, and implement `BuildTransportFrame` and `Reassembler` (map of `chunk_id -> map[int32][]byte`).

- [x] **Step 5: Update `docs/ARCHITECTURE.md`, run tests, and commit**
  Run: `go test -v ./internal/muse/...`
  Expected: PASS.
  ```bash
  git add go.mod go.sum internal/muse/assets internal/muse/proto.go internal/muse/proto_test.go docs/ARCHITECTURE.md
  git commit -m "feat: add dynamic protobuf codec and multi-chunk frame reassembler"
  ```

---

### Task 4: Muse Auth Bootstrap, Noise-XX Transport, Operations, and FIFO Worker

**Files:**
- Create: `internal/muse/client.go` (interface, sentinel errors, domain types)
- Create: `internal/muse/auth.go`, `internal/muse/auth_test.go`
- Create: `internal/muse/noise.go`, `internal/muse/noise_test.go`
- Create: `internal/muse/session_ops.go`, `internal/muse/session_ops_test.go`
- Create: `internal/muse/worker.go`, `internal/muse/worker_test.go`
- Modify: `go.mod`, `docs/ARCHITECTURE.md`

**Interfaces:**
- Produces (`internal/muse`):
  - `var ErrAuthRejected = errors.New(...)`, `var ErrVMUnavailable = errors.New(...)`, `var ErrUploadUnsupported = errors.New(...)`, `var ErrPossiblyDispatched = errors.New(...)`
  - `type Client interface` with methods:
    - `Status() StatusSnapshot`
    - `UpdateCookies(ctx context.Context, cookies map[string]string, expires map[string]int64, fromExtension bool) (StatusSnapshot, error)`
    - `RenewAndWake(ctx context.Context) (StatusSnapshot, error)`
    - `TestConnection(ctx context.Context) (StatusSnapshot, error)` (verifies `/api/session` + Noise tunnel + `chat.history` `limit=1` without spending chat quota)
    - `StartSideChat(ctx context.Context, title string) (string, error)`
    - `DeleteSideChat(ctx context.Context, sessionID string) error`
    - `SendChat(ctx context.Context, sessionID string, prompt string, onBeforeSend func() error, onDelta func(text string, final bool)) (ChatResult, error)` (`onBeforeSend` runs after baseline `chat.history` read succeeds and strictly **before** writing `chat.stream` to the socket; if `onBeforeSend` returns an error, `chat.stream` is NOT sent)
    - `GenerateImage(ctx context.Context, sessionID string, prompt string, onBeforeSend func() error) (ImageResult, error)`
    - `UploadWorkspaceFile(ctx context.Context, path string, data []byte) error`
    - `Close() error`
  - `type ChatResult struct { MessageID string; Seq int64; Text string }`
  - `type ImageResult struct { Data []byte; MIME string; Width int; Height int; Caption string }`
  - `type StatusSnapshot struct { Connected bool; HasCookies bool; CookieExpireAt int64; VMID string; VMState string; SessionStatus string; LastRenewedAt time.Time; LastExtSyncAt time.Time; QueueDepth int; LastError string }`
  - `func ParseCookiesInput(raw json.RawMessage) (map[string]string, map[string]int64, error)` (handles `Cookie: a=1; b=2`, `{"cookies":{...}}`, flat `{"a":"1"}`, and EditThisCookie JSON array)
  - `func NewDirectClient(cfg *config.Config, st *store.Store) (*DirectClient, error)`

- [x] **Step 1: Add `utls`, `gorilla/websocket`, and `flynn/noise` dependencies**
  Run: `go get github.com/refraction-networking/utls@latest github.com/gorilla/websocket@latest github.com/flynn/noise@latest`

- [x] **Step 2: Write failing tests for cookie parsing & auth rotation (`internal/muse/auth_test.go`)**
  - `TestParseCookiesInput_AllFormats`: verifies raw header string `"Cookie: hatch_sess=abc; __Host-x=1"`, dict JSON `{"cookies":{"hatch_sess":"abc"}}`, and EditThisCookie JSON array `[{"name":"hatch_sess","value":"abc","expirationDate":1893456000}]` (ignoring empty values and returning `ErrAuthRejected` when `hatch_sess` is missing).
  - `TestAuthClient_RenewSessionAndWakeVM`: uses `httptest.NewTLSServer` mock upstream returning `/api/session` with `Set-Cookie` rotation and `vm_state: "SLEEPING"`, followed by `POST /api/hatch/vm/wake` and poll returning `vm_state: "RUNNING"`, verifying rotated cookies and `Sec-Fetch-*` headers on POSTs.

- [x] **Step 3: Implement `internal/muse/client.go` and `internal/muse/auth.go`**
  Implement `Client` interface, sentinel errors (`ErrAuthRejected`, `ErrVMUnavailable`, `ErrUploadUnsupported`, `ErrPossiblyDispatched`), `ParseCookiesInput`, and Chrome-TLS HTTP client using `utls.HelloChrome_Auto` (`NextProtos: []string{"http/1.1"}`) for `/api/auth/check`, `/api/session`, `/api/hatch/token`, `/api/hatch/vm/wake`. Allow injecting base URL and TLS config in tests.

- [x] **Step 4: Run auth tests to verify pass**
  Run: `go test -v ./internal/muse/... -run 'TestParseCookiesInput|TestAuthClient'`
  Expected: PASS.

- [x] **Step 5: Write failing tests for Noise-XX handshake & framing (`internal/muse/noise_test.go`)**
  - `TestNoiseConn_HandshakeAndRPC`: creates an in-process `httptest` WebSocket responder implementing `Noise_XX_25519_AESGCM_SHA256` (using `flynn/noise`) + `ServiceResponse`, connects with `DialNoise`, invokes `CallJSON("chat.history", ...)`, asserts encrypted round-trip succeeds and concurrent sends/reads remain serialized.
  - `TestNoiseConn_DialRetries502And503`: simulates initial HTTP 502 then 101 WebSocket upgrade, asserts retry succeeds cleanly.

- [x] **Step 6: Implement `internal/muse/noise.go`**
  Implement `DialNoise` (using `gorilla/websocket` `Dialer{NetDialTLSContext: ...}` with `utls` forcing ALPN `http/1.1` + retry on 502/503/504), `Noise_XX_25519_AESGCM_SHA256` 3-message handshake with ephemeral X25519 static key, `SendRequest`, `ReadFrame` (with `Reassembler`), and serialized `CallJSON` / `DownloadBinary` / `OpenFireAndForget`.

- [x] **Step 7: Write failing tests for `session_ops.go` and `worker.go` (`internal/muse/session_ops_test.go`, `internal/muse/worker_test.go`)**
  - `TestSendChat_FiltersProactivePushesAndPollsHistory`: simulates `chat.history` returning baseline `seq=10`, then an unrelated push with `reply_to_message_id != ""` at `seq=11`, then growing draft `seq=12` (`status=""`), then final `seq=12` (`status="completed"`), verifying `onBeforeSend` fires after baseline read and before `chat.stream`, deltas emit, and `seq=11` is ignored.
  - `TestSendChat_OnBeforeSendErrorAbortsBeforeWrite`: `onBeforeSend` returns disk error -> asserts `chat.stream` is NEVER written to the mock transport.
  - `TestGenerateImage_WaitsPastTextReplyForPresentation`: simulates Poll 1 returning `seq=20` finished `message.assistant` (`status="completed"`, text `"Creating image..."`) with no presentation yet, and Poll 2 returning `seq=21` `delta.presentation` (`kind:"image"`, `data.images[0].variants.original`); asserts `GenerateImage` does NOT exit on `seq=20` and downloads the image from `seq=21`.
  - `TestGenerateImage_FailsCleanlyAfterGraceWithoutPresentation`: simulates finished text-only refusal at `seq=30` and no `delta.presentation` through grace window, asserts explicit error returned.
  - `TestWorker_CancelReleasesQueueAndSendsCancel` (Review Focus): submits Request A with a cancellable `ctx` and Request B right behind it; cancels Request A mid-poll, asserts `chat.cancel` was sent for Request A's session, Request A returns `context.Canceled`, and Request B immediately starts and succeeds.
  - `TestWorker_AutoReconnectsOnlyBeforeSendWrite`: drops the mock Noise connection during baseline `chat.history` (pre-`onBeforeSend`) -> verifies worker reconnects and succeeds without calling `onBeforeSend` twice.
  - `TestWorker_NoAutoReplayWhenSendWriteFails` (Review Focus): simulates mock upstream receiving `chat.stream` bytes and dropping the connection right before confirmation/echo; asserts `onBeforeSend` ran once, `worker` does NOT auto-replay `chat.stream` a second time, and returns an error wrapping `ErrPossiblyDispatched`.

- [x] **Step 8: Implement `internal/muse/session_ops.go` and `internal/muse/worker.go`**
  Implement `StartSideChat`, `DeleteSideChat`, `SendChat` (reads baseline -> calls `onBeforeSend()` -> writes `chat.stream`; any error after `onBeforeSend()` succeeds wraps `ErrPossiblyDispatched` and is NEVER replayed; filters `event_name == "message.assistant"` + empty `reply_to_message_id`, polls every `cfg.PollInterval`, handles `egress.approval.decide` and `chat.cancel`), `GenerateImage` (invokes `onBeforeSend()` prior to `chat.stream`, separate presentation loop inspecting both `message.assistant` and `delta.presentation` with post-text grace window, downloading `/media/raw/...`), experimental `UploadWorkspaceFile` (`POST /fs/write`, mapping non-2xx/unsupported status to `ErrUploadUnsupported`), and `DirectClient` single-worker FIFO queue + 15-minute keepalive goroutine.

- [x] **Step 9: Update `docs/ARCHITECTURE.md`, run tests, and commit**
  Run: `go test -v ./internal/muse/...`
  Expected: PASS.
  ```bash
  git add go.mod go.sum internal/muse docs/ARCHITECTURE.md
  git commit -m "feat: implement Muse auth, Noise-XX transport, operations, and FIFO worker"
  ```

---

### Task 5: Atomic Turn Lock, Scoped Side-Chat Registry, Crash-Safe In-Flight State, and Invalidation

**Files:**
- Create: `internal/session/manager.go`, `internal/session/manager_test.go`
- Modify: `docs/ARCHITECTURE.md`

**Interfaces:**
- Consumes: `internal/store.SessionStore`, `internal/muse.Client`
- Produces (`internal/session`):
  - `type Turn struct { Role string; Text string; ToolCallID string; ToolCallsRaw string }`
  - `type Resolution struct { SessionID string; Scope string; MuseSessionID string; IsNew bool; DeltaTurns []Turn; NeedsSchema bool }`
  - `type Manager struct { ... }`
  - `func NewManager(st store.SessionStore, client muse.Client, maxTurns int, idleTTL time.Duration) (*Manager, error)` (retires any `InFlight=true` leftover records as `Tainted=true, InFlight=false` on startup)
  - `func BuildScope(convHeader string, responseScope string, userField string) string` (`conv:...`, `user:...`, or `anon`)
  - `func HashText(s string) string`
  - `func (m *Manager) WithTurnLock(ctx context.Context, fn func(context.Context) error) error`
  - `func (m *Manager) Resolve(ctx context.Context, scope string, mode string, topInstructionsHash string, schemaHash string, turns []Turn) (Resolution, error)`
  - `func (m *Manager) BeginDispatch(res Resolution, mode string, topInstructionsHash string, schemaHash string) error`
  - `func (m *Manager) Commit(res Resolution, mode string, topInstructionsHash string, schemaHash string, fullTurns []Turn) error`
  - `func (m *Manager) Invalidate(res Resolution) error`
  - `func (m *Manager) List() []store.SessionRecord`
  - `func (m *Manager) Delete(ctx context.Context, idOrMuseSessionID string) error`
  - `func (m *Manager) SweepIdle(ctx context.Context) (int, error)`

- [ ] **Step 1: Write failing tests in `internal/session/manager_test.go`**
  - `TestResolve_SameUserDifferentConversationsStayIsolated`: sends two unrelated conversations both with `scope="user:discord-42"` (`[hi]` -> `Commit([hi, a1])`, then `[write a poem]`): asserts two separate `MuseSessionID`s are created without mixing or overwriting each other, and follow-up `[hi, a1, next]` matches the first while `[write a poem, a2, more]` matches the second.
  - `TestResolve_ExplicitConvScopeRequiresPrefixAndInstructionsMatch`: sends Turn 1 with `scope="conv:tab1"`, `topInstructionsHash="h1"`, commits `[u1, a1]`; verifies `[u_different]` with same `scope="conv:tab1"` triggers fresh `StartSideChat` (`IsNew=true`), AND verifies `[u1, a1, u2]` with `topInstructionsHash="h2"` triggers fresh `StartSideChat` (`IsNew=true`) so baked instructions never leak across changed/omitted `instructions`.
  - `TestResolve_ReinjectsSchemaWhenToolsChangeAndBranchesAtMaxTurns`: asserts `NeedsSchema=true` when `schemaHash` changes on a valid prefix continuation; with `maxTurns=4`, commits a 2-turn conversation and verifies continuing with 3 turns (`len(turns) == maxTurns-1`) reuses the session (`IsNew=false`), continuing right at the boundary with 4 turns (`len(turns) == maxTurns`) branches to `IsNew=true`, jumping from 2 committed turns to 5 incoming turns (`len(turns) > maxTurns`) also branches to `IsNew=true`, and changing `mode` branches to `IsNew=true`.
  - `TestResolve_ImageModeAlwaysStartsFresh`: commits a `mode="image"` session, calls `Resolve` again with `mode="image"` and matching scope -> asserts `IsNew=true` (image sessions are never reused for continuation).
  - `TestManager_BeginDispatchAndRestartTaintsInFlight`: commits Turn 1 (`s1`), resolves Turn 2 onto `s1`, calls `BeginDispatch(res)`, verifies `InFlight == true` persisted on disk; simulates process restart by constructing a new `NewManager(st, ...)` on the same store -> asserts `s1` is automatically marked `Tainted == true, InFlight == false` and subsequent `Resolve` for `[u1, a1, u2_alt]` starts `s2`.
  - `TestManager_InvalidateRetiresInMemoryOnWriteFailureAndReturnsError`: injects failing `SaveSessions` into a mock `SessionStore` on `Invalidate(res)` -> asserts `Invalidate` returns the write error AND immediately marks `s1` `Tainted = true` in memory so the next `Resolve` in the same process spawns `s2`. Also tests `Commit` write failure returns `error` and retires `s1` in memory (`TestManager_CommitReturnsErrorAndRetiresOnWriteFailure`).
  - `TestManager_WithTurnLockSerializesAndRespectsCancel`: verifies two goroutines entering `WithTurnLock` execute sequentially (never overlapping) and a waiting goroutine aborts immediately when its `ctx` is cancelled.

- [ ] **Step 2: Run tests to verify failure**
  Run: `go test ./internal/session/...`
  Expected: FAIL.

- [ ] **Step 3: Implement `internal/session/manager.go`**
  Implement `NewManager` (scanning loaded `st.Sessions()` and converting any `InFlight == true` into `Tainted = true, InFlight = false` with `st.SaveSessions`), `WithTurnLock`, `BuildScope`, `HashText`, `Resolve` (never matching existing records when `mode == "image"`, returning a fresh `StartSideChat` immediately whenever `len(turns) >= maxTurns`, skipping `Tainted` and `InFlight` sessions, matching `Scope`, `Mode`, `TopInstructionsHash`, `len(turns) > len(r.Turns)` with `len(turns) < maxTurns`, and `turns[:len(r.Turns)] == r.Turns`), `BeginDispatch` (sets/persists `InFlight = true` before prompt send), `Commit` (sets `Turns`, clears `InFlight = false`, returns `st.SaveSessions` error and sets `Tainted = true` in memory if save fails), `Invalidate` (sets `Tainted = true, InFlight = false` in memory FIRST, then persists and returns any `st.SaveSessions` error), `Delete`, and `SweepIdle`.

- [ ] **Step 4: Update `docs/ARCHITECTURE.md`, run tests, and commit**
  Run: `go test -v ./internal/session/...`
  Expected: PASS.
  ```bash
  git add internal/session docs/ARCHITECTURE.md
  git commit -m "feat: add crash-safe in-flight turn tracking, turn lock, and invalidation"
  ```

---

### Task 6: Emulated Tool-Calling Engine (`chat` vs `code` Modes, Policy Validation, Repair, Retry, Smart Stream)

**Files:**
- Create: `internal/tools/prompt.go`
- Create: `internal/tools/repair.go`
- Create: `internal/tools/stream.go`
- Create: `internal/tools/engine.go`
- Create: `internal/tools/tools_test.go`
- Modify: `docs/ARCHITECTURE.md`

**Interfaces:**
- Produces (`internal/tools`):
  - `var ErrPolicyViolation = errors.New(...)`
  - `type ToolDef struct { Name string; Description string; Parameters map[string]any }`
  - `type ToolCall struct { ID string; Name string; Arguments string }`
  - `type ToolChoice struct { Mode string; ForcedName string }` (`"auto"`, `"none"`, `"required"`, `"function"`)
  - `type PromptOptions struct { Mode config.Mode; IsNewSession bool; TopInstructions string; SystemTurns []string; Tools []ToolDef; ToolChoice ToolChoice; ParallelToolCalls bool; IncludeTools bool; Turns []session.Turn }`
  - `func SchemaHash(tools []ToolDef) string`
  - `func BuildPrompt(opts PromptOptions) string`
  - `func ParseAndRepair(text string, tools []ToolDef, choice ToolChoice, parallel bool) (calls []ToolCall, remainingText string, repaired bool, err error)`
  - `func ValidatePolicy(calls []ToolCall, remainingText string, choice ToolChoice, parallel bool) error`
  - `func NeedsCorrection(text string, calls []ToolCall, tools []ToolDef, choice ToolChoice, parallel bool, parseOrPolicyErr error) (correctionPrompt string, shouldRetry bool)`
  - `type StreamFilter struct { ... }`
  - `func NewStreamFilter(hasTools bool, choice ToolChoice, knownTools []string) *StreamFilter`
  - `func (f *StreamFilter) Push(delta string) (emitText string)`
  - `func (f *StreamFilter) Flush() (emitText string)`

- [ ] **Step 1: Write failing tests in `internal/tools/tools_test.go`**
  - `TestBuildPrompt_CodeVsChatFraming`: asserts `ModeCode` includes strict instruction forbidding Muse internal VM sandbox tools and enforcing `<muse_tool_call>` bridge output; `ModeChat` keeps Muse capabilities open while documenting tools; `IsNewSession=false` omits `<system_instructions>` and `IncludeTools=false` omits full schema block on follow-up turns.
  - `TestRepairJSON_ControlCharsAndTrailingCommas` (Review Focus): feeds `<muse_tool_call>{"name":"write_file","arguments":{"path":"a.go","content":"package main\nfunc main() {\n\tprintln(\"hi\")\n}",}}</muse_tool_call>` containing literal newlines/tabs inside `"content"` and trailing comma; asserts `repaired == true` and valid JSON arguments. Also tests single quotes, double-encoded string `arguments`, alias normalization (`bash` -> `terminal`), numeric coercion (`"42"` -> `42` when schema type is `integer`), and missing `required` field returning validation error.
  - `TestValidatePolicy_ForcedFunctionExactOneAndParallelFalse`:
    - `ForcedName="X"` with `[X]` -> valid (`nil`).
    - `ForcedName="X"` with `[X, Y]` or `[X, X]` or `[]` -> returns `ErrPolicyViolation`.
    - `parallel=false` with `[A, B]` under `auto` or `required` -> returns `ErrPolicyViolation`.
    - `parallel=false` with `[A]` (under `auto` or `required`) or `[]` (under `auto`) -> valid (`nil`).
    - `choice.Mode="none"` strips any calls and fails policy only if `remainingText == ""` when calls were stripped.
  - `TestNeedsCorrection_DoesNotRetryValidForcedCall`: calls `NeedsCorrection` with valid single `read_file` call under `ToolChoice{Mode:"required"}` and `ToolChoice{Mode:"function", ForcedName:"read_file"}` -> asserts `shouldRetry == false`; tests `ErrPolicyViolation` (`[X, X]`, `[A, B]` when `parallel=false`), parse error, and local-sandbox refusal with 0 calls -> asserts `shouldRetry == true` with targeted correction prompt.
  - `TestStreamFilter_SplitTagAndLessThanProse` (Review Focus): feeds chunks `"Checking files... if a < b "` -> `"then <muse_"` -> `"tool_call>{\"name\":\"read_file\"}</muse_tool_call>"`; asserts `"Checking files... if a < b then "` streams immediately while `<muse_tool_call>...` is held out of `emitText`, and `"<not_a_tool>"` flushes safely once falsified.
  - `TestStreamFilter_BuffersCandidateJSONFenceAndFlushesCodeFence`: feeds `"Intro\n```go\nfmt.Println(1)\n```\n"` -> asserts `go` block flushes immediately once `"go"` tag is seen; feeds `"Intro\n```json\n{\"name\":\"read_file\"}\n```"` -> asserts ` ```json...``` ` stays buffered out of streamed `emitText` (and when `ToolChoice` is `required`/`function`, `StreamFilter` buffers all output until validation).

- [ ] **Step 2: Run tests to verify failure**
  Run: `go test ./internal/tools/...`
  Expected: FAIL.

- [ ] **Step 3: Implement `prompt.go`, `repair.go`, `stream.go`, and `engine.go`**
  - `prompt.go`: `SchemaHash`, `BuildPrompt` (respecting `ParallelToolCalls` instruction hint when `false`).
  - `repair.go`: block extractor (`<muse_tool_call>`, fallback `<tool_call>`, fallback fenced JSON matching known tool names), character-level state-machine JSON repair (escape unescaped `\n`, `\r`, `\t` inside double-quoted strings, strip trailing commas, safe single-quote repair), alias map, primitive schema type coercion, and `required` property check; calls `ValidatePolicy(calls, remainingText, choice, parallel)` at the end of `ParseAndRepair`.
  - `stream.go`: prefix-holding `StreamFilter` guarding `<muse_tool_call`, `<tool_call`, and candidate ` ```json` / ` ```\n{` fences (flushing non-JSON fences such as ` ```go` immediately; releasing closed ` ```json` fences that do not match `knownTools`, and suppressing speculative prose when `choice.Mode` is `"required"` or `"function"`).
  - `engine.go`: `ValidatePolicy` and `NeedsCorrection` checking `ErrPolicyViolation`, parse errors, and refusal phrases only when `len(calls) == 0`.

- [ ] **Step 4: Update `docs/ARCHITECTURE.md`, run tests, and commit**
  Run: `go test -v ./internal/tools/...`
  Expected: PASS.
  ```bash
  git add internal/tools docs/ARCHITECTURE.md
  git commit -m "feat: add chat/code tool engine with strict policy check, repair, and stream filter"
  ```

---

### Task 7: OpenAI HTTP API & Admin API Handlers

**Files:**
- Create: `internal/api/auth.go`, `internal/api/openai_types.go`, `internal/api/chat.go`, `internal/api/responses.go`, `internal/api/images.go`, `internal/api/admin.go`, `internal/api/router.go`
- Create: `internal/api/api_test.go`
- Modify: `docs/ARCHITECTURE.md`

**Interfaces:**
- Consumes: `internal/config`, `internal/store`, `internal/muse.Client`, `internal/session.Manager`, `internal/tools`, `internal/media.Manager`
- Produces (`internal/api`):
  - `type ServerDeps struct { Config *config.Config; Store *store.Store; Client muse.Client; Sessions *session.Manager; Media *media.Manager; DashboardFS fs.FS; ExtensionZip []byte }`
  - `func NewHandler(deps ServerDeps) http.Handler`

- [ ] **Step 1: Write failing tests in `internal/api/api_test.go`**
  Using a fake `muse.Client` implementing `muse.Client` and injectable `store.SessionStore`:
  - `TestAuth_RejectsQueryKey` (Review Focus): `GET /admin/logs?key=<admin>` returns `401`; `Authorization: Bearer <admin>` over loopback (`RemoteAddr="127.0.0.1:12345"`) or TLS returns `200`; `Authorization: Bearer <api>` passes `/v1/*` and gets `403`/`401` on `/admin/*`.
  - `TestAuth_AdminRejectsRemoteCleartextHTTP` (Review Focus): `GET /admin/logs` with valid `X-Admin-Key` over non-loopback cleartext HTTP (`RemoteAddr="192.168.1.50:54321"`, `TLS=nil`) returns `403`; loopback `RemoteAddr="127.0.0.1:12345"` with `X-Forwarded-Proto: "http"` returns `403`; both `r.TLS != nil` and loopback with `X-Forwarded-Proto: "https"` return `200`.
  - `TestChatCompletions_ConcurrentSamePrefixBranchesCleanly`: commits `[u1, a1]` on `s1`, then fires two concurrent requests with `[u1, a1, u2_a]` and `[u1, a1, u2_b]` while fake `SendChat` blocks briefly on a gate: asserts the turn lock serializes them, request 1 continues `s1`, and request 2 sees the committed turns and spawns a new `StartSideChat` (`s2`) instead of corrupting `s1`.
  - `TestChatCompletions_DisconnectDuringSendInvalidatesAndNeverReplays` (Review Focus): Turn 1 commits `[u1, a1]` on `s1`. Turn 2 invokes `onBeforeSend` (`BeginDispatch` persists `InFlight=true`), then simulated upstream disconnects right after `chat.stream` write (`ErrPossiblyDispatched`); asserts prompt is sent ONLY ONCE (no auto-replay), HTTP `502` is returned, `s1` is invalidated, and Turn 3 (`[u1, a1, u2_alt]`) spawns `s2`.
  - `TestChatCompletions_FailedRetryInvalidatesSideChat`: Turn 1 commits `[u1, a1]` on `s1`; Turn 2 (`[u1, a1, u2]`) fails validation pre-header on both attempt 1 and retry 2 -> returns HTTP `502` without committing/emitting invalid calls; Turn 3 (`[u1, a1, u2_alt]`) spawns a new `StartSideChat` (`s2`).
  - `TestChatCompletions_PostDispatchCancelInvalidatesSideChat` (Review Focus): Turn 1 commits `[u1, a1]` on `s1`; Turn 2 triggers `onBeforeSend` and client cancels mid-poll -> calls `Invalidate`; Turn 3 (`[u1, a1, u2_alt]`) spawns `s2`.
  - `TestChatCompletions_PolicyViolationFailsCleanlyAfterRetry`: model returns `[X, Y]` when `ForcedName="X"` (and also tests `[A, B]` when `parallel_tool_calls=false`) on both attempt 1 and retry 2 -> returns HTTP `502`, emits zero `tool_calls`, and invalidates side chat.
  - `TestChatCompletions_SSEErrorEventAfterProseFlushed` (Review Focus): in `stream: true` with `tool_choice: "auto"`, fake `SendChat` streams prose `"Checking..."` (flushing HTTP `200` headers + SSE prose chunk) followed by broken `<muse_tool_call>` on both attempt 1 and retry 2; asserts stream emits terminal SSE error event (`"error":{"code":"tool_validation_failed"...}`), emits NO `delta.tool_calls`, NO `finish_reason`, NO `[DONE]`, and invalidates `s1`.
  - `TestChatCompletions_PersistenceErrorReportedAndSessionRetired`: injects `SaveSessions` write failure on `Commit` / `Invalidate` -> verifies non-200 failure is surfaced when headers not yet sent (or SSE error event after flush) and `s1` stays retired in memory.
  - `TestChatCompletions_StreamingProseAndToolCallsWithRetry`: tests SSE streaming emits prose delta before `<muse_tool_call>`, triggers 1x internal correction retry when fake `muse.Client` omits a required arg on attempt 1, emits OpenAI `delta.tool_calls` + `finish_reason: "tool_calls"` + `[DONE]`, and commits once after final success.
  - `TestResponsesAPI_InstructionsNotInheritedAndDeveloperHistoryPreserved`: sends Turn 1 `POST /v1/responses` with `instructions: "Be terse"` + `input: [{"role":"developer","content":"Use metric"},{"role":"user","content":"Hi"}]` -> gets `resp_1`. Sends Turn 2 with `previous_response_id: resp_1` and NO `instructions` -> asserts Turn 2 rebuilds a fresh side chat containing `Use metric` in `developer` history and **NO** `"Be terse"`. Sends Turn 3 with `previous_response_id: resp_1` AND identical `instructions: "Be terse"` -> asserts Turn 3 continues `s1` via delta without rebuild. Also tests unknown `previous_response_id: "resp_missing"` returning HTTP `400` (`previous_response_not_found`), SSE event sequence (`response.created`, `response.output_item.added`, `response.output_text.delta` / `response.function_call_arguments.delta`, `response.completed`), and `event: error` + `event: response.failed` if post-prose failure occurs.
  - `TestImagesGenerations_URLAndB64`: tests `POST /v1/images/generations` (`url` and `b64_json`), verifies `GET /v1/media/{name}` serves bytes without Bearer header, asserts the stored image `SessionRecord` has `InFlight == false && Tainted == false` after completion, and constructs a fresh `session.NewManager` to verify restart keeps `Tainted == false`.
  - `TestImagesGenerations_FailureInvalidatesAndRetires`: simulates post-`BeginDispatch` upstream timeout/refusal -> verifies `Invalidate` persists `Tainted == true && InFlight == false`, returns HTTP `502`, and stays tainted after restart. Also verifies `TestImagesGenerations_CommitPersistenceErrorReturnsFailure` surfaces HTTP `500` and retires the record in memory when `Commit` write fails.
  - `TestImagesEdits_ExplicitErrorWhenUploadUnsupported`: simulates fake `UploadWorkspaceFile` returning `muse.ErrUploadUnsupported`, asserts `POST /v1/images/edits` returns HTTP `501` JSON OpenAI error rather than silently dropping the reference image.
  - `TestAdminCookiesAndSessions`: `POST /admin/account/cookies` updates store cookies, `POST /admin/account/test` triggers `TestConnection`, `GET /admin/extension.zip` returns non-empty ZIP bytes, `DELETE /admin/sessions/{id}` removes side chat.

- [ ] **Step 2: Run tests to verify failure**
  Run: `go test ./internal/api/...`
  Expected: FAIL.

- [ ] **Step 3: Implement `internal/api/*.go`**
  - `auth.go`: Bearer header middleware (`API_KEY` or `ADMIN_KEY` on `/v1/*`, strictly `ADMIN_KEY` via `Authorization: Bearer` or `X-Admin-Key` on `/admin/*`, explicit query-key rejection, plus transport security guard rejecting non-loopback `TLS == nil` requests and `X-Forwarded-Proto: http` downgraded proxy requests to `/admin/*` with HTTP `403`), OpenAI error JSON helper.
  - `chat.go` & `responses.go`: shared execution pipeline wrapped inside `sessions.WithTurnLock(ctx, ...)`:
    - `Resolve` -> `BuildPrompt` -> `client.SendChat(..., onBeforeSend: func() error { return sessions.BeginDispatch(...) })` -> `ParseAndRepair` + `ValidatePolicy` -> optional 1x `NeedsCorrection` retry (calling `BeginDispatch` again before retry send) -> `Commit` (or `Invalidate` on any post-`BeginDispatch` error/cancel/policy-fail) -> `SaveResponse` -> `AppendLog`.
    - Track `headersSent` (`sseStarted`): defer writing HTTP `200` headers for SSE until the first prose/event delta is ready to flush! If an error occurs while `sseStarted == false`, return HTTP `502`/`500` JSON error; if `sseStarted == true`, emit terminal SSE error event (`data: {"error":...}` for Chat Completions; `event: error` + `event: response.failed` for Responses API) and close without `[DONE]` / `response.completed`.
  - `images.go`: handles `/v1/images/generations`, `/v1/images/edits` (multipart parse + experimental `/fs/write` probe before `BeginDispatch`, returning explicit HTTP `501` and retiring any unused fresh side chat if `ErrUploadUnsupported`), and `/v1/media/{name}`. Both generation and edit turns execute inside `sessions.WithTurnLock`: `Resolve` (`mode="image"`, always fresh side chat) -> `GenerateImage(..., onBeforeSend: BeginDispatch)` -> `media.Save` -> **`sessions.Commit` on success** (clearing `InFlight=false, Tainted=false`, surfacing HTTP `500` if disk commit fails) or **`sessions.Invalidate(res)` on failure** (returning HTTP `502`/`500`).
  - `admin.go` & `router.go`: `/healthz`, `/readyz`, `/v1/models`, `/admin/*`, and `/dashboard` static mount using Go 1.22 `http.ServeMux`.

- [ ] **Step 4: Update `docs/ARCHITECTURE.md`, run tests, and commit**
  Run: `go test -v ./internal/api/...`
  Expected: PASS.
  ```bash
  git add internal/api docs/ARCHITECTURE.md
  git commit -m "feat: implement OpenAI chat, responses, images, and admin HTTP handlers"
  ```

---

### Task 8: Embedded Web Dashboard (Option A) and Chrome Extension (MV3)

**Files:**
- Create: `web/embed.go`, `web/embed_test.go`
- Create: `web/dashboard/index.html`, `web/dashboard/app.js`, `web/dashboard/style.css`
- Create: `web/extension/manifest.json`, `web/extension/background.js`, `web/extension/popup.html`, `web/extension/popup.js`, `web/extension/README.md`
- Modify: `docs/ARCHITECTURE.md`

**Interfaces:**
- Produces (`web`):
  - `func DashboardFS() (fs.FS, error)`
  - `func ExtensionZipBytes() ([]byte, error)` (builds valid in-memory ZIP from embedded `web/extension/` files)

- [ ] **Step 1: Write failing test `web/embed_test.go`**
  - `TestWebAssets_DashboardAndExtensionZip`: asserts `DashboardFS()` opens `index.html`, `ExtensionZipBytes()` returns a valid `archive/zip` readable archive containing `manifest.json`, `background.js`, `popup.html`, and `popup.js`, verifies `manifest.json` declares `manifest_version: 3`, `permissions: ["cookies", "storage", "alarms"]`, `host_permissions: ["https://muse.ai/*"]`, and `optional_host_permissions: ["https://*/*", "http://127.0.0.1/*", "http://localhost/*"]` (asserting `"http://*/*"` is absent), and asserts `background.js` and `popup.js` validate `https:` or loopback (`127.0.0.1`/`localhost`) URLs via `isAllowedGatewayURL`.

- [ ] **Step 2: Run test to verify failure**
  Run: `go test ./web/...`
  Expected: FAIL.

- [ ] **Step 3: Build Option A Compact Tabbed Dashboard (`web/dashboard/`)**
  Implement clean vanilla HTML/CSS/JS SPA (responsive for PC browser and narrow `scrcpy`):
  - Header bar: VM / Noise connection status badge, Extension last sync timestamp, Admin Key login modal (stored in `localStorage`, sent via `X-Admin-Key` header).
  - 5 tabs:
    1. **Overview & Akun**: status details, Wake / Renew / Test buttons, manual cookie paste box, endpoint URL copy, `chat` vs `code` model mapping list, API Key copy & rotate button.
    2. **Side Chats**: active side chat table (session ID, scope, mode, tainted flag, turn count, updated time, delete button).
    3. **Log & Tool Calls**: request log table with `repaired` / `retried` badges and clickable row detail drawer showing prompt preview, parsed tools, and raw reply.
    4. **Galeri Gambar**: generated image thumbnails (`/v1/media/{name}`), metadata, delete button.
    5. **Tester & Extension**: mini playground for Chat / Code Tool Test / Image Generation + Download Extension ZIP button and setup steps.

- [ ] **Step 4: Build Chrome Extension MV3 (`web/extension/`) and `web/embed.go`**
  - `manifest.json`: restricts `optional_host_permissions` to `["https://*/*", "http://127.0.0.1/*", "http://localhost/*"]` (`"http://*/*"` is never declared).
  - `background.js`: validates `isAllowedGatewayURL(gatewayUrl)` (`url.protocol === "https:"` or strict loopback `http://127.0.0.1` / `http://localhost`) before every fetch; runs debounced (5s) `chrome.cookies.onChanged` listener filtered to `muse.ai` auth cookies (`hatch_sess`, `hatch_native_auth_device`, `hatch_vml`, `hatch_gw`, `__Host-*`), plus `chrome.alarms` 30-minute periodic push via `chrome.cookies.getAll({url: "https://muse.ai"})` -> `POST <gatewayUrl>/admin/account/cookies` with `X-Admin-Key`.
  - `popup.html` + `popup.js`: inputs for `Gateway URL` (placeholder `https://your-host.ts.net` with note for `http://127.0.0.1:18610` via SSH/`adb forward`), `Admin Key`, `Auto-Sync` toggle; Save button validates `isAllowedGatewayURL` (rejecting non-loopback `http://` URLs with a clear error) BEFORE calling `chrome.permissions.request({origins: [origin + "/*"]})` and triggering immediate sync + status check.
  - `embed.go`: embeds `dashboard` and packs `extension` into deterministic ZIP bytes.

- [ ] **Step 5: Update `docs/ARCHITECTURE.md`, run tests, and commit**
  Run: `go test -v ./web/...`
  Expected: PASS.
  ```bash
  git add web docs/ARCHITECTURE.md
  git commit -m "feat: add Option A web dashboard and auto-sync MV3 Chrome extension"
  ```

---

### Task 9: Entrypoints, Termux Operational Scripts, Docs, and Cross-Build Verification

**Files:**
- Create: `cmd/muse-bridge/main.go`
- Create: `cmd/muse-smoke/main.go` (live smoke test CLI for verifying user cookies, Noise handshake, `chat`/`code` turns, text-to-image, and `/fs/write` probe)
- Create: `scripts/start.sh`, `scripts/stop.sh`, `scripts/termux-boot.sh`
- Create: `README.md`, `.env.example`
- Modify: `docs/ARCHITECTURE.md`

**Interfaces:**
- Consumes: all `internal/*` packages and `web`

- [ ] **Step 1: Implement `cmd/muse-bridge/main.go` and `cmd/muse-smoke/main.go`**
  - `cmd/muse-bridge/main.go`: thin entrypoint calling `dnsfix.InstallDefaultResolver`, `config.Load`, `store.Open`, `media.NewManager`, `muse.NewDirectClient`, `session.NewManager`, `api.NewHandler`, starts TLS (`srv.ListenAndServeTLS` when `TLSCertFile`/`TLSKeyFile` are set) or loopback `http.Server`, prints startup banner (listen addr, dashboard URL, first-run keys), starts background media cleanup + session idle sweep goroutines, and handles `SIGINT`/`SIGTERM` graceful shutdown.
  - `cmd/muse-smoke/main.go`: standalone CLI (`go run ./cmd/muse-smoke -cookies "..." [-probe-upload]`) for verifying live `muse.ai` bootstrap, Noise handshake, side chat, text-to-image download, and optional `/fs/write` upload test.

- [ ] **Step 2: Create Termux operational scripts and docs (`scripts/*.sh`, `.env.example`, `README.md`, `docs/ARCHITECTURE.md`)**
  - `scripts/start.sh`: acquires `termux-wake-lock` when present, builds if binary missing, launches `muse-bridge` in background writing to `data/gateway.log` + `data/muse-bridge.pid`.
  - `scripts/stop.sh`: stops PID cleanly and releases `termux-wake-unlock` when present.
  - `scripts/termux-boot.sh`: `~/.termux/boot/` template calling `scripts/start.sh`.
  - `README.md` & `.env.example`: Termux install (`pkg install golang resolv-conf termux-api`), build, headless `lyravein-sv-hp` setup (`127.0.0.1:18610` default + Tailscale Serve HTTPS / `MUSE_TLS_CERT`+`MUSE_TLS_KEY` / `ssh -L` & `adb forward` encrypted loopback tunnel guides warning never to pass credentials over plain LAN HTTP), PC Chrome Extension auto-sync setup, Discord bot & VS Code config examples (highlighting `muse-chat` vs `muse-code` models).

- [ ] **Step 3: Run full test suite, `go vet`, and Android/ARM64 cross-compile verification**
  Run:
  - `go test -race ./...`
  - `go vet ./...`
  - `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/muse-bridge-arm64 ./cmd/muse-bridge`
  - `CGO_ENABLED=0 GOOS=android GOARCH=arm64 go build -o /tmp/muse-bridge-android ./cmd/muse-bridge`
  - `go build -o /tmp/muse-smoke ./cmd/muse-smoke`
  Expected: All unit/contract tests PASS, `go vet` clean with zero warnings, and both `arm64` builds succeed with zero errors. (Remove `/tmp/muse-bridge-*` / `/tmp/muse-smoke` artifacts after verification.)

- [ ] **Step 4: Check file sizes against Modular Layout (<500 lines/file) and commit**
  Run: `wc -l cmd/**/*.go internal/**/*.go web/*.go web/dashboard/* web/extension/*`
  Expected: every Go source file is under ~500 lines and `docs/ARCHITECTURE.md` lists every module.
  ```bash
  git add cmd scripts README.md .env.example docs/ARCHITECTURE.md
  git commit -m "feat: wire main entrypoint, live smoke CLI, and Termux scripts"
  ```
