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

function reducedMotion() {
  return !!(window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches);
}

// ----- theme & mode -------------------------------------------------------------------------------

function effectiveTheme() {
  const forced = document.documentElement.dataset.theme;
  if (forced === "light" || forced === "dark") return forced;
  return window.matchMedia && window.matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark";
}

function syncThemeButton() {
  const btn = $("theme-toggle");
  if (!btn) return;
  const current = effectiveTheme();
  const next = current === "dark" ? "light" : "dark";
  btn.textContent = next === "light" ? "Light" : "Dark";
  btn.setAttribute("aria-label", `Switch to ${next} theme`);
}

(() => {
  try {
    const saved = localStorage.getItem("msgprune-theme");
    if (saved === "light" || saved === "dark") document.documentElement.dataset.theme = saved;
  } catch (_) { /* private mode */ }
  syncThemeButton();
  if (window.matchMedia) {
    const mq = window.matchMedia("(prefers-color-scheme: light)");
    if (mq.addEventListener) mq.addEventListener("change", syncThemeButton);
  }
})();

$("theme-toggle").addEventListener("click", () => {
  const next = effectiveTheme() === "dark" ? "light" : "dark";
  document.documentElement.dataset.theme = next;
  try { localStorage.setItem("msgprune-theme", next); } catch (_) { /* private mode */ }
  syncThemeButton();
});

let appMode = "wireless";

function setMode(mode) {
  appMode = mode === "usb" ? "usb" : "wireless";
  const wireless = appMode === "wireless";
  $("mode-wireless").classList.toggle("active", wireless);
  $("mode-wireless").setAttribute("aria-pressed", String(wireless));
  $("mode-usb").classList.toggle("active", !wireless);
  $("mode-usb").setAttribute("aria-pressed", String(!wireless));
  $("wireless-view").hidden = !wireless;
  $("usb-panel").hidden = wireless;
}

$("mode-wireless").addEventListener("click", () => setMode("wireless"));
$("mode-usb").addEventListener("click", () => setMode("usb"));

// ----- api ----------------------------------------------------------------------------------------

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

const count = (n) => Number(n || 0).toLocaleString();
const plural = (n, one, many) => count(n) + " " + (n === 1 ? one : many);
function when(iso) {
  const d = new Date(iso);
  return d.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
}
const day = (iso) => new Date(iso).toLocaleDateString(undefined, { dateStyle: "medium" });

