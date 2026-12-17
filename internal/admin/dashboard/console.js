"use strict";
const $ = (id) => document.getElementById(id);
const state = {
  token: localStorage.getItem("kaptanto_token") || "",
  page: "overview",
  status: null,
  metrics: null,
  tape: null,
  actions: [],
  dlq: [],
  dlqSelected: null,
  replayJobs: [],
  doctor: null,
  verify: null,
  history: [],
  lastEventsTotal: null,
  lastEventsAt: null,
  lastUpdated: null,
  stream: { abort: null, events: [], selected: null, active: false },
  initialized: false,
};
const pageMeta = {
  overview: [
    "Overview",
    "A live view of your database change pipeline, its sources, outputs, and operational health.",
  ],
  events: [
    "Live events",
    "Tail the universal change tap and inspect individual ChangeEvents without touching the primary sink.",
  ],
  tape: [
    "Tape & rewind",
    "Inspect the durable event tape and reconstruct rows at a point in time.",
  ],
  replay: [
    "Replay",
    "Re-deliver historical changes into the primary sink or configured actions.",
  ],
  audit: [
    "Audit & verify",
    "Verify the tamper-evident hash chain and signed checkpoints.",
  ],
  actions: [
    "Action rules",
    "Inspect configured automations, their matching rules, and pending debounce windows.",
  ],
  dlq: [
    "Dead letters",
    "Inspect, replay, or remove events that exhausted delivery retries.",
  ],
  doctor: [
    "Doctor",
    "Check database and pipeline readiness with actionable fixes.",
  ],
};

function esc(v) {
  return String(v ?? "").replace(
    /[&<>"']/g,
    (c) =>
      ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[
        c
      ],
  );
}
function fmt(n) {
  n = Number(n || 0);
  if (!isFinite(n)) return "—";
  if (Math.abs(n) >= 1e9) return (n / 1e9).toFixed(1) + "B";
  if (Math.abs(n) >= 1e6) return (n / 1e6).toFixed(1) + "M";
  if (Math.abs(n) >= 1e3) return (n / 1e3).toFixed(1) + "k";
  return Math.round(n).toLocaleString();
}
function fmtDate(s) {
  if (!s) return "—";
  const d = new Date(s);
  if (Number.isNaN(d.getTime())) return esc(s);
  return d.toLocaleString([], {
    month: "short",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  });
}
function relTime(s) {
  if (!s) return "—";
  const t = new Date(s).getTime();
  if (Number.isNaN(t)) return "—";
  const d = Math.max(0, Date.now() - t);
  if (d < 1000) return "just now";
  if (d < 60000) return Math.floor(d / 1000) + "s ago";
  if (d < 3600000) return Math.floor(d / 60000) + "m ago";
  return Math.floor(d / 3600000) + "h ago";
}
function short(s, n = 10) {
  s = String(s ?? "");
  return s.length > n ? s.slice(0, n) + "…" : s;
}
function badge(text, cls) {
  return (
    '<span class="badge ' + (cls || "neutral") + '">' + esc(text) + "</span>"
  );
}
function copyText(text) {
  navigator.clipboard
    ?.writeText(String(text))
    .then(() => toast("Copied to clipboard", "ok"))
    .catch(() => toast("Clipboard unavailable", "warn"));
}
function toast(message, kind = "ok", timeout = 3800) {
  const el = document.createElement("div");
  el.className = "toast " + kind;
  el.innerHTML =
    '<span class="dot ' +
    (kind === "ok" ? "ok" : kind === "err" ? "err" : "warn") +
    '"></span><div>' +
    esc(message) +
    "</div>";
  $("toasts").replaceChildren(el);
  setTimeout(() => {
    el.style.opacity = "0";
    el.style.transform = "translateY(4px)";
    setTimeout(() => el.remove(), 180);
  }, timeout);
}

/* ---------- auth / api ---------- */
function apiHeaders(extra) {
  const h = Object.assign({}, extra || {});
  if (state.token) h["Authorization"] = "Bearer " + state.token;
  return h;
}
async function api(path, opts = {}) {
  const headers = apiHeaders(opts.headers);
  if (opts.body !== undefined) headers["Content-Type"] = "application/json";
  const res = await fetch(path, {
    method: opts.method || "GET",
    headers,
    body: opts.body !== undefined ? JSON.stringify(opts.body) : undefined,
    signal: opts.signal || AbortSignal.timeout(30000),
  });
  if (res.status === 401) {
    showLogin("Your session expired or the token is invalid. Sign in again.");
    throw new Error("unauthorized");
  }
  if (!res.ok) {
    let msg = "HTTP " + res.status;
    const t = await res.text();
    try {
      msg = JSON.parse(t).error || msg;
    } catch {
      if (t) msg = t.trim().slice(0, 300);
    }
    throw new Error(msg);
  }
  return res;
}
async function apiJSON(path, opts) {
  const r = await api(path, opts);
  const t = await r.text();
  return t ? JSON.parse(t) : {};
}

function showLogin(msg) {
  clearInterval(pollTimer);
  clearInterval(ageTimer);
  stopStream();
  if (state.initialized) {
    localStorage.removeItem("kaptanto_token");
    sessionStorage.setItem("kaptanto_signed_out", msg);
    location.reload();
    return;
  }
  $("app").classList.add("hidden");
  $("loginScreen").classList.remove("hidden");
  $("loginEndpoint").textContent = location.origin;
  $("loginError").classList.toggle("hidden", !msg);
  $("loginError").textContent = msg || "";
  $("loginToken").value = "";
  $("loginToken").focus();
}
function showApp() {
  $("loginScreen").classList.add("hidden");
  $("app").classList.remove("hidden");
  $("sideEndpoint").textContent = location.origin;
  if (!state.initialized) {
    state.initialized = true;
    const initial = pageMeta[location.hash.slice(1)]
      ? location.hash.slice(1)
      : "overview";
    setPage(initial);
    startPolling();
  }
}
window.addEventListener("hashchange", () => {
  if (state.initialized) setPage(location.hash.slice(1) || "overview");
});
async function bootstrap() {
  const reason = sessionStorage.getItem("kaptanto_signed_out");
  if (reason !== null) {
    sessionStorage.removeItem("kaptanto_signed_out");
    showLogin(reason);
    return;
  }
  $("loginEndpoint").textContent = location.origin;
  try {
    const st = await apiJSON("/admin/v1/status");
    state.status = st;
    showApp();
  } catch (e) {
    if (String(e.message) === "unauthorized") showLogin("");
    else showLogin(e.message);
  }
}
$("loginForm").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const token = $("loginToken").value.trim();
  $("loginSubmit").disabled = true;
  $("loginSubmit").innerHTML = '<span class="spinner"></span> Signing in…';
  $("loginError").classList.add("hidden");
  state.token = token;
  try {
    const st = await apiJSON("/admin/v1/status");
    state.status = st;
    if (token) localStorage.setItem("kaptanto_token", token);
    else localStorage.removeItem("kaptanto_token");
    showApp();
    toast("Signed in to " + location.host, "ok");
  } catch (e) {
    state.token = "";
    localStorage.removeItem("kaptanto_token");
    $("loginError").textContent =
      String(e.message) === "unauthorized"
        ? "Invalid admin token. Check --auth-token / KAPTANTO_AUTH_TOKEN and try again."
        : "Could not reach the admin API: " + e.message;
    $("loginError").classList.remove("hidden");
  } finally {
    $("loginSubmit").disabled = false;
    $("loginSubmit").textContent = "Sign in";
  }
});
$("toggleToken").onclick = () => {
  const i = $("loginToken");
  i.type = i.type === "password" ? "text" : "password";
  $("toggleToken").textContent = i.type === "password" ? "Show" : "Hide";
};
$("logoutBtn").onclick = () => showLogin("");

/* ---------- navigation ---------- */
document
  .querySelectorAll(".nav-item")
  .forEach((btn) => (btn.onclick = () => setPage(btn.dataset.page)));
document
  .querySelectorAll("[data-go]")
  .forEach((btn) => (btn.onclick = () => setPage(btn.dataset.go)));
