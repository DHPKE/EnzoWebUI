"use strict";

// ---------- helpers ----------

const $ = (sel) => document.querySelector(sel);

// h("tag.class", {attrs}, ...children): builds DOM without innerHTML.
function h(spec, attrs, ...kids) {
  const [tag, ...classes] = spec.split(".");
  const el = document.createElement(tag || "div");
  if (classes.length) el.className = classes.join(" ");
  if (attrs && (typeof attrs !== "object" || attrs instanceof Node || Array.isArray(attrs))) {
    kids.unshift(attrs);
    attrs = null;
  }
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (k === "class") el.className += " " + v;
    else if (k === "value") el.value = v;
    else if (k === "checked") el.checked = v;
    else el.setAttribute(k, v === true ? "" : v);
  }
  for (const k of kids.flat(Infinity)) {
    if (k === null || k === undefined || k === false) continue;
    el.append(k instanceof Node ? k : document.createTextNode(String(k)));
  }
  return el;
}

// el.replaceChildren(...) without its empty parts: the DOM would print null as the text "null"
function fill(el, ...kids) {
  el.replaceChildren(...kids.flat(Infinity).filter((k) => k !== null && k !== undefined && k !== false));
}

const state = { me: null, view: null, timer: null };

class ApiError extends Error {
  constructor(status, msg) { super(msg); this.status = status; }
}

async function api(method, path, body) {
  const opt = { method, headers: {}, credentials: "same-origin" };
  if (state.me) opt.headers["X-CSRF-Token"] = state.me.csrf;
  if (body !== undefined) {
    opt.headers["Content-Type"] = "application/json";
    opt.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(path, opt);
  } catch (e) {
    throw new ApiError(0, "The device is not reachable.");
  }
  let data = {};
  try { data = await res.json(); } catch (e) { /* empty body */ }
  if (res.status === 401 && path !== "/api/login") {
    showLogin();
    throw new ApiError(401, "Please log in again.");
  }
  if (!res.ok) throw new ApiError(res.status, data.error || res.statusText);
  return data;
}

function toast(msg, bad) {
  const t = h("div.toast" + (bad ? ".bad" : ""), msg);
  $("#toasts").append(t);
  setTimeout(() => t.remove(), bad ? 7000 : 3500);
}

async function attempt(fn, okMsg) {
  try {
    const r = await fn();
    if (okMsg) toast(okMsg);
    return r ?? true;
  } catch (e) {
    if (e.status !== 401) toast(e.message, true);
    return null;
  }
}

function bytes(n) {
  if (!n) return "0 B";
  const u = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return n.toFixed(i ? 1 : 0) + " " + u[i];
}

function duration(s) {
  const d = Math.floor(s / 86400), hr = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60);
  return (d ? d + " d " : "") + (d || hr ? hr + " h " : "") + m + " min";
}

function bar(pct, warnAt, badAt) {
  const cls = pct >= badAt ? ".bad" : pct >= warnAt ? ".warn" : "";
  const b = h("div.bar" + cls, h("span"));
  requestAnimationFrame(() => { b.firstChild.style.width = Math.min(100, Math.max(0, pct)) + "%"; });
  return b;
}

const isAdmin = () => state.me && state.me.admin;

// ---------- modal ----------

function modal({ title, body, actions, wide, onclose }) {
  const dlg = $("#modal");
  dlg.className = wide ? "wide" : "";
  fill(dlg,
    h("div.modal-body", h("h2", title), body),
    h("div.modal-foot", actions),
  );
  dlg.onclose = onclose || null;
  if (!dlg.open) dlg.showModal();
  return dlg;
}
const closeModal = () => $("#modal").close();

function confirmBox(title, text, label, danger) {
  return new Promise((resolve) => {
    let ok = false;
    modal({
      title, body: h("p", text),
      actions: [
        h("button", { onclick: closeModal }, "Cancel"),
        h("button." + (danger ? "danger.solid" : "primary"), { onclick: () => { ok = true; closeModal(); } }, label),
      ],
      onclose: () => resolve(ok),
    });
  });
}

// form helper: returns {el, values()}
function field(label, name, opts = {}) {
  const input = h("input", { name, type: opts.type || "text", value: opts.value ?? "", placeholder: opts.placeholder,
    autocomplete: opts.autocomplete || "off", required: opts.required, disabled: opts.disabled });
  return h("label", label, input, opts.help ? h("span.muted.small", opts.help) : null);
}

// ---------- login ----------

function showLogin() {
  state.me = null;
  clearInterval(state.timer);
  clearInterval(state.sideTimer);
  $("#app").classList.add("hidden");
  $("#login").classList.remove("hidden");
  if ($("#modal").open) closeModal();
  $("#login-form").pass.value = "";
}

$("#login-form").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const f = ev.target, err = $("#login-error");
  err.classList.add("hidden");
  const btn = f.querySelector("button");
  btn.disabled = true;
  try {
    state.me = await api("POST", "/api/login", { user: f.user.value.trim(), pass: f.pass.value });
    f.pass.value = "";
    startApp();
  } catch (e) {
    err.textContent = e.message;
    err.classList.remove("hidden");
  } finally {
    btn.disabled = false;
  }
});

$("#logout").addEventListener("click", async () => {
  await attempt(() => api("POST", "/api/logout"));
  showLogin();
});

// ---------- shell / routing ----------

const views = {
  status: viewStatus, network: viewNetwork, firewall: viewFirewall, users: viewUsers, apps: viewApps, system: viewSystem,
};

function startApp() {
  $("#login").classList.add("hidden");
  $("#app").classList.remove("hidden");
  $("#who").textContent = state.me.user + (state.me.admin ? " (admin)" : " (read-only)");
  route();
  checkPending();
  loadAppMenu();
  refreshSide();
  clearInterval(state.sideTimer);
  state.sideTimer = setInterval(refreshSide, 10000);
}

