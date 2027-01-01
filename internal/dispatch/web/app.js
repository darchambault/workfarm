"use strict";
// Everything shown comes from jobs and machines, so it is only ever put in the
// page as text, never as markup.

const $ = id => document.getElementById(id);
let state = null, ended = [], changes = [], open = null, logOf = null, logStop = null, expired = false;
const filters = { text: "", machine: "", project: "", lock: "", state: "" };

function el(tag, props, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else if (k === "class") e.className = v;
    else if (k === "data") Object.assign(e.dataset, v);
    else if (k in e) e[k] = v;
    else e.setAttribute(k, v);
  }
  e.append(...kids.flat().filter(k => k !== null && k !== undefined && k !== ""));
  return e;
}

// Icons are Lucide's (https://lucide.dev; see LICENSE-lucide): trash and folder.
const icons = {
  trash: ["M10 11v6", "M14 11v6", "M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6", "M3 6h18", "M8 6V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"],
  folder: ["M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"],
};
function icon(name) {
  const make = (tag, attrs) => { const e = document.createElementNS("http://www.w3.org/2000/svg", tag); for (const k in attrs) e.setAttribute(k, attrs[k]); return e; };
  const svg = make("svg", { class: "icon", viewBox: "0 0 24 24", "aria-hidden": "true" });
  svg.append(...icons[name].map(d => make("path", { d })));
  return svg;
}

// ---- words -----------------------------------------------------------------

const short = id => id.slice(id.lastIndexOf("-") + 1);
const held = j => j.state === "assigned" || j.state === "running";
const over = j => j.state !== "waiting" && !held(j);
const title = j => j.spec.label || j.spec.command.join(" ");
const lockName = l => l === "*" ? "the whole machine" : l;
const claims = j => (j.spec.claims || []).map(c => lockName(c.resource) + (c.shared ? " (shared)" : ""));
const wantsAll = j => (j.spec.claims || []).some(c => c.resource === "*");

// hue picks one of the seven tag colors by name alone, so a lock has the same
// color in every table and on every visit. Two locks can share one.
function hue(name) {
  let h = 2166136261;
  for (const c of name) h = Math.imul(h ^ c.codePointAt(0), 16777619);
  return "hue" + ((h ^ h >>> 15) >>> 0) % 7;
}

// lockTag shows a lock. A folder is cut to its last two parts; the whole path
// is in the tooltip.
function lockTag(l, shared) {
  const full = lockName(l) + (shared ? " (shared)" : "");
  if (l === "*") return el("span", { class: "tag all" }, "whole machine");
  if (l.startsWith("folder:")) return el("span", { class: "tag", title: full }, icon("folder"), l.slice(7).split(/[\\/]/).filter(Boolean).slice(-2).join("/"));
  return el("span", { class: "tag " + hue(l), title: full }, full);
}
const holds = j => (j.spec.claims || []).length ? el("div", { class: "tags" }, j.spec.claims.map(c => lockTag(c.resource, c.shared))) : el("span", { class: "dim" }, "nothing");
const machineName = name => el("span", { class: "on m" + Math.max(0, state.runners.findIndex(r => r.name === name)) % 4 }, name);
const gb = mb => (mb / 1024).toFixed(1) + " GB";
const find = id => (state ? state.jobs : []).concat(ended).find(j => j.id === id);
const usable = (r, j) => j.spec.pin ? j.spec.pin === r.name : !(j.spec.runners || []).length || j.spec.runners.includes(r.name);
const canRun = (r, j) => !(j.spec.runners || []).length || j.spec.runners.includes(r.name);

function lasted(ms) {
  const s = Math.max(0, Math.round(ms / 1000)), h = Math.floor(s / 3600), m = Math.floor(s / 60) % 60;
  return h ? `${h} h ${m} min` : m ? `${m} min ${s % 60} s` : `${s} s`;
}
const clock = t => new Date(t).toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });

// since is a time that keeps counting between updates.
const since = t => el("span", { data: { since: t } }, lasted(Date.now() - new Date(t)));

