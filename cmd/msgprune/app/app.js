"use strict";

if (location.hostname === "localhost") {
  const u = new URL(location.href);
  u.hostname = "127.0.0.1";
  location.replace(u.href);
} else {
  startApp();
}

function startApp() {
// The key that lets this page talk to msgprune. It arrives in the address msgprune opened
// (#k=...), is kept for this tab only, and is taken out of the address bar.
const key = (() => {
  const m = location.hash.match(/k=([0-9a-f]+)/);
  if (m) {
    try { sessionStorage.setItem("msgprune-key", m[1]); } catch (_) { /* private mode: keep it in memory */ }
    history.replaceState(null, "", location.pathname + location.search);
    return m[1];
  }
  try { return sessionStorage.getItem("msgprune-key") || ""; } catch (_) { return ""; }
})();

// A new key in the address (msgprune was started again on the same port): start over with it.
window.addEventListener("hashchange", () => { if (/k=[0-9a-f]+/.test(location.hash)) location.reload(); });

const $ = (id) => document.getElementById(id);

async function api(path, body) {
  const opts = { method: body === undefined ? "GET" : "POST", headers: { "X-Msgprune-Key": key } };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch("/api/" + path, opts);
  const text = await res.text();
  let data;
  try { data = JSON.parse(text); } catch (_) { data = { error: text.trim() }; }
  if (!res.ok) {
    const err = new Error(data.error || res.statusText);
    err.status = res.status;
    throw err;
  }
  return data;
}

// ----- formatting ---------------------------------------------------------------------------------

const count = (n) => n.toLocaleString();
const plural = (n, one, many) => count(n) + " " + (n === 1 ? one : many);
function when(iso) {
  const d = new Date(iso);
  return d.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
}
const day = (iso) => new Date(iso).toLocaleDateString(undefined, { dateStyle: "medium" });

function el(tag, attrs, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (k === "class") e.className = v;
    else if (k === "text") e.textContent = v;
    else e.setAttribute(k, v);
  }
  for (const c of children) e.append(c);
  return e;
}

function showAlert(msg) {
  const a = $("alert");
  const changed = (msg || "") !== a.textContent;
  a.textContent = msg || "";
  a.hidden = !msg;
  if (msg && changed) a.scrollIntoView({ behavior: "smooth", block: "nearest" });
}

// ----- state --------------------------------------------------------------------------------------

let state = null;
let actionError = ""; // what went wrong with the last button press, shown until the next one
let report = null;
let reportFor = ""; // the scan time the report belongs to
let lastJob = null;

let misses = 0; // refreshes in a row that this page's msgprune didn't answer

// refresh asks msgprune how things stand and shows it. It reports whether this page's msgprune
// answered: after it's gone, whatever answers at its address gets nothing more from this page.
async function refresh() {
  if (quitting) return false;
  let next = null;
  let stranger = false;
  try {
    next = await api("state");
    if (quitting) return false;
    stranger = !!state && next.instance !== state.instance;
  } catch (e) {
    if (quitting) return false;
    stranger = e.status === 403;
  }
  if (!next || stranger) {
    showAlert(stranger ? "This page isn't from the msgprune that's running now. Open the address msgprune printed in its window."
      : "msgprune isn't answering. Is its window still open? (Start it again if you closed it.)");
    if (++misses === 3) helperForget();
    return false;
  }
  misses = 0;
  state = next;
  if (!helper.looked) await findHelper();
  if (quitting) return false;
  render();
  return true;
}

function busy() { return !!(state && state.job && state.job.running); }

function render() {
  if (quitting) return;
  const s = state;
  const job = s.job;
  showAlert(actionError || (job && !job.running && job.kind !== "pair" && job.error) || "");
  $("data-dir").textContent = s.dataDir;
  for (const a of document.querySelectorAll(".login-link")) a.href = s.loginURL;

  const pill = $("connection");
  pill.className = "pill";
  if (s.connection === "demo") { pill.textContent = "Demo phone"; pill.classList.add("ok"); }
  else if (s.connection === "paired") { pill.textContent = "Phone connected"; pill.classList.add("ok"); }
  else if (s.connection === "signin-ended") { pill.textContent = "Sign-in needs a fresh copy"; pill.classList.add("warn"); }
  else { pill.textContent = "Not connected"; }

  const notices = $("notices");
  notices.replaceChildren(...(s.notices || []).slice(-3).map((n) => el("li", { text: n.msg })));

  renderConnect(s);
  renderKeep(s);
  renderScan(s);
  renderJobResults(s);
  renderSignIn(s);

  const scanned = !!s.scan;
  $("space").hidden = !scanned;
  $("clean").hidden = !scanned;
  if (scanned && reportFor !== s.scan.when) loadReport();
  $("delete-go").disabled = busy() || !previewCount;
  for (const b of document.querySelectorAll("[data-stop]")) b.disabled = !busy();
}

