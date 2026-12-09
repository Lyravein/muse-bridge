#!/data/data/com.termux/files/usr/bin/bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

umask 077
mkdir -p data
chmod 700 data

if [ -f .env ]; then
  set -a
  # shellcheck disable=SC1091
  source .env
  set +a
fi

if command -v termux-wake-lock >/dev/null 2>&1; then
  termux-wake-lock || true
fi

if [ -f data/muse-bridge.pid ]; then
  OLD_PID="$(cat data/muse-bridge.pid 2>/dev/null || true)"
  if [ -n "$OLD_PID" ] && kill -0 "$OLD_PID" 2>/dev/null; then
    echo "muse-bridge already running (PID $OLD_PID)"
    exit 0
  fi
  rm -f data/muse-bridge.pid
fi

if [ ! -x ./muse-bridge ]; then
  echo "Building muse-bridge (CGO_ENABLED=0)..."
  CGO_ENABLED=0 go build -o ./muse-bridge ./cmd/muse-bridge
fi

touch data/gateway.log
chmod 600 data/gateway.log
nohup ./muse-bridge >> data/gateway.log 2>&1 &
NEW_PID=$!
echo "$NEW_PID" > data/muse-bridge.pid
echo "muse-bridge started (PID $NEW_PID). Logs: data/gateway.log"
