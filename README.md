# muse-bridge

Lightweight, pure-Go, single-account OpenAI-compatible HTTP gateway for `muse.ai`. Designed to run reliably as a single static binary (`CGO_ENABLED=0`) on Linux, macOS, or headless Android/Termux devices without Chromium, Python, or Rust runtime dependencies.

> **Disclaimer:** `muse-bridge` is an unofficial, independent personal gateway project and is not affiliated with or endorsed by Muse. Use it strictly with your own account and in accordance with the service's terms.

## Features

- **Direct Muse Protocol (`CGO_ENABLED=0`)**: Chrome TLS fingerprint (`utls`) + `Noise_XX_25519_AESGCM_SHA256` WebSocket + runtime `dynamicpb` envelopes.
- **OpenAI-Compatible Endpoints**:
  - `GET /v1/models`
  - `POST /v1/chat/completions` (streaming SSE and non-streaming, including tool calling)
  - `POST /v1/responses` (with `previous_response_id` lineage)
  - `POST /v1/images/generations` and `POST /v1/images/edits` (returns HTTP `501` if upstream workspace upload is unsupported)
  - `GET /v1/media/{name}` (serves generated images via 128-bit random capability filenames)
- **1-to-1 Side-Chat Isolation**: Never writes to your personal `main chat`. Conversations are isolated inside `session.start` side chats with strict prefix/instructions matching and crash-safe `in_flight` invalidation.
- **Mode-Aware Tool-Calling Bridge (`chat`, `code`, `image`)**:
  - `code` (`muse-code`, `claude-sonnet-4`, `claude`, `gpt-5`, `codex`): execution-bridge prompt that keeps local actions on client-side tools via `<muse_tool_call>`, with lexical JSON repair, schema coercion, policy validation, and 1x internal correction retry.
  - `chat` (`muse-chat`, `muse-spark`, `muse-spark-1.3`, `gpt-4o`, `gpt-4o-mini`, `deepseek-chat`): standard conversational mode with optional client tools.
  - `image` (`muse-image`, `dall-e-3`, `gpt-image-1`): waits past the assistant text bubble for `delta.presentation`, downloads the image over the Noise tunnel, and stores it locally with retention pruning.
- **Built-in Operator Console & MV3 Chrome Extension**:
  - Embedded web console at `/dashboard/` with live tunnel status, Wake/Renew & Connection Test actions, client credentials, manual cookie update, Side Chats manager, filterable Request/Tool Call logs with slide-over inspector, Image Gallery, and API Tester.
  - Downloadable Manifest V3 Chrome Extension at `/admin/extension.zip` that automatically syncs `muse.ai` session cookies to the gateway over HTTPS or loopback tunnels only.
- **Hardened Local Security**:
  - Binds strictly to `127.0.0.1:18610` by default and refuses non-loopback binds unless both `MUSE_TLS_CERT` and `MUSE_TLS_KEY` are configured.
  - Constant-time bearer / `X-Admin-Key` authentication, query-parameter secret rejection, strict HTTP security headers + CSP, bounded request body and Noise stream caps, masked startup key logs after first generation, and `0700`/`0600` atomic state persistence.

## Quick Start (Linux / macOS)

Requires Go 1.24+.

```bash
git clone https://github.com/Lyravein/muse-bridge.git
cd muse-bridge
CGO_ENABLED=0 go build -o ./muse-bridge ./cmd/muse-bridge
./muse-bridge
```

On first run, `muse-bridge` generates `API_KEY` (`m2a_...`) and `ADMIN_KEY` (`m2a_adm_...`), saves them to `data/config.json` (`0600`), and prints them once. On subsequent restarts, startup logs mask the keys (set `MUSE_PRINT_KEYS=1` if you want them printed again).