function formatBytes(bytes) {
  const n = Number(bytes || 0);
  if (n <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  const digits = i === 0 ? 0 : v >= 100 ? 0 : v >= 10 ? 1 : 2;
  return `${v.toFixed(digits)} ${units[i]}`;
}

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

function showAlert(msg, forceScroll) {
  const a = $("alert");
  const changed = (msg || "") !== a.textContent;
  a.textContent = msg || "";
  a.hidden = !msg;
  if (msg && (changed || forceScroll)) a.scrollIntoView({ behavior: reducedMotion() ? "auto" : "smooth", block: "nearest" });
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
  const led = $("status-led");
  pill.className = "pill";
  led.className = "status-led";
  if (s.connection === "demo") { pill.textContent = "Demo phone"; pill.classList.add("ok"); led.classList.add("ok"); }
  else if (s.connection === "paired") { pill.textContent = "Phone connected"; pill.classList.add("ok"); led.classList.add("ok"); }
  else if (s.connection === "signin-ended") { pill.textContent = "Sign-in needs a fresh copy"; pill.classList.add("warn"); led.classList.add("warn"); }
  else { pill.textContent = "Not connected"; }

  const notices = $("notices");
  notices.replaceChildren(...(s.notices || []).slice(-3).map((n) => el("li", { text: n.msg })));

  renderConnect(s);
  renderKeep(s);
  renderScan(s);
  renderJobResults(s);
  renderSignIn(s);
  renderUsb(s);

  const scanned = !!s.scan;
  $("space").hidden = !scanned;
  $("clean").hidden = !scanned;
  if (scanned && reportFor !== s.scan.when) loadReport();
  $("use-default-folder").disabled = !s.defaultBackupDir;
  $("delete-go").disabled = busy() || !previewCount;
  for (const b of document.querySelectorAll("[data-stop]")) b.disabled = !busy();
}

let connectAgain = false;
let pairSubmitting = false;
let opened = ""; // which way to connect was last opened for the person; after that, their own choice stays
let wasForm = false; // whether the ways to connect were showing at the last look

function renderConnect(s) {
  const job = s.job && s.job.kind === "pair" && s.job.running ? s.job : null;
  const demo = s.connection === "demo";
  const connected = s.connection === "paired" || demo;
  const form = !job && !demo && !(connected && !connectAgain); // the ways to connect are showing
  const offer = !job && !demo && !helper.found && canHaveHelper && !!(s.extension && s.extension.dir);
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
  } else if (offer) {
    intro.textContent = "msgprune connects through your Google account, the way Messages for Web does. Add the msgprune " +
      "extension below for one-click connecting that stays signed in automatically, then tap the matching emoji on your phone.";
  } else {
    intro.textContent = "msgprune connects through your Google account, the way Messages for Web does. Sign in below, " +
      "then tap the matching emoji on your phone.";
  }
  $("helper-ready").hidden = !form || !helper.found;
  $("helper-go").disabled = busy() || helper.busy;
  $("helper-wait").hidden = !helper.asking;

  // Recommended #1 path in Chromium browsers: the msgprune extension.
  const setup = $("helper-setup");
  setup.hidden = !offer;
  if (offer) {
    $("helper-setup-title").textContent = helper.there ? "Add the msgprune extension again, from this folder"
      : form ? "Add the msgprune browser extension (once, ~1 minute)" : "Stay signed in during long runs: add the msgprune extension";
    $("helper-dir").textContent = s.extension.dir;
    say($("helper-setup-error"), setupError);
  }

  // Secondary Google sign-in window option (no extension needed).
  const showWindow = form && s.browserAvailable !== false;
  const windowWay = $("window-way");
  windowWay.hidden = !showWindow;
  $("window-go").disabled = busy() || pairSubmitting;
  $("window-title").textContent = helper.found || offer
    ? "Or sign in in a separate Google window"
    : "Sign in in a separate Google window";

  const manual = $("connect-form");
  manual.hidden = !form;
  $("manual-title").textContent = helper.found || offer || showWindow
    ? "Or copy the sign-in by hand"
    : "Copy the sign-in by hand";
  // Open the recommended way once; after that, what the person opened stays, also through a
  // pairing that fails (their pasted sign-in is in the hand-copy steps).
  const want = helper.found ? "helper" : offer ? "offer" : "manual";
  if (form && want !== opened) {
    opened = want;
    setup.open = want === "offer" || !!setupError;
    windowWay.open = want === "manual" && showWindow;
    manual.open = want === "manual";
  } else if (!form && wasForm) {
    setup.open = false; // connected, or connecting: fold the steps away
    windowWay.open = false;
  }
  wasForm = form;
  $("connect-job").hidden = !job;
  $("connect-go").disabled = busy();
  $("connect-clipboard").disabled = busy();
  // A pairing that just failed: say so right here, with what's needed for another try still there.
  const last = s.job && s.job.kind === "pair" && !s.job.running ? s.job : null;
  let failed = connectError;
  if (!failed && !helper.asking && last && last.error && (!connected || connectAgain)) {
    failed = `That didn't work: ${last.error.replace(/[.!?]?$/, ".")} ` + ($("connect-paste").value.trim()
      ? "Your copied sign-in is still in the box, so press Connect to try again." : "Try again above.");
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
  if (job.kind === "usb-prune") renderUsbDelete(job);
  if (ended && lastJob !== id) {
    lastJob = id;
    if (job.kind === "pair" && !job.error && !job.stopped) {
      connectAgain = false;
      $("connect-paste").value = ""; // it holds a Google sign-in: keep it only as long as needed
    } else if (job.kind === "pair") {
      helper.have = ""; // msgprune didn't keep that sign-in
    }
    if (job.kind === "scan" || job.kind === "delete") { reportFor = ""; schedulePreview(); }
    if (job.kind === "usb-scan" && job.result && !job.error) {
      usbScan = job.result;
      renderUsbSpace();
      scheduleUsbPreview();
    }
    if (job.kind === "usb-prune") {
      scheduleUsbPreview();
    }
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
  $("signin-window-box").hidden = s.browserAvailable === false;
  $("signin-window-go").disabled = helper.busy || signInSubmitting;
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

let showAllConvs = false;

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

function bars(box, rows, label, valueText, valueOf, fillClass) {
  rows = rows || [];
  const getVal = valueOf || ((r) => r.count);
  const getText = valueText || ((r) => count(r.count));
  const max = Math.max(1, ...rows.map(getVal));
  box.replaceChildren(...rows.map((r) => {
    const fill = el("div", { class: fillClass ? "fill " + fillClass(r) : "fill" });
    fill.style.width = (100 * getVal(r) / max).toFixed(1) + "%";
    return el("div", { class: "bar" },
      el("span", { class: "bar-label", text: label(r) }),
      el("div", { class: "track" }, fill),
      el("span", { class: "val", text: getText(r) }));
  }));
}

function renderSpaceConvs() {
  const t = $("space-convs");
  const convs = (report && report.convs) || [];
  const shown = showAllConvs ? convs : convs.slice(0, 15);
  const mode = $("conv-mode").value;

  const makeAction = (c, action, label) => {
    const active = selectedConvs.has(c.id) && mode === action;
    const btn = el("button", {
      type: "button",
      class: active ? "row-action is-active" : "row-action",
      text: label,
    });
    btn.addEventListener("click", () => {
      if ($("conv-mode").value === action && selectedConvs.has(c.id)) {
        selectedConvs.delete(c.id);
      } else {
        if ($("conv-mode").value !== action) {
          selectedConvs.clear();
          $("conv-mode").value = action;
        }
        selectedConvs.add(c.id);
      }
      renderSkipList();
      renderSpaceConvs();
      schedulePreview();
      $("clean").scrollIntoView({ behavior: reducedMotion() ? "auto" : "smooth", block: "start" });
    });
    return btn;
  };

  t.replaceChildren(
    el("tr", {},
      el("th", { text: "Conversation" }),
      el("th", { class: "n", text: "Photos" }),
      el("th", { class: "n", text: "Videos" }),
      el("th", { class: "n", text: "Other" }),
      el("th", { class: "actions-cell", text: "Filter" })),
    ...shown.map((c) => el("tr", {},
      el("td", { text: c.name + (c.group ? " (group)" : "") }),
      el("td", { class: "n", text: count(c.photos) }),
      el("td", { class: "n", text: count(c.videos) }),
      el("td", { class: "n", text: count(c.other) }),
      el("td", { class: "actions-cell" },
        el("div", { class: "row-actions" }, makeAction(c, "skip", "Skip"), makeAction(c, "only", "Only"))))));

  const footer = $("space-convs-footer");
  const toggle = $("space-toggle-convs");
  footer.hidden = convs.length <= 15;
  toggle.textContent = showAllConvs
    ? "Show top 15"
    : `Show all ${count(convs.length)} conversations`;
}

function renderReport() {
  const r = report;
  if (!r || !r.onPhone) return;
  const total = (num, what, extraClass) => el("div", { class: extraClass ? "total " + extraClass : "total" },
    el("div", { class: "num", text: num }), el("div", { class: "what", text: what }));
  $("space-totals").replaceChildren(
    total(count(r.onPhone.count), "messages with photos, videos or files"),
    total(count(r.deletable.count), "of them are just a photo, video or file: these can go", "accent"),
    total(count(r.withText.count), "of them also have text: always kept", "safe"));
  bars($("space-kinds"), r.byKind, (k) => k.label);
  bars($("space-years"), r.byYear, (y) => String(y.year));
  renderSpaceConvs();
}

$("space-toggle-convs").addEventListener("click", () => {
  showAllConvs = !showAllConvs;
  renderSpaceConvs();
});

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
      renderSpaceConvs();
      schedulePreview();
    });
    const tags = [];
    if (c.group) tags.push("group");
    if (c.pinned) tags.push("pinned");
    const tagText = tags.length ? ` (${tags.join(", ")})` : "";
    return el("label", { class: "check" }, cb, el("span", { text: `${c.name}${tagText} · ${count(c.count)}` }));
  }));
}