// waitsOn says, per machine, what keeps a waiting job off it.
function waitsOn(j) {
  return state.runners.filter(r => usable(r, j)).map(r => {
    if (!r.online) return `${r.name} is offline`;
    if (r.paused && j.spec.pin !== r.name) return `${r.name} is paused`;
    const locks = state.locks.filter(l => l.runner === r.name && l.holders.length && l.waiters.includes(j.id));
    if (!locks.length) {
      // Running alone is no lock that somebody holds, so say it in words.
      const here = state.jobs.filter(o => held(o) && o.runner === r.name);
      const alone = here.find(wantsAll) || state.jobs.slice(0, state.jobs.indexOf(j)).find(o => o.state === "waiting" && usable(r, o) && wantsAll(o));
      if (wantsAll(j) && here.length) return `${r.name} to itself (${here.length} running there)`;
      if (alone) return `${title(alone)}, which ${held(alone) ? "has" : "wants"} ${r.name} to itself`;
    }
    const o = (j.plan || []).find(o => o.runner === r.name);
    if (!locks.length && o && o.note) return `${o.note} on ${r.name}`;
    if (!locks.length) return `its turn on ${r.name}`;
    return locks.map(l => `${lockName(l.resource)} (held by ${find(l.holders[0]) ? title(find(l.holders[0])) : short(l.holders[0])})`).join(", ") + ` on ${r.name}`;
  });
}

const minutes = m => m < 90 ? `${Math.max(1, Math.round(m))} min` : `${(m / 60).toFixed(1)} h`;

// expected says how long a job should take, if there is anything to go by.
const expected = j => j.expected && j.plan && !j.plan[0].rough ? minutes(j.expected) : "";

// comparison lists what the dispatcher expects of each machine.
const comparison = j => (j.plan || []).map(o => el("div", {},
  `${o.runner}: ${minutes(o.minutes)}${o.start_in > 0 ? `, starting in ${minutes(o.start_in)}` : ""} (${o.basis})`));

function outcome(j) {
  const [kind, word] = {
    finished: j.exit_code === 0 ? ["good", "passed"] : ["bad", `exit code ${j.exit_code}`],
    failed: ["bad", "failed"], lost: ["bad", "lost"], canceled: ["", "canceled"],
    running: ["busy", j.cancel_requested ? "stopping" : "running"], assigned: ["busy", "being handed over"], waiting: ["", "waiting"],
  }[j.state];
  return el("span", { class: "state " + kind }, word);
}

// ---- talking to the dispatcher -----------------------------------------------

async function call(method, path, body) {
  const r = await fetch(path, { method, body: body === undefined ? undefined : JSON.stringify(body) });
  if (r.status === 401) { expire(); throw new Error("signed out"); }
  if (!r.ok) throw new Error((await r.text()).trim());
  return r.json();
}

function notice(msg) { $("notice").textContent = msg; $("notice").hidden = !msg; }
function expire() {
  expired = true;
  $("link").textContent = "Signed out";
  notice("This page is no longer signed in. Run `workfarm ui` to open it again.");
}

async function act(path, body) {
  try {
    notice("");
    await call("POST", path, body || {});
    await refreshPast();
  } catch (e) { if (!expired) notice(e.message); }
}
const jobAct = (j, what, body) => act(`/api/jobs/${encodeURIComponent(j.id)}/${what}`, body);

async function refreshPast() {
  [ended, changes] = await Promise.all([call("GET", "/api/history?limit=200"), call("GET", "/api/changes?limit=100")]);
  render();
}

let gone = null; // the live jobs at the last update; null: none seen yet
function listen() {
  const es = new EventSource("/api/events");
  es.addEventListener("state", e => {
    const next = JSON.parse(e.data);
    // A job that left the live list has ended.
    const ids = next.jobs.map(j => j.id).join();
    const left = ids !== gone;
    gone = ids;
    state = next;
    $("link").replaceChildren(el("span", { class: "state good" }, "live"));
    render();
    if (left) refreshPast().catch(() => {});
  });
  es.onerror = async () => {
    es.close();
    gone = null;
    $("link").textContent = "The dispatcher does not answer. Trying again. Running jobs go on without it.";
    try { await call("GET", "/api/state"); } catch { /* it is down, or this page is signed out */ }
    if (!expired) setTimeout(listen, 2000);
  };
}