function refreshSide() {
  api("GET", "/api/status").then((s) => { setBrand(s.hostname); drawSideStatus(s); }, () => { /* try again next time */ });
}

// the short status lines under the device name, like Pi-hole's sidebar
function drawSideStatus(s) {
  const memPct = s.memTotal ? Math.round(100 * (s.memTotal - s.memAvail) / s.memTotal) : 0;
  const temp = s.tempC >= 80 || s.throttling ? "bad" : s.tempC >= 70 ? "warn" : "ok";
  const line = (level, text) => h("li", h("span.dot." + level), text);
  fill($("#side-status"),
    line("ok", "Load " + (s.load || []).join(" / ")),
    line(memPct >= 90 ? "bad" : memPct >= 75 ? "warn" : "ok", `Memory ${memPct} %`),
    line(temp, `CPU ${s.tempC.toFixed(0)} °C` + (s.throttling ? " (throttled)" : "")),
  );
}

// the device name in the sidebar and the browser tab
function setBrand(host) {
  $("#brand-host").textContent = host;
  document.title = host + " – Enzo";
}

// ---------- app submenu: the web interfaces of the installed apps ----------

// "80/admin/" + "http" -> http://<this device>/admin/
function appURL(a) {
  if (a.webPath) return location.origin + a.webPath; // served by this WebUI, behind its login
  const [port, ...path] = a.webPort.split("/");
  const def = (a.webScheme === "https" && port === "443") || (a.webScheme === "http" && port === "80");
  return `${a.webScheme}://${location.hostname}${def ? "" : ":" + port}/${path.join("/")}`;
}

function drawAppMenu(apps) {
  const withUI = apps.filter((a) => a.installed && (a.webPort || a.webPath));
  fill($("#nav-apps"), withUI.map((a) => h("a", {
    href: appURL(a), target: "_blank", rel: "noopener noreferrer",
    title: `Open the ${a.name} web interface in a new tab` + (a.running ? "" : " (the app is stopped)"),
  }, h("span.dot" + (a.running ? ".on" : "")), a.name, h("span.ext", "↗"))));
}

async function loadAppMenu() {
  try { drawAppMenu((await api("GET", "/api/apps")).apps); } catch (e) { /* the menu is optional */ }
}

function route() {
  const name = (location.hash || "#status").slice(1);
  const view = views[name] ? name : "status";
  state.view = view;
  clearInterval(state.timer);
  for (const a of document.querySelectorAll("#nav a")) a.classList.toggle("active", a.dataset.view === view);
  const main = $("#main");
  fill(main, h("p.muted", "Loading…"));
  views[view](main);
}
window.addEventListener("hashchange", () => { if (state.me) route(); });

function header(title, sub, ...right) {
  return h("div.head", h("div", h("h1", title), sub ? h("div.muted", sub) : null), h("div.row", right));
}

const readOnlyNote = () => isAdmin() ? null :
  h("p.muted", "You are logged in without administrator rights: you can look, but not change anything.");

// ---------- status ----------

async function viewStatus(main) {
  const render = async () => {
    let s;
    try { s = await api("GET", "/api/status"); } catch (e) { return; }
    if (state.view !== "status") return;
    setBrand(s.hostname);
    drawSideStatus(s);
    const memUsed = s.memTotal - s.memAvail, diskUsed = s.diskTotal - s.diskFree;
    const swapUsed = s.swapTotal - s.swapFree;
    fill(main,
      header(s.hostname, s.os),
      h("div.grid",
        h("div.card",
          h("h2", "Temperature"),
          h("div.big-num", s.tempC.toFixed(1) + " °C"),
          bar(s.tempC, 80, 92),
          h("div.muted.small", s.throttling ? "Throttling (above 95 °C)" : "Throttles at 95 °C, shuts down at 100 °C")),
        h("div.card",
          h("h2", "Processor"),
          h("div.big-num", s.cpuMHz + " MHz"),
          bar(s.cpuMHz / s.cpuMaxMHz * 100, 101, 101),
          h("div.muted.small", "4 cores, up to " + s.cpuMaxMHz + " MHz · load " + s.load.join(" "))),
        h("div.card",
          h("h2", "Memory"),
          h("div.big-num", bytes(memUsed) + " / " + bytes(s.memTotal)),
          bar(memUsed / s.memTotal * 100, 80, 92),
          h("div.muted.small", "Swap (compressed RAM): " + bytes(swapUsed) + " of " + bytes(s.swapTotal))),
        h("div.card",
          h("h2", "Storage (SD card)"),
          h("div.big-num", bytes(diskUsed) + " / " + bytes(s.diskTotal)),
          bar(diskUsed / s.diskTotal * 100, 80, 92),
          h("div.muted.small", bytes(s.diskFree) + " free")),
      ),
      h("div.card", { class: "spaced" },
        h("h2", "Network"),
        h("table",
          h("thead", h("tr", h("th", "Interface"), h("th", "State"), h("th", "IPv4"), h("th", "Gateway"), h("th", "MAC"))),
          h("tbody", s.interfaces.map((i) => h("tr",
            h("td", h("strong", i.name)),
            h("td", h("span.badge." + (i.state === "UP" ? "ok" : "bad"), i.state === "UP" ? (i.speed ? i.speed + " Mbit/s" : "up") : "no link")),
            h("td", (i.ipv4 || []).length ? i.ipv4.map((a) => h("div.mono", a)) : h("span.muted", "–")),
            h("td.mono", i.gateway || "–"),
            h("td.mono", i.mac)))))),
      h("div.card",
        h("h2", "Device"),
        h("dl.kv",
          h("dt", "Uptime"), h("dd", duration(s.uptime)),
          h("dt", "Kernel"), h("dd", s.kernel),
          h("dt", "Serial number"), h("dd", s.serial || "–"),
          h("dt", "Time"), h("dd", new Date(s.time).toLocaleString()),
          h("dt", "WebUI"), h("dd", state.me.version))),
    );
  };
  await render();
  state.timer = setInterval(render, 5000);
}

