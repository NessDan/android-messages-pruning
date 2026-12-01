// Runs the helper's side of one hand-over, for msgprune's own tests (in Go) to play msgprune's
// side against: `go test` starts this, answers the challenge it prints, and unlocks what comes out.
//
//   node handover.mjs <key, base64> <origin> <app>
//
// It prints the challenge's nonce, reads msgprune's proof from its input, and prints the result.
import { createInterface } from "node:readline";

import { answer, decide } from "../../extension/helper.js";
import { fakeChrome } from "./fake-chrome.mjs";

const [key, origin, app] = process.argv.slice(2);
const chrome = fakeChrome({ key: Buffer.from(key, "base64") });
const page = { origin, frameId: 0, tab: { id: 7, windowId: 1, active: true } };

const hello = await answer(chrome, { type: "hello" }, page);
console.log(hello.nonce);
const lines = createInterface({ input: process.stdin })[Symbol.asyncIterator]();
const proof = (await lines.next()).value;
const known = await answer(chrome, { type: "prove", app, proof }, page);
let handed = null;
if (known.ok) {
  await answer(chrome, { type: "signin", app, ask: true }, page);
  const [opts] = chrome.windows.values();
  await decide(chrome, opts.url.split("#")[1], true);
  handed = await answer(chrome, { type: "signin", app }, page);
}
console.log(JSON.stringify({ known, handed }));
process.exit(0);