let connectAgain = false;
let opened = ""; // which way to connect was last opened for the person; after that, their own choice stays
let wasForm = false; // whether the ways to connect were showing at the last look

function renderConnect(s) {
  const job = s.job && s.job.kind === "pair" && s.job.running ? s.job : null;
  const demo = s.connection === "demo";
  const connected = s.connection === "paired" || demo;
  const form = !job && !demo && !(connected && !connectAgain); // the ways to connect are showing
  $("connect-demo").hidden = !demo;
  $("connect-done").hidden = s.connection !== "paired" || !!job || connectAgain;
  $("unpair-row").hidden = !((s.connection === "paired" || s.connection === "signin-ended") && !demo && !job);
  const intro = $("connect-intro");
  intro.hidden = !form;
  if (s.connection === "signin-ended") {
    intro.textContent = "msgprune is still paired with your phone; it just needs your Google sign-in again. No emoji this time.";
  } else if (helper.found) {
    intro.textContent = "msgprune connects the way Messages for Web does, through your Google account. Press Connect, " +
      "allow the extension to share this browser's sign-in, then tap an emoji on your phone.";
  } else {
    intro.textContent = "msgprune connects the way Messages for Web does, through your Google account. It needs a copy " +
      "of this browser's Google sign-in, and then you tap an emoji on your phone.";
  }
  $("helper-ready").hidden = !form || !helper.found;
  $("helper-go").disabled = busy() || helper.busy;
  $("helper-wait").hidden = !helper.asking;

  // Offer the extension where it would work and isn't there yet.
  const offer = !job && !demo && !helper.found && canHaveHelper && !!(s.extension && s.extension.dir);
  const setup = $("helper-setup");
  setup.hidden = !offer;
  if (offer) {
    $("helper-setup-title").textContent = helper.there ? "Add the msgprune extension again, from this folder"
      : form ? "Easiest: add the msgprune extension" : "Stay signed in during long runs: add the msgprune extension";
    $("helper-dir").textContent = s.extension.dir;
    say($("helper-setup-error"), setupError);
  }
  const manual = $("connect-form");
  manual.hidden = !form;
  $("manual-title").textContent = helper.found || offer ? "Or copy the sign-in by hand" : "Copy the sign-in by hand";
  // Open the recommended way once; after that, what the person opened stays, also through a
  // pairing that fails (their pasted sign-in is in the hand-copy steps).
  const want = helper.found ? "helper" : offer ? "offer" : "manual";
  if (form && want !== opened) {
    opened = want;
    manual.open = want === "manual";
    setup.open = want === "offer" || !!setupError;
  } else if (!form && wasForm) {
    setup.open = false; // connected, or connecting: fold the steps away
  }
  wasForm = form;
  $("connect-job").hidden = !job;
  $("connect-go").disabled = busy();
  // A pairing that just failed: say so right here, with what's needed for another try still there.
  const last = s.job && s.job.kind === "pair" && !s.job.running ? s.job : null;
  let failed = connectError;
  if (!failed && !helper.asking && last && last.error && (!connected || connectAgain)) {
    failed = `That didn't work: ${last.error.replace(/[.!?]?$/, ".")} ` + ($("connect-paste").value.trim()
      ? "Your copied sign-in is still in the box, so press Connect to try again." : "Press Connect to try again.");
  }
  say($("connect-error"), form ? failed : null);
  if (job) {
    $("connect-line").textContent = job.line || "Working…";
    $("emoji").hidden = !job.emoji;
    $("emoji").textContent = job.emoji || "";
    $("emoji-help").hidden = !job.emoji;
  }
  $("scan").classList.toggle("inactive", !connected && !s.scan);
}

// The line under "Connected": whether the extension is keeping msgprune signed in.
function renderKeep(s) {
  const show = s.connection === "paired" && helper.found && helper.allowed !== null;
  $("keep-line").hidden = !show;
  $("keep-row").hidden = !show || helper.allowed;
  $("keep-go").disabled = helper.busy;
  $("keep-wait").hidden = !helper.asking;
  if (!show) return;
  say($("keep-line"), helper.note || (helper.allowed
    ? "The msgprune extension is keeping msgprune signed in. Leave this tab open during long scans and clean-ups."
    : "The msgprune extension can keep msgprune signed in, so long scans and clean-ups don't stop to ask you for the sign-in."));
}

