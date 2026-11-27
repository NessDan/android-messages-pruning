"use strict";

// The key that lets this page talk to msgprune. It arrives in the address msgprune opened
// (#k=...), is kept for this tab only, and is taken out of the address bar.
const key = (() => {
  const m = location.hash.match(/k=([0-9a-f]+)/);
  if (m) {
    try { sessionStorage.setItem("msgprune-key", m[1]); } catch (_) { /* private mode: keep it in memory */ }
    history.replaceState(null, "", location.pathname);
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

function size(n, rough) {
  const units = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  while (n >= 1000 && i < units.length - 1) { n /= 1000; i++; }
  const num = i === 0 ? String(n) : n < 100 ? n.toFixed(1) : String(Math.round(n));
  return (rough ? "≈ " : "") + num + " " + units[i];
}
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

async function refresh() {
  try {
    state = await api("state");
  } catch (e) {
    if (e.status === 403) {
      showAlert("This page isn't from the msgprune that's running now. Open the address msgprune printed in its window.");
    } else {
      showAlert("msgprune isn't answering. Is its window still open? (Start it again if you closed it.)");
    }
    return;
  }
  render();
}

function busy() { return !!(state && state.job && state.job.running); }

function render() {
  const s = state;
  const job = s.job;
  showAlert(actionError || (job && !job.running && job.kind !== "pair" && job.error) || "");
  $("data-dir").textContent = s.dataDir;
  $("login-link").href = s.loginURL;

  const pill = $("connection");
  pill.className = "pill";
  if (s.connection === "demo") { pill.textContent = "Demo phone"; pill.classList.add("ok"); }
  else if (s.connection === "paired") { pill.textContent = "Phone connected"; pill.classList.add("ok"); }
  else if (s.connection === "signin-ended") { pill.textContent = "Sign-in needs a fresh copy"; pill.classList.add("warn"); }
  else { pill.textContent = "Not connected"; }

  const notices = $("notices");
  notices.replaceChildren(...(s.notices || []).slice(-3).map((n) => el("li", { text: n.msg })));

  renderConnect(s);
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

function renderConnect(s) {
  const job = s.job && s.job.kind === "pair" && s.job.running ? s.job : null;
  const connected = s.connection === "paired" || s.connection === "demo";
  $("connect-demo").hidden = s.connection !== "demo";
  $("connect-done").hidden = s.connection !== "paired" || !!job || connectAgain;
  $("connect-form").hidden = !!job || s.connection === "demo" || (connected && !connectAgain);
  $("connect-intro").textContent = s.connection === "signin-ended"
    ? "msgprune is still paired with your phone; it just needs a fresh copy of your Google sign-in. No emoji this time."
    : "msgprune connects the way Messages for Web does, through your Google account. You copy one request from your browser, then tap an emoji on your phone.";
  $("connect-job").hidden = !job;
  $("connect-go").disabled = busy();
  // A pairing that just failed: say so right here, with the paste kept for another try.
  const last = s.job && s.job.kind === "pair" && !s.job.running ? s.job : null;
  const failed = connectError || (last && last.error && !connected
    ? `That didn't work: ${last.error.replace(/[.!?]?$/, ".")} Your copied sign-in is still in the box, so press Connect to try again.` : "");
  $("connect-error").textContent = failed;
  $("connect-error").hidden = !failed;
  if (job) {
    $("connect-line").textContent = job.line || "Working…";
    $("emoji").hidden = !job.emoji;
    $("emoji").textContent = job.emoji || "";
    $("emoji-help").hidden = !job.emoji;
  }
  $("scan").classList.toggle("inactive", !connected && !s.scan);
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
      `${plural(sc.onPhone.count, "message", "messages")} with photos, videos or files (${size(sc.onPhone.bytes, sc.estimated)}).`;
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
  const lines = [`Deleted ${plural(r.deleted, "message", "messages")} (${size(r.bytes, r.estimated)}).` +
    " No message with text was touched."];
  if (r.checkedBy === "notices") {
    lines.push(r.unconfirmed ? `The phone confirmed ${count(r.confirmed)}; ${count(r.unconfirmed)} weren't confirmed yet.`
      : "The phone confirmed every deletion.");
  }
  if (r.failed) lines.push(`${plural(r.failed, "message", "messages")} couldn't be deleted, most likely because they were already gone.`);
  if (job.stopped) lines.push("Stopped early: delete again to carry on.");
  if (r.journal) lines.push("A record of what was deleted is in " + r.journal + ".");
  box.replaceChildren(...lines.map((t) => el("p", { text: t })));
}

let signInShown = false;

function renderSignIn(s) {
  const d = $("signin");
  if (s.signIn && !d.open) {
    $("signin-paste").value = "";
    $("signin-error").hidden = true;
    d.showModal();
    signInShown = true;
  } else if (!s.signIn && d.open && signInShown) {
    d.close();
  }
}

// ----- report -------------------------------------------------------------------------------------

async function loadReport() {
  reportFor = state.scan.when;
  try {
    report = await api("report");
  } catch (e) {
    showAlert(e.message);
    return;
  }
  renderReport();
  renderSkipList();
  schedulePreview();
}

function bars(box, rows, label) {
  const max = Math.max(1, ...rows.map((r) => r.bytes));
  box.replaceChildren(...rows.map((r) => {
    const fill = el("div", { class: "fill" });
    fill.style.width = (100 * r.bytes / max).toFixed(1) + "%";
    return el("div", { class: "bar" }, el("span", { text: label(r) }), el("div", { class: "track" }, fill),
      el("span", { class: "val", text: size(r.bytes, report.estimated) }));
  }));
}

function renderReport() {
  const r = report;
  if (!r || !r.onPhone) return;
  const total = (num, what) => el("div", { class: "total" }, el("div", { class: "num", text: num }), el("div", { class: "what", text: what }));
  $("space-totals").replaceChildren(
    total(size(r.onPhone.bytes, r.estimated), `in ${plural(r.onPhone.count, "message", "messages")} with photos, videos or files`),
    total(size(r.deletable.bytes, r.estimated), "in messages that are just a photo, video or file: these can go"),
    total(size(r.withText.bytes, r.estimated), "in messages that also have text: always kept"));
  const est = $("space-estimate");
  est.hidden = !r.estimated;
  est.textContent = `≈ Google reports sizes only for recent attachments: ${count(r.exact)} sizes are exact, the rest are ` +
    `estimates. Photos are estimated from their dimensions, which works well. ${count(r.guessed)} videos and files are ` +
    "only a rough guess, and videos are often much bigger than guessed. Counts are always exact.";
  bars($("space-kinds"), r.byKind, (k) => `${k.label} (${count(k.count)})`);
  bars($("space-years"), r.byYear, (y) => String(y.year));
  const t = $("space-convs");
  t.replaceChildren(el("tr", {}, el("th", { text: "Conversation" }), el("th", { class: "n", text: "Messages" }),
    el("th", { class: "n", text: "Size" })),
    ...r.convs.slice(0, 15).map((c) => el("tr", {}, el("td", { text: c.name + (c.group ? " (group)" : "") }),
      el("td", { class: "n", text: count(c.count) }), el("td", { class: "n", text: size(c.bytes, r.estimated) }))));
}

// ----- clean up -----------------------------------------------------------------------------------

const skipped = new Set();

function renderSkipList() {
  const box = $("skip-list");
  box.replaceChildren(...(report.convs || []).map((c) => {
    const cb = el("input", { type: "checkbox", value: c.id });
    cb.checked = skipped.has(c.id);
    cb.addEventListener("change", () => {
      if (cb.checked) skipped.add(c.id); else skipped.delete(c.id);
      $("skip-count").textContent = skipped.size ? `(${skipped.size})` : "";
      schedulePreview();
    });
    return el("label", { class: "check" }, cb, el("span", { text: `${c.name} · ${size(c.bytes, report.estimated)}` }));
  }));
}

function filters() {
  return {
    kinds: [...document.querySelectorAll("input[name=kind]:checked")].map((i) => i.value),
    olderThan: $("older-than").value,
    minSizeMB: Number($("min-size").value),
    skip: [...skipped],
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
  if (!state || !state.scan) return;
  const seq = ++previewSeq;
  const box = $("preview");
  const f = filters();
  if (!f.kinds.length) {
    previewCount = 0;
    box.replaceChildren(el("p", { text: "Pick at least one kind of attachment." }));
    $("delete-go").disabled = true;
    return;
  }
  let p;
  try {
    p = await api("preview", f);
  } catch (e) {
    box.replaceChildren(el("p", { class: "error", text: e.message }));
    return;
  }
  if (seq !== previewSeq) return;
  previewCount = p.count;
  const go = $("delete-go");
  go.disabled = busy() || !p.count;
  if (!p.count) {
    go.textContent = "Delete";
    box.replaceChildren(el("p", { class: "big", text: "Nothing matches." }),
      el("p", { class: "hint", text: "Try more kinds, an older cut-off, or a smaller minimum size." }));
    return;
  }
  go.textContent = `Delete ${plural(p.count, "message", "messages")}`;
  const kinds = p.byKind.map((k) => `${count(k.count)} ${k.label.toLowerCase()}`).join(", ");
  const parts = [
    el("p", { class: "big", text: `${plural(p.count, "message", "messages")}, ${size(p.bytes, p.estimated)}` }),
    el("p", { text: `${kinds}, from ${day(p.first)} to ${day(p.last)}.` }),
  ];
  if (p.convs.length) {
    parts.push(el("p", { class: "hint", text: "Most from: " +
      p.convs.slice(0, 5).map((c) => `${c.name} (${count(c.count)})`).join(", ") + "." }));
  }
  box.replaceChildren(...parts);
}

// ----- actions ------------------------------------------------------------------------------------

async function act(fn) {
  actionError = "";
  try {
    await fn();
  } catch (e) {
    actionError = e.message;
  }
  refresh();
}

let connectError = ""; // why the Connect button didn't start, shown in the connect card

$("connect-go").addEventListener("click", async () => {
  connectError = "";
  const text = $("connect-paste").value.trim();
  try {
    if (!text) throw new Error("Paste the copied request first.");
    await api("connect", { signin: text, again: connectAgain });
  } catch (e) {
    connectError = e.message;
  }
  refresh();
});
$("connect-again").addEventListener("click", () => { connectAgain = true; render(); });

$("scan-go").addEventListener("click", () => act(() => api("scan", { refresh: $("scan-refresh").checked })));

for (const b of document.querySelectorAll("[data-stop]")) b.addEventListener("click", () => act(() => api("stop", {})));

for (const i of document.querySelectorAll("input[name=kind], #older-than, #min-size")) i.addEventListener("change", schedulePreview);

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

$("signin").addEventListener("close", () => {
  const d = $("signin");
  signInShown = false;
  if (d.returnValue === "ok") {
    act(async () => {
      try {
        await api("signin", { signin: $("signin-paste").value.trim() });
      } catch (e) {
        // Ask again, with the reason.
        d.showModal();
        signInShown = true;
        $("signin-error").textContent = e.message;
        $("signin-error").hidden = false;
      }
    });
  } else if (d.returnValue === "stop") {
    act(() => api("stop", {}));
  }
});

$("quit").addEventListener("click", () => act(async () => {
  if (busy() && !confirm("msgprune is still working. Stop it and quit? (A scan or deletion keeps its place.)")) return;
  await api("quit", {});
  quitting = true;
  clearTimeout(timer);
  document.body.replaceChildren(el("main", {}, el("section", { class: "card" },
    el("h2", { text: "msgprune has stopped" }), el("p", { text: "You can close this tab. Run msgprune again whenever you like." }))));
}));

// Poll quickly while something runs, slowly otherwise.
let timer = 0;
let quitting = false;
function loop() {
  if (quitting) return;
  refresh().finally(() => { if (!quitting) timer = setTimeout(loop, busy() ? 700 : 2500); });
}
loop();