function setPage(page) {
  if (!Object.hasOwn(pageMeta, page)) page = "overview";
  if (location.hash !== "#" + page) history.replaceState(null, "", "#" + page);
  document.querySelector(".sidebar").classList.remove("open");
  closeInspector();
  if (page !== state.page) {
    $("toasts").replaceChildren();
    stopStream();
    window.scrollTo(0, 0);
  }
  state.page = page;
  document
    .querySelectorAll(".nav-item")
    .forEach((b) => b.classList.toggle("active", b.dataset.page === page));
  document
    .querySelectorAll(".page-section")
    .forEach((s) => s.classList.toggle("active", s.id === "page-" + page));
  $("pageTitle").textContent = pageMeta[page][0];
  $("pageSubtitle").textContent = pageMeta[page][1];
  if (page === "events") ensureStream();
  refreshPage(page);
}

/* ---------- metrics ---------- */
function parseMetrics(text) {
  const out = {
    eventsTotal: 0,
    capturedTotal: 0,
    dlqDepth: 0,
    dlqEvents: 0,
    actionPending: 0,
    actionEmitted: 0,
    mcpActive: 0,
    mcpCalls: 0,
    tables: {},
    capturedTables: {},
    lag: {},
    sourceLag: {},
    errors: {},
    actionsMatched: {},
    actionsSkipped: {},
    actionsEmitted: {},
  };
  for (const line of String(text || "").split("\n")) {
    const t = line.trim();
    if (!t || t.startsWith("#")) continue;
    const sp = t.lastIndexOf(" ");
    if (sp < 0) continue;
    const metric = t.slice(0, sp),
      val = parseFloat(t.slice(sp + 1));
    if (Number.isNaN(val)) continue;
    const bi = metric.indexOf("{");
    const name = bi < 0 ? metric : metric.slice(0, bi);
    const labels = {};
    if (bi >= 0) {
      const inner = metric.slice(bi + 1, metric.lastIndexOf("}"));
      const re = /([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"/g;
      let m;
      while ((m = re.exec(inner))) labels[m[1]] = m[2].replace(/\\"/g, '"');
    }
    switch (name) {
      case "kaptanto_events_delivered_total":
        out.eventsTotal += val;
        out.tables[labels.table || labels.consumer || "(unknown)"] =
          (out.tables[labels.table || labels.consumer || "(unknown)"] || 0) +
          val;
        break;
      case "kaptanto_events_captured_total":
        out.capturedTotal += val;
        out.capturedTables[labels.table || "(unknown)"] =
          (out.capturedTables[labels.table || "(unknown)"] || 0) + val;
        break;
      case "kaptanto_dlq_depth":
        out.dlqDepth = val;
        break;
      case "kaptanto_dlq_events_total":
        out.dlqEvents += val;
        break;
      case "kaptanto_action_pending":
        out.actionPending = val;
        break;
      case "kaptanto_action_window_emitted_total":
        out.actionEmitted += val;
        out.actionsEmitted[labels.consumer] =
          (out.actionsEmitted[labels.consumer] || 0) + val;
        break;
      case "kaptanto_action_events_matched_total":
        out.actionsMatched[labels.consumer] =
          (out.actionsMatched[labels.consumer] || 0) + val;
        break;
      case "kaptanto_action_events_skipped_total":
        out.actionsSkipped[labels.consumer] =
          (out.actionsSkipped[labels.consumer] || 0) + val;
        break;
      case "mcp_wait_active":
        out.mcpActive = val;
        break;
      case "mcp_wait_calls_total":
        out.mcpCalls += val;
        break;
      case "kaptanto_consumer_lag_events":
        out.lag[labels.consumer] = (out.lag[labels.consumer] || 0) + val;
        break;
      case "kaptanto_source_lag_bytes":
        out.sourceLag[labels.source] =
          (out.sourceLag[labels.source] || 0) + val;
        break;
      case "kaptanto_errors_total": {
        const k = (labels.consumer || "") + ":" + (labels.kind || "");
        out.errors[k] = (out.errors[k] || 0) + val;
        break;
      }
    }
  }
  out.available = !!text.trim();
  return out;
}
function sumMap(o) {
  return Object.values(o || {}).reduce((a, b) => a + Number(b || 0), 0);
}
function maxMap(o) {
  const v = Object.values(o || {}).map(Number);
  return v.length ? Math.max(...v) : 0;
}

/* ---------- polling ---------- */
let pollTimer = null,
  ageTimer = null,
  refreshing = false,
  pending = false;
function startPolling() {
  if (pollTimer) clearInterval(pollTimer);
  pollTimer = setInterval(async () => {
    if (document.hidden) return;
    await refreshPage(state.page, true);
  }, 3000);
  ageTimer = setInterval(updateLiveAge, 1000);
}
function updateLiveAge() {
  if (!state.lastUpdated) return;
  $("lastUpdated").textContent = relTime(state.lastUpdated);
  $("sideUptime").textContent = state.status
    ? "up " + formatUptime(state.status.uptime_seconds)
    : "—";
}
function formatUptime(sec) {
  sec = Number(sec || 0);
  if (sec < 60) return sec + "s";
  if (sec < 3600) return Math.floor(sec / 60) + "m";
  if (sec < 86400)
    return Math.floor(sec / 3600) + "h " + Math.floor((sec % 3600) / 60) + "m";
  return (
    Math.floor(sec / 86400) + "d " + Math.floor((sec % 86400) / 3600) + "h"
  );
}
async function refreshShell() {
  const [st, metricsText] = await Promise.all([
    apiJSON("/admin/v1/status"),
    api("/admin/v1/metrics")
      .then((r) => r.text())
      .catch(() => ""),
  ]);
  state.status = st;
  state.metrics = parseMetrics(metricsText);
  renderDlqNav(state.metrics);
}
async function refreshPage(page, quiet = false) {
  if (refreshing) {
    if (!quiet) pending = true;
    return;
  }
  refreshing = true;
  $("refreshBtn").disabled = true;
  try {
    await loadPage(page, quiet);
  } finally {
    refreshing = false;
    $("refreshBtn").disabled = false;
    if (pending) {
      pending = false;
      void refreshPage(state.page);
    }
  }
}
async function loadPage(page, quiet) {
  try {
    if (page !== "overview") await refreshShell();
    if (page !== state.page) return;
    if (page === "overview") await refreshOverview(quiet);
    else if (page === "events") {
      /* stream driven */
    } else if (page === "tape") await refreshTape(quiet);
    else if (page === "replay") await refreshReplay(quiet);
    else if (page === "audit") {
      /* manual */
    } else if (page === "dlq") await refreshDLQ(quiet);
    else if (page === "actions") await refreshActions(quiet);
    else if (page === "doctor") {
      /* manual */
    }
    if (page !== state.page) return;
    state.lastUpdated = Date.now();
    updateLiveAge();
    setConnection(true);
  } catch (e) {
    if (String(e.message) === "unauthorized") return;
    if (page !== state.page) return;
    setConnection(false, e.message);
    if (!quiet) toast("Refresh failed: " + e.message, "err");
  }
}
function setConnection(ok, msg) {
  $("sideStatusDot").className = "dot " + (ok ? "ok" : "err");
  $("sideStatusText").textContent = ok ? "Connected" : msg || "Disconnected";
  $("sideUptime").textContent = state.status
    ? "up " + formatUptime(state.status.uptime_seconds)
    : "—";
  $("livePill").innerHTML =
    '<span class="pulse" style="' +
    (ok ? "" : "background:var(--red)") +
    '"></span>' +
    (ok ? "Live" : "Offline") +
    ' · <span id="lastUpdated">' +
    esc(state.lastUpdated ? relTime(state.lastUpdated) : "never") +
    "</span>";
}

/* ---------- overview ---------- */
async function refreshOverview(quiet) {
  const [status, metricsText, tape, health] = await Promise.all([
    apiJSON("/admin/v1/status"),
    api("/admin/v1/metrics")
      .then((r) => r.text())
      .catch(() => ""),
    apiJSON("/admin/v1/tape").catch(() => null),
    api("/admin/v1/health")
      .then(() => true)
      .catch(() => false),
  ]);
  if (state.page !== "overview") return;
  state.status = status;
  state.tape = tape;
  const m = parseMetrics(metricsText);
  const now = Date.now();
  if (
    !m.available ||
    now - state.lastEventsAt > 9000 ||
    m.eventsTotal < state.lastEventsTotal
  ) {
    state.history = [];
    state.lastEventsAt = null;
  }
  if (m.available && state.lastEventsAt) {
    m.rate =
      (m.eventsTotal - state.lastEventsTotal) /
      Math.max(0.25, (now - state.lastEventsAt) / 1000);
    state.history.push({ t: now, rate: m.rate });
    state.history = state.history.filter((v) => now - v.t <= 60000).slice(-60);
  }
  state.lastEventsTotal = m.eventsTotal;
  state.lastEventsAt = m.available ? now : null;
  state.metrics = m;
  renderOverview(status, m, tape, health);
  renderDlqNav(m);
}
function metricValue(id, value, sub, cls) {
  const el = $(id);
  el.className = "metric" + (cls ? " " + cls : "");
  el.querySelector(".m-value").textContent = value;
  if (sub) el.querySelector(".m-sub").textContent = sub;
}
function renderOverview(status, m, tape, health) {
  const source = String(status.source_type || "database");
  const output = String(status.output || "—");
  const lagMax = maxMap(m.lag),
    errTotal = sumMap(m.errors),
    dlq = Math.max(m.dlqDepth || 0, 0);
  const unhealthy = !health;
  const problems = [];
  if (!m.available || !tape) problems.push("incomplete");
  if (!health) problems.push("health probe is failing");
  if (lagMax > 0) problems.push(fmt(lagMax) + " events of consumer lag");
  if (dlq > 0) problems.push(fmt(dlq) + " dead-lettered events");
  if (errTotal > 0) problems.push(fmt(errTotal) + " delivery errors");
  const banner = $("overviewBanner");
  banner.className =
    "status-banner" +
    (unhealthy || dlq > 0 ? " err" : problems.length ? " warn" : "");
  const icon = banner.querySelector(".status-icon");
  const title = banner.querySelector(".status-copy h2");
  const desc = banner.querySelector(".status-copy p");
  if (unhealthy) {
    icon.textContent = "!";
    title.textContent = "Kaptanto needs attention";
    desc.textContent =
      "The health endpoint reports a problem. Run the doctor and inspect the pipeline logs before relying on this instance.";
  } else if (dlq > 0) {
    icon.textContent = "!";
    title.textContent = "Delivery is blocked for some events";
    desc.textContent =
      fmt(dlq) + " parked. Resolve the delivery failure before replaying.";
  } else if (lagMax > 0) {
    icon.textContent = "•";
    title.textContent = "Consumers are catching up";
    desc.textContent =
      "The source is being captured, but one or more consumers are behind by up to " +
      fmt(lagMax) +
      " events. Check the consumers panel below.";
  } else {
    icon.textContent = "✓";
    title.textContent = "Capture is healthy";
    desc.textContent =
      "Kaptanto is tailing the " +
      source +
      " change stream and delivering in order to " +
      output +
      ". The durable tape holds " +
      fmt(tape?.events || 0) +
      " retained events for rewind and replay.";
  }
  if (!m.available || !tape) {
    banner.className = "status-banner warn";
    icon.textContent = "!";
    title.textContent = "Incomplete pipeline data";
    desc.textContent = [
      !m.available && "Metrics unavailable",
      !tape && "Tape unavailable",
      !health && "Health probe failed",
    ]
      .filter(Boolean)
      .join(" · ");
  }
  metricValue(
    "metricEvents",
    fmt(m.eventsTotal),
    "changes acknowledged by consumers",
  );
  $("metricEventsRate").textContent = (m.rate || 0).toFixed(1) + " /s";
  metricValue(
    "metricCaptured",
    fmt(m.capturedTotal),
    "durably written to the event tape",
  );
  metricValue(
    "metricLag",
    fmt(lagMax),
    "highest lag across consumers",
    lagMax > 0 ? "warn" : "ok",
  );
  metricValue(
    "metricDlq",
    fmt(dlq),
    "parked events awaiting replay",
    dlq > 0 ? "err" : "ok",
  );
  metricValue(
    "metricActions",
    fmt(m.actionPending),
    "durable debounce windows pending",
  );
  metricValue(
    "metricMcp",
    fmt(m.mcpActive),
    "agents waiting on wait_for_change",
  );
  metricValue(
    "metricErrors",
    fmt(errTotal),
    "delivery / sink errors",
    errTotal > 0 ? "warn" : "ok",
  );
  metricValue(
    "metricRetained",
    tape ? fmt(tape.events) : "—",
    "available for rewind + replay",
  );
  $("metricRetention").textContent = status.retention || "—";
  $("topologyHealth").textContent = unhealthy
    ? "degraded"
    : problems.length
      ? "attention"
      : "healthy";
  $("topologyHealth").className =
    "badge " + (unhealthy ? "err" : problems.length ? "warn" : "ok");
  if (!m.available)
    document
      .querySelectorAll(".metric:not(#metricRetained) .m-value")
      .forEach((el) => (el.textContent = "—"));
  $("throughputRate").textContent =
    m.rate == null ? "—" : m.rate.toFixed(1) + " /s";
  renderTopology(status, m, tape);
  renderTables(m, tape);
  renderConsumers(m);
  if (!m.available)
    for (const id of ["overviewConsumers", "overviewTables"])
      $(id).innerHTML = '<div class="empty">Metrics unavailable</div>';
  renderAlerts(m, tape, health);
  drawChart();
}
function renderTopology(status, m, tape) {
  const nodes = [
    [
      "Source",
      status.source_type,
      status.config?.all_tables
        ? "All tables"
        : (status.config?.tables?.length ?? "—") + " tables",
      "M4 6a8 3 0 1 0 16 0a8 3 0 1 0-16 0v12a8 3 0 0 0 16 0V6M4 12a8 3 0 0 0 16 0",
    ],
    [
      "Event log",
      "Durable tape",
      tape ? fmt(tape.events) + " retained" : "Unavailable",
      "M3 6h18v12H3zM7 10v4m3-4v4m4-4v4m3-4v4",
    ],
    [
      "Primary output",
      status.output,
      m.available ? fmt(m.eventsTotal) + " delivered" : "Unavailable",
      "M3 12h17m-7-7 7 7-7 7",
    ],
  ];
  $("topology").innerHTML = nodes
    .map(
      ([k, v, n, path]) =>
        '<div class="node"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6"><path d="' +
        path +
        '"/></svg><div><small>' +
        k +
        "</small><b>" +
        esc(v || "—") +
        "</b></div><code>" +
        esc(n) +
        "</code></div>",
    )
    .join("");
}
function normalizedTableMaps(m, tape) {
  const all = new Set([
    ...Object.keys(m.tables || {}),
    ...Object.keys(m.capturedTables || {}),
    ...Object.keys(tape?.tables || {}),
  ]);
  const bareToQualified = new Map();
  for (const name of all) {
    if (!name.includes(".")) continue;
    const bare = name.split(".").pop();
    if (!bareToQualified.has(bare)) bareToQualified.set(bare, name);
    else if (bareToQualified.get(bare) !== name)
      bareToQualified.set(bare, null);
  }
  const norm = (name) =>
    name.includes(".") ? name : bareToQualified.get(name) || name;
  const delivered = {},
    captured = {},
    tapeTables = {};
  for (const [k, v] of Object.entries(m.tables || {})) {
    const n = norm(k);
    delivered[n] = (delivered[n] || 0) + Number(v || 0);
  }
  for (const [k, v] of Object.entries(m.capturedTables || {})) {
    const n = norm(k);
    captured[n] = (captured[n] || 0) + Number(v || 0);
  }
  for (const [k, v] of Object.entries(tape?.tables || {})) {
    tapeTables[norm(k)] = v;
  }
  return { delivered, captured, tapeTables };
}
function renderTables(m, tape) {
  const maps = normalizedTableMaps(m, tape);
  const names = new Set([
    ...Object.keys(maps.delivered),
    ...Object.keys(maps.captured),
    ...Object.keys(maps.tapeTables),
  ]);
  const rows = [...names]
    .sort()
    .map((name) => {
      const cov = maps.tapeTables[name] || {};
      return (
        "<tr><td>" +
        esc(name) +
        '</td><td class="num">' +
        fmt(maps.captured[name] || 0) +
        '</td><td class="num">' +
        fmt(maps.delivered[name] || 0) +
        '</td><td class="num">' +
        fmt(cov.events || 0) +
        "</td><td>" +
        (cov.snapshot_complete
          ? badge("complete", "ok")
          : badge("partial", "warn")) +
        '</td><td class="small muted">' +
        esc(cov.latest ? relTime(cov.latest) : "—") +
        "</td></tr>"
      );
    })
    .join("");
  $("overviewTables").innerHTML =
    "<table><thead><tr><th>Table</th><th>Captured</th><th>Delivered</th><th>Tape</th><th>Snapshot</th><th>Latest</th></tr></thead><tbody>" +
    (rows ||
      '<tr><td colspan="6"><div class="empty">No table activity yet.</div></td></tr>') +
    "</tbody></table>";
}
function renderConsumers(m) {
  const names = new Set([...Object.keys(m.lag || {})]);
  const rows = [...names]
    .sort()
    .map((name) => {
      const lag = Number(m.lag?.[name] || 0);
      const stateBadge =
        lag === 0
          ? badge("caught up", "ok")
          : badge(fmt(lag) + " behind", "warn");
      return (
        "<tr><td>" +
        esc(name || "(unlabeled)") +
        '</td><td class="num">' +
        fmt(lag) +
        "</td><td>" +
        stateBadge +
        "</td></tr>"
      );
    })
    .join("");
  const sourceRows = Object.entries(m.sourceLag || {})
    .sort()
    .map(
      ([k, v]) =>
        "<tr><td>" +
        esc(k) +
        '</td><td class="num">' +
        fmt(v) +
        " B</td><td>" +
        badge("source lag", "info") +
        "</td></tr>",
    )
    .join("");
  $("overviewConsumers").innerHTML =
    "<table><thead><tr><th>Consumer</th><th>Lag</th><th>State</th></tr></thead><tbody>" +
    (rows + sourceRows ||
      '<tr><td colspan="3"><div class="empty">No consumer lag reported yet.</div></td></tr>') +
    "</tbody></table>";
}
function renderAlerts(m, tape, health) {
  const alerts = [];
  if (!m.available)
    alerts.push(["warn", "Metrics unavailable", "Check the metrics endpoint."]);
  if (!tape)
    alerts.push([
      "warn",
      "Tape unavailable",
      "Refresh coverage in Tape & rewind.",
    ]);
  if (state.verify && !state.verify.ok)
    alerts.push(["err", "Verification failed", "Review the audit report."]);
  if (!health)
    alerts.push([
      "err",
      "Health probe failing",
      "The /healthz endpoint is unhealthy. Run Doctor and check the pipeline logs.",
    ]);
  if (Number(m.dlqDepth) > 0)
    alerts.push([
      "err",
      fmt(m.dlqDepth) + " parked for retry",
      "Open Dead letters to inspect and replay them.",
    ]);
  const lagMax = maxMap(m.lag);
  if (lagMax > 0)
    alerts.push([
      "warn",
      "Consumer lag: " + fmt(lagMax) + " events",
      "A consumer is behind the tape head. Check its connectivity and throughput.",
    ]);
  const errTotal = sumMap(m.errors);
  if (errTotal > 0)
    alerts.push([
      "warn",
      fmt(errTotal) + " recorded errors",
      "Inspect the metrics or logs for the affected consumer.",
    ]);
  if (tape && Number(tape.events) === 0)
    alerts.push([
      "warn",
      "Tape is empty",
      "No retained events yet; changes will appear after the source produces activity.",
    ]);
  if (!state.verify)
    alerts.push([
      "info",
      "Audit not verified in this session",
      "Run verification to check the hash chain and signed checkpoints.",
    ]);
  $("overviewAlerts").innerHTML = alerts.length
    ? alerts
        .map(
          ([k, t, d]) =>
            '<div class="alert-item"><span class="dot ' +
            k +
            '"></span><div><strong>' +
            esc(t) +
            "</strong><small>" +
            esc(d) +
            "</small></div></div>",
        )
        .join("")
    : '<div class="alert-item"><span class="dot ok"></span><div><strong>Nothing needs attention</strong><small>All live indicators are clear. The tape, consumers, actions, and dead-letter queue are healthy.</small></div></div>';
}
function drawChart() {
  const c = $("throughputChart");
  if (!c) return;
  const dpr = window.devicePixelRatio || 1;
  const rect = c.getBoundingClientRect();
  if (rect.width < 10) return;
  c.width = Math.floor(rect.width * dpr);
  c.height = Math.floor(170 * dpr);
  const ctx = c.getContext("2d");
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  const w = rect.width,
    h = 170,
    pad = 8;
  ctx.clearRect(0, 0, w, h);
  ctx.strokeStyle = "rgba(255,255,255,.06)";
  ctx.lineWidth = 1;
  for (let i = 1; i < 4; i++) {
    const y = pad + ((h - pad * 2) * i) / 4;
    ctx.beginPath();
    ctx.moveTo(pad, y);
    ctx.lineTo(w - pad, y);
    ctx.stroke();
  }
  const data = state.history.slice(-60);
  $("chartWindow").textContent =
    data.length < 2
      ? "Sampling…"
      : "Last " + Math.round((data.at(-1).t - data[0].t) / 1000) + "s";
  if (data.length < 2) {
    ctx.fillStyle = "#aab3be";
    ctx.font = "11px " + getComputedStyle(document.body).fontFamily;
    ctx.fillText(
      state.metrics?.available
        ? "Collecting delivery samples…"
        : "Metrics unavailable",
      pad + 4,
      h / 2,
    );
    return;
  }
  const max = Math.max(1, ...data.map((d) => d.rate));
  const xs = (i) =>
    pad +
    (w - pad * 2) *
      (data.length <= 1
        ? 0
        : (data[i].t - data[0].t) / Math.max(1, data.at(-1).t - data[0].t));
  const ys = (v) => h - pad - (h - pad * 2) * (v / max);
  const grad = ctx.createLinearGradient(0, pad, 0, h - pad);
  grad.addColorStop(0, "rgba(0,229,153,.22)");
  grad.addColorStop(1, "rgba(0,229,153,0)");
  ctx.beginPath();
  ctx.moveTo(xs(0), h - pad);
  data.forEach((d, i) => ctx.lineTo(xs(i), ys(d.rate)));
  ctx.lineTo(xs(data.length - 1), h - pad);
  ctx.closePath();
  ctx.fillStyle = grad;
  ctx.fill();
  ctx.beginPath();
  data.forEach((d, i) => {
    i ? ctx.lineTo(xs(i), ys(d.rate)) : ctx.moveTo(xs(i), ys(d.rate));
  });
  ctx.strokeStyle = "#00e599";
  ctx.lineWidth = 1.7;
  ctx.stroke();
  ctx.fillStyle = "#00e599";
  const last = data[data.length - 1];
  ctx.beginPath();
  ctx.arc(xs(data.length - 1), ys(last.rate), 2.5, 0, Math.PI * 2);
  ctx.fill();
}

/* ---------- live stream ---------- */
function ensureStream() {
  if (!state.stream.active) startStream();
}
function streamStateLabel() {
  const el = $("streamState");
  if (state.stream.active) {
    el.className = "stream-state live";
    el.textContent = "live";
  } else {
    el.className = "stream-state stopped";
    el.textContent = "stopped";
  }
}
async function startStream() {
  if (state.stream.active) return;
  stopStream();
  const params = new URLSearchParams();
  params.set("consumer", $("streamConsumer").value.trim() || "dashboard");
  const tables = $("streamTables").value.trim();
  if (tables) params.set("tables", tables);
  const ops = $("streamOps").value.trim();
  if (ops) params.set("operations", ops);
  const ac = new AbortController();
  state.stream.abort = ac;
  state.stream.active = true;
  streamStateLabel();
  $("streamToggle").textContent = "Pause stream";
  try {
    const res = await fetch("/admin/v1/stream?" + params.toString(), {
      headers: apiHeaders(),
      signal: ac.signal,
    });
    if (res.status === 401) {
      showLogin("Your session expired.");
      return;
    }
    if (!res.ok) throw new Error("HTTP " + res.status);
    const reader = res.body.getReader();
    const dec = new TextDecoder();
    let buf = "";
    while (true) {
      const { value, done } = await reader.read();
      if (done || ac.signal.aborted) break;
      buf += dec.decode(value, { stream: true });
      let idx;
      while ((idx = buf.indexOf("\n\n")) >= 0) {
        const frame = buf.slice(0, idx);
        buf = buf.slice(idx + 2);
        const dataLines = frame
          .split("\n")
          .filter((l) => l.startsWith("data:"))
          .map((l) => l.slice(5).trimStart());
        if (!dataLines.length) continue;
        try {
          addEvent(JSON.parse(dataLines.join("\n")));
        } catch (_) {}
      }
    }
  } catch (e) {
    if (e.name !== "AbortError") {
      toast("Stream error: " + e.message, "err");
    }
  } finally {
    if (state.stream.abort === ac) {
      state.stream.active = false;
      state.stream.abort = null;
      streamStateLabel();
      $("streamToggle").textContent = "Start stream";
    }
  }
}
function stopStream() {
  if (state.stream.abort) {
    state.stream.abort.abort();
    state.stream.abort = null;
  }
  state.stream.active = false;
  streamStateLabel();
  $("streamToggle").textContent = "Start stream";
}
$("streamToggle").onclick = () =>
  state.stream.active ? stopStream() : startStream();
$("streamClear").onclick = () => {
  state.stream.events = [];
  state.stream.selected = null;
  $("changes").replaceChildren();
  closeInspector();
  renderEvents();
  $("eventJson").textContent =
    "Select an event from the stream to inspect its full ChangeEvent payload.";
};
function addEvent(ev) {
  state.stream.events.unshift(ev);
  if (state.stream.events.length > 200) {
    const removed = state.stream.events.pop();
    if (removed === state.stream.selected) {
      state.stream.selected = null;
      $("changes").replaceChildren();
      $("eventJson").textContent =
        "This event left the live buffer. Select another event.";
      closeInspector();
    }
  }
  if (!state.stream.frame)
    state.stream.frame = requestAnimationFrame(() => {
      state.stream.frame = null;
      renderEvents();
    });
}
function renderEvents() {
  const focused = document.activeElement?.record;

  const rows = state.stream.events
    .map((ev, i) => {
      const e = ev.event || ev;
      const key = JSON.stringify(e.key || {});
      const after = e.operation === "delete" ? e.before : e.after;
      const summary = after ? JSON.stringify(after) : "";
      return (
        '<tr class="rowlink ' +
        (state.stream.selected === ev ? "selected" : "") +
        '" tabindex="0" data-idx="' +
        i +
        '"><td class="small muted">' +
        esc(String(e.timestamp || "").slice(11, 23)) +
        "</td><td>" +
        esc((e.schema ? e.schema + "." : "") + (e.table || "")) +
        '</td><td><span class="op op-' +
        esc(e.operation || "") +
        '">' +
        esc(e.operation || "") +
        '</span></td><td class="mono small">' +
        esc(short(key, 38)) +
        '</td><td class="ev-summary">' +
        esc(summary) +
        "</td></tr>"
      );
    })
    .join("");
  $("eventsBody").innerHTML = rows;
  for (const row of $("eventsBody").rows) {
    row.record = state.stream.events[row.dataset.idx];
    if (row.record === focused) row.focus({ preventScroll: true });
  }
  $("eventsEmpty").style.display = state.stream.events.length
    ? "none"
    : "block";
  $("streamCount").textContent = fmt(state.stream.events.length) + " events";
  streamStateLabel();
}
$("eventsBody").addEventListener("click", (e) => {
  const tr = e.target.closest("tr[data-idx]");
  if (!tr) return;
  const ev = tr.record;
  state.stream.selected = ev;
  document
    .querySelectorAll("[data-idx]")
    .forEach((row) => row.classList.toggle("selected", row === tr));
  inspect("events", tr);
  diff(ev.event || ev);
  $("eventJson").textContent = JSON.stringify(ev.event || ev, null, 2);
});
$("copyEvent").onclick = () => copyText($("eventJson").textContent);

/* ---------- tape + rewind ---------- */
async function refreshTape(quiet) {
  const t = await apiJSON("/admin/v1/tape");
  if (state.page !== "tape") return;
  state.tape = t;
  $("tapeBadge").textContent = fmt(t.events) + " retained";
  $("tapeBadge").className = "badge " + (t.events ? "ok" : "warn");
  $("tapeSummary").innerHTML = [
    ["Retained events", fmt(t.events)],
    ["Earliest", t.earliest ? fmtDate(t.earliest) : "—"],
    ["Latest", t.latest ? fmtDate(t.latest) : "—"],
    ["Retention", t.retention || "—"],
    ["Hash chain", t.hash_chain ? "enabled" : "unavailable"],
    ["Partitions", fmt(t.partitions || 64)],
    ["Chain root", short(t.chain_root_hash || "—", 18)],
    ["Checkpoint file", t.checkpoint_file ? short(t.checkpoint_file, 28) : "—"],
  ]
    .map(
      ([k, v]) =>
        '<div class="item"><div class="k">' +
        esc(k) +
        '</div><div class="v" title="' +
        esc(v) +
        '">' +
        esc(v) +
        "</div></div>",
    )
    .join("");
  const names = Object.keys(t.tables || {}).sort();
  $("tableNames").replaceChildren(...names.map((n) => new Option(n, n)));
  timeline();
  const rows = names
    .map((name) => {
      const c = t.tables[name];
      return (
        "<tr><td>" +
        esc(name) +
        '</td><td class="num">' +
        fmt(c.events) +
        '</td><td class="num">' +
        fmt(c.snapshot_rows) +
        "</td><td>" +
        (c.snapshot_complete
          ? badge("complete", "ok")
          : badge("partial", "warn")) +
        '</td><td class="small muted">' +
        esc(c.earliest ? relTime(c.earliest) : "—") +
        '</td><td class="small muted">' +
        esc(c.latest ? relTime(c.latest) : "—") +
        "</td></tr>"
      );
    })
    .join("");
  $("tapeTables").innerHTML =
    "<table><thead><tr><th>Table</th><th>Events</th><th>Snapshot rows</th><th>Snapshot</th><th>Earliest</th><th>Latest</th></tr></thead><tbody>" +
    (rows ||
      '<tr><td colspan="6"><div class="empty">No table coverage yet.</div></td></tr>') +
    "</tbody></table>";
}
function rewindParams(format) {
  const q = new URLSearchParams();
  q.set("table", $("rewindTable").value.trim());
  q.set("at", $("rewindAt").value.trim());
  q.set("format", format);
  if ($("rewindKey").value.trim()) q.set("key", $("rewindKey").value.trim());
  if ($("rewindPartial").checked) q.set("allow_partial", "1");
  return q;
}
$("rewindPreview").onclick = () => runRewindPreview("jsonl");
$("rewindSQL").onclick = () => runRewindPreview("sql");
async function runRewindPreview(format) {
  const table = $("rewindTable").value.trim();
  if (!table) {
    toast("Enter a table to rewind", "warn");
    return;
  }
  $("rewindOut").textContent = "Loading preview…";
  try {
    const res = await api(
      "/admin/v1/rewind?" + rewindParams(format).toString(),
    );
    const text = await res.text();
    const meta =
      "tape coverage: " +
      (res.headers.get("X-Kaptanto-Tape-Earliest") || "?") +
      " → " +
      (res.headers.get("X-Kaptanto-Tape-Latest") || "?") +
      "\nsnapshot complete: " +
      (res.headers.get("X-Kaptanto-Table-Snapshot-Complete") || "?") +
      "\n\n";
    $("rewindOut").textContent = meta + (text || "(no rows)");
    toast("Rewind preview ready", "ok");
  } catch (e) {
    $("rewindOut").textContent = "Error: " + e.message;
    toast("Rewind preview failed: " + e.message, "err");
  }
}
$("rewindApply").onclick = () => {
  const table = $("rewindTable").value.trim(),
    at = $("rewindAt").value.trim(),
    dsn = $("rewindDSN").value.trim();
  if (!table || !at || !dsn) {
    toast("Table, time, and target DSN are required to apply", "warn");
    return;
  }
  if ($("rewindSync").checked && !$("rewindYes").checked) {
    toast(
      "Sync deletes requires the destructive confirmation checkbox",
      "warn",
    );
    return;
  }
  openModal({
    title: "Apply rewind to target database?",
    body:
      "<p>This will reconstruct <strong>" +
      esc(table) +
      "</strong> as of <strong>" +
      esc(at) +
      '</strong> and execute the changes on the target Postgres in one transaction.</p><p style="margin-top:8px">' +
      ($("rewindSync").checked
        ? '<span class="badge warn">sync deletes enabled</span> Live rows absent from the reconstructed state will be deleted.'
        : "Only reconstructed rows are upserted; live rows are not deleted.") +
      "</p>",
    confirm: "Apply changes",
    danger: true,
    onConfirm: async () => {
      const body = {
        table,
        at,
        key: $("rewindKey").value.trim(),
        allow_partial: $("rewindPartial").checked,
        sync_deletes: $("rewindSync").checked,
        yes: $("rewindYes").checked,
        target_dsn: dsn,
      };
      $("rewindOut").textContent = "Applying rewind…";
      const out = await apiJSON("/admin/v1/rewind/apply", {
        method: "POST",
        body,
      });
      $("rewindOut").textContent = JSON.stringify(out, null, 2);
      toast(
        "Rewind applied: " +
          out.summary.upserts +
          " upserts, " +
          out.summary.deletes +
          " deletes",
        "ok",
      );
      void refreshPage(state.page);
    },
  });
};
$("copyRewind").onclick = () => copyText($("rewindOut").textContent);
$("tapeRefresh").onclick = () => refreshPage(state.page);

/* ---------- replay ---------- */
$("replayTarget").onchange = () =>
  $("replayCustomWrap").classList.toggle(
    "hidden",
    $("replayTarget").value !== "custom",
  );
$("replaySubmit").onclick = async () => {
  const targetSel = $("replayTarget").value;
  let target =
    targetSel === "custom"
      ? "action:" + $("replayCustom").value.trim()
      : targetSel;
  if (targetSel === "custom" && !$("replayCustom").value.trim()) {
    toast("Enter the action name", "warn");
    return;
  }
  const split = (s) =>
    s
      .split(",")
      .map((x) => x.trim())
      .filter(Boolean);
  const req = {
    from: $("replayFrom").value.trim(),
    to: $("replayTo").value.trim(),
    tables: split($("replayTables").value),
    operations: split($("replayOps").value),
    target,
    dry_run: $("replayDry").checked,
    continue_on_error: $("replayContinue").checked,
  };
  const btn = $("replaySubmit");
  btn.disabled = true;
  btn.innerHTML = '<span class="spinner"></span> Starting…';
  try {
    const st = await apiJSON("/admin/v1/replay", { method: "POST", body: req });
    toast("Replay job queued: " + short(st.id, 8), "ok");
    await refreshPage(state.page);
  } catch (e) {
    toast("Replay failed to start: " + e.message, "err");
  } finally {
    btn.disabled = false;
    btn.textContent = "Start replay";
  }
};
async function refreshReplay(quiet) {
  const data = await apiJSON("/admin/v1/replays");
  if (state.page !== "replay") return;
  state.replayJobs = data.replays || [];
  $("replayJobCount").textContent = fmt(state.replayJobs.length);
  const rows = state.replayJobs
    .slice()
    .reverse()
    .map((j) => {
      const active = j.status === "queued" || j.status === "running";
      const cls =
        j.status === "succeeded"
          ? "ok"
          : j.status === "failed"
            ? "err"
            : active
              ? "warn"
              : "neutral";
      return (
        '<tr><td class="mono small">' +
        esc(short(j.id, 10)) +
        "</td><td>" +
        badge(j.status, cls) +
        "</td><td>" +
        esc(j.request.target || "primary") +
        '</td><td class="num">' +
        fmt(j.scanned) +
        '</td><td class="num">' +
        fmt(j.matched) +
        '</td><td class="num">' +
        fmt(j.delivered) +
        '</td><td class="num">' +
        fmt(j.errors) +
        '</td><td class="small muted">' +
        esc(j.error || "—") +
        "</td><td>" +
        (active
          ? '<button class="btn sm danger" data-cancel="' +
            esc(j.id) +
            '">Cancel</button>'
          : "") +
        "</td></tr>"
      );
    })
    .join("");
  $("replayJobs").innerHTML =
    "<table><thead><tr><th>Job</th><th>Status</th><th>Target</th><th>Scanned</th><th>Matched</th><th>Delivered</th><th>Errors</th><th>Error</th><th></th></tr></thead><tbody>" +
    (rows ||
      '<tr><td colspan="9"><div class="empty">No replay jobs yet. Start one above to re-deliver retained changes.</div></td></tr>') +
    "</tbody></table>";
}
$("replayJobs").addEventListener("click", async (e) => {
  const id = e.target.dataset?.cancel;
  if (!id) return;
  openModal({
    title: "Cancel replay?",
    body: esc(id),
    danger: true,
    confirm: "Cancel replay",
    onConfirm: async () => {
      await apiJSON("/admin/v1/replays/" + id + "/cancel", { method: "POST" });
      toast("Cancel requested", "warn");
      await refreshPage(state.page);
    },
  });
});
$("replayRefresh").onclick = () => refreshPage(state.page);

/* ---------- audit ---------- */
$("verifyRun").onclick = runVerify;
async function runVerify() {
  const btn = $("verifyRun");
  btn.disabled = true;
  btn.innerHTML = '<span class="spinner"></span> Verifying…';
  $("auditTitle").textContent = "Verification in progress…";
  $("auditBadge").textContent = "running";
  $("auditBadge").className = "badge warn";
  try {
    const v = await apiJSON("/admin/v1/verify");
    state.verify = v;
    $("auditBadge").textContent = v.ok ? "verified" : "failed";
    $("auditBadge").className = "badge " + (v.ok ? "ok" : "err");
    $("auditTitle").textContent = v.ok
      ? "Tape verified"
      : "Verification failed";
    $("auditDesc").textContent = v.ok
      ? v.checkpoints_checked
        ? "The chain and signed checkpoints match."
        : "The retained chain is intact. No signed checkpoints were checked."
      : "Verification found problems: " +
        (v.error || "check the report below.");
    $("auditMetrics").innerHTML = [
      ["Chain checked", v.chain ? fmt(v.chain.checked) : "—"],
      ["Mismatches", v.chain ? fmt(v.chain.mismatches?.length || 0) : "—"],
      ["Checkpoints", fmt(v.checkpoints_checked || 0)],
      ["Issues", fmt(v.issues?.length || 0)],
    ]
      .map(
        ([k, vv]) =>
          '<div class="item"><div class="k">' +
          esc(k) +
          '</div><div class="v">' +
          esc(vv) +
          "</div></div>",
      )
      .join("");
    const issues = [...(v.chain?.mismatches || []), ...(v.issues || [])];
    $("auditIssues").innerHTML = issues.length
      ? "<table><thead><tr><th>Partition</th><th>Seq</th><th>Kind</th><th>Detail</th></tr></thead><tbody>" +
        issues
          .map(
            (i) =>
              '<tr><td class="num">' +
              esc(i.partition ?? "—") +
              '</td><td class="num">' +
              esc(i.seq ?? "—") +
              "</td><td>" +
              badge(i.kind, "err") +
              '</td><td class="small">' +
              esc(i.detail || "—") +
              "</td></tr>",
          )
          .join("") +
        "</tbody></table>"
      : '<div class="empty"><strong>No issues</strong>The verified range is intact.</div>';
    $("auditRaw").textContent = JSON.stringify(v, null, 2);
    toast(
      v.ok ? "Verification passed" : "Verification failed",
      v.ok ? "ok" : "err",
    );
  } catch (e) {
    $("auditBadge").textContent = "error";
    $("auditBadge").className = "badge err";
    $("auditTitle").textContent = "Verification error";
    $("auditDesc").textContent = e.message;
    toast("Verify failed: " + e.message, "err");
  } finally {
    btn.disabled = false;
    btn.textContent = "Run verification";
  }
}
$("copyVerify").onclick = () => copyText($("auditRaw").textContent);
$("quickVerify").onclick = () => {
  setPage("audit");
  runVerify();
};

/* ---------- DLQ ---------- */
async function refreshDLQ(quiet) {
  const data = await apiJSON("/admin/v1/dlq?limit=200");
  if (state.page !== "dlq") return;
  state.dlq = data.entries || [];
  $("navDlqCount").textContent = state.dlq.length;
  $("navDlqCount").className = "nav-badge" + (state.dlq.length ? " warn" : "");
  $("dlqCount").textContent = fmt(state.dlq.length);
  $("dlqCount").className = "badge " + (state.dlq.length ? "warn" : "ok");
  renderFailures();
}
function renderFailures() {
  const term = $("searchDLQ").value.toLowerCase();
  const rows = state.dlq
    .filter((e) =>
      [e.id, e.consumer_id, e.table, e.reason].some((v) =>
        String(v).toLowerCase().includes(term),
      ),
    )
    .map(
      (e, i) =>
        '<tr class="rowlink ' +
        (state.dlqSelected === e.id ? "selected" : "") +
        '" tabindex="0" data-dlq="' +
        esc(e.id) +
        '"><td class="mono small">' +
        esc(short(e.id, 10)) +
        "</td><td>" +
        esc(e.consumer_id || "—") +
        "</td><td>" +
        esc(e.table || "—") +
        '</td><td class="num">' +
        esc(e.attempts ?? "—") +
        '</td><td class="small">' +
        esc(short(e.reason || "", 80)) +
        '</td><td class="small muted">' +
        esc(relTime(e.created_at)) +
        "</td></tr>",
    )
    .join("");
  const focused = document.activeElement?.dataset.dlq;
  $("dlqBody").innerHTML = rows;
  if (focused)
    Array.from($("dlqBody").rows)
      .find((row) => row.dataset.dlq === focused)
      ?.focus({ preventScroll: true });
  $("dlqEmpty").style.display = rows ? "none" : "block";
  $("dlqEmpty").textContent = term
    ? "No matching failures"
    : "No parked events";
  if (state.dlqSelected) {
    const e = state.dlq.find((x) => x.id === state.dlqSelected);
    if (e) renderDlqDetail(e);
    else state.dlqSelected = null;
  }
  if (!state.dlqSelected && state.page === "dlq") {
    $("dlqSelectedId").textContent = "none selected";
    $("dlqPayload").textContent = "Select a failure to inspect it.";
    closeInspector();
  }
}
function renderDlqNav(m) {
  const n = m.available ? m.dlqDepth : "—";
  $("navDlqCount").textContent = n;
  $("navDlqCount").className = "nav-badge" + (n > 0 ? " warn" : "");
}
function renderDlqDetail(e) {
  state.dlqSelected = e.id;
  $("dlqSelectedId").textContent = short(e.id, 16);
  $("dlqPayload").textContent = JSON.stringify(e, null, 2);
  document
    .querySelectorAll("[data-dlq]")
    .forEach((tr) => tr.classList.toggle("selected", tr.dataset.dlq === e.id));
}
$("dlqBody").addEventListener("click", (e) => {
  const tr = e.target.closest("[data-dlq]");
  if (!tr) return;
  const entry = state.dlq.find((x) => x.id === tr.dataset.dlq);
  if (entry) {
    renderDlqDetail(entry);
    inspect("dlq", tr);
  }
});
$("dlqTarget").onchange = () =>
  $("dlqCustomWrap").classList.toggle(
    "hidden",
    $("dlqTarget").value !== "custom",
  );
$("dlqReplay").onclick = async () => {
  const e = state.dlq.find((x) => x.id === state.dlqSelected);
  if (!e) {
    toast("Select a dead-lettered entry first", "warn");
    return;
  }
  let target = $("dlqTarget").value;
  if (target === "custom") {
    const name = $("dlqCustom").value.trim();
    if (!name) {
      toast("Enter the action name", "warn");
      return;
    }
    target = "action:" + name;
  }
  const btn = $("dlqReplay");
  btn.disabled = true;
  btn.innerHTML = '<span class="spinner"></span> Replaying…';
  try {
    await apiJSON("/admin/v1/dlq/" + e.id + "/replay", {
      method: "POST",
      body: { target },
    });
    toast("Dead letter replayed to " + target, "ok");
    state.dlqSelected = null;
    $("dlqPayload").textContent = "Select a dead-lettered event to inspect it.";
    $("dlqSelectedId").textContent = "none selected";
    await refreshPage(state.page);
  } catch (err) {
    toast("Replay failed: " + err.message, "err");
  } finally {
    btn.disabled = false;
    btn.textContent = "Replay selected";
  }
};
$("dlqDelete").onclick = () => {
  const e = state.dlq.find((x) => x.id === state.dlqSelected);
  if (!e) {
    toast("Select a dead-lettered entry first", "warn");
    return;
  }
  openModal({
    title: "Delete dead-lettered event?",
    body:
      "<p>This permanently removes <strong>" +
      esc(short(e.id, 14)) +
      "</strong> from the dead-letter queue. It will not be replayed.</p>",
    confirm: "Delete entry",
    danger: true,
    onConfirm: async () => {
      await apiJSON("/admin/v1/dlq/" + e.id, { method: "DELETE" });
      toast("Dead letter deleted", "ok");
      state.dlqSelected = null;
      await refreshPage(state.page);
    },
  });
};
$("dlqRefresh").onclick = () => refreshPage(state.page);

/* ---------- actions ---------- */
async function refreshActions(quiet) {
  const data = await apiJSON("/admin/v1/actions");
  if (state.page !== "actions") return;
  state.actions = data.actions || [];
  const m = state.metrics || {};
  $("actionsGrid").innerHTML = state.actions.length
    ? state.actions
        .map((a) => {
          const consumer = "action:" + a.type + ":" + a.name;
          const matched = m.actionsMatched?.[consumer] || 0,
            skipped = m.actionsSkipped?.[consumer] || 0,
            emitted = m.actionsEmitted?.[consumer] || 0;
          const win = a.debounce
            ? "debounce " +
              a.debounce +
              (a.max_wait ? " / max " + a.max_wait : "")
            : a.coalesce
              ? "coalesce " + a.coalesce
              : "immediate";
          const cond =
            [
              a.where ? "where " + a.where : "",
              a.changed?.length ? "changed " + a.changed.join(",") : "",
            ]
              .filter(Boolean)
              .join(" · ") || "all rows";
          return (
            '<div class="action-card"><div class="top"><div><div class="name">' +
            esc(a.name) +
            '</div><div class="type">' +
            esc(a.type) +
            "</div></div>" +
            badge(
              a.pending ? fmt(a.pending) + " pending" : "idle",
              a.pending ? "warn" : "ok",
            ) +
            '</div><div class="meta">' +
            badge(win, "info") +
            '<span class="badge neutral">' +
            esc((a.tables || []).join(", ") || "all tables") +
            '</span><span class="badge neutral">' +
            esc((a.operations || []).join(", ") || "all operations") +
            '</span></div><div class="desc">' +
            esc(cond) +
            '</div><div class="meta" style="margin-top:10px"><span class="badge neutral">matched ' +
            (m.available ? fmt(matched) : "—") +
            '</span><span class="badge neutral">skipped ' +
            (m.available ? fmt(skipped) : "—") +
            '</span><span class="badge neutral">emitted ' +
            (m.available ? fmt(emitted) : "—") +
            "</span></div></div>"
          );
        })
        .join("")
    : '<div class="empty"><strong>No action rules configured</strong>Add actions to the YAML config to send Slack messages, call webhooks, or enqueue workflows.</div>';
}
$("actionsRefresh").onclick = () => refreshPage(state.page);

/* ---------- doctor ---------- */
$("doctorRun").onclick = runDoctor;
$("quickDoctor").onclick = () => {
  setPage("doctor");
  runDoctor();
};
async function runDoctor() {
  const btn = $("doctorRun");
  btn.disabled = true;
  btn.innerHTML = '<span class="spinner"></span> Running…';
  $("doctorBadge").textContent = "running";
  $("doctorBadge").className = "badge warn";
  try {
    const d = await apiJSON("/admin/v1/doctor");
    state.doctor = d;
    $("doctorBadge").textContent = d.ok ? "ready" : "blocking issues";
    $("doctorBadge").className = "badge " + (d.ok ? "ok" : "err");
    $("doctorGrid").innerHTML = d.items?.length
      ? [...new Set(d.items.map((it) => it.status))]
          .sort()
          .map(
            (status) =>
              "<h3>" +
              esc(status.toUpperCase()) +
              "</h3>" +
              d.items
                .filter((it) => it.status === status)
                .map(
                  (it) =>
                    '<div class="doctor-item ' +
                    esc(it.status) +
                    '"><div class="status">' +
                    esc(it.status) +
                    '</div><div><div class="msg"><strong>' +
                    esc(it.name) +
                    "</strong> · " +
                    esc(it.message) +
                    "</div>" +
                    (it.fix_sql
                      ? '<div class="fix codeblock">' +
                        esc(it.fix_sql) +
                        "</div>"
                      : "") +
                    "</div></div>",
                )
                .join(""),
          )
          .join("")
      : '<div class="empty">No checks returned.</div>';
    toast(
      d.ok ? "Doctor: ready" : "Doctor found blocking issues",
      d.ok ? "ok" : "err",
    );
  } catch (e) {
    $("doctorBadge").textContent = "error";
    $("doctorBadge").className = "badge err";
    $("doctorGrid").innerHTML =
      '<div class="empty">' + esc(e.message) + "</div>";
    toast("Doctor failed: " + e.message, "err");
  } finally {
    btn.disabled = false;
    btn.textContent = "Run doctor";
  }
}

/* ---------- modal ---------- */
function openModal({
  title,
  body,
  confirm = "Confirm",
  danger = false,
  onConfirm,
}) {
  const root = $("modalRoot");
  root.innerHTML =
    '<div class="modal-backdrop"><div class="modal"><div class="modal-head"><h3>' +
    esc(title) +
    '</h3><button class="modal-close" aria-label="Close">×</button></div><div class="modal-body">' +
    body +
    '</div><div class="modal-actions"><button class="btn ghost" data-modal-cancel>Cancel</button><button class="btn ' +
    (danger ? "danger" : "primary") +
    '" data-modal-confirm>' +
    esc(confirm) +
    "</button></div></div></div>";
  root.showModal();
  root.querySelector("[data-modal-cancel]").focus();
  const close = () => {
    root.close();
    root.replaceChildren();
  };
  root.querySelector(".modal-close").onclick = close;
  root.querySelector("[data-modal-cancel]").onclick = close;
  root.querySelector(".modal-backdrop").addEventListener("click", (e) => {
    if (e.target.classList.contains("modal-backdrop")) close();
  });
  root.querySelector("[data-modal-confirm]").onclick = async () => {
    const b = root.querySelector("[data-modal-confirm]");
    b.disabled = true;
    try {
      await onConfirm();
      close();
    } catch (e) {
      toast(e.message, "err");
      b.disabled = false;
    }
  };
}

/* ---------- misc ---------- */
$("refreshBtn").onclick = () => refreshPage(state.page);
document
  .querySelectorAll("[data-refresh]")
  .forEach((b) => (b.onclick = () => refreshPage(b.dataset.refresh)));
window.addEventListener("resize", () => drawChart());

// Inspectors and keyboard controls
let returnFocus;
function inspect(page, row) {
  returnFocus = row;
  const panel = $("page-" + page).querySelector(".split>.panel:last-child");
  panel.classList.add("open");
  if (matchMedia("(max-width:1060px)").matches)
    panel.querySelector(".dismiss").focus();
}
function closeInspector() {
  document
    .querySelectorAll(".split .open")
    .forEach((el) => el.classList.remove("open"));
  if (returnFocus?.isConnected) returnFocus.focus({ preventScroll: true });
  returnFocus = null;
}
for (const head of document.querySelectorAll(
  ".split>.panel:last-child .panel-head",
)) {
  const btn = document.createElement("button");
  btn.className = "btn ghost dismiss";
  btn.textContent = "Close";
  btn.onclick = closeInspector;
  head.append(btn);
}
function diff(ev) {
  const before = ev.before || {},
    after = ev.after || {};
  const rows = [...new Set([...Object.keys(before), ...Object.keys(after)])]
    .map((k) => [k, JSON.stringify(before[k]), JSON.stringify(after[k])])
    .filter(([, a, b]) => a !== b);
  $("changes").innerHTML = rows.length
    ? "<table><thead><tr><th>Column</th><th>Before</th><th>After</th></tr></thead><tbody>" +
      rows
        .map(
          (values) =>
            "<tr>" +
            values.map((v) => "<td>" + esc(v ?? "—") + "</td>").join("") +
            "</tr>",
        )
        .join("") +
      "</tbody></table>"
    : "";
}
$("applyFilters").onclick = () => {
  stopStream();
  $("streamClear").click();
  startStream();
};
$("searchDLQ").oninput = renderFailures;
function timeline() {
  const coverage = state.tape?.tables?.[$("rewindTable").value] || state.tape;
  const range = $("cutoff"),
    start = Date.parse(coverage?.earliest),
    end = Date.parse(coverage?.latest);
  range.disabled = !(start <= end);
  if (range.disabled) {
    $("cutoffTime").textContent = "No coverage";
    return;
  }
  range.min = start;
  range.max = end;
  range.value = Date.parse($("rewindAt").value) || end;
  $("cutoffTime").textContent = fmtDate(start) + " → " + fmtDate(end);
}
$("cutoff").oninput = () => {
  const at = new Date(Number($("cutoff").value)).toISOString();
  $("cutoffTime").textContent = at;
  $("rewindAt").value = at;
};
$("rewindTable").oninput = timeline;
$("rewindAt").onchange = timeline;
for (const label of document.querySelectorAll(".field>label")) {
  const input = label.parentElement.querySelector("input,select");
  if (input) label.htmlFor = input.id;
}
const sidebar = document.querySelector(".sidebar"),
  palette = $("palette");
$("menu").onclick = () => {
  sidebar.classList.add("open");
  $("commands").focus();
};
document.addEventListener("pointerdown", (e) => {
  if (!sidebar.contains(e.target)) sidebar.classList.remove("open");
});
const commands = [
  ...Object.entries(pageMeta).map(([id, [title]]) => [
    title,
    () => setPage(id),
  ]),
  ["Refresh data", () => $("refreshBtn").click()],
  ["Run verification", () => $("quickVerify").click()],
  ["Run doctor", () => $("quickDoctor").click()],
];
function results() {
  $("results").replaceChildren();
  for (const [name, run] of commands) {
    if (!name.toLowerCase().includes($("find").value.toLowerCase())) continue;
    const b = document.createElement("button");
    b.textContent = name;
    b.onclick = () => {
      palette.close();
      sidebar.classList.remove("open");
      run();
    };
    $("results").append(b);
  }
  if (!$("results").children.length)
    $("results").textContent = "No matching commands";
  $("results").firstElementChild?.classList.add("active");
}
$("commands").onclick = () => {
  $("find").value = "";
  results();
  palette.showModal();
  $("find").focus();
};
$("find").oninput = results;
document.addEventListener("keydown", (e) => {
  if (!state.initialized || $("modalRoot").open) return;
  if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
    e.preventDefault();
    palette.open ? palette.close() : $("commands").click();
    return;
  }
  if (palette.open) {
    const list = [...$("results").children],
      i = list.findIndex((b) => b.classList.contains("active"));
    if (e.key === "Enter" && e.target === $("find")) {
      e.preventDefault();
      list[i]?.click();
    }
    if (list.length && ["ArrowUp", "ArrowDown"].includes(e.key)) {
      e.preventDefault();
      list[i]?.classList.remove("active");
      const next =
        list[(i + (e.key === "ArrowUp" ? -1 : 1) + list.length) % list.length];
      next.classList.add("active");
      next.scrollIntoView({ block: "nearest" });
      $("find").focus();
    }
    return;
  }
  if (e.key === "Escape") {
    closeInspector();
    sidebar.classList.remove("open");
  }
  if (e.key === "Enter" && e.target.matches("tr.rowlink")) e.target.click();
});
bootstrap();
