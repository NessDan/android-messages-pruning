// The question the helper asks before msgprune's page gets the sign-in.
import { decide, pending } from "./helper.js";

const id = location.hash.slice(1);
const question = id ? await pending(chrome, id) : null;

if (!question) {
  document.getElementById("gone").hidden = false;
} else {
  document.getElementById("where").textContent = new URL(question.origin).host;
  document.getElementById("question").hidden = false;
  const done = async (allow) => {
    await decide(chrome, id, allow);
    window.close();
  };
  const allow = document.getElementById("allow");
  allow.addEventListener("click", () => done(true));
  document.getElementById("deny").addEventListener("click", () => done(false));
  // A window that pops up under a click already on its way shouldn't be able to catch it.
  setTimeout(() => { allow.disabled = false; }, 700);
}