function syncPresetHighlight(activeId) {
  for (const b of document.querySelectorAll(".preset-btn")) {
    b.classList.toggle("active", !!activeId && b.id === activeId);
  }
}

function applyPreset(id, { kinds, olderThan, limit, useDefaultBackup = false }) {
  for (const input of document.querySelectorAll("input[name=kind]")) {
    input.checked = kinds.includes(input.value);
  }
  $("older-than").value = olderThan;
  $("older-than-custom").hidden = olderThan !== "custom";
  $("limit").value = limit;
  if (useDefaultBackup && !$("save-to").value.trim() && state && state.defaultBackupDir) {
    $("save-to").value = state.defaultBackupDir;
  }
  syncPresetHighlight(id);
  schedulePreview();
}

$("preset-try5").addEventListener("click", () => applyPreset("preset-try5", {
  kinds: ["video"],
  olderThan: "",
  limit: "5",
}));
$("preset-videos-1y").addEventListener("click", () => applyPreset("preset-videos-1y", {
  kinds: ["video"],
  olderThan: "1y",
  limit: "",
}));
$("preset-media-2y").addEventListener("click", () => applyPreset("preset-media-2y", {
  kinds: ["video", "image"],
  olderThan: "2y",
  limit: "",
}));
$("preset-backup-6mo").addEventListener("click", () => applyPreset("preset-backup-6mo", {
  kinds: ["video", "image"],
  olderThan: "6mo",
  limit: "",
  useDefaultBackup: true,
}));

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
    if (p.backup.phoneUpload > 0) {
      parts.push(el("p", { class: "hint", text: `${plural(p.backup.phoneUpload, "older message", "older messages")} will be uploaded directly from your phone on demand before deleting.` }));
    }
    if (p.backup.warning) {
      parts.push(el("p", { class: "error", text: p.backup.warning }));
    }
  }
  box.replaceChildren(...parts);
}

