// gogol console. Everything it shows comes from the server's API and is
// put on the page as text (textContent, never markup), so nothing a task,
// an agent or a workflow wrote can run here.
"use strict";

const TOKEN_KEY = "gogol-token";
const LOG_CHUNK = 1 << 20; // the server's largest range
const LOG_KEEP = 4 << 20; // characters kept on the page while following
const JOURNAL_KEEP = 2000; // journal rows kept on the run page
const RUNS_EVERY = 5000;
const LOG_EVERY = 1000;
const STATUSES = ["running", "needs_human", "interrupted", "failed", "succeeded", "landed", "cancelled"];

let server = { state_dir: "", read_only: true };
let stopView = () => {};

// --- token ---------------------------------------------------------------

// The URL gogol serve prints carries the token in its fragment, which the
// browser never sends. Keep it for this tab and take it out of the address.
// "#token=T&page=P" opens page P (a fragment of this console) after.
function takeToken() {
  const m = location.hash.match(/^#token=([0-9a-f]{64})(?:&page=([A-Za-z0-9_.\/?=%-]*))?$/);
  if (m) {
    sessionStorage.setItem(TOKEN_KEY, m[1]);
    history.replaceState(null, "", location.pathname + "#" + (m[2] || "runs"));
  }
  return sessionStorage.getItem(TOKEN_KEY);
}

class APIError extends Error {
  constructor(status, code, message) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

async function api(path, opts = {}) {
  const token = sessionStorage.getItem(TOKEN_KEY);
  const resp = await fetch("/api/v1" + path, {
    ...opts,
    headers: { Authorization: "Bearer " + token },
    cache: "no-store",
    credentials: "omit",
  });
  if (!resp.ok) {
    let code = "http_" + resp.status;
    let message = resp.statusText;
    try {
      const e = await resp.json();
      code = e.error || code;
      message = e.message || message;
    } catch (_) { /* not JSON */ }
    throw new APIError(resp.status, code, message);
  }
  return resp;
}

// --- DOM helpers: text only ------------------------------------------------

function el(tag, attrs, ...children) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") n.className = v;
    else if (k === "href") n.setAttribute("href", v);
    else if (k.startsWith("on")) n.addEventListener(k.slice(2), v);
    else n.setAttribute(k, v);
  }
  for (const c of children.flat()) {
    if (c === undefined || c === null || c === false) continue;
    n.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return n;
}

function show(...nodes) {
  document.getElementById("main").replaceChildren(...nodes);
}

function notice(text, error) {
  return el("p", { class: error ? "notice error" : "notice" }, text);
}

function status(s) {
  return el("span", { class: "st st-" + String(s).replace(/[^a-z_]/g, "") }, String(s).replace("_", " "));
}

function when(t) {
  if (!t) return "";
  const d = new Date(t);
  return isNaN(d) ? String(t) : d.toLocaleString();
}

function setLive(state) {
  const n = document.getElementById("live");
  n.hidden = !state;
  n.className = "live " + (state === "live" ? "on" : "off");
  n.textContent = state === "live" ? "live" : state === "reconnecting" ? "reconnecting…" : "";
}

// --- commands ----------------------------------------------------------------

// shellQuote is in quote.js.
function command(...words) {
  return ["gogol", ...words, "--state-dir", server.state_dir].map(shellQuote).join(" ");
}

function cmdLine(text) {
  const code = el("code", {}, text);
  const copy = el("button", {
    type: "button",
    onclick: async () => {
      try {
        await navigator.clipboard.writeText(text);
        copy.textContent = "Copied";
      } catch (_) {
        copy.textContent = "Select and copy";
      }
      setTimeout(() => { copy.textContent = "Copy"; }, 1500);
    },
  }, "Copy");
  return el("div", { class: "cmd" }, code, copy);
}

// --- routes ------------------------------------------------------------------

function route() {
  // A new URL of a restarted server pasted into this tab changes only the
  // fragment: take its token.
  if (location.hash.startsWith("#token=")) takeToken();
  stopView();
  stopView = () => {};
  setLive(null);
  const r = parseRoute(location.hash); // in route.js
  switch (r.page) {
    case "report": return reportView(r.run);
    case "log": return logView(r.run, r.task, r.attempt, r.stream);
    case "run": return runView(r.run);
    case "runs": return runsView(r.status);
    case "groups": return groupsView();
    case "group": return groupView(r.group);
  }
  document.title = "gogol";
  show(notice("This is not a page of the console.", true), el("p", {}, el("a", { href: "#runs" }, "All runs")));
}

function runHref(id, ...rest) {
  return "#" + ["run", id, ...rest].map(encodeURIComponent).join("/");
}

// --- run list ----------------------------------------------------------------

function runsView(filter) {
  document.title = "Runs · gogol";
  const filters = el("nav", { class: "filters" },
    el("a", { href: "#runs", class: filter === "" ? "sel" : null }, "all"),
    STATUSES.map((s) => el("a", { href: "#runs?status=" + s, class: filter === s ? "sel" : null }, s.replace("_", " "))));
  const body = el("div", {}, el("p", { class: "muted" }, "Loading…"));
  show(el("h1", {}, "Runs"), filters, body);
  let timer;
  let stopped = false;
  const load = async () => {
    try {
      const list = await (await api("/runs" + (filter ? "?status=" + encodeURIComponent(filter) : ""))).json();
      if (stopped) return;
      body.replaceChildren(runsTable(list.runs, filter));
    } catch (e) {
      if (!stopped) body.replaceChildren(errorNotice(e));
    }
    if (!stopped) timer = setTimeout(load, RUNS_EVERY);
  };
  load();
  stopView = () => { stopped = true; clearTimeout(timer); };
}

function runsTable(runs, filter) {
  if (!runs.length) {
    return notice(filter ? "No run is " + filter.replace("_", " ") + "." : "No runs yet. Start one with: gogol run WORKFLOW.yaml");
  }
  return el("table", {},
    el("thead", {}, el("tr", {}, ["Run", "Workflow", "Status", "Waiting", "Started", "Finished"].map((t) => el("th", {}, t)))),
    el("tbody", {}, runs.map((r) => el("tr", {},
      el("td", { class: "mono" }, el("a", { href: runHref(r.run_id) }, r.run_id)),
      el("td", {}, r.workflow),
      el("td", {}, status(r.status),
        r.landed ? el("span", { class: "muted" }, " · landed (" + r.landed + ")") : null,
        r.replayed ? el("span", { class: "muted" }, " · replayed") : null,
        r.orchestrator_active === false && r.status === "running" ? el("span", { class: "muted" }, " · no orchestrator") : null),
      el("td", {}, r.waiting ? String(r.waiting) : ""),
      el("td", {}, when(r.started_at)),
      el("td", {}, when(r.finished_at))))));
}

function errorNotice(e) {
  if (e instanceof APIError && e.status === 401) {
    return notice("The server does not accept this tab's token. Open the URL gogol serve printed (it is also in serve.json in the state directory).", true);
  }
  if (e instanceof APIError) return notice(e.message + " (" + e.code + ")", true);
  return notice("The server cannot be reached: " + e.message + ". Is gogol serve still running?", true);
}

// --- one run -------------------------------------------------------------------

function runView(id) {
  document.title = id + " · gogol";
  const head = el("div", {}, el("h1", { class: "mono" }, id));
  const statusBox = el("div", {}, el("p", { class: "muted" }, "Loading…"));
  // While a decision is being written, the live status does not replace
  // it: the page keeps the state the decision is taken on, says that the
  // run changed, and gogol resume refuses it if the change matters.
  const outcomeBox = el("div", {});
  const changedBox = el("div", {});
  let latest = null; // the status shown
  let newest = null; // the last status the stream sent
  let editing = false;
  let gone = false;
  // The graph is the run's stored workflow: read once, coloured by the
  // states of the status shown.
  const graphBox = el("div", { class: "graph" }, el("p", { class: "muted" }, "Loading…"));
  let graph = null;
  const drawGraph = () => {
    if (graph && latest) graphBox.replaceChildren(graphSVG(graph, latest));
  };
  const render = () => {
    statusBox.replaceChildren(runStatus(latest, ctl));
    drawGraph();
  };
  api("/runs/" + encodeURIComponent(id) + "/graph")
    .then((r) => r.json())
    .then((g) => { graph = g; drawGraph(); })
    .catch((e) => graphBox.replaceChildren(errorNotice(e)));
  const leave = new AbortController(); // stops following an operation
  const ctl = {
    signal: leave.signal,
    begin: () => { editing = true; outcomeBox.replaceChildren(); },
    end: async (reload) => {
      editing = false;
      changedBox.replaceChildren();
      latest = newest;
      if (reload) {
        try { latest = await (await api("/runs/" + encodeURIComponent(id))).json(); } catch (_) { /* the stream brings it */ }
      }
      if (!gone && latest) render();
    },
    outcome: (node) => outcomeBox.replaceChildren(node),
  };
  const eventsBody = el("tbody", {});
  const dropped = el("p", { class: "muted", hidden: "" });
  let shown = 0;
  const events = el("div", { class: "events" },
    el("table", {}, el("thead", {}, el("tr", {}, ["#", "Time", "Event", "Task", "Detail"].map((t) => el("th", {}, t)))), eventsBody));
  show(head,
    el("nav", { class: "tabs" },
      el("a", { href: runHref(id), class: "sel" }, "Status"),
      el("a", { href: runHref(id, "report") }, "Report")),
    outcomeBox,
    changedBox,
    statusBox,
    el("h2", {}, "Graph"),
    graphBox,
    el("h2", {}, "Journal"),
    dropped,
    events);
  const stop = stream(id, {
    status: (s) => {
      newest = s;
      const moved = latest && editing && s.journal.head !== latest.journal.head;
      if (!editing) {
        latest = s;
        render();
      } else if (moved || changedBox.firstChild) {
        changedBox.replaceChildren(el("p", { class: "notice error" },
          "The run changed while you were deciding: a decision sent now is refused as stale. ",
          el("button", { type: "button", onclick: () => location.reload() }, "Show the current state")));
      }
    },
    event: (ev) => {
      eventsBody.append(el("tr", {},
        el("td", { class: "mono muted" }, String(ev.seq)),
        el("td", {}, when(ev.at)),
        el("td", { class: "mono" }, ev.type),
        el("td", { class: "mono" }, ev.task_id || ""),
        el("td", { class: "mono" }, ev.payload && Object.keys(ev.payload).length ? JSON.stringify(ev.payload) : "")));
      // A long run's journal would grow the page without end: keep the
      // last rows and say so.
      if (++shown > JOURNAL_KEEP) {
        eventsBody.firstChild.remove();
        dropped.hidden = false;
        dropped.textContent = "Showing the last " + JOURNAL_KEEP + " of " + shown + " events received.";
      }
      events.scrollTop = events.scrollHeight;
    },
    error: (e) => statusBox.replaceChildren(errorNotice(e)),
  });
  stopView = () => { gone = true; leave.abort(); stop(); };
}

function runStatus(s, ctl) {
  const facts = el("dl", { class: "facts" },
    el("dt", {}, "Workflow"), el("dd", {}, s.workflow),
    el("dt", {}, "Status"), el("dd", {}, status(s.status), s.replayed ? " (replayed)" : ""),
    el("dt", {}, "Orchestrator"), el("dd", {}, s.orchestrator_active === undefined ? "—" : s.orchestrator_active ? "running" : "not running"),
    el("dt", {}, "Started"), el("dd", {}, when(s.started_at)),
    s.finished_at ? [el("dt", {}, "Finished"), el("dd", {}, when(s.finished_at))] : null,
    s.worktree ? [
      el("dt", {}, "Worktree"), el("dd", {}, el("span", { class: "mono" }, s.worktree.path)),
      el("dt", {}, "Branch"), el("dd", { class: "mono" }, s.worktree.branch),
      el("dt", {}, "Base commit"), el("dd", { class: "mono" }, s.worktree.base_commit),
    ] : [el("dt", {}, "Worktree"), el("dd", { class: "muted" }, "none (the run works in its directory)")],
    s.cost ? [el("dt", {}, "Cost"), el("dd", {}, s.cost.text, s.replayed ? " (the recording's)" : "")] : null,
    s.cost && s.cost.tokens ? [el("dt", {}, "Tokens"), el("dd", {}, s.cost.tokens)] : null,
    s.budget ? [el("dt", {}, "Budget"), el("dd", {}, s.budget.text)] : null,
    el("dt", {}, "Journal"), el("dd", {}, el("span", { class: "mono" }, s.journal.events + " events, head " + s.journal.head.slice(0, 16)), " ", chainCheck(s)));
  const rows = s.tasks.map((t) => {
    const a = t.last_attempt;
    const detail = [];
    if (a) {
      detail.push(el("div", {}, "attempt " + a.number,
        a.outcome ? " · " + a.outcome : "",
        a.exit_code !== undefined ? " · exit " + a.exit_code : "",
        a.verdict ? " · verdict " + a.verdict : "",
        a.error ? " · " + a.error : ""));
      if (a.verdict_reason) detail.push(el("div", { class: "muted" }, a.verdict_reason));
      for (const c of a.checks || []) {
        detail.push(el("div", { class: "muted" }, "check " + c.name + ": " + c.outcome + (c.error ? " · " + c.error : "")));
      }
      if (a.review) detail.push(el("div", { class: "muted" }, reviewText(a.review)));
    }
    if (t.cost) detail.push(el("div", { class: "muted" }, "cost " + t.cost));
    if (t.blocked_by && t.blocked_by.length) detail.push(el("div", { class: "muted" }, "waits for " + t.blocked_by.join(", ")));
    if (t.refusal) detail.push(el("div", { class: "muted" }, refusal(t.refusal)));
    if (t.next_retry_at) detail.push(el("div", { class: "muted" }, "next retry " + when(t.next_retry_at)));
    if (t.probe) detail.push(el("div", { class: "muted" }, "done_if probe of attempt " + t.probe.attempt + ": " + t.probe.result + " · " + t.probe.reason));
    if (t.decision) detail.push(decision(s, t, ctl));
    const logs = a ? logLinks(s.run_id, t, a) : [];
    return el("tr", {},
      el("td", { class: "mono" }, t.id),
      el("td", {}, status(t.state), t.adopted ? el("span", { class: "muted" }, " (adopted)") : null),
      el("td", {}, detail),
      el("td", {}, logs));
  });
  return el("div", {}, facts,
    el("table", {},
      el("thead", {}, el("tr", {}, ["Task", "State", "Last attempt", "Logs"].map((h) => el("th", {}, h)))),
      el("tbody", {}, rows)));
}

// graphSVG draws the task graph: one column per depth (a task stands right
// of every task it depends on), one box per task in the state the status
// shows, one line per dependency, dashed when the task's trigger rule is
// not all_success. Built with DOM calls, like every other view.
function graphSVG(g, s) {
  const NS = "http://www.w3.org/2000/svg";
  const svg = (tag, attrs, ...children) => {
    const n = document.createElementNS(NS, tag);
    for (const [k, v] of Object.entries(attrs || {})) n.setAttribute(k, String(v));
    for (const c of children.flat()) n.append(c instanceof Node ? c : document.createTextNode(String(c)));
    return n;
  };
  const W = 168, H = 32, GX = 56, GY = 12, PAD = 6;
  const states = new Map(s.tasks.map((t) => [t.id, t.state]));
  // The tasks come in gogol graph's order, dependencies first.
  const depth = new Map();
  const columns = [];
  for (const t of g.tasks) {
    const d = t.depends_on.reduce((m, dep) => Math.max(m, (depth.get(dep) ?? -1) + 1), 0);
    depth.set(t.id, d);
    (columns[d] = columns[d] || []).push(t);
  }
  const at = new Map();
  columns.forEach((col, x) => col.forEach((t, y) => at.set(t.id, { x: PAD + x * (W + GX), y: PAD + y * (H + GY) })));
  const width = PAD * 2 + columns.length * W + Math.max(0, columns.length - 1) * GX;
  const height = PAD * 2 + Math.max(...columns.map((c) => c.length)) * (H + GY) - GY;
  const root = svg("svg", { viewBox: "0 0 " + width + " " + height, width, height, role: "img", "aria-label": "task graph of " + g.workflow });
  for (const t of g.tasks) {
    const to = at.get(t.id);
    for (const dep of t.depends_on) {
      const from = at.get(dep);
      if (!from) continue;
      const x1 = from.x + W, y1 = from.y + H / 2, x2 = to.x, y2 = to.y + H / 2, mid = (x1 + x2) / 2;
      root.append(svg("path", {
        class: "edge" + (t.trigger !== "all_success" ? " rule" : ""),
        d: "M" + x1 + " " + y1 + " C" + mid + " " + y1 + " " + mid + " " + y2 + " " + x2 + " " + y2,
      }, svg("title", {}, dep + " → " + t.id + " (" + t.trigger + (t.always_run ? ", always_run" : "") + ")")));
    }
  }
  for (const t of g.tasks) {
    const p = at.get(t.id);
    const state = states.get(t.id) || "pending";
    const label = t.id.length > 22 ? t.id.slice(0, 21) + "…" : t.id;
    root.append(svg("g", { class: "node st-" + String(state).replace(/[^a-z_]/g, ""), transform: "translate(" + p.x + " " + p.y + ")" },
      svg("title", {}, t.id + ": " + state + (t.depends_on.length ? "; depends on " + t.depends_on.join(", ") : "") + "; trigger " + t.trigger + (t.always_run ? " (always_run)" : "")),
      svg("rect", { width: W, height: H, rx: 4 }),
      svg("text", { x: 10, y: 14, class: "id" }, label),
      svg("text", { x: 10, y: 26, class: "state" }, String(state).replace("_", " "))));
  }
  return root;
}

// chainCheck is the button that recomputes the run's journal chain on the
// server (gogol journal) and what it found. What a check found lives in
// chainChecks, not in the page: a live status can redraw the run page while
// the check is under way, and the result then goes to the button drawn last.
// A result is shown while the status's head is the head the server checked.
const chainChecks = new Map(); // run id -> {busy, head, j, error, mount}

function chainCheck(s) {
  const id = s.run_id;
  const c = chainChecks.get(id) || { busy: false, head: null, j: null, error: null, mount: null };
  chainChecks.set(id, c);
  const button = el("button", { type: "button" }, "Check the chain");
  const result = el("span", {});
  const paint = () => {
    button.disabled = c.busy;
    if (c.busy) result.replaceChildren(el("span", { class: "muted" }, "checking…"));
    else if (c.error && c.head === s.journal.head) result.replaceChildren(errorNotice(c.error));
    else if (c.j && c.head === s.journal.head) result.replaceChildren(chainResult(c.j));
    else result.replaceChildren();
  };
  c.mount = paint;
  button.onclick = async () => {
    c.busy = true;
    c.mount();
    try {
      const j = await (await api("/runs/" + encodeURIComponent(id) + "/journal?verify=1")).json();
      Object.assign(c, { head: j.head, j, error: null });
    } catch (e) {
      Object.assign(c, { head: s.journal.head, j: null, error: e });
    }
    c.busy = false;
    c.mount();
  };
  paint();
  return el("span", { class: "chain" }, button, " ", result);
}

function chainResult(j) {
  const v = j.verification;
  if (v.verified) {
    return el("span", { class: "ok" }, "verifies: " + v.events + " events, head ", el("span", { class: "mono" }, v.head),
      v.before_chaining ? " (" + v.before_chaining + " before chaining, sealed at seq " + v.seal_seq + ")" : "");
  }
  if (v.unchained) {
    return el("span", { class: "muted" }, "cannot be checked: none of its " + v.events + " events is chained (recorded before journal chaining)");
  }
  return el("span", { class: "bad" }, "does not verify: broken at " + v.break.text);
}

// decision shows what the task waits for and the actions it offers: as
// buttons (decide.js), or, on a read-only server, as the commands that take
// them in a terminal. Either is taken on the journal head shown.
function decision(s, t, ctl) {
  const d = t.decision;
  const box = el("div", { class: "decision" }, el("strong", {}, d.cause.replace("_", " ")), ": ", d.reason);
  for (const as of d.assumptions || []) {
    box.append(el("div", { class: "muted" }, "assumption " + as.id + " (" + as.source + "): " + as.decision + " — " + as.reason));
  }
  if (!d.actions.length) return box;
  if (server.read_only || !ctl) {
    box.append(...decisionCommands(s, t));
  } else {
    box.append(decisionControls(s, t, ctl));
  }
  return box;
}

// reviewText is a review as status shows it: its verdict or how the
// reviewer ended, and who reviewed.
function reviewText(r) {
  let what = r.verdict ? r.verdict : "did not finish" + (r.outcome ? " (" + r.outcome + ")" : "");
  if (r.violations) what = "violation (" + r.violations + " change" + (r.violations > 1 ? "s" : "") + " by the reviewer)";
  const who = [r.runner, r.model].filter(Boolean).join(" ");
  return "review " + what + (who ? " (" + who + ")" : "") + (r.reason ? " · " + r.reason : "") + (r.error ? " · " + r.error : "");
}

function refusal(r) {
  const f = (x) => "$" + Number(x || 0).toFixed(2);
  if (r.limit_usd !== undefined) {
    return "refused by the " + r.kind + " limit: limit " + f(r.limit_usd) + ", spent " + f(r.spent_usd) +
      ", reserved " + f(r.reserved_usd) + ", needed " + f(r.needed_usd) + (r.excess_usd ? ", over by " + f(r.excess_usd) : "");
  }
  if (r.limit !== undefined) {
    return "refused by the " + r.kind + " limit: limit " + r.limit + ", used " + (r.used || 0) + ", needed " + (r.needed || 0);
  }
  return "refused by the " + r.kind + " limit";
}

// logLinks names every log the status shows exists: the last attempt's
// output, its checks', its review's and its done_if probe's, then every earlier attempt's
// output under a fold.
function logLinks(run, t, a) {
  const link = (n, label, ...stream) => el("a", { href: runHref(run, "logs", t.id, String(n), ...stream) }, label);
  const out = [link(a.number, "stdout", "stdout"), " ", link(a.number, "stderr", "stderr")];
  for (const c of a.checks || []) {
    out.push(el("div", {}, "check " + c.name + ": ",
      link(a.number, "stdout", "check", c.name, "stdout"), " ", link(a.number, "stderr", "check", c.name, "stderr")));
  }
  if (a.review) {
    out.push(el("div", {}, "review: ",
      link(a.number, "stdout", "review", "stdout"), " ", link(a.number, "stderr", "review", "stderr")));
  }
  if (t.probe) {
    out.push(el("div", {}, "probe (attempt " + t.probe.attempt + "): ",
      link(t.probe.attempt, "stdout", "probe", "stdout"), " ", link(t.probe.attempt, "stderr", "probe", "stderr")));
  }
  if (a.number > 1) {
    const rows = [];
    for (let n = a.number - 1; n >= 1; n--) {
      rows.push(el("div", {}, "attempt " + n + ": ", link(n, "stdout", "stdout"), " ", link(n, "stderr", "stderr")));
    }
    out.push(el("details", {}, el("summary", {}, "earlier attempts (" + (a.number - 1) + ")"), rows));
  }
  return out;
}

// stream follows a run's events. fetch, not EventSource: the token goes in
// a header, and EventSource cannot send one. On a broken connection it
// comes back with the last sequence number it showed.
function stream(id, on) {
  const ctl = new AbortController();
  let last = 0;
  let stopped = false;
  const connect = async () => {
    while (!stopped) {
      try {
        const resp = await api("/runs/" + encodeURIComponent(id) + "/events" + (last ? "?after=" + last : ""), { signal: ctl.signal });
        setLive("live");
        await readEvents(resp, (m) => {
          if (m.event === "status") on.status(JSON.parse(m.data));
          if (m.event === "journal") {
            const ev = JSON.parse(m.data);
            if (ev.seq > last) {
              last = ev.seq;
              on.event(ev);
            }
          }
        });
      } catch (e) {
        if (stopped) return;
        if (e instanceof APIError && e.status !== 503) {
          setLive(null);
          on.error(e);
          return;
        }
      }
      if (stopped) return;
      setLive("reconnecting");
      await new Promise((r) => setTimeout(r, 2000));
    }
  };
  connect();
  return () => { stopped = true; ctl.abort(); setLive(null); };
}

async function readEvents(resp, onMessage) {
  const reader = resp.body.getReader();
  const dec = new TextDecoder();
  let buf = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) return;
    buf += dec.decode(value, { stream: true });
    let i;
    while ((i = buf.indexOf("\n\n")) >= 0) {
      const block = buf.slice(0, i);
      buf = buf.slice(i + 2);
      const m = { event: "message", data: "", id: "" };
      for (const line of block.split("\n")) {
        if (line.startsWith(":")) continue;
        const c = line.indexOf(":");
        const field = c < 0 ? line : line.slice(0, c);
        const val = c < 0 ? "" : line.slice(c + 1).replace(/^ /, "");
        if (field === "event") m.event = val;
        else if (field === "data") m.data += (m.data ? "\n" : "") + val;
        else if (field === "id") m.id = val;
      }
      if (m.data) onMessage(m);
    }
  }
}