// ---------- network ----------

// Segmented control: options is [[value, label], ...].
function segmented(options, get, set, disabled) {
  const seg = h("div.seg");
  const draw = () => fill(seg, ...options.map(([v, label]) =>
    h("button" + (get() === v ? ".on" : ""), { type: "button", disabled, onclick: () => { set(v); draw(); } }, label)));
  draw();
  return seg;
}

// Address settings of one interface (port or VLAN), editing c in place.
function addressEditor(c, { allowOff, disabled }) {
  const body = h("div.form");
  const inp = (key, label, ph, help) => h("label", label,
    h("input", { value: c[key] || "", placeholder: ph, disabled, oninput: (e) => { c[key] = e.target.value.trim(); } }),
    help ? h("span.muted.small", help) : null);
  const draw = () => {
    if (c.mode === "static") {
      fill(body,
        inp("address", "Address", "192.168.1.10/24", "IP address with prefix length (/24 = 255.255.255.0)"),
        inp("gateway", "Gateway (optional)", "192.168.1.1"),
        h("label", "DNS servers (optional)",
          h("input", { value: (c.dns || []).join(", "), placeholder: "1.1.1.1, 9.9.9.9", disabled,
            oninput: (e) => { c.dns = e.target.value.split(/[\s,]+/).filter(Boolean); } })));
    } else if (c.mode === "off") {
      fill(body, h("p.muted.small", "No address on the port itself: it only carries the tagged VLANs below."));
    } else {
      fill(body,
        h("p.muted.small", "Gets its address from a DHCP server."),
        h("fieldset", h("legend", "Fallback when no DHCP server answers"),
          inp("fallback", "Fallback address (optional)", "192.168.1.10/24",
            "Used after 20 s without a DHCP lease, removed again as soon as a lease arrives."),
          inp("fallbackGateway", "Fallback gateway (optional)", "192.168.1.1")));
    }
  };
  const modes = [["dhcp", "DHCP"], ["static", "Static"]];
  if (allowOff) modes.push(["off", "VLANs only"]);
  const seg = segmented(modes, () => c.mode, (m) => { c.mode = m; draw(); }, disabled);
  draw();
  return [seg, body];
}

const liveAddrs = (l) => (l.ipv4 || []).join(", ") || "no IPv4 address";
const liveLine = (l) => h("div.muted.small", "Now: ", liveAddrs(l));