// ---- controls ----------------------------------------------------------------

// confirmed is a button that asks for a second press.
// With an icon, the label is only its name.
function confirmed(key, label, sure, run, pic) {
  const face = () => pic ? icon(pic) : label;
  const b = el("button", { type: "button", class: "danger" + (pic ? " pic" : ""), data: { key }, title: pic ? label : "" }, face());
  const name = pic ? t => b.setAttribute("aria-label", t) : () => {};
  name(label);
  let timer;
  b.addEventListener("click", () => {
    if (b.classList.contains("armed")) { clearTimeout(timer); b.classList.remove("armed"); b.disabled = true; run(); return; }
    b.classList.add("armed"); b.textContent = sure; name(sure);
    timer = setTimeout(() => { b.classList.remove("armed"); b.replaceChildren(face()); name(label); render(); }, 4000);
  });
  return b;
}

function pinMenu(j, where) {
  const s = el("select", { "aria-label": `Machine for job ${short(j.id)}`, data: { key: `${where}-pin-${j.id}` },
    onchange: e => { const to = e.target.value; e.target.blur(); jobAct(j, "pin", { runner: to }); } },
    el("option", { value: "" }, "Any machine"),
    state.runners.map(r => el("option", { value: r.name, disabled: !canRun(r, j) }, "Only " + r.name)));
  s.value = j.spec.pin || "";
  return s;
}

function priorityMenu(j, where) {
  const s = el("select", { "aria-label": `Priority of job ${short(j.id)}`, data: { key: `${where}-prio-${j.id}` },
    onchange: e => { const to = Number(e.target.value); e.target.blur(); jobAct(j, "priority", { priority: to }); } },
    [1, 2, 3, 4, 5].map(n => el("option", { value: n }, n === 1 ? "1 (first)" : n === 5 ? "5 (last)" : String(n))));
  s.value = j.spec.priority;
  return s;
}

const cancelButton = (j, where) => j.cancel_requested
  ? el("button", { type: "button", disabled: true }, "Stopping")
  : confirmed(`${where}-cancel-${j.id}`, "Cancel", "Really cancel?", () => jobAct(j, "cancel"), "trash");

const jobLink = (j, where) => el("button", { type: "button", class: "linklike", data: { key: `${where}-open-${j.id}` }, onclick: () => show(j.id) }, title(j));
const idLink = (id, where) => el("button", { type: "button", class: "linklike", data: { key: `${where}-id-${id}` }, onclick: () => show(id) },
  el("code", {}, short(id)), find(id) ? " " + title(find(id)) : "");

function table(heads, rows, empty) {
  if (!rows.length) return el("p", { class: "none" }, empty);
  return el("div", { class: "scroll" }, el("table", {},
    el("thead", {}, el("tr", {}, heads.map(h => el("th", { scope: "col" }, h)))), el("tbody", {}, rows)));
}
const td = (cls, ...kids) => el("td", { class: cls }, ...kids);

// ---- filters -----------------------------------------------------------------

function shown(j) {
  const f = filters;
  if (f.machine && !(j.runner ? j.runner === f.machine : usable({ name: f.machine }, j))) return false;
  if (f.project && (j.spec.project || "") !== f.project) return false;
  if (f.lock && !(j.spec.claims || []).some(c => c.resource === f.lock)) return false;
  if (f.state && !(f.state === "unsuccessful" ? ["failed", "lost"].includes(j.state) || j.state === "finished" && j.exit_code !== 0 : j.state === f.state)) return false;
  const hay = [j.id, j.spec.label, j.spec.project, j.spec.dir, j.runner, ...j.spec.command, ...claims(j)].join(" ").toLowerCase();
  return f.text.toLowerCase().split(/\s+/).every(w => hay.includes(w));
}