function renderScan(s) {
  const job = s.job && s.job.kind === "scan" ? s.job : null;
  const running = job && job.running;
  $("scan-job").hidden = !running;
  $("scan-controls").hidden = !!running;
  $("scan-go").disabled = busy();
  if (s.scan) {
    const sc = s.scan;
    $("scan-go").textContent = "Scan again";
    let text = `Last scan ${when(sc.when)}: ${plural(sc.conversations, "conversation", "conversations")}, ` +
      `${plural(sc.onPhone.count, "message", "messages")} with photos, videos or files.`;
    if (!sc.complete) text += " It didn't finish: scan again to carry on where it stopped.";
    else text += " Scanning again only reads what's new.";
    $("scan-summary").textContent = text;
  }
  if (running) {
    const p = $("scan-progress");
    if (job.total > 0) { p.max = job.total; p.value = job.done; } else { p.removeAttribute("value"); }
    $("scan-line").textContent = job.line || "Starting…";
  }
}

// Results of jobs that just ended: show once, then refresh what depends on them.
function renderJobResults(s) {
  const job = s.job;
  if (!job) return;
  const ended = !job.running;
  const id = job.kind + job.started + ended;
  if (job.kind === "delete") renderDelete(job);
  if (ended && lastJob !== id) {
    lastJob = id;
    if (job.kind === "pair" && !job.error && !job.stopped) {
      connectAgain = false;
      $("connect-paste").value = ""; // it holds a Google sign-in: keep it only as long as needed
    } else if (job.kind === "pair") {
      helper.have = ""; // msgprune didn't keep that sign-in
    }
    if (job.kind === "scan" || job.kind === "delete") { reportFor = ""; schedulePreview(); }
  }
}

function renderDelete(job) {
  const running = job.running;
  $("delete-job").hidden = !running;
  $("delete-go").hidden = running;
  if (running) {
    const p = $("delete-progress");
    p.max = Math.max(job.total, 1);
    p.value = job.done;
    $("delete-line").textContent = job.line || "Starting…";
    return;
  }
  const r = job.result;
  const box = $("delete-result");
  if (!r) { box.hidden = true; return; }
  box.hidden = false;
  const what = r.deleted === job.total && r.kinds ? `Deleted ${r.kinds}.`
    : `Deleted ${count(r.deleted)} of ${plural(job.total, "message", "messages")}` + (r.kinds ? ` (${r.kinds}).` : ".");
  const lines = [what + " No message with text was touched.",
    "For the space this freed, see Settings › Apps › Messages › Storage on your phone."];
  if (r.checkedBy === "notices") {
    lines.push(r.unconfirmed ? `The phone confirmed ${count(r.confirmed)}; ${count(r.unconfirmed)} weren't confirmed yet.`
      : "The phone confirmed every deletion.");
  }
  if (r.alreadyGone) {
    lines.push(`${plural(r.alreadyGone, "message was", "messages were")} already gone, most likely deleted by an earlier run that stopped before confirming it.`);
  }
  if (r.saved) {
    lines.push(`Copies saved: ${plural(r.saved, "file", "files")}.`);
  }
  if (r.failed) lines.push(`${plural(r.failed, "message", "messages")} couldn't be deleted, most likely because they were already gone.`);
  if (job.stopped) lines.push("Stopped early: delete again to carry on.");
  if (r.journal) lines.push("A record of what was deleted is in " + r.journal + ".");
  box.replaceChildren(...lines.map((t) => el("p", { text: t })));
}

let signInShown = false;
let signInSubmitting = false;
let waitTried = false; // the extension has been asked on behalf of the run that's waiting
let waitProblem = null; // why that didn't get msgprune a sign-in

function renderSignIn(s) {
  const d = $("signin");
  if (!s.signIn) {
    waitTried = false;
    waitProblem = null;
    signInSubmitting = false;
    if (d.open && signInShown) d.close("done");
    return;
  }
  // The extension is asked first, without bothering anyone (see keepFresh).
  if (helper.found && !waitTried) return;
  $("signin-helper").hidden = !helper.found;
  $("signin-helper-go").disabled = helper.busy || signInSubmitting;
  $("signin-wait").hidden = !helper.asking;
  $("signin-go").disabled = signInSubmitting;
  if (helper.found) {
    $("signin-title").textContent = "msgprune needs your Google sign-in again";
    $("signin-why").textContent = "Google ended the sign-in msgprune was using. msgprune is waiting, and will carry on where it stopped.";
    say($("signin-helper-note"), waitProblem || "The msgprune extension can hand it over, and then keep msgprune signed in.");
  } else {
    $("signin-title").textContent = "Copy your sign-in again";
    $("signin-why").textContent = "Google ended msgprune's sign-in, which happens about 20 minutes after it's copied while " +
      "that browser keeps running. msgprune is waiting, and will carry on where it stopped.";
  }
  if (!d.open) {
    $("signin-paste").value = "";
    $("signin-error").textContent = "";
    $("signin-error").hidden = true;
    d.showModal();
    signInShown = true;
  }
}