async function viewNetwork(main) {
  let d;
  try { d = await api("GET", "/api/network"); } catch (e) { fill(main, h("p.error", e.message)); return; }
  const cfg = structuredClone(d.config);
  cfg.mode = cfg.mode || "separate";
  cfg.bridge = cfg.bridge && cfg.bridge.mode ? cfg.bridge : { mode: "dhcp" };
  const live = Object.fromEntries(d.interfaces.map((i) => [i.name, i]));
  const admin = isAdmin() && !d.managedBy;
  // lan1 ... lanN (the Enzo: the two ports of its switch chip)
  const ports = d.ports && d.ports.length ? d.ports : ["lan1", "lan2"];
  const portList = ports.length === 2 ? ports.join(" and ") : ports.slice(0, -1).join(", ") + " and " + ports[ports.length - 1];
  if (ports.length < 2) cfg.mode = "separate";
  const linkBadge = (l) => h("span.badge." + (l.state === "UP" ? "ok" : "bad"), l.state === "UP" ? (l.speed || "?") + " Mbit/s" : "no link");

  // one tagged VLAN of interface `base` (a port or br0); pc holds the list
  const vlanCard = (base, pc, v, redraw) => {
    const ifname = `${base}.${v.id}`;
    const idInput = h("input", { type: "number", min: 1, max: 4094, value: v.id, disabled: !admin, class: "narrow",
      onchange: (e) => { v.id = parseInt(e.target.value, 10) || 0; redraw(); } });
    const name = h("input", { value: v.name || "", placeholder: "e.g. Dante", maxlength: 32, disabled: !admin,
      oninput: (e) => { v.name = e.target.value; } });
    return h("div.vlan.stack",
      h("div.row.spread",
        h("div.row", h("strong", "VLAN"), idInput, name),
        admin ? h("button.danger", { type: "button", onclick: () => { pc.vlans.splice(pc.vlans.indexOf(v), 1); redraw(); } }, "Remove") : null),
      live[ifname] ? liveLine(live[ifname]) : h("div.muted.small", ifname + " is created when you apply."),
      addressEditor(v, { disabled: !admin }));
  };

  // address and VLANs of one interface: a port in separate mode, br0 in switch mode
  const ifaceCard = (base, pc, title, status, facts, vlanHelp) => {
    pc.vlans = pc.vlans || [];
    const vlanList = h("div.stack");
    const drawVlans = () => fill(vlanList, ...pc.vlans.map((v) => vlanCard(base, pc, v, drawVlans)));
    drawVlans();
    const addVlan = () => {
      let id = 10;
      while (pc.vlans.some((v) => v.id === id)) id += 10;
      pc.vlans.push({ id, name: "", mode: "dhcp" });
      drawVlans();
    };
    return h("div.card.stack",
      h("div.row.spread", h("h2", title), status),
      h("dl.kv.small", facts),
      addressEditor(pc, { allowOff: true, disabled: !admin }),
      h("h3", "Tagged VLANs (802.1Q)"),
      h("p.muted.small", vlanHelp),
      vlanList,
      admin ? h("div.row", h("button", { type: "button", onclick: addVlan }, "Add VLAN")) : null);
  };

  const portCard = (name) => {
    const l = live[name] || {};
    return ifaceCard(name, cfg.ports[name], name, linkBadge(l),
      [h("dt", "MAC address"), h("dd.mono", l.mac || "–"), h("dt", "Address now"), h("dd", liveAddrs(l))],
      "Each VLAN becomes its own interface with its own address. The switch port on the other end must send these VLANs tagged.");
  };

  const switchCard = () => {
    const br = live.br0 || {}, l1 = live[ports[0]] || {};
    return ifaceCard("br0", cfg.bridge, "Switch: " + ports.join(" + "),
      h("div.row", ...ports.flatMap((p) => [h("span.muted.small", p), linkBadge(live[p] || {})])),
      [h("dt", "Interface"), h("dd.mono", "br0"),
        h("dt", "MAC address"), h("dd.mono", br.mac || l1.mac || "–"),
        h("dt", "Address now"), h("dd", live.br0 ? liveAddrs(br) : "br0 is created when you apply")],
      "VLAN-tagged traffic passes between " + portList + " unchanged" +
      (d.switchChip ? " (the switch chip cannot filter VLANs). " : ". ") +
      "The VLANs listed here are interfaces of this device itself, each with its own address.");
  };

  const modeHelp = {
    separate: ports.length < 2
      ? ports[0] + " is the only port. Each VLAN on it is a network interface of its own, with its own address and firewall zone."
      : portList + " are separate network interfaces: each has its own address, VLANs and firewall zone, and nothing passes between them.",
    switch: portList + " work as a switch: devices on all ports are in the same network, and this device has one address (br0)" +
      (d.switchChip ? "" : "; the switching is done in software") + ". " +
      "Connect only one port to your network and daisy-chain devices on the others: connecting two ports to two different " +
      "networks joins those networks. Loop protection (STP) is on. Your settings for the separate ports are kept for switching back.",
  };
  const help = h("div.muted.small");
  const body = h("div");
  const draw = () => {
    help.textContent = modeHelp[cfg.mode];
    fill(body, cfg.mode === "switch" ? h("div.grid.wide", switchCard()) : h("div.grid.wide", ...ports.map(portCard)));
  };
  const modeCard = h("div.card.stack",
    h("div.row.spread", h("h2", "Port mode"),
      ports.length < 2 ? null :
        segmented([["separate", "Separate ports"], ["switch", "Switch"]], () => cfg.mode, (m) => { cfg.mode = m; draw(); }, !admin)),
    help);
  draw();

  const apply = async () => {
    const modeChange = cfg.mode !== (d.config.mode || "separate");
    const ok = await confirmBox("Apply network settings?",
      (modeChange ? "Changing the port mode briefly interrupts all ports, and this device may get a new address from DHCP. " +
        "Find it again as " + d.mdnsName + ".\n\n" : "") +
      "If you can no longer reach this page afterwards, the previous settings are restored automatically after 2 minutes. " +
      "If you changed the address you are connected to, open the new address and confirm there.", "Apply");
    if (ok) await applyWithRollback("/api/network", cfg);
  };

  fill(main,
    header("Network", (d.switchChip ? "Two ports on the built-in switch, 10/100 Mbit/s each." :
      ports.length + (ports.length === 1 ? " Ethernet port." : " Ethernet ports.")) +
      (ports.length > 1 ? " In separate mode " + ports[0] + " is the preferred route." : ""),
      h("span.badge.plain", { title: "Answered by mDNS on every interface with an address. Without DHCP an interface takes a 169.254.x.x address, so this name works on a direct cable too." },
        "Find it as " + d.mdnsName)),
    readOnlyNote(),
    d.managedBy ? h("div.card", h("strong", "The network is managed by " + d.managedBy + "."),
      h("p.muted.small", "Change addresses and VLANs in its own web interface. Remove " + d.managedBy +
        " on the Apps page to manage the network here again.")) : null,
    d.pending ? h("p.error", "A change is waiting for confirmation (see the banner at the top).") : null,
    modeCard,
    body,
    admin ? h("div.row", { class: "top-gap" }, h("button.primary", { onclick: apply }, "Apply")) : null,
  );
}

// ---------- firewall ----------