// ----- folder picker & folder actions -------------------------------------------------------------

async function pickFolderInto(inputEl, buttonEl, onChanged) {
  if (quitting || buttonEl.disabled) return;
  buttonEl.disabled = true;
  actionError = "";
  try {
    const res = await api("pick-folder", {});
    if (quitting) return;
    if (res && res.path) {
      inputEl.value = res.path;
      if (onChanged) onChanged();
    }
  } catch (e) {
    if (quitting) return;
    actionError = e.message;
    showAlert(actionError);
  } finally {
    if (!quitting) buttonEl.disabled = false;
  }
}

$("pick-folder").addEventListener("click", () => {
  pickFolderInto($("save-to"), $("pick-folder"), () => {
    syncPresetHighlight("");
    schedulePreview();
  });
});

$("use-default-folder").addEventListener("click", () => {
  if (!state || !state.defaultBackupDir) return;
  $("save-to").value = state.defaultBackupDir;
  schedulePreview();
});

$("open-save-folder").addEventListener("click", () => {
  const path = $("save-to").value.trim() || (state && state.defaultBackupDir) || "";
  act(() => api("open-folder", { path }));
});

// ----- USB / Other Apps mode ----------------------------------------------------------------------

let usbDoctor = null;
let usbDoctorBusy = false;
let usbScan = null;
let usbScanFor = "";
let usbPreviewCount = 0;
let usbPreviewBytes = 0;
let usbPreviewTimer = 0;
let usbPreviewSeq = 0;

