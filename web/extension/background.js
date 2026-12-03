const AUTH_COOKIE_NAMES = new Set([
  "hatch_sess",
  "hatch_native_auth_device",
  "hatch_vml",
  "hatch_gw"
]);

const ALARM_NAME = "muse-bridge-cookie-sync";
let debounceTimer = null;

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
      error: "Gunakan HTTPS atau tunnel loopback (http://127.0.0.1 / http://localhost). Pengiriman kredensial via HTTP biasa ditolak."
    };
  } catch (_) {
    return { ok: false, error: "URL gateway tidak valid." };
  }
}

function isWatchedMuseCookie(cookie) {
  if (!cookie || !cookie.domain || !cookie.domain.endsWith("muse.ai")) {
    return false;
  }
  return AUTH_COOKIE_NAMES.has(cookie.name) || cookie.name.startsWith("__Host-");
}

async function openFloatingPopup() {
  if (chrome.storage.session) {
    const { popupWindowId } = await chrome.storage.session.get(["popupWindowId"]);
    if (typeof popupWindowId === "number") {
      try {
        await chrome.windows.update(popupWindowId, { focused: true });
        return;
      } catch (_) {
        // Window was closed; open a fresh floating popup window.
      }
    }
  }
  const win = await chrome.windows.create({
    url: chrome.runtime.getURL("popup.html"),
    type: "popup",
    width: 390,
    height: 450,
    focused: true
  });
  if (win && typeof win.id === "number" && chrome.storage.session) {
    await chrome.storage.session.set({ popupWindowId: win.id });
  }
}

chrome.action.onClicked.addListener(() => {
  openFloatingPopup().catch(() => {});
});

async function pushCookiesNow() {
  const cfg = await chrome.storage.local.get(["gatewayUrl", "adminKey", "autoSync"]);
  const check = isAllowedGatewayURL(cfg.gatewayUrl);
  if (!check.ok) {
    return { ok: false, error: check.error };
  }
  if (!cfg.adminKey) {
    return { ok: false, error: "Admin Key belum diatur." };
  }

  const allCookies = await chrome.cookies.getAll({ url: "https://muse.ai" });
  const payloadCookies = allCookies
    .filter((c) => c && c.name && c.value)
    .map((c) => ({
      name: c.name,
      value: c.value,
      expirationDate: c.expirationDate || 0
    }));

  if (payloadCookies.length === 0) {
    return { ok: false, error: "Belum ada cookie muse.ai yang aktif di Chrome." };
  }

  const res = await fetch(check.cleanUrl + "/admin/account/cookies", {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      "X-Admin-Key": cfg.adminKey
    },
    body: JSON.stringify({
      source: "extension",
      cookies: payloadCookies
    })
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    return {
      ok: false,
      error: (data.error && data.error.message) || ("HTTP " + String(res.status))
    };
  }
  const now = new Date().toISOString();
  await chrome.storage.local.set({ lastSyncAt: now, lastSyncError: "" });
  return { ok: true, cookieCount: data.cookie_count || payloadCookies.length, syncedAt: now };
}

chrome.runtime.onInstalled.addListener(() => {
  chrome.alarms.create(ALARM_NAME, { periodInMinutes: 30 });
});

chrome.runtime.onStartup.addListener(() => {
  chrome.alarms.create(ALARM_NAME, { periodInMinutes: 30 });
});

chrome.alarms.onAlarm.addListener(async (alarm) => {
  if (alarm.name !== ALARM_NAME) return;
  const cfg = await chrome.storage.local.get(["autoSync"]);
  if (cfg.autoSync === false) return;
  try {
    await pushCookiesNow();
  } catch (err) {
    await chrome.storage.local.set({ lastSyncError: String(err) });
  }
});

chrome.cookies.onChanged.addListener((changeInfo) => {
  if (!isWatchedMuseCookie(changeInfo.cookie)) return;
  if (debounceTimer) clearTimeout(debounceTimer);
  debounceTimer = setTimeout(async () => {
    const cfg = await chrome.storage.local.get(["autoSync"]);
    if (cfg.autoSync === false) return;
    try {
      await pushCookiesNow();
    } catch (err) {
      await chrome.storage.local.set({ lastSyncError: String(err) });
    }
  }, 5000);
});

chrome.runtime.onMessage.addListener((msg, _sender, sendResponse) => {
  if (msg && msg.type === "syncNow") {
    pushCookiesNow()
      .then((result) => sendResponse(result))
      .catch((err) => sendResponse({ ok: false, error: String(err) }));
    return true;
  }
  return false;
});