// --- groups ------------------------------------------------------------------------

// Groups are shown, never changed: the console offers the group commands
// to copy.

function groupHref(id) {
  return "#group/" + encodeURIComponent(id);
}

// refreshing shows what load returns in body, again every 5 seconds while
// the page is shown.
function refreshing(body, load) {
  let timer;
  let stopped = false;
  const tick = async () => {
    try {
      const node = await load();
      if (!stopped) body.replaceChildren(node);
    } catch (e) {
      if (!stopped) body.replaceChildren(errorNotice(e));
    }
    if (!stopped) timer = setTimeout(tick, RUNS_EVERY);
  };
  tick();
  stopView = () => { stopped = true; clearTimeout(timer); };
}

function groupsView() {
  document.title = "Groups · gogol";
  const body = el("div", {}, el("p", { class: "muted" }, "Loading…"));
  show(el("h1", {}, "Groups"), body);
  refreshing(body, async () => {
    const list = await (await api("/groups")).json();
    if (!list.groups.length) return notice("No groups yet. Start one with: gogol group run GROUP.yaml");
    return el("table", {},
      el("thead", {}, el("tr", {}, ["Group", "Name", "Status", "Landing", "Members", "Started"].map((t) => el("th", {}, t)))),
      el("tbody", {}, list.groups.map((g) => el("tr", {},
        el("td", { class: "mono" }, el("a", { href: groupHref(g.group_id) }, g.group_id)),
        el("td", {}, g.name),
        el("td", {}, status(g.status)),
        el("td", {}, g.landing || ""),
        el("td", {}, String(g.members)),
        el("td", {}, when(g.started_at))))));
  });
}