async function viewFirewall(main) {
  let d;
  try { d = await api("GET", "/api/firewall"); } catch (e) { fill(main, h("p.error", e.message)); return; }
  const cfg = structuredClone(d.config);
  const admin = isAdmin();
  const disabled = !admin;
  const zones = [...d.interfaces, "*"];
  for (const name of zones) {
    const z = cfg.zones[name];
    z.services = z.services || [];
    z.custom = z.custom || [];
  }

  // Additional ports are kept per interface; the list shows each port once,
  // with a tick for every interface that has it.
  const customs = [];
  for (const name of zones) {
    for (const r of cfg.zones[name].custom) {
      let c = customs.find((x) => x.proto === r.proto && x.port === r.port && (x.from || "") === (r.from || ""));
      if (!c) customs.push(c = { proto: r.proto, port: r.port, from: r.from || "", zones: new Set() });
      c.zones.add(name);
    }
  }
  const storeCustoms = () => {
    for (const name of zones) {
      cfg.zones[name].custom = customs.filter((c) => c.zones.has(name)).map(({ proto, port, from }) => ({ proto, port, from }));
    }
  };

  const zoneName = (name) => (name === "*" ? "Other" : name);
  const open = (name) => cfg.zones[name].policy === "open";

  // one tick box per interface; on an interface that allows everything it is shown ticked
  const zoneCell = (name, checked, set) => h("td.zone" + (open(name) ? ".open" : ""),
    h("input", {
      type: "checkbox", disabled: disabled || open(name), checked: open(name) || checked,
      title: open(name) ? `Everything is allowed on ${zoneName(name)}` : `Allow on ${zoneName(name)}`,
      "aria-label": zoneName(name), onchange: (e) => set(e.target.checked),
    }));

  const table = h("table.fw-table");
  const draw = () => fill(table,
    h("thead", h("tr",
      h("th", "Service"),
      h("th", "Ports"),
      zones.map((name) => h("th.zone", { title: name === "*" ? "VPNs (Tailscale, ZeroTier), USB network adapters and any interface not listed" : null },
        h("div.zone-name", zoneName(name), name === d.clientInterface ? h("span.you", { title: "You are connected through this interface" }, "you") : null),
        segmented([["services", "Selected"], ["open", "All"]], () => cfg.zones[name].policy,
          (v) => { cfg.zones[name].policy = v; draw(); }, disabled))),
      admin ? h("th") : null)),
    h("tbody",
      d.services.map((s) => h("tr",
        h("td", s.label),
        h("td", portChips(s)),
        zones.map((name) => zoneCell(name, cfg.zones[name].services.includes(s.id), (on) => {
          const z = cfg.zones[name];
          z.services = z.services.filter((x) => x !== s.id);
          if (on) z.services.push(s.id);
        })),
        admin ? h("td") : null)),
      h("tr.section", h("td", { colspan: zones.length + 2 + (admin ? 1 : 0) }, "Additional ports")),
      customs.length ? null : h("tr", h("td.muted.small", { colspan: zones.length + 2 + (admin ? 1 : 0) }, "None.")),
      customs.map((c) => h("tr",
        h("td", h("input", { value: c.from, placeholder: "from anywhere, or e.g. 10.0.0.0/8", disabled,
          "aria-label": "Allowed source (optional)", oninput: (e) => { c.from = e.target.value.trim(); } })),
        h("td", h("div.row.tight",
          h("input.narrow", { value: c.port, placeholder: "8000 or 8000-8010", disabled, "aria-label": "Port",
            oninput: (e) => { c.port = e.target.value.trim(); } }),
          h("select", { disabled, "aria-label": "Protocol", onchange: (e) => { c.proto = e.target.value; } },
            ["tcp", "udp"].map((p) => h("option", { value: p, selected: c.proto === p }, p.toUpperCase()))))),
        zones.map((name) => zoneCell(name, c.zones.has(name), (on) => { if (on) c.zones.add(name); else c.zones.delete(name); })),
        admin ? h("td.actions", h("button.danger", { type: "button", title: "Remove this port",
          onclick: () => { customs.splice(customs.indexOf(c), 1); draw(); } }, "×")) : null))));
  draw();

  const apply = async () => {
    storeCustoms();
    const what = cfg.enabled
      ? "Incoming connections that are not allowed here are blocked. "
      : "The firewall is switched off: all incoming connections are accepted. ";
    const ok = await confirmBox("Apply firewall settings?",
      what + "If you lock yourself out, the previous rules are restored automatically after 2 minutes.", "Apply");
    if (ok) await applyWithRollback("/api/firewall", cfg);
  };

  fill(main,
    header("Firewall", "Filters connections to this device, per interface. Outgoing traffic is never blocked."),
    readOnlyNote(),
    d.pending ? h("p.error", "A change is waiting for confirmation (see the banner at the top).") : null,
    h("div.card.stack",
      h("label.check", h("input", { type: "checkbox", checked: cfg.enabled, disabled, onchange: (e) => { cfg.enabled = e.target.checked; } }),
        h("span", h("strong", "Firewall on"), h("span.muted.small",
          " – answers to the device's own requests, DHCP and essential ICMP are always allowed."))),
      d.clientInterface ? null : h("p.muted.small", "The interface you are connected through could not be determined.")),
    h("div.card.flush.table-wrap", { class: "top-gap" }, table),
    h("p.muted.small", "Selected: only the ticked services and ports are allowed on that interface. All: everything is allowed there. " +
      "Other: VPNs (Tailscale, ZeroTier), USB network adapters and any interface not listed."),
    admin ? h("div.row", { class: "top-gap" },
      h("button", { type: "button", onclick: () => { customs.push({ proto: "tcp", port: "", from: "", zones: new Set(zones.filter((n) => !open(n))) }); draw(); } }, "Add port"),
      h("button.primary", { onclick: apply }, "Apply")) : null,
  );
}

// "22/tcp" chips for a service's ports
const portChips = (s) => {
  const list = [...(s.tcp || []).map((p) => p + "/tcp"), ...(s.udp || []).map((p) => p + "/udp")];
  return list.length ? list.map((p) => h("span.port", p)) : h("span.port", "ICMP");
};

// ---------- confirm-or-rollback ----------
// Network and firewall changes are undone by the device after 2 minutes
// unless they are confirmed. If this page can still reach the device a few
// seconds after applying, it confirms by itself.

async function applyWithRollback(path, body) {
  const r = await attempt(() => api("POST", path, body));
  if (!r) return;
  pendingBanner(r.secondsLeft);
  setTimeout(() => confirmChanges(true), 6000);
}

let pendingTimer = null;
function pendingBanner(secondsLeft) {
  const b = $("#banner");
  let left = secondsLeft;
  const text = h("span");
  const draw = () => { text.textContent = `Settings changed. Keep them? Otherwise they are undone in ${left} s.`; };
  draw();
  fill(b, text, h("button", { onclick: () => confirmChanges(false) }, "Keep settings"));
  b.classList.remove("hidden");
  clearInterval(pendingTimer);
  pendingTimer = setInterval(() => {
    if (--left <= 0) {
      clearInterval(pendingTimer);
      b.classList.add("hidden");
      toast("The settings were not confirmed and have been undone.", true);
      if (state.view === "network" || state.view === "firewall") route();
      return;
    }
    draw();
  }, 1000);
}

async function confirmChanges(auto) {
  let r;
  try {
    r = await api("POST", "/api/confirm");
  } catch (e) {
    if (!auto && e.status !== 401) toast(e.message, true);
    return; // not reachable: the banner stays, the device rolls back by itself
  }
  if (auto && !r.confirmed) return;
  clearInterval(pendingTimer);
  $("#banner").classList.add("hidden");
  toast(r.confirmed ? "Settings applied and kept." : "Nothing to confirm.");
  if (state.view === "network" || state.view === "firewall") route();
}