// ----- the browser extension ----------------------------------------------------------------------
// The msgprune extension hands over the browser's Google sign-in for Messages: nobody has to copy
// it by hand, and msgprune stays signed in during long runs, because this page keeps passing on
// the newer sign-ins the browser gets. The page only carries them: they're locked with a key that
// msgprune and its extension share, which the page never sees.

const canHaveHelper = !!window.chrome; // Chrome, Edge, Brave: the browsers the extension runs in

const helper = {
  id: "", // the extension's ID, once it has answered
  looked: false, // whether this page has looked for it
  there: false, // the extension is in this browser
  found: false, // and it's the one this msgprune set up, so it can be used
  allowed: null, // whether it shares the sign-in with this run of msgprune (null: not known yet)
  have: "", // which sign-in msgprune has from it: a fingerprint, not the sign-in
  checked: 0, // when it was last asked for a newer one
  refused: { print: "", at: 0 }, // a sign-in msgprune or Google didn't take
  busy: false,
  asking: false, // its question may be in front of the person right now
  note: null, // a problem to show under "Connected"
};
let setupError = ""; // why "I've added it" didn't find the extension
let lastWait = { print: "", at: 0 }; // the sign-in a waiting run was last given

function helperSend(msg) {
  return new Promise((resolve) => {
    const runtime = window.chrome && chrome.runtime;
    if (!helper.id || !runtime || !runtime.sendMessage) { resolve(null); return; }
    try {
      runtime.sendMessage(helper.id, msg, (answer) => {
        void chrome.runtime.lastError; // an extension that isn't there ends up here
        resolve(answer || null);
      });
    } catch (_) {
      resolve(null);
    }
  });
}

async function findHelper() {
  helper.looked = true;
  for (const id of (state.extension && state.extension.ids) || []) {
    helper.id = id;
    const hello = await helperSend({ type: "hello" });
    if (quitting) return;
    if (hello && hello.ok && hello.helper === "msgprune") {
      helper.there = true;
      helper.found = await introduce(hello);
      break;
    }
    helper.id = "";
  }
  if (quitting) return;
  let checking = false;
  try {
    checking = sessionStorage.getItem("msgprune-helper-check") === "1";
    sessionStorage.removeItem("msgprune-helper-check");
  } catch (_) { /* private mode */ }
  if (helper.there && !helper.found) {
    setupError = "This browser has a msgprune extension, but not the one from this msgprune's folder. On the " +
      "chrome://extensions page, remove “msgprune sign-in helper”, then add it again from the folder above.";
  } else if (checking && !helper.found) {
    setupError = "msgprune doesn't see the extension yet. On the chrome://extensions page, check that " +
      "“msgprune sign-in helper” is there and switched on, then press the button again.";
  }
  if (setupError) $("helper-setup").open = true;
}

// introduce shows the extension that this page belongs to the msgprune that set it up: the
// extension sets a challenge, and msgprune answers it with the key it put in the extension's
// folder. The extension asks nobody anything for a page that can't do this.
async function introduce(hello) {
  try {
    hello = hello || (await helperSend({ type: "hello" }));
    if (!hello || !hello.nonce) return false;
    const { proof } = await api("extension/prove", { nonce: hello.nonce });
    const known = await helperSend({ type: "prove", app: state.instance, proof });
    return !!(known && known.ok);
  } catch (_) {
    return false;
  }
}

// helperForget ends the extension's sharing with this run of msgprune.
function helperForget() {
  if (state && helper.id) helperSend({ type: "forget", app: state.instance });
  helper.allowed = null;
  helper.have = "";
}

// helperSignIn asks the extension for the sign-in. With ask, the extension puts its question to
// the person if it hasn't been allowed yet, and this waits for their answer. With have, it only
// hands over a sign-in that's newer than that one.
async function helperSignIn(ask, have) {
  const msg = { type: "signin", app: state.instance, have: have || undefined };
  let r = await helperSend({ ...msg, ask });
  if (r && r.reason === "who" && (await introduce())) r = await helperSend({ ...msg, ask }); // the extension was restarted
  const until = Date.now() + 5 * 60 * 1000;
  while (r && !r.ok && r.reason === "asking" && Date.now() < until) {
    await new Promise((done) => setTimeout(done, 500));
    r = await helperSend(msg);
  }
  if (!r) return { ok: false, reason: "gone" };
  helper.allowed = r.ok || r.reason === "signed-out" || r.reason === "no-access";
  if (helper.allowed) holdAwake();
  return r;
}

// A tab the browser puts to sleep can't pass newer sign-ins on. Browsers leave a tab alone while
// it holds a lock, so hold one for as long as the page is open.
let awake = false;
function holdAwake() {
  if (awake || !navigator.locks) return;
  awake = true;
  navigator.locks.request("msgprune keeps signed in", () => new Promise(() => {})).catch(() => { awake = false; });
}

