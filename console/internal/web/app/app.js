"use strict";
/* TDOA Console. No framework, no build step, no third-party requests.
   Rule for this file: text from the server (node names come straight off the
   radio and can be anything) only ever enters the page as text nodes — the h()
   helper below — never as HTML. */
(() => {
  // ---------------------------------------------------------------- helpers
  const $ = (s, el = document) => el.querySelector(s);
  const $$ = (s, el = document) => [...el.querySelectorAll(s)];
  const SVGNS = "http://www.w3.org/2000/svg";

  function h(tag, props, ...kids) {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(props || {})) {
      if (v == null || v === false) continue;
      if (k === "class") el.className = v;
      else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
      else if (k === "dataset") Object.assign(el.dataset, v);
      else if (k === "value") el.value = v;
      else if (k === "checked" || k === "disabled" || k === "hidden" || k === "selected") el[k] = !!v;
      else el.setAttribute(k, v === true ? "" : String(v));
    }
    add(el, kids);
    return el;
  }
  function s(tag, attrs, ...kids) {
    const el = document.createElementNS(SVGNS, tag);
    for (const [k, v] of Object.entries(attrs || {})) if (v != null) el.setAttribute(k, String(v));
    add(el, kids);
    return el;
  }
  function add(el, kids) {
    for (const k of kids.flat(Infinity)) {
      if (k == null || k === false) continue;
      el.appendChild(k instanceof Node ? k : document.createTextNode(String(k)));
    }
  }
  const clear = (el) => { while (el.firstChild) el.removeChild(el.firstChild); return el; };

  const fmt = {
    n: (v, d = 0) => v == null || isNaN(v) ? "—" : Number(v).toLocaleString(undefined, { maximumFractionDigits: d, minimumFractionDigits: d }),
    km: (m) => m == null ? "—" : m < 1000 ? `${Math.round(m)} m` : `${(m / 1000).toFixed(m < 10000 ? 1 : 0)} km`,
    us: (ns) => ns == null ? "—" : `${(ns / 1000).toFixed(Math.abs(ns) < 10000 ? 2 : 1)} µs`,
    ago(t) {
      if (!t) return "never";
      const d = Date.now() / 1000 - t;
      if (d < 0) return "just now";
      if (d < 60) return `${Math.round(d)} s ago`;
      if (d < 3600) return `${Math.round(d / 60)} min ago`;
      if (d < 86400) return `${(d / 3600).toFixed(1)} h ago`;
      return `${Math.round(d / 86400)} d ago`;
    },
    time: (ns) => new Date(ns / 1e6).toLocaleTimeString([], { hour12: false }),
    dt: (t) => new Date(t * 1000).toLocaleString([], { hour12: false }),
    ll: (la, lo) => la == null ? "—" : `${la.toFixed(5)}, ${lo.toFixed(5)}`,
  };

  function toast(msg, err) {
    const t = $("#toast");
    t.textContent = msg;
    t.className = "toast show" + (err ? " err" : "");
    clearTimeout(toast._t);
    toast._t = setTimeout(() => t.className = "toast", 3200);
  }

  // ---------------------------------------------------------------- api
  let me = null;
  async function api(path, opts = {}) {
    const init = { credentials: "same-origin", headers: {} };
    if (opts.method) init.method = opts.method;
    if (opts.body !== undefined) {
      init.headers["Content-Type"] = "application/json";
      init.body = JSON.stringify(opts.body);
    }
    if (init.method && init.method !== "GET") init.headers["X-CSRF"] = me ? me.csrf : "";
    const r = await fetch(path, init);
    if (r.status === 401) { location.replace("/login"); throw new Error("signed out"); }
    if (opts.raw) { if (!r.ok) throw new Error("HTTP " + r.status); return r; }
    let j = null;
    try { j = await r.json(); } catch (_) {}
    if (!r.ok) throw new Error((j && j.error) || ("HTTP " + r.status));
    return j;
  }
  const simQ = () => state.sim ? "sim=1" : "sim=0";

  // ---------------------------------------------------------------- state
  const state = {
    sim: localStorage.getItem("tdoa.sim") === "1",
    view: "map",
    base: localStorage.getItem("tdoa.base") || "dark",
    layers: Object.assign({ heat: true, estimates: true, rough: false, receivers: true, refs: true, fixes: false, truth: true, waves: true },
      JSON.parse(localStorage.getItem("tdoa.layers") || "{}")),
    receivers: [], nodes: [], rxById: {}, truth: [],
    focus: null,      // node key being inspected
    rateTimes: [],
  };

  // ---------------------------------------------------------------- shell
  async function boot() {
    try { me = await api("/api/auth/me"); } catch (_) { return; }
    if (me.stage !== "full") { location.replace("/login"); return; }
    $("#user-name").textContent = me.user;
    $("#user-role").textContent = me.role;
    document.body.classList.toggle("admin", me.role === "admin");
    setMode(state.sim, true);
    wireShell();
    if (me.mustChange) { await passwordDialog(true); }
    initMap();
    window.addEventListener("hashchange", route);
    route();
    connectStream();
    refreshTop();
    setInterval(refreshTop, 15000);
    setInterval(() => { if (state.view === "map") loadMap(); }, 20000);
  }

  function wireShell() {
    $("#mode-live").onclick = () => setMode(false);
    $("#mode-sim").onclick = () => setMode(true);
    initSimCtl();
    const menu = $("#user-menu");
    $("#user-btn").onclick = (e) => { e.stopPropagation(); menu.hidden = !menu.hidden; };
    document.addEventListener("click", () => menu.hidden = true);
    menu.onclick = async (e) => {
      const act = e.target.dataset.act;
      if (act === "password") passwordDialog(false);
      if (act === "others") { await api("/api/account/logout-others", { method: "POST", body: {} }); toast("Other sessions signed out"); }
      if (act === "logout") { await api("/api/auth/logout", { method: "POST", body: {} }).catch(() => {}); location.replace("/login"); }
    };
    $("#drawer-close").onclick = closeDrawer;
    document.addEventListener("keydown", (e) => { if (e.key === "Escape") { closeDrawer(); if (!$("#modal").dataset.locked) closeModal(); } });
  }

  function setMode(sim, quiet) {
    state.sim = sim;
    localStorage.setItem("tdoa.sim", sim ? "1" : "0");
    document.body.classList.toggle("sim", sim);
    $("#mode-live").classList.toggle("on", !sim);
    $("#mode-sim").classList.toggle("on", sim);
    if (quiet) return;
    state.focus = null;
    closeDrawer();
    clear($("#ticker"));
    state.rateTimes = [];
    connectStream();
    refreshTop();
    route();
    fitDone = false;
    loadMap();
  }

  function route() {
    const v = (location.hash.match(/^#\/(\w+)/) || [])[1] || "map";
    state.view = ["map", "nodes", "receivers", "events", "calibrate", "admin"].includes(v) ? v : "map";
    for (const a of $$(".rail a")) a.classList.toggle("on", a.dataset.view === state.view);
    for (const sec of $$(".view")) sec.hidden = sec.id !== "view-" + state.view;
    const render = { map: () => { map.invalidateSize(); loadMap(); }, nodes: pageNodes, receivers: pageReceivers, events: pageEvents, calibrate: pageCalibrate, admin: pageAdmin }[state.view];
    render();
  }

  // ---------------------------------------------------------------- simulator controls (admin page and map)
  const simToast = { start: "Simulator started", stop: "Simulator paused", purge: "Sim data deleted", restart: "Simulator restarted: new nodes, empty map" };
  async function simAction(a) {
    try {
      await api("/api/sim/" + a, { method: "POST", body: {} });
      toast(simToast[a] || "Simulator: " + a);
      if ((a === "start" || a === "restart") && !state.sim) setMode(true);
      refreshTop();
      if (state.view === "map") { if (a === "restart" || a === "purge") closeDrawer(); loadMap(); }
      return true;
    } catch (e) { toast(e.message, true); return false; }
  }

  // The map's simulator bar (admins, Simulation mode): pause or resume, and restart fresh.
  let simBusy = false;
  function setSimCtl(running) {
    const st = $("#sim-state"), tg = $("#sim-toggle");
    if (!st) return;
    st.textContent = running ? "Simulator running" : "Simulator paused";
    st.classList.toggle("running", !!running);
    tg.textContent = running ? "Pause" : "Resume";
    tg.title = running ? "Stop sending simulated packets; the map keeps what it has" : "Carry on with the same simulated nodes";
    tg.dataset.running = running ? "1" : "0";
  }
  function initSimCtl() {
    const run = async (a) => {
      if (simBusy) return;
      simBusy = true; $("#sim-toggle").disabled = $("#sim-restart").disabled = true;
      await simAction(a);
      simBusy = false; $("#sim-toggle").disabled = $("#sim-restart").disabled = false;
    };
    $("#sim-toggle").onclick = () => run($("#sim-toggle").dataset.running === "1" ? "stop" : "start");
    $("#sim-restart").onclick = () => confirmDialog("Restart the simulation from scratch?",
      "All simulated data is deleted and new nodes are invented in new places, then it starts again, so you can watch the map build. Live data is not touched.", () => run("restart"));
  }

  async function refreshTop() {
    try {
      const j = await api("/api/summary?" + simQ());
      const sm = j.summary;
      const el = clear($("#topstats"));
      const stat = (label, v, warn) => h("span", { class: warn ? "warn" : "" }, label, " ", h("b", {}, v));
      el.append(
        stat("receivers", `${sm.receiversLive}/${sm.receivers}`, sm.receivers > 0 && sm.receiversLocked < sm.receiversLive),
        stat("heard by 2+ (24 h)", fmt.n(sm.multi24h)),
        stat("nodes located", `${sm.located}/${sm.nodes}`),
      );
      if (!state.sim && !j.mqtt) el.append(h("span", { class: "warn", title: "The collector is not connected to the MQTT broker" }, h("b", {}, "MQTT offline")));
      if (state.sim && !j.simRunning) el.append(h("span", { class: "muted" }, "simulator stopped"));
      if (state.sim) setSimCtl(j.simRunning);
    } catch (_) {}
  }

  // ---------------------------------------------------------------- live stream
  let es = null;
  function connectStream() {
    if (es) es.close();
    es = new EventSource("/api/stream?" + simQ());
    es.onmessage = (m) => {
      let d; try { d = JSON.parse(m.data); } catch (_) { return; }
      if (d.type === "event") onLiveEvent(d.data);
    };
    es.addEventListener("bye", () => { es.close(); location.replace("/login"); });
  }

  function onLiveEvent(ev) {
    const now = Date.now();
    state.rateTimes.push(now);
    state.rateTimes = state.rateTimes.filter((t) => now - t < 60000);
    $("#rate").textContent = state.rateTimes.length;
    const b = $(".beat"); b.classList.remove("on"); void b.offsetWidth; b.classList.add("on");
    addTicker(ev);
    if (state.view === "map" && state.layers.waves) waves(ev);
    if (state.view === "events") prependEventRow(ev);
  }

  function miniLadder(arr) {
    const svg = s("svg", { viewBox: "0 0 150 18", preserveAspectRatio: "none", class: "mini" });
    svg.append(s("line", { x1: 0, y1: 17, x2: 150, y2: 17, class: "base" }));
    const max = Math.max(1, ...arr.map((a) => a.relNs));
    for (const a of arr) {
      const x = 4 + (a.relNs / max) * 142;
      svg.append(s("line", { x1: x, y1: 2, x2: x, y2: 16 }));
    }
    return svg;
  }

  function addTicker(ev) {
    const t = $("#ticker");
    const label = ev.name || nodeLabel(ev.node);
    const el = h("div", { class: "tk" + (ev.nRx < 2 ? " one" : ""), title: "Show on the map", onclick: () => ev.node && openNode(ev.node) },
      h("div", { class: "a" }, h("b", {}, label || ev.type), h("span", {}, `${ev.nRx} rx`)),
      miniLadder(ev.arrivals || []));
    t.prepend(el);
    while (t.children.length > 14) t.lastChild.remove();
  }

  function nodeLabel(key) {
    if (!key) return "";
    const n = state.nodes.find((x) => x.key === key);
    if (n && n.name) return n.name;
    if (key.startsWith("pfx:")) return key.slice(4);
    return key.slice(3, 11) + "…";
  }

  // ---------------------------------------------------------------- map
  let map, baseLayer, heatLayer, focusHeat, layerGroups = {}, fitDone = false, heatURL = null, focusURL = null;
  const ATTR = { dark: "© OpenStreetMap contributors", osm: "© OpenStreetMap contributors", topo: "© OpenStreetMap contributors, SRTM · style © OpenTopoMap (CC-BY-SA)" };

  function initMap() {
    map = L.map("map", { zoomControl: true, attributionControl: true, preferCanvas: false, worldCopyJump: true, minZoom: 3 })
      .setView([49.25, -123.6], 8);
    map.attributionControl.setPrefix(false);
    map.createPane("heat"); map.getPane("heat").style.zIndex = 350;
    map.createPane("geom"); map.getPane("geom").style.zIndex = 420;
    setBase(state.base);
    for (const k of ["estimates", "rough", "receivers", "refs", "fixes", "truth", "focus", "waves"]) layerGroups[k] = L.layerGroup().addTo(map);
    for (const b of $$("#base-seg button")) b.onclick = () => setBase(b.dataset.base);
    const toggles = $("#layer-toggles");
    const names = { heat: "Heat", estimates: "Estimates", rough: "Rough", receivers: "Receivers", refs: "References", fixes: "Single fixes", truth: "Truth", waves: "Waves" };
    for (const [k, label] of Object.entries(names)) {
      const b = h("button", { type: "button", class: (state.layers[k] ? "on" : "") + (k === "truth" ? " sim-only" : ""), onclick: () => {
        state.layers[k] = !state.layers[k];
        b.classList.toggle("on", state.layers[k]);
        localStorage.setItem("tdoa.layers", JSON.stringify(state.layers));
        applyLayers();
        if (k === "rough") loadMap(); // the heat picture follows the Rough layer
      } }, label);
      toggles.append(b);
    }
    map.on("click", () => { if (state.focus || layerGroups.focus.getLayers().length) closeDrawer(); });
  }

  function setBase(name) {
    if (!ATTR[name]) name = "dark";
    state.base = name;
    localStorage.setItem("tdoa.base", name);
    if (baseLayer) map.removeLayer(baseLayer);
    const src = name === "dark" ? "osm" : name;
    baseLayer = L.tileLayer(`/tiles/${src}/{z}/{x}/{y}.png`, { maxZoom: name === "topo" ? 17 : 19, attribution: ATTR[name], className: "tiles-" + name }).addTo(map);
    for (const b of $$("#base-seg button")) b.classList.toggle("on", b.dataset.base === name);
    document.body.classList.toggle("base-light", name !== "dark");
  }

  function applyLayers() {
    const on = (g, v) => v ? (map.hasLayer(g) || g.addTo(map)) : map.removeLayer(g);
    on(layerGroups.estimates, state.layers.estimates);
    on(layerGroups.rough, state.layers.rough || !!state.focus);
    on(layerGroups.receivers, state.layers.receivers);
    on(layerGroups.refs, state.layers.refs);
    on(layerGroups.fixes, state.layers.fixes);
    on(layerGroups.truth, state.layers.truth && state.sim);
    if (heatLayer) on(heatLayer, state.layers.heat && !state.focus);
    if (state.layers.fixes) loadFixes();
  }

  async function pngOverlay(url) {
    const r = await api(url, { raw: true });
    const b = (r.headers.get("X-Bounds") || "").split(",").map(Number);
    if (b.length !== 4 || b.some(isNaN)) throw new Error("no bounds");
    const blob = await r.blob();
    return { url: URL.createObjectURL(blob), bounds: [[b[0], b[1]], [b[2], b[3]]] };
  }

  async function loadMap() {
    try {
      const [rxs, nodes] = await Promise.all([api("/api/receivers?" + simQ()), api("/api/nodes?" + simQ())]);
      state.receivers = rxs; state.nodes = nodes;
      state.rxById = Object.fromEntries(rxs.map((r) => [r.id, r]));
      drawReceivers(); drawEstimates();
      if (state.sim) {
        const t = await api("/api/sim?truth=1");
        state.truth = t.truth || [];
        drawTruth();
      }
      if (!fitDone) fitAll();
      applyLayers();
      // global heat
      try {
        const o = await pngOverlay("/api/heat?" + simQ() + (state.layers.rough ? "&rough=1" : ""));
        if (heatLayer) map.removeLayer(heatLayer);
        if (heatURL) URL.revokeObjectURL(heatURL);
        heatURL = o.url;
        heatLayer = L.imageOverlay(o.url, o.bounds, { pane: "heat", className: "heat-layer", opacity: 0.85, interactive: false });
        if (state.layers.heat && !state.focus) heatLayer.addTo(map);
      } catch (_) { /* nothing to draw yet */ }
      maybeEmptyHint();
    } catch (e) { if (e.message !== "signed out") toast(e.message, true); }
  }

  function maybeEmptyHint() {
    const positioned = state.receivers.filter((r) => r.lat != null).length;
    let hint = $("#map-empty");
    if (positioned >= 2) { if (hint) hint.remove(); return; }
    if (!hint) {
      hint = h("div", { id: "map-empty", class: "note" });
      hint.style.cssText = "position:absolute;top:60px;left:56px;z-index:500;max-width:420px";
      $("#view-map").append(hint);
    }
    clear(hint).append(state.sim
      ? h("span", {}, "The simulator has no data. ", me.role === "admin" ? h("a", { href: "#/admin" }, "Start it from Admin") : "Ask an admin to start it", ".")
      : h("span", {}, `${positioned} receiver${positioned === 1 ? "" : "s"} with a position. Locating needs at least 2 hearing the same packet, 3+ for a point. Try `,
          h("a", { href: "#", onclick: (e) => { e.preventDefault(); setMode(true); } }, "Simulation"), " to see the full system working."));
  }

  function fitAll() {
    const pts = state.receivers.filter((r) => r.lat != null).map((r) => [r.lat, r.lon]);
    for (const n of state.nodes) if (n.estLat != null) pts.push([n.estLat, n.estLon]);
    if (pts.length) { map.fitBounds(L.latLngBounds(pts).pad(0.25), { maxZoom: 11 }); fitDone = true; }
  }

  function rxIcon(r) {
    const age = Date.now() / 1000 - r.lastSeen;
    const cls = age > 180 ? "stale" : !r.locked ? "nolock" : "";
    const svg = s("svg", { viewBox: "0 0 18 18", class: "rx-icon " + cls }, s("path", { class: "d", d: "M9 1.5 16.5 9 9 16.5 1.5 9z" }));
    return L.divIcon({ html: svg, className: "", iconSize: [18, 18], iconAnchor: [9, 9] });
  }

  function drawReceivers() {
    const g = layerGroups.receivers; g.clearLayers();
    for (const r of state.receivers) {
      if (r.lat == null || !r.enabled) continue;
      const m = L.marker([r.lat, r.lon], { icon: rxIcon(r), zIndexOffset: 500, keyboard: false });
      m.bindTooltip(h("div", {}, h("div", { class: "tt-name" }, r.name || r.id),
        h("div", { class: "tt-sub" }, `${r.locked ? "GPS locked" : "NO LOCK"} · ${r.sats} sats · ${fmt.ago(r.lastSeen)}`)), { direction: "top", offset: [0, -8] });
      m.on("click", (e) => { L.DomEvent.stopPropagation(e); openReceiver(r.id); });
      g.addLayer(m);
    }
  }

  function confidence(n) {
    if (n.estLat == null) return { cls: "none", text: "no estimate" };
    if (n.estRx < 3) return { cls: "lo", text: n.estRx === 2 ? "band only (2 places)" : "heard from 1 place" };
    if (n.estEvents < 3) return { cls: "lo", text: "too few tx" };
    const r = n.estRadiusM;
    if (r < 1000 && n.estEvents >= 5) return { cls: "hi", text: "good" };
    if (r < 4000) return { cls: "mid", text: "fair" };
    return { cls: "lo", text: "rough" };
  }

  function drawEstimates() {
    const good = layerGroups.estimates, rough = layerGroups.rough;
    good.clearLayers(); rough.clearLayers();
    for (const n of state.nodes) {
      if (n.estLat == null) continue;
      const c = confidence(n);
      if (state.focus && state.focus !== n.key) continue;
      const g = c.cls === "lo" ? rough : good;
      if (c.cls !== "lo") g.addLayer(L.circle([n.estLat, n.estLon], { radius: Math.max(80, n.estRadiusM || 0), color: n.reference ? "#5ee08a" : "#ffb547", weight: 1.2,
        dashArray: "4 5", fill: false, opacity: 0.7, interactive: false }));
      const svg = s("svg", { viewBox: "0 0 12 12", class: "node-dot" + (n.reference ? " ref" : "") + (c.cls === "lo" ? " weak" : "") }, s("circle", { class: "c", cx: 6, cy: 6, r: 4.5 }));
      const m = L.marker([n.estLat, n.estLon], { icon: L.divIcon({ html: svg, className: "", iconSize: [12, 12], iconAnchor: [6, 6] }), zIndexOffset: 300 });
      m.bindTooltip(h("div", {}, h("div", { class: "tt-name" }, n.name || nodeLabel(n.key)),
        h("div", { class: "tt-sub" }, `±${fmt.km(n.estRadiusM)} · ${n.estEvents} tx · ${c.text}`)), { direction: "top", offset: [0, -6] });
      m.on("click", (e) => { L.DomEvent.stopPropagation(e); openNode(n.key); });
      g.addLayer(m);
    }
    // references with a known position, on their own layer
    const g = layerGroups.refs; g.clearLayers();
    for (const n of state.nodes) {
      if (!n.reference || n.refLat == null) continue;
      const why = n.estLat != null ? `estimate ±${fmt.km(n.estRadiusM)} (filled green dot)`
        : n.multi ? "not located yet" : "heard by only one receiver so far — no estimate, and no use for calibration yet";
      // a survey-point triangle; the 24 px icon box around it takes the mouse
      const svg = s("svg", { viewBox: "0 0 24 24", class: "ref-icon" }, s("path", { d: "M12 3.5 21 19.5H3z" }), s("circle", { cx: 12, cy: 14, r: 2.2 }));
      g.addLayer(L.marker([n.refLat, n.refLon], { icon: L.divIcon({ html: svg, className: "", iconSize: [24, 24], iconAnchor: [12, 14] }), zIndexOffset: 250, keyboard: false })
        .bindTooltip(h("div", {}, h("div", { class: "tt-name" }, n.name || nodeLabel(n.key)), h("div", { class: "tt-sub" }, "reference — known position"), h("div", { class: "tt-sub" }, why)), { direction: "top", offset: [0, -12] })
        .on("click", (e) => { L.DomEvent.stopPropagation(e); openNode(n.key); }));
    }
  }

  function drawTruth() {
    const g = layerGroups.truth; g.clearLayers();
    for (const t of state.truth) {
      if (state.focus && state.focus !== t.key) continue;
      const svg = s("svg", { viewBox: "0 0 16 16", class: "truth-icon" }, s("path", { d: "M3 3l10 10M13 3 3 13" }));
      const m = L.marker([t.lat, t.lon], { icon: L.divIcon({ html: svg, className: "", iconSize: [16, 16], iconAnchor: [8, 8] }), interactive: true, zIndexOffset: 200 });
      m.bindTooltip(h("div", {}, h("div", { class: "tt-name" }, t.name), h("div", { class: "tt-sub" }, "true position (simulated)")), { direction: "top" });
      g.addLayer(m);
    }
  }

  async function loadFixes() {
    const g = layerGroups.fixes; g.clearLayers();
    try {
      const evs = await api(`/api/events?min=3&limit=300&${simQ()}`);
      for (const e of evs) {
        if (e.fixLat == null) continue;
        const good = e.fixRmsNs != null && e.fixRmsNs < 3000;
        const color = good ? "#4fd1c5" : "#ff6b6b";
        const heard = (e.arrivals || []).map((a) => (state.receivers.find((r) => r.id === a.rx) || {}).name || a.rx);
        g.addLayer(L.circleMarker([e.fixLat, e.fixLon], { radius: 2.5, color, weight: 0, fillOpacity: 0.7, interactive: false }));
        // the dot is only 5 px wide; an invisible, larger disc over it takes the mouse
        g.addLayer(L.circleMarker([e.fixLat, e.fixLon], { radius: 8, stroke: false, fill: true, fillColor: color, fillOpacity: 0.001 })
          .bindTooltip(h("div", {}, h("div", { class: "tt-name" }, e.name || (e.node ? nodeLabel(e.node) : "Unknown sender")),
            h("div", { class: "tt-sub" }, `one packet · ${fmt.dt(e.tNs / 1e9)}`),
            h("div", { class: "tt-sub" }, `heard by ${heard.join(", ")}`),
            h("div", { class: "tt-sub" }, e.nRx === 3 ? "3 receivers always fit exactly, so this is unchecked" : `timing misfit ${fmt.us(e.fixRmsNs)}${good ? "" : " — poor fit"}`)),
          { direction: "top", offset: [0, -4] })
          .on("click", () => openEvent(e.id, e.node)));
      }
    } catch (_) {}
  }

  // wavefronts: each receiver that heard a packet rings in arrival order
  let activeWaves = 0;
  function waves(ev) {
    if (!ev.arrivals || activeWaves > 40) return;
    const reduce = matchMedia("(prefers-reduced-motion: reduce)").matches;
    if (reduce) return;
    for (const a of ev.arrivals) {
      const r = state.rxById[a.rx];
      if (!r || r.lat == null) continue;
      const delay = Math.min(1500, a.relNs / 1000 * 25); // 1 µs → 25 ms
      setTimeout(() => {
        activeWaves++;
        const c = L.circle([r.lat, r.lon], { radius: 10, color: ev.nRx >= 3 ? "#ffb547" : "#4fd1c5", weight: 1.5, fill: false, opacity: 0.9, interactive: false })
          .addTo(layerGroups.waves);
        const t0 = performance.now();
        const step = (t) => {
          const p = (t - t0) / 1600;
          if (p >= 1) { layerGroups.waves.removeLayer(c); activeWaves--; return; }
          c.setRadius(200 + p * 14000);
          c.setStyle({ opacity: 0.9 * (1 - p) });
          requestAnimationFrame(step);
        };
        requestAnimationFrame(step);
      }, delay);
    }
  }

  // ---------------------------------------------------------------- drawer
  function openDrawer() { $("#drawer").hidden = false; return clear($("#drawer-body")); }
  function closeDrawer() {
    $("#drawer").hidden = true;
    layerGroups.focus.clearLayers(); // a transmission's arcs go with the panel, however it was opened
    if (state.focus) {
      state.focus = null;
      if (focusHeat) { map.removeLayer(focusHeat); focusHeat = null; }
      drawEstimates(); drawTruth(); applyLayers();
    }
  }

  async function openNode(key) {
    if (state.view !== "map") location.hash = "#/map";
    state.focus = key;
    const body = openDrawer();
    body.append(h("div", { class: "muted" }, "Loading…"));
    let j;
    try { j = await api("/api/nodes/" + encodeURIComponent(key)); } catch (e) { clear(body).append(h("div", { class: "note warn" }, e.message)); return; }
    const n = j.node;
    drawEstimates(); drawTruth(); applyLayers();
    layerGroups.focus.clearLayers();
    // this node's own probability surface
    if (focusHeat) { map.removeLayer(focusHeat); focusHeat = null; }
    try {
      const o = await pngOverlay("/api/nodes/" + encodeURIComponent(key) + "/heat");
      if (focusURL) URL.revokeObjectURL(focusURL);
      focusURL = o.url;
      if (state.focus === key) {
        focusHeat = L.imageOverlay(o.url, o.bounds, { pane: "heat", className: "heat-layer", opacity: 0.9 }).addTo(map);
        if (n.estLat != null) map.flyTo([n.estLat, n.estLon], Math.max(map.getZoom(), zoomFor(n.estRadiusM)), { duration: 0.8 });
      }
    } catch (_) {}
    renderNodeDrawer(body, j);
  }

  function zoomFor(r) { return r == null ? 10 : r < 500 ? 14 : r < 1500 ? 13 : r < 4000 ? 12 : r < 10000 ? 11 : 10; }

  function renderNodeDrawer(body, j) {
    const n = j.node;
    clear(body);
    const c = confidence(n);
    body.append(
      h("h2", {}, n.name || nodeLabel(n.key)),
      h("div", { class: "key" }, n.key.startsWith("pk:") ? n.key.slice(3) : `prefix ${n.prefix} (${n.idBytes} byte${n.idBytes > 1 ? "s" : ""})`),
      h("div", { class: "big" },
        h("div", {}, h("div", { class: "v" }, n.estRadiusM != null ? "±" + fmt.km(n.estRadiusM) : "—"), h("div", { class: "l" }, "uncertainty (1σ)")),
        h("div", {}, h("div", { class: "v" }, fmt.n(n.estEvents)), h("div", { class: "l" }, "transmissions used")),
        h("div", {}, h("div", { class: "v" }, fmt.n(n.estRx)), h("div", { class: "l" }, "places heard from"))),
      h("div", {}, h("span", { class: "conf " + c.cls }, c.text), " ", n.reference ? h("span", { class: "pill green" }, "reference") : null, " ", n.role ? h("span", { class: "pill" }, n.role) : null),
    );
    const kv = h("dl", { class: "kv" });
    const row = (k, v) => kv.append(h("dt", {}, k), h("dd", {}, v));
    row("Estimate", fmt.ll(n.estLat, n.estLon));
    if (n.advLat != null) {
      const d = n.estLat != null ? distance(n.estLat, n.estLon, n.advLat, n.advLon) : null;
      row("Advertised", fmt.ll(n.advLat, n.advLon) + (d != null ? `  (${fmt.km(d)} from estimate)` : ""));
    }
    if (n.reference) row("Reference at", fmt.ll(n.refLat, n.refLon));
    if (j.truth) {
      const d = n.estLat != null ? distance(n.estLat, n.estLon, j.truth.lat, j.truth.lon) : null;
      row("True (sim)", fmt.ll(j.truth.lat, j.truth.lon) + (d != null ? `  → error ${fmt.km(d)}` : ""));
    }
    row("Heard", `${fmt.n(n.events)} tx, ${fmt.n(n.multi)} by 2+ rx`);
    row("Last heard", fmt.ago(n.lastSeen));
    row("Estimated", n.estAt ? fmt.ago(n.estAt) : "not yet");
    body.append(kv);
    if (n.estRx === 2) body.append(h("div", { class: "note" }, "This node has only been heard from two separate places. Receivers within 500 m of each other count as one. Two places give a curved band, not a point: the heat shows the band. A third place, or moving a receiver, turns it into a spot."));
    if (n.key.startsWith("pfx:") && n.idBytes === 1) body.append(h("div", { class: "note warn" }, "Identified by a 1-byte prefix only: up to 1 in 256 nodes share it, so this may be several radios blended together."));
    if (j.prefixMatches && j.prefixMatches.length) {
      body.append(h("div", { class: "note" }, "Advertised nodes with this prefix: ", j.prefixMatches.map((m, i) => [i ? ", " : "", m.name || m.pubkey.slice(0, 8)])));
    }
    if (me.role === "admin") {
      const actions = h("div", { class: "toolbar" });
      actions.append(h("button", { class: "btn small", onclick: async () => { await api(`/api/nodes/${encodeURIComponent(n.key)}/recompute`, { method: "POST", body: {} }).catch((e) => toast(e.message, true)); openNode(n.key); } }, "Recompute"));
      if (!n.reference) {
        actions.append(h("button", { class: "btn small", onclick: () => referenceDialog(n) }, "Mark as reference…"));
      } else {
        actions.append(h("button", { class: "btn small danger", onclick: async () => { await api(`/api/nodes/${encodeURIComponent(n.key)}/reference`, { method: "POST", body: { on: false, note: "" } }); toast("Reference removed"); openNode(n.key); } }, "Remove reference"));
      }
      body.append(actions);
    }
    body.append(h("h3", {}, "Recent transmissions"));
    const list = h("div", { class: "ev-list" });
    for (const e of j.events || []) {
      const r = h("div", { class: "ev-row", onclick: () => { $$(".ev-row", list).forEach((x) => x.classList.remove("on")); r.classList.add("on"); openEvent(e.id, n.key, body); } },
        h("span", { class: "t" }, fmt.time(e.tNs)), miniLadder(e.arrivals || []), h("span", { class: "n" }, e.nRx));
      list.append(r);
    }
    if (!(j.events || []).length) list.append(h("div", { class: "muted" }, "None stored."));
    body.append(list, h("div", { id: "ev-detail" }));
  }

  function distance(a, b, c, d) {
    const R = 6371008.8, r = Math.PI / 180;
    const x = Math.sin((c - a) * r / 2) ** 2 + Math.cos(a * r) * Math.cos(c * r) * Math.sin((d - b) * r / 2) ** 2;
    return 2 * R * Math.asin(Math.min(1, Math.sqrt(x)));
  }

  // one transmission: hyperbolas, fix and the arrival ladder
  async function openEvent(id, nodeKey, intoBody) {
    let g;
    try { g = await api(`/api/events/${id}/geometry`); } catch (e) { toast(e.message, true); return; }
    if (state.view !== "map") location.hash = "#/map";
    const grp = layerGroups.focus; grp.clearLayers();
    const colors = ["#4fd1c5", "#a78bfa", "#f472b6", "#5ee08a", "#ffb547", "#60a5fa"];
    g.curves.forEach((c, i) => {
      if (c.branch !== "ok") return;
      grp.addLayer(L.polyline(c.pts, { pane: "geom", color: colors[i % colors.length], weight: 2, opacity: 0.85, interactive: false }));
    });
    const pts = g.receivers.map((r) => [r.lat, r.lon]);
    // A receiver that has moved since is marked where it was when it heard this.
    for (const r of g.receivers) {
      const cur = state.receivers.find((x) => x.id === r.id);
      if (!cur || cur.lat == null || distance(cur.lat, cur.lon, r.lat, r.lon) < 200) continue;
      grp.addLayer(L.circleMarker([r.lat, r.lon], { pane: "geom", radius: 7, color: "#fff", weight: 2, dashArray: "3 3", fillOpacity: 0.2 })
        .bindTooltip(h("div", {}, h("div", { class: "tt-name" }, cur.name || r.id), h("div", { class: "tt-sub" }, "was here for this packet"))));
    }
    if (g.fix) {
      grp.addLayer(L.circleMarker(g.fix, { pane: "geom", radius: 7, color: "#fff", weight: 2, fillColor: "#ffb547", fillOpacity: 1 })
        .bindTooltip(h("div", {}, h("div", { class: "tt-name" }, "Single-packet fix"), h("div", { class: "tt-sub" }, `residual ${fmt.us(g.fixRmsNs)} rms`))));
      pts.push(g.fix);
    }
    if (pts.length) map.fitBounds(L.latLngBounds(pts).pad(0.2), { maxZoom: 12 });
    const target = intoBody ? $("#ev-detail", intoBody) : openDrawer();
    if (!target) return;
    clear(target);
    if (!intoBody) target.append(h("h2", {}, nodeLabel(nodeKey) || `Event ${id}`));
    if (g.curves.some((c) => c.branch === "ok")) target.append(h("div", { class: "note" },
      "The coloured arcs on the map are this one transmission. Each arc is every place where the difference in arrival time at one pair of receivers fits; the node is where they cross. ",
      h("button", { class: "btn small", type: "button", onclick: (ev) => { grp.clearLayers(); ev.currentTarget.remove(); } }, "Hide arcs"),
      " They also go when this panel closes (× or Esc) or you click the map."));
    target.append(h("h3", {}, "Arrival times"), ladder(g));
    if (g.note) target.append(h("div", { class: "note" }, g.note));
    const bad = g.curves.filter((c) => c.branch === "impossible");
    if (bad.length) target.append(h("div", { class: "note warn" }, `${bad.length} receiver pair${bad.length > 1 ? "s" : ""} disagree by more than the distance between them allows — at least one timestamp is off (the "second lump").`));
    if (g.fix) target.append(h("dl", { class: "kv" }, h("dt", {}, "Fix"), h("dd", {}, fmt.ll(g.fix[0], g.fix[1])), h("dt", {}, "RMS residual"),
      h("dd", {}, g.receivers.length === 3 ? "— (3 receivers always fit exactly; a 4th is the cross-check)" : fmt.us(g.fixRmsNs))));
  }

  function ladder(g) {
    const rows = g.receivers;
    const W = 360, rowH = 22, top = 18, left = 96, right = 14;
    const H = top + rows.length * rowH + 8;
    const vals = rows.map((r) => r.relNs);
    const max = Math.max(1000, ...vals);
    const x = (v) => left + (v / max) * (W - left - right);
    const svg = s("svg", { viewBox: `0 0 ${W} ${H}`, class: "ladder" });
    const ticks = 4;
    for (let i = 0; i <= ticks; i++) {
      const v = (max / ticks) * i;
      svg.append(s("line", { x1: x(v), y1: top - 4, x2: x(v), y2: H - 6, class: "ax" }), s("text", { x: x(v), y: 10, class: "tick", "text-anchor": "middle" }, (v / 1000).toFixed(v < 10000 ? 1 : 0) + " µs"));
    }
    rows.forEach((r, i) => {
      const y = top + i * rowH + rowH / 2;
      const rx = state.rxById[r.id];
      const res = g.residualNs ? g.residualNs[r.id] : null;
      const out = res != null && Math.abs(res) > 8000;
      svg.append(
        s("text", { x: left - 8, y: y + 4, class: "lbl", "text-anchor": "end" }, ((rx && rx.name) || r.id).slice(0, 12)),
        s("rect", { x: x(r.relNs) - 2, y: y - 7, width: 4, height: 14, rx: 1.5, class: "bar" + (out ? " out" : "") }),
      );
      if (res != null) svg.append(s("text", { x: Math.min(W - 4, x(r.relNs) + 8), y: y + 4, class: "res" }, (res >= 0 ? "+" : "") + (res / 1000).toFixed(1)));
    });
    return svg;
  }

  // ---------------------------------------------------------------- clock & temperature history
  // Two single-series charts on one time axis (never one chart with two
  // scales); one crosshair reads both. A table of the numbers sits below.
  function historyPanel(id) {
    const ranges = [[6, "6 h"], [24, "24 h"], [168, "7 d"], [720, "30 d"]];
    let hours = +localStorage.getItem("tdoa.histHours") || 24;
    const body = h("div", { class: "hist-body" }, h("div", { class: "muted" }, "Loading…"));
    const seg = h("div", { class: "seg hist-seg", role: "group", "aria-label": "Time range" });
    for (const [v, label] of ranges) seg.append(h("button", { type: "button", class: v === hours ? "on" : "", onclick: () => {
      hours = v; localStorage.setItem("tdoa.histHours", v);
      for (const b of seg.children) b.classList.toggle("on", b.textContent === label);
      load();
    } }, label));
    const wrap = h("div", { class: "hist" }, h("div", { class: "hist-head" }, h("span", { class: "hist-title" }, "Clock and temperature"), seg), body);
    async function load() {
      let d;
      try { d = await api(`/api/receivers/${encodeURIComponent(id)}/history?hours=${hours}`); }
      catch (e) { clear(body).append(h("div", { class: "note warn" }, e.message)); return; }
      drawHistory(body, d);
    }
    requestAnimationFrame(load); // after the panel is in the page, so it has a width
    return wrap;
  }

  function niceTicks(lo, hi, n) {
    const raw = (hi - lo) / n, mag = Math.pow(10, Math.floor(Math.log10(raw)));
    const step = [1, 2, 2.5, 5, 10].map((m) => m * mag).find((x) => x >= raw) || raw;
    const out = [];
    for (let v = Math.ceil(lo / step) * step; v <= hi + step * 1e-9; v += step) out.push(+v.toFixed(10));
    return { ticks: out, step };
  }

  function drawHistory(body, d) {
    clear(body);
    const pts = d.points.map((p) => ({ ...p, t: p.t + d.bucket / 2 }));
    const hasPPM = pts.some((p) => p.ppm != null), hasTC = pts.some((p) => p.tc != null);
    if (!pts.length || (!hasPPM && !hasTC)) {
      body.append(h("div", { class: "empty" }, "No history in this range yet. A reading is kept every 30 s from now on."));
      return;
    }
    const W = Math.max(280, Math.floor(body.clientWidth || 360)), L = 50, R = 10;
    const now = Date.now() / 1000, t0 = now - d.hours * 3600;
    const x = (t) => L + ((t - t0) / (now - t0)) * (W - L - R);
    const gap = d.bucket * 2.5;
    const short = d.hours <= 24;
    const tfmt = (t) => new Date(t * 1000).toLocaleString([], short ? { hour: "2-digit", minute: "2-digit", hour12: false } : { month: "short", day: "numeric" });
    const lost = pts.filter((p) => p.locked < 1);
    const specs = [];
    if (hasPPM) specs.push({ key: "ppm", title: "Crystal error", unit: "ppm", get: (p) => p.ppm, lo: (p) => p.ppmMin, hi: (p) => p.ppmMax, f: (v) => v.toFixed(3), minSpan: 0.2 });
    if (hasTC) specs.push({ key: "tc", title: "Chip temperature", unit: "°C", get: (p) => p.tc, f: (v) => v.toFixed(1), minSpan: 2 });
    const charts = [];
    // A readout line instead of a floating tooltip: narrow cards and touch
    // screens keep the charts uncovered. It shows the latest reading until a
    // point is hovered.
    const readout = h("div", { class: "hist-readout", "aria-live": "polite" });
    body.append(readout);
    specs.forEach((sp, ci) => {
      const last = ci === specs.length - 1;
      const H = last ? 118 : 100, T = 8, B = last ? 22 : 8;
      const vals = pts.flatMap((p) => [sp.get(p), sp.lo && sp.lo(p), sp.hi && sp.hi(p)]).filter((v) => v != null);
      let lo = Math.min(...vals), hi = Math.max(...vals);
      if (hi - lo < sp.minSpan) { const m = (hi + lo) / 2; lo = m - sp.minSpan / 2; hi = m + sp.minSpan / 2; }
      const pad = (hi - lo) * 0.08; lo -= pad; hi += pad;
      const y = (v) => T + (1 - (v - lo) / (hi - lo)) * (H - T - B);
      const svg = s("svg", { viewBox: `0 0 ${W} ${H}`, width: W, height: H, class: "hist-chart", role: "img",
        "aria-label": `${sp.title} over the last ${d.hours} hours` });
      for (const v of niceTicks(lo, hi, 3).ticks) {
        svg.append(s("line", { x1: L, x2: W - R, y1: y(v), y2: y(v), class: "grid" }),
          s("text", { x: L - 6, y: y(v) + 3.5, class: "tick", "text-anchor": "end" }, sp.f(v)));
      }
      if (last) {
        const n = W < 340 ? 3 : 4;
        for (let i = 0; i <= n; i++) {
          const t = t0 + ((now - t0) * i) / n;
          svg.append(s("text", { x: x(t), y: H - 6, class: "tick", "text-anchor": i === 0 ? "start" : i === n ? "end" : "middle" }, i === n ? "now" : tfmt(t)));
        }
      }
      // runs of consecutive readings; a gap means the receiver was silent
      const runs = []; let run = [];
      for (const p of pts) {
        if (sp.get(p) == null || (run.length && p.t - run[run.length - 1].t > gap)) { if (run.length) runs.push(run); run = []; }
        if (sp.get(p) != null) run.push(p);
      }
      if (run.length) runs.push(run);
      for (const r of runs) {
        if (sp.lo && r.length > 1) {
          const top = r.map((p) => `${x(p.t).toFixed(1)},${y(sp.hi(p)).toFixed(1)}`), bot = r.slice().reverse().map((p) => `${x(p.t).toFixed(1)},${y(sp.lo(p)).toFixed(1)}`);
          svg.append(s("polygon", { points: top.concat(bot).join(" "), class: "band" }));
        }
        if (r.length === 1) svg.append(s("circle", { cx: x(r[0].t), cy: y(sp.get(r[0])), r: 2.5, class: "pt" }));
        else svg.append(s("polyline", { points: r.map((p) => `${x(p.t).toFixed(1)},${y(sp.get(p)).toFixed(1)}`).join(" "), class: "line" }));
      }
      for (const p of lost) svg.append(s("rect", { x: x(p.t) - 1.5, y: H - B - 3, width: 3, height: 3, class: "lost" }));
      const cross = s("line", { y1: T, y2: H - B, class: "cross", visibility: "hidden" });
      const dot = s("circle", { r: 4, class: "hover-dot", visibility: "hidden" });
      svg.append(cross, dot);
      const latest = [...pts].reverse().find((p) => sp.get(p) != null);
      const head = h("div", { class: "hist-label" }, h("span", {}, `${sp.title} (${sp.unit})`), h("span", { class: "mono faint" }, latest ? `now ${sp.f(sp.get(latest))}` : "—"));
      body.append(head, svg);
      charts.push({ sp, svg, y, cross, dot });
    });
    // one crosshair for both charts
    const pick = (clientX, svg) => {
      const r = svg.getBoundingClientRect(), px = ((clientX - r.left) / r.width) * W;
      let best = null, bd = Infinity;
      for (const p of pts) { const dd = Math.abs(x(p.t) - px); if (dd < bd) { bd = dd; best = p; } }
      return bd < 30 ? best : null;
    };
    function read(p, isLatest) {
      clear(readout).append(
        h("span", { class: "when" }, isLatest ? "Latest" : new Date(p.t * 1000).toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", hour12: false })),
        p.ppm != null ? h("span", {}, h("b", { class: "mono" }, p.ppm.toFixed(3)), " ppm") : null,
        p.tc != null ? h("span", {}, h("b", { class: "mono" }, p.tc.toFixed(1)), " °C") : null,
        h("span", { class: p.locked >= 1 ? "muted" : "lostmark" }, p.locked >= 1 ? `${p.sats} sats` : `lock lost ${Math.round((1 - p.locked) * 100)}%`));
    }
    const show = (p, svg, clientX) => {
      for (const c of charts) {
        const v = c.sp.get(p), vis = v != null ? "visible" : "hidden";
        c.cross.setAttribute("x1", x(p.t)); c.cross.setAttribute("x2", x(p.t)); c.cross.setAttribute("visibility", "visible");
        c.dot.setAttribute("cx", x(p.t)); if (v != null) c.dot.setAttribute("cy", c.y(v)); c.dot.setAttribute("visibility", vis);
      }
      read(p, false);
    };
    const hide = () => { read(pts[pts.length - 1], true); for (const c of charts) { c.cross.setAttribute("visibility", "hidden"); c.dot.setAttribute("visibility", "hidden"); } };
    for (const c of charts) {
      c.svg.addEventListener("pointermove", (e) => { const p = pick(e.clientX, c.svg); if (p) show(p, c.svg, e.clientX); else hide(); });
      c.svg.addEventListener("pointerleave", hide);
    }
    hide();
    // summary in words, and the numbers
    const sum = [];
    const pv = pts.filter((p) => p.ppm != null);
    if (pv.length) {
      const lo = Math.min(...pv.map((p) => p.ppmMin)), hi = Math.max(...pv.map((p) => p.ppmMax));
      sum.push(`Crystal moved ${(hi - lo).toFixed(3)} ppm over this range (${lo.toFixed(3)} to ${hi.toFixed(3)}). Corrected every second against GPS, so only jumps between pulses would matter.`);
    }
    const tv = pts.filter((p) => p.tc != null);
    if (tv.length) sum.push(`Temperature ${Math.min(...tv.map((p) => p.tc)).toFixed(1)} to ${Math.max(...tv.map((p) => p.tc)).toFixed(1)} °C.`);
    if (lost.length) sum.push(`GPS lock was lost in ${lost.length} of ${pts.length} periods (red marks on the time axis).`);
    body.append(h("p", { class: "muted hist-sum" }, sum.join(" ")));
    const rows = pts.slice(-60).reverse();
    body.append(h("details", { class: "hist-data" }, h("summary", {}, `Numbers (latest ${rows.length})`),
      h("table", { class: "t" }, h("thead", {}, h("tr", {}, ["Time", "ppm", "°C", "Sats", "Lock"].map((t) => h("th", {}, t)))),
        h("tbody", {}, rows.map((p) => h("tr", {}, h("td", { class: "mono" }, new Date(p.t * 1000).toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", hour12: false })),
          h("td", { class: "mono" }, p.ppm != null ? p.ppm.toFixed(3) : "—"), h("td", { class: "mono" }, p.tc != null ? p.tc.toFixed(1) : "—"),
          h("td", { class: "mono" }, p.sats), h("td", {}, p.locked >= 1 ? "yes" : `${Math.round(p.locked * 100)}%`)))))));
  }

  async function openReceiver(id) {
    const body = openDrawer();
    let r;
    try { r = await api("/api/receivers/" + encodeURIComponent(id)); } catch (e) { body.append(h("div", { class: "note warn" }, e.message)); return; }
    body.append(h("h2", {}, r.name || r.id), h("div", { class: "key" }, r.id), receiverCard(r, true), historyPanel(r.id));
  }

  // ---------------------------------------------------------------- pages
  async function pageNodes() {
    const el = clear($("#view-nodes"));
    el.append(h("h2", {}, "Nodes"), h("p", { class: "lede" }, "Every transmitter the receivers have timed. A node is named when its advert was heard; otherwise it is known only by the path prefix it relays with. Click one to see its probability surface."));
    const q = h("input", { type: "search", placeholder: "Filter by name or prefix…", oninput: () => draw() });
    const only = h("select", { onchange: () => draw() }, h("option", { value: "located" }, "Located"), h("option", { value: "multi" }, "Heard by 2+"), h("option", { value: "all" }, "All"));
    el.append(h("div", { class: "toolbar" }, q, only));
    const tbl = h("table", { class: "t" });
    el.append(tbl);
    let nodes = [];
    try { nodes = await api("/api/nodes?" + simQ()); state.nodes = nodes; } catch (e) { toast(e.message, true); }
    function draw() {
      clear(tbl);
      tbl.append(h("thead", {}, h("tr", {}, ["Node", "ID", "Uncertainty", "Confidence", "Tx used", "Places", "Heard (2+)", "Last heard"].map((t, i) => h("th", { class: i >= 4 && i < 7 ? "r" : "" }, t)))));
      const f = q.value.trim().toLowerCase();
      const tb = h("tbody");
      const list = nodes.filter((n) => only.value === "all" || (only.value === "multi" ? n.multi > 0 : n.estLat != null))
        .filter((n) => !f || (n.name || "").toLowerCase().includes(f) || n.key.toLowerCase().includes(f))
        .sort((a, b) => (a.estLat == null) - (b.estLat == null) || (a.estRadiusM ?? 1e9) - (b.estRadiusM ?? 1e9));
      for (const n of list) {
        const c = confidence(n);
        tb.append(h("tr", { class: "click", onclick: () => openNode(n.key) },
          h("td", {}, n.name || h("span", { class: "muted" }, "unnamed"), n.reference ? h("span", { class: "pill green" }, " ref") : null),
          h("td", { class: "mono faint" }, n.key.startsWith("pk:") ? n.key.slice(3, 11) : n.prefix + ` (${n.idBytes}B)`),
          h("td", { class: "mono" }, n.estRadiusM != null ? "±" + fmt.km(n.estRadiusM) : "—"),
          h("td", {}, h("span", { class: "conf " + c.cls }, c.text)),
          h("td", { class: "r mono" }, fmt.n(n.estEvents)),
          h("td", { class: "r mono" }, fmt.n(n.estRx)),
          h("td", { class: "r mono" }, fmt.n(n.multi)),
          h("td", { class: "muted" }, fmt.ago(n.lastSeen))));
      }
      if (!list.length) tb.append(h("tr", {}, h("td", { colspan: 8 }, h("div", { class: "empty" }, "Nothing here yet."))));
      tbl.append(tb);
    }
    draw();
  }

  function meter(label, v, cls) { return h("div", { class: "meter" }, h("div", { class: "v " + (cls || "") }, v), h("div", { class: "l" }, label)); }

  function receiverCard(r, inDrawer) {
    const age = Date.now() / 1000 - r.lastSeen;
    const hl = r.health || {};
    const state_ = age > 180 ? ["offline", "red"] : !r.locked ? ["no GPS lock", "red"] : ["locked", "green"];
    const card = h("div", { class: inDrawer ? "" : "card" });
    if (!inDrawer) card.append(h("h4", {}, r.name || r.id, h("span", { class: "pill " + state_[1] }, state_[0]), r.offsetNs ? h("span", { class: "pill amber", title: "calibration offset" }, fmt.us(r.offsetNs)) : null,
      !r.calAt ? h("span", { class: "pill", title: "No calibration yet: nodes it hears get wider uncertainty" }, "uncalibrated") : null,
      !r.enabled ? h("span", { class: "pill amber", title: "Its data is stored but not used for locations. An admin turns it on in Edit… once its lock and clock look healthy." }, "not counted") : null),
      h("div", { class: "sub" }, `${r.id} · ${r.hw || "?"} · fw ${r.fw || "?"}`));
    else card.append(h("div", {}, h("span", { class: "pill " + state_[1] }, state_[0]), " ", h("span", { class: "muted" }, `${r.hw || ""} · fw ${r.fw || "?"}`)));
    const ppm = r.clockPpm;
    card.append(h("div", { class: "meters" },
      meter("satellites", fmt.n(r.sats), r.sats >= 6 ? "ok" : "warn"),
      meter("crystal", ppm != null ? `${ppm > 0 ? "+" : ""}${ppm.toFixed(1)} ppm` : "—"),
      meter("timed 24 h", fmt.n(r.arrivals24h)),
      meter("shared 24 h", fmt.n(r.multi24h)),
      meter("bad PPS", fmt.n(hl.badpps), hl.badpps > 0 ? "warn" : "ok"),
      meter("CRC fails", fmt.n(hl.crc), hl.crc > 0 ? "warn" : ""),
    ));
    const kv = h("dl", { class: "kv" });
    const row = (k, v) => kv.append(h("dt", {}, k), h("dd", {}, v));
    row("Position", fmt.ll(r.lat, r.lon) + (r.posFixed ? "  (pinned)" : "  (GPS)"));
    row("Last heard", fmt.ago(r.lastSeen));
    if (hl.up != null) row("Uptime", `${(hl.up / 3600).toFixed(1)} h`);
    if (hl.radio) row("Radio", String(hl.radio));
    if (hl.tc != null) row("Temperature", `${hl.tc} °C`);
    if (hl.batt != null) row("Battery", `${hl.batt.toFixed(2)} V${hl.batt < 3.5 ? " (low)" : ""}`);
    if (hl.gpsbytes != null && !r.locked) row("GPS module", hl.gpsbytes > 0 ? (hl.nmea > 0 ? "talking, no lock yet (needs open sky)" : "sending data that can't be read") : "silent: check its power and wiring");
    if (hl.reset) row("Last start", `${hl.reset}${hl.boots != null ? ` · start no. ${hl.boots}` : ""}`);
    if (hl.untimed || hl.noedge || hl.nohdr) row("Untimed", `${hl.untimed || 0} (no edge ${hl.noedge || 0}, no header ${hl.nohdr || 0})`);
    row("Offset", fmt.us(r.offsetNs));
    if (!r.sim && me.brokerUrl) row("Broker login", r.login ? `yes · last accepted ${fmt.ago(r.authAt)}` : "none (it cannot connect)");
    card.append(kv);
    if (me.role === "admin") card.append(h("div", { class: "toolbar" }, h("button", { class: "btn small", onclick: () => receiverDialog(r) }, "Edit…"),
      !r.sim && me.brokerUrl ? h("button", { class: "btn small", onclick: () => loginDialog(r) }, "Broker login…") : null));
    return card;
  }

  async function pageReceivers() {
    const el = clear($("#view-receivers"));
    el.append(h("h2", {}, "Receivers"), h("p", { class: "lede" }, "Each site's timing receiver. Positions come from the receiver's own GPS unless an admin pins them. The crystal figure is the measured error of the receiver's clock against GPS seconds; it is corrected for every packet."));
    if (me.role === "admin" && me.brokerUrl && !state.sim)
      el.append(h("div", { class: "toolbar" }, h("button", { class: "btn primary", onclick: addReceiverDialog }, "Add receiver…"),
        h("span", { class: "muted" }, "A receiver needs a login from here before it can publish.")));
    let rxs = [];
    try { rxs = await api("/api/receivers?" + simQ()); } catch (e) { toast(e.message, true); }
    const grid = h("div", { class: "cards" });
    for (const r of rxs) {
      const card = receiverCard(r);
      const more = h("details", { class: "hist-more" }, h("summary", {}, "Clock and temperature history"));
      more.addEventListener("toggle", () => { if (more.open && more.children.length === 1) more.append(historyPanel(r.id)); });
      card.append(more);
      grid.append(card);
    }
    if (!rxs.length) grid.append(h("div", { class: "empty" }, h("b", {}, "No receivers yet."), h("br"), me.brokerUrl && !state.sim ? "An admin adds each receiver here and gives its login to the receiver's owner." : "A receiver appears here the first time it publishes to the broker."));
    el.append(grid);
  }

  // events page with live insertions
  let eventsTbody = null, eventsMin = 2;
  async function pageEvents() {
    const el = clear($("#view-events"));
    el.append(h("h2", {}, "Timing"), h("p", { class: "lede" }, "Transmissions as they are grouped across receivers. The bars show when each receiver heard the packet, relative to the first. 1 µs is 300 m of path."));
    const sel = h("select", { onchange: () => { eventsMin = +sel.value; load(); } },
      [1, 2, 3].map((v) => h("option", { value: v, selected: v === eventsMin }, v === 1 ? "All transmissions" : `Heard by ${v}+ receivers`)));
    el.append(h("div", { class: "toolbar" }, sel, h("span", { class: "muted" }, "Live: new rows appear at the top.")));
    const tbl = h("table", { class: "t" }, h("thead", {}, h("tr", {}, ["Time", "Node", "Type", "Rx", "Arrivals", "Spread", "Fix"].map((t) => h("th", {}, t)))));
    eventsTbody = h("tbody");
    tbl.append(eventsTbody);
    el.append(tbl);
    async function load() {
      clear(eventsTbody);
      try {
        const evs = await api(`/api/events?min=${eventsMin}&limit=200&${simQ()}`);
        for (const e of evs) eventsTbody.append(eventRow(e));
      } catch (e) { toast(e.message, true); }
    }
    load();
  }
  function eventRow(e) {
    const arr = e.arrivals || [];
    const spread = arr.length > 1 ? Math.max(...arr.map((a) => a.relNs)) : null;
    const lad = miniLadder(arr); lad.style.width = "160px"; lad.style.height = "16px";
    return h("tr", { class: "click", onclick: () => e.nRx >= 2 && openEvent(e.id, e.node) },
      h("td", { class: "mono muted" }, fmt.time(e.tNs)),
      h("td", {}, e.name || nodeLabel(e.node) || h("span", { class: "faint" }, "—")),
      h("td", { class: "mono faint" }, e.type),
      h("td", { class: "mono" }, e.nRx),
      h("td", {}, lad),
      h("td", { class: "mono" }, spread != null ? fmt.us(spread) : ""),
      h("td", { class: "mono faint" }, e.fixLat == null ? "" : e.nRx === 3 ? "exact (3 rx)" : `rms ${fmt.us(e.fixRmsNs)}`));
  }
  function prependEventRow(ev) {
    if (!eventsTbody || ev.nRx < eventsMin) return;
    eventsTbody.prepend(eventRow(ev));
    while (eventsTbody.children.length > 300) eventsTbody.lastChild.remove();
  }

  async function pageCalibrate() {
    const el = clear($("#view-calibrate"));
    el.append(h("h2", {}, "Calibrate"),
      h("p", { class: "lede" }, "Every receiver adds its own small fixed delay (radio, firmware, antenna lead). Nodes whose positions are known — references — reveal those delays: the arrival-time differences they should produce can be worked out exactly, and the median of what was measured instead is each receiver's offset. This runs by itself; until a receiver is calibrated, the heat around the nodes it hears is drawn wider to match."));
    const [nodes, rxList, cal] = await Promise.all([
      api("/api/nodes?" + simQ()).catch(() => []),
      api("/api/receivers?" + simQ()).catch(() => []),
      me.role === "admin" ? api("/api/calibration?" + simQ()).catch((e) => ({ error: e.message })) : null,
    ]);
    const rxMap = Object.fromEntries(rxList.map((r) => [r.id, r]));
    const rxName = (id) => (rxMap[id] && rxMap[id].name) || id;

    // Automatic calibration status
    if (cal && !cal.error) {
      const last = cal.last;
      const box = h("div", { class: "note" + (cal.auto ? "" : " warn") });
      box.append(h("strong", {}, cal.auto ? `Automatic calibration is on` : "Automatic calibration is paused"),
        cal.auto ? ` — every ${cal.everyMin} min, from the references below only.` : " — offsets change only when you apply them.");
      if (last) {
        box.append(h("br"), `Last run ${fmt.ago(last.at)}: `,
          last.note ? last.note : last.changes.length ? `adjusted ${last.changes.map((c) => `${rxName(c.rx)} (${fmt.us(c.fromNs)} → ${fmt.us(c.toNs)})`).join(", ")}.` : "no change needed.");
        for (const hd of last.held || []) box.append(h("br"), h("span", { class: "muted" }, `${rxName(hd.rx)} left alone: ${hd.why}.`));
      } else box.append(h("br"), h("span", { class: "muted" }, "Not run yet since the server started (first run about a minute after start)."));
      const act = async (body, msg) => {
        try { await api("/api/calibration/auto?" + simQ(), { method: "POST", body }); toast(msg); route(); } catch (e) { toast(e.message, true); }
      };
      el.append(box, h("div", { class: "toolbar" },
        h("button", { class: "btn primary", onclick: () => act({ run: true }, "Calibration run — estimates will update over the next minute or two") }, "Run now"),
        cal.auto ? h("button", { class: "btn", onclick: () => act({ on: false }, "Automatic calibration paused") }, "Pause automatic")
                 : h("button", { class: "btn", onclick: () => act({ on: true }, "Automatic calibration on") }, "Resume automatic")));
    }

    // Receivers' calibration state
    const rxs = rxList;
    if (rxs.length) {
      el.append(h("h3", {}, "Receivers"));
      el.append(h("table", { class: "t" }, h("thead", {}, h("tr", {}, ["Receiver", "Offset", "Calibrated", "From", "Spread"].map((t) => h("th", {}, t)))),
        h("tbody", {}, rxs.map((r) => h("tr", {},
          h("td", {}, r.name || r.id),
          h("td", { class: "mono" }, fmt.us(r.offsetNs)),
          h("td", { class: r.calAt ? "" : "warn" }, r.calAt ? fmt.ago(r.calAt) : "not yet — wider uncertainty"),
          h("td", { class: "muted" }, r.calSrc === "auto" ? `auto, ${fmt.n(r.calN)} arrivals` : r.calSrc === "manual" ? "set by hand" : "—"),
          h("td", { class: "mono" }, r.calSrc === "auto" ? fmt.us(r.calMadNs) : "—"))))));
    }

    // References (trusted)
    const refs = nodes.filter((n) => n.reference);
    el.append(h("h3", {}, `References (${refs.length})`));
    if (!refs.length) el.append(h("div", { class: "note" }, "No references yet. Calibration only trusts nodes an admin has marked. Pick one from the suggestions below, or open any node whose location you know and choose ‘Mark as reference…’."));
    else el.append(h("table", { class: "t" }, h("tbody", {}, refs.map((n) => h("tr", { class: "click", onclick: () => openNode(n.key) },
      h("td", {}, n.name || nodeLabel(n.key)), h("td", { class: "mono muted" }, fmt.ll(n.refLat, n.refLon)), h("td", { class: "mono" }, `${fmt.n(n.multi)} shared tx`))))));

    // Suggestions: nodes that advertise a position (not trusted until marked)
    const cands = nodes.filter((n) => !n.reference && n.advLat != null && n.advLon != null && (n.advLat !== 0 || n.advLon !== 0))
      .sort((a, b) => (b.multi || 0) - (a.multi || 0)).slice(0, 20);
    el.append(h("h3", {}, `Suggested references (${cands.length})`),
      h("p", { class: "muted" }, "These nodes broadcast their own GPS position. That is only their claim — a wrong or deliberately false one would skew every receiver — so none is used until you check it and mark it. Best picks: repeaters you know, heard by several receivers."));
    if (!cands.length) el.append(h("div", { class: "empty" }, "No node has advertised a position yet."));
    else el.append(h("table", { class: "t" }, h("thead", {}, h("tr", {}, ["Node", "Role", "Advertised position", "Heard by 2+ rx", ""].map((t) => h("th", {}, t)))),
      h("tbody", {}, cands.map((n) => h("tr", {},
        h("td", { class: "click", onclick: () => openNode(n.key) }, n.name || nodeLabel(n.key)),
        h("td", { class: "muted" }, n.role || "—"),
        h("td", { class: "mono muted" }, fmt.ll(n.advLat, n.advLon)),
        h("td", { class: "mono" }, `${fmt.n(n.multi)} tx`),
        h("td", {}, me.role === "admin" ? h("button", { class: "btn small", onclick: () => referenceDialog(n) }, "Make reference…") : null))))));

    if (me.role !== "admin") return;
    // Manual: see the full proposal and apply it outright
    const out = h("div");
    el.append(h("h3", {}, "Work it out by hand"),
      h("p", { class: "muted" }, "Shows what the references say right now for every receiver, ignoring the automatic limits, and lets you apply it in one go."),
      h("div", { class: "toolbar" }, h("button", { class: "btn", onclick: run }, "Work out offsets")), out);
    async function run() {
      clear(out).append(h("div", { class: "muted" }, "Working…"));
      let res;
      try { res = (await api("/api/calibration?" + simQ())).result; } catch (e) { clear(out).append(h("div", { class: "note warn" }, e.message)); return; }
      clear(out);
      if (res.note) { out.append(h("div", { class: "note" }, res.note)); return; }
      out.append(h("p", { class: "muted" }, `${res.events} reference transmissions heard by 2+ receivers, from ${res.refs} reference node(s).`));
      const tbl = h("table", { class: "t" }, h("thead", {}, h("tr", {}, ["Receiver", "Current", "Proposed", "Change", "Spread after (median)", "Samples"].map((t) => h("th", {}, t)))));
      const tb = h("tbody");
      for (const r of res.receivers) {
        const ch = r.offsetNs - r.currentNs;
        tb.append(h("tr", {}, h("td", {}, rxName(r.rx)), h("td", { class: "mono" }, fmt.us(r.currentNs)), h("td", { class: "mono" }, fmt.us(r.offsetNs)),
          h("td", { class: "mono " + (Math.abs(ch) > 1000 ? "warn" : "muted") }, (ch >= 0 ? "+" : "") + fmt.us(ch)),
          h("td", { class: "mono " + (r.madNs > 3000 ? "bad" : "") }, fmt.us(r.madNs)), h("td", { class: "mono" }, fmt.n(r.n))));
      }
      tbl.append(tb);
      out.append(tbl, h("div", { class: "toolbar" }, h("button", { class: "btn primary", onclick: async () => {
        const offsets = Object.fromEntries(res.receivers.map((r) => [r.rx, r.offsetNs]));
        try { await api("/api/calibration/apply", { method: "POST", body: { offsets } }); toast("Offsets applied — every estimate will be recomputed"); route(); }
        catch (e) { toast(e.message, true); }
      } }, "Apply these offsets")));
    }
  }

  async function pageAdmin() {
    const el = clear($("#view-admin"));
    if (me.role !== "admin") { el.append(h("div", { class: "empty" }, "Admins only.")); return; }
    el.append(h("h2", {}, "Admin"));
    const grid = h("div", { class: "grid2" });
    el.append(grid);
    const left = h("div"), right = h("div");
    grid.append(left, right);

    // system
    const sys = await api("/api/system").catch(() => null);
    if (sys) {
      left.append(h("h3", {}, "System"));
      const mq = sys.mqtt;
      left.append(h("div", { class: "card" },
        h("div", { class: "meters" },
          meter("MQTT", mq.connected ? "connected" : "offline", mq.connected ? "ok" : "bad"),
          meter("lines in", fmt.n(sys.ingest.lines)),
          meter("rejected", fmt.n(sys.ingest.rejected), sys.ingest.rejected ? "warn" : ""),
          meter("events saved", fmt.n(sys.ingest.events)),
          meter("late joins", fmt.n(sys.ingest.late)),
          meter("database", fmt.n(sys.dbBytes / 1048576, 1) + " MB")),
        h("dl", { class: "kv" },
          h("dt", {}, "Version"), h("dd", {}, sys.version),
          h("dt", {}, "Uptime"), h("dd", {}, `${(sys.uptime / 3600).toFixed(1)} h`),
          h("dt", {}, "Last MQTT message"), h("dd", {}, mq.lastMsg ? fmt.ago(mq.lastMsg) : "never"),
          mq.lastErr ? [h("dt", {}, "Last MQTT error"), h("dd", {}, mq.lastErr)] : null,
          sys.ingest.lastReject ? [h("dt", {}, "Last rejection"), h("dd", {}, sys.ingest.lastReject)] : null,
          h("dt", {}, "Live viewers"), h("dd", {}, sys.streams))));
    }

    // simulator
    const sim = await api("/api/sim").catch(() => ({}));
    left.append(h("h3", {}, "Simulator"));
    const simCard = h("div", { class: "card" },
      h("p", { class: "muted" }, "Eleven receivers on summits and high spots (Strait of Georgia, Lower Mainland and central Vancouver Island) and 32 invented nodes, run through the same ingest, grouping, calibration and solver as real data. Receivers get random hidden delays (±3 µs), 1.5 µs timing noise, and 7% of stamps land 25–35 µs late, like the field data. Sim data never mixes with live data; switch with the Live / Simulation toggle."),
      h("div", { class: "toolbar" },
        sim.running ? h("button", { class: "btn", onclick: () => simAct("stop") }, "Stop") : h("button", { class: "btn primary", onclick: () => simAct("start") }, "Start"),
        h("button", { class: "btn", onclick: () => confirmDialog("Restart the simulation from scratch?", "All simulated data is deleted and new nodes are invented in new places, then it starts again, so you can watch the picture build. Live data is not touched.", () => simAct("restart")) }, "Restart fresh"),
        h("button", { class: "btn danger", disabled: !sim.hasData, onclick: () => confirmDialog("Delete all simulated data?", "Receivers, nodes and events made by the simulator are removed. Live data is not touched.", () => simAct("purge")) }, "Delete sim data"),
        h("span", { class: "muted" }, sim.running ? `running since ${fmt.dt(sim.since)}, ${fmt.n(sim.sent)} transmissions` : "stopped")));
    left.append(simCard);
    async function simAct(a) { if (await simAction(a)) pageAdmin(); }

    // settings
    const set = await api("/api/settings").catch(() => null);
    if (set) {
      left.append(h("h3", {}, "Solver & retention"));
      const form = h("form", { class: "card", onsubmit: async (e) => {
        e.preventDefault();
        const body = {};
        for (const d of set.defs) body[d.key] = form.elements[d.key].value;
        try { await api("/api/settings", { method: "POST", body }); toast("Saved — estimates will be recomputed"); } catch (err) { toast(err.message, true); }
      } });
      for (const d of set.defs) {
        const input = d.choices
          ? h("select", { name: d.key }, d.choices.map((c) => h("option", { value: c, selected: set.values[d.key] === c }, c)))
          : h("input", { type: "text", name: d.key, value: set.values[d.key], inputmode: "decimal" });
        form.append(h("div", { class: "field" }, h("div", {}, h("div", { class: "lab" }, d.label), h("div", { class: "help" }, d.help)), input));
      }
      form.append(h("div", { class: "toolbar" }, h("button", { class: "btn primary", type: "submit" }, "Save")));
      left.append(form);
    }

    // users
    right.append(h("h3", {}, "People"));
    const users = await api("/api/users").catch(() => []);
    const ut = h("table", { class: "t" }, h("thead", {}, h("tr", {}, ["User", "Role", "2FA", "Last sign-in", ""].map((t) => h("th", {}, t)))));
    const utb = h("tbody");
    for (const u of users) {
      const acts = h("select", { onchange: async () => {
        const a = acts.value; acts.value = "";
        if (!a) return;
        const run = async () => {
          try {
            const r = await api(`/api/users/${u.id}/${a}`, { method: "POST", body: {} });
            if (r.password) secretDialog(`New one-time password for ${u.username}`, r.password, "They must change it, and set up their authenticator again if it was reset.");
            else toast("Done");
            pageAdmin();
          } catch (e) { toast(e.message, true); }
        };
        if (["delete", "reset-totp", "reset-password", "disable"].includes(a)) confirmDialog(`${a.replace("-", " ")} ${u.username}?`, "", run); else run();
      } }, h("option", { value: "" }, "Actions…"),
        ["reset-password", "reset-totp", "signout", u.lockedUntil > Date.now() / 1000 ? "unlock" : null, u.disabled ? "enable" : "disable", u.role === "admin" ? "demote" : "promote", "delete"]
          .filter(Boolean).map((a) => h("option", { value: a }, a.replace("-", " "))));
      utb.append(h("tr", {},
        h("td", {}, u.username, u.disabled ? h("span", { class: "pill red" }, " disabled") : null, u.lockedUntil > Date.now() / 1000 ? h("span", { class: "pill amber" }, " locked") : null),
        h("td", {}, u.role), h("td", {}, u.totpOn ? h("span", { class: "ok" }, "on") : h("span", { class: "warn" }, "pending")),
        h("td", { class: "muted" }, fmt.ago(u.lastLogin)), h("td", { class: "r" }, u.username === me.user ? h("span", { class: "faint" }, "you") : acts)));
    }
    ut.append(utb);
    const nu = h("input", { type: "text", placeholder: "new username", maxlength: 32 });
    const nr = h("select", {}, h("option", { value: "viewer" }, "viewer"), h("option", { value: "admin" }, "admin"));
    right.append(h("div", { class: "card" }, ut, h("div", { class: "toolbar" }, nu, nr, h("button", { class: "btn", onclick: async () => {
      try {
        const r = await api("/api/users", { method: "POST", body: { username: nu.value.trim(), role: nr.value } });
        secretDialog(`One-time password for ${nu.value.trim()}`, r.password, "Give it to them privately. They sign in, set up an authenticator app, and must choose a new password.");
        pageAdmin();
      } catch (e) { toast(e.message, true); }
    } }, "Add person")),
    h("p", { class: "muted" }, "Viewers can see everything but change nothing. Everyone must use an authenticator app.")));

    // sessions + audit
    const sess = await api("/api/sessions").catch(() => []);
    right.append(h("h3", {}, "Signed-in sessions"), h("div", { class: "card" }, h("table", { class: "t" }, h("tbody", {}, sess.map((x) =>
      h("tr", {}, h("td", {}, x.user, x.stage !== "full" ? h("span", { class: "pill amber" }, " mid-login") : null), h("td", { class: "mono muted" }, x.ip), h("td", { class: "muted" }, fmt.ago(x.lastSeen)),
        h("td", { class: "faint", title: x.ua }, (x.ua || "").replace(/^Mozilla\/5\.0 /, "").slice(0, 40))))))));
    const audit = await api("/api/audit").catch(() => []);
    right.append(h("h3", {}, "Audit log"), h("div", { class: "card" }, h("table", { class: "t" }, h("tbody", {}, audit.slice(0, 120).map((a) =>
      h("tr", {}, h("td", { class: "mono muted" }, fmt.dt(a.t)), h("td", {}, a.user || h("span", { class: "faint" }, "—")),
        h("td", { class: a.action.includes("fail") || a.action.includes("limited") ? "warn" : "" }, a.action), h("td", { class: "mono faint" }, a.ip), h("td", { class: "faint" }, a.detail.slice(0, 80))))))));
  }

  // ---------------------------------------------------------------- dialogs
  function openModal(content, locked) {
    const m = $("#modal");
    clear($("#modal-body")).append(content);
    m.hidden = false;
    if (locked) m.dataset.locked = "1"; else delete m.dataset.locked;
    m.onclick = (e) => { if (e.target === m && !locked) closeModal(); };
    const f = $("input, select, button", $("#modal-body"));
    if (f) f.focus();
  }
  function closeModal() { $("#modal").hidden = true; delete $("#modal").dataset.locked; }

  function confirmDialog(title, text, fn) {
    openModal(h("div", {}, h("h3", {}, title), text ? h("p", { class: "muted" }, text) : null,
      h("div", { class: "row" }, h("button", { class: "btn", onclick: closeModal }, "Cancel"), h("button", { class: "btn primary", onclick: () => { closeModal(); fn(); } }, "Yes"))));
  }

  function secretDialog(title, secret, text) {
    openModal(h("div", {}, h("h3", {}, title), h("div", { class: "secret" }, secret), h("p", { class: "muted" }, text, " It will not be shown again."),
      h("div", { class: "row" }, h("button", { class: "btn primary", onclick: closeModal }, "Done"))));
  }

  function passwordDialog(forced) {
    let done = null;
    const finished = new Promise((res) => { done = res; });
    const cur = h("input", { type: "password", autocomplete: "current-password" });
    const nw = h("input", { type: "password", autocomplete: "new-password", minlength: 12 });
    const nw2 = h("input", { type: "password", autocomplete: "new-password" });
    const msg = h("p", { class: "bad" });
    const form = h("form", { onsubmit: async (e) => {
      e.preventDefault();
      msg.textContent = "";
      if (nw.value !== nw2.value) { msg.textContent = "The new passwords differ."; return; }
      try {
        await api("/api/account/password", { method: "POST", body: { current: cur.value, new: nw.value } });
        me.mustChange = false;
        closeModal();
        toast("Password changed. Other sessions were signed out.");
        if (done) done();
      } catch (err) { msg.textContent = err.message; }
    } }, h("h3", {}, forced ? "Choose your own password" : "Change password"),
      forced ? h("p", { class: "muted" }, "You signed in with a one-time password. Pick a new one (12+ characters) to continue.") : null,
      h("label", {}, forced ? "One-time password" : "Current password", cur), h("label", {}, "New password", nw), h("label", {}, "New password again", nw2), msg,
      h("div", { class: "row" }, forced ? null : h("button", { class: "btn", type: "button", onclick: closeModal }, "Cancel"), h("button", { class: "btn primary", type: "submit" }, "Save")));
    openModal(form, forced);
    return finished;
  }

  function receiverDialog(r) {
    const name = h("input", { type: "text", value: r.name, maxlength: 48 });
    const en = h("input", { type: "checkbox", checked: r.enabled });
    const pin = h("input", { type: "checkbox", checked: r.posFixed });
    const lat = h("input", { type: "text", value: r.lat ?? "", inputmode: "decimal" });
    const lon = h("input", { type: "text", value: r.lon ?? "", inputmode: "decimal" });
    const off = h("input", { type: "text", value: r.offsetNs, inputmode: "decimal" });
    const form = h("form", { onsubmit: async (e) => {
      e.preventDefault();
      const body = { name: name.value, enabled: en.checked, posFixed: pin.checked };
      // Only an offset the admin actually changed counts as set by hand: saving the form
      // for another reason (turning the receiver on) must not freeze it at its old value.
      if (+off.value !== r.offsetNs) body.offsetNs = +off.value;
      if (pin.checked) { body.lat = +lat.value; body.lon = +lon.value; }
      try { await api("/api/receivers/" + encodeURIComponent(r.id), { method: "PATCH", body }); closeModal(); toast("Saved — estimates will be recomputed"); route(); }
      catch (err) { toast(err.message, true); }
    } }, h("h3", {}, "Receiver " + r.id),
      h("label", {}, "Name", name),
      h("label", {}, h("span", {}, en, " Count this receiver's timing toward locations")),
      r.sim ? null : h("p", { class: "muted" }, "New receivers start off. Turn this on once it shows a steady GPS lock, a sensible crystal figure and shared packets. Its earlier data then counts too."),
      h("label", {}, h("span", {}, pin, " Pin the position (ignore its GPS)")),
      h("label", {}, "Latitude", lat), h("label", {}, "Longitude", lon),
      h("label", {}, "Offset (ns, subtracted from its times)", off),
      h("div", { class: "row" }, r.sim ? null : h("button", { class: "btn danger", type: "button", onclick: () => removeDialog(r) }, "Remove…"),
        h("button", { class: "btn", type: "button", onclick: closeModal }, "Cancel"), h("button", { class: "btn primary", type: "submit" }, "Save")));
    openModal(form);
  }

  function removeDialog(r) {
    const keep = h("input", { type: "radio", name: "rm-data", checked: true });
    const purge = h("input", { type: "radio", name: "rm-data" });
    const go = h("button", { class: "btn danger", type: "submit" }, "Remove");
    const sync = () => { go.textContent = purge.checked ? "Remove and delete its data" : "Remove"; };
    keep.addEventListener("change", sync); purge.addEventListener("change", sync);
    const form = h("form", { onsubmit: async (e) => {
      e.preventDefault();
      go.disabled = true;
      try {
        const res = await api(`/api/receivers/${encodeURIComponent(r.id)}${purge.checked ? "?data=delete" : ""}`, { method: "DELETE" });
        closeModal();
        const m = res.removal || {};
        toast(res.purged ? `Removed ${r.id} and its data: ${fmt.n(m.arrivals)} timed packets deleted, estimates will be recomputed` : `Removed ${r.id}; its data is kept`);
        route();
      } catch (err) { go.disabled = false; toast(err.message, true); }
    } }, h("h3", {}, "Remove receiver " + r.id),
      h("p", {}, "It disappears from the list and the map, and its broker login is revoked, so it stops publishing within a minute."),
      h("label", { class: "choice" }, h("span", {}, keep, " Keep its data"), h("span", { class: "muted" }, "What it timed stays and still counts toward locations. Adding a receiver with the same id later brings it back.")),
      h("label", { class: "choice" }, h("span", {}, purge, " Delete all its data too"), h("span", { class: "muted" }, "Deletes every packet time and status it recorded. Transmissions only it heard go; the rest lose its time, and the locations are worked out again without it. This cannot be undone.")),
      h("div", { class: "row" }, h("button", { class: "btn", type: "button", onclick: closeModal }, "Cancel"), go));
    openModal(form);
  }

  // ---------- receiver broker logins ----------
  function addReceiverDialog() {
    const id = h("input", { type: "text", maxlength: 32, placeholder: "e.g. rx-F7B7C8 (blank: make one up)", autocomplete: "off" });
    const name = h("input", { type: "text", maxlength: 48, placeholder: "e.g. Back deck" });
    const form = h("form", { onsubmit: async (e) => {
      e.preventDefault();
      try {
        const c = await api("/api/receivers", { method: "POST", body: { id: id.value.trim(), name: name.value.trim() } });
        credentialsDialog(c, true);
      } catch (err) { toast(err.message, true); }
    } }, h("h3", {}, "Add a receiver"),
      h("p", { class: "muted" }, "Use the board's own id if you know it (type show over USB), so nothing on the board needs changing. Otherwise the setup steps include setting the board's id."),
      h("p", { class: "muted" }, "It starts switched off: its data is stored and its health shown, but it isn't used for locations until you turn it on in Edit…."),
      h("label", {}, "Receiver id", id), h("label", {}, "Name", name),
      h("div", { class: "row" }, h("button", { class: "btn", type: "button", onclick: closeModal }, "Cancel"), h("button", { class: "btn primary", type: "submit" }, "Add and make a login")));
    openModal(form);
  }

  function loginDialog(r) {
    const issue = async () => {
      try { credentialsDialog(await api(`/api/receivers/${encodeURIComponent(r.id)}/login`, { method: "POST", body: {} }), false); }
      catch (err) { toast(err.message, true); }
    };
    const revoke = async () => {
      try { await api(`/api/receivers/${encodeURIComponent(r.id)}/login`, { method: "DELETE" }); closeModal(); toast("Login revoked: it stops publishing within a minute"); route(); }
      catch (err) { toast(err.message, true); }
    };
    openModal(h("div", {}, h("h3", {}, "Broker login: " + r.id),
      h("p", {}, r.login ? `This receiver has a login, issued ${fmt.ago(r.loginAt)}, last accepted ${fmt.ago(r.authAt)}.` : "This receiver has no login, so it cannot publish."),
      h("p", { class: "muted" }, "A new password replaces the old one at once: the receiver stops publishing until it has the new one. Revoking stops it within a minute."),
      h("div", { class: "row" }, h("button", { class: "btn", onclick: closeModal }, "Cancel"),
        r.login ? h("button", { class: "btn danger", onclick: revoke }, "Revoke") : null,
        h("button", { class: "btn primary", onclick: issue }, r.login ? "New password" : "Make a login"))));
  }

  // ---------- setup email for a receiver's owner ----------
  // Plain text, written for someone setting up their first receiver from scratch. Never contains
  // the password: that goes to them separately.
  const REPO = "https://github.com/jjkroell/tdoa";
  const README = REPO + "/blob/main/firmware/README.md";
  const BOARDS = {
    l1: { name: "Seeed Wio Tracker L1 (any model)", file: "l1.uf2" },
    v4: { name: "Heltec WiFi LoRa 32 V4 with the Heltec L76K GNSS module", file: "v4-full.bin" },
    v3: { name: "Heltec WiFi LoRa 32 V3 with a GPS module", file: "v3-full.bin" },
    xiao: { name: "Seeed XIAO ESP32-S3 + Wio-SX1262 kit with a GPS module", file: "xiao-s3-full.bin" },
    g2: { name: "B&Q Station G2 with a Grove GPS module", file: "station-g2-full.bin" },
  };

  function setupEmail(board, c) {
    const site = location.origin, b = BOARDS[board], L = [];
    const step = (n, title, ...lines) => L.push(`${n}. ${title}`, ...lines, "");
    L.push("Hi,", "",
      "Thanks for hosting a receiver for the MeshCore TDOA project. It listens to MeshCore radio traffic and records exactly when each packet arrives, using GPS time. Several receivers together can work out where a node without GPS is. It only listens: it never transmits on LoRa.", "",
      "YOUR RECEIVER",
      `  Board: ${b.name}`,
      `  Receiver id: ${c.id}`,
      "  Password: I'll send it to you separately. Keep it private: it is what lets your receiver send data in.", "");
    if (board === "l1") {
      L.push("WHAT YOU NEED",
        "- The Wio Tracker L1 with its LoRa antenna and GPS antenna",
        "- A soldering iron and a short piece of thin wire (step 2)",
        "- A small Linux computer that stays on, with internet. A Raspberry Pi Zero 2 W running Raspberry Pi OS is plenty.",
        "- A USB cable that carries data (some cables only charge)", "");
      step(1, "Accept the GitHub invite",
        "You'll get an email from GitHub inviting you to the jjkroell/tdoa repository. Accept it: the setup program and the full instructions are there.");
      step(2, "Add the timing wire",
        "The L1's GPS gives a timing pulse once a second, but on the board it only reaches a test pad. Solder a short thin wire from test pad TP14 to the P0.29 pin of the 8-pin header J6.",
        `Details: ${README}#l1-the-one-wire-mod`);
      step(3, "Flash the receiver firmware",
        "Attach both antennas first. Never power it without the LoRa antenna.",
        `Download the newest tdoa-receiver-...-${b.file} from ${site}/#${board} (that page shows this board only)`,
        "Plug the L1 into a computer and double-tap its reset button: a USB drive appears. Copy the .uf2 file onto it. The board restarts by itself.");
      step(4, "Set up the small computer",
        "Plug the L1 into it. On a Pi Zero 2 W use the micro-USB port marked USB, not PWR. Make sure the L1's power switch is on.",
        "Then type these in a terminal on that computer, one line at a time:", "",
        "  sudo apt update && sudo apt install -y git gh python3-venv",
        "  gh auth login",
        "  gh repo clone jjkroell/tdoa ~/tdoa",
        "  cd ~/tdoa",
        `  firmware/tools/install-forwarder.sh --id ${c.id} --broker ${c.brokerUrl}`, "",
        "For gh auth login, choose GitHub.com, then HTTPS, then \"Login with a web browser\". It shows a code to enter at github.com/login/device, from any phone or computer.",
        "When the installer asks for the broker password, paste the password I sent you. Nothing appears while you paste or type: that is normal. Press Enter.",
        "It sets up the receiver as a service that starts at every boot and finishes with \"broker: connected\". If it says \"login refused\", the password didn't match: tell me and I'll send a new one.");
    } else {
      const hw = {
        v4: ["Plug the L76K GNSS module into the V4's GNSS connector with its cable. No soldering needed."],
        v3: ["The V3 has no GPS connector, so wire a GPS module that runs on 3.3 V and has a PPS (timing pulse) pin, such as an L76K or ATGM336H board:",
          "  GPS TX  -> GPIO47", "  GPS RX  -> GPIO48 (optional)", "  GPS VCC -> Ve or 3V3, GND -> GND", "  GPS PPS -> GPIO33",
          `Details: ${README}#heltec-v3-adding-the-gps`],
        xiao: ["Wire a GPS module that runs on 3.3 V and has a PPS (timing pulse) pin:",
          "  GPS PPS -> D0", "  GPS TX  -> D7", "  GPS RX  -> D6 (optional)", "  GPS VCC -> 3V3, GND -> GND",
          `Details: ${README}#xiao-esp32-s3-adding-the-gps`],
        g2: ["Plug the GPS module into the Grove socket, and add one wire from its PPS (timing pulse) pin to GPIO16: the socket has no timing line.",
          `Details: ${README}#station-g2-adding-the-gps`],
      }[board];
      L.push("WHAT YOU NEED",
        `- The ${b.name}, its LoRa antenna, and the GPS antenna if the module has a separate one`,
        "- A computer with Chrome or Edge, and a USB cable that carries data (some cables only charge)",
        "- A 2.4 GHz Wi-Fi network where the receiver will live (5 GHz-only networks won't work)",
        "- A phone, for the setup page", "");
      step(1, "Accept the GitHub invite",
        "You'll get an email from GitHub inviting you to the jjkroell/tdoa repository. Accept it: the full instructions are there if you need more detail.");
      step(2, "Connect the GPS", ...hw);
      step(3, "Flash the receiver firmware",
        "Attach the antennas first. Never power it without the LoRa antenna.",
        `Download the newest tdoa-receiver-...-${b.file} from ${site}/#${board} (that page shows this board only)`,
        "Plug the board into the computer by USB, open https://espressif.github.io/esptool-js/ in Chrome or Edge and click Connect (pick the board's port). Set Flash Address to 0x0, choose the file, and click Program.",
        "When it says \"Hard resetting via RTS pin\", press the board's RST button once: it does not always restart by itself after flashing. The board has no screen or light while it runs, so the Wi-Fi network in the next step is the sign it started.",
        "If it won't connect, hold the BOOT button while plugging it in." + (board === "v3" ? " On Windows the V3 may need the CP210x USB driver from Silicon Labs." : ""));
      step(4, "Join it to Wi-Fi from your phone",
        `Power it up. Within a minute an open Wi-Fi network named TDOA-rx-... appears. Join it from your phone. Some phones open the setup page by themselves; if yours doesn't, open the phone's browser and go to http://192.168.4.1 . If the network doesn't appear, press RST once. Fill in:`,
        "  Wi-Fi network and password: your 2.4 GHz network",
        `  Receiver id: ${c.id}   (replace whatever is in the box)`,
        `  Broker address: leave it as filled in (${c.brokerUrl})`,
        "  Broker password: the password I sent you",
        "Press Save. It restarts and joins your Wi-Fi, and the hotspot goes away. It closes after 10 minutes anyway; to open it again, hold BOOT for 3 seconds while the receiver is running.");
    }
    step(5, "Put it where it can see the sky",
      "Outdoors, or in a plastic box (not metal), with the GPS antenna's ceramic side facing up and a clear view of the sky. It usually finds GPS time within a few minutes.",
      "Let me know when it's running and I'll check it's arriving at my end.");
    L.push("Thanks!");
    return { subject: `Setting up your TDOA receiver (${c.id})`, body: L.join("\n") };
  }

  function credentialsDialog(c, created) {
    const pre = (text) => h("pre", { class: "creds" }, text);
    const copy = (text, label) => h("button", { class: "btn small", type: "button", onclick: async () => {
      try { await navigator.clipboard.writeText(typeof text === "function" ? text() : text); toast(label + " copied"); } catch (_) { toast("Copy failed: select the text instead", true); }
    } }, "Copy " + label.toLowerCase());
    const wifi = `set id ${c.id}\nset mqtt.uri ${c.brokerUrl}\nset mqtt.user ${c.id}\nset mqtt.pass ${c.password}\nset mqtt.prefix ${c.prefix}\nreboot`;
    const fwd = `firmware/tools/install-forwarder.sh --id ${c.id} --broker ${c.brokerUrl}`;
    const board = h("select", {}, ...Object.entries(BOARDS).map(([k, b]) => h("option", { value: k }, b.name)));
    const subject = h("input", { type: "text", readonly: true });
    const body = h("textarea", { class: "email-preview", readonly: true, rows: 14 });
    const mail = h("a", { class: "btn small", href: "#" }, "Open in mail app");
    const render = () => {
      const e = setupEmail(board.value, c);
      subject.value = e.subject; body.value = e.body;
      mail.href = `mailto:?subject=${encodeURIComponent(e.subject)}&body=${encodeURIComponent(e.body)}`;
    };
    board.onchange = render; render();
    openModal(h("div", { class: "wide" }, h("h3", {}, (created ? "Receiver added: " : "New login: ") + c.id),
      h("p", { class: "warn-text" }, h("b", {}, "The password is shown only now."), " Copy it before closing. Send it to the owner separately from the setup email (a text message, say). If it is lost, make a new one."),
      h("dl", { class: "kv" }, h("dt", {}, "Broker"), h("dd", {}, c.brokerUrl), h("dt", {}, "Username"), h("dd", {}, c.id),
        h("dt", {}, "Password"), h("dd", { class: "secret" }, c.password)),
      h("div", { class: "toolbar" }, copy(c.password, "Password")),
      h("h4", {}, "Setup email for the owner"),
      h("p", { class: "muted" }, "Step-by-step instructions for someone starting from scratch: flashing, wiring, Wi-Fi or the small computer, and placement. It never includes the password. Invite them to the GitHub repository first; the email tells them to accept the invite."),
      h("label", {}, "Board", board),
      h("label", {}, "Subject", subject),
      body,
      h("div", { class: "toolbar" }, copy(() => body.value, "Email"), copy(() => subject.value, "Subject"), mail),
      h("details", { class: "self-setup" }, h("summary", {}, "Setting it up yourself"),
        h("p", { class: "muted" }, "L1, on the computer it is plugged into, from a clone of the repository:"), pre(fwd), h("div", { class: "toolbar" }, copy(fwd, "Command")),
        h("p", { class: "muted" }, "Wi-Fi boards: the setup hotspot as in the email, or over USB (115200 baud) after set wifi.ssid … and set wifi.pass …:"), pre(wifi), h("div", { class: "toolbar" }, copy(wifi, "Commands"))),
      h("div", { class: "row" }, h("button", { class: "btn primary", onclick: () => { closeModal(); route(); } }, "Done, I have copied it"))), true);
  }

  function referenceDialog(n) {
    const lat = h("input", { type: "text", value: n.advLat ?? n.estLat?.toFixed(6) ?? "", inputmode: "decimal" });
    const lon = h("input", { type: "text", value: n.advLon ?? n.estLon?.toFixed(6) ?? "", inputmode: "decimal" });
    const note = h("input", { type: "text", maxlength: 200, placeholder: "how the position is known" });
    const form = h("form", { onsubmit: async (e) => {
      e.preventDefault();
      try {
        await api(`/api/nodes/${encodeURIComponent(n.key)}/reference`, { method: "POST", body: { on: true, lat: +lat.value, lon: +lon.value, note: note.value } });
        closeModal(); toast("Reference set. Calibration will use it once several receivers have heard it."); openNode(n.key);
      } catch (err) { toast(err.message, true); }
    } }, h("h3", {}, "Use as a reference"),
      h("p", { class: "muted" }, "Only for a node whose position you are sure of to within a few metres — a repeater you installed, or one at a surveyed site. A wrong reference skews every receiver's calibration."),
      n.advLat != null ? h("p", { class: "muted" }, "Prefilled from the position it advertises.") : null,
      h("label", {}, "Latitude", lat), h("label", {}, "Longitude", lon), h("label", {}, "Note", note),
      h("div", { class: "row" }, h("button", { class: "btn", type: "button", onclick: closeModal }, "Cancel"), h("button", { class: "btn primary", type: "submit" }, "Set reference")));
    openModal(form);
  }

  document.addEventListener("DOMContentLoaded", boot);
})();
