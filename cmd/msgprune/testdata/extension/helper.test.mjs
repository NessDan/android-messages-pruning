// Tests for the sign-in helper's rules, against a stand-in for Chrome.
//
//   node --test cmd/msgprune/testdata/extension/helper.test.mjs
//
// (`go test ./cmd/msgprune` runs them too when Node is installed.)
import assert from "node:assert/strict";
import { test } from "node:test";

import { ALLOW_FOR, answer, decide, pending, sharing, stop } from "../../extension/helper.js";
import { fakeChrome, KEY, open, proofFor, signedIn } from "./fake-chrome.mjs";

const APP = "0123456789abcdef0123456789abcdef";
const ORIGIN = "http://127.0.0.1:5000";
const page = (over = {}) => ({ origin: ORIGIN, frameId: 0, tab: { id: 7, windowId: 1, active: true }, ...over });
const ask = (chrome, sender = page(), app = APP) => answer(chrome, { type: "signin", app, ask: true }, sender);
const poll = (chrome, sender = page(), app = APP, have) => answer(chrome, { type: "signin", app, have }, sender);

// introduce is what msgprune's page does first: msgprune answers the helper's challenge with the key.
async function introduce(chrome, { sender = page(), app = APP, key = KEY, as = sender.origin } = {}) {
  const hello = await answer(chrome, { type: "hello" }, sender);
  return answer(chrome, { type: "prove", app, proof: await proofFor(key, as, app, hello.nonce) }, sender);
}

// choose answers the open question the way the helper's window does.
async function choose(chrome, allow) {
  const [[id, opts]] = [...chrome.windows];
  const question = opts.url.split("#")[1];
  assert.ok(await pending(chrome, question), "the question's window can find its question");
  assert.equal(await decide(chrome, question, allow), true);
  chrome.windows.delete(id);
}

// allowed is a browser where msgprune's page has been introduced and allowed.
async function allowed(options) {
  const chrome = fakeChrome(options);
  assert.deepEqual(await introduce(chrome), { ok: true });
  assert.deepEqual(await ask(chrome), { ok: false, reason: "asking" });
  await choose(chrome, true);
  return chrome;
}

test("only a page served from this computer, in a tab of its own, gets an answer", async () => {
  const chrome = fakeChrome();
  assert.equal((await answer(chrome, { type: "hello" }, page())).ok, true);
  for (const sender of [
    page({ origin: "https://evil.example" }),
    page({ origin: "http://127.0.0.1.evil.example:5000" }),
    page({ origin: "https://127.0.0.1:5000" }),
    page({ origin: "http://localhost:5000" }), // msgprune serves 127.0.0.1 only; something else may hold localhost
    page({ frameId: 3 }), // a frame inside some other page
    { origin: ORIGIN, frameId: 0 }, // not a tab
    undefined,
  ]) {
    for (const type of ["hello", "prove", "signin", "forget"]) {
      assert.deepEqual(await answer(chrome, { type, app: APP, ask: true }, sender), { ok: false, reason: "not-msgprune" });
    }
  }
  assert.equal(chrome.windows.size, 0);
});