function options(id, all, values) {
  const s = $(id);
  if (document.activeElement === s) return;
  const key = id.slice(2), list = [...new Set(values)].filter(Boolean).sort();
  if (filters[key] && !list.includes(filters[key])) list.push(filters[key]);
  s.replaceChildren(el("option", { value: "" }, all), ...list.map(v => el("option", { value: v }, lockName(v))));
  s.value = filters[key];
}

// ---- drawing -----------------------------------------------------------------

function meter(name, used, total, text) {
  return el("div", { class: "meter" }, el("span", {}, name),
    el("meter", { min: 0, max: total, value: used, "aria-label": `${name}: ${text}` }), el("span", { class: "fig" }, text));
}

function machine(r) {
  const s = r.specs, l = r.online ? r.load : null, jobs = state.jobs.filter(j => held(j) && j.runner === r.name);
  const [kind, word] = !r.online ? ["bad", "offline"] : r.paused ? ["warn", "paused"] : ["good", "online"];
  const unity = Object.keys(s && s.unity || {});
  return el("article", { class: "machine" },
    el("div", { class: "top" }, el("h3", {}, machineName(r.name)), el("span", { class: "state " + kind }, !r.online && r.paused ? "offline, paused" : word),
      el("button", { type: "button", data: { key: "pause-" + r.name },
        title: r.paused ? "Give it jobs again" : "Give it no new jobs, except ones pinned to it",
        onclick: () => act(`/api/runners/${encodeURIComponent(r.name)}/pause`, { paused: !r.paused }) }, r.paused ? "Resume" : "Pause")),
    !r.online && r.note ? el("p", { class: "note" }, r.note) : "",
    l && l.busy_percent >= 0 ? meter("CPU", l.busy_percent, 100, `${l.busy_percent}% of ${s.cores} threads`) : "",
    l && s.ram_total_mb ? meter("RAM", s.ram_total_mb - l.ram_free_mb, s.ram_total_mb, `${gb(s.ram_total_mb - l.ram_free_mb)} of ${gb(s.ram_total_mb)}`) : "",
    el("div", { class: "meter" }, el("span", {}, "Jobs"), el("span", {}, jobs.length ? jobs.map(j => el("div", {}, jobLink(j, "machine"))) : "none"), el("span", {})),
    s ? el("p", { class: "specs" }, [
      l && l.disk_free_mb ? `${Math.round(l.disk_free_mb / 1024)} GB of disk free` : "",
      (s.gpus || []).join(", "), unity.length ? "Unity " + unity.join(", ") : "", (s.toolchains || []).join(", "),
      `${s.os} ${s.arch}`, s.version ? "workfarm " + s.version : ""].filter(Boolean).join(" · ")) : el("p", { class: "specs" }, "It has not connected yet."));
}

