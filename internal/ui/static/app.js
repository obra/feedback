(function () {
  "use strict";

  const PAGE = document.body.dataset.page || "";

  const PLATFORM_NAMES = {
    x: "X",
    threads: "Threads",
    linkedin: "LinkedIn",
  };

  const KIND_LABELS = {
    following: "Following",
    mentions: "Mentions",
    replies: "Replies",
    bookmarks: "Bookmarks",
    list: "List",
    profile: "Profile",
    search: "Search",
  };

  const PLATFORM_KINDS = {
    x: ["following", "mentions", "bookmarks", "list", "profile", "search"],
    threads: ["following", "mentions", "replies", "profile", "search"],
    linkedin: ["following", "mentions", "replies", "profile", "search"],
  };

  const DEFAULT_INTERVALS = {
    x: {
      following: [8, 15],
      mentions: [8, 15],
      bookmarks: [8, 15],
      list: [15, 30],
      profile: [15, 30],
      search: [15, 30],
    },
    threads: {
      following: [10, 20],
      mentions: [10, 20],
      replies: [10, 20],
      profile: [20, 40],
      search: [20, 40],
    },
    linkedin: {
      following: [25, 45],
      mentions: [35, 60],
      replies: [15, 30],
      profile: [35, 60],
      search: [35, 60],
    },
  };

  const TARGET_HINTS = {
    following: { placeholder: "Not required for Following", required: false },
    mentions: { placeholder: "Not required for Mentions", required: false },
    replies: { placeholder: "Not required for Replies", required: false },
    bookmarks: { placeholder: "Not required for Bookmarks", required: false },
    list: { placeholder: "Numeric list ID or https://x.com/i/lists/12345", required: true },
    profile_x: { placeholder: "@handle or https://x.com/handle", required: true },
    profile_threads: { placeholder: "@handle or https://www.threads.com/@handle", required: true },
    profile_linkedin: { placeholder: "in/handle, company/name, or profile URL", required: true },
    search: { placeholder: 'Search query, e.g. "golang" lang:en', required: true },
  };

  async function api(path, options) {
    const opts = Object.assign({}, options || {});
    opts.headers = Object.assign({}, opts.headers || {});
    const method = String(opts.method || "GET").toUpperCase();
    if (method === "POST" || method === "PATCH" || method === "DELETE") {
      opts.headers["X-Feedback-Request"] = "1";
    }
    if (opts.body !== undefined && opts.body !== null && typeof opts.body !== "string") {
      opts.headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(opts.body);
    }
    const resp = await fetch(path, opts);
    let data = null;
    const ct = resp.headers.get("Content-Type") || "";
    if (ct.includes("application/json")) {
      data = await resp.json().catch(function () {
        return null;
      });
    }
    if (!resp.ok) {
      const msg = (data && data.error) || "Request failed (" + resp.status + ")";
      const err = new Error(msg);
      err.status = resp.status;
      throw err;
    }
    return data;
  }

  function showNotice(el, message, kind) {
    if (!el) return;
    el.textContent = message;
    el.className = "banner " + (kind === "err" ? "err" : "ok");
  }

  function clearNotice(el) {
    if (!el) return;
    el.textContent = "";
    el.className = "banner hidden";
  }

  function formatRelativeTime(iso) {
    if (!iso) return "never";
    const dt = new Date(iso);
    if (isNaN(dt.getTime())) return "unknown";
    const diffSec = Math.round((Date.now() - dt.getTime()) / 1000);
    if (diffSec < 0) {
      const ahead = Math.abs(diffSec);
      if (ahead < 60) return "in " + ahead + "s";
      if (ahead < 3600) return "in " + Math.round(ahead / 60) + "m";
      return "in " + Math.round(ahead / 3600) + "h";
    }
    if (diffSec < 60) return diffSec + "s ago";
    if (diffSec < 3600) return Math.round(diffSec / 60) + "m ago";
    if (diffSec < 86400) return Math.round(diffSec / 3600) + "h ago";
    return Math.round(diffSec / 86400) + "d ago";
  }

  function formatMinutesRange(minSec, maxSec) {
    const minM = Math.max(1, Math.round(minSec / 60));
    const maxM = Math.max(minM, Math.round(maxSec / 60));
    return minM === maxM ? minM + "m" : minM + "-" + maxM + "m";
  }

  async function copyText(text, btn) {
    let copied = false;
    if (navigator.clipboard && navigator.clipboard.writeText) {
      try {
        await navigator.clipboard.writeText(text);
        copied = true;
      } catch (_e) {
        copied = false;
      }
    }
    if (!copied) {
      const ta = document.createElement("textarea");
      ta.value = text;
      ta.style.position = "fixed";
      ta.style.left = "-9999px";
      document.body.appendChild(ta);
      ta.select();
      try {
        copied = document.execCommand("copy");
      } catch (_e) {
        copied = false;
      }
      document.body.removeChild(ta);
    }
    if (btn) {
      const prev = btn.textContent;
      btn.textContent = copied ? "Copied" : "Copy failed";
      setTimeout(function () {
        btn.textContent = prev;
      }, 1500);
    }
  }

  function statusBadge(plat) {
    if (!plat.enabled) {
      return { label: "Disabled", cls: "muted" };
    }
    switch (plat.status) {
      case "active":
        return { label: "Active", cls: "ok" };
      case "needs_login":
        return { label: "Needs login", cls: "err" };
      case "rate_limited":
        return { label: "Rate limited", cls: "warn" };
      case "paused":
        return { label: "Paused", cls: "warn" };
      default:
        return { label: plat.status || "Unknown", cls: "muted" };
    }
  }

  function bindGlobalTopbar(status) {
    const dot = document.getElementById("chrome-dot");
    const chromeLabel = document.getElementById("chrome-label");
    if (dot && chromeLabel && status) {
      dot.className = "dot " + (status.chrome_ok ? "ok" : "err");
      chromeLabel.textContent = status.chrome_ok ? "Chrome OK" : "Chrome offline";
    }

    const pauseBtn = document.getElementById("global-pause-btn");
    if (pauseBtn && status) {
      pauseBtn.dataset.paused = status.global_paused ? "1" : "0";
      if (status.global_paused) {
        pauseBtn.textContent = "Resume capture";
        pauseBtn.classList.add("btn-primary");
      } else if (status.paused) {
        pauseBtn.textContent = "Paused (Browser open)";
        pauseBtn.classList.remove("btn-primary");
      } else {
        pauseBtn.textContent = "Pause capture";
        pauseBtn.classList.remove("btn-primary");
      }
    }
  }

  function setupTopbarHandlers(onRefresh) {
    const pauseBtn = document.getElementById("global-pause-btn");
    if (pauseBtn) {
      pauseBtn.addEventListener("click", async function () {
        const currentlyGlobalPaused = pauseBtn.dataset.paused === "1";
        pauseBtn.disabled = true;
        try {
          await api("/api/pause", {
            method: "POST",
            body: { paused: !currentlyGlobalPaused },
          });
          if (onRefresh) await onRefresh();
        } catch (err) {
          alert(err.message);
        } finally {
          pauseBtn.disabled = false;
        }
      });
    }

    const logoutBtn = document.getElementById("logout-btn");
    if (logoutBtn) {
      logoutBtn.addEventListener("click", async function () {
        await api("/api/auth/logout", { method: "POST" }).catch(function () {});
        window.location.href = "/login";
      });
    }
  }

  // Setup & Login pages
  function initAuthForm(endpoint) {
    const form = document.getElementById("auth-form");
    const errBox = document.getElementById("auth-error");
    if (!form) return;

    form.addEventListener("submit", async function (e) {
      e.preventDefault();
      clearNotice(errBox);
      const pw = document.getElementById("password").value;
      const confirmEl = document.getElementById("password-confirm");
      if (confirmEl && pw !== confirmEl.value) {
        showNotice(errBox, "Passwords do not match.", "err");
        return;
      }
      const btn = form.querySelector('button[type="submit"]');
      btn.disabled = true;
      try {
        await api(endpoint, { method: "POST", body: { password: pw } });
        window.location.href = "/";
      } catch (err) {
        showNotice(errBox, err.message, "err");
      } finally {
        btn.disabled = false;
      }
    });
  }

  // Dashboard page
  function initDashboard() {
    const noticeEl = document.getElementById("dash-notice");
    const platformGrid = document.getElementById("platform-grid");
    const sourcesBody = document.getElementById("sources-body");
    const copyConnectionUrlBtn = document.getElementById("copy-connection-url");
    const opmlLink = document.getElementById("opml-link");
    const copyAllAtomBtn = document.getElementById("copy-all-atom");
    const copyStatusAtomBtn = document.getElementById("copy-status-atom");

    const addForm = document.getElementById("add-source-form");
    const addPlatform = document.getElementById("add-platform");
    const addKind = document.getElementById("add-kind");
    const addTarget = document.getElementById("add-target");
    const addSortWrap = document.getElementById("add-sort-wrap");
    const addSort = document.getElementById("add-sort");
    const addTitle = document.getElementById("add-title");
    const addMinMin = document.getElementById("add-min-min");
    const addMaxMin = document.getElementById("add-max-min");

    let currentStatus = null;

    function syncFormFields() {
      const plat = addPlatform.value;
      const allowedKinds = PLATFORM_KINDS[plat] || ["following"];
      const prevKind = addKind.value;

      addKind.innerHTML = "";
      allowedKinds.forEach(function (k) {
        const opt = document.createElement("option");
        opt.value = k;
        opt.textContent = KIND_LABELS[k] || k;
        addKind.appendChild(opt);
      });
      if (allowedKinds.includes(prevKind)) {
        addKind.value = prevKind;
      }

      const kind = addKind.value;
      let hintKey = kind;
      if (kind === "profile") {
        hintKey = "profile_" + plat;
      }
      const hint = TARGET_HINTS[hintKey] || { placeholder: "Target", required: false };
      addTarget.placeholder = hint.placeholder;
      addTarget.required = hint.required;
      addSortWrap.classList.toggle("hidden", kind !== "search");

      const defs = (DEFAULT_INTERVALS[plat] && DEFAULT_INTERVALS[plat][kind]) || [15, 30];
      addMinMin.value = String(defs[0]);
      addMaxMin.value = String(defs[1]);
    }

    addPlatform.addEventListener("change", syncFormFields);
    addKind.addEventListener("change", syncFormFields);
    syncFormFields();

    function baseFeedURL() {
      if (currentStatus && currentStatus.public_url) {
        return currentStatus.public_url.replace(/\/+$/, "");
      }
      return window.location.origin;
    }

    function renderPlatforms(platforms) {
      platformGrid.innerHTML = "";
      (platforms || []).forEach(function (plat) {
        const card = document.createElement("div");
        card.className = "platform-card";

        const top = document.createElement("div");
        top.className = "platform-top";

        const nameEl = document.createElement("div");
        nameEl.className = "platform-name";
        nameEl.textContent = PLATFORM_NAMES[plat.name] || plat.name;

        const badge = statusBadge(plat);
        const pill = document.createElement("span");
        pill.className = "pill " + badge.cls;
        pill.textContent = badge.label;

        top.appendChild(nameEl);
        top.appendChild(pill);
        card.appendChild(top);

        const meta = document.createElement("div");
        meta.className = "platform-meta";
        const okLine = document.createElement("div");
        okLine.textContent = "Last capture: " + formatRelativeTime(plat.last_ok_at);
        meta.appendChild(okLine);

        if (plat.cooldown_until) {
          const cdLine = document.createElement("div");
          cdLine.textContent = "Cooldown until: " + formatRelativeTime(plat.cooldown_until);
          meta.appendChild(cdLine);
        }
        if (plat.last_error) {
          const errLine = document.createElement("div");
          errLine.className = "error-line";
          errLine.textContent = plat.last_error;
          meta.appendChild(errLine);
        }
        card.appendChild(meta);

        const actions = document.createElement("div");
        actions.className = "btn-row";

        const toggleBtn = document.createElement("button");
        toggleBtn.type = "button";
        toggleBtn.className = "btn btn-sm";
        toggleBtn.textContent = plat.enabled ? "Disable" : "Enable";
        toggleBtn.addEventListener("click", async function () {
          toggleBtn.disabled = true;
          try {
            await api("/api/platforms/" + encodeURIComponent(plat.name), {
              method: "PATCH",
              body: { enabled: !plat.enabled },
            });
            await refresh();
          } catch (err) {
            showNotice(noticeEl, err.message, "err");
          } finally {
            toggleBtn.disabled = false;
          }
        });
        actions.appendChild(toggleBtn);

        const loginLink = document.createElement("a");
        loginLink.className = "btn btn-sm";
        loginLink.href = "/browser?open=" + encodeURIComponent(plat.name);
        loginLink.textContent = "Log in via Browser";
        actions.appendChild(loginLink);

        const prevPlatLink = el("a", "btn btn-sm", "Preview platform");
        prevPlatLink.href = "/previews?scope=platform&platform=" + encodeURIComponent(plat.name);
        actions.appendChild(prevPlatLink);

        if (plat.status === "needs_login") {
          const readyBtn = document.createElement("button");
          readyBtn.type = "button";
          readyBtn.className = "btn btn-sm btn-primary";
          readyBtn.textContent = "Mark ready";
          readyBtn.addEventListener("click", async function () {
            readyBtn.disabled = true;
            try {
              await api("/api/platforms/" + encodeURIComponent(plat.name), {
                method: "PATCH",
                body: { reset_status: true },
              });
              await refresh();
            } catch (err) {
              showNotice(noticeEl, err.message, "err");
            } finally {
              readyBtn.disabled = false;
            }
          });
          actions.appendChild(readyBtn);
        }

        card.appendChild(actions);
        platformGrid.appendChild(card);
      });
    }

    function renderSources(sources, token) {
      sourcesBody.innerHTML = "";
      if (!sources || sources.length === 0) {
        const tr = document.createElement("tr");
        const td = document.createElement("td");
        td.colSpan = 7;
        td.className = "muted";
        td.textContent = "No sources configured yet.";
        tr.appendChild(td);
        sourcesBody.appendChild(tr);
        return;
      }

      const base = baseFeedURL();
      sources.forEach(function (src) {
        const tr = document.createElement("tr");

        const tdPlat = document.createElement("td");
        const platBadge = document.createElement("span");
        platBadge.className = "pill muted";
        platBadge.textContent = PLATFORM_NAMES[src.platform] || src.platform;
        tdPlat.appendChild(platBadge);

        const tdKind = document.createElement("td");
        tdKind.textContent = KIND_LABELS[src.kind] || src.kind;
        if (src.kind === "search" && src.search_sort) {
          const sortTag = document.createElement("div");
          sortTag.className = "muted mono";
          sortTag.textContent = "sort: " + src.search_sort;
          tdKind.appendChild(sortTag);
        }

        const tdTitle = document.createElement("td");
        const titleEl = document.createElement("div");
        titleEl.className = "source-title";
        titleEl.textContent = src.title;
        tdTitle.appendChild(titleEl);
        if (src.target) {
          const targetEl = document.createElement("div");
          targetEl.className = "source-target";
          targetEl.textContent = src.target;
          tdTitle.appendChild(targetEl);
        }
        if (src.last_error) {
          const errEl = document.createElement("div");
          errEl.className = "error-line";
          errEl.textContent = src.last_error;
          tdTitle.appendChild(errEl);
        }

        const tdInterval = document.createElement("td");
        tdInterval.className = "mono";
        tdInterval.textContent = formatMinutesRange(src.interval_min_sec, src.interval_max_sec);

        const tdItems = document.createElement("td");
        tdItems.appendChild(el("div", "mono", String(src.stored_item_count || 0) + " stored"));
        if (src.last_polled_at) {
          tdItems.appendChild(el("div", "muted mono", "last: " + String(src.last_item_count || 0)));
        }

        const tdLast = document.createElement("td");
        tdLast.textContent = formatRelativeTime(src.last_polled_at);
        if (src.last_polled_at) {
          tdLast.title = src.last_polled_at;
        }

        const tdActions = document.createElement("td");
        const actRow = document.createElement("div");
        actRow.className = "btn-row";

        const atomURL = base + "/feeds/" + encodeURIComponent(token) + "/" + encodeURIComponent(src.platform) + "/" + encodeURIComponent(src.slug) + ".atom";
        const jsonURL = base + "/feeds/" + encodeURIComponent(token) + "/" + encodeURIComponent(src.platform) + "/" + encodeURIComponent(src.slug) + ".json";

        const copyAtomBtn = document.createElement("button");
        copyAtomBtn.type = "button";
        copyAtomBtn.className = "btn btn-sm";
        copyAtomBtn.textContent = "Copy Atom";
        copyAtomBtn.addEventListener("click", function () {
          copyText(atomURL, copyAtomBtn);
        });
        actRow.appendChild(copyAtomBtn);

        const copyJsonBtn = document.createElement("button");
        copyJsonBtn.type = "button";
        copyJsonBtn.className = "btn btn-sm";
        copyJsonBtn.textContent = "Copy JSON";
        copyJsonBtn.addEventListener("click", function () {
          copyText(jsonURL, copyJsonBtn);
        });
        actRow.appendChild(copyJsonBtn);

        const prevSrcLink = el("a", "btn btn-sm", "Preview");
        prevSrcLink.href = "/previews?scope=source&source_id=" + encodeURIComponent(src.id);
        actRow.appendChild(prevSrcLink);

        const capBtn = document.createElement("button");
        capBtn.type = "button";
        capBtn.className = "btn btn-sm";
        capBtn.textContent = "Capture now";
        capBtn.addEventListener("click", async function () {
          clearNotice(noticeEl);
          capBtn.disabled = true;
          const prevText = capBtn.textContent;
          capBtn.textContent = "Capturing...";
          try {
            const res = await api("/api/sources/" + src.id + "/capture", { method: "POST" });
            showNotice(noticeEl, src.title + ": captured " + res.captured_count + " posts.", "ok");
            await refresh();
          } catch (err) {
            showNotice(noticeEl, err.message, "err");
          } finally {
            capBtn.textContent = prevText;
            capBtn.disabled = false;
          }
        });
        actRow.appendChild(capBtn);

        const toggleSrcBtn = document.createElement("button");
        toggleSrcBtn.type = "button";
        toggleSrcBtn.className = "btn btn-sm";
        toggleSrcBtn.textContent = src.enabled ? "Disable" : "Enable";
        toggleSrcBtn.addEventListener("click", async function () {
          toggleSrcBtn.disabled = true;
          try {
            await api("/api/sources/" + src.id, {
              method: "PATCH",
              body: { enabled: !src.enabled },
            });
            await refresh();
          } catch (err) {
            showNotice(noticeEl, err.message, "err");
          } finally {
            toggleSrcBtn.disabled = false;
          }
        });
        actRow.appendChild(toggleSrcBtn);

        const delBtn = document.createElement("button");
        delBtn.type = "button";
        delBtn.className = "btn btn-sm btn-danger";
        delBtn.textContent = "Delete";
        delBtn.addEventListener("click", async function () {
          if (!window.confirm('Delete source "' + src.title + '"?')) return;
          delBtn.disabled = true;
          try {
            await api("/api/sources/" + src.id, { method: "DELETE" });
            await refresh();
          } catch (err) {
            showNotice(noticeEl, err.message, "err");
            delBtn.disabled = false;
          }
        });
        actRow.appendChild(delBtn);

        tdActions.appendChild(actRow);

        tr.appendChild(tdPlat);
        tr.appendChild(tdKind);
        tr.appendChild(tdTitle);
        tr.appendChild(tdInterval);
        tr.appendChild(tdItems);
        tr.appendChild(tdLast);
        tr.appendChild(tdActions);
        sourcesBody.appendChild(tr);
      });
    }

    async function refresh() {
      try {
        currentStatus = await api("/api/status");
        bindGlobalTopbar(currentStatus);

        const base = baseFeedURL();
        const tok = encodeURIComponent(currentStatus.feed_token);
        opmlLink.href = base + "/feeds/" + tok + "/all.opml";

        renderPlatforms(currentStatus.platforms);
        renderSources(currentStatus.sources, currentStatus.feed_token);
      } catch (err) {
        if (err.status === 401) {
          window.location.href = "/login";
          return;
        }
        showNotice(noticeEl, err.message, "err");
      }
    }

    if (copyConnectionUrlBtn) {
      copyConnectionUrlBtn.addEventListener("click", function () {
        if (!currentStatus) return;
        const url = baseFeedURL() + "/feeds/" + encodeURIComponent(currentStatus.feed_token) + "/sources.json";
        copyText(url, copyConnectionUrlBtn);
      });
    }

    copyAllAtomBtn.addEventListener("click", function () {
      if (!currentStatus) return;
      const url = baseFeedURL() + "/feeds/" + encodeURIComponent(currentStatus.feed_token) + "/all.atom";
      copyText(url, copyAllAtomBtn);
    });

    copyStatusAtomBtn.addEventListener("click", function () {
      if (!currentStatus) return;
      const url = baseFeedURL() + "/feeds/" + encodeURIComponent(currentStatus.feed_token) + "/status.atom";
      copyText(url, copyStatusAtomBtn);
    });

    addForm.addEventListener("submit", async function (e) {
      e.preventDefault();
      clearNotice(noticeEl);
      const minSec = Math.max(60, Math.round(Number(addMinMin.value || 15) * 60));
      const maxSec = Math.max(minSec, Math.round(Number(addMaxMin.value || 30) * 60));
      const payload = {
        platform: addPlatform.value,
        kind: addKind.value,
        title: addTitle.value.trim(),
        target: addTarget.value.trim(),
        search_sort: addKind.value === "search" ? addSort.value : "",
        interval_min_sec: minSec,
        interval_max_sec: maxSec,
        enabled: true,
      };
      const submitBtn = addForm.querySelector('button[type="submit"]');
      submitBtn.disabled = true;
      try {
        await api("/api/sources", { method: "POST", body: payload });
        addForm.reset();
        syncFormFields();
        showNotice(noticeEl, "Source added.", "ok");
        await refresh();
      } catch (err) {
        showNotice(noticeEl, err.message, "err");
      } finally {
        submitBtn.disabled = false;
      }
    });

    setupTopbarHandlers(refresh);
    refresh();
    setInterval(refresh, 15000);
  }

  // Browser page
  function initBrowser() {
    const noticeEl = document.getElementById("browser-notice");
    const statusPill = document.getElementById("vnc-pause-pill");
    const resumeBtn = document.getElementById("resume-capture-btn");
    const frame = document.getElementById("vnc-frame");

    async function openPlatform(platform) {
      clearNotice(noticeEl);
      try {
        await api("/api/browser/open", { method: "POST", body: { platform: platform } });
        showNotice(noticeEl, "Navigated Chrome tab to " + (PLATFORM_NAMES[platform] || platform) + ".", "ok");
      } catch (err) {
        showNotice(noticeEl, err.message, "err");
      }
    }

    document.querySelectorAll("[data-open-platform]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        openPlatform(btn.dataset.openPlatform);
      });
    });

    if (resumeBtn) {
      resumeBtn.addEventListener("click", async function () {
        resumeBtn.disabled = true;
        if (frame) {
          frame.src = "about:blank";
        }
        await new Promise(function (resolve) {
          setTimeout(resolve, 120);
        });
        await api("/api/resume-vnc", { method: "POST" }).catch(function () {});
        window.location.href = "/";
      });
    }

    async function syncStatus() {
      try {
        const status = await api("/api/status");
        if (statusPill) {
          if (status.active_vnc_clients > 0 || status.paused) {
            statusPill.className = "pill warn";
            statusPill.textContent = "Capture paused while browser view is open";
          } else {
            statusPill.className = "pill ok";
            statusPill.textContent = "Connecting to browser desktop";
          }
        }
      } catch (err) {
        if (err.status === 401) {
          window.location.href = "/login";
        }
      }
    }

    const params = new URLSearchParams(window.location.search);
    const openParam = params.get("open") || document.body.dataset.openTarget || "";
    if (openParam && PLATFORM_KINDS[openParam]) {
      openPlatform(openParam);
    }

    syncStatus();
    setInterval(syncStatus, 5000);
  }

  // Diagnostics page
  function initDebug() {
    const noticeEl = document.getElementById("debug-notice");
    const runtimeEl = document.getElementById("debug-runtime");
    const rotateBtn = document.getElementById("rotate-token-btn");
    const recycleBtn = document.getElementById("recycle-chrome-btn");
    const eventsBody = document.getElementById("events-body");
    const sampleSelect = document.getElementById("sample-source-select");
    const samplesContainer = document.getElementById("samples-container");

    async function loadSamples() {
      const sourceID = sampleSelect.value;
      if (!sourceID) {
        samplesContainer.innerHTML = '<div class="sample-card muted">Select a source to inspect captured API payloads.</div>';
        return;
      }
      try {
        const samples = await api("/api/samples/" + encodeURIComponent(sourceID));
        samplesContainer.innerHTML = "";
        if (!samples || samples.length === 0) {
          const empty = document.createElement("div");
          empty.className = "sample-card muted";
          empty.textContent = "No capture samples stored for this source yet.";
          samplesContainer.appendChild(empty);
          return;
        }
        samples.forEach(function (s) {
          const card = document.createElement("div");
          card.className = "sample-card";

          const meta = document.createElement("div");
          meta.className = "sample-meta";
          const urlSpan = document.createElement("span");
          urlSpan.className = "mono";
          urlSpan.textContent = "HTTP " + s.status_code + " " + s.request_url;
          const timeSpan = document.createElement("span");
          timeSpan.textContent = formatRelativeTime(s.captured_at) + " (" + s.captured_at + ")";
          meta.appendChild(urlSpan);
          meta.appendChild(timeSpan);

          const pre = document.createElement("pre");
          pre.className = "code-block";
          let formatted = s.body || "";
          try {
            formatted = JSON.stringify(JSON.parse(formatted), null, 2);
          } catch (_e) {
            // Keep raw body when truncated or non-JSON.
          }
          pre.textContent = formatted;

          card.appendChild(meta);
          card.appendChild(pre);
          samplesContainer.appendChild(card);
        });
      } catch (err) {
        showNotice(noticeEl, err.message, "err");
      }
    }

    async function refresh() {
      try {
        const status = await api("/api/status");
        bindGlobalTopbar(status);
        if (runtimeEl) {
          runtimeEl.textContent =
            "Version " +
            status.version +
            (status.commit ? " (" + status.commit + ")" : "") +
            " | Supervisor: " +
            status.supervisor_state +
            " | VNC clients: " +
            status.active_vnc_clients;
        }

        const prevSelected = sampleSelect.value;
        sampleSelect.innerHTML = '<option value="">Choose a source...</option>';
        (status.sources || []).forEach(function (src) {
          const opt = document.createElement("option");
          opt.value = String(src.id);
          opt.textContent = (PLATFORM_NAMES[src.platform] || src.platform) + " / " + src.title;
          sampleSelect.appendChild(opt);
        });
        if (prevSelected) {
          sampleSelect.value = prevSelected;
        }

        const events = await api("/api/events");
        eventsBody.innerHTML = "";
        if (!events || events.length === 0) {
          const tr = document.createElement("tr");
          const td = document.createElement("td");
          td.colSpan = 5;
          td.className = "muted";
          td.textContent = "No system events recorded.";
          tr.appendChild(td);
          eventsBody.appendChild(tr);
        } else {
          events.forEach(function (ev) {
            const tr = document.createElement("tr");

            const tdLvl = document.createElement("td");
            const pill = document.createElement("span");
            pill.className = "pill " + (ev.level === "error" ? "err" : ev.level === "warn" ? "warn" : "muted");
            pill.textContent = ev.level || "info";
            tdLvl.appendChild(pill);

            const tdPlat = document.createElement("td");
            tdPlat.textContent = PLATFORM_NAMES[ev.platform] || ev.platform || "system";

            const tdTime = document.createElement("td");
            tdTime.textContent = formatRelativeTime(ev.created_at);
            tdTime.title = ev.created_at || "";

            const tdTitle = document.createElement("td");
            tdTitle.textContent = ev.title;

            const tdMsg = document.createElement("td");
            tdMsg.textContent = ev.message;

            tr.appendChild(tdLvl);
            tr.appendChild(tdPlat);
            tr.appendChild(tdTime);
            tr.appendChild(tdTitle);
            tr.appendChild(tdMsg);
            eventsBody.appendChild(tr);
          });
        }

        if (sampleSelect.value) {
          await loadSamples();
        }
      } catch (err) {
        if (err.status === 401) {
          window.location.href = "/login";
          return;
        }
        showNotice(noticeEl, err.message, "err");
      }
    }

    sampleSelect.addEventListener("change", loadSamples);

    rotateBtn.addEventListener("click", async function () {
      if (!window.confirm("Rotate the feed bearer token? Existing feed subscriptions will stop working until updated.")) {
        return;
      }
      clearNotice(noticeEl);
      rotateBtn.disabled = true;
      try {
        await api("/api/token/rotate", { method: "POST" });
        showNotice(noticeEl, "Feed token rotated. Update your reader URLs from the Dashboard.", "ok");
        await refresh();
      } catch (err) {
        showNotice(noticeEl, err.message, "err");
      } finally {
        rotateBtn.disabled = false;
      }
    });

    recycleBtn.addEventListener("click", async function () {
      clearNotice(noticeEl);
      recycleBtn.disabled = true;
      const prev = recycleBtn.textContent;
      recycleBtn.textContent = "Recycling Chrome...";
      try {
        await api("/api/chrome/recycle", { method: "POST" });
        showNotice(noticeEl, "Chrome restarted cleanly.", "ok");
        await refresh();
      } catch (err) {
        showNotice(noticeEl, err.message, "err");
      } finally {
        recycleBtn.textContent = prev;
        recycleBtn.disabled = false;
      }
    });

    setupTopbarHandlers(refresh);
    refresh();
  }

  function el(tag, cls, text) {
    const node = document.createElement(tag);
    if (cls) node.className = cls;
    if (text !== undefined && text !== null) node.textContent = text;
    return node;
  }
  function extLink(href, text, cls) {
    const a = el("a", cls, text);
    a.href = href;
    a.target = "_blank";
    a.rel = "noopener noreferrer";
    return a;
  }
  function safeHttpUrl(raw) {
    try {
      const u = new URL(String(raw || "").trim());
      return u.protocol === "http:" || u.protocol === "https:" ? u.href : "";
    } catch (_e) { return ""; }
  }
  function safeMediaUrl(raw) {
    const s = String(raw || "").trim();
    return (s.startsWith("/media/") && !s.startsWith("//") && !s.includes("\\")) ? s : safeHttpUrl(s);
  }
  function safeActionUrl(raw) {
    const s = String(raw || "").trim();
    return (s.startsWith("/") && !s.startsWith("//") && !s.includes(":") && !s.includes("\\")) ? s : safeHttpUrl(s);
  }
  function authorLabel(name, handle) {
    const h = handle ? "@" + handle.replace(/^@/, "") : "";
    return name && h ? name + " (" + h + ")" : (name || h || "Unknown");
  }
  function formatMetrics(m) {
    if (!m) return "";
    return [["likes", m.likes], ["reposts", m.reposts], ["replies", m.replies], ["quotes", m.quotes], ["bookmarks", m.bookmarks], ["views", m.views]]
      .filter(function (x) { return x[1] > 0; })
      .map(function (x) { return x[1] + " " + x[0]; })
      .join(" \u00b7 ");
  }

  function initPreviews() {
    const $ = function (id) { return document.getElementById(id); };
    const noticeEl = $("preview-notice"), feedList = $("preview-feed-list"), renderedEl = $("preview-rendered");
    const copyAtomBtn = $("preview-copy-atom"), copyJsonBtn = $("preview-copy-json");
    const p = new URLSearchParams(window.location.search), initScope = (p.get("scope") || "all").toLowerCase();
    const initPlat = (p.get("platform") || "").toLowerCase();
    const limitSelect = $("preview-limit");
    let activeLimit = ["25", "100", "250"].includes(p.get("limit")) ? p.get("limit") : "25";
    if (limitSelect) limitSelect.value = activeLimit;
    let activeSpec = initScope === "source" && p.get("source_id") ? { scope: "source", source_id: p.get("source_id") }
      : initScope === "platform" && PLATFORM_KINDS[initPlat] ? { scope: "platform", platform: initPlat }
      : initScope === "status" ? { scope: "status" } : { scope: "all" };
    let currentPreview = null, currentStatus = null, previewSeq = 0, previewAbort = null;
    function specQuery(spec) {
      if (spec.scope === "source") return "?scope=source&source_id=" + encodeURIComponent(spec.source_id);
      if (spec.scope === "platform") return "?scope=platform&platform=" + encodeURIComponent(spec.platform);
      return spec.scope === "status" ? "?scope=status" : "?scope=all";
    }
    function setTab(tab) {
      document.querySelectorAll("[data-preview-tab]").forEach(function (b) { const on = b.dataset.previewTab === tab; b.classList.toggle("active", on); b.setAttribute("aria-selected", on ? "true" : "false"); });
      renderedEl.classList.toggle("hidden", tab !== "rendered"); $("preview-atom-wrap").classList.toggle("hidden", tab !== "atom"); $("preview-json-wrap").classList.toggle("hidden", tab !== "json");
    }
    function appendAttachments(parent, links, media, permalink) {
      const safe = (links || []).filter(function (u) { return safeHttpUrl(u.resolved_url) || safeHttpUrl(u.raw_url); });
      if (safe.length) {
        const box = el("div", "preview-links");
        safe.forEach(function (u) {
          const href = safeHttpUrl(u.resolved_url) || safeHttpUrl(u.raw_url), row = el("div");
          row.appendChild(extLink(href, u.title || u.display_url || href));
          if (u.description) row.appendChild(el("span", "muted", " \u00b7 " + u.description));
          box.appendChild(row);
        });
        parent.appendChild(box);
      }
      const valid = (media || []).filter(function (m) { return safeMediaUrl(m.url); });
      if (!valid.length) return;
      const gallery = el("div", "preview-media"); let hasVideo = false;
      valid.forEach(function (m) {
        if (String(m.kind || "").toLowerCase() === "video") hasVideo = true;
        const img = document.createElement("img");
        img.src = safeMediaUrl(m.url); img.alt = m.alt_text || ""; img.loading = "lazy";
        gallery.appendChild(img);
      });
      parent.appendChild(gallery);
      if (hasVideo && safeHttpUrl(permalink)) parent.appendChild(extLink(safeHttpUrl(permalink), "Video post: watch original", "muted"));
    }
    function renderCards(data) {
      const items = data.scope === "status" ? data.events : data.entries;
      if (!items || !items.length) {
        const box = el("div", "preview-empty"), row = el("div", "btn-row"); box.appendChild(el("div", "muted", "No items captured in this feed yet."));
        if (activeSpec.scope === "source" && activeSpec.source_id) {
          const capBtn = el("button", "btn btn-sm btn-primary", "Capture now"); capBtn.type = "button";
          capBtn.addEventListener("click", async function () {
            clearNotice(noticeEl); capBtn.disabled = true; capBtn.textContent = "Capturing...";
            try { const r = await api("/api/sources/" + encodeURIComponent(activeSpec.source_id) + "/capture", { method: "POST" }); showNotice(noticeEl, "Captured " + r.captured_count + " posts.", "ok"); await refreshAll(true); }
            catch (err) { showNotice(noticeEl, err.message, "err"); capBtn.textContent = "Capture now"; capBtn.disabled = false; }
          });
          row.appendChild(capBtn);
        }
        const m = activeSpec.scope === "source" && currentStatus && (currentStatus.sources || []).find(function (s) { return String(s.id) === String(activeSpec.source_id); });
        const openPlat = activeSpec.scope === "platform" ? activeSpec.platform : (m ? m.platform : "");
        const bLink = el("a", "btn btn-sm", "Open Browser"); bLink.href = openPlat ? "/browser?open=" + encodeURIComponent(openPlat) : "/browser";
        row.appendChild(bLink); box.appendChild(row); renderedEl.replaceChildren(box); return;
      }
      const frag = document.createDocumentFragment();
      items.forEach(function (item) {
        const card = el("article", "preview-card"), head = el("div", "preview-card-head"), left = el("div", "preview-badges");
        const rawTime = data.scope === "status" ? item.created_at : item.published_at, ts = el("span", "muted", formatRelativeTime(rawTime));
        if (rawTime) ts.title = rawTime;
        if (data.scope === "status") {
          left.append(el("span", "pill " + (item.level === "error" ? "err" : item.level === "warn" ? "warn" : "muted"), item.level || "info"), el("strong", null, item.title));
          if (item.platform) left.insertBefore(el("span", "pill muted", PLATFORM_NAMES[item.platform] || item.platform), left.lastChild);
          head.append(left, ts); card.appendChild(head);
          if (item.message) card.appendChild(el("p", "preview-text", item.message));
          if (safeActionUrl(item.action_url)) { const a = el("a", null, "Open Feedback"); a.href = safeActionUrl(item.action_url); card.appendChild(a); }
        } else {
          const aUrl = safeHttpUrl(item.author_url), disp = authorLabel(item.author_name, item.author_handle);
          left.appendChild(aUrl ? extLink(aUrl, disp, "preview-author") : el("span", "preview-author", disp));
          if (item.platform) left.appendChild(el("span", "pill muted", PLATFORM_NAMES[item.platform] || item.platform));
          if (item.is_thread && item.part_count > 1) left.appendChild(el("span", "pill muted", "[Thread \u00b7 " + item.part_count + "]"));
          if (item.reposted_by) left.appendChild(el("span", "pill muted", "RT by " + item.reposted_by));
          if (item.reply_to_handle) left.appendChild(el("span", "pill muted", "Reply to @" + item.reply_to_handle.replace(/^@/, "")));
          if (item.settling) left.appendChild(el("span", "pill warn", "Settling"));
          head.append(left, ts); card.appendChild(head);
          (item.body_parts || []).forEach(function (text, idx, arr) {
            if (arr.length > 1) card.appendChild(el("div", "preview-part-label", "Part " + (idx + 1) + " of " + arr.length));
            if (text && text.trim()) card.appendChild(el("p", "preview-text", text));
          });
          appendAttachments(card, item.outbound_urls, item.media, item.permalink);
          if (item.quoted_post) {
            const qp = item.quoted_post, qBox = el("div", "preview-quote");
            qBox.appendChild(el("strong", null, authorLabel(qp.author_name, qp.author_handle)));
            if (qp.body_text) qBox.appendChild(el("p", "preview-text", qp.body_text));
            appendAttachments(qBox, qp.outbound_urls, qp.media, qp.permalink);
            if (safeHttpUrl(qp.permalink)) qBox.appendChild(extLink(safeHttpUrl(qp.permalink), "Quoted post", "muted"));
            card.appendChild(qBox);
          }
          const footer = el("div", "preview-footer"), stats = formatMetrics(item.metrics), perm = safeHttpUrl(item.permalink);
          if (stats) footer.appendChild(el("span", null, stats));
          if (perm) footer.appendChild(extLink(perm, "View original"));
          if (footer.childNodes.length) card.appendChild(footer);
        }
        frag.appendChild(card);
      });
      renderedEl.replaceChildren(frag);
    }
    function renderRail(status) {
      const frag = document.createDocumentFragment();
      function addBtn(label, spec, metaText, pillText) {
        const same = activeSpec.scope === spec.scope && String(activeSpec.platform || "") === String(spec.platform || "") && String(activeSpec.source_id || "") === String(spec.source_id || "");
        const btn = el("button", "feed-nav-btn" + (same ? " active" : "")); btn.type = "button"; btn.appendChild(el("span", "feed-nav-main", label));
        if (metaText || pillText) { const meta = el("span", "feed-nav-meta"); if (pillText) meta.appendChild(el("span", "pill muted", pillText)); if (metaText) meta.appendChild(el("span", "mono", metaText)); btn.appendChild(meta); }
        btn.addEventListener("click", function () { activeSpec = spec; renderRail(currentStatus); loadPreview(spec, true); });
        frag.appendChild(btn);
      }
      frag.appendChild(el("div", "preview-group", "Combined")); addBtn("All Platforms", { scope: "all" }); addBtn("Feedback Status", { scope: "status" });
      frag.appendChild(el("div", "preview-group", "Platforms"));
      ((status && status.platforms) || [{ name: "x" }, { name: "threads" }, { name: "linkedin" }]).forEach(function (pl) { addBtn("All " + (PLATFORM_NAMES[pl.name] || pl.name), { scope: "platform", platform: pl.name }, pl.enabled === false ? "off" : ""); });
      frag.appendChild(el("div", "preview-group", "Sources and searches")); const srcs = (status && status.sources) || [];
      if (!srcs.length) frag.appendChild(el("div", "muted", "No sources configured."));
      srcs.forEach(function (src) { addBtn(src.title, { scope: "source", source_id: String(src.id) }, String(src.stored_item_count || 0) + (src.enabled ? "" : " off"), PLATFORM_NAMES[src.platform] || src.platform); });
      feedList.replaceChildren(frag);
    }
    async function loadPreview(spec, updateURL, preserveNotice) {
      const seq = ++previewSeq;
      if (previewAbort) { previewAbort.abort(); previewAbort = null; }
      const controller = typeof AbortController !== "undefined" ? new AbortController() : null;
      previewAbort = controller;
      if (!preserveNotice) clearNotice(noticeEl);
      const qs = specQuery(spec);
      const urlQS = activeLimit !== "25" ? qs + "&limit=" + encodeURIComponent(activeLimit) : qs;
      if (updateURL) window.history.replaceState(null, "", "/previews" + urlQS);
      try {
        const data = await api("/api/preview" + qs + "&limit=" + encodeURIComponent(activeLimit), controller ? { signal: controller.signal } : undefined);
        if (seq !== previewSeq) return;
        currentPreview = data;
        $("preview-title").textContent = data.title || "Feed Preview";
        const shown = data.total_items || 0;
        const stored = data.stored_total !== undefined && data.stored_total !== null ? data.stored_total : shown;
        const defLimit = data.feed_default_limit || 100;
        if (data.scope === "status") {
          $("preview-meta").textContent = (stored === 0 ? "0 events" : "Showing " + shown + " of " + stored + " events") + (data.subtitle ? " \u00b7 " + data.subtitle : "");
        } else {
          const entryLabel = shown === 1 ? "entry" : "entries";
          const postLabel = stored === 1 ? "stored post" : "stored posts";
          $("preview-meta").textContent = (stored === 0 ? "0 stored posts" : "Showing " + shown + " " + entryLabel + " from " + stored + " " + postLabel) + " \u00b7 Feeds serve latest " + defLimit + " (?limit=1..500)";
        }
        $("preview-atom").textContent = data.atom_xml || ""; $("preview-json").textContent = data.json_feed || ""; copyAtomBtn.disabled = !data.atom_url; copyJsonBtn.disabled = !data.json_url; renderCards(data);
      } catch (err) {
        if (seq !== previewSeq || (err && err.name === "AbortError")) return;
        if (err.status === 401) { window.location.href = "/login"; return; }
        currentPreview = null; $("preview-title").textContent = "Preview unavailable"; $("preview-meta").textContent = "";
        $("preview-atom").textContent = ""; $("preview-json").textContent = ""; copyAtomBtn.disabled = true; copyJsonBtn.disabled = true; renderedEl.replaceChildren();
        showNotice(noticeEl, err.message, "err");
      }
    }
    async function refreshAll(preserveNotice) {
      try { currentStatus = await api("/api/status"); bindGlobalTopbar(currentStatus); renderRail(currentStatus); await loadPreview(activeSpec, false, Boolean(preserveNotice)); }
      catch (err) { if (err.status === 401) { window.location.href = "/login"; return; } showNotice(noticeEl, err.message, "err"); }
    }
    document.querySelectorAll("[data-preview-tab]").forEach(function (btn) { btn.addEventListener("click", function () { setTab(btn.dataset.previewTab); }); });
    $("preview-refresh-btn").addEventListener("click", function () { refreshAll(false); });
    if (limitSelect) limitSelect.addEventListener("change", function () { activeLimit = limitSelect.value || "25"; loadPreview(activeSpec, true); });
    copyAtomBtn.addEventListener("click", function () { if (currentPreview && currentPreview.atom_url) copyText(currentPreview.atom_url, copyAtomBtn); });
    copyJsonBtn.addEventListener("click", function () { if (currentPreview && currentPreview.json_url) copyText(currentPreview.json_url, copyJsonBtn); });
    setupTopbarHandlers(refreshAll); setTab("rendered"); refreshAll();
  }

  if (PAGE === "setup") {
    initAuthForm("/api/auth/setup");
  } else if (PAGE === "login") {
    initAuthForm("/api/auth/login");
  } else if (PAGE === "dashboard") {
    initDashboard();
  } else if (PAGE === "previews") {
    initPreviews();
  } else if (PAGE === "browser") {
    initBrowser();
  } else if (PAGE === "debug") {
    initDebug();
  }
})();