async function checkPending() {
  try {
    const d = await api("GET", "/api/pending");
    if (d.secondsLeft > 0) pendingBanner(d.secondsLeft);
  } catch (e) { /* ignore */ }
}

// ---------- users ----------

async function viewUsers(main) {
  let d;
  try { d = await api("GET", "/api/users"); } catch (e) { fill(main, h("p.error", e.message)); return; }
  const admin = isAdmin();

  const groupBoxes = (selected) => h("div.stack",
    d.groups.map((g) => h("label.check",
      h("input", { type: "checkbox", value: g.name, checked: selected.includes(g.name) }),
      h("span", h("strong", g.name), " – ", h("span.muted", g.info)))));
  const checked = (root) => [...root.querySelectorAll("input[type=checkbox]:checked")].map((i) => i.value);

  const addUser = () => {
    const boxes = groupBoxes(["audio", "dialout"]);
    const form = h("div.form",
      h("div.form.two",
        field("User name", "name", { placeholder: "e.g. operator", required: true }),
        field("Full name (optional)", "fullName")),
      h("div.form.two",
        field("Password", "password", { type: "password", autocomplete: "new-password", required: true, help: "At least 8 characters" }),
        field("Repeat password", "password2", { type: "password", autocomplete: "new-password", required: true })),
      h("div", h("div.muted.small", "Groups"), boxes));
    modal({
      title: "Add user", body: form,
      actions: [h("button", { onclick: closeModal }, "Cancel"), h("button.primary", {
        onclick: async () => {
          const v = (n) => form.querySelector(`[name=${n}]`).value;
          if (v("password") !== v("password2")) { toast("The passwords do not match.", true); return; }
          const r = await attempt(() => api("POST", "/api/users",
            { name: v("name").trim(), fullName: v("fullName").trim(), password: v("password"), groups: checked(boxes) }),
          "User created.");
          if (r) { closeModal(); route(); }
        },
      }, "Create")],
    });
  };

  const editGroups = (u) => {
    const boxes = groupBoxes(u.groups);
    modal({
      title: "Groups of " + u.name, body: boxes,
      actions: [h("button", { onclick: closeModal }, "Cancel"), h("button.primary", {
        onclick: async () => {
          const r = await attempt(() => api("PUT", "/api/users/" + encodeURIComponent(u.name), { groups: checked(boxes) }), "Groups saved.");
          if (r) { closeModal(); route(); }
        },
      }, "Save")],
    });
  };

  const setPassword = (u) => {
    const form = h("div.form",
      field("New password", "p1", { type: "password", autocomplete: "new-password", help: "At least 8 characters" }),
      field("Repeat password", "p2", { type: "password", autocomplete: "new-password" }));
    modal({
      title: "Password for " + u.name, body: form,
      actions: [h("button", { onclick: closeModal }, "Cancel"), h("button.primary", {
        onclick: async () => {
          const p1 = form.querySelector("[name=p1]").value, p2 = form.querySelector("[name=p2]").value;
          if (p1 !== p2) { toast("The passwords do not match.", true); return; }
          const r = await attempt(() => api("PUT", "/api/users/" + encodeURIComponent(u.name), { password: p1 }), "Password changed.");
          if (r) { closeModal(); route(); }
        },
      }, "Save")],
    });
  };

  const delUser = async (u) => {
    if (!await confirmBox("Delete " + u.name + "?", "The account and its home folder /home/" + u.name + " are deleted.", "Delete", true)) return;
    if (await attempt(() => api("DELETE", "/api/users/" + encodeURIComponent(u.name)), "User deleted.")) route();
  };

  fill(main,
    header("Users", "Accounts for this WebUI, SSH and the console. Members of 'sudo' are administrators.",
      admin ? h("button.primary", { onclick: addUser }, "Add user") : null),
    readOnlyNote(),
    h("div.card", h("table",
      h("thead", h("tr", h("th", "User"), h("th", "Groups"), h("th", "Login"), h("th", ""))),
      h("tbody", d.users.map((u) => h("tr",
        h("td", h("strong", u.name), u.self ? h("span.muted", " (you)") : null, u.fullName ? h("div.muted.small", u.fullName) : null),
        h("td", h("div.chips", u.groups.filter((g) => g !== u.name).map((g) => h("span.chip", g)))),
        h("td", u.login ? h("span.badge.ok", "password") : h("span.badge.warn", "no password")),
        h("td.actions", admin ? h("div.row", { class: "end" },
          h("button", { onclick: () => editGroups(u) }, "Groups"),
          h("button", { onclick: () => setPassword(u) }, "Password"),
          u.self ? null : h("button.danger", { onclick: () => delUser(u) }, "Delete")) : null)))))),
  );
}

// ---------- apps ----------

const openApps = new Set();   // apps whose details are open; kept while the list is redrawn after a job

// ---------- updates ----------

// starts an update job (check, apps, system, webui) and shows its progress
async function runUpdates(what, title) {
  const r = await attempt(() => api("POST", "/api/updates/" + what));
  if (r) showJob(r.job, title);
  return !!r;
}

const checkedText = (t) => !t || t.startsWith("0001-") ? "Not checked yet" : "Checked " + new Date(t).toLocaleString();

// "1.2 → 1.3" or "1.3 (newest)"
const versionText = (u) => u.current === "?" && u.latest === "?" ? "unknown"
  : u.latest === "?" ? `${u.current} (newest not known)`
  : u.available ? `${u.current} → ${u.latest}` : `${u.current} (newest)`;