let late = false; // a drawing waits until the menu in use is closed
function render() {
  if (!state) return;
  const a = document.activeElement;
  if (a && a.tagName === "SELECT" && a.dataset.key || document.querySelector("button.armed")) { late = true; return; }
  late = false;
  const key = a && a.dataset ? a.dataset.key : "";
  const every = state.jobs.concat(ended);
  options("f-machine", "All machines", state.runners.map(r => r.name));
  options("f-project", "All projects", every.map(j => j.spec.project));
  options("f-lock", "All locks and tags", every.flatMap(j => (j.spec.claims || []).map(c => c.resource)));
  options("f-state", "All states", ["waiting", "running", "finished", "unsuccessful", "canceled"]);
  const on = Object.values(filters).some(Boolean);
  $("f-clear").hidden = !on;
  const nothing = (plain) => on ? "None match the filters." : plain;

  $("machines").replaceChildren(...state.runners.filter(r => !filters.machine || r.name === filters.machine).map(machine));

  const running = state.jobs.filter(j => held(j) && shown(j)), waiting = state.jobs.filter(j => j.state === "waiting" && shown(j));
  $("h-running").textContent = `Running (${running.length})`;
  $("running").replaceChildren(table(["Job", "Project", "Machine", "State", "Time", "Expected", "Holds", ""], running.map(j => el("tr", {},
    td("wide", jobLink(j, "run")), td("", j.spec.project || ""), td("", machineName(j.runner)), td("", outcome(j)),
    td("num", j.started ? since(j.started) : ""), td("num", expected(j)), td("", holds(j)), td("acts", cancelButton(j, "run")))), nothing("Nothing is running.")));

  $("h-queue").textContent = `Queue (${waiting.length})`;
  const place = new Map(state.jobs.filter(j => j.state === "waiting").map((j, i) => [j.id, i + 1]));
  $("queue").replaceChildren(table(["Place", "Job", "Project", "Waits for", "Holds", "Queued", "Machine", "Priority", ""], waiting.map(j => el("tr", {},
    td("num", place.get(j.id)), td("wide", jobLink(j, "queue")), td("", j.spec.project || ""),
    td("wide", waitsOn(j).map(w => el("div", {}, w))), td("", holds(j)), td("num", since(j.created)),
    td("", pinMenu(j, "queue")), td("", priorityMenu(j, "queue")), td("acts", cancelButton(j, "queue")))), nothing("Nothing is waiting.")));

  const ids = new Set(state.jobs.filter(shown).map(j => j.id));
  const locks = state.locks.filter(l => (!filters.machine || l.runner === filters.machine) && (!filters.lock || l.resource === filters.lock) &&
    (!on || [...l.holders, ...l.waiters].some(id => ids.has(id))));
  $("locks").replaceChildren(table(["Machine", "Lock", "Held by", "Waited for by"], locks.map((l, i) => el("tr", {},
    td("", machineName(l.runner)), td("", lockTag(l.resource)),
    td("", l.holders.length ? l.holders.map(id => el("div", {}, idLink(id, "held" + i))) : el("span", { class: "dim" }, "nobody")),
    td("", l.waiters.length ? l.waiters.map(id => el("div", {}, idLink(id, "wait" + i))) : el("span", { class: "dim" }, "nobody")))), nothing("No lock is held or waited for.")));

  $("ended").replaceChildren(table(["Job", "Project", "Result", "Machine", "Took", "Ended", ""], ended.filter(shown).slice(0, 50).map(j => el("tr", {},
    td("wide", jobLink(j, "end")), td("", j.spec.project || ""), td("", outcome(j)), td("", j.runner ? machineName(j.runner) : ""),
    td("num", j.started ? lasted(new Date(j.ended) - new Date(j.started)) : ""), td("num", clock(j.ended)),
    td("acts", confirmed("end-rerun-" + j.id, "Run again", "Really run it?", () => jobAct(j, "rerun"))))), nothing("No job has ended yet.")));

  const words = { pin: c => c.detail ? `sent to ${c.detail} only` : "any machine again", priority: c => `priority ${c.detail}`, cancel: c => "canceled" + (c.detail ? ": " + c.detail : ""),
    rerun: c => `run again as ${short(c.detail)}`, pause: c => c.detail === "true" ? "paused" : "resumed" };
  $("changes").replaceChildren(table(["When", "What", "Change", "From"], changes.slice(0, 20).map(c => el("tr", {},
    td("num", clock(c.at)), td("wide", c.action === "pause" ? c.target : idLink(c.target, "chg" + c.at)),
    td("", (words[c.action] || (() => c.action))(c)), td("", { dashboard: "this page", dispatcher: "the dispatcher" }[c.from] || "a command"))), "Nothing was changed by hand."));

  drawJob();
  if (key) { const again = document.querySelector(`[data-key="${CSS.escape(key)}"]`); if (again) again.focus({ preventScroll: true }); }
}

// ---- one job -----------------------------------------------------------------

function show(id) {
  open = id;
  const d = $("job");
  d.replaceChildren(el("div", { id: "job-facts" }), el("h3", {}, "Output"), el("pre", { id: "log", tabIndex: 0 }));
  logOf = null;
  if (!d.open) d.showModal();
  const j = find(id);
  if (j) drawJob();
  else call("GET", `/api/jobs/${encodeURIComponent(id)}`).then(old => { ended.push(old); drawJob(); }).catch(e => { $("log").textContent = e.message; });
}