function groupView(id) {
  document.title = id + " · gogol";
  const body = el("div", {}, el("p", { class: "muted" }, "Loading…"));
  show(el("h1", { class: "mono" }, id), cmdLine(command("group", "status", id)), body);
  refreshing(body, async () => groupStatus(await (await api("/groups/" + encodeURIComponent(id))).json()));
}

function groupStatus(g) {
  const facts = el("dl", { class: "facts" },
    el("dt", {}, "Name"), el("dd", {}, g.name),
    el("dt", {}, "Status"), el("dd", {}, status(g.status)),
    g.landing ? [el("dt", {}, "Landing"), el("dd", {}, g.landing)] : null,
    el("dt", {}, "File"), el("dd", { class: "mono" }, g.file),
    el("dt", {}, "Started"), el("dd", {}, when(g.started_at)),
    el("dt", {}, "Journal"), el("dd", { class: "mono" },
      g.journal.verified ? g.journal.events + " events, head " + g.journal.head : "does not verify; check with gogol group journal " + g.group_id));
  const rows = g.members.map((m) => {
    const detail = [el("div", { class: "mono muted" }, m.dir)];
    if (m.recorded) {
      detail.push(el("div", { class: "muted" }, "recorded: " + m.recorded.status + ", journal head " + (m.recorded.journal_head || "-").slice(0, 16) +
        ", tree " + (m.recorded.tree || "-").slice(0, 16)));
    }
    for (const l of m.launches) {
      const text = ["launch " + l.number + ": run " + l.run_id];
      if (l.launch_failed) text.push("launch failed" + (l.exit_code !== undefined ? " (exit code " + l.exit_code + ")" : ""));
      if (l.replaced) text.push("replaced");
      if (l.replaces) text.push("replaces run " + l.replaces);
      detail.push(el("div", {}, text.join(", ")));
      if (l.leftover) detail.push(el("div", { class: "muted" }, "left behind: " + l.leftover + "; " + l.leftover_hint));
      for (const d of l.deps) {
        detail.push(el("div", { class: "muted" }, "  run against " + d.member + ": run " + d.run_id + (d.earlier ? " (an earlier result)" : "")));
      }
    }
    if (m.landed) {
      const l = m.landed;
      detail.push(el("div", {}, "landed into " + l.branch + ": " + l.head_before.slice(0, 7) + ".." + l.commit.slice(0, 7) + " (" + landMode(l.mode) + ")"));
      // What the landing let through is part of the audit: shown as the
      // terminal shows it, marked.
      if (l.overrides && l.overrides.length) detail.push(el("div", { class: "bad" }, "overrides: " + l.overrides.join(", ")));
      if (!l.conforms) detail.push(el("div", { class: "bad" }, "outside the landing intent: " + l.why));
    }
    return el("tr", {},
      el("td", { class: "mono" }, m.id),
      el("td", {}, m.status),
      el("td", { class: "mono" }, m.run_id || ""),
      el("td", {}, detail));
  });
  const parts = [facts,
    el("table", {},
      el("thead", {}, el("tr", {}, ["Member", "Status", "Run", "Detail"].map((h) => el("th", {}, h)))),
      el("tbody", {}, rows))];
  for (const i of g.intents) {
    parts.push(el("h2", {}, "Landing intent " + i.id + " (" + i.state + ")"),
      el("p", {}, landMode(i.mode), i.no_sandbox ? el("span", { class: "bad" }, ", --no-sandbox") : null),
      el("ul", {}, i.members.map((im) => el("li", {}, im.member + ": run " + im.run_id + " into " + im.branch + " at ",
        el("span", { class: "mono" }, (im.expected_head || "-").slice(0, 7)), " — " + im.state))));
  }
  if (g.next) parts.push(el("h2", {}, "Next"), el("pre", { class: "report" }, g.next));
  parts.push(el("p", { class: "muted" },
    "A member's run is in its own directory's state; open it there with gogol status, or with gogol serve in that directory."));
  return el("div", {}, parts);
}