function helperProblem(r) {
  switch (r.reason) {
    case "signed-out":
      return { text: "This browser isn't signed in to Google for Messages. Sign in and pick the account your phone uses, then try again.", signIn: true };
    case "no-access":
      return { text: "The msgprune extension isn't allowed to read this browser's Google sign-in. On the chrome://extensions " +
        "page, open its Details and set “Site access” to “On all sites”, then try again." };
    case "denied":
      return { text: "You chose Don't allow, so nothing was shared." };
    case "closed":
      return { text: "The extension's question was closed without an answer, so nothing was shared." };
    case "asking":
      return { text: "The extension's question is still open: look for its small window." };
    case "not-in-front":
      return { text: "Keep this tab in front, then try again." };
    case "gone":
      return { text: "The msgprune extension isn't answering. On the chrome://extensions page, check that it's switched on." };
    case "who":
    case "no-key":
      return { text: "The msgprune extension in this browser isn't the one from this msgprune's folder. On the " +
        "chrome://extensions page, remove it and add it again from that folder." };
  }
  return { text: "The msgprune extension couldn't share the sign-in." };
}

// say shows a problem in box: its text and, where signing in to Google is the way out, a link.
function say(box, problem) {
  const p = !problem ? null : typeof problem === "string" ? { text: problem } : problem;
  const sig = p ? p.text + (p.signIn ? "+" : "") : "";
  if (box.dataset.says !== sig) { // leave a link someone may be clicking alone
    box.dataset.says = sig;
    box.replaceChildren(p ? p.text : "");
    if (p && p.signIn) {
      box.append(" ", el("a", { href: state.loginURL, target: "_blank", rel: "noreferrer", text: "Open Google's sign-in page" }), ".");
    }
  }
  if (box.classList.contains("error")) box.hidden = !p;
}

// keepFresh passes msgprune the browser's sign-in whenever it's newer than the one msgprune has,
// and gives it to a run that's waiting for one. That's what keeps a long scan or clean-up going:
// the browser refreshes its sign-in every few minutes, and the old one stops working soon after.
async function keepFresh() {
  const s = state;
  if (quitting || !s || !helper.found || helper.busy || misses) return;
  if (s.job && s.job.running && s.job.kind === "pair") return;
  const waiting = !!s.signIn; // a run has stopped for a sign-in: it gets asked for once, right away
  if (waiting) {
    if (waitTried) return;
  } else if (s.connection !== "paired" || Date.now() - helper.checked < 45000) {
    return;
  }
  helper.busy = true;
  helper.checked = Date.now();
  let problem = null;
  let print = "";
  try {
    const r = await helperSignIn(false, waiting ? "" : helper.have);
    if (quitting) { helper.busy = false; return; }
    print = r.print || "";
    if (!r.ok) {
      if (r.reason !== "not-allowed") problem = helperProblem(r);
    } else if (r.same) {
      // msgprune has it already
    } else if (waiting && print === lastWait.print && Date.now() - lastWait.at < 3 * 60 * 1000) {
      // The run that's waiting was just given this one, and is asking again.
      problem = { text: "Google isn't accepting this browser's sign-in for Messages. Sign in again and pick the account your phone uses, then press the button.", signIn: true };
    } else if (!waiting && print === helper.refused.print && Date.now() - helper.refused.at < 10 * 60 * 1000) {
      problem = helper.note; // still the one that wasn't taken: don't keep asking Google about it
    } else {
      if (waiting) lastWait = { print, at: Date.now() };
      await api("signin", { sealed: r.sealed });
      if (quitting) { helper.busy = false; return; }
      helper.have = print;
    }
  } catch (e) {
    if (quitting) { helper.busy = false; return; }
    problem = { text: e.message };
    if (print) helper.refused = { print, at: Date.now() };
  }
  if (waiting) {
    waitTried = true;
    waitProblem = problem;
  } else {
    helper.note = problem;
  }
  helper.busy = false;
  if (quitting) return;
  await refresh(); // what msgprune says now, not what it said before it got the sign-in
}

// withHelper runs one of the page's "use the extension" buttons: the extension asks the person if
// it has to, and use gets the sign-in. It returns what went wrong, if anything.
async function withHelper(use) {
  if (quitting || helper.busy) return null;
  helper.busy = helper.asking = true;
  render();
  let problem = null;
  try {
    const r = await helperSignIn(true);
    helper.asking = false;
    if (quitting) { helper.busy = false; return null; }
    render();
    if (r.ok) {
      await use(r);
      if (quitting) { helper.busy = false; return null; }
      helper.have = r.print;
      helper.note = null;
    } else {
      problem = helperProblem(r);
    }
  } catch (e) {
    if (quitting) { helper.busy = false; return null; }
    problem = { text: e.message };
  }
  helper.busy = helper.asking = false;
  return problem;
}

