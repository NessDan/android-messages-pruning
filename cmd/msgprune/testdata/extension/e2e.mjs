// Offline end-to-end tests in headless Chrome for msgprune's Web App and MV3 extension.
//
//   node cmd/msgprune/testdata/extension/e2e.mjs [--shots docs/images]
//
// Uses --fake-backend --fake-config and --demo so 100% of checks run deterministically offline
// without contacting live Google servers. Needs Node 22+, Go and Chrome/Chromium.
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import http from "node:http";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

import { open as unlock } from "./fake-chrome.mjs";

const repo = resolve(dirname(fileURLToPath(import.meta.url)), "../../../..");
const shots = process.argv.includes("--shots") ? resolve(process.argv[process.argv.indexOf("--shots") + 1]) : "";

function findChrome() {
  const candidates = [
    process.env.CHROME,
    "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
    "/Applications/Chromium.app/Contents/MacOS/Chromium",
    "/usr/bin/google-chrome",
    "/usr/bin/google-chrome-stable",
    "/usr/bin/chromium",
    "/usr/bin/chromium-browser",
  ];
  if (process.platform === "win32") {
    for (const root of [
      process.env.PROGRAMFILES,
      process.env["PROGRAMFILES(X86)"],
      process.env.LOCALAPPDATA,
      process.env.ProgramW6432,
    ]) {
      if (root) {
        candidates.push(join(root, "Google", "Chrome", "Application", "chrome.exe"));
        candidates.push(join(root, "Chromium", "Application", "chrome.exe"));
      }
    }
  }
  for (const p of candidates) {
    if (p && existsSync(p)) return p;
  }
  if (process.platform === "win32") {
    const r = spawnSync("where.exe", ["chrome.exe"], { encoding: "utf8" });
    if (r.status === 0 && r.stdout.trim()) {
      const first = r.stdout.trim().split(/\r?\n/)[0].trim();
      if (first && existsSync(first)) return first;
    }
    return "";
  }
  for (const name of ["google-chrome", "google-chrome-stable", "chromium", "chromium-browser"]) {
    const r = spawnSync("which", [name], { encoding: "utf8" });
    if (r.status === 0 && r.stdout.trim()) return r.stdout.trim();
  }
  return "";
}

const chromePath = findChrome();
if (!chromePath) throw new Error("Chrome not found; set CHROME=/path/to/chrome");

const made = {
  SID: "sid-made-up",
  HSID: "hsid-made-up",
  SSID: "ssid-made-up",
  APISID: "apisid-made-up",
  SAPISID: "sapisid-made-up",
  OSID: "osid-made-up",
  "__Secure-1PSIDTS": "ts-made-up-1",
};
const cookieHeader = (sid = "sid-made-up") =>
  `Cookie: SID=${sid}; HSID=${made.HSID}; SSID=${made.SSID}; APISID=${made.APISID}; SAPISID=${made.SAPISID}; OSID=${made.OSID}; __Secure-1PSIDTS=${made["__Secure-1PSIDTS"]}`;

const sleep = (ms) => new Promise((done) => setTimeout(done, ms));
const tmp = mkdtempSync(join(tmpdir(), "msgprune-e2e-"));
const cleanups = [() => rmSync(tmp, { recursive: true, force: true, maxRetries: 5 })];
const step = (text) => console.log("• " + text);

async function until(what, check, ms = 20000) {
  const end = Date.now() + ms;
  for (;;) {
    const got = await check();
    if (got) return got;
    if (Date.now() > end) throw new Error("timed out waiting for " + what);
    await sleep(100);
  }
}

// ----- msgprune's app -----------------------------------------------------------------------------

function findGo() {
  const probe = spawnSync("go", ["version"], { stdio: ["ignore", "pipe", "ignore"] });
  if (probe.status === 0) return "go";
  const candidates = [];
  if (process.platform === "win32") {
    const userProfile = process.env.USERPROFILE || process.env.HOME;
    if (userProfile) {
      const sdkDir = join(userProfile, "sdk");
      if (existsSync(sdkDir)) {
        try {
          for (const entry of readdirSync(sdkDir).sort().reverse()) {
            candidates.push(join(sdkDir, entry, "go", "bin", "go.exe"));
            candidates.push(join(sdkDir, entry, "bin", "go.exe"));
          }
        } catch (_) {}
      }
    }
    if (process.env.PROGRAMFILES) {
      candidates.push(join(process.env.PROGRAMFILES, "Go", "bin", "go.exe"));
    }
    candidates.push("C:\\Go\\bin\\go.exe");
  } else {
    candidates.push("/usr/local/go/bin/go", "/opt/homebrew/bin/go");
  }
  return candidates.find((p) => p && existsSync(p)) || "go";
}