function renderUsbDoctor() {
  const box = $("usb-doctor-result");
  const errBox = $("usb-doctor-error");
  if (!usbDoctor) {
    box.hidden = true;
    return;
  }
  const d = usbDoctor;
  say(errBox, d.error || null);
  box.hidden = false;

  const phoneText = d.selected
    ? `${d.selected.model || d.selected.serial}` + (d.androidVersion ? ` (Android ${d.androidVersion})` : "")
    : d.devices && d.devices.length
      ? `${d.devices[0].model || d.devices[0].serial} (${d.devices[0].state})`
      : "None detected";
  const smsAppLabel = (pkg) => {
    if (!pkg) return { title: "Unknown", note: "Default SMS app" };
    if (pkg === "com.google.android.apps.messaging") return { title: "Google Messages", note: pkg };
    if (pkg === "com.samsung.android.messaging") return { title: "Samsung Messages", note: pkg };
    return { title: pkg, note: "Default SMS app" };
  };
  const smsApp = smsAppLabel(d.defaultSms);
  const tile = (num, what, extra, compact) => el("div", { class: extra ? "total " + extra : "total" },
    el("div", { class: compact ? "num compact" : "num", text: num }), el("div", { class: "what", text: what }));

  $("usb-doctor-meta").replaceChildren(
    tile(d.adbFound ? "Ready" : "Missing", d.adbPath ? `ADB: ${d.adbPath}` : "ADB platform tools", d.adbFound ? "safe" : ""),
    tile(phoneText, d.selected ? `Serial ${d.selected.serial}` : "USB debugging status", "", true),
    tile(smsApp.title, smsApp.note, "", true),
    tile(count(d.mmsPhotoVideoCount), "MMS photos and videos readable over USB", "accent"));

  const storageRows = [
    { label: "Google Messages private storage", bytes: d.googleMessagesBytes || 0, alt: false },
    { label: "Android SMS/MMS store", bytes: d.telephonyStoreBytes || 0, alt: true },
  ];
  bars(
    $("usb-doctor-bars"),
    storageRows,
    (r) => r.label,
    (r) => formatBytes(r.bytes),
    (r) => r.bytes,
    (r) => (r.alt ? "alt" : "")
  );
  const disk = $("usb-doctor-disk");
  if (d.phoneTotalBytes > 0) {
    disk.hidden = false;
    disk.textContent = `Phone storage: ${formatBytes(d.phoneFreeBytes || 0)} free of ${formatBytes(d.phoneTotalBytes)}.`;
  } else {
    disk.hidden = true;
  }

  const rec = $("usb-doctor-rec");
  rec.className = "callout";
  let title = "Check USB connection";
  let body = d.summary || "Connect your phone with USB debugging turned on, then check again.";
  if (d.recommendation === "wireless") {
    title = "Recommended: Google Messages (Wireless)";
    body = d.summary || "Most of your storage is inside Google Messages' private RCS store. Wireless mode can clean it without root.";
    rec.classList.add("ok");
  } else if (d.recommendation === "usb") {
    title = "Recommended: Clean over USB right here";
    body = d.summary || "Your Android SMS/MMS store holds sizable attachments that can be backed up and cleaned over USB.";
    rec.classList.add("ok");
  } else {
    rec.classList.add("warn");
  }

  const nodes = [el("strong", { text: title }), el("p", { text: body })];
  if (d.recommendation === "wireless") {
    const sw = el("button", { type: "button", class: "small primary", text: "Switch to Google Messages" });
    sw.addEventListener("click", () => setMode("wireless"));
    nodes.push(el("div", { class: "row" }, sw));
  }
  rec.replaceChildren(...nodes);
}

function renderUsbSpace() {
  const sc = usbScan;
  $("usb-space").hidden = !sc;
  $("usb-clean").hidden = !sc;
  if (!sc) return;

  const model = sc.device && (sc.device.model || sc.device.serial) ? ` on ${sc.device.model || sc.device.serial}` : "";
  const timeText = sc.scannedAt ? `Last scan ${when(sc.scannedAt)}${model}: ` : "Scan complete: ";
  $("usb-scan-summary").textContent = `${timeText}${plural(sc.attachmentCount, "attachment", "attachments")} (${formatBytes(sc.totalBytes)}).`;
  $("usb-scan-go").textContent = "Scan MMS again";

  const tile = (num, what, extra) => el("div", { class: extra ? "total " + extra : "total" },
    el("div", { class: "num", text: num }), el("div", { class: "what", text: what }));
  $("usb-space-totals").replaceChildren(
    tile(formatBytes(sc.totalBytes), "total MMS attachment size", "accent"),
    tile(count(sc.attachmentCount), "MMS attachments found"),
    tile(count(sc.mmsCount), "MMS messages"),
    tile(count(sc.smsCount), "SMS text messages (never touched)", "safe"));

  bars(
    $("usb-space-kinds"),
    sc.byKind || [],
    (k) => k.label || k.kind,
    (k) => `${count(k.count)} · ${formatBytes(k.bytes)}`,
    (k) => k.bytes || k.count
  );
  bars(
    $("usb-space-years"),
    sc.byYear || [],
    (y) => String(y.year),
    (y) => `${count(y.count)} · ${formatBytes(y.bytes)}`,
    (y) => y.bytes || y.count
  );

  const tbl = $("usb-space-convs");
  tbl.replaceChildren(
    el("tr", {},
      el("th", { text: "Conversation" }),
      el("th", { class: "n", text: "Attachments" }),
      el("th", { class: "n", text: "Size" })),
    ...(sc.convs || []).slice(0, 15).map((c) => el("tr", {},
      el("td", { text: c.name + (c.group ? " (group)" : "") }),
      el("td", { class: "n", text: count(c.count) }),
      el("td", { class: "n", text: formatBytes(c.bytes) }))));
}