// landMode names a landing mode as gogol group status does.
function landMode(mode) {
  return !mode || mode === "ff" ? "fast-forward" : mode;
}

// --- report ----------------------------------------------------------------------

async function reportView(id) {
  document.title = "Report " + id + " · gogol";
  const pre = el("pre", { class: "report" }, "Loading…");
  show(el("h1", { class: "mono" }, id),
    el("nav", { class: "tabs" },
      el("a", { href: runHref(id) }, "Status"),
      el("a", { href: runHref(id, "report"), class: "sel" }, "Report")),
    cmdLine(command("report", id)),
    el("p", {}),
    pre);
  try {
    pre.textContent = await (await api("/runs/" + encodeURIComponent(id) + "/report")).text();
  } catch (e) {
    pre.replaceWith(errorNotice(e));
  }
}

// --- logs ------------------------------------------------------------------------

// streamParts is the stream's name as its parts: ["check", name, "stderr"].
function logView(run, task, attempt, streamParts) {
  const streamName = streamParts.join("/");
  document.title = task + " " + streamName + " · gogol";
  const pre = el("pre", { class: "log" });
  const info = el("span", { class: "muted" });
  const follow = el("input", { type: "checkbox", checked: "" });
  show(
    el("h1", {}, el("a", { href: runHref(run), class: "mono" }, run), " · ", el("span", { class: "mono" }, task), " · attempt " + attempt + " · " + streamName),
    cmdLine(command("logs", run, task, "--attempt", attempt)),
    el("div", { class: "bar" }, el("label", {}, follow, " follow"), info),
    pre);
  const path = "/runs/" + [run, "tasks", task, "attempts", attempt, "logs"].map(encodeURIComponent).join("/") + "/" +
    streamParts.map(encodeURIComponent).join("/");
  const dec = new TextDecoder("utf-8", { fatal: false });
  let offset = null;
  let stopped = false;
  let timer;
  // Leaving the page aborts the request in flight and ends the loop: a
  // growing log is not read for a page no longer shown.
  const ctl = new AbortController();
  const get = (q) => api(path + q, { signal: ctl.signal });
  const read = async () => {
    try {
      if (offset === null) {
        // Start with the last megabyte of a larger log.
        const head = await get("?offset=0&limit=1");
        if (stopped) return;
        const size = Number(head.headers.get("X-Gogol-Size"));
        offset = Math.max(0, size - LOG_CHUNK);
        if (offset > 0) pre.append(document.createTextNode("[" + offset + " earlier bytes not shown]\n"));
      }
      while (!stopped) {
        const resp = await get("?offset=" + offset + "&limit=" + LOG_CHUNK);
        const bytes = new Uint8Array(await resp.arrayBuffer());
        if (stopped) return;
        const size = Number(resp.headers.get("X-Gogol-Size"));
        const running = resp.headers.get("X-Gogol-Attempt") === "running";
        offset += bytes.length;
        if (bytes.length) {
          pre.append(document.createTextNode(dec.decode(bytes, { stream: running || offset < size })));
          trim(pre);
          if (follow.checked) pre.scrollTop = pre.scrollHeight;
        }
        info.textContent = size + " bytes" + (resp.headers.get("X-Gogol-Truncated") === "true" ? " · cut at the log cap" : "") + (running ? " · attempt running" : "");
        if (offset < size) continue;
        if (!running) {
          pre.append(document.createTextNode(dec.decode()));
          return;
        }
        break;
      }
    } catch (e) {
      if (!stopped) pre.replaceWith(errorNotice(e));
      return;
    }
    if (!stopped) timer = setTimeout(read, LOG_EVERY);
  };
  read();
  stopView = () => { stopped = true; clearTimeout(timer); ctl.abort(); };
}

