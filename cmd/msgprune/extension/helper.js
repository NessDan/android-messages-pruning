// What the msgprune sign-in helper does, kept apart from Chrome's wiring so it can be tested.
//
// msgprune's page (served by msgprune on this computer, at 127.0.0.1) asks for this browser's
// Google sign-in for Messages. Three things stand between a page and the sign-in:
//
//   - The key. msgprune wrote this extension's folder, and put a key of its own in it. A page has
//     to show that the msgprune behind it knows that key before the helper asks the person
//     anything, so no other page on this computer can make the question appear.
//   - The question. The person is asked once for each run of msgprune. After that the page can
//     ask again without a question until the browser closes, msgprune quits, or they stop it.
//   - The lock. The sign-in is handed over locked with the key, so only that msgprune can read
//     it: not the page that carries it, and not another program that later answers at msgprune's
//     address.
//
// Only the cookies msgprune pairs with are handed over. The helper never sends anything anywhere
// itself.

export const CONFIG_URL = "https://messages.google.com/web/config";

// The cookies msgprune uses, and the site each one has to belong to (msgprune has the same list).
export const COOKIES = [
  { name: "SID", domain: "google.com", needed: true },
  { name: "HSID", domain: "google.com", needed: true },
  { name: "SSID", domain: "google.com", needed: true },
  { name: "APISID", domain: "google.com", needed: true },
  { name: "SAPISID", domain: "google.com", needed: true },
  { name: "OSID", domain: "messages.google.com", needed: true },
  { name: "__Secure-1PSIDTS", domain: "google.com", needed: false },
  { name: "__Secure-3PSIDTS", domain: "google.com", needed: false },
  { name: "__Secure-1PSID", domain: "google.com", needed: false },
  { name: "__Secure-3PSID", domain: "google.com", needed: false },
  { name: "SIDCC", domain: "google.com", needed: false },
  { name: "__Secure-1PSIDCC", domain: "google.com", needed: false },
  { name: "__Secure-3PSIDCC", domain: "google.com", needed: false },
];

export const ALLOW_FOR = 24 * 60 * 60 * 1000; // an Allow lasts this long at most
const PROVE_WITHIN = 2 * 60 * 1000; // how long a page has to answer hello's challenge
const OPENING = 15 * 1000; // how long the question's window may take to open
const LOCAL = /^http:\/\/127\.0\.0\.1(:\d{1,5})?$/; // where msgprune serves its page
const APP = /^[0-9a-f]{16,64}$/;
const WINDOW = { width: 480, height: 520 };

// What the key is used for; msgprune uses the same words (see extension.go).
export const PROOF = "msgprune helper proof v1";
export const SEAL = "msgprune helper seal v1";
const PRINT = "msgprune helper print v1";

async function get(chrome, key) {
  return (await chrome.storage.session.get(key))[key];
}

async function set(chrome, key, value) {
  await chrome.storage.session.set({ [key]: value });
}

async function drop(chrome, ...keys) {
  await chrome.storage.session.remove(keys);
}

const bytes = (text) => new TextEncoder().encode(text);
const hex = (buf) => [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, "0")).join("");
const base64 = (buf) => btoa(String.fromCharCode(...new Uint8Array(buf)));

