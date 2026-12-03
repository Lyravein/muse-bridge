function isAllowedGatewayURL(rawUrl) {
  try {
    const u = new URL((rawUrl || "").trim());
    const permPattern = u.protocol + "//" + u.hostname + "/*";
    if (u.protocol === "https:") {
      return { ok: true, permPattern, cleanUrl: u.origin };
    }
    if (u.protocol === "http:" && (u.hostname === "127.0.0.1" || u.hostname === "localhost")) {
      return { ok: true, permPattern, cleanUrl: u.origin };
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
  const params = new URLSearchParams(window.location.search);
  const openTabBtn = document.getElementById("open-tab-btn");
  if (params.get("tab") === "1") {
    document.body.classList.add("tab-mode");
    openTabBtn.style.display = "none";
  }
  openTabBtn.addEventListener("click", () => {
    chrome.tabs.create({ url: chrome.runtime.getURL("popup.html?tab=1") });
  });

  const urlEl = document.getElementById("gateway-url");
  const keyEl = document.getElementById("admin-key");
  const autoEl = document.getElementById("auto-sync");
  const statusEl = document.getElementById("status");

  const stored = await chrome.storage.local.get(["gatewayUrl", "adminKey", "autoSync", "lastSyncAt", "lastSyncCount", "lastSyncError"]);
  const draft = chrome.storage.session
    ? await chrome.storage.session.get(["draftGatewayUrl", "draftAdminKey", "draftAutoSync"])
    : {};

  if (draft.draftGatewayUrl !== undefined) {
    urlEl.value = draft.draftGatewayUrl;
  } else if (stored.gatewayUrl) {
    urlEl.value = stored.gatewayUrl;
  }
  if (draft.draftAdminKey !== undefined) {
    keyEl.value = draft.draftAdminKey;
  } else if (stored.adminKey) {
    keyEl.value = stored.adminKey;
  }
  if (draft.draftAutoSync !== undefined) {
    autoEl.checked = draft.draftAutoSync !== false;
  } else {
    autoEl.checked = stored.autoSync !== false;
  }

  if (stored.lastSyncError) {
    statusEl.textContent = "Error terakhir: " + stored.lastSyncError;
  } else if (stored.lastSyncAt) {
    statusEl.textContent = "Sync terakhir (" + String(stored.lastSyncCount || 0) + " cookie): " + stored.lastSyncAt;
  }

  const saveDraft = () => {
    if (!chrome.storage.session) return;
    chrome.storage.session.set({
      draftGatewayUrl: urlEl.value,
      draftAdminKey: keyEl.value,
      draftAutoSync: autoEl.checked
    });
  };
  urlEl.addEventListener("input", saveDraft);
  keyEl.addEventListener("input", saveDraft);
  autoEl.addEventListener("change", saveDraft);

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

    const alreadyGranted = await chrome.permissions.contains({ origins: [check.permPattern] });
    await chrome.storage.local.set({
      gatewayUrl: check.cleanUrl,
      adminKey,
      autoSync: autoEl.checked,
      pendingSyncAfterGrant: !alreadyGranted
    });
    if (chrome.storage.session) {
      await chrome.storage.session.remove(["draftGatewayUrl", "draftAdminKey", "draftAutoSync"]);
    }

    if (!alreadyGranted) {
      let granted = false;
      try {
        granted = await chrome.permissions.request({ origins: [check.permPattern] });
      } catch (err) {
        await chrome.storage.local.set({ pendingSyncAfterGrant: false });
        statusEl.textContent = "Gagal meminta izin host: " + (err && err.message ? err.message : String(err));
        return;
      }
      if (!granted) {
        await chrome.storage.local.set({ pendingSyncAfterGrant: false });
        statusEl.textContent = "Izin host untuk " + check.permPattern + " ditolak browser.";
        return;
      }
    }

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