function trim(pre) {
  let len = pre.textContent.length;
  while (len > LOG_KEEP && pre.firstChild && pre.childNodes.length > 1) {
    len -= pre.firstChild.textContent.length;
    pre.firstChild.remove();
  }
}

// --- notifications -----------------------------------------------------------------

// Opt-in and best effort: while a console tab is open and the user turned
// them on, a notification says that a run of the state directory started
// waiting for a person, or ended. It names the run, the task and the cause
// only, never anything the run wrote. Nothing else depends on them: a
// browser that refuses them leaves the console as it is.
const NOTIFY_KEY = "gogol-notify";
const ENDED = ["succeeded", "failed", "cancelled", "landed"];
// gen counts watch loops: a loop, or a read it started, whose generation is
// no longer current stops without telling anything.
const notifier = { timer: null, gen: 0, seen: null, told: new Set() };

function setupNotify() {
  const button = document.getElementById("notify");
  const state = document.getElementById("notify-state");
  button.hidden = false;
  if (!("Notification" in window)) {
    button.hidden = true;
    state.textContent = "";
    return;
  }
  const on = () => localStorage.getItem(NOTIFY_KEY) === "on" && Notification.permission === "granted";
  const paint = (note) => {
    button.textContent = on() ? "Notifications on" : "Notify me";
    button.title = on() ? "Turn off notifications for this console" : "Notify when a run waits for a person or ends";
    state.textContent = note || "";
  };
  button.onclick = async () => {
    if (on()) {
      localStorage.removeItem(NOTIFY_KEY);
      stopWatching();
      paint();
      return;
    }
    let p = Notification.permission;
    try {
      if (p === "default") p = await Notification.requestPermission();
    } catch (_) {
      p = "denied";
    }
    if (p !== "granted") {
      paint("Notifications are off: the browser does not allow them for this page.");
      return;
    }
    localStorage.setItem(NOTIFY_KEY, "on");
    paint();
    watchRuns();
  };
  if (localStorage.getItem(NOTIFY_KEY) === "on" && Notification.permission === "denied") {
    paint("Notifications are off: the browser does not allow them for this page.");
    return;
  }
  paint();
  if (on()) watchRuns();
  // The setting is shared by the console's tabs: turned on or off in one,
  // every other tab follows.
  window.addEventListener("storage", (e) => {
    if (e.key !== NOTIFY_KEY && e.key !== null) return;
    paint();
    if (on()) watchRuns();
    else stopWatching();
  });
}