async function hmac(key, text) {
  const k = await crypto.subtle.importKey("raw", key, { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  return new Uint8Array(await crypto.subtle.sign("HMAC", k, bytes(text)));
}

// installKey reads the key msgprune put in this extension's folder, or null if there's none (an
// extension loaded from somewhere else, which can't work with any msgprune).
export async function installKey(chrome) {
  try {
    const res = await fetch(chrome.runtime.getURL("install.json"), { cache: "no-store" });
    const raw = Uint8Array.from(atob((await res.json()).key), (c) => c.charCodeAt(0));
    return raw.length === 32 ? raw : null;
  } catch (_) {
    return null;
  }
}

// answer handles one message from a web page. Only msgprune's page gets anything.
export async function answer(chrome, message, sender, now = Date.now()) {
  const origin = msgpruneOrigin(sender);
  if (!origin) return { ok: false, reason: "not-msgprune" };
  const msg = message && typeof message === "object" ? message : {};
  switch (msg.type) {
    case "hello":
      return hello(chrome, origin, now);
    case "prove":
      return prove(chrome, msg, origin, now);
    case "signin":
      return signIn(chrome, msg, sender, origin, now);
    case "forget":
      return forget(chrome, msg, origin);
    default:
      return { ok: false, reason: "unknown" };
  }
}

// msgpruneOrigin is the sender's address if it's a page's own top frame served from this
// computer, which is where msgprune serves its page.
function msgpruneOrigin(sender) {
  if (!sender || !sender.tab || sender.frameId !== 0) return "";
  let origin = sender.origin;
  if (!origin && sender.url) {
    try { origin = new URL(sender.url).origin; } catch (_) { return ""; }
  }
  return LOCAL.test(origin || "") ? origin : "";
}

// hello says the helper is here, and sets the page a challenge only its msgprune can answer.
async function hello(chrome, origin, now) {
  const me = { ok: true, helper: "msgprune", version: chrome.runtime.getManifest().version };
  if (!(await installKey(chrome))) return { ...me, key: false };
  const nonce = randomId();
  await set(chrome, "challenge:" + origin, { nonce, at: now });
  return { ...me, key: true, nonce };
}

// prove checks the page's answer to the challenge: msgprune signs it with the key, together with
// its address and the name of its run. A page that gets this right belongs to the msgprune that
// wrote this extension's folder.
async function prove(chrome, msg, origin, now) {
  const app = String(msg.app || "");
  const challenge = await get(chrome, "challenge:" + origin);
  await drop(chrome, "challenge:" + origin); // one try for each challenge
  const key = await installKey(chrome);
  if (!key) return { ok: false, reason: "no-key" };
  if (!APP.test(app) || !challenge || now - challenge.at > PROVE_WITHIN) return { ok: false, reason: "unknown" };
  const want = hex(await hmac(key, [PROOF, origin, app, challenge.nonce].join("\n")));
  if (msg.proof !== want) return { ok: false, reason: "not-mine" };
  await set(chrome, "known:" + origin, { app, at: now });
  return { ok: true };
}

async function signIn(chrome, msg, sender, origin, now) {
  // app says which run of msgprune is asking: only its own page knows it. An Allow is for that
  // run, so another program that later serves a page from the same address has to start over.
  const app = String(msg.app || "");
  if (!APP.test(app)) return { ok: false, reason: "unknown" };
  const key = await installKey(chrome);
  if (!key) return { ok: false, reason: "no-key" };
  const allowed = await get(chrome, "allowed:" + origin);
  if (allowed && allowed.app === app && now - allowed.at < ALLOW_FOR) {
    return handOver(chrome, key, msg, sender, origin, app, now);
  }
  // Nothing is asked, or said, before the page has shown it's this helper's msgprune.
  const known = await get(chrome, "known:" + origin);
  if (!known || known.app !== app) return { ok: false, reason: "who" };
  if (msg.ask) return ask(chrome, app, sender, origin, now);
  // Not allowed: say how the question went, if there was one.
  const asking = await get(chrome, "asking:" + origin);
  if (asking && asking.app === app) {
    if (await stillAsking(chrome, asking, now)) return { ok: false, reason: "asking" };
    await drop(chrome, "asking:" + origin); // closed without an answer
    return { ok: false, reason: "closed" };
  }
  const denied = await get(chrome, "denied:" + origin);
  if (denied && denied.app === app) {
    await drop(chrome, "denied:" + origin);
    return { ok: false, reason: "denied" };
  }
  return { ok: false, reason: "not-allowed" };
}

// ask opens the question in a small window of its own.
async function ask(chrome, app, sender, origin, now) {
  // Only the tab the person is looking at may ask.
  if (!sender.tab.active) return { ok: false, reason: "not-in-front" };
  const asking = await get(chrome, "asking:" + origin);
  if (asking && asking.app === app && (await stillAsking(chrome, asking, now))) {
    if (asking.windowId !== undefined) {
      try { await chrome.windows.update(asking.windowId, { focused: true }); } catch (_) { /* just closed */ }
    }
    return { ok: false, reason: "asking" };
  }
  if (asking) await closeWindow(chrome, asking.windowId);
  await drop(chrome, "denied:" + origin);
  const question = { id: randomId(), app, origin, tabId: sender.tab.id, at: now };
  await set(chrome, "asking:" + origin, question); // before the window, which looks it up
  const win = { url: chrome.runtime.getURL("approve.html") + "#" + question.id, type: "popup", focused: true, ...WINDOW };
  let opened;
  try {
    opened = await chrome.windows.create({ ...win, ...(await centredOn(chrome, sender.tab.windowId)) });
  } catch (_) {
    try {
      opened = await chrome.windows.create(win); // wherever Chrome puts it
    } catch (_) {
      await drop(chrome, "asking:" + origin);
      return { ok: false, reason: "error" };
    }
  }
  await set(chrome, "asking:" + origin, { ...question, windowId: opened.id });
  return { ok: false, reason: "asking" };
}

async function handOver(chrome, key, msg, sender, origin, app, now) {
  // Chrome lets people limit an extension's site access; without Google's sites there's nothing to read.
  const origins = chrome.runtime.getManifest().host_permissions;
  if (!(await chrome.permissions.contains({ origins }))) return { ok: false, reason: "no-access" };
  const { cookies, missing } = await readSignIn(chrome);
  if (missing.length) return { ok: false, reason: "signed-out", missing };
  keepTab(chrome, sender.tab.id);
  const print = await fingerprint(key, cookies);
  if (msg.have && msg.have === print) return { ok: true, same: true, print };
  return { ok: true, sealed: await seal(key, origin, app, cookies, now), print };
}

async function forget(chrome, msg, origin) {
  const app = String(msg.app || "");
  for (const name of ["allowed:", "known:"]) {
    const have = await get(chrome, name + origin);
    if (have && have.app === app) await drop(chrome, name + origin);
  }
  return { ok: true };
}

// readSignIn reads the cookies msgprune uses, as this browser would send them to Messages for Web.
export async function readSignIn(chrome) {
  const cookies = {};
  const missing = [];
  for (const spec of COOKIES) {
    const found = await chrome.cookies.getAll({ url: CONFIG_URL, name: spec.name });
    const hit = found.find((c) => c.value && c.domain.replace(/^\./, "") === spec.domain);
    if (hit) cookies[spec.name] = hit.value;
    else if (spec.needed) missing.push(spec.name);
  }
  return { cookies, missing };
}

// seal locks the sign-in for one run of msgprune at one address: AES-256-GCM, with a key made
// from the install key. The page that carries it can't open it.
async function seal(key, origin, app, cookies, now) {
  const sealKey = await crypto.subtle.importKey("raw", await hmac(key, SEAL), "AES-GCM", false, ["encrypt"]);
  const iv = crypto.getRandomValues(new Uint8Array(12));
  const data = await crypto.subtle.encrypt({ name: "AES-GCM", iv, additionalData: bytes([SEAL, origin, app].join("\n")) },
    sealKey, bytes(JSON.stringify({ cookies, at: now })));
  return { iv: base64(iv), data: base64(data) };
}

// fingerprint lets msgprune's page ask "anything new?" without the sign-in being handed over
// again. It says nothing about the sign-in to anyone without the key.
async function fingerprint(key, cookies) {
  const text = Object.keys(cookies).sort().map((name) => name + "=" + cookies[name]).join("; ");
  return hex(await hmac(key, PRINT + "\n" + text));
}

// A tab that Chrome discards to save memory can't keep msgprune signed in during a long run, so
// ask Chrome to leave msgprune's tab alone.
function keepTab(chrome, tabId) {
  try {
    Promise.resolve(chrome.tabs.update(tabId, { autoDiscardable: false })).catch(() => {});
  } catch (_) { /* the tab is gone */ }
}

// stillAsking reports whether a question's window is open (or still opening).
async function stillAsking(chrome, asking, now) {
  if (asking.windowId === undefined) return now - asking.at < OPENING;
  try {
    await chrome.windows.get(asking.windowId);
    return true;
  } catch (_) {
    return false;
  }
}

async function closeWindow(chrome, id) {
  if (id === undefined) return;
  try { await chrome.windows.remove(id); } catch (_) { /* already closed */ }
}

async function centredOn(chrome, windowId) {
  try {
    const w = await chrome.windows.get(windowId);
    return {
      left: Math.round(w.left + (w.width - WINDOW.width) / 2),
      top: Math.round(w.top + Math.max(0, w.height - WINDOW.height) / 3),
    };
  } catch (_) {
    return {};
  }
}

function randomId() {
  return hex(crypto.getRandomValues(new Uint8Array(12)));
}

// ----- for the helper's own pages ---------------------------------------------------------------

// pending is the question with this id, if it's still waiting for an answer.
export async function pending(chrome, id) {
  const all = await chrome.storage.session.get(null);
  for (const [key, q] of Object.entries(all)) {
    if (key.startsWith("asking:") && q && q.id === id) return q;
  }
  return null;
}

// decide records the person's answer to a question.
export async function decide(chrome, id, allow, now = Date.now()) {
  const q = id && (await pending(chrome, id));
  if (!q) return false;
  await drop(chrome, "asking:" + q.origin);
  if (allow) await set(chrome, "allowed:" + q.origin, { app: q.app, origin: q.origin, at: now });
  else await set(chrome, "denied:" + q.origin, { app: q.app, at: now });
  return true;
}

// sharing lists who may read the sign-in right now.
export async function sharing(chrome, now = Date.now()) {
  const all = await chrome.storage.session.get(null);
  return Object.entries(all)
    .filter(([key, a]) => key.startsWith("allowed:") && a && now - a.at < ALLOW_FOR)
    .map(([, a]) => a);
}

// stop ends an Allow.
export async function stop(chrome, origin) {
  await drop(chrome, "allowed:" + origin);
}