function renderUsb(s) {
  const scanJob = s.job && s.job.kind === "usb-scan" ? s.job : null;
  const scanRunning = !!(scanJob && scanJob.running);
  $("usb-doctor-go").disabled = usbDoctorBusy || busy();
  $("usb-scan-job").hidden = !scanRunning;
  $("usb-scan-controls").hidden = scanRunning;
  $("usb-scan-go").disabled = busy();
  if (scanRunning) {
    const p = $("usb-scan-progress");
    if (scanJob.total > 0) { p.max = scanJob.total; p.value = scanJob.done; } else { p.removeAttribute("value"); }
    $("usb-scan-line").textContent = scanJob.line || "Scanning MMS database…";
  }

  const incoming = s.usbScan || (scanJob && !scanJob.running && !scanJob.error && scanJob.result ? scanJob.result : null);
  if (incoming && incoming.scannedAt !== usbScanFor) {
    usbScan = incoming;
    usbScanFor = incoming.scannedAt || "done";
    renderUsbSpace();
    scheduleUsbPreview();
  }
  $("usb-delete-go").disabled = busy() || !usbPreviewCount;
}

function renderUsbDelete(job) {
  const running = job.running;
  $("usb-delete-job").hidden = !running;
  $("usb-delete-go").hidden = running;
  if (running) {
    const p = $("usb-delete-progress");
    if (job.total > 0) { p.max = job.total; p.value = job.done; } else { p.removeAttribute("value"); }
    $("usb-delete-line").textContent = job.line || "Starting…";
    return;
  }
  const r = job.result;
  const box = $("usb-delete-result");
  if (!r) { box.hidden = true; return; }
  box.hidden = false;
  const lines = [
    `Deleted ${plural(r.deleted, "attachment", "attachments")} across ${plural(r.messages, "message", "messages")} (${formatBytes(r.bytes)} freed). No text message was touched.`,
  ];
  if (r.saved) {
    lines.push(`Copies saved: ${plural(r.saved, "file", "files")}` + (r.backupDir ? ` in ${r.backupDir}.` : "."));
  }
  if (r.failed) {
    lines.push(`${plural(r.failed, "attachment", "attachments")} couldn't be deleted.`);
  }
  if (job.stopped) {
    lines.push("Stopped early. Scan again before running another clean-up.");
  }
  if (r.journal) {
    lines.push(`A record of what was deleted is in ${r.journal}.`);
  }
  box.replaceChildren(...lines.map((t) => el("p", { text: t })));
}

function usbFilters() {
  const rawLimit = $("usb-limit").value.trim();
  const parsedLimit = rawLimit === "" ? 0 : (/^\d+$/.test(rawLimit) ? parseInt(rawLimit, 10) : -1);
  return {
    kinds: [...document.querySelectorAll("input[name=usb-kind]:checked")].map((i) => i.value),
    minSize: parseInt($("usb-min-size").value, 10) || 0,
    olderThan: $("usb-older-than").value,
    limit: parsedLimit,
    backup: $("usb-backup").checked,
    backupDir: $("usb-save-to").value.trim(),
    placeholder: $("usb-placeholder").checked,
  };
}

function scheduleUsbPreview() {
  clearTimeout(usbPreviewTimer);
  usbPreviewTimer = setTimeout(updateUsbPreview, 150);
}