test("a page has to show its msgprune has the key before anything is asked", async () => {
  const chrome = fakeChrome();
  // Any page on this computer can say hello, and that's all it can do.
  assert.deepEqual(await ask(chrome), { ok: false, reason: "who" });
  assert.deepEqual(await poll(chrome), { ok: false, reason: "who" });
  assert.equal(chrome.windows.size, 0);

  // A wrong answer doesn't do it, and each challenge gets one try.
  const hello = await answer(chrome, { type: "hello" }, page());
  assert.equal(hello.key, true);
  assert.match(hello.nonce, /^[0-9a-f]{24}$/);
  assert.deepEqual(await answer(chrome, { type: "prove", app: APP, proof: "0".repeat(64) }, page()), { ok: false, reason: "not-mine" });
  const right = await proofFor(KEY, ORIGIN, APP, hello.nonce);
  assert.deepEqual(await answer(chrome, { type: "prove", app: APP, proof: right }, page()), { ok: false, reason: "unknown" });
  // Nor does another msgprune's key, or this msgprune's answer for another address or run.
  assert.deepEqual(await introduce(chrome, { key: KEY.map((b) => b ^ 1) }), { ok: false, reason: "not-mine" });
  assert.deepEqual(await introduce(chrome, { as: "http://127.0.0.1:6000" }), { ok: false, reason: "not-mine" });
  const other = await answer(chrome, { type: "hello" }, page());
  const forOther = await proofFor(KEY, ORIGIN, "f".repeat(32), other.nonce);
  assert.deepEqual(await answer(chrome, { type: "prove", app: APP, proof: forOther }, page()), { ok: false, reason: "not-mine" });
  // An answer that comes too late doesn't count.
  const slow = await answer(chrome, { type: "hello" }, page(), 0);
  const late = { type: "prove", app: APP, proof: await proofFor(KEY, ORIGIN, APP, slow.nonce) };
  assert.deepEqual(await answer(chrome, late, page(), 10 * 60 * 1000), { ok: false, reason: "unknown" });
  assert.deepEqual(await ask(chrome), { ok: false, reason: "who" });
  assert.equal(chrome.windows.size, 0);

  // The right answer does: now the page may ask, when it's the tab in front.
  assert.deepEqual(await introduce(chrome), { ok: true });
  assert.deepEqual(await poll(chrome), { ok: false, reason: "not-allowed" });
  const background = page({ tab: { id: 7, windowId: 1, active: false } });
  assert.deepEqual(await ask(chrome, background), { ok: false, reason: "not-in-front" });
  assert.equal(chrome.windows.size, 0);
  assert.deepEqual(await ask(chrome, page(), "nope"), { ok: false, reason: "unknown" });
  assert.deepEqual(await answer(chrome, "signin", page()), { ok: false, reason: "unknown" });
});

test("an extension that msgprune didn't set up has no key, and does nothing", async () => {
  const chrome = fakeChrome({ key: null });
  const hello = await answer(chrome, { type: "hello" }, page());
  assert.deepEqual(hello, { ok: true, helper: "msgprune", version: "1.0.0", key: false });
  assert.deepEqual(await answer(chrome, { type: "prove", app: APP, proof: "x" }, page()), { ok: false, reason: "no-key" });
  assert.deepEqual(await ask(chrome), { ok: false, reason: "no-key" });
  assert.equal(chrome.windows.size, 0);
});