// ----- report -------------------------------------------------------------------------------------

async function loadReport() {
  if (quitting) return;
  reportFor = state.scan.when;
  try {
    report = await api("report");
    if (quitting) return;
  } catch (e) {
    if (quitting) return;
    showAlert(e.message);
    return;
  }
  renderReport();
  renderSkipList();
  schedulePreview();
}

function bars(box, rows, label) {
  rows = rows || [];
  const max = Math.max(1, ...rows.map((r) => r.count));
  box.replaceChildren(...rows.map((r) => {
    const fill = el("div", { class: "fill" });
    fill.style.width = (100 * r.count / max).toFixed(1) + "%";
    return el("div", { class: "bar" }, el("span", { text: label(r) }), el("div", { class: "track" }, fill),
      el("span", { class: "val", text: count(r.count) }));
  }));
}

function renderReport() {
  const r = report;
  if (!r || !r.onPhone) return;
  const total = (num, what) => el("div", { class: "total" }, el("div", { class: "num", text: num }), el("div", { class: "what", text: what }));
  $("space-totals").replaceChildren(
    total(count(r.onPhone.count), "messages with photos, videos or files"),
    total(count(r.deletable.count), "of them are just a photo, video or file: these can go"),
    total(count(r.withText.count), "of them also have text: always kept"));
  bars($("space-kinds"), r.byKind, (k) => k.label);
  bars($("space-years"), r.byYear, (y) => String(y.year));
  const t = $("space-convs");
  t.replaceChildren(el("tr", {}, el("th", { text: "Conversation" }), el("th", { class: "n", text: "Photos" }),
    el("th", { class: "n", text: "Videos" }), el("th", { class: "n", text: "Other" })),
    ...(r.convs || []).slice(0, 15).map((c) => el("tr", {}, el("td", { text: c.name + (c.group ? " (group)" : "") }),
      el("td", { class: "n", text: count(c.photos) }), el("td", { class: "n", text: count(c.videos) }),
      el("td", { class: "n", text: count(c.other) }))));
}

// ----- clean up -----------------------------------------------------------------------------------

const selectedConvs = new Set();

function updateConvSummary() {
  const mode = $("conv-mode").value;
  $("conv-summary").textContent = mode === "only" ? "Only clean these conversations" : "Leave some conversations alone";
  $("skip-count").textContent = selectedConvs.size ? `(${selectedConvs.size})` : "";
}

function renderSkipList() {
  const box = $("skip-list");
  const q = $("conv-search").value.trim().toLowerCase();
  const list = (report && report.convs) || [];
  const filtered = q ? list.filter((c) => c.name.toLowerCase().includes(q)) : list;
  updateConvSummary();
  if (!filtered.length) {
    box.replaceChildren(el("p", { class: "hint", text: list.length ? "No matching conversations." : "No conversations with deletable media." }));
    return;
  }
  box.replaceChildren(...filtered.map((c) => {
    const cb = el("input", { type: "checkbox", value: c.id });
    cb.checked = selectedConvs.has(c.id);
    cb.addEventListener("change", () => {
      if (cb.checked) selectedConvs.add(c.id); else selectedConvs.delete(c.id);
      updateConvSummary();
      schedulePreview();
    });
    const tags = [];
    if (c.group) tags.push("group");
    if (c.pinned) tags.push("pinned");
    const tagText = tags.length ? ` (${tags.join(", ")})` : "";
    return el("label", { class: "check" }, cb, el("span", { text: `${c.name}${tagText} · ${count(c.count)}` }));
  }));
}

function filters() {
  const convMode = $("conv-mode").value;
  const olderThan = $("older-than").value;
  const rawLimit = $("limit").value.trim();
  const parsedLimit = rawLimit === "" ? 0 : (/^\d+$/.test(rawLimit) ? parseInt(rawLimit, 10) : -1);
  return {
    kinds: [...document.querySelectorAll("input[name=kind]:checked")].map((i) => i.value),
    olderThan,
    before: olderThan === "custom" ? $("older-than-custom").value.trim() : "",
    convMode,
    only: convMode === "only" ? [...selectedConvs] : [],
    skip: convMode === "skip" ? [...selectedConvs] : [],
    limit: parsedLimit,
    saveTo: $("save-to").value.trim(),
    skipPinned: $("skip-pinned").checked,
    groupMode: $("group-mode").value,
    direction: $("direction").value,
    protocol: $("protocol").value,
  };
}

let previewCount = 0;
let previewTimer = 0;
let previewSeq = 0;