async function updateUsbPreview() {
  if (quitting || !usbScan) return;
  const seq = ++usbPreviewSeq;
  const box = $("usb-preview");
  const go = $("usb-delete-go");
  const f = usbFilters();
  const fail = (msg) => {
    usbPreviewCount = 0;
    usbPreviewBytes = 0;
    box.replaceChildren(el("p", { text: msg }));
    go.disabled = true;
    go.textContent = "Delete MMS attachments";
  };
  if (!f.kinds.length) {
    fail("Pick at least one kind of attachment.");
    return;
  }
  if (f.limit < 0) {
    fail("Safety limit must be a whole number 0 or greater.");
    return;
  }
  let p;
  try {
    p = await api("usb/preview", f);
  } catch (e) {
    if (quitting || seq !== usbPreviewSeq) return;
    usbPreviewCount = 0;
    usbPreviewBytes = 0;
    go.disabled = true;
    go.textContent = "Delete MMS attachments";
    box.replaceChildren(el("p", { class: "error", text: e.message }));
    return;
  }
  if (quitting || seq !== usbPreviewSeq) return;
  usbPreviewCount = p.count || 0;
  usbPreviewBytes = p.bytes || 0;
  go.disabled = busy() || !usbPreviewCount;
  if (!usbPreviewCount) {
    go.textContent = "Delete MMS attachments";
    box.replaceChildren(el("p", { class: "big", text: "Nothing matches." }),
      el("p", { class: "hint", text: "Try lowering the minimum size or picking more attachment kinds." }));
    return;
  }
  go.textContent = `Delete ${plural(usbPreviewCount, "attachment", "attachments")} (${formatBytes(usbPreviewBytes)})`;
  const parts = [
    el("p", { class: "big", text: `${plural(usbPreviewCount, "attachment", "attachments")} (${formatBytes(usbPreviewBytes)})` }),
    el("p", { text: `Across ${plural(p.messages, "MMS message", "MMS messages")}.` }),
  ];
  if (p.convs && p.convs.length) {
    parts.push(el("p", { class: "hint", text: "Most from: " +
      p.convs.slice(0, 5).map((c) => `${c.name} (${formatBytes(c.bytes)})`).join(", ") + "." }));
  }
  if (f.backup) {
    const dest = f.backupDir || (state && state.defaultBackupDir) || "msgprune's backup folder";
    parts.push(el("p", { class: "hint", text: `Verified SHA-256 copies will be saved to ${dest} before deleting.` }));
  }
  box.replaceChildren(...parts);
}

$("usb-doctor-go").addEventListener("click", async () => {
  if (quitting || usbDoctorBusy || busy()) return;
  usbDoctorBusy = true;
  $("usb-doctor-go").disabled = true;
  say($("usb-doctor-error"), null);
  try {
    usbDoctor = await api("usb/doctor", {});
    if (quitting) return;
    renderUsbDoctor();
  } catch (e) {
    if (quitting) return;
    say($("usb-doctor-error"), e.message);
  } finally {
    usbDoctorBusy = false;
    if (!quitting) $("usb-doctor-go").disabled = busy();
  }
});

$("usb-scan-go").addEventListener("click", () => act(() => api("usb/scan", {})));

for (const i of document.querySelectorAll("input[name=usb-kind], #usb-min-size, #usb-older-than, #usb-backup, #usb-placeholder")) {
  i.addEventListener("change", scheduleUsbPreview);
}
for (const ev of ["input", "change"]) {
  $("usb-limit").addEventListener(ev, scheduleUsbPreview);
  $("usb-save-to").addEventListener(ev, scheduleUsbPreview);
}

$("usb-pick-folder").addEventListener("click", () => {
  pickFolderInto($("usb-save-to"), $("usb-pick-folder"), scheduleUsbPreview);
});

$("usb-open-folder").addEventListener("click", () => {
  const path = $("usb-save-to").value.trim() || (state && state.defaultBackupDir) || "";
  act(() => api("open-folder", { path }));
});

$("usb-delete-go").addEventListener("click", () => {
  $("usb-confirm-what").textContent = `${plural(usbPreviewCount, "attachment", "attachments")} (${formatBytes(usbPreviewBytes)})`;
  $("usb-confirm-word").value = "";
  $("usb-confirm-go").disabled = true;
  $("usb-confirm").returnValue = "";
  $("usb-confirm").showModal();
  $("usb-confirm-word").focus();
});

$("usb-confirm-cancel").addEventListener("click", () => {
  $("usb-confirm").close("cancel");
});

$("usb-confirm").querySelector("form").addEventListener("submit", (e) => {
  e.preventDefault();
  if ($("usb-confirm-word").value.trim().toLowerCase() !== "delete") return;
  $("usb-confirm").close("ok");
});

