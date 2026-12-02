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
  const accessKeysSectionEl = document.getElementById("access-keys-section");
  const accessKeysListEl = document.getElementById("access-keys-list");
  const accessKeyFormEl = document.getElementById("access-key-form");
  const accessKeyCreatedEl = document.getElementById("access-key-created");

  let accessKeysEnabled = false;
  let adminMode = false;
  let accessKeysState = [];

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

  // ----- MCP access keys (issue / list / revoke) -----

  const DOMAIN_CHOICES = [
    { id: "pim", label: "PIM" },
    { id: "knowledge", label: "Knowledge" },
    { id: "home", label: "Home" },
    { id: "ops", label: "Ops (admin)" },
  ];

  function makeChip(text, cls) {
    const chip = document.createElement("span");
    chip.className = "chip" + (cls ? " " + cls : "");
    chip.textContent = text;
    return chip;
  }

  function statusOf(key) {
    if (key.revoked_at) return "Revoked";
    if (key.expires_at && new Date(key.expires_at).getTime() <= Date.now()) return "Expired";
    return "Active";
  }

  function keyStatusBadge(key) {
    const status = statusOf(key);
    const badge = document.createElement("span");
    badge.className = "badge " + (status === "Active" ? "badge-ok" : "badge-off");
    badge.textContent = status;
    return badge;
  }

  function clearAccessKeyReveal() {
    clearElement(accessKeyCreatedEl);
    accessKeyCreatedEl.classList.add("hidden");
  }

  function showAccessKeyReveal(rawKey) {
    clearElement(accessKeyCreatedEl);

    const h3 = document.createElement("h3");
    h3.className = "service-title";
    h3.textContent = "Save your new access key now";
    accessKeyCreatedEl.appendChild(h3);

    const note = document.createElement("p");
    note.className = "service-desc";
    note.textContent = "This key is shown only once and cannot be recovered later.";
    accessKeyCreatedEl.appendChild(note);

    const code = document.createElement("code");
    code.className = "key-reveal";
    code.textContent = rawKey;
    accessKeyCreatedEl.appendChild(code);

    const actions = document.createElement("div");
    actions.className = "actions";
    const copyBtn = document.createElement("button");
    copyBtn.type = "button";
    copyBtn.className = "btn btn-primary";
    copyBtn.textContent = "Copy key";
    const doneBtn = document.createElement("button");
    doneBtn.type = "button";
    doneBtn.className = "btn";
    doneBtn.textContent = "Done";
    doneBtn.addEventListener("click", clearAccessKeyReveal);
    actions.appendChild(copyBtn);
    actions.appendChild(doneBtn);
    accessKeyCreatedEl.appendChild(actions);

    const copied = document.createElement("div");
    copied.className = "card-status";
    accessKeyCreatedEl.appendChild(copied);

    copyBtn.addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(rawKey);
        copied.textContent = "Copied to clipboard.";
        copied.className = "card-status ok";
      } catch (_) {
        const range = document.createRange();
        range.selectNodeContents(code);
        const selection = window.getSelection();
        if (selection) {
          selection.removeAllRanges();
          selection.addRange(range);
          copied.textContent = "Key selected — copy it now.";
          copied.className = "card-status ok";
        }
      }
    });

    accessKeyCreatedEl.classList.remove("hidden");
  }

  function buildAccessKeyRow(key) {
    const row = document.createElement("div");
    row.className = "access-key-row";

    const main = document.createElement("div");
    main.className = "access-key-main";

    const head = document.createElement("div");
    head.className = "service-head";
    const name = document.createElement("span");
    name.className = "access-key-name";
    name.textContent = key.name;
    head.appendChild(name);
    head.appendChild(keyStatusBadge(key));
    main.appendChild(head);

    const chips = document.createElement("div");
    chips.className = "chip-row";
    chips.appendChild(makeChip(key.kind === "bridge" ? "Shared bridge" : "Personal", "chip-kind"));
    for (const d of key.domains || []) chips.appendChild(makeChip(d));
    for (const s of key.scopes || []) chips.appendChild(makeChip(s, "chip-scope"));
    main.appendChild(chips);

    const meta = document.createElement("div");
    meta.className = "key-meta";
    const parts = [key.prefix];
    if (key.created_at) parts.push("created " + formatDate(key.created_at));
    if (key.expires_at) parts.push("expires " + formatDate(key.expires_at));
    if (key.last_used_at) parts.push("last used " + formatDate(key.last_used_at));
    meta.textContent = parts.join(" · ");
    main.appendChild(meta);

    row.appendChild(main);

    if (statusOf(key) === "Active") {
      const revokeBtn = document.createElement("button");
      revokeBtn.type = "button";
      revokeBtn.className = "btn btn-danger";
      revokeBtn.textContent = "Revoke";
      revokeBtn.addEventListener("click", async () => {
        revokeBtn.disabled = true;
        const res = await apiFetch("/api/access-keys/" + encodeURIComponent(key.key_id), {
          method: "DELETE",
        });
        revokeBtn.disabled = false;
        if (res.ok) {
          await loadAccessKeys();
          renderAccessKeyList();
        } else {
          showBanner(res.data.error || "Revoke failed (" + res.status + ").", "err");
        }
      });
      row.appendChild(revokeBtn);
    }

    return row;
  }

  function renderAccessKeyList() {
    clearElement(accessKeysListEl);
    if (accessKeysState.length === 0) {
      const empty = document.createElement("p");
      empty.className = "access-keys-hint";
      empty.textContent = "No access keys yet.";
      accessKeysListEl.appendChild(empty);
      return;
    }
    for (const key of accessKeysState) {
      accessKeysListEl.appendChild(buildAccessKeyRow(key));
    }
  }

  function renderAccessKeyForm() {
    clearElement(accessKeyFormEl);

    const title = document.createElement("h3");
    title.className = "service-title";
    title.textContent = "Create an access key";
    accessKeyFormEl.appendChild(title);

    const nameRow = document.createElement("div");
    nameRow.className = "form-row";
    const nameLabel = document.createElement("label");
    nameLabel.setAttribute("for", "ak-name");
    nameLabel.textContent = "Label";
    const nameInput = document.createElement("input");
    nameInput.id = "ak-name";
    nameInput.type = "text";
    nameInput.maxLength = 100;
    nameInput.placeholder = "e.g. laptop agent";
    nameRow.appendChild(nameLabel);
    nameRow.appendChild(nameInput);
    accessKeyFormEl.appendChild(nameRow);

    let kind = "personal";
    if (adminMode) {
      const kindRow = document.createElement("div");
      kindRow.className = "form-row";
      const kindLabel = document.createElement("div");
      kindLabel.className = "flabel";
      kindLabel.textContent = "Kind";
      kindRow.appendChild(kindLabel);
      const group = document.createElement("div");
      group.className = "check-group";
      const choices = [
        { id: "personal", label: "Personal agent" },
        { id: "bridge", label: "Shared OpenWebUI (bridge)" },
      ];
      for (const choice of choices) {
        const radio = document.createElement("input");
        radio.type = "radio";
        radio.name = "ak-kind";
        radio.value = choice.id;
        radio.checked = choice.id === "personal";
        const lbl = document.createElement("label");
        lbl.appendChild(radio);
        lbl.appendChild(document.createTextNode(" " + choice.label));
        radio.addEventListener("change", () => {
          kind = choice.id;
        });
        group.appendChild(lbl);
      }
      kindRow.appendChild(group);
      accessKeyFormEl.appendChild(kindRow);
    }

    const domainRow = document.createElement("div");
    domainRow.className = "form-row";
    const domainLabel = document.createElement("div");
    domainLabel.className = "flabel";
    domainLabel.textContent = "Domains";
    domainRow.appendChild(domainLabel);
    const domainGroup = document.createElement("div");
    domainGroup.className = "check-group";
    const domainChecks = {};
    for (const d of DOMAIN_CHOICES) {
      if (d.id === "ops" && !adminMode) continue;
      const check = document.createElement("input");
      check.type = "checkbox";
      check.value = d.id;
      check.checked = d.id !== "ops";
      const lbl = document.createElement("label");
      lbl.appendChild(check);
      lbl.appendChild(document.createTextNode(" " + d.label));
      domainGroup.appendChild(lbl);
      domainChecks[d.id] = check;
    }
    domainRow.appendChild(domainGroup);
    accessKeyFormEl.appendChild(domainRow);
    const opsCheck = domainChecks.ops || null;

    const scopeRow = document.createElement("div");
    scopeRow.className = "form-row";
    const scopeLabel = document.createElement("div");
    scopeLabel.className = "flabel";
    scopeLabel.textContent = "Permissions";
    scopeRow.appendChild(scopeLabel);
    const scopeGroup = document.createElement("div");
    scopeGroup.className = "check-group";
    const scopeChecks = {};
    for (const s of [{ id: "read", label: "Read" }, { id: "write", label: "Write" }]) {
      const check = document.createElement("input");
      check.type = "checkbox";
      check.value = s.id;
      check.checked = s.id === "read";
      const lbl = document.createElement("label");
      lbl.appendChild(check);
      lbl.appendChild(document.createTextNode(" " + s.label));
      scopeGroup.appendChild(lbl);
      scopeChecks[s.id] = check;
    }
    scopeRow.appendChild(scopeGroup);
    accessKeyFormEl.appendChild(scopeRow);

    const expiryRow = document.createElement("div");
    expiryRow.className = "form-row";
    const expiryLabel = document.createElement("label");
    expiryLabel.setAttribute("for", "ak-expiry");
    expiryLabel.textContent = "Expiration (optional)";
    const expiryInput = document.createElement("input");
    expiryInput.id = "ak-expiry";
    expiryInput.type = "datetime-local";
    expiryRow.appendChild(expiryLabel);
    expiryRow.appendChild(expiryInput);
    accessKeyFormEl.appendChild(expiryRow);

    const actions = document.createElement("div");
    actions.className = "actions";
    const createBtn = document.createElement("button");
    createBtn.type = "submit";
    createBtn.className = "btn btn-primary";
    createBtn.textContent = "Create key";
    actions.appendChild(createBtn);
    accessKeyFormEl.appendChild(actions);

    const statusEl = document.createElement("div");
    statusEl.className = "card-status";
    accessKeyFormEl.appendChild(statusEl);

    function setStatus(msg, isErr) {
      statusEl.textContent = msg;
      statusEl.className = "card-status " + (isErr ? "err" : "ok");
    }

    accessKeyFormEl.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      createBtn.disabled = true;
      setStatus("Creating...", false);

      const selected = (checks) => Object.values(checks).filter((c) => c.checked).map((c) => c.value);
      const payload = {
        name: nameInput.value.trim(),
        kind: kind,
        domains: selected(domainChecks),
        scopes: selected(scopeChecks),
      };
      if (expiryInput.value) {
        const expiry = new Date(expiryInput.value);
        if (Number.isNaN(expiry.getTime())) {
          createBtn.disabled = false;
          setStatus("Invalid expiration date.", true);
          return;
        }
        payload.expires_at = expiry.toISOString();
      }

      const res = await apiFetch("/api/access-keys", { method: "POST", body: JSON.stringify(payload) });
      createBtn.disabled = false;
      if (res.ok && res.data.key) {
        showAccessKeyReveal(res.data.key);
        nameInput.value = "";
        expiryInput.value = "";
        await loadAccessKeys();
        renderAccessKeyList();
        setStatus("Key created.", false);
      } else {
        setStatus(res.data.error || "Key creation failed (" + res.status + ").", true);
      }
    });
  }

  async function loadAccessKeys() {
    const res = await apiFetch("/api/access-keys");
    accessKeysState = res.ok && Array.isArray(res.data.access_keys) ? res.data.access_keys : [];
  }

  async function init() {
    const meRes = await apiFetch("/api/me");
    if (!meRes.ok || !meRes.data.authenticated) {
      loginViewEl.classList.remove("hidden");
      return;
    }
    csrfToken = meRes.data.csrf_token || "";
    adminMode = !!meRes.data.is_admin;
    accessKeysEnabled = !!meRes.data.access_keys_enabled;
    renderUserControls(meRes.data);
    dashboardViewEl.classList.remove("hidden");

    if (accessKeysEnabled) {
      accessKeysSectionEl.classList.remove("hidden");
      renderAccessKeyForm();
      clearAccessKeyReveal();
      await loadAccessKeys();
      renderAccessKeyList();
    }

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