function stopWatching() {
  clearTimeout(notifier.timer);
  notifier.timer = null;
  notifier.gen++;
  notifier.seen = null;
}

// watchRuns reads the run list every 5 seconds and compares it with the
// previous one; the first read only sets what was already so.
function watchRuns() {
  if (notifier.timer) return;
  const gen = ++notifier.gen;
  const alive = () => gen === notifier.gen && localStorage.getItem(NOTIFY_KEY) === "on";
  const check = async () => {
    const list = await (await api("/runs")).json();
    if (!alive()) return;
    const first = notifier.seen === null;
    for (const r of list.runs) {
      await compareRun(first ? null : notifier.seen.get(r.run_id), r, first, alive);
      if (!alive()) return;
    }
    notifier.seen = new Map(list.runs.map((r) => [r.run_id, r]));
  };
  // Every way out of a tick either schedules the next one or, when this
  // loop is still the current one (turned off in another tab), ends it
  // whole, so a later watchRuns starts a new loop.
  const tick = async () => {
    try {
      await check();
    } catch (_) { /* best effort: try again at the next tick */ }
    if (alive()) notifier.timer = setTimeout(tick, RUNS_EVERY);
    else if (gen === notifier.gen) stopWatching();
  };
  notifier.timer = setTimeout(tick, 0);
}