// After a WebUI update the service restarts: wait until it answers again, then reload.
function reloadAfterRestart() {
  toast("The WebUI restarts with the new version. This page reloads by itself.");
  let tries = 0;
  const poll = async () => {
    tries++;
    try { await api("GET", "/api/me"); if (tries > 1) { location.reload(); return; } } catch (e) { /* restarting */ }
    if (tries < 40) setTimeout(poll, 3000);
  };
  setTimeout(poll, 12000);
}

async function viewApps(main) {
  let d;
  try { d = await api("GET", "/api/apps"); } catch (e) { fill(main, h("p.error", e.message)); return; }
  drawAppMenu(d.apps);
  const admin = isAdmin();
  const busy = !!d.runningJob;
  const free = { mem: 0, disk: 0 };
  try { const st = await api("GET", "/api/status"); free.mem = st.memAvail; free.disk = st.diskFree; } catch (e) { /* optional */ }

  const run = async (a, action, label, input) => {
    const r = await attempt(() => api("POST", `/api/apps/${a.id}/${action}`, input === undefined ? undefined : { input }));
    if (r) showJob(r.job, a.name + ": " + label);
  };

  const withInput = (a, act) => {
    const inp = h("input", { type: act.input.secret ? "password" : "text", placeholder: act.input.placeholder, autocomplete: "off" });
    modal({
      title: a.name + ": " + act.label, body: h("label", act.input.label, inp),
      actions: [h("button", { onclick: closeModal }, "Cancel"), h("button.primary", {
        onclick: () => { const v = inp.value.trim(); closeModal(); run(a, act.id, act.label, v); },
      }, act.label)],
    });
    inp.focus();
  };

  const install = async (a) => {
    const r = a.resources;
    const text = [a.description, a.note, `Needs about: RAM ${r.ram} · storage ${r.disk} · CPU ${r.cpu}.`,
      `Free now: RAM ${bytes(free.mem)} · storage ${bytes(free.disk)}.`].filter(Boolean).join("\n\n");
    if (await confirmBox("Install " + a.name + "?", text, "Install")) run(a, "install", "install");
  };
  const remove = async (a) => {
    if (await confirmBox("Remove " + a.name + "?", "The program and its packages are removed. ", "Remove", true)) run(a, "remove", "remove");
  };

  const hasUpdate = (a) => a.installed && a.update && a.update.available;
  const updatable = d.apps.filter(hasUpdate);

  const status = (a) => !a.available ? h("span.badge.plain", "not available yet")
    : !a.installed ? h("span.badge.plain", "not installed")
    : a.running ? h("span.badge.ok", "running")
    : h("span.badge.warn", "stopped");

  const webLink = (a) => a.installed && (a.webPort || a.webPath)
    ? h("a.button", { href: appURL(a), target: "_blank", rel: "noopener noreferrer" }, "Open ↗") : null;

  // the everyday buttons stay on the row; the rest is in the opened details
  const mainButtons = (a) => [
    webLink(a),
    admin && a.available && !a.installed ? h("button.primary", { disabled: busy, onclick: () => install(a) }, "Install") : null,
    admin && hasUpdate(a) ? h("button.primary", { disabled: busy, title: versionText(a.update),
      onclick: () => run(a, "update", "update") }, "Update") : null,
    admin && a.installed ? (a.running
      ? h("button", { disabled: busy, onclick: () => run(a, "stop", "stop") }, "Stop")
      : h("button", { disabled: busy, onclick: () => run(a, "start", "start") }, "Start")) : null,
  ];
  const moreButtons = (a) => admin && a.installed ? h("div.row",
    h("button", { disabled: busy, onclick: () => run(a, "restart", "restart") }, "Restart"),
    (a.actions || []).map((act) => h("button", { disabled: busy,
      onclick: () => act.input ? withInput(a, act) : run(a, act.id, act.label) }, act.label)),
    h("button", { disabled: busy, onclick: () => run(a, "logs", "logs") }, "Logs"),
    h("button.danger", { disabled: busy, onclick: () => remove(a) }, "Remove")) : null;

  const row = (a) => {
    const open = openApps.has(a.id);
    const details = h("div.app-details", { id: "app-" + a.id, hidden: !open },
      h("p", a.description),
      a.note ? h("p.note", a.note) : null,
      h("dl.kv.small",
        h("dt", "RAM"), h("dd", a.resources.ram),
        h("dt", "Storage"), h("dd", a.resources.disk),
        h("dt", "CPU"), h("dd", a.resources.cpu),
        h("dt", "Ports"), h("dd", a.ports.join(", ") || "–"),
        a.installed && a.updatable ? [h("dt", "Version"), h("dd", a.update ? versionText(a.update) : "check for updates to see")] : null),
      a.conflicts.length ? h("p.warnline", "Port conflict with " + a.conflicts.join(", ")) : null,
      moreButtons(a));
    const toggle = h("button.app-toggle", {
      "aria-expanded": String(open), "aria-controls": details.id, title: "Show or hide the details",
      onclick: () => {
        const show = details.hidden;
        details.hidden = !show;
        toggle.setAttribute("aria-expanded", String(show));
        if (show) openApps.add(a.id); else openApps.delete(a.id);
      },
    }, h("span.chev", "▸"), h("span.app-name", a.name));
    return h("li.app-row",
      h("div.app-line", toggle,
        a.conflicts.length ? h("span.badge.warn", "port conflict") : null,
        hasUpdate(a) ? h("span.badge.info", { title: versionText(a.update) }, "update") : null,
        status(a),
        h("div.app-buttons", mainButtons(a))),
      details);
  };

  fill(main,
    header("Apps", "Nothing is preinstalled. Each app is downloaded from its official source when you install it. Click an app for details.",
      h("span.badge.plain", "Free: RAM " + bytes(free.mem) + " · storage " + bytes(free.disk))),
    h("div.row.spread.updates-bar",
      h("span.muted.small", checkedText(d.checked)),
      admin ? h("div.row",
        updatable.length ? h("button.primary", { disabled: busy, onclick: () => runUpdates("apps", "Updating " + updatable.map((a) => a.name).join(", ")) },
          `Update all (${updatable.length})`) : null,
        h("button", { disabled: busy, onclick: () => runUpdates("check", "Checking for updates") }, "Check for updates")) : null),
    readOnlyNote(),
    busy ? h("p", h("button.link", { onclick: () => showJob(d.runningJob, "Running job") }, "An installation is running – show its progress")) : null,
    h("div.card.flush", h("ul.applist", d.apps.map(row))),
  );
}

