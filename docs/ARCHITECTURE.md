# muse-bridge Architecture

Single-account OpenAI-compatible gateway for muse.ai, Pure Go, targeting headless Termux.

## Packages

- `cmd/muse-bridge/`: Thin entrypoint; wires config, DNS fallback, store, upstream client, and HTTP server.
- `internal/dnsfix/`: Termux/Android DNS resolver helper; parses `$PREFIX/etc/resolv.conf` when `/etc/resolv.conf` is absent and installs a Go-native `net.Resolver` fallback.
- `internal/config/`: Layered configuration (env vars over `.env` over `data/config.json`), loopback-default bind with TLS enforcement for non-loopback hosts, crypto-random `API_KEY`/`ADMIN_KEY` generation with `0600` persistence, and the model-to-mode registry (`chat`, `code`, `image`).

## Key Design Decisions

- **Loopback by default**: The gateway binds `127.0.0.1:18610`; non-loopback binds require both `MUSE_TLS_CERT` and `MUSE_TLS_KEY` or startup fails.
- **Secure key persistence**: `data/config.json` is written atomically (temp file + rename) with mode `0600`; keys are never passed in URL query parameters.
- **Termux DNS**: Standard Android lacks `/etc/resolv.conf`; the resolver falls back to `$PREFIX/etc/resolv.conf`, then to `1.1.1.1` and `8.8.8.8`, so cross-compiled binaries also work.