// compareRun tells what changed in one run since the previous read. A run
// that waits is read in full at every tick, so a task that starts waiting
// is told by its own name even when the number of waiting tasks stays the
// same. On the first read (quiet) it only records what already waits. A run
// first seen after that already ended is told as ended.
async function compareRun(prev, r, quiet, alive) {
  const id = r.run_id;
  if (r.waiting > 0) {
    // Which tasks wait: the run's status names them and their cause.
    let s;
    try {
      s = await (await api("/runs/" + encodeURIComponent(id))).json();
    } catch (_) {
      return;
    }
    if (!alive()) return;
    for (const t of s.tasks) {
      if (!t.decision) continue;
      const key = id + "/" + t.id + "/" + (t.last_attempt ? t.last_attempt.number : 0) + "/" + t.decision.cause;
      if (notifier.told.has(key)) continue;
      notifier.told.add(key);
      if (!quiet) tell("Run " + id + " waits for a person", "Task " + t.id + " waits (" + t.decision.cause.replace("_", " ") + ")", id, key);
    }
    return;
  }
  if (quiet || !ENDED.includes(r.status)) return;
  if (prev ? prev.status !== r.status && !ENDED.includes(prev.status) : true) {
    tell("Run " + id + " ended: " + r.status, "gogol run " + id, id, id + "/end/" + r.status);
  }
}

function tell(title, body, run, tag) {
  try {
    const n = new Notification(title, { body, tag });
    n.onclick = () => {
      window.focus();
      location.hash = runHref(run);
      n.close();
    };
  } catch (_) { /* some browsers only notify from a service worker: best effort */ }
}

// --- start -----------------------------------------------------------------------

async function start() {
  if (!takeToken()) {
    show(notice("Open the URL gogol serve printed: it carries the token this console needs. It is also in serve.json in the state directory.", true));
    return;
  }
  try {
    server = await (await api("/server")).json();
    document.getElementById("server").textContent = server.state_dir + (server.read_only ? " · read-only" : "");
  } catch (e) {
    show(errorNotice(e));
    return;
  }
  window.addEventListener("hashchange", route);
  setupNotify();
  route();
}

start();
