# muse-bridge

Lightweight, Pure-Go, single-account OpenAI-compatible HTTP gateway for `muse.ai`, built to run reliably on headless Android/Termux (`lyravein-sv-hp`) without Chromium, Python, or Rust dependencies (~25 to 45 MB RAM).

## Features

- **Direct Muse Protocol (`CGO_ENABLED=0`)**: Chrome TLS fingerprint (`utls`) + `Noise_XX_25519_AESGCM_SHA256` WebSocket + `dynamicpb` envelopes.
- **1-to-1 Side-Chat Isolation**: Never writes to your personal `main chat`; isolates each Discord or VS Code conversation inside `session.start` side chats with strict prefix + instructions verification and crash-safe `in_flight` invalidation.
- **Two Modes (`chat` vs `code`)**:
  - `code` (`muse-code`, `claude-sonnet-4`, `gpt-5`, `codex`): execution-bridge prompt preventing Muse VM sandbox confusion and enforcing `<muse_tool_call>`.
  - `chat` (`muse-chat`, `muse-spark`, `gpt-4o`): conversational assistant + optional client tools.
  - `image` (`muse-image`, `dall-e-3`, `gpt-image-1`): waits past the text bubble for `delta.presentation`, downloads over Noise, and serves `/v1/media/{filename}`.
- **OpenAI API Endpoints**: `/v1/models`, `/v1/chat/completions`, `/v1/responses` (with `previous_response_id`), `/v1/images/generations`, `/v1/images/edits` (best-effort; returns HTTP `501` if workspace upload is unsupported).
- **Dashboard & Auto-Sync MV3 Chrome Extension**: Embedded 5-tab console at `/dashboard/` + downloadable MV3 extension from `/admin/extension.zip`.

## Transport Security

By default `muse-bridge` listens strictly on `127.0.0.1:18610`. Never send cookies, `ADMIN_KEY`, or `API_KEY` over plain LAN HTTP. Connect from your PC using one of:

1. **Tailscale Serve (HTTPS)** on Termux:
   `tailscale serve --bg http://127.0.0.1:18610`
   Then open `https://<node>.ts.net/dashboard/` and enter that `https://...` URL in the Chrome extension.
2. **ADB USB Forward / SSH Tunnel** (great for broken-screen `lyravein-sv-hp` + `scrcpy`):
   `adb forward tcp:18610 tcp:18610` (or `ssh -N -L 18610:127.0.0.1:18610 user@phone`)
   Then use `http://127.0.0.1:18610` locally on your PC.
3. **Native HTTPS**: Set `MUSE_HOST=0.0.0.0`, `MUSE_TLS_CERT`, and `MUSE_TLS_KEY` (e.g., via `mkcert` trusted on your PC). Startup refuses non-loopback binds without TLS.

## Termux Quick Start

```bash
pkg update && pkg install -y golang resolv-conf termux-api git
git clone <repo-url> ~/muse-bridge && cd ~/muse-bridge
CGO_ENABLED=0 go build -o ./muse-bridge ./cmd/muse-bridge
./scripts/start.sh
tail -n 20 data/gateway.log
```

Copy the auto-generated `API_KEY` and `ADMIN_KEY` from `data/gateway.log` (or `data/config.json`), open the dashboard, then download and unpack the MV3 Chrome Extension from tab **Tester & Extension**.

## Live Protocol Verification

```bash
go run ./cmd/muse-smoke -cookies "Cookie: hatch_sess=..." -probe-upload
```

## Client Config Examples

- **VS Code Coding Agent** (`code` mode):
  - Base URL: `http://127.0.0.1:18610/v1` (via tunnel) or `https://<node>.ts.net/v1`
  - Model: `muse-code` (or `claude-sonnet-4` / `codex`)
  - API Key: `m2a_...`
- **Discord Bot** (`chat` + `image` mode):
  - Chat model: `muse-chat` (or `muse-spark`)
  - Image model: `muse-image`
  - Tip: Set `MUSE_PUBLIC_BASE=https://<node>.ts.net` so generated image URLs resolve publicly.
