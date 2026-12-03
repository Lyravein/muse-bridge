#!/data/data/com.termux/files/usr/bin/bash
# Copy to ~/.termux/boot/start-muse-bridge.sh and adjust REPO_DIR if needed.
REPO_DIR="${HOME}/muse-bridge"
if command -v termux-wake-lock >/dev/null 2>&1; then
  termux-wake-lock || true
fi
if [ -x "${REPO_DIR}/scripts/start.sh" ]; then
  exec "${REPO_DIR}/scripts/start.sh"
fi