function showJob(id, title) {
  const log = h("pre.log");
  const status = h("span.badge.warn", "running");
  let next = 0, stop = false;
  modal({
    title, wide: true,
    body: h("div.stack", h("div.row.spread", h("span.muted.small", "Live output"), status), log),
    actions: [h("button", { onclick: closeModal }, "Close")],
    onclose: () => { stop = true; if (state.view === "apps" || state.view === "system") route(); else loadAppMenu(); },
  });
  const poll = async () => {
    if (stop) return;
    let j;
    try { j = await api("GET", `/api/jobs/${id}?from=${next}`); } catch (e) { setTimeout(poll, 2000); return; }
    if (j.lines.length) {
      const atBottom = log.scrollTop + log.clientHeight >= log.scrollHeight - 30;
      log.append(j.lines.join("\n") + "\n");
      if (atBottom) log.scrollTop = log.scrollHeight;
    }
    next = j.next;
    if (j.running) { setTimeout(poll, 1000); return; }
    status.className = "badge " + (j.exitCode === 0 ? "ok" : "bad");
    status.textContent = j.exitCode === 0 ? "finished" : "failed (exit code " + j.exitCode + ")";
  };
  poll();
}

// ---------- system ----------

async function viewSystem(main) {
  let s, u;
  try {
    [s, u] = await Promise.all([api("GET", "/api/status"), api("GET", "/api/updates")]);
  } catch (e) { fill(main, h("p.error", e.message)); return; }
  const up = u.status;
  const admin = isAdmin();
  const host = h("input", { value: s.hostname, disabled: !admin, maxlength: 63, autocomplete: "off", spellcheck: "false",
    oninput: () => { local.textContent = (host.value.trim() || "…").toLowerCase() + ".local"; } });
  const local = h("strong.mono", s.hostname.toLowerCase() + ".local");
  const saveHost = async () => {
    const name = host.value.trim();
    if (await attempt(() => api("POST", "/api/system/hostname", { hostname: name }), "Host name changed.")) {
      setBrand(name);
      route();
    }
  };

  const power = async (action, label, text) => {
    if (!await confirmBox(label + "?", text, label, true)) return;
    if (await attempt(() => api("POST", "/api/system/" + action))) {
      toast(label + " started.");
      setTimeout(showLogin, 1500);
    }
  };

  fill(main,
    header("System", s.os + " · kernel " + s.kernel),
    readOnlyNote(),
    h("div.grid.wide",
      h("div.card.stack",
        h("h2", "Host name"),
        h("p.muted.small", "Letters, digits and '-'. The device is found on every port by this name with .local (mDNS), " +
          "also without a DHCP server. Changing it creates no new HTTPS certificate."),
        h("label", "Host name", host),
        h("div.small", "Found as ", local),
        admin ? h("div.row", h("button.primary", { onclick: saveHost }, "Save")) : null),
      h("div.card.stack",
        h("h2", "Updates"),
        h("p.muted.small", checkedText(up.checked) + ". Apps are updated on the Apps page."),
        up.errors.map((e) => h("p.small.warn-text", e)),
        h("dl.kv",
          h("dt", "Enzo WebUI"), h("dd", up.webui.latest ? versionText(up.webui) : up.webui.current,
            h("div.muted.small", "from github.com/" + u.repo)),
          h("dt", "Debian"), h("dd", up.checked.startsWith("0001-") ? "–"
            : up.system.length ? `${up.system.length} package${up.system.length === 1 ? "" : "s"} can be upgraded` : "up to date",
            up.system.length ? h("details.small", h("summary", "Show"), h("p.mono", up.system.join(" "))) : null)),
        admin ? h("div.row",
          h("button", { onclick: () => runUpdates("check", "Checking for updates") }, "Check for updates"),
          up.system.length ? h("button.primary", { onclick: async () => {
            if (await confirmBox("Upgrade Debian?", `${up.system.length} packages are upgraded with apt. Changed configuration files are kept. ` +
              "Services may restart; the WebUI stays reachable.", "Upgrade")) runUpdates("system", "Upgrading Debian");
          } }, "Upgrade Debian") : null,
          up.webui.available ? h("button.primary", { onclick: async () => {
            if (await confirmBox("Update the WebUI?", `Version ${up.webui.latest} is downloaded from github.com/${u.repo}, checked against its SHA-256 ` +
              "checksums and installed. The WebUI restarts; if the new version does not start, the previous one comes back by itself.", "Update")) {
              if (await runUpdates("webui", "Updating the Enzo WebUI")) reloadAfterRestart();
            }
          } }, "Update WebUI") : null) : null),
      h("div.card.stack",
        h("h2", "Power"),
        h("p.muted.small", "The SD card is the only storage. Always shut down before pulling the power."),
        admin ? h("div.row",
          h("button", { onclick: () => power("reboot", "Restart", "The device restarts and is back in about 30 seconds.") }, "Restart"),
          h("button.danger", { onclick: () => power("poweroff", "Shut down", "The device shuts down. To start it again, disconnect and reconnect the power.") }, "Shut down"))
          : h("p.muted", "Only administrators can restart the device.")),
    ),
  );
}

// ---------- start ----------

(async () => {
  try {
    state.me = await api("GET", "/api/me");
    startApp();
  } catch (e) {
    showLogin();
  }
})();