const bin = join(tmp, process.platform === "win32" ? "msgprune.exe" : "msgprune");
let built = false;

async function startApp({ dataDir, demo = false, fakeBackend = false, fakeConfig = null } = {}) {
  if (!built) {
    const res = spawnSync(findGo(), ["build", "-o", bin, "./cmd/msgprune"], { cwd: repo, stdio: "inherit" });
    assert.equal(res.status, 0, "go build failed");
    built = true;
  }
  const home = dataDir || mkdtempSync(join(tmp, "home-"));
  mkdirSync(home, { recursive: true });
  const appData = join(home, "AppData", "Roaming");
  const localAppData = join(home, "AppData", "Local");
  mkdirSync(join(home, ".config"), { recursive: true });
  mkdirSync(appData, { recursive: true });
  mkdirSync(localAppData, { recursive: true });
  const env = { ...process.env };
  for (const k of Object.keys(env)) {
    const up = k.toUpperCase();
    if (up === "APPDATA" || up === "LOCALAPPDATA" || up === "HOME" || up === "USERPROFILE") {
      delete env[k];
    }
  }
  env.HOME = home;
  env.USERPROFILE = home;
  env.XDG_CONFIG_HOME = join(home, ".config");
  env.APPDATA = appData;
  env.LOCALAPPDATA = localAppData;
  const args = ["app", "--no-browser"];
  if (demo) args.push("--demo");
  if (fakeBackend) args.push("--fake-backend");
  if (fakeConfig) {
    const cfgPath = join(home, "fake-config.json");
    writeFileSync(cfgPath, JSON.stringify(fakeConfig));
    args.push("--fake-config", cfgPath);
  }
  const proc = spawn(bin, args, { env, stdio: ["ignore", "pipe", "pipe"] });
  cleanups.push(() => { try { proc.kill(); } catch (_) {} });
  let out = "";
  let errOut = "";
  proc.stdout.on("data", (d) => { out += d.toString("utf8"); });
  proc.stderr.on("data", (d) => { errOut += d.toString("utf8"); });
  let match;
  try {
    match = await until("the app's address", () => out.match(/(http:\/\/127\.0\.0\.1:\d+)\/#k=([0-9a-f]+)/));
  } catch (e) {
    throw new Error(`${e.message}\nstdout:\n${out}\nstderr:\n${errOut}`);
  }
  const [, base, key] = match;
  const api = async (path, body) => {
    const res = await fetch(base + "/api/" + path, {
      method: body !== undefined ? "POST" : "GET",
      headers: { "X-Msgprune-Key": key, "Content-Type": "application/json" },
      body: body !== undefined ? JSON.stringify(body) : undefined,
    });
    return res.json();
  };
  const stop = () => new Promise((done) => {
    if (proc.exitCode !== null || proc.signalCode !== null) { done(); return; }
    proc.once("exit", done);
    proc.kill();
  });
  return { base, key, api, stop, port: Number(new URL(base).port), home, stderr: () => errOut };
}

// ----- Chrome, over its debugging pipe ------------------------------------------------------------

function startChrome() {
  const proc = spawn(chromePath, [
    "--headless=new",
    "--remote-debugging-pipe",
    "--enable-unsafe-extension-debugging",
    "--no-sandbox",
    "--disable-dev-shm-usage",
    "--user-data-dir=" + join(tmp, "profile"),
    "--no-first-run",
    "--no-default-browser-check",
    "--disable-gpu",
    "--window-size=1000,900",
    "about:blank",
  ], { stdio: ["ignore", "ignore", "ignore", "pipe", "pipe"] });
  cleanups.push(() => { try { proc.kill(); } catch (_) {} });

  const waiting = new Map();
  const listeners = new Map();
  let next = 1;
  let buf = Buffer.alloc(0);

  proc.stdio[4].on("data", (chunk) => {
    buf = Buffer.concat([buf, chunk]);
    for (let end; (end = buf.indexOf(0)) >= 0;) {
      const msg = JSON.parse(buf.subarray(0, end).toString("utf8"));
      buf = buf.subarray(end + 1);
      if (msg.id) {
        const w = waiting.get(msg.id);
        if (!w) continue;
        waiting.delete(msg.id);
        if (msg.error) w.reject(new Error(`${w.method}: ${msg.error.message}`));
        else w.resolve(msg.result);
      } else if (msg.sessionId) {
        const fn = listeners.get(msg.sessionId);
        if (fn) fn(msg.method, msg.params);
      }
    }
  });

  const send = (method, params = {}, sessionId) => new Promise((resolve, reject) => {
    const id = next++;
    waiting.set(id, { resolve, reject, method });
    proc.stdio[3].write(JSON.stringify({ id, method, params, sessionId }) + "\0");
  });

  const tab = async (targetId) => {
    const { sessionId } = await send("Target.attachToTarget", { targetId, flatten: true });
    const pageErrors = [];
    const dialogs = [];
    const extraListeners = [];
    listeners.set(sessionId, (method, params) => {
      if (method === "Runtime.exceptionThrown") {
        const d = params.exceptionDetails;
        pageErrors.push(d.exception?.description || d.text || "unknown page error");
      } else if (method === "Page.javascriptDialogOpening") {
        dialogs.push(params.message);
        send("Page.handleJavaScriptDialog", { accept: true }, sessionId).catch(() => {});
      }
      for (const fn of extraListeners) fn(method, params);
    });
    await send("Runtime.enable", {}, sessionId);
    await send("Page.enable", {}, sessionId);

    const run = async (expression) => {
      const r = await send("Runtime.evaluate", { expression, awaitPromise: true, returnByValue: true }, sessionId);
      if (r.exceptionDetails) throw new Error("in the page: " + (r.exceptionDetails.exception?.description || r.exceptionDetails.text));
      return r.result.value;
    };
    const shot = async (name, width, height, upTo) => {
      if (!shots) return;
      await send("Emulation.setEmulatedMedia", { features: [{ name: "prefers-color-scheme", value: "light" }] }, sessionId);
      await send("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: 2, mobile: false }, sessionId);
      await sleep(300);
      const bottom = upTo ? await run(`Math.ceil(document.querySelector(${JSON.stringify(upTo)}).getBoundingClientRect().bottom + scrollY) + 16`) : height;
      const { data } = await send("Page.captureScreenshot", {
        format: "png",
        captureBeyondViewport: true,
        clip: { x: 0, y: 0, width, height: bottom, scale: 1 },
      }, sessionId);
      mkdirSync(shots, { recursive: true });
      writeFileSync(join(shots, name), Buffer.from(data, "base64"));
      await send("Emulation.clearDeviceMetricsOverride", {}, sessionId);
    };
    const assertNoErrors = () => assert.deepEqual(pageErrors, [], "unexpected uncaught JS errors in page");
    const onEvent = (fn) => extraListeners.push(fn);
    return { targetId, sessionId, run, shot, front: () => send("Target.activateTarget", { targetId }), pageErrors, dialogs, assertNoErrors, onEvent };
  };

  const open = async (url) => tab((await send("Target.createTarget", { url })).targetId);
  const find = async (prefix) => {
    const { targetInfos } = await send("Target.getTargets");
    return targetInfos.find((t) => t.url.startsWith(prefix));
  };
  return { send, open, tab, find };
}

const askFrom = (page, id, msg) => page.run(`new Promise((done) => {
  if (!window.chrome || !chrome.runtime || !chrome.runtime.sendMessage) return done("no way to reach extensions");
  chrome.runtime.sendMessage(${JSON.stringify(id)}, ${JSON.stringify(msg)}, (a) => { void chrome.runtime.lastError; done(a || "no answer"); });
})`);
const text = (page, id) => page.run(`(() => { const e = document.getElementById(${JSON.stringify(id)});
  return !e || e.hidden || e.closest("[hidden]") ? null : e.textContent.replace(/\\s+/g, " ").trim(); })()`);
const click = (page, id) => page.run(`document.getElementById(${JSON.stringify(id)}).click()`);
const setVal = (page, id, val) => page.run(`(() => {
  const e = document.getElementById(${JSON.stringify(id)});
  e.value = ${JSON.stringify(val)};
  e.dispatchEvent(new Event("input", { bubbles: true }));
  e.dispatchEvent(new Event("change", { bubbles: true }));
})()`);

async function allow(chrome, id) {
  const question = await chrome.tab((await until("the extension's question", () => chrome.find(`chrome-extension://${id}/approve.html`))).targetId);
  await until("the Allow button", () => question.run(`!!document.getElementById("allow") && !document.getElementById("allow").disabled`));
  return question;
}

// ----- Suite 1: Offline FakeBackend + Extension + Full Web UI Flow --------------------------------

async function runFakeBackendSuite(chrome) {
  step("Suite 1: starting offline --fake-backend app (unpaired)");
  const home = mkdtempSync(join(tmp, "fake-home-"));
  const backupDir = join(tmp, "fake-backup");
  const app = await startApp({
    dataDir: home,
    fakeBackend: true,
    fakeConfig: {
      emoji: "🐙",
      confirmDelayMs: 1200,
      account: "alice@example.com",
      rejectedCookies: { bad: true, "bad-mismatch": true },
      accountByCookie: { "other-account-sid": "other@example.com" },
      failMessagesAfter: 5,
      messagesErr: "sign_in_ended",
      fastTimers: true,
    },
  });
  const state = await app.api("state");
  assert.equal(state.connection, "none");
  const [id] = state.extension.ids;
  const key = Buffer.from(JSON.parse(readFileSync(join(state.extension.path, "install.json"), "utf8")).key, "base64");
  assert.equal(key.length, 32, "msgprune wrote the extension's folder, with a key");
  const signIn = { type: "signin", app: state.instance };

  step("loading unpacked extension and verifying ID & Google cookies");
  const loaded = await chrome.send("Extensions.loadUnpacked", { path: state.extension.path });
  assert.equal(loaded.id, id, "Chrome gives the extension the ID msgprune expects");
  const cookie = (name, domain, more, val = made[name]) => ({ name, value: val, domain, path: "/", ...more });
  await chrome.send("Storage.setCookies", { cookies: [
    cookie("SID", ".google.com", {}),
    cookie("HSID", ".google.com", { httpOnly: true }),
    cookie("SSID", ".google.com", { httpOnly: true, secure: true }),
    cookie("APISID", ".google.com", {}),
    cookie("SAPISID", ".google.com", { secure: true }),
    cookie("__Secure-1PSIDTS", ".google.com", { httpOnly: true, secure: true }),
    { name: "NID", value: "not-msgprunes-business", domain: ".google.com", path: "/", secure: true, httpOnly: true },
    { name: "OSID", value: "mail-osid", domain: "mail.google.com", path: "/", secure: true, httpOnly: true },
  ] });

  step("stranger origin cannot access extension or trigger approval");
  const other = http.createServer((req, res) => res.end("<!doctype html><title>another page</title>")).listen(0, "127.0.0.1");
  cleanups.push(() => other.close());
  await until("the other page's server", () => other.listening);
  const stranger = await chrome.open(`http://127.0.0.1:${other.address().port}/`);
  const hello = await askFrom(stranger, id, { type: "hello" });
  assert.match(hello.nonce, /^[0-9a-f]{24}$/);
  assert.deepEqual(await askFrom(stranger, id, { type: "prove", app: state.instance, proof: "0".repeat(64) }), { ok: false, reason: "not-mine" });
  assert.deepEqual(await askFrom(stranger, id, { ...signIn, ask: true }), { ok: false, reason: "who" });
  assert.equal(await chrome.find(`chrome-extension://${id}/approve.html`), undefined);

  step("opening localhost URL redirects to 127.0.0.1 preserving query string & #k=");
  const page = await chrome.open(`http://localhost:${app.port}/?from=test#k=${app.key}`);
  await until("redirect to 127.0.0.1", () => page.run(`location.hostname === "127.0.0.1"`));
  assert.equal(await page.run(`location.search`), "?from=test");
  assert.equal(await page.run(`sessionStorage.getItem("msgprune-key")`), app.key);
  await until("the Connect button", () => text(page, "helper-go"));
  assert.match(await text(page, "connect-intro"), /allow the extension/);
  assert.equal(await text(page, "helper-setup"), null);
  assert.deepEqual(await askFrom(page, id, signIn), { ok: false, reason: "not-allowed" });
  await page.shot("app-connect.png", 980, 700, "#connect");

  step("extension approval, missing OSID error, rejected SID error, then emoji pairing");
  await click(page, "helper-go");
  const question = await allow(chrome, id);
  assert.equal(await text(question, "where"), new URL(app.base).host);
  await question.shot("extension-question.png", 480, 400, "main");
  await click(question, "allow");
  await until("missing OSID error", async () => /isn't signed in to Google for Messages/.test(await text(page, "connect-error")));

  // Plant OSID with rejected SID ("bad") first.
  await chrome.send("Storage.setCookies", { cookies: [
    cookie("SID", ".google.com", {}, "bad"),
    cookie("OSID", "messages.google.com", { httpOnly: true, secure: true }),
  ] });
  await click(page, "helper-go");
  await until("rejected SID error in #connect-error", async () => /Google didn't recognise/.test(await text(page, "connect-error")));

  // Restore valid SID and verify sealed handover + emoji + paired state.
  await chrome.send("Storage.setCookies", { cookies: [cookie("SID", ".google.com", {}, made.SID)] });
  await click(page, "helper-go");
  assert.equal(await until("visible emoji 🐙", () => text(page, "emoji")), "🐙");
  const got = await askFrom(page, id, signIn);
  assert.deepEqual(Object.keys(got).sort(), ["ok", "print", "sealed"]);
  assert.doesNotMatch(JSON.stringify(got), /made-up/);
  assert.deepEqual((await unlock(key, new URL(app.base).origin, state.instance, got.sealed)).cookies, made);
  await until("paired connection", async () => (await app.api("state")).connection === "paired", 15000);
  assert.match(await until("connect-done banner", () => text(page, "connect-done")), /Connected\./);

  step("connectAgain failure surfaces in #connect-error (Feature 13 fix)");
  await click(page, "connect-again");
  await page.run(`document.getElementById("connect-form").open = true`);
  await setVal(page, "connect-paste", cookieHeader("bad"));
  await click(page, "connect-go");
  await until("connectAgain error visible", async () => /That didn't work:.*Google didn't recognise/.test(await text(page, "connect-error")));
  // Cancel connectAgain by reloading clean page (still paired).
  await page.run(`location.reload()`);
  await until("reloaded paired page", () => text(page, "connect-done"));

  step("extension popup Stop sharing & Don't allow");
  const popup = await chrome.open(`chrome-extension://${id}/popup.html`);
  await until("the popup list", () => popup.run(`document.querySelector("li span")?.textContent`));
  assert.equal(await popup.run(`chrome.tabs.query({}).then((tabs) => tabs.filter((t) => t.autoDiscardable === false).length)`), 1);
  await popup.run(`document.querySelector("li button").click()`);
  await until("sharing to stop", async () => (await askFrom(page, id, signIn)).reason === "not-allowed");
  await page.front();
  await sleep(150);
  await click(page, "keep-go");
  const denyQ = await allow(chrome, id);
  await click(denyQ, "deny");
  await until("Don't allow note", async () => /Don't allow/.test(await text(page, "keep-line")));

  step("mid-run ErrSignInEnded: rejected retry keeps dialog open without aborting job, valid retry recovers");
  // Set SID to "bad" so extension keepFresh auto-attempt fails and opens #signin dialog.
  await chrome.send("Storage.setCookies", { cookies: [cookie("SID", ".google.com", {}, "bad")] });
  await click(page, "scan-go");
  await until("mid-run #signin dialog opens", () => page.run(`document.getElementById("signin").open`));

  // Submit bad cookies -> dialog MUST stay open, keep paste, show error, and job MUST stay running.
  await setVal(page, "signin-paste", cookieHeader("bad"));
  await click(page, "signin-go");
  await until("mid-run signin error shown", async () => /Google didn't recognise/.test(await text(page, "signin-error")));
  assert.equal(await page.run(`document.getElementById("signin").open`), true, "#signin stays open on invalid retry");
  assert.match(await page.run(`document.getElementById("signin-paste").value`), /SID=bad/);
  assert.equal((await app.api("state")).job.running, true, "scan job must NOT abort on invalid retry");

  // Wrong-account retry also keeps dialog open without aborting job.
  await setVal(page, "signin-paste", cookieHeader("other-account-sid"));
  await click(page, "signin-go");
  await until("wrong-account error shown", async () => /different Google account|other@example\.com/.test(await text(page, "signin-error")));
  assert.equal(await page.run(`document.getElementById("signin").open`), true);
  assert.equal((await app.api("state")).job.running, true);

  // Valid retry recovers and scan completes all 45 DemoPhone conversations.
  await chrome.send("Storage.setCookies", { cookies: [cookie("SID", ".google.com", {}, made.SID)] });
  await setVal(page, "signin-paste", cookieHeader(made.SID));
  await click(page, "signin-go");
  await until("scan finishes after recovery", async () => {
    const s = await app.api("state");
    return s.job && !s.job.running && s.scan && s.scan.conversations === 45;
  }, 30000);
  await until("#clean card visible", () => text(page, "delete-go"));

  step("Feature 14 UI: full >30 conv search, Only/Skip, rich filters, #limit-5, #save-to, typed delete");
  await page.run(`document.getElementById("skip-box").open = true`);
  await until("all 45 conversations loaded in #skip-list", async () => {
    return (await page.run(`document.querySelectorAll("#skip-list input[type=checkbox]").length`)) === 45;
  });
  await setVal(page, "conv-search", "415");
  const matchCount = await page.run(`document.querySelectorAll("#skip-list input[type=checkbox]").length`);
  assert.equal(matchCount, 29, "all 29 (415) conversations beyond top-30 are searchable");
  await page.run(`document.querySelector("#skip-list input[type=checkbox]").click()`);
  assert.equal(await text(page, "skip-count"), "(1)");
  await setVal(page, "conv-search", "");
  assert.equal(await text(page, "skip-count"), "(1)", "selection persists across search");

  // Test Only mode.
  await setVal(page, "conv-mode", "only");
  await until("preview updates for only 1 conv", async () => /videos|photos/.test(await text(page, "preview")));
  await click(page, "conv-clear");
  await until("only mode with 0 picked prompts", async () => /Pick at least one conversation/.test(await text(page, "preview")));
  await setVal(page, "conv-mode", "skip");

  // Exercise rich filter controls + custom date + #limit-5 + #save-to.
  await page.run(`document.getElementById("skip-pinned").click()`);
  await setVal(page, "group-mode", "skip");
  await setVal(page, "direction", "received");
  await setVal(page, "protocol", "rcs");
  await setVal(page, "older-than", "custom");
  await setVal(page, "older-than-custom", "2026-01-01");
  await click(page, "limit-5");
  await setVal(page, "save-to", backupDir);
  await until("preview shows limit + backup", async () => {
    const p = await text(page, "preview");
    return p && /Limited to the oldest 5 messages/.test(p) && /Copies of 5 messages will be saved/.test(p);
  });

  await until("delete-go enabled", () => page.run(`!document.getElementById("delete-go").disabled`));
  await click(page, "delete-go");
  await until("confirm open", () => page.run(`document.getElementById("confirm").open`));
  await setVal(page, "confirm-word", "delete");
  await click(page, "confirm-go");
  await until("delete result with saved copies", async () => {
    const r = await text(page, "delete-result");
    return r && /Deleted 5 videos/.test(r) && /Copies saved: 5 files/.test(r);
  });
  const csvRows = readFileSync(join(backupDir, "index.csv"), "utf8").trim().split(/\r?\n/);
  assert.equal(csvRows.length, 6, "backup index.csv has header + 5 rows");

  step("squatter takes over port after #quit -> page stops cleanly with zero JS errors");
  await click(page, "quit");
  await until("quit confirmation screen", async () => /msgprune has stopped/.test(await page.run(`document.body.textContent`)));
  await app.stop();
  page.assertNoErrors();

  // Squatter check on the same port.
  const caught = [];
  const squatter = http.createServer((req, res) => {
    let body = "";
    req.on("data", (d) => { body += d; });
    req.on("end", () => { caught.push(req.method + " " + req.url + " " + body); res.statusCode = 500; res.end("{}"); });
  }).listen(app.port, "127.0.0.1");
  cleanups.push(() => squatter.close());
  assert.equal((await askFrom(page, id, signIn)).reason, "who");
  squatter.close();

  await runAlreadyGoneAndUnpairSuite(chrome, id);
  await otherFolder(chrome, id, state.extension.path);
}

// ----- Suite 1b: alreadyGone + missingKey BackupPlan warning + Unpair ---------------------------

async function runAlreadyGoneAndUnpairSuite(chrome, id) {
  step("Suite 1b: alreadyGone + missingKey BackupPlan warning + Unpair");
  const home = mkdtempSync(join(tmp, "gone-home-"));
  const backupDir = join(tmp, "gone-backup");
  const app = await startApp({
    dataDir: home,
    fakeBackend: true,
    fakeConfig: {
      account: "alice@example.com",
      fastTimers: true,
      alreadyGoneMsgIds: ["m-gone"],
      missingKeyMsgIds: ["m-nokey"],
      convs: [{ id: "c1", name: "Alice" }],
      msgs: [
        {
          id: "m-gone",
          conv: "c1",
          time: "2023-01-01T12:00:00Z",
          on_phone: true,
          kind: "rcs",
          media: [{ id: "med1", key: "AQ==", mime: "video/mp4", size: 1024 }],
        },
        {
          id: "m-nokey",
          conv: "c1",
          time: "2023-01-02T12:00:00Z",
          on_phone: true,
          kind: "rcs",
          media: [{ id: "med2", key: "AQ==", mime: "video/mp4", size: 2048 }],
        },
      ],
    },
  });
  const page = await chrome.open(`${app.base}/#k=${app.key}`);
  await until("Connect ready", () => text(page, "connect-go"));
  await page.run(`document.getElementById("connect-form").open = true`);
  await setVal(page, "connect-paste", cookieHeader(made.SID));
  await click(page, "connect-go");
  await until("paired", async () => (await app.api("state")).connection === "paired");
  await until("scan-go enabled", () => page.run(`!document.getElementById("scan-go").disabled`));
  await click(page, "scan-go");
  await until("scan done", async () => {
    const s = await app.api("state");
    return s.job && !s.job.running && s.scan?.deletable?.count === 2;
  });

  await setVal(page, "save-to", backupDir);
  await until("missing-key warning in #preview", async () => /1 message is missing a download key/.test(await text(page, "preview")));

  // Clear save-to so deletion proceeds on both m-gone and m-nokey without failing download on m-nokey.
  await setVal(page, "save-to", "");
  await until("preview ready without backup warning", async () => {
    const p = await text(page, "preview");
    return p && !/missing a download key/.test(p);
  });
  await until("delete-go enabled", () => page.run(`!document.getElementById("delete-go").disabled`));
  await click(page, "delete-go");
  await until("confirm open", () => page.run(`document.getElementById("confirm").open`));
  await setVal(page, "confirm-word", "delete");
  await click(page, "confirm-go");
  await until("alreadyGone shown in #delete-result", async () => {
    const r = await text(page, "delete-result");
    return r && /1 message was already gone/.test(r) && /Deleted 1 of 2 messages/.test(r);
  });

  // Unpair via UI dialog.
  await click(page, "unpair");
  await until("unpair dialog open", () => page.run(`document.getElementById("unpair-dialog").open`));
  await click(page, "unpair-go");
  await until("connection returns to none after unpair", async () => (await app.api("state")).connection === "none");
  await until("connect-done hidden after unpair", async () => (await text(page, "connect-done")) === null);

  await click(page, "quit");
  await until("quit screen", async () => /msgprune has stopped/.test(await page.run(`document.body.textContent`)));
  await app.stop();
  page.assertNoErrors();
}

// ----- Extension key mismatch check ---------------------------------------------------------------

async function otherFolder(chrome, id, folder) {
  step("Suite 1c: extension with another install.json key is rejected");
  const app = await startApp({ fakeBackend: true });
  writeFileSync(join(folder, "install.json"), JSON.stringify({ key: Buffer.alloc(32, 9).toString("base64") }));
  const state = await app.api("state");
  const page = await chrome.open(`${app.base}/#k=${app.key}`);
  assert.match(await until("the page's explanation", () => text(page, "helper-setup-error")), /not the one from this msgprune's folder/);
  assert.deepEqual(await askFrom(page, id, { type: "signin", app: state.instance, ask: true }), { ok: false, reason: "who" });
  assert.equal(await chrome.find(`chrome-extension://${id}/approve.html`), undefined);
  await click(page, "quit");
  await app.stop();
  page.assertNoErrors();
}

// ----- Suite 2: --demo Full Interactive Web UI Flow -----------------------------------------------

async function runDemoSuite(chrome) {
  step("Suite 2: starting --demo Web UI flow");
  const demoBackupDir = join(tmp, "demo-backup");
  const app = await startApp({ demo: true });
  const page = await chrome.open(`${app.base}/#k=${app.key}`);
  await until("demo banner", () => text(page, "connect-demo"));
  await until("scan-go enabled", () => page.run(`!document.getElementById("scan-go").disabled`));
  await click(page, "scan-go");
  await until("demo scan completes", async () => {
    const s = await app.api("state");
    return s.job && !s.job.running && s.scan && s.scan.conversations === 45;
  }, 30000);
  await until("#space charts rendered", () => text(page, "space-totals"));
  assert.equal(await page.run(`document.querySelectorAll("#space-convs tr").length`), 16, "header + top 15 convs");

  // Verify >30 search in --demo too.
  await page.run(`document.getElementById("skip-box").open = true`);
  await until("all 45 demo conversations in #skip-list", async () => {
    return (await page.run(`document.querySelectorAll("#skip-list input[type=checkbox]").length`)) === 45;
  });
  await setVal(page, "conv-search", "415");
  assert.equal(await page.run(`document.querySelectorAll("#skip-list input[type=checkbox]").length`), 29);
  await setVal(page, "conv-search", "");

  await click(page, "limit-5");
  await setVal(page, "save-to", demoBackupDir);
  await until("demo preview shows limit + backup", async () => {
    const p = await text(page, "preview");
    return p && /Limited to the oldest 5 messages/.test(p) && /Copies of 5 messages will be saved/.test(p);
  });

  await until("delete-go enabled", () => page.run(`!document.getElementById("delete-go").disabled`));
  await click(page, "delete-go");
  await until("confirm open", () => page.run(`document.getElementById("confirm").open`));
  await setVal(page, "confirm-word", "delete");
  await click(page, "confirm-go");
  await until("demo delete completes", async () => {
    const r = await text(page, "delete-result");
    return r && /Deleted 5 videos/.test(r) && /Copies saved: 5 files/.test(r);
  }, 30000);

  const csv = readFileSync(join(demoBackupDir, "index.csv"), "utf8").trim().split(/\r?\n/);
  assert.equal(csv.length, 6, "demo backup index.csv has header + 5 entries");
  assert.match(csv[0], /^filename,conv_id,msg_id,timestamp,mime,bytes,sha256$/);

  await click(page, "quit");
  await until("demo quit screen", async () => /msgprune has stopped/.test(await page.run(`document.body.textContent`)));
  await app.stop();
  page.assertNoErrors();
}

async function runQuitDuringReportSuite(chrome) {
  step("Suite 3: #quit while /api/report is in-flight causes zero JS errors");
  for (const mode of ["fail", "fulfill"]) {
    const app = await startApp({ demo: true });
    const page = await chrome.open(`${app.base}/#k=${app.key}`);
    let pausedId = "";
    page.onEvent((method, params) => {
      if (method === "Fetch.requestPaused" && /\/api\/report/.test(params.request.url)) {
        pausedId = params.requestId;
      }
    });
    await chrome.send("Fetch.enable", { patterns: [{ urlPattern: "*/api/report*" }] }, page.sessionId);
    await until("demo banner", () => text(page, "connect-demo"));
    await click(page, "scan-go");
    await until("in-flight /api/report paused", () => pausedId);
    await click(page, "quit");
    await until("quit screen during in-flight report", async () => /msgprune has stopped/.test(await page.run(`document.body.textContent`)));
    if (mode === "fail") {
      await chrome.send("Fetch.failRequest", { requestId: pausedId, errorReason: "Failed" }, page.sessionId);
    } else {
      await chrome.send("Fetch.fulfillRequest", {
        requestId: pausedId,
        responseCode: 200,
        responseHeaders: [{ name: "Content-Type", value: "application/json" }],
        body: Buffer.from("{}").toString("base64"),
      }, page.sessionId);
    }
    await sleep(150);
    await app.stop();
    page.assertNoErrors();
  }
}

async function main() {
  const chrome = startChrome();
  await runFakeBackendSuite(chrome);
  await runDemoSuite(chrome);
  await runQuitDuringReportSuite(chrome);
  console.log("\nAll good: offline FakeBackend & Demo E2E suites passed in " + chromePath.split(/[\\/]/).pop() + ".");
}

let failed = false;
try {
  await main();
} catch (e) {
  failed = true;
  console.error("\nFAILED: " + (e.stack || e));
} finally {
  for (const clean of cleanups.reverse()) {
    try { clean(); } catch (_) { /* best effort */ }
  }
}
process.exit(failed ? 1 : 0);
