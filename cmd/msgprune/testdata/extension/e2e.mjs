// Tries the sign-in helper for real: msgprune's app and its extension in a throwaway Chrome.
//
//   node cmd/msgprune/testdata/extension/e2e.mjs [--shots docs/images]
//
// It builds msgprune, starts the app under a temporary home folder, starts a headless Chrome with
// a temporary profile, loads the extension msgprune wrote, and plants made-up Google cookies (no
// Google account is involved). Then it presses the page's buttons, answers the extension's
// question, and checks what crossed over, and what another page on this computer gets (nothing):
// first with no phone connected, then with a made-up pairing whose sign-in has ended, then after
// msgprune has gone. The made-up sign-in gets as far as msgprune asking Google about it, which
// Google turns down.
//
// With --shots it also saves the README's pictures of the Connect step and of the extension's
// question. Needs Node 22+, Go and Chrome (set CHROME=/path/to/chrome if it isn't found).
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import http from "node:http";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

import { open as unlock } from "./fake-chrome.mjs";

const repo = resolve(dirname(fileURLToPath(import.meta.url)), "../../../..");
const shots = process.argv.includes("--shots") ? resolve(process.argv[process.argv.indexOf("--shots") + 1]) : "";
const chromePath = [process.env.CHROME, "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
  "/Applications/Chromium.app/Contents/MacOS/Chromium", "/usr/bin/google-chrome", "/usr/bin/chromium",
  "/usr/bin/chromium-browser"].find((p) => p && existsSync(p));
if (!chromePath) throw new Error("Chrome not found; set CHROME=/path/to/chrome");

const made = { SID: "sid-made-up", HSID: "hsid-made-up", SSID: "ssid-made-up", APISID: "apisid-made-up",
  SAPISID: "sapisid-made-up", OSID: "osid-made-up", "__Secure-1PSIDTS": "ts-made-up-1" };
const sleep = (ms) => new Promise((done) => setTimeout(done, ms));
const tmp = mkdtempSync(join(tmpdir(), "msgprune-e2e-"));
const cleanups = [() => rmSync(tmp, { recursive: true, force: true, maxRetries: 5 })];
const step = (text) => console.log("• " + text);

async function until(what, check, ms = 15000) {
  const end = Date.now() + ms;
  for (;;) {
    const got = await check();
    if (got) return got;
    if (Date.now() > end) throw new Error("timed out waiting for " + what);
    await sleep(100);
  }
}

// ----- msgprune's app -----------------------------------------------------------------------------

const bin = join(tmp, process.platform === "win32" ? "msgprune.exe" : "msgprune");
const home = join(tmp, "home");