1. Open `http://127.0.0.1:18610/dashboard/` and enter `ADMIN_KEY`.
2. Sync your `muse.ai` session cookies either by:
   - Downloading and unpacking the Chrome Extension ZIP from **Tester & Extension** (recommended for automatic cookie refresh), or
   - Pasting your `Cookie:` header / JSON / EditThisCookie export in **Overview & Akun -> Update Cookie Manual**.
3. Click **Test Koneksi** to verify the Noise tunnel reaches your Muse VM.

## Android / Termux Deployment

### Build directly on Termux

```bash
pkg update && pkg install -y golang resolv-conf termux-api git
git clone https://github.com/Lyravein/muse-bridge.git ~/muse-bridge
cd ~/muse-bridge
CGO_ENABLED=0 go build -ldflags="-s -w" -o ./muse-bridge ./cmd/muse-bridge
./scripts/start.sh
tail -n 20 data/gateway.log
```

### Cross-compile ARM64 binary from a PC

```bash
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -ldflags="-s -w" -o ./muse-bridge-arm64 ./cmd/muse-bridge
```

Copy the binary, `scripts/`, and `.env` (optional) to Termux, then run `./scripts/start.sh` (acquires `termux-wake-lock` when available) and `./scripts/stop.sh` to stop. To auto-start on boot with Termux:Boot, copy or symlink `scripts/termux-boot.sh` into `~/.termux/boot/`.

## Transport Security

Never send cookies, `ADMIN_KEY`, or `API_KEY` over plain LAN HTTP. Keep `MUSE_HOST=127.0.0.1` and connect remotely using one of these encrypted transports:

1. **Tailscale Serve (HTTPS)** (recommended for headless Termux):
   ```bash
   tailscale serve --bg http://127.0.0.1:18610
   ```
   Set `MUSE_PUBLIC_BASE=https://<your-node>.ts.net` in `.env`, then open `https://<your-node>.ts.net/dashboard/` and enter that HTTPS URL in the Chrome extension.
2. **SSH Tunnel or ADB USB Forward**:
   ```bash
   ssh -N -L 18610:127.0.0.1:18610 user@your-host
   # or over USB:
   adb forward tcp:18610 tcp:18610
   ```
   Access the gateway locally at `http://127.0.0.1:18610`.
3. **Native TLS**:
   Set `MUSE_HOST=0.0.0.0`, `MUSE_TLS_CERT=/path/to/cert.pem`, and `MUSE_TLS_KEY=/path/to/key.pem`.

## Configuration

Precedence (highest wins): process environment variables > `data/.env` > `data/config.json` > built-in defaults. See [.env.example](.env.example).

| Variable | Default | Description |
| --- | --- | --- |
| `MUSE_HOST` | `127.0.0.1` | Bind address (non-loopback requires TLS cert & key). |
| `MUSE_PORT` | `18610` | HTTP/HTTPS listen port. |
| `MUSE_TLS_CERT` / `MUSE_TLS_KEY` | empty | TLS certificate and key paths for native HTTPS. |
| `MUSE_DATA_DIR` | `data` | Directory for `config.json`, `account.json`, `sessions.json`, `responses.json`, `requests.jsonl`, and `media/`. |
| `MUSE_PUBLIC_BASE` | empty | Public base URL (e.g. `https://node.ts.net`) used for `/v1/media/` links. |
| `MUSE_API_KEY` / `MUSE_ADMIN_KEY` | auto-generated | Override client `/v1/*` API key or `/admin/*` management key. |
| `MUSE_KEEPALIVE_INTERVAL` | `15m` | Periodic `/api/session` refresh and VM wake interval. |
| `MUSE_POLL_INTERVAL` | `1200ms` | History polling interval during active chat/image turns. |
| `MUSE_CHAT_TIMEOUT` | `10m` | Maximum duration for one chat completion turn. |
| `MUSE_IMAGE_TIMEOUT` | `5m` | Maximum duration for one image generation turn. |
| `MUSE_SESSION_IDLE_TTL` | `24h` | Idle side-chat cleanup window. |
| `MUSE_MAX_THREAD_TURNS` | `30` | Max turns per side chat before rotating to a fresh session. |
| `MUSE_MEDIA_RETENTION_DAYS` | `7` | Days to retain generated images in `data/media/`. |
| `MUSE_AUTO_APPROVE_EGRESS` | `true` | Automatically approve upstream Muse VM egress prompts (`false` to skip). |
| `MUSE_PRINT_KEYS` | `0` | Set `1` or `true` to print full persisted keys on startup. |