test("Allow hands over msgprune's cookies, and only those, locked for msgprune", async () => {
  const chrome = fakeChrome();
  await introduce(chrome);
  assert.deepEqual(await ask(chrome), { ok: false, reason: "asking" });
  assert.equal(chrome.windows.size, 1);
  const [opts] = chrome.windows.values();
  assert.match(opts.url, /^chrome-extension:\/\/helper\/approve\.html#[0-9a-f]{24}$/);
  assert.equal(opts.type, "popup");
  assert.equal(opts.left, -1140, "on the screen the browser is on, also one to the left");
  // Asking again while the question is open doesn't open another.
  assert.deepEqual(await ask(chrome), { ok: false, reason: "asking" });
  assert.deepEqual(await poll(chrome), { ok: false, reason: "asking" });
  assert.equal(chrome.windows.size, 1);

  await choose(chrome, true);
  const before = Date.now();
  const got = await poll(chrome);
  assert.deepEqual(Object.keys(got).sort(), ["ok", "print", "sealed"], "the page gets nothing it can read");
  assert.doesNotMatch(JSON.stringify(got), /sapisid|osid/);
  const opened = await open(KEY, ORIGIN, APP, got.sealed);
  assert.deepEqual(opened.cookies, { SID: "sid", HSID: "hsid", SSID: "ssid", APISID: "apisid", SAPISID: "sapisid",
    OSID: "osid", "__Secure-1PSIDTS": "ts1" });
  assert.ok(opened.at >= before && opened.at <= Date.now());
  assert.deepEqual(chrome.kept, [[7, { autoDiscardable: false }]]); // Chrome is asked not to discard the tab

  // Only that msgprune can open it: not another key, another address, or another run.
  await assert.rejects(open(KEY.map((b) => b ^ 1), ORIGIN, APP, got.sealed));
  await assert.rejects(open(KEY, "http://127.0.0.1:6000", APP, got.sealed));
  await assert.rejects(open(KEY, ORIGIN, "f".repeat(32), got.sealed));

  // Later: nothing new, so nothing is handed over again...
  assert.deepEqual(await poll(chrome, page(), APP, got.print), { ok: true, same: true, print: got.print });
  // ...until Chrome refreshes its sign-in.
  chrome.cookies.find((c) => c.name === "__Secure-1PSIDTS").value = "ts2";
  const fresh = await poll(chrome, page(), APP, got.print);
  assert.equal((await open(KEY, ORIGIN, APP, fresh.sealed)).cookies["__Secure-1PSIDTS"], "ts2");
  assert.notEqual(fresh.print, got.print);
  assert.notEqual(fresh.sealed.iv, got.sealed.iv);
  assert.equal(chrome.windows.size, 0);
});

test("an Allow is for one run of msgprune at one address", async () => {
  const chrome = await allowed();
  assert.equal((await poll(chrome)).ok, true);
  // Another program serving a page from the same address later doesn't know that run's name,
  // and can't show it has the key.
  const other = "f".repeat(32);
  assert.deepEqual(await poll(chrome, page(), other), { ok: false, reason: "who" });
  assert.deepEqual(await ask(chrome, page(), other), { ok: false, reason: "who" });
  // Nor does another address get it.
  const elsewhere = page({ origin: "http://127.0.0.1:6000" });
  assert.deepEqual(await poll(chrome, elsewhere), { ok: false, reason: "who" });
  assert.equal(chrome.windows.size, 0);
  // And it doesn't last for ever.
  const later = Date.now() + ALLOW_FOR + 1000;
  assert.deepEqual(await answer(chrome, { type: "signin", app: APP }, page(), later), { ok: false, reason: "not-allowed" });
  assert.deepEqual(await sharing(chrome, later), []);
});

test("Don't allow, or closing the question, hands over nothing", async () => {
  const chrome = fakeChrome();
  await introduce(chrome);
  await ask(chrome);
  await choose(chrome, false);
  assert.deepEqual(await poll(chrome), { ok: false, reason: "denied" });
  assert.deepEqual(await poll(chrome), { ok: false, reason: "not-allowed" });

  await ask(chrome);
  chrome.windows.clear(); // closed without an answer
  assert.deepEqual(await poll(chrome), { ok: false, reason: "closed" });
  assert.deepEqual(await poll(chrome), { ok: false, reason: "not-allowed" });
  assert.equal(await decide(chrome, "0".repeat(24), true), false); // no such question
  assert.deepEqual(await sharing(chrome), []);
});

test("a question whose window never opened doesn't block the next one", async () => {
  const chrome = fakeChrome();
  await introduce(chrome);
  // The browser went away between noting the question and opening its window.
  await chrome.storage.session.set({ ["asking:" + ORIGIN]: { id: "a".repeat(24), app: APP, origin: ORIGIN, tabId: 7, at: 1000 } });
  assert.deepEqual(await answer(chrome, { type: "signin", app: APP }, page(), 2000), { ok: false, reason: "asking" });
  assert.deepEqual(await answer(chrome, { type: "signin", app: APP }, page(), 60000), { ok: false, reason: "closed" });
  assert.deepEqual(await ask(chrome), { ok: false, reason: "asking" });
  assert.equal(chrome.windows.size, 1);
});

test("the question still opens where Chrome won't put a window", async () => {
  const chrome = fakeChrome();
  chrome.refusePlaces = true;
  await introduce(chrome);
  assert.deepEqual(await ask(chrome), { ok: false, reason: "asking" });
  const [opts] = chrome.windows.values();
  assert.equal("left" in opts, false);
  await choose(chrome, true);
  assert.equal((await poll(chrome)).ok, true);
});

test("a browser that isn't signed in for Messages says which cookies are missing", async () => {
  const chrome = await allowed({ cookies: signedIn.filter((c) => !(c.name === "OSID" && c.domain === "messages.google.com")) });
  // mail.google.com's OSID doesn't count, and isn't handed over.
  assert.deepEqual(await poll(chrome), { ok: false, reason: "signed-out", missing: ["OSID"] });
  // An extension whose access to Google's sites was switched off in Chrome says so.
  chrome.siteAccess = false;
  assert.deepEqual(await poll(chrome), { ok: false, reason: "no-access" });
  // Without the optional cookie it still works.
  const some = await allowed({ cookies: signedIn.filter((c) => c.name !== "__Secure-1PSIDTS") });
  const got = await poll(some);
  assert.equal(Object.keys((await open(KEY, ORIGIN, APP, got.sealed)).cookies).length, 6);
});

test("the toolbar button shows who has the sign-in, and stops it", async () => {
  const chrome = await allowed();
  const shared = await sharing(chrome);
  assert.equal(shared.length, 1);
  assert.equal(shared[0].origin, ORIGIN);
  await stop(chrome, shared[0].origin);
  assert.deepEqual(await poll(chrome), { ok: false, reason: "not-allowed" });
});

test("msgprune's page can give the sign-in back when msgprune quits", async () => {
  const chrome = await allowed();
  // Only the run that was allowed can end it.
  await answer(chrome, { type: "forget", app: "f".repeat(32) }, page());
  assert.equal((await poll(chrome)).ok, true);
  await answer(chrome, { type: "forget", app: APP }, page());
  // Afterwards the address is a stranger again.
  assert.deepEqual(await poll(chrome), { ok: false, reason: "who" });
  assert.deepEqual(await ask(chrome), { ok: false, reason: "who" });
});

test("after the key in the extension's folder changes, the old key opens nothing new", async () => {
  const chrome = await allowed();
  const got = await poll(chrome);
  chrome.key = KEY.map((b) => b ^ 1); // msgprune's folder was written anew
  const now = await poll(chrome);
  // What's handed over is locked with the new key: the msgprune with the old one can't open it.
  await assert.rejects(open(KEY, ORIGIN, APP, now.sealed));
  assert.notEqual(now.print, got.print);
});

test("optional Google rotation cookies are included when present on google.com and tracked in fingerprint", async () => {
  const extra = [
    { name: "__Secure-3PSIDTS", value: "ts3", domain: ".google.com" },
    { name: "__Secure-1PSID", value: "psid1", domain: ".google.com" },
    { name: "__Secure-3PSID", value: "psid3", domain: ".google.com" },
    { name: "SIDCC", value: "sidcc1", domain: ".google.com" },
    { name: "__Secure-1PSIDCC", value: "psidcc1", domain: ".google.com" },
    { name: "__Secure-3PSIDCC", value: "psidcc3", domain: ".google.com" },
    // Same cookie names on unrelated domain must be ignored:
    { name: "SIDCC", value: "youtube-sidcc", domain: ".youtube.com" },
  ];
  const chrome = await allowed({ cookies: [...signedIn, ...extra] });
  const got = await poll(chrome);
  assert.equal(got.ok, true);
  const unlocked = await open(KEY, ORIGIN, APP, got.sealed);
  assert.deepEqual(unlocked.cookies, {
    SID: "sid",
    HSID: "hsid",
    SSID: "ssid",
    APISID: "apisid",
    SAPISID: "sapisid",
    OSID: "osid",
    "__Secure-1PSIDTS": "ts1",
    "__Secure-3PSIDTS": "ts3",
    "__Secure-1PSID": "psid1",
    "__Secure-3PSID": "psid3",
    SIDCC: "sidcc1",
    "__Secure-1PSIDCC": "psidcc1",
    "__Secure-3PSIDCC": "psidcc3",
  });
  chrome.cookies.find((c) => c.name === "__Secure-3PSIDCC").value = "psidcc3-next";
  const rotated = await poll(chrome, page(), APP, got.print);
  assert.equal(rotated.ok, true);
  assert.notEqual(rotated.print, got.print);
  assert.equal((await open(KEY, ORIGIN, APP, rotated.sealed)).cookies["__Secure-3PSIDCC"], "psidcc3-next");
});
