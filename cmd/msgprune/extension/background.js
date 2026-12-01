// The msgprune sign-in helper's background script. It answers msgprune's page (see helper.js)
// and does nothing else: no page is read or changed, and nothing is sent anywhere.
import { answer } from "./helper.js";

chrome.runtime.onMessageExternal.addListener((message, sender, respond) => {
  answer(chrome, message, sender).then(respond, () => respond({ ok: false, reason: "error" }));
  return true; // the answer comes later
});
