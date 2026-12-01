// The toolbar button: who may read the sign-in right now, and a way to stop it.
import { sharing, stop } from "./helper.js";

async function show() {
  const list = document.getElementById("list");
  const shared = await sharing(chrome);
  document.getElementById("none").hidden = shared.length > 0;
  list.replaceChildren(...shared.map((a) => {
    const item = document.createElement("li");
    const since = new Date(a.at).toLocaleTimeString(undefined, { timeStyle: "short" });
    const text = document.createElement("span");
    text.textContent = `Sharing this browser's Google sign-in for Messages with msgprune at ${new URL(a.origin).host}, since ${since}.`;
    const button = document.createElement("button");
    button.type = "button";
    button.textContent = "Stop sharing";
    button.addEventListener("click", async () => {
      await stop(chrome, a.origin);
      show();
    });
    item.append(text, button);
    return item;
  }));
}

show();
