"use strict";

(() => {
  const DOMAIN_ORDER = ["pim", "knowledge", "home", "ops"];
  const DOMAIN_LABELS = {
    pim: "PIM",
    knowledge: "Knowledge",
    home: "Home",
    ops: "Ops",
  };
  const DOMAIN_HEADINGS = {
    pim: "PIM — /mcp/pim",
    knowledge: "Knowledge — /mcp/knowledge",
    home: "Home — /mcp/home",
    ops: "Ops (Admin) — /mcp/ops",
  };

  let csrfToken = "";
  let servicesState = [];
  let activeDomain = "all";

  const bannerEl = document.getElementById("banner");
  const userControlsEl = document.getElementById("user-controls");
  const loginViewEl = document.getElementById("login-view");
  const dashboardViewEl = document.getElementById("dashboard-view");
  const summaryPillEl = document.getElementById("summary-pill");
  const domainTabsEl = document.getElementById("domain-tabs");
  const servicesRootEl = document.getElementById("services-root");

  function showBanner(msg, kind) {
    bannerEl.textContent = msg;
    bannerEl.className = "banner " + (kind === "err" ? "err" : "ok");
  }

  function clearElement(el) {
    while (el.firstChild) {
      el.removeChild(el.firstChild);
    }
  }

  async function apiFetch(url, options) {
    const opts = Object.assign({ credentials: "same-origin" }, options || {});
    opts.headers = Object.assign({ Accept: "application/json" }, opts.headers || {});
    if (opts.method && opts.method !== "GET" && opts.method !== "HEAD") {
      opts.headers["X-CSRF-Token"] = csrfToken;
      if (opts.body && !opts.headers["Content-Type"]) {
        opts.headers["Content-Type"] = "application/json";
      }
    }
    const resp = await fetch(url, opts);
    let data = {};
    try {
      data = await resp.json();
    } catch (_) {
      data = {};
    }
    return { ok: resp.ok, status: resp.status, data };
  }

  function formatDate(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return iso;
    return d.toLocaleString();
  }

  function updateSummaryPill() {
    const total = servicesState.length;
    const configured = servicesState.filter((s) => s.configured).length;
    summaryPillEl.textContent = configured + " / " + total + " configured";
  }

  function renderUserControls(me) {
    clearElement(userControlsEl);

    const pill = document.createElement("span");
    pill.className = "user-pill";
    const emailSpan = document.createElement("span");
    emailSpan.textContent = me.email;
    pill.appendChild(emailSpan);

    if (me.is_admin) {
      const chip = document.createElement("span");
      chip.className = "role-chip";
      chip.textContent = "admin";
      pill.appendChild(chip);
    }
    userControlsEl.appendChild(pill);

    const logoutBtn = document.createElement("button");
    logoutBtn.type = "button";
    logoutBtn.className = "btn btn-ghost";
    logoutBtn.textContent = "Sign out";
    logoutBtn.addEventListener("click", async () => {
      await apiFetch("/auth/logout", { method: "POST" });
      window.location.reload();
    });
    userControlsEl.appendChild(logoutBtn);
  }

  function renderDomainTabs() {
    clearElement(domainTabsEl);
    const present = new Set(servicesState.map((s) => s.domain));
    const tabs = [{ id: "all", label: "All" }];
    for (const d of DOMAIN_ORDER) {
      if (present.has(d)) {
        tabs.push({ id: d, label: DOMAIN_LABELS[d] || d });
      }
    }

    for (const t of tabs) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.role = "tab";
      btn.className = "tab-btn" + (activeDomain === t.id ? " active" : "");
      btn.setAttribute("aria-selected", activeDomain === t.id ? "true" : "false");
      btn.textContent = t.label;
      btn.addEventListener("click", () => {
        activeDomain = t.id;
        renderDomainTabs();
        renderServices();
      });
      domainTabsEl.appendChild(btn);
    }
  }

  function buildServiceCard(svc) {
    const card = document.createElement("form");
    card.className = "card";
    card.autocomplete = "off";

    const head = document.createElement("div");
    head.className = "service-head";

    const h2 = document.createElement("h2");
    h2.className = "service-title";
    h2.textContent = svc.label;

    const badge = document.createElement("span");
    badge.className = "badge " + (svc.configured ? "badge-ok" : "badge-off");
    badge.textContent = svc.configured ? "Configured" : "Not set";

    head.appendChild(h2);
    head.appendChild(badge);
    card.appendChild(head);

    const desc = document.createElement("p");
    desc.className = "service-desc";
    desc.textContent = svc.description;
    card.appendChild(desc);

    const meta = document.createElement("div");
    meta.className = "meta" + (svc.configured && svc.updated_at ? "" : " hidden");
    meta.textContent = svc.configured && svc.updated_at
      ? "Updated " + formatDate(svc.updated_at)
      : "";
    card.appendChild(meta);

    const inputs = {};
    for (const f of svc.fields) {
      const wrap = document.createElement("div");
      wrap.className = "field";

      const label = document.createElement("label");
      const inputId = "fld-" + svc.service + "-" + f.name;
      label.setAttribute("for", inputId);
      label.textContent = f.label;
      wrap.appendChild(label);

      const input = document.createElement("input");
      input.id = inputId;
      input.name = f.name;
      input.type = f.secret ? "password" : "text";
      input.autocomplete = f.secret ? "new-password" : "off";
      input.spellcheck = false;
      input.placeholder = svc.configured && f.secret
        ? "Saved (enter new value to replace)"
        : (f.placeholder || "");
      wrap.appendChild(input);

      if (f.hint) {
        const hint = document.createElement("div");
        hint.className = "field-hint";
        hint.textContent = f.hint;
        wrap.appendChild(hint);
      }
      inputs[f.name] = input;
      card.appendChild(wrap);
    }

    const actions = document.createElement("div");
    actions.className = "actions";

    const saveBtn = document.createElement("button");
    saveBtn.type = "submit";
    saveBtn.className = "btn btn-primary";
    saveBtn.textContent = "Save";

    const testBtn = document.createElement("button");
    testBtn.type = "button";
    testBtn.className = "btn";
    testBtn.textContent = "Test";

    const delBtn = document.createElement("button");
    delBtn.type = "button";
    delBtn.className = "btn btn-danger" + (svc.configured ? "" : " hidden");
    delBtn.textContent = "Delete";

    actions.appendChild(saveBtn);
    actions.appendChild(testBtn);
    actions.appendChild(delBtn);
    card.appendChild(actions);

    const statusEl = document.createElement("div");
    statusEl.className = "card-status";
    card.appendChild(statusEl);

    function collectPayload() {
      const payload = {};
      for (const [k, el] of Object.entries(inputs)) {
        const v = el.value.trim();
        if (v) payload[k] = v;
      }
      return payload;
    }

    function setCardStatus(msg, isErr) {
      statusEl.textContent = msg;
      statusEl.className = "card-status " + (isErr ? "err" : "ok");
    }

    card.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      saveBtn.disabled = true;
      setCardStatus("Saving...", false);
      const res = await apiFetch("/api/keys/" + encodeURIComponent(svc.service), {
        method: "PUT",
        body: JSON.stringify(collectPayload()),
      });
      saveBtn.disabled = false;
      if (res.ok) {
        svc.configured = true;
        svc.updated_at = res.data.updated_at;
        for (const f of svc.fields) {
          const el = inputs[f.name];
          el.value = "";
          if (f.secret) {
            el.placeholder = "Saved (enter new value to replace)";
          }
        }
        badge.className = "badge badge-ok";
        badge.textContent = "Configured";
        meta.textContent = "Updated " + formatDate(svc.updated_at);
        meta.classList.remove("hidden");
        delBtn.classList.remove("hidden");
        updateSummaryPill();
        setCardStatus("Saved.", false);
      } else {
        setCardStatus(res.data.error || "Save failed (" + res.status + ")", true);
      }
    });

    testBtn.addEventListener("click", async () => {
      testBtn.disabled = true;
      setCardStatus("Testing...", false);
      const payload = collectPayload();
      const res = await apiFetch("/api/keys/" + encodeURIComponent(svc.service) + "/test", {
        method: "POST",
        body: JSON.stringify(payload),
      });
      testBtn.disabled = false;
      if (res.ok && res.data.ok) {
        setCardStatus("Connected (HTTP " + res.data.http_status + ").", false);
      } else {
        const st = res.data.status || res.data.error || "failed";
        const code = res.data.http_status ? " (HTTP " + res.data.http_status + ")" : "";
        setCardStatus("Failed: " + st + code, true);
      }
    });

    delBtn.addEventListener("click", async () => {
      delBtn.disabled = true;
      setCardStatus("Deleting...", false);
      const res = await apiFetch("/api/keys/" + encodeURIComponent(svc.service), {
        method: "DELETE",
      });
      delBtn.disabled = false;
      if (res.ok) {
        svc.configured = false;
        svc.updated_at = null;
        for (const f of svc.fields) {
          if (f.secret) {
            inputs[f.name].placeholder = f.placeholder || "";
          }
        }
        badge.className = "badge badge-off";
        badge.textContent = "Not set";
        meta.textContent = "";
        meta.classList.add("hidden");
        delBtn.classList.add("hidden");
        updateSummaryPill();
        setCardStatus("Deleted.", false);
      } else {
        setCardStatus(res.data.error || "Delete failed (" + res.status + ")", true);
      }
    });

    return card;
  }

  function renderServices() {
    clearElement(servicesRootEl);
    const byDomain = new Map();
    for (const svc of servicesState) {
      if (activeDomain !== "all" && svc.domain !== activeDomain) continue;
      if (!byDomain.has(svc.domain)) {
        byDomain.set(svc.domain, []);
      }
      byDomain.get(svc.domain).push(svc);
    }

    for (const domain of DOMAIN_ORDER) {
      const list = byDomain.get(domain);
      if (!list || list.length === 0) continue;

      const sec = document.createElement("section");
      sec.className = "domain-section";

      const heading = document.createElement("h2");
      heading.className = "domain-heading";
      heading.textContent = DOMAIN_HEADINGS[domain] || domain;
      sec.appendChild(heading);

      const grid = document.createElement("div");
      grid.className = "service-grid";
      for (const svc of list) {
        grid.appendChild(buildServiceCard(svc));
      }
      sec.appendChild(grid);
      servicesRootEl.appendChild(sec);
    }
  }

  async function init() {
    const meRes = await apiFetch("/api/me");
    if (!meRes.ok || !meRes.data.authenticated) {
      loginViewEl.classList.remove("hidden");
      return;
    }
    csrfToken = meRes.data.csrf_token || "";
    renderUserControls(meRes.data);
    dashboardViewEl.classList.remove("hidden");

    const keysRes = await apiFetch("/api/keys");
    if (!keysRes.ok) {
      showBanner("Failed to load services (" + keysRes.status + ").", "err");
      return;
    }
    servicesState = keysRes.data.services || [];
    updateSummaryPill();
    renderDomainTabs();
    renderServices();
  }

  init().catch(() => {
    showBanner("Unable to reach server.", "err");
  });
})();
