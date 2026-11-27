"use strict";

(() => {
  const DOMAIN_LABELS = {
    pim: "PIM (/mcp/pim)",
    knowledge: "Knowledge (/mcp/knowledge)",
    home: "Home (/mcp/home)",
    ops: "Ops — Admin Only (/mcp/ops)",
  };

  let csrfToken = "";

  const bannerEl = document.getElementById("banner");
  const userControlsEl = document.getElementById("user-controls");
  const loginViewEl = document.getElementById("login-view");
  const dashboardViewEl = document.getElementById("dashboard-view");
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

  function renderUserControls(me) {
    clearElement(userControlsEl);
    const label = document.createElement("span");
    label.textContent = me.email + (me.is_admin ? " (admin)" : "");
    userControlsEl.appendChild(label);

    const logoutBtn = document.createElement("button");
    logoutBtn.type = "button";
    logoutBtn.className = "btn";
    logoutBtn.textContent = "Sign out";
    logoutBtn.addEventListener("click", async () => {
      await apiFetch("/auth/logout", { method: "POST" });
      window.location.reload();
    });
    userControlsEl.appendChild(logoutBtn);
  }

  function buildServiceCard(svc) {
    const card = document.createElement("form");
    card.className = "card";
    card.autocomplete = "off";

    const head = document.createElement("div");
    head.className = "service-head";

    const titleWrap = document.createElement("div");
    const h2 = document.createElement("h2");
    h2.className = "service-title";
    h2.textContent = svc.label;
    titleWrap.appendChild(h2);

    const badge = document.createElement("span");
    badge.className = "badge " + (svc.configured ? "badge-ok" : "badge-off");
    badge.textContent = svc.configured ? "Configured" : "Not set";

    head.appendChild(titleWrap);
    head.appendChild(badge);
    card.appendChild(head);

    const desc = document.createElement("p");
    desc.className = "service-desc";
    desc.textContent = svc.description;
    card.appendChild(desc);

    const meta = document.createElement("div");
    meta.className = "meta";
    meta.textContent = svc.configured && svc.updated_at
      ? "Last updated: " + formatDate(svc.updated_at)
      : "No key stored yet.";
    card.appendChild(meta);

    const inputs = {};
    for (const f of svc.fields) {
      const wrap = document.createElement("div");
      wrap.className = "field";

      const label = document.createElement("label");
      const inputId = "fld-" + svc.service + "-" + f.name;
      label.setAttribute("for", inputId);
      label.textContent = f.label + (f.required ? " *" : "");
      wrap.appendChild(label);

      const input = document.createElement("input");
      input.id = inputId;
      input.name = f.name;
      input.type = f.secret ? "password" : "text";
      input.autocomplete = f.secret ? "new-password" : "off";
      input.spellcheck = false;
      input.placeholder = svc.configured && f.secret
        ? "Saved (enter new value to rotate)"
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
    testBtn.textContent = "Test Connection";

    const delBtn = document.createElement("button");
    delBtn.type = "button";
    delBtn.className = "btn btn-danger";
    delBtn.textContent = "Delete";
    delBtn.disabled = !svc.configured;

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
        for (const el of Object.values(inputs)) {
          el.value = "";
        }
        badge.className = "badge badge-ok";
        badge.textContent = "Configured";
        meta.textContent = "Last updated: " + formatDate(res.data.updated_at);
        delBtn.disabled = false;
        setCardStatus("Saved and encrypted.", false);
      } else {
        setCardStatus(res.data.error || "Save failed (" + res.status + ")", true);
      }
    });

    testBtn.addEventListener("click", async () => {
      testBtn.disabled = true;
      setCardStatus("Testing connection...", false);
      const payload = collectPayload();
      const res = await apiFetch("/api/keys/" + encodeURIComponent(svc.service) + "/test", {
        method: "POST",
        body: JSON.stringify(payload),
      });
      testBtn.disabled = false;
      if (res.ok && res.data.ok) {
        setCardStatus("Connection OK (HTTP " + res.data.http_status + ").", false);
      } else {
        const st = res.data.status || res.data.error || "failed";
        const code = res.data.http_status ? " (HTTP " + res.data.http_status + ")" : "";
        setCardStatus("Test failed: " + st + code, true);
      }
    });

    delBtn.addEventListener("click", async () => {
      delBtn.disabled = true;
      setCardStatus("Deleting...", false);
      const res = await apiFetch("/api/keys/" + encodeURIComponent(svc.service), {
        method: "DELETE",
      });
      if (res.ok) {
        badge.className = "badge badge-off";
        badge.textContent = "Not set";
        meta.textContent = "No key stored yet.";
        setCardStatus("Deleted.", false);
      } else {
        delBtn.disabled = false;
        setCardStatus(res.data.error || "Delete failed (" + res.status + ")", true);
      }
    });

    return card;
  }

  function renderServices(services) {
    clearElement(servicesRootEl);
    const byDomain = new Map();
    for (const svc of services) {
      if (!byDomain.has(svc.domain)) {
        byDomain.set(svc.domain, []);
      }
      byDomain.get(svc.domain).push(svc);
    }

    for (const domain of ["pim", "knowledge", "home", "ops"]) {
      const list = byDomain.get(domain);
      if (!list || list.length === 0) continue;

      const sec = document.createElement("section");
      sec.className = "domain-section";

      const heading = document.createElement("h2");
      heading.className = "domain-heading";
      heading.textContent = DOMAIN_LABELS[domain] || domain;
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
      showBanner("Failed to load service list (" + keysRes.status + ").", "err");
      return;
    }
    renderServices(keysRes.data.services || []);
  }

  init().catch(() => {
    showBanner("Unable to reach server.", "err");
  });
})();