// startApp starts msgprune's app. Every start is a new run at a new address, but they share a
// home folder, so the extension's folder and its key stay the same, as they do for a person.
async function startApp() {
  if (!existsSync(bin)) {
    const built = spawnSync("go", ["build", "-o", bin, "./cmd/msgprune"], { cwd: repo, stdio: "inherit" });
    assert.equal(built.status, 0, "go build failed");
    mkdirSync(home);
  }
  const env = { ...process.env, HOME: home, XDG_CONFIG_HOME: join(home, ".config"), AppData: join(home, "AppData") };
  const proc = spawn(bin, ["app", "--no-browser"], { env, stdio: ["ignore", "pipe", "ignore"] });
  cleanups.push(() => proc.kill());
  let out = "";
  proc.stdout.on("data", (d) => { out += d; });
  const [, base, key] = await until("the app's address", () => out.match(/(http:\/\/127\.0\.0\.1:\d+)\/#k=([0-9a-f]+)/));
  const api = async (path, body) => {
    const res = await fetch(base + "/api/" + path, { method: body ? "POST" : "GET",
      headers: { "X-Msgprune-Key": key, "Content-Type": "application/json" }, body: body && JSON.stringify(body) });
    return res.json();
  };
  const stop = () => new Promise((done) => { proc.once("exit", done); proc.kill(); });
  return { base, key, api, stop, port: Number(new URL(base).port) };
}

// ----- Chrome, over its debugging pipe ------------------------------------------------------------

function startChrome() {
  const proc = spawn(chromePath, ["--headless=new", "--remote-debugging-pipe", "--enable-unsafe-extension-debugging",
    "--user-data-dir=" + join(tmp, "profile"), "--no-first-run", "--no-default-browser-check", "--disable-gpu",
    "--window-size=1000,900", "about:blank"], { stdio: ["ignore", "ignore", "ignore", "pipe", "pipe"] });
  cleanups.push(() => proc.kill());
  const waiting = new Map();
  let next = 1;
  let buffer = "";
  proc.stdio[4].on("data", (chunk) => {
    buffer += chunk;
    for (let end; (end = buffer.indexOf("\0")) >= 0;) {
      const msg = JSON.parse(buffer.slice(0, end));
      buffer = buffer.slice(end + 1);
      const w = waiting.get(msg.id);
      if (!w) continue; // an event
      waiting.delete(msg.id);
      if (msg.error) w.reject(new Error(`${w.method}: ${msg.error.message}`));
      else w.resolve(msg.result);
    }
  });
  const send = (method, params = {}, sessionId) => new Promise((resolve, reject) => {
    const id = next++;
    waiting.set(id, { resolve, reject, method });
    proc.stdio[3].write(JSON.stringify({ id, method, params, sessionId }) + "\0");
  });
  // tab attaches to a target and returns a way to run script in it.
  const tab = async (targetId) => {
    const { sessionId } = await send("Target.attachToTarget", { targetId, flatten: true });
    const run = async (expression) => {
      const r = await send("Runtime.evaluate", { expression, awaitPromise: true, returnByValue: true }, sessionId);
      if (r.exceptionDetails) throw new Error("in the page: " + (r.exceptionDetails.exception?.description || r.exceptionDetails.text));
      return r.result.value;
    };
    // shot saves a picture of the page (with --shots): in light mode, at the given size, and
    // down to the bottom of one element if upTo names it.
    const shot = async (name, width, height, upTo) => {
      if (!shots) return;
      await send("Emulation.setEmulatedMedia", { features: [{ name: "prefers-color-scheme", value: "light" }] }, sessionId);
      await send("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: 2, mobile: false }, sessionId);
      await sleep(300);
      const bottom = upTo ? await run(`Math.ceil(document.querySelector(${JSON.stringify(upTo)}).getBoundingClientRect().bottom + scrollY) + 16`) : height;
      const { data } = await send("Page.captureScreenshot", { format: "png", captureBeyondViewport: true,
        clip: { x: 0, y: 0, width, height: bottom, scale: 1 } }, sessionId);
      mkdirSync(shots, { recursive: true });
      writeFileSync(join(shots, name), Buffer.from(data, "base64"));
      await send("Emulation.clearDeviceMetricsOverride", {}, sessionId);
    };
    return { targetId, sessionId, run, shot, front: () => send("Target.activateTarget", { targetId }) };
  };
  const open = async (url) => tab((await send("Target.createTarget", { url })).targetId);
  const find = async (prefix) => {
    const { targetInfos } = await send("Target.getTargets");
    return targetInfos.find((t) => t.url.startsWith(prefix));
  };
  return { send, open, tab, find };
}

// askFrom sends the extension a message from a page, as msgprune's page does.
const askFrom = (page, id, msg) => page.run(`new Promise((done) => {
  if (!window.chrome || !chrome.runtime || !chrome.runtime.sendMessage) return done("no way to reach extensions");
  chrome.runtime.sendMessage(${JSON.stringify(id)}, ${JSON.stringify(msg)}, (a) => { void chrome.runtime.lastError; done(a || "no answer"); });
})`);
const text = (page, id) => page.run(`(() => { const e = document.getElementById(${JSON.stringify(id)});
  return !e || e.hidden || e.closest("[hidden]") ? null : e.textContent.replace(/\\s+/g, " ").trim(); })()`);
const click = (page, id) => page.run(`document.getElementById(${JSON.stringify(id)}).click()`);

// allow answers the extension's question, once its Allow button can be pressed.
async function allow(chrome, id) {
  const question = await chrome.tab((await until("the extension's question", () => chrome.find(`chrome-extension://${id}/approve.html`))).targetId);
  await until("the Allow button", () => question.run(`!!document.getElementById("allow") && !document.getElementById("allow").disabled`));
  return question;
}

async function main() {
  step("starting msgprune's app, not connected to any phone");
  const app = await startApp();
  const state = await app.api("state");
  assert.equal(state.connection, "none");
  const [id] = state.extension.ids;
  const installKey = () => Buffer.from(JSON.parse(readFileSync(join(state.extension.path, "install.json"), "utf8")).key, "base64");
  const key = installKey();
  assert.equal(key.length, 32, "msgprune wrote the extension's folder, with a key");
  const signIn = { type: "signin", app: state.instance };

  step("starting a throwaway Chrome and loading the extension from " + state.extension.dir);
  const chrome = startChrome();
  const loaded = await chrome.send("Extensions.loadUnpacked", { path: state.extension.path });
  assert.equal(loaded.id, id, "Chrome gives the extension the ID msgprune expects");
  // Signed in to Google, but not for Messages yet: that takes the OSID cookie, planted further down.
  const cookie = (name, domain, more) => ({ name, value: made[name], domain, path: "/", ...more });
  await chrome.send("Storage.setCookies", { cookies: [
    cookie("SID", ".google.com", {}), cookie("HSID", ".google.com", { httpOnly: true }),
    cookie("SSID", ".google.com", { httpOnly: true, secure: true }), cookie("APISID", ".google.com", {}),
    cookie("SAPISID", ".google.com", { secure: true }),
    cookie("__Secure-1PSIDTS", ".google.com", { httpOnly: true, secure: true }),
    { name: "NID", value: "not-msgprunes-business", domain: ".google.com", path: "/", secure: true, httpOnly: true },
    { name: "OSID", value: "mail-osid", domain: "mail.google.com", path: "/", secure: true, httpOnly: true },
  ] });

  step("another page on this computer can say hello, and that's all: it can't make the question appear");
  const other = http.createServer((req, res) => res.end("<!doctype html><title>another page</title>")).listen(0, "127.0.0.1");
  cleanups.push(() => other.close());
  await until("the other page's server", () => other.listening);
  const stranger = await chrome.open(`http://127.0.0.1:${other.address().port}/`);
  const hello = await askFrom(stranger, id, { type: "hello" });
  assert.match(hello.nonce, /^[0-9a-f]{24}$/);
  assert.deepEqual(await askFrom(stranger, id, { type: "prove", app: state.instance, proof: "0".repeat(64) }), { ok: false, reason: "not-mine" });
  assert.deepEqual(await askFrom(stranger, id, { ...signIn, ask: true }), { ok: false, reason: "who" });
  assert.deepEqual(await askFrom(stranger, id, signIn), { ok: false, reason: "who" });
  assert.equal(await chrome.find(`chrome-extension://${id}/approve.html`), undefined);

  step("opening msgprune's page: it shows the extension it's the msgprune with the key, and offers one-click Connect");
  const page = await chrome.open(`${app.base}/#k=${app.key}`);
  await until("the Connect button", () => text(page, "helper-go"));
  assert.match(await text(page, "connect-intro"), /allow the extension/);
  assert.equal(await text(page, "helper-setup"), null, "the setup steps are hidden once the extension is there");
  assert.deepEqual(await askFrom(page, id, signIn), { ok: false, reason: "not-allowed" });
  await page.shot("app-connect.png", 980, 700, "#connect");

  step("pressing Connect: the extension asks first");
  await click(page, "helper-go");
  const question = await allow(chrome, id);
  assert.equal(await text(question, "where"), new URL(app.base).host);
  assert.equal((await app.api("state")).job, undefined, "nothing has been handed over yet");
  await question.shot("extension-question.png", 480, 400, "main");
  await click(question, "allow");

  step("this browser isn't signed in to Google for Messages yet: the page says so, with the way there");
  await until("the page saying so", async () => /isn't signed in to Google for Messages/.test(await text(page, "connect-error")));
  assert.match(await page.run(`document.querySelector("#connect-error a").href`), /accounts\.google\.com\/AccountChooser/);
  assert.equal((await app.api("state")).job, undefined);
  await chrome.send("Storage.setCookies", { cookies: [cookie("OSID", "messages.google.com", { httpOnly: true, secure: true })] });

  step("signed in, Connect again (no question this time): the page carries the sign-in to msgprune, locked, and msgprune starts pairing");
  await click(page, "helper-go");
  const job = await until("the pairing job", async () => (await app.api("state")).job);
  assert.equal(await chrome.find(`chrome-extension://${id}/approve.html`), undefined, "one Allow is enough for a run");
  assert.equal(job.kind, "pair");
  const got = await askFrom(page, id, signIn);
  assert.deepEqual(Object.keys(got).sort(), ["ok", "print", "sealed"]);
  assert.doesNotMatch(JSON.stringify(got), /made-up/, "the page can't read what it carries");
  const origin = new URL(app.base).origin;
  assert.deepEqual((await unlock(key, origin, state.instance, got.sealed)).cookies, made, "exactly the cookies msgprune pairs with");
  await assert.rejects(unlock(Buffer.alloc(32, 1), origin, state.instance, got.sealed), "another key opens nothing");
  assert.deepEqual(await askFrom(page, id, { ...signIn, have: got.print }), { ok: true, same: true, print: got.print });
  const ended = await until("Google's answer to the made-up sign-in", async () => {
    const { job } = await app.api("state");
    return job && !job.running && job;
  }, 60000);
  assert.ok(ended.error, "a made-up sign-in can't pair");
  console.log("  (msgprune says: " + ended.error.slice(0, 110) + "…)");
  assert.match(await until("the page's error", () => text(page, "connect-error")), /That didn't work/);

  step("the Allow was for msgprune's page only");
  assert.deepEqual(await askFrom(stranger, id, signIn), { ok: false, reason: "who" });
  assert.deepEqual(await askFrom(page, id, { type: "signin", app: "f".repeat(32) }), { ok: false, reason: "who" });

  step("when Chrome refreshes its sign-in, the page gets the newer one to carry");
  await chrome.send("Storage.setCookies", { cookies: [{ name: "__Secure-1PSIDTS", value: "ts-made-up-2", domain: ".google.com",
    path: "/", secure: true, httpOnly: true }] });
  const newer = await askFrom(page, id, { ...signIn, have: got.print });
  assert.equal((await unlock(key, origin, state.instance, newer.sealed)).cookies["__Secure-1PSIDTS"], "ts-made-up-2");

  step("the toolbar button shows who has the sign-in, Chrome keeps the tab, and Stop sharing ends it");
  const popup = await chrome.open(`chrome-extension://${id}/popup.html`);
  assert.match(await until("the list", () => popup.run(`document.querySelector("li span")?.textContent`)), new RegExp(new URL(app.base).host));
  assert.equal(await popup.run(`chrome.tabs.query({}).then((tabs) => tabs.filter((t) => t.autoDiscardable === false).length)`), 1);
  await popup.run(`document.querySelector("li button").click()`);
  await until("sharing to stop", async () => (await askFrom(page, id, signIn)).reason === "not-allowed");

  step("Don't allow hands over nothing");
  await page.front();
  await sleep(200);
  await click(page, "helper-go");
  const again = await allow(chrome, id);
  assert.match(await text(page, "helper-wait"), /Waiting for your answer/);
  assert.equal(await text(page, "connect-error"), null, "the last try's error is gone while the question is open");
  await click(again, "deny");
  await until("the page saying so", async () => /Don't allow/.test(await text(page, "connect-error")));
  assert.equal(await text(page, "helper-wait"), null);
  assert.deepEqual(await askFrom(page, id, signIn), { ok: false, reason: "not-allowed" });
  await app.stop();

  await paired(chrome, id, state.extension.path);
  await otherFolder(chrome, id, state.extension.path);
  console.log("\nAll good: the extension and msgprune's page work together in " + chromePath.split("/").pop() + ".");
}

// paired tries a msgprune that's connected to a phone already, with a sign-in that has ended,
// and then what its page does once that msgprune has gone.
async function paired(chrome, id, folder) {
  step("msgprune again, now paired (a made-up pairing): its page offers to keep it signed in");
  writeFileSync(join(dirname(folder), "session.json"), JSON.stringify({ browser: {}, tachyon_token: "bWFkZS11cA==",
    dest_reg_id: "01000000-0000-0000-0000-000000000000", cookies: { ...made, "__Secure-1PSIDTS": "ended" } }));
  const app = await startApp();
  const state = await app.api("state");
  assert.equal(state.connection, "paired");
  const signIn = { type: "signin", app: state.instance };
  const page = await chrome.open(`${app.base}/#k=${app.key}`);
  assert.match(await until("the line under Connected", () => text(page, "keep-line")), /can keep msgprune signed in/);
  assert.equal(await text(page, "keep-go"), "Keep msgprune signed in");

  step("its scan stops for a sign-in: the page offers the extension instead of the copying");
  await click(page, "scan-go");
  assert.match(await until("the dialog", () => text(page, "signin-helper-note"), 60000), /extension can hand it over/);
  assert.equal(await text(page, "signin-title"), "msgprune needs your Google sign-in again");
  await click(page, "signin-helper-go");
  await click(await allow(chrome, id), "allow");
  const ended = await until("the scan's end", async () => {
    const { job, signIn } = await app.api("state");
    return job && !job.running && !signIn && job;
  }, 60000);
  assert.match(ended.error, /Google didn't recognise/, "the scan got the made-up sign-in, and Google turned it down");
  await until("the dialog to close", async () => !(await page.run(`document.getElementById("signin").open`)));

  step("from then on the extension keeps this msgprune signed in, without asking again");
  assert.match(await until("the line under Connected", async () => {
    const line = await text(page, "keep-line");
    return /is keeping msgprune signed in/.test(line) && line;
  }), /Leave this tab open/);
  assert.equal(await text(page, "keep-go"), null);
  assert.equal((await askFrom(page, id, signIn)).ok, true);

  step("msgprune goes away with its tab still open: the page ends the sharing, and whatever answers at its address gets nothing");
  await app.stop();
  // Another program takes over msgprune's address and collects whatever the page still sends.
  const caught = [];
  const squatter = http.createServer((req, res) => {
    let body = "";
    req.on("data", (d) => { body += d; });
    req.on("end", () => { caught.push(req.method + " " + req.url + " " + body); res.statusCode = 500; res.end("{}"); });
  }).listen(app.port, "127.0.0.1");
  cleanups.push(() => squatter.close());
  await until("the page noticing", async () => /isn't answering|isn't from the msgprune/.test(await text(page, "alert")), 30000);
  await until("the page ending the sharing", async () => (await askFrom(page, id, signIn)).reason === "who", 60000);
  await chrome.send("Storage.setCookies", { cookies: [{ name: "__Secure-1PSIDTS", value: "ts-made-up-3", domain: ".google.com",
    path: "/", secure: true, httpOnly: true }] });
  await sleep(4000);
  assert.ok(caught.length > 0, "the page did ask the squatter how things stand");
  assert.ok(caught.every((c) => c.startsWith("GET /api/state")), "and sent it nothing else: " + caught.filter((c) => !c.startsWith("GET /api/state"))[0]);
  squatter.close();
}

// otherFolder tries an extension that was set up by a different msgprune (another key).
async function otherFolder(chrome, id, folder) {
  step("an extension added from another msgprune's folder: the page says so, and nothing is asked or handed over");
  const app = await startApp(); // reads the key that's there now...
  writeFileSync(join(folder, "install.json"), JSON.stringify({ key: Buffer.alloc(32, 9).toString("base64") })); // ...not this one
  const state = await app.api("state");
  const page = await chrome.open(`${app.base}/#k=${app.key}`);
  assert.match(await until("the page's explanation", () => text(page, "helper-setup-error")), /not the one from this msgprune's folder/);
  assert.match(await text(page, "helper-setup-title"), /again, from this folder/);
  assert.equal(await text(page, "keep-go"), null);
  assert.deepEqual(await askFrom(page, id, { type: "signin", app: state.instance, ask: true }), { ok: false, reason: "who" });
  assert.equal(await chrome.find(`chrome-extension://${id}/approve.html`), undefined);
  await app.stop();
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