function schedulePreview() {
  clearTimeout(previewTimer);
  previewTimer = setTimeout(updatePreview, 150);
}

async function updatePreview() {
  if (quitting || !state || !state.scan) return;
  const seq = ++previewSeq;
  const box = $("preview");
  const go = $("delete-go");
  const f = filters();
  const fail = (msg) => {
    previewCount = 0;
    box.replaceChildren(el("p", { text: msg }));
    go.disabled = true;
    go.textContent = "Delete";
  };
  if (!f.kinds.length) {
    fail("Pick at least one kind of attachment.");
    return;
  }
  if (f.convMode === "only" && !f.only.length) {
    fail("Pick at least one conversation.");
    return;
  }
  if (f.olderThan === "custom" && !f.before) {
    fail("Enter a custom date or age (for example 2024-01-31 or 90d).");
    return;
  }
  if (f.limit < 0) {
    fail("Safety limit must be a whole number 0 or greater.");
    return;
  }
  let p;
  try {
    p = await api("preview", f);
  } catch (e) {
    if (quitting || seq !== previewSeq) return;
    previewCount = 0;
    go.disabled = true;
    go.textContent = "Delete";
    box.replaceChildren(el("p", { class: "error", text: e.message }));
    return;
  }
  if (quitting || seq !== previewSeq) return;
  previewCount = p.count;
  go.disabled = busy() || !p.count;
  if (!p.count) {
    go.textContent = "Delete";
    box.replaceChildren(el("p", { class: "big", text: "Nothing matches." }),
      el("p", { class: "hint", text: "Try more kinds, or a more recent cut-off." }));
    return;
  }
  go.textContent = `Delete ${plural(p.count, "message", "messages")}`;
  const parts = [
    el("p", { class: "big", text: p.kinds }),
    el("p", { text: `From ${day(p.first)} to ${day(p.last)}.` }),
  ];
  if (p.limit) {
    parts.push(el("p", { class: "hint", text: `Limited to the oldest ${plural(p.limit, "message", "messages")}.` }));
  }
  if (p.convs.length) {
    parts.push(el("p", { class: "hint", text: "Most from: " +
      p.convs.slice(0, 5).map((c) => `${c.name} (${count(c.count)})`).join(", ") + "." }));
  }
  if (p.backup) {
    parts.push(el("p", { class: "hint", text: `Copies of ${plural(p.backup.downloadable, "message", "messages")} will be saved to ${p.backup.saveTo} first.` }));
    if (p.backup.warning) {
      parts.push(el("p", { class: "error", text: p.backup.warning }));
    }
  }
  box.replaceChildren(...parts);
}

// ----- actions ------------------------------------------------------------------------------------

async function act(fn) {
  actionError = "";
  try {
    await fn();
  } catch (e) {
    if (quitting) return;
    actionError = e.message;
  }
  if (quitting) return;
  refresh();
}

let connectError = null; // why a Connect button didn't start, shown in the connect card

$("helper-go").addEventListener("click", async () => {
  connectError = null;
  connectError = await withHelper((r) => api("connect", { sealed: r.sealed, again: connectAgain }));
  if (quitting) return;
  refresh();
});
$("keep-go").addEventListener("click", async () => {
  helper.note = await withHelper((r) => api("signin", { sealed: r.sealed }));
  if (quitting) return;
  refresh();
});
$("signin-helper-go").addEventListener("click", async () => {
  waitTried = true;
  waitProblem = await withHelper((r) => {
    lastWait = { print: r.print, at: Date.now() };
    return api("signin", { sealed: r.sealed });
  });
  if (quitting) return;
  if (!waitProblem) {
    signInShown = false;
    if ($("signin").open) $("signin").close("done");
  }
  refresh();
});
$("helper-check").addEventListener("click", () => {
  // The browser only lets a page reach an extension that was there when the page loaded.
  try { sessionStorage.setItem("msgprune-helper-check", "1"); } catch (_) { /* private mode */ }
  location.reload();
});
$("helper-show-dir").addEventListener("click", () => act(() => api("extension/show", {})));
$("helper-copy-dir").addEventListener("click", (e) => copyText(e.currentTarget, state.extension.path));
for (const b of document.querySelectorAll("[data-copy]")) b.addEventListener("click", () => copyText(b, b.dataset.copy));

async function copyText(button, text) {
  let done = "Copied";
  try { await navigator.clipboard.writeText(text); } catch (_) { done = "Couldn't copy"; }
  if (quitting) return;
  if (!button.dataset.label) button.dataset.label = button.textContent;
  button.textContent = done;
  setTimeout(() => { if (!quitting) button.textContent = button.dataset.label; }, 1500);
}

