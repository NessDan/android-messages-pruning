// A stand-in for Chrome, for testing the sign-in helper's rules without a browser.
import assert from "node:assert/strict";

import { PROOF, SEAL } from "../../extension/helper.js";

export const KEY = Uint8Array.from({ length: 32 }, (_, i) => i + 1);

export const signedIn = [
  { name: "SID", value: "sid", domain: ".google.com" },
  { name: "HSID", value: "hsid", domain: ".google.com" },
  { name: "SSID", value: "ssid", domain: ".google.com" },
  { name: "APISID", value: "apisid", domain: ".google.com" },
  { name: "SAPISID", value: "sapisid", domain: ".google.com" },
  { name: "OSID", value: "osid", domain: "messages.google.com" },
  { name: "__Secure-1PSIDTS", value: "ts1", domain: ".google.com" },
  // Not msgprune's business:
  { name: "NID", value: "nid", domain: ".google.com" },
  { name: "OSID", value: "mail-osid", domain: "mail.google.com" },
  { name: "SID", value: "youtube-sid", domain: ".youtube.com" },
];

export const base64 = (buf) => Buffer.from(buf).toString("base64");

// A cookie goes to Messages for Web if its site is messages.google.com or a parent of it.
const sentToMessages = (c) => ["messages.google.com", "google.com"].includes(c.domain.replace(/^\./, ""));

// fakeChrome is the parts of Chrome the helper uses. key is the install key in the extension's
// folder (null: an extension msgprune didn't set up).
export function fakeChrome({ cookies = signedIn, key = KEY } = {}) {
  const mem = {};
  const windows = new Map();
  const chrome = {
    cookies: structuredClone(cookies),
    windows,
    kept: [],
    key,
    siteAccess: true,
    refusePlaces: false, // Chrome turning down a window at a spot that's off every screen
    runtime: {
      getManifest: () => ({ version: "1.0.0", host_permissions: ["*://google.com/*", "https://messages.google.com/*"] }),
      getURL: (path) => (path === "install.json"
        ? "data:application/json," + encodeURIComponent(JSON.stringify(chrome.key ? { key: base64(chrome.key) } : {}))
        : "chrome-extension://helper/" + path),
    },
    permissions: { contains: async ({ origins }) => chrome.siteAccess && origins.length === 2 },
    storage: { session: {
      get: async (key) => (key === null ? structuredClone(mem) : key in mem ? { [key]: structuredClone(mem[key]) } : {}),
      set: async (items) => { Object.assign(mem, structuredClone(items)); },
      remove: async (keys) => { for (const k of [].concat(keys)) delete mem[k]; },
    } },
  };
  chrome.cookies.getAll = async ({ url, name }) => {
    assert.equal(url, "https://messages.google.com/web/config");
    return chrome.cookies.filter((c) => c.name === name && sentToMessages(c));
  };
  let nextWindow = 100;
  chrome.windows.create = async (opts) => {
    if (chrome.refusePlaces && "left" in opts) throw new Error("Invalid value for bounds.");
    const id = nextWindow++;
    windows.set(id, opts);
    return { id };
  };
  chrome.windows.get = async (id) => {
    if (id !== 1 && !windows.has(id)) throw new Error("No window with id: " + id);
    return { id, left: -1500, top: 50, width: 1200, height: 800 }; // on a screen to the left
  };
  chrome.windows.update = async () => ({});
  chrome.windows.remove = async (id) => { windows.delete(id); };
  chrome.tabs = { update: async (id, props) => { chrome.kept.push([id, props]); return {}; } };
  return chrome;
}

async function hmac(key, text) {
  const k = await crypto.subtle.importKey("raw", key, { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  return new Uint8Array(await crypto.subtle.sign("HMAC", k, new TextEncoder().encode(text)));
}

// proofFor is msgprune's answer to the helper's challenge (msgprune itself does this in Go).
export async function proofFor(key, origin, app, nonce) {
  return Buffer.from(await hmac(key, [PROOF, origin, app, nonce].join("\n"))).toString("hex");
}

// open unlocks what the helper handed over, as msgprune does (in Go). It throws without the
// right key, address and run.
export async function open(key, origin, app, sealed) {
  const sealKey = await crypto.subtle.importKey("raw", await hmac(key, SEAL), "AES-GCM", false, ["decrypt"]);
  const plain = await crypto.subtle.decrypt({ name: "AES-GCM", iv: Buffer.from(sealed.iv, "base64"),
    additionalData: new TextEncoder().encode([SEAL, origin, app].join("\n")) }, sealKey, Buffer.from(sealed.data, "base64"));
  return JSON.parse(new TextDecoder().decode(plain));
}
