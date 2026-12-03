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

async function pushCookiesNow() {
  const cfg = await chrome.storage.local.get(["gatewayUrl", "adminKey", "autoSync"]);
  const check = isAllowedGatewayURL(cfg.gatewayUrl);
  if (!check.ok) {
    await chrome.storage.local.set({ lastSyncError: check.error });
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
    const errMsg = "Belum ada cookie muse.ai yang aktif di Chrome.";
    await chrome.storage.local.set({ lastSyncError: errMsg });
    return { ok: false, error: errMsg };
  }

  let res;
  try {
    res = await fetch(check.cleanUrl + "/admin/account/cookies", {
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
  } catch (err) {
    const msg = "Koneksi ke gateway gagal: " + (err && err.message ? err.message : String(err));
    await chrome.storage.local.set({ lastSyncError: msg });
    return { ok: false, error: msg };
  }

  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    const msg = (data.error && data.error.message) || ("HTTP " + String(res.status));
    await chrome.storage.local.set({ lastSyncError: msg });
    return { ok: false, error: msg };
  }
  const now = new Date().toISOString();
  await chrome.storage.local.set({
    lastSyncAt: now,
    lastSyncCount: data.cookie_count || payloadCookies.length,
    lastSyncError: "",
    pendingSyncAfterGrant: false
  });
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
  await pushCookiesNow().catch(() => {});
});

chrome.cookies.onChanged.addListener((changeInfo) => {
  if (!isWatchedMuseCookie(changeInfo.cookie)) return;
  if (debounceTimer) clearTimeout(debounceTimer);
  debounceTimer = setTimeout(async () => {
    const cfg = await chrome.storage.local.get(["autoSync"]);
    if (cfg.autoSync === false) return;
    await pushCookiesNow().catch(() => {});
  }, 5000);
});

chrome.permissions.onAdded.addListener(async () => {
  const cfg = await chrome.storage.local.get(["pendingSyncAfterGrant"]);
  if (cfg.pendingSyncAfterGrant) {
    await pushCookiesNow().catch(() => {});
  }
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