$("connect-go").addEventListener("click", async () => {
  connectError = null;
  const text = $("connect-paste").value.trim();
  try {
    if (!text) throw new Error("Paste the copied request first.");
    await api("connect", { signin: text, again: connectAgain });
  } catch (e) {
    if (quitting) return;
    connectError = e.message;
  }
  if (quitting) return;
  refresh();
});
$("connect-again").addEventListener("click", () => { connectAgain = true; render(); });
$("unpair").addEventListener("click", () => { $("unpair-dialog").showModal(); });
$("unpair-dialog").addEventListener("close", () => {
  if ($("unpair-dialog").returnValue !== "ok") return;
  act(async () => {
    await api("unpair", {});
    helperForget();
    connectAgain = false;
    connectError = null;
    helper.note = null;
  });
});

$("scan-go").addEventListener("click", () => act(() => api("scan", { refresh: $("scan-refresh").checked })));

for (const b of document.querySelectorAll("[data-stop]")) b.addEventListener("click", () => act(() => api("stop", {})));

for (const i of document.querySelectorAll("input[name=kind], #skip-pinned, #group-mode, #direction, #protocol")) {
  i.addEventListener("change", schedulePreview);
}
$("older-than").addEventListener("change", () => {
  $("older-than-custom").hidden = $("older-than").value !== "custom";
  schedulePreview();
});
for (const ev of ["input", "change"]) {
  $("older-than-custom").addEventListener(ev, schedulePreview);
  $("limit").addEventListener(ev, schedulePreview);
  $("save-to").addEventListener(ev, schedulePreview);
}
$("limit-5").addEventListener("click", () => {
  $("limit").value = "5";
  schedulePreview();
});
$("conv-mode").addEventListener("change", () => {
  updateConvSummary();
  schedulePreview();
});
for (const ev of ["input", "search"]) {
  $("conv-search").addEventListener(ev, renderSkipList);
}
$("conv-clear").addEventListener("click", () => {
  selectedConvs.clear();
  renderSkipList();
  schedulePreview();
});

$("delete-go").addEventListener("click", () => {
  $("confirm-what").textContent = plural(previewCount, "message", "messages");
  $("confirm-word").value = "";
  $("confirm-go").disabled = true;
  $("confirm").showModal();
});
$("confirm-word").addEventListener("input", (e) => {
  $("confirm-go").disabled = e.target.value.trim().toLowerCase() !== "delete";
});
$("confirm").addEventListener("close", () => {
  if ($("confirm").returnValue !== "ok") return;
  const word = $("confirm-word").value;
  $("delete-result").hidden = true;
  act(() => api("delete", { ...filters(), confirm: word }));
});

$("signin-go").addEventListener("click", async () => {
  if (signInSubmitting || quitting) return;
  const paste = $("signin-paste").value.trim();
  if (!paste) {
    $("signin-error").textContent = "Paste the copied request first.";
    $("signin-error").hidden = false;
    return;
  }
  signInSubmitting = true;
  $("signin-go").disabled = true;
  $("signin-error").hidden = true;
  try {
    await api("signin", { signin: paste });
    if (quitting) return;
    $("signin-paste").value = "";
    $("signin-error").textContent = "";
    $("signin-error").hidden = true;
    signInShown = false;
    if ($("signin").open) $("signin").close("done");
  } catch (e) {
    if (quitting) return;
    $("signin-error").textContent = e.message;
    $("signin-error").hidden = false;
  } finally {
    signInSubmitting = false;
    if (!quitting && $("signin-go")) $("signin-go").disabled = false;
  }
  if (!quitting) refresh();
});

$("signin").addEventListener("close", () => {
  const d = $("signin");
  signInShown = false;
  if (d.returnValue === "stop") {
    act(() => api("stop", {}));
  }
});

$("quit").addEventListener("click", async () => {
  if (quitting) return;
  if (busy() && !confirm("msgprune is still working. Stop it and quit? (A scan or deletion keeps its place.)")) return;
  actionError = "";
  try {
    await api("quit", {});
  } catch (e) {
    if (quitting) return;
    actionError = e.message;
    refresh();
    return;
  }
  quitting = true;
  clearTimeout(timer);
  clearTimeout(previewTimer);
  helperForget(); // the extension stops sharing the sign-in with this run
  document.body.replaceChildren(el("main", {}, el("section", { class: "card" },
    el("h2", { text: "msgprune has stopped" }), el("p", { text: "You can close this tab. Run msgprune again whenever you like." }))));
});

// Poll quickly while something runs, slowly otherwise.
let timer = 0;
let quitting = false;
function loop() {
  if (quitting) return;
  refresh().catch(() => false).then((answered) => {
    if (quitting) return;
    if (answered) keepFresh();
    timer = setTimeout(loop, busy() ? 700 : 2500);
  });
}
loop();
}