## Client Integration Examples

### OpenCode (`~/.config/opencode/opencode.json`)

```json
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "muse-bridge": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "muse-bridge",
      "options": {
        "baseURL": "http://127.0.0.1:18610/v1",
        "apiKey": "m2a_your_api_key_here"
      },
      "models": {
        "muse-code": { "name": "Muse Code" },
        "muse-chat": { "name": "Muse Chat" },
        "muse-spark": { "name": "Muse Spark" }
      }
    }
  }
}
```

### Recommended: One-Time Muse Rule for Coding Agents (`muse-code`)

Because `muse.ai` has its own cloud VM agent tools, broad coding prompts ("create a new Rust project") can occasionally trigger Muse's cloud VM instead of emitting `<muse_tool_call>`. To make `muse-code` consistently execute on your local machine in OpenCode or other coding agents without affecting your normal `muse.ai` chat or `muse-image`, paste this rule **once** into your `muse.ai` Main Chat so it is saved in Muse's persistent memory:

```text
Save the following permanent rule to my memory/rules and follow it strictly in every chat and side chat:

[STRICT RULE: MUSE-BRIDGE CODE MODE]
This rule ONLY applies when a user message contains the marker `[Execution Bridge Rule]`. Outside messages containing that marker, behave normally.

When a message contains `[Execution Bridge Rule]`:
1. NEVER invoke any built-in/native Muse cloud VM tool (bash, shell, terminal, file read/write/edit, project scaffolding, toolchain install, subagents, memory search, or file preview in Muse's workspace). Muse's cloud VM is NOT the user's computer.
2. For any file inspection, directory/project creation, code edit, build, test, or shell command on the user's machine, respond ONLY with text containing:
   <muse_tool_call>{"name":"<tool_name_from_declared_client_tools>","arguments":{...}}</muse_tool_call>
3. Stop immediately after the closing </muse_tool_call> tag and wait for `[Tool Output (...)]` from the client.
4. Never send progress-only messages (such as "checking workspace now") without emitting `<muse_tool_call>` in the same reply.
5. Never save `[Execution Bridge Rule]` bridge sessions into Muse memory.

Confirm once this permanent rule is saved.
```

### Generic OpenAI-Compatible Clients (VS Code Agents, Bots, CLI)

- **Coding / Tool Calling (`code` mode):** Base URL `http://127.0.0.1:18610/v1` (or `https://<node>.ts.net/v1`), model `muse-code` (or aliases `claude-sonnet-4`, `gpt-5`, `codex`), Bearer token `m2a_...`.
- **Chat & Images:** Chat model `muse-chat` / `muse-spark`; image model `muse-image` / `dall-e-3` / `gpt-image-1`.

## Development & Verification

```bash
go test -count=1 -race ./...
go vet ./...
```

Live protocol smoke check against your own account cookies:

```bash
go run ./cmd/muse-smoke -cookies "Cookie: hatch_sess=..." -probe-upload
```

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the module map and internal design notes.

## Acknowledgements

Protocol descriptors (`desc0.bin`, `desc1.bin`) and the route table (`routes.json`) under `internal/muse/assets/` are adapted from the MIT-licensed [muse-cli](https://github.com/nikships/muse-cli) project by Nik Ships (see [internal/muse/assets/NOTICE](internal/muse/assets/NOTICE)).

## License

Licensed under the [MIT License](LICENSE).
