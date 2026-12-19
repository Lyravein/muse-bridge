(function () {
  const STORAGE_KEY = "muse_bridge_admin_key";
  const THEME_KEY = "muse_bridge_theme";
  const RAIL_KEY = "muse_bridge_rail_collapsed";

  const VIEW_META = {
    overview: {
      title: "Overview & Akun",
      subtitle: "Status tunnel Noise, kredensial klien OpenAI, dan pemetaan model aktif.",
    },
    sessions: {
      title: "Side Chats",
      subtitle: "Kelola sesi percakapan aktif yang terhubung ke upstream Muse.",
    },
    logs: {
      title: "Log & Tool Calls",
      subtitle: "Inspeksi riwayat request, latency, dan hasil parsing tool calls.",
    },
    media: {
      title: "Galeri Gambar",
      subtitle: "Gambar hasil generasi yang tersimpan di penyimpanan lokal gateway.",
    },
    tester: {
      title: "Tester & Extension",
      subtitle: "Uji endpoint OpenAI lokal dan unduh Chrome Extension MV3 untuk auto-sync cookie.",
    },
  };

  let adminKey = readStorage(STORAGE_KEY) || "";
  let cachedAPIKey = "";
  let cachedLogs = [];
  let activeLogFilter = "all";
  let activeDrawerEntry = null;
  let activeView = "overview";

  const $ = (id) => document.getElementById(id);

  function readStorage(key) {
    try {
      return localStorage.getItem(key);
    } catch (_) {
      return null;
    }
  }

  function writeStorage(key, val) {
    try {
      if (val === null || val === undefined) {
        localStorage.removeItem(key);
      } else {
        localStorage.setItem(key, val);
      }
    } catch (_) {
      // Ignore storage errors when site data is restricted.
    }
  }

  function systemScheme() {
    return window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
  }

  function resolvedScheme() {
    const stored = readStorage(THEME_KEY);
    if (stored === "dark" || stored === "light") return stored;
    return systemScheme();
  }

  function applyTheme() {
    const stored = readStorage(THEME_KEY);
    const meta = document.querySelector('meta[name="color-scheme"]');
    if (stored === "dark" || stored === "light") {
      document.documentElement.setAttribute("data-theme", stored);
      if (meta) meta.setAttribute("content", stored);
    } else {
      document.documentElement.removeAttribute("data-theme");
      if (meta) meta.setAttribute("content", "light dark");
    }
    const current = resolvedScheme();
    const label = current === "dark" ? "Tema: Terang" : "Tema: Gelap";
    $("theme-toggle-label").textContent = label;
    $("theme-toggle").setAttribute("aria-label", "Ganti ke " + (current === "dark" ? "tema terang" : "tema gelap"));
    $("theme-toggle").title = label;
    $("mobile-theme-toggle").textContent = label;
  }

  function toggleTheme() {
    const target = resolvedScheme() === "dark" ? "light" : "dark";
    if (target === systemScheme()) {
      writeStorage(THEME_KEY, null);
    } else {
      writeStorage(THEME_KEY, target);
    }
    applyTheme();
  }

  function setSidebarCollapsed(collapsed, persist) {
    const shell = $("app-shell");
    const btn = $("sidebar-toggle");
    shell.classList.toggle("is-collapsed", collapsed);
    btn.setAttribute("aria-expanded", collapsed ? "false" : "true");
    const text = collapsed ? "Bentangkan sidebar" : "Ciutkan sidebar";
    btn.setAttribute("aria-label", text);
    btn.title = text;
    if (persist) {
      writeStorage(RAIL_KEY, collapsed ? "1" : "0");
    }
  }

  function initSidebarState() {
    const saved = readStorage(RAIL_KEY);
    if (saved === "1") {
      setSidebarCollapsed(true, false);
    } else if (saved === "0") {
      setSidebarCollapsed(false, false);
    } else if (window.innerWidth >= 680 && window.innerWidth < 1024) {
      setSidebarCollapsed(true, false);
    }
  }

  function showAlert(msg) {
    const el = $("global-alert");
    if (!msg) {
      el.classList.add("hidden");
      el.textContent = "";
      return;
    }
    el.textContent = msg;
    el.classList.remove("hidden");
  }

  function showInlineStatus(id, msg, kind) {
    const el = $(id);
    if (!el) return;
    el.textContent = msg || "";
    el.className = "inline-status" + (kind ? " is-" + kind : "");
  }

  function flashButtonLabel(btn, tempLabel) {
    if (!btn) return;
    if (!btn.dataset.origLabel) {
      btn.dataset.origLabel = btn.textContent;
    }
    const orig = btn.dataset.origLabel;
    btn.textContent = tempLabel;
    window.clearTimeout(Number(btn.dataset.flashTimer || 0));
    btn.dataset.flashTimer = String(
      window.setTimeout(() => {
        btn.textContent = orig;
      }, 1400)
    );
  }

  async function copyText(text, btn) {
    if (!text) return;
    try {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        await navigator.clipboard.writeText(text);
        flashButtonLabel(btn, "Tersalin");
        return;
      }
    } catch (_) {
      // Fallback below.
    }
    showAlert("Clipboard tidak tersedia di konteks browser ini.");
  }

  function openDialog(dialog) {
    if (!dialog || dialog.open) return;
    dialog.showModal();
  }

  function closeDialog(dialog) {
    if (!dialog || !dialog.open) return;
    dialog.close();
  }

  function installClosedByFallback() {
    if ("closedBy" in HTMLDialogElement.prototype) return;
    const isOutside = (e, dialog) => {
      const r = dialog.getBoundingClientRect();
      return e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom;
    };
    document.querySelectorAll('dialog[closedby="any"]').forEach((dialog) => {
      let pressedOutside = false;
      dialog.addEventListener("pointerdown", (e) => {
        pressedOutside = isOutside(e, dialog);
      });
      dialog.addEventListener("pointerup", (e) => {
        if (pressedOutside && isOutside(e, dialog)) {
          dialog.close();
        }
      });
    });
  }

  function openAuthModal() {
    $("admin-key-input").value = adminKey;
    openDialog($("auth-modal"));
    $("admin-key-input").focus();
  }

  async function adminFetch(path, opts) {
    if (!adminKey) {
      openAuthModal();
      throw new Error("Admin key belum diisi.");
    }
    const headers = Object.assign({}, (opts && opts.headers) || {}, {
      "X-Admin-Key": adminKey,
    });
    const res = await fetch(path, Object.assign({}, opts, { headers }));
    if (res.status === 401 || res.status === 403) {
      openAuthModal();
      const errBody = await res.json().catch(() => ({}));
      throw new Error((errBody.error && errBody.error.message) || "Akses admin ditolak.");
    }
    return res;
  }

  function fmtTime(iso) {
    if (!iso || iso.startsWith("0001-")) return "Belum ada";
    try {
      return new Date(iso).toLocaleString("id-ID");
    } catch (_) {
      return iso;
    }
  }

  function makeStateRow(colSpan, text) {
    const tr = document.createElement("tr");
    const td = document.createElement("td");
    td.colSpan = colSpan;
    td.className = "state-cell";
    td.textContent = text;
    tr.appendChild(td);
    return tr;
  }

  function makeChip(text, variant) {
    const span = document.createElement("span");
    span.className = "chip" + (variant ? " chip-" + variant : "");
    span.textContent = text;
    return span;
  }

  function switchView(viewName, updateHash) {
    const next = VIEW_META[viewName] ? viewName : "overview";
    activeView = next;

    const meta = VIEW_META[next];
    $("view-title").textContent = meta.title;
    $("view-subtitle").textContent = meta.subtitle;

    document.querySelectorAll("[data-nav]").forEach((link) => {
      const isCurrent = link.dataset.nav === next;
      if (isCurrent) {
        link.setAttribute("aria-current", "page");
      } else {
        link.removeAttribute("aria-current");
      }
    });

    Object.keys(VIEW_META).forEach((key) => {
      const panel = $("panel-" + key);
      if (panel) {
        panel.classList.toggle("hidden", key !== next);
      }
    });

    if (updateHash && window.location.hash !== "#" + next) {
      window.history.replaceState(null, "", "#" + next);
    }

    if (next === "sessions") void loadSessions();
    if (next === "logs") void loadLogs();
    if (next === "media") void loadMedia();
  }

  async function loadOverview() {
    $("base-url-input").value = window.location.origin + "/v1";
    try {
      const res = await adminFetch("/admin/account/status");
      const data = await res.json();
      if (!res.ok) throw new Error((data.error && data.error.message) || "Gagal memuat status.");
      showAlert("");

      const st = data.status || {};
      cachedAPIKey = data.api_key || "";
      $("api-key-input").value = cachedAPIKey;
      $("nav-session-count").textContent = String(data.session_count || 0);

      const stateKind = st.connected ? "ok" : st.has_cookies ? "warn" : "danger";
      const stateLabel = st.connected ? "Tunnel Online" : st.has_cookies ? "Cookie Siap (Idle)" : "Butuh Cookie";

      const badge = $("conn-badge");
      badge.className = "status-pill status-" + stateKind;
      $("conn-badge-text").textContent = stateLabel;

      $("rail-dot").className = "state-dot state-" + stateKind;
      $("rail-conn-text").textContent = stateLabel;

      const syncText = "Sync extension: " + fmtTime(st.last_ext_sync_at);
      $("ext-sync-label").textContent = syncText;
      $("mobile-sync-label").textContent = syncText;

      $("st-connected").textContent = st.connected ? "Terhubung ke VM Muse" : st.has_cookies ? "Idle (Siap Dial)" : "Belum Terautentikasi";
      const cookieChip = $("st-cookie-chip");
      cookieChip.className = "chip chip-" + (st.has_cookies ? "ok" : "danger");
      cookieChip.textContent = "Cookie: " + (st.has_cookies ? st.session_status || "Aktif" : "Kosong");

      $("st-vm").textContent = (st.vm_state || "unknown") + (st.vm_id ? " (" + st.vm_id + ")" : "");
      $("st-queue").textContent = String(st.queue_depth || 0);
      $("st-renew").textContent = fmtTime(st.last_renewed_at);
      $("st-err").textContent = st.last_error || "Tidak ada";

      renderModelsTable(data.models || []);
    } catch (err) {
      showAlert(err.message);
    }
  }

  function renderModelsTable(models) {
    const tbody = $("models-tbody");
    tbody.replaceChildren();
    if (!models.length) {
      tbody.appendChild(makeStateRow(3, "Daftar model belum tersedia."));
      return;
    }
    models.forEach((m) => {
      const tr = document.createElement("tr");

      const idTd = document.createElement("td");
      idTd.dataset.label = "Model ID";
      const copyBtn = document.createElement("button");
      copyBtn.type = "button";
      copyBtn.className = "model-copy-btn";
      copyBtn.textContent = m.ID || "";
      copyBtn.title = "Salin ID model " + (m.ID || "");
      copyBtn.addEventListener("click", () => {
        void copyText(m.ID || "", copyBtn);
      });
      idTd.appendChild(copyBtn);
      tr.appendChild(idTd);

      const modeTd = document.createElement("td");
      modeTd.dataset.label = "Mode";
      const modeVariant = m.Mode === "code" ? "accent" : m.Mode === "image" ? "warn" : "ok";
      modeTd.appendChild(makeChip(m.Mode || "-", modeVariant));
      tr.appendChild(modeTd);

      const descTd = document.createElement("td");
      descTd.dataset.label = "Perilaku";
      descTd.textContent = m.Description || "";
      tr.appendChild(descTd);

      tbody.appendChild(tr);
    });
  }

  async function loadSessions() {
    const tbody = $("sessions-tbody");
    tbody.replaceChildren(makeStateRow(6, "Memuat side chats aktif..."));
    $("sessions-summary").textContent = "Memuat data side chats...";
    try {
      const res = await adminFetch("/admin/sessions");
      const data = await res.json();
      if (!res.ok) throw new Error((data.error && data.error.message) || "Gagal memuat side chats.");
      const list = data.sessions || [];
      $("nav-session-count").textContent = String(list.length);
      $("sessions-summary").textContent = list.length + " side chat tersimpan saat ini.";

      tbody.replaceChildren();
      if (list.length === 0) {
        tbody.appendChild(
          makeStateRow(6, "Belum ada side chat aktif. Kirim chat lewat tab Tester atau klien OpenAI untuk memulai sesi baru.")
        );
        return;
      }

      list.forEach((s) => {
        const tr = document.createElement("tr");

        const scopeTd = document.createElement("td");
        scopeTd.dataset.label = "Scope";
        scopeTd.className = "mono-val";
        scopeTd.textContent = s.scope || "-";
        tr.appendChild(scopeTd);

        const modeTd = document.createElement("td");
        modeTd.dataset.label = "Mode";
        modeTd.appendChild(makeChip(s.mode || "-", s.mode === "code" ? "accent" : "ok"));
        tr.appendChild(modeTd);

        const statusTd = document.createElement("td");
        statusTd.dataset.label = "Status";
        const statusLabel = s.in_flight ? "In-Flight" : s.tainted ? "Tainted" : "Aktif";
        const statusKind = s.tainted ? "danger" : s.in_flight ? "warn" : "ok";
        statusTd.appendChild(makeChip(statusLabel, statusKind));
        tr.appendChild(statusTd);

        const turnsTd = document.createElement("td");
        turnsTd.dataset.label = "Turns";
        turnsTd.className = "num-val";
        turnsTd.textContent = String((s.turns || []).length);
        tr.appendChild(turnsTd);

        const updTd = document.createElement("td");
        updTd.dataset.label = "Diperbarui";
        updTd.textContent = fmtTime(s.updated_at);
        tr.appendChild(updTd);

        const actTd = document.createElement("td");
        actTd.dataset.label = "Aksi";
        const delBtn = document.createElement("button");
        delBtn.type = "button";
        delBtn.className = "btn btn-danger btn-compact";
        delBtn.textContent = "Hapus";
        delBtn.addEventListener("click", () => {
          void handleDeleteSession(s.id, delBtn);
        });
        actTd.appendChild(delBtn);
        tr.appendChild(actTd);

        tbody.appendChild(tr);
      });
    } catch (err) {
      $("sessions-summary").textContent = "Gagal memuat daftar side chats.";
      tbody.replaceChildren(makeStateRow(6, "Gagal memuat side chats: " + err.message));
    }
  }

  async function handleDeleteSession(id, btn) {
    btn.disabled = true;
    try {
      const dRes = await adminFetch("/admin/sessions/" + encodeURIComponent(id), { method: "DELETE" });
      if (!dRes.ok) {
        const errData = await dRes.json().catch(() => ({}));
        throw new Error((errData.error && errData.error.message) || "Gagal menghapus side chat.");
      }
      await loadSessions();
    } catch (e) {
      showAlert(e.message);
      btn.disabled = false;
    }
  }

  function renderLogsTable() {
    const tbody = $("logs-tbody");
    tbody.replaceChildren();

    const filtered = cachedLogs.filter((l) => {
      if (activeLogFilter === "tools") return Number(l.tool_calls || 0) > 0;
      if (activeLogFilter === "errors") return Number(l.status || 0) >= 400 || Boolean(l.error);
      return true;
    });

    $("logs-summary").textContent =
      "Menampilkan " + filtered.length + " dari " + cachedLogs.length + " request terakhir.";

    if (cachedLogs.length === 0) {
      tbody.appendChild(
        makeStateRow(7, "Belum ada riwayat request. Jalankan pengujian di tab Tester atau kirim permintaan dari klien OpenAI.")
      );
      return;
    }
    if (filtered.length === 0) {
      tbody.appendChild(
        makeStateRow(7, "Tidak ada log yang cocok dengan filter ini. Pilih 'Semua' untuk melihat seluruh riwayat.")
      );
      return;
    }

    filtered.forEach((l) => {
      const tr = document.createElement("tr");

      const timeTd = document.createElement("td");
      timeTd.dataset.label = "Waktu";
      timeTd.textContent = fmtTime(l.timestamp);
      tr.appendChild(timeTd);

      const pathTd = document.createElement("td");
      pathTd.dataset.label = "Endpoint";
      pathTd.className = "mono-val";
      pathTd.textContent = l.path || "-";
      tr.appendChild(pathTd);

      const modelTd = document.createElement("td");
      modelTd.dataset.label = "Model";
      modelTd.textContent = (l.model || "-") + " (" + (l.mode || "-") + ")";
      tr.appendChild(modelTd);

      const stTd = document.createElement("td");
      stTd.dataset.label = "Status";
      const code = Number(l.status || 0);
      const stKind = code >= 500 ? "danger" : code >= 400 ? "warn" : code >= 200 ? "ok" : "";
      stTd.appendChild(makeChip(code ? String(code) : "-", stKind));
      tr.appendChild(stTd);

      const latTd = document.createElement("td");
      latTd.dataset.label = "Latency";
      latTd.className = "num-val";
      latTd.textContent = String(l.latency_ms || 0) + " ms";
      tr.appendChild(latTd);

      const toolsTd = document.createElement("td");
      toolsTd.dataset.label = "Tools";
      const flags = [];
      if (l.repaired) flags.push("repaired");
      if (l.retried) flags.push("retried");
      toolsTd.textContent = String(l.tool_calls || 0) + (flags.length ? " [" + flags.join(", ") + "]" : "");
      tr.appendChild(toolsTd);

      const btnTd = document.createElement("td");
      btnTd.dataset.label = "Detail";
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "btn btn-secondary btn-compact";
      btn.textContent = "Inspeksi";
      btn.addEventListener("click", () => openDrawer(l));
      btnTd.appendChild(btn);
      tr.appendChild(btnTd);

      tbody.appendChild(tr);
    });
  }

  async function loadLogs() {
    const tbody = $("logs-tbody");
    tbody.replaceChildren(makeStateRow(7, "Memuat log request..."));
    $("logs-summary").textContent = "Mengambil riwayat log...";
    try {
      const res = await adminFetch("/admin/logs?limit=100");
      const data = await res.json();
      if (!res.ok) throw new Error((data.error && data.error.message) || "Gagal memuat log.");
      cachedLogs = data.logs || [];
      renderLogsTable();
    } catch (err) {
      $("logs-summary").textContent = "Gagal memuat log.";
      tbody.replaceChildren(makeStateRow(7, "Gagal memuat log: " + err.message));
    }
  }

  function openDrawer(logEntry) {
    activeDrawerEntry = logEntry;
    const body = $("drawer-body");
    body.replaceChildren();
    const detail = logEntry.detail || {};
    const blocks = [
      [
        "Ringkasan",
        JSON.stringify(
          {
            timestamp: logEntry.timestamp || "",
            path: logEntry.path,
            model: logEntry.model,
            mode: logEntry.mode,
            status: logEntry.status,
            latency_ms: logEntry.latency_ms,
            error: logEntry.error || "",
          },
          null,
          2
        ),
      ],
      ["Parsed Tools", (detail.parsed_tools || []).join(", ") || "(tidak ada)"],
      ["Prompt Preview", detail.prompt_preview || "(tidak tercatat)"],
      ["Raw Reply", detail.raw_reply || "(tidak tercatat)"],
    ];
    blocks.forEach(([title, content]) => {
      const h = document.createElement("h2");
      h.textContent = title;
      const pre = document.createElement("pre");
      pre.textContent = content;
      body.appendChild(h);
      body.appendChild(pre);
    });
    openDialog($("log-drawer"));
  }

  async function loadMedia() {
    const grid = $("media-grid");
    const loading = document.createElement("p");
    loading.className = "state-box";
    loading.textContent = "Memuat galeri gambar...";
    grid.replaceChildren(loading);
    $("media-summary").textContent = "Memuat daftar file gambar...";

    try {
      const res = await adminFetch("/admin/media");
      const data = await res.json();
      if (!res.ok) throw new Error((data.error && data.error.message) || "Gagal memuat galeri.");
      const items = data.items || [];
      $("media-summary").textContent = items.length + " gambar tersimpan di penyimpanan lokal.";

      grid.replaceChildren();
      if (items.length === 0) {
        const empty = document.createElement("p");
        empty.className = "state-box";
        empty.textContent =
          "Belum ada gambar tersimpan. Gunakan /v1/images/generations atau tab Tester untuk membuat gambar.";
        grid.appendChild(empty);
        return;
      }

      items.forEach((item) => {
        const card = document.createElement("article");
        card.className = "media-card";

        const imgUrl = "/v1/media/" + encodeURIComponent(item.name);
        const img = document.createElement("img");
        img.src = imgUrl;
        img.alt = "Gambar tersimpan " + item.name;
        img.width = 256;
        img.height = 256;
        img.loading = "lazy";

        const meta = document.createElement("div");
        meta.className = "media-meta";
        meta.textContent = item.name + " (" + Math.round((item.bytes || 0) / 1024) + " KB)";

        const actions = document.createElement("div");
        actions.className = "media-actions";

        const openLink = document.createElement("a");
        openLink.href = imgUrl;
        openLink.target = "_blank";
        openLink.rel = "noopener noreferrer";
        openLink.className = "btn btn-secondary btn-compact";
        openLink.textContent = "Buka";

        const del = document.createElement("button");
        del.type = "button";
        del.className = "btn btn-danger btn-compact";
        del.textContent = "Hapus";
        del.addEventListener("click", () => {
          void handleDeleteMedia(item.name, del);
        });

        actions.appendChild(openLink);
        actions.appendChild(del);

        card.appendChild(img);
        card.appendChild(meta);
        card.appendChild(actions);
        grid.appendChild(card);
      });
    } catch (err) {
      $("media-summary").textContent = "Gagal memuat galeri.";
      const p = document.createElement("p");
      p.className = "state-box";
      p.textContent = "Gagal memuat galeri: " + err.message;
      grid.replaceChildren(p);
    }
  }

  async function handleDeleteMedia(name, btn) {
    btn.disabled = true;
    try {
      const dRes = await adminFetch("/admin/media/" + encodeURIComponent(name), { method: "DELETE" });
      if (!dRes.ok) throw new Error("Gagal menghapus gambar.");
      await loadMedia();
    } catch (e) {
      showAlert(e.message);
      btn.disabled = false;
    }
  }

  async function runAdminAction(btn, endpoint, fallbackErr) {
    btn.disabled = true;
    try {
      const res = await adminFetch(endpoint, { method: "POST" });
      if (!res.ok) {
        const d = await res.json().catch(() => ({}));
        throw new Error((d.error && d.error.message) || fallbackErr);
      }
      await loadOverview();
    } catch (e) {
      showAlert(e.message);
    } finally {
      btn.disabled = false;
    }
  }

  async function submitCookies() {
    const raw = $("cookie-input").value.trim();
    if (!raw) return;
    const btn = $("btn-save-cookie");
    btn.disabled = true;
    showInlineStatus("cookie-feedback", "Menyimpan cookie...", "");
    try {
      let payload = { cookies: raw };
      if (raw.startsWith("{") || raw.startsWith("[")) {
        payload = JSON.parse(raw);
      }
      const res = await adminFetch("/admin/account/cookies", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      const data = await res.json();
      if (!res.ok) throw new Error((data.error && data.error.message) || "Gagal menyimpan cookie.");
      $("cookie-input").value = "";
      showInlineStatus("cookie-feedback", "Cookie tersimpan (" + String(data.cookie_count || 0) + " item).", "ok");
      await loadOverview();
    } catch (err) {
      showInlineStatus("cookie-feedback", err.message, "err");
      showAlert(err.message);
    } finally {
      btn.disabled = false;
    }
  }

  async function rotateAPIKey() {
    if (!window.confirm("Rotate API_KEY sekarang? Klien yang memakai key lama akan langsung ditolak.")) return;
    const btn = $("btn-rotate-key");
    btn.disabled = true;
    try {
      const res = await adminFetch("/admin/keys/rotate", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ target: "api" }),
      });
      if (!res.ok) throw new Error("Gagal merotasi API key.");
      await loadOverview();
    } catch (err) {
      showAlert(err.message);
    } finally {
      btn.disabled = false;
    }
  }

  async function downloadExtensionZip() {
    const btn = $("btn-download-ext");
    btn.disabled = true;
    try {
      const res = await adminFetch("/admin/extension.zip");
      if (!res.ok) throw new Error("Gagal mengunduh extension ZIP.");
      const blob = await res.blob();
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.download = "muse-bridge-extension.zip";
      document.body.appendChild(a);
      a.click();
      a.remove();
      URL.revokeObjectURL(url);
    } catch (err) {
      showAlert(err.message);
    } finally {
      btn.disabled = false;
    }
  }

  async function runTester() {
    const wrap = $("tester-output-wrap");
    const outEl = $("tester-output");
    const statusLabel = $("tester-status-label");
    wrap.classList.remove("hidden");
    statusLabel.textContent = "Mengirim request...";
    outEl.textContent = "Menunggu respons dari gateway...";
    showInlineStatus("tester-meta", "", "");

    const key = cachedAPIKey || adminKey;
    if (!key) {
      statusLabel.textContent = "Butuh kunci";
      outEl.textContent = "Masukkan Admin Key terlebih dahulu.";
      openAuthModal();
      return;
    }

    const kind = $("tester-kind").value;
    const model = $("tester-model").value;
    const prompt = $("tester-prompt").value.trim();
    const btn = $("btn-run-test");
    btn.disabled = true;
    const t0 = performance.now();

    try {
      const endpoint = kind === "image" ? "/v1/images/generations" : "/v1/chat/completions";
      const payload =
        kind === "image"
          ? { model, prompt, response_format: "url" }
          : { model, messages: [{ role: "user", content: prompt }] };

      const res = await fetch(endpoint, {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          Authorization: "Bearer " + key,
        },
        body: JSON.stringify(payload),
      });
      const elapsed = Math.round(performance.now() - t0);
      const data = await res.json();
      statusLabel.textContent = "HTTP " + res.status + " (" + elapsed + " ms)";
      outEl.textContent = JSON.stringify(data, null, 2);
      showInlineStatus("tester-meta", res.ok ? "Selesai dalam " + elapsed + " ms" : "HTTP " + res.status, res.ok ? "ok" : "err");
    } catch (err) {
      statusLabel.textContent = "Error jaringan";
      outEl.textContent = "Error: " + err.message;
      showInlineStatus("tester-meta", "Gagal mengirim request", "err");
    } finally {
      btn.disabled = false;
    }
  }

  function wireEvents() {
    document.querySelectorAll("[data-nav]").forEach((el) => {
      el.addEventListener("click", (e) => {
        e.preventDefault();
        switchView(el.dataset.nav, true);
      });
    });

    window.addEventListener("hashchange", () => {
      const hashView = window.location.hash.replace(/^#/, "");
      if (VIEW_META[hashView] && hashView !== activeView) {
        switchView(hashView, false);
      }
    });

    $("sidebar-toggle").addEventListener("click", () => {
      const isCollapsed = $("app-shell").classList.contains("is-collapsed");
      setSidebarCollapsed(!isCollapsed, true);
    });

    $("theme-toggle").addEventListener("click", toggleTheme);
    $("mobile-theme-toggle").addEventListener("click", () => {
      toggleTheme();
      closeDialog($("mobile-menu"));
    });

    window.addEventListener("storage", (e) => {
      if (e.key === THEME_KEY) applyTheme();
    });

    $("mobile-menu-btn").addEventListener("click", () => openDialog($("mobile-menu")));
    $("btn-close-mobile-menu").addEventListener("click", () => closeDialog($("mobile-menu")));
    $("mobile-auth-btn").addEventListener("click", () => {
      closeDialog($("mobile-menu"));
      openAuthModal();
    });

    $("auth-btn").addEventListener("click", openAuthModal);
    $("btn-close-auth").addEventListener("click", () => closeDialog($("auth-modal")));
    $("btn-cancel-auth").addEventListener("click", () => closeDialog($("auth-modal")));
    $("btn-close-drawer").addEventListener("click", () => closeDialog($("log-drawer")));
    $("btn-copy-drawer").addEventListener("click", () => {
      if (activeDrawerEntry) {
        void copyText(JSON.stringify(activeDrawerEntry, null, 2), $("btn-copy-drawer"));
      }
    });

    $("auth-form").addEventListener("submit", (e) => {
      e.preventDefault();
      adminKey = $("admin-key-input").value.trim();
      writeStorage(STORAGE_KEY, adminKey);
      closeDialog($("auth-modal"));
      void loadOverview();
      if (activeView === "sessions") void loadSessions();
      if (activeView === "logs") void loadLogs();
      if (activeView === "media") void loadMedia();
    });

    $("btn-wake").addEventListener("click", () => {
      void runAdminAction($("btn-wake"), "/admin/account/wake", "Wake gagal.");
    });

    $("btn-test-conn").addEventListener("click", () => {
      void runAdminAction($("btn-test-conn"), "/admin/account/test", "Test koneksi gagal.");
    });

    $("cookie-form").addEventListener("submit", (e) => {
      e.preventDefault();
      void submitCookies();
    });

    $("btn-copy-url").addEventListener("click", () => {
      void copyText($("base-url-input").value, $("btn-copy-url"));
    });
    $("btn-copy-key").addEventListener("click", () => {
      void copyText($("api-key-input").value, $("btn-copy-key"));
    });
    $("btn-toggle-key").addEventListener("click", () => {
      const inp = $("api-key-input");
      const show = inp.type === "password";
      inp.type = show ? "text" : "password";
      $("btn-toggle-key").textContent = show ? "Sembunyikan" : "Lihat";
    });
    $("btn-rotate-key").addEventListener("click", () => {
      void rotateAPIKey();
    });

    $("btn-refresh-sessions").addEventListener("click", () => {
      void loadSessions();
    });
    $("btn-refresh-logs").addEventListener("click", () => {
      void loadLogs();
    });
    $("btn-refresh-media").addEventListener("click", () => {
      void loadMedia();
    });

    document.querySelectorAll("[data-log-filter]").forEach((btn) => {
      btn.addEventListener("click", () => {
        activeLogFilter = btn.dataset.logFilter || "all";
        document.querySelectorAll("[data-log-filter]").forEach((other) => {
          const active = other === btn;
          other.classList.toggle("active", active);
          other.setAttribute("aria-pressed", active ? "true" : "false");
        });
        renderLogsTable();
      });
    });

    $("btn-download-ext").addEventListener("click", () => {
      void downloadExtensionZip();
    });

    $("tester-kind").addEventListener("change", () => {
      const kind = $("tester-kind").value;
      if (kind === "image") {
        $("tester-model").value = "muse-image";
      } else if ($("tester-model").value === "muse-image") {
        $("tester-model").value = "muse-chat";
      }
    });

    $("tester-form").addEventListener("submit", (e) => {
      e.preventDefault();
      void runTester();
    });

    $("btn-copy-tester").addEventListener("click", () => {
      void copyText($("tester-output").textContent, $("btn-copy-tester"));
    });
  }

  installClosedByFallback();
  applyTheme();
  initSidebarState();
  wireEvents();

  const initialHash = window.location.hash.replace(/^#/, "");
  if (VIEW_META[initialHash]) {
    switchView(initialHash, false);
  }

  if (adminKey) {
    void loadOverview();
  } else {
    openAuthModal();
  }
})();