function drawJob() {
  const j = open && find(open);
  if (!j) return;
  const facts = [["State", el("span", {}, outcome(j), j.reason ? ": " + j.reason : "")]];
  const row = (k, v) => { if (v && v.length !== 0) facts.push([k, v]); };
  row("Machine", j.runner);
  if (j.state === "waiting") row("Waits for", waitsOn(j).join("; "));
  row(j.state === "waiting" ? "Expected now" : "Expected when it started", comparison(j));
  row("Size", j.spec.size);
  row("Needs", [j.spec.cores && `${j.spec.cores} cores`, j.spec.ram_gb && `${j.spec.ram_gb} GB of memory`].filter(Boolean).join(", "));
  row("Pinned to", j.spec.pin);
  row("Can run on", (j.spec.runners || []).join(", "));
  row("Cannot run on", (j.spec.ruled_out || []).join("; "));
  row("Command", el("code", {}, j.spec.command.join(" ")));
  row("Folder", j.spec.dir);
  row("Project", j.spec.project);
  row("Locks", (j.spec.claims || []).length ? holds(j) : "");
  row("Queued", clock(j.created));
  if (j.started) row(over(j) ? "Ran for" : "Running for", over(j) ? lasted(new Date(j.ended) - new Date(j.started)) : since(j.started));
  if (j.attempt > 1) row("Attempt", String(j.attempt));
  $("job-facts").replaceChildren(
    el("div", { class: "top" }, el("h2", { id: "job-title" }, title(j)), el("code", { class: "dim" }, short(j.id)),
      el("button", { type: "button", data: { key: "close" }, onclick: () => $("job").close() }, "Close")),
    el("div", { class: "acts" }, j.state === "waiting" ? [pinMenu(j, "job"), priorityMenu(j, "job")] : [],
      over(j) ? confirmed("job-rerun", "Run again", "Really run it?", () => jobAct(j, "rerun")) : cancelButton(j, "job")),
    el("dl", {}, facts.flatMap(([k, v]) => [el("dt", {}, k), el("dd", {}, v)])));
  const run = j.runner ? `${j.id}/${j.attempt}` : "";
  if (run !== logOf) { logOf = run; follow(j, run); }
}

async function follow(j, run) {
  if (logStop) logStop.abort();
  const out = $("log");
  if (!run) { out.textContent = "The job has not started."; return; }
  out.textContent = "";
  const stop = logStop = new AbortController();
  try {
    const r = await fetch(`/api/jobs/${encodeURIComponent(j.id)}/log`, { signal: stop.signal });
    if (!r.ok) { out.textContent = await r.text(); return; }
    const reader = r.body.pipeThrough(new TextDecoderStream()).getReader();
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      const end = out.scrollHeight - out.scrollTop - out.clientHeight < 40;
      out.append(value);
      while (out.childNodes.length > 1 && out.textContent.length > 1e6) out.firstChild.remove();
      if (end) out.scrollTop = out.scrollHeight;
    }
    if (!out.textContent) out.textContent = "The job wrote nothing.";
  } catch (e) { if (!stop.signal.aborted) out.append(`\n[workfarm] the output stops here: ${e.message}\n`); }
}

$("job").addEventListener("close", () => { open = logOf = null; if (logStop) logStop.abort(); render(); });
$("job").addEventListener("click", e => { if (e.target === $("job")) $("job").close(); });

for (const k of Object.keys(filters)) $("f-" + k).addEventListener("input", e => { filters[k] = e.target.value; if (k !== "text") e.target.blur(); render(); });
$("filters").addEventListener("submit", e => e.preventDefault());
$("f-clear").addEventListener("click", () => { for (const k in filters) filters[k] = ""; $("f-text").value = ""; render(); });
document.addEventListener("focusout", () => setTimeout(() => { if (late) render(); }));
setInterval(() => { for (const e of document.querySelectorAll("[data-since]")) e.textContent = lasted(Date.now() - new Date(e.dataset.since)); }, 1000);
listen();
