function isAllowedGatewayURL(rawUrl) {
  try {
    const u = new URL((rawUrl || "").trim());
    if (u.protocol === "https:") {
      return { ok: true, origin: u.origin, cleanUrl: u.origin };
    }
    if (u.protocol === "http:" && (u.hostname === "127.0.0.1" || u.hostname === "localhost")) {
      return { ok: true, origin: u.origin, cleanUrl: u.origin };
    }
    return {
      ok: false,
      error: "Ditolak: gunakan HTTPS atau http://127.0.0.1 / http://localhost (tunnel terenkripsi)."
    };
  } catch (_) {
    return { ok: false, error: "Format URL gateway tidak valid." };
  }
}

document.addEventListener("DOMContentLoaded", async () => {
  const urlEl = document.getElementById("gateway-url");
  const keyEl = document.getElementById("admin-key");
  const autoEl = document.getElementById("auto-sync");
  const statusEl = document.getElementById("status");

  const stored = await chrome.storage.local.get(["gatewayUrl", "adminKey", "autoSync", "lastSyncAt", "lastSyncError"]);
  if (stored.gatewayUrl) urlEl.value = stored.gatewayUrl;
  if (stored.adminKey) keyEl.value = stored.adminKey;
  autoEl.checked = stored.autoSync !== false;
  if (stored.lastSyncError) {
    statusEl.textContent = "Error terakhir: " + stored.lastSyncError;
  } else if (stored.lastSyncAt) {
    statusEl.textContent = "Sync terakhir: " + stored.lastSyncAt;
  }

  document.getElementById("sync-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    const check = isAllowedGatewayURL(urlEl.value);
    if (!check.ok) {
      statusEl.textContent = check.error;
      return;
    }
    const adminKey = keyEl.value.trim();
    if (!adminKey) {
      statusEl.textContent = "Admin Key wajib diisi.";
      return;
    }

    const granted = await chrome.permissions.request({ origins: [check.origin + "/*"] });
    if (!granted) {
      statusEl.textContent = "Izin host untuk " + check.origin + " ditolak browser.";
      return;
    }

    await chrome.storage.local.set({
      gatewayUrl: check.cleanUrl,
      adminKey,
      autoSync: autoEl.checked
    });

    statusEl.textContent = "Mengirim cookie muse.ai...";
    chrome.runtime.sendMessage({ type: "syncNow" }, (resp) => {
      if (chrome.runtime.lastError) {
        statusEl.textContent = "Gagal: " + chrome.runtime.lastError.message;
        return;
      }
      if (!resp || !resp.ok) {
        statusEl.textContent = "Gagal sync: " + ((resp && resp.error) || "unknown");
        return;
      }
      statusEl.textContent = "Berhasil sync " + resp.cookieCount + " cookie (" + resp.syncedAt + ").";
    });
  });
});