$("usb-confirm-word").addEventListener("input", (e) => {
  $("usb-confirm-go").disabled = e.target.value.trim().toLowerCase() !== "delete";
});

$("usb-confirm").addEventListener("close", () => {
  if ($("usb-confirm").returnValue !== "ok") return;
  const word = $("usb-confirm-word").value;
  $("usb-delete-result").hidden = true;
  act(() => api("usb/prune", { ...usbFilters(), confirm: word }));
});

// ----- actions ------------------------------------------------------------------------------------

async function act(fn) {
  actionError = "";
  try {
    await fn();
  } catch (e) {
    if (quitting) return;
    actionError = e.message;
    showAlert(actionError, true);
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
$("signin-window-go").addEventListener("click", async () => {
  if (signInSubmitting || quitting) return;
  signInSubmitting = true;
  $("signin-window-go").disabled = true;
  $("signin-go").disabled = true;
  $("signin-helper-go").disabled = true;
  $("signin-error").hidden = true;
  try {
    await api("signin/window", {});
    if (quitting) return;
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
    if (!quitting) {
      $("signin-window-go").disabled = helper.busy;
      $("signin-go").disabled = false;
      $("signin-helper-go").disabled = helper.busy;
    }
  }
  if (!quitting) refresh();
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

$("window-go").addEventListener("click", async () => {
  if (quitting || pairSubmitting || busy()) return;
  connectError = null;
  pairSubmitting = true;
  render();
  try {
    await api("connect/window", { again: connectAgain });
  } catch (e) {
    if (quitting) return;
    connectError = e.message;
  } finally {
    pairSubmitting = false;
  }
  if (quitting) return;
  refresh();
});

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

$("connect-clipboard").addEventListener("click", async () => {
  if (quitting || busy()) return;
  connectError = null;
  try {
    if (!navigator.clipboard || !navigator.clipboard.readText) {
      throw new Error("This browser doesn't allow direct clipboard paste. Paste into the box above and press Connect.");
    }
    const text = (await navigator.clipboard.readText()).trim();
    if (!text) throw new Error("Your clipboard is empty. Copy the request in DevTools first, then try again.");
    $("connect-paste").value = text;
    await api("connect", { signin: text, again: connectAgain });
  } catch (e) {
    if (quitting) return;
    connectError = e.message || "Couldn't read the clipboard. Paste into the box above and press Connect.";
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
  i.addEventListener("change", () => {
    syncPresetHighlight("");
    schedulePreview();
  });
}
$("older-than").addEventListener("change", () => {
  $("older-than-custom").hidden = $("older-than").value !== "custom";
  syncPresetHighlight("");
  schedulePreview();
});
for (const ev of ["input", "change"]) {
  $("older-than-custom").addEventListener(ev, () => { syncPresetHighlight(""); schedulePreview(); });
  $("limit").addEventListener(ev, () => { syncPresetHighlight(""); schedulePreview(); });
  $("save-to").addEventListener(ev, () => { syncPresetHighlight(""); schedulePreview(); });
}
$("limit-5").addEventListener("click", () => {
  $("limit").value = "5";
  syncPresetHighlight("");
  schedulePreview();
});
$("conv-mode").addEventListener("change", () => {
  updateConvSummary();
  renderSpaceConvs();
  schedulePreview();
});
for (const ev of ["input", "search"]) {
  $("conv-search").addEventListener(ev, renderSkipList);
}
$("conv-clear").addEventListener("click", () => {
  selectedConvs.clear();
  renderSkipList();
  renderSpaceConvs();
  schedulePreview();
});

$("delete-go").addEventListener("click", () => {
  $("confirm-what").textContent = plural(previewCount, "message", "messages");
  $("confirm-word").value = "";
  $("confirm-go").disabled = true;
  $("confirm").returnValue = "";
  $("confirm").showModal();
  $("confirm-word").focus();
});
$("confirm-cancel").addEventListener("click", () => {
  $("confirm").close("cancel");
});
$("confirm").querySelector("form").addEventListener("submit", (e) => {
  e.preventDefault();
  if ($("confirm-word").value.trim().toLowerCase() !== "delete") return;
  $("confirm").close("ok");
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
  clearTimeout(usbPreviewTimer);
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
