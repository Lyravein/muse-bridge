(function () {
  const STORAGE_KEY = "muse_bridge_admin_key";
  const THEME_KEY = "muse_bridge_theme";

  let adminKey = localStorage.getItem(STORAGE_KEY) || "";
  let cachedAPIKey = "";
  let cachedLogs = [];

  const $ = (id) => document.getElementById(id);

  function setTheme(theme) {
    const next = theme === "dark" ? "dark" : "light";
    document.documentElement.setAttribute("data-theme", next);
    localStorage.setItem(THEME_KEY, next);
    $("theme-toggle").textContent = next === "dark" ? "Tema: Terang" : "Tema: Gelap";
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

  function openAuthModal() {
    $("admin-key-input").value = adminKey;
    $("auth-modal").classList.remove("hidden");
    $("admin-key-input").focus();
  }

  function closeAuthModal() {
    $("auth-modal").classList.add("hidden");
  }

  function closeDrawer() {
    $("log-drawer").classList.add("hidden");
  }

  function switchTab(tabName) {
    document.querySelectorAll(".tab-btn").forEach((btn) => {
      const active = btn.dataset.tab === tabName;
      btn.classList.toggle("active", active);
      btn.setAttribute("aria-selected", active ? "true" : "false");
    });
    document.querySelectorAll(".tab-panel").forEach((panel) => {
      panel.classList.toggle("hidden", panel.id !== "panel-" + tabName);
    });
    if (tabName === "sessions") void loadSessions();
    if (tabName === "logs") void loadLogs();
    if (tabName === "media") void loadMedia();
  }

  function fmtTime(iso) {
    if (!iso || iso.startsWith("0001-")) return "Belum ada";
    try {
      return new Date(iso).toLocaleString("id-ID");
    } catch (_) {
      return iso;
    }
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
      $("tab-session-count").textContent = "(" + String(data.session_count || 0) + ")";

      const badge = $("conn-badge");
      badge.className = "status-pill " + (st.connected ? "status-ok" : st.has_cookies ? "status-warn" : "status-danger");
      badge.textContent = st.connected ? "Tunnel Online" : st.has_cookies ? "Cookie Siap (Idle)" : "Butuh Cookie";

      $("ext-sync-label").textContent = "Sync extension: " + fmtTime(st.last_ext_sync_at);
      $("st-connected").textContent = st.connected ? "Terhubung" : "Terputus / Idle";
      $("st-vm").textContent = (st.vm_state || "unknown") + (st.vm_id ? " (" + st.vm_id + ")" : "");
      $("st-cookie").textContent = st.has_cookies ? (st.session_status || "Aktif") : "Kosong";
      $("st-queue").textContent = String(st.queue_depth || 0);
      $("st-renew").textContent = fmtTime(st.last_renewed_at);
      $("st-err").textContent = st.last_error || "Tidak ada";

      const tbody = $("models-tbody");
      tbody.replaceChildren();
      (data.models || []).forEach((m) => {
        const tr = document.createElement("tr");
        [m.ID, m.Mode, m.Description].forEach((val) => {
          const td = document.createElement("td");
          td.textContent = val || "";
          tr.appendChild(td);
        });
        tbody.appendChild(tr);
      });
    } catch (err) {
      showAlert(err.message);
    }
  }

  async function loadSessions() {
    const tbody = $("sessions-tbody");
    tbody.innerHTML = '<tr><td colspan="6" class="state-cell">Memuat side chats...</td></tr>';
    try {
      const res = await adminFetch("/admin/sessions");
      const data = await res.json();
      const list = data.sessions || [];
      $("tab-session-count").textContent = "(" + String(list.length) + ")";
      if (list.length === 0) {
        tbody.innerHTML = '<tr><td colspan="6" class="state-cell">Belum ada side chat aktif. Kirim chat lewat Tester atau klien OpenAI untuk memulai sesi baru.</td></tr>';
        return;
      }
      tbody.replaceChildren();
      list.forEach((s) => {
        const tr = document.createElement("tr");
        const statusLabel = s.in_flight ? "In-Flight" : s.tainted ? "Tainted" : "Aktif";
        const vals = [s.scope, s.mode, statusLabel, String((s.turns || []).length), fmtTime(s.updated_at)];
        vals.forEach((v) => {
          const td = document.createElement("td");
          td.textContent = v;
          tr.appendChild(td);
        });
        const actTd = document.createElement("td");
        const delBtn = document.createElement("button");
        delBtn.type = "button";
        delBtn.className = "btn btn-danger";
        delBtn.textContent = "Hapus";
        delBtn.addEventListener("click", async () => {
          delBtn.disabled = true;
          try {
            const dRes = await adminFetch("/admin/sessions/" + encodeURIComponent(s.id), { method: "DELETE" });
            if (!dRes.ok) {
              const errData = await dRes.json().catch(() => ({}));
              throw new Error((errData.error && errData.error.message) || "Gagal menghapus side chat.");
            }
            await loadSessions();
          } catch (e) {
            showAlert(e.message);
            delBtn.disabled = false;
          }
        });
        actTd.appendChild(delBtn);
        tr.appendChild(actTd);
        tbody.appendChild(tr);
      });
    } catch (err) {
      tbody.replaceChildren();
      const tr = document.createElement("tr");
      const td = document.createElement("td");
      td.colSpan = 6;
      td.className = "state-cell";
      td.textContent = "Gagal memuat side chats: " + err.message;
      tr.appendChild(td);
      tbody.appendChild(tr);
    }
  }

  async function loadLogs() {
    const tbody = $("logs-tbody");
    tbody.innerHTML = '<tr><td colspan="7" class="state-cell">Memuat log request...</td></tr>';
    try {
      const res = await adminFetch("/admin/logs?limit=100");
      const data = await res.json();
      cachedLogs = data.logs || [];
      if (cachedLogs.length === 0) {
        tbody.innerHTML = '<tr><td colspan="7" class="state-cell">Belum ada riwayat request. Jalankan pengujian di tab Tester untuk melihat log.</td></tr>';
        return;
      }
      tbody.replaceChildren();
      cachedLogs.forEach((l) => {
        const tr = document.createElement("tr");
        const flags = [];
        if (l.repaired) flags.push("repaired");
        if (l.retried) flags.push("retried");
        const vals = [
          fmtTime(l.timestamp),
          l.path,
          (l.model || "-") + " (" + (l.mode || "-") + ")",
          String(l.status || "-"),
          String(l.latency_ms || 0) + " ms",
          String(l.tool_calls || 0) + (flags.length ? " [" + flags.join(", ") + "]" : ""),
        ];
        vals.forEach((v) => {
          const td = document.createElement("td");
          td.textContent = v;
          tr.appendChild(td);
        });
        const btnTd = document.createElement("td");
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "btn btn-secondary";
        btn.textContent = "Inspeksi";
        btn.addEventListener("click", () => openDrawer(l));
        btnTd.appendChild(btn);
        tr.appendChild(btnTd);
        tbody.appendChild(tr);
      });
    } catch (err) {
      tbody.innerHTML = '<tr><td colspan="7" class="state-cell">Gagal memuat log: pastikan Admin Key benar.</td></tr>';
    }
  }

  function openDrawer(logEntry) {
    const body = $("drawer-body");
    body.replaceChildren();
    const detail = logEntry.detail || {};
    const blocks = [
      ["Ringkasan", JSON.stringify({ path: logEntry.path, model: logEntry.model, status: logEntry.status, error: logEntry.error || "" }, null, 2)],
      ["Parsed Tools", (detail.parsed_tools || []).join(", ") || "(tidak ada)"],
      ["Prompt Preview", detail.prompt_preview || "(tidak tercatat)"],
      ["Raw Reply", detail.raw_reply || "(tidak tercatat)"],
    ];
    blocks.forEach(([title, content]) => {
      const h = document.createElement("h3");
      h.textContent = title;
      const pre = document.createElement("pre");
      pre.textContent = content;
      body.appendChild(h);
      body.appendChild(pre);
    });
    $("log-drawer").classList.remove("hidden");
    $("btn-close-drawer").focus();
  }

  async function loadMedia() {
    const grid = $("media-grid");
    grid.innerHTML = '<p class="state-box">Memuat galeri gambar...</p>';
    try {
      const res = await adminFetch("/admin/media");
      const data = await res.json();
      const items = data.items || [];
      if (items.length === 0) {
        grid.innerHTML = '<p class="state-box">Belum ada gambar tersimpan. Gunakan /v1/images/generations atau tab Tester untuk membuat gambar.</p>';
        return;
      }
      grid.replaceChildren();
      items.forEach((item) => {
        const card = document.createElement("article");
        card.className = "media-card";
        const img = document.createElement("img");
        img.src = "/v1/media/" + encodeURIComponent(item.name);
        img.alt = "Gambar tersimpan " + item.name;
        img.width = 256;
        img.height = 256;
        img.loading = "lazy";
        const meta = document.createElement("div");
        meta.className = "muted-meta";
        meta.textContent = item.name + " (" + Math.round((item.bytes || 0) / 1024) + " KB)";
        const del = document.createElement("button");
        del.type = "button";
        del.className = "btn btn-danger";
        del.textContent = "Hapus Gambar";
        del.addEventListener("click", async () => {
          del.disabled = true;
          try {
            const dRes = await adminFetch("/admin/media/" + encodeURIComponent(item.name), { method: "DELETE" });
            if (!dRes.ok) throw new Error("Gagal menghapus gambar.");
            await loadMedia();
          } catch (e) {
            showAlert(e.message);
            del.disabled = false;
          }
        });
        card.appendChild(img);
        card.appendChild(meta);
        card.appendChild(del);
        grid.appendChild(card);
      });
    } catch (err) {
      const p = document.createElement("p");
      p.className = "state-box";
      p.textContent = "Gagal memuat galeri: " + err.message;
      grid.replaceChildren(p);
    }
  }

  function wireEvents() {
    document.querySelectorAll(".tab-btn").forEach((btn) => {
      btn.addEventListener("click", () => switchTab(btn.dataset.tab));
    });
    $("theme-toggle").addEventListener("click", () => {
      const cur = document.documentElement.getAttribute("data-theme");
      setTheme(cur === "dark" ? "light" : "dark");
    });
    $("auth-btn").addEventListener("click", openAuthModal);
    $("btn-close-auth").addEventListener("click", closeAuthModal);
    $("btn-close-drawer").addEventListener("click", closeDrawer);

    document.addEventListener("keydown", (e) => {
      if (e.key === "Escape") {
        closeAuthModal();
        closeDrawer();
      }
    });

    $("auth-form").addEventListener("submit", (e) => {
      e.preventDefault();
      adminKey = $("admin-key-input").value.trim();
      localStorage.setItem(STORAGE_KEY, adminKey);
      closeAuthModal();
      void loadOverview();
    });

    $("btn-wake").addEventListener("click", async () => {
      $("btn-wake").disabled = true;
      try {
        const res = await adminFetch("/admin/account/wake", { method: "POST" });
        if (!res.ok) {
          const d = await res.json().catch(() => ({}));
          throw new Error((d.error && d.error.message) || "Wake gagal.");
        }
        await loadOverview();
      } catch (e) {
        showAlert(e.message);
      } finally {
        $("btn-wake").disabled = false;
      }
    });

    $("btn-test-conn").addEventListener("click", async () => {
      $("btn-test-conn").disabled = true;
      try {
        const res = await adminFetch("/admin/account/test", { method: "POST" });
        if (!res.ok) {
          const d = await res.json().catch(() => ({}));
          throw new Error((d.error && d.error.message) || "Test koneksi gagal.");
        }
        await loadOverview();
      } catch (e) {
        showAlert(e.message);
      } finally {
        $("btn-test-conn").disabled = false;
      }
    });

    $("cookie-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      const raw = $("cookie-input").value.trim();
      if (!raw) return;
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
        await loadOverview();
      } catch (err) {
        showAlert(err.message);
      }
    });

    $("btn-copy-url").addEventListener("click", () => navigator.clipboard && navigator.clipboard.writeText($("base-url-input").value));
    $("btn-copy-key").addEventListener("click", () => navigator.clipboard && navigator.clipboard.writeText($("api-key-input").value));
    $("btn-toggle-key").addEventListener("click", () => {
      const inp = $("api-key-input");
      const show = inp.type === "password";
      inp.type = show ? "text" : "password";
      $("btn-toggle-key").textContent = show ? "Sembunyikan" : "Lihat";
    });
    $("btn-rotate-key").addEventListener("click", async () => {
      if (!confirm("Rotate API_KEY sekarang? Klien yang memakai key lama akan tertolak.")) return;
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
      }
    });

    $("btn-refresh-sessions").addEventListener("click", loadSessions);
    $("btn-refresh-logs").addEventListener("click", loadLogs);
    $("btn-refresh-media").addEventListener("click", loadMedia);

    $("btn-download-ext").addEventListener("click", async () => {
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
      }
    });

    $("tester-kind").addEventListener("change", () => {
      const kind = $("tester-kind").value;
      if (kind === "image") {
        $("tester-model").value = "muse-image";
      } else if ($("tester-model").value === "muse-image") {
        $("tester-model").value = "muse-chat";
      }
    });

    $("tester-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      const outEl = $("tester-output");
      outEl.classList.remove("hidden");
      outEl.textContent = "Mengirim request ke gateway...";
      const key = cachedAPIKey || adminKey;
      if (!key) {
        outEl.textContent = "Masukkan Admin Key terlebih dahulu.";
        openAuthModal();
        return;
      }
      const kind = $("tester-kind").value;
      const model = $("tester-model").value;
      const prompt = $("tester-prompt").value.trim();
      $("btn-run-test").disabled = true;
      try {
        const endpoint = kind === "image" ? "/v1/images/generations" : "/v1/chat/completions";
        const payload = kind === "image"
          ? { model, prompt, response_format: "url" }
          : { model, messages: [{ role: "user", content: prompt }] };
        const res = await fetch(endpoint, {
          method: "POST",
          headers: {
            "Content-Type": "application/json",
            "Authorization": "Bearer " + key,
          },
          body: JSON.stringify(payload),
        });
        const data = await res.json();
        outEl.textContent = JSON.stringify(data, null, 2);
      } catch (err) {
        outEl.textContent = "Error: " + err.message;
      } finally {
        $("btn-run-test").disabled = false;
      }
    });
  }

  setTheme(localStorage.getItem(THEME_KEY) || "light");
  wireEvents();
  if (adminKey) {
    void loadOverview();
  } else {
    openAuthModal();
  }
})();
