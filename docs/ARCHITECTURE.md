# muse-bridge Architecture

Single-account OpenAI-compatible gateway for muse.ai, Pure Go, targeting headless Termux.

## Packages

- `cmd/muse-bridge/`: Thin entrypoint; wires config, DNS fallback, store, upstream client, and HTTP server.
- `internal/dnsfix/`: Termux/Android DNS resolver helper; parses `$PREFIX/etc/resolv.conf` when `/etc/resolv.conf` is absent and installs a Go-native `net.Resolver` fallback.
- `internal/config/`: Layered configuration (env vars over `.env` over `data/config.json`), loopback-default bind with TLS enforcement for non-loopback hosts, crypto-random `API_KEY`/`ADMIN_KEY` generation with `0600` persistence, and the model-to-mode registry (`chat`, `code`, `image`).
- `internal/store/`: Crash-safe persistence under lock. `account.json`, `sessions.json`, and bounded `responses.json` (response lineage for `previous_response_id`, capped at `maxLogs`, default 500) are written via temp-file-plus-rename with mode `0600`; `requests.jsonl` is an append-only ring log rewritten to its bounded tail (`maxLogs` entries, file capped at `maxLogs*2` lines) with newest-first `ListLogs`. A stable `NodeID` UUID is generated and persisted on first open. Session reads and writes return deep-copy snapshots so callers cannot mutate locked state.
- `internal/media/`: Random capability-style filenames (`img_<16-hex>.png`), safe-filename validation (no traversal or separators), atomic writes, MIME-to-extension mapping, retention-based `PruneExpired`, and public URL derivation from `PUBLIC_BASE` or `X-Forwarded-Proto`/`Host` headers.

## Key Design Decisions

- **Loopback by default**: The gateway binds `127.0.0.1:18610`; non-loopback binds require both `MUSE_TLS_CERT` and `MUSE_TLS_KEY` or startup fails.
- **Secure key persistence**: `data/config.json` is written atomically (temp file + rename) with mode `0600`; keys are never passed in URL query parameters.
- **Bounded persistence**: Response lineage and the request ring log are capped at `maxLogs` (default 500) so a long-running phone process cannot exhaust storage. All JSON state files are replaced atomically so a crash never leaves partial content.
- **Media as capabilities**: Generated images live behind unguessable random filenames and are served without auth; retention cleanup (7 days default) bounds storage use.
- **Termux DNS**: Standard Android lacks `/etc/resolv.conf`; the resolver falls back to `$PREFIX/etc/resolv.conf`, then to `1.1.1.1` and `8.8.8.8`, so cross-compiled binaries also work.
