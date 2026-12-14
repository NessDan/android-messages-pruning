import assert from "node:assert/strict";
import { createHmac, createDecipheriv } from "node:crypto";
import {
  existsSync,
  mkdirSync,
  readFileSync,
  statSync,
  writeFileSync,
} from "node:fs";
import { join } from "node:path";
import { after, before, describe, it } from "node:test";
import {
  CdpBrowser,
  MADE_COOKIES,
  REPO_ROOT,
  apiFetch,
  detectCapabilities,
  findChrome,
  getMsgpruneBinary,
  makeBrowserCookies,
  makeCurlPaste,
  makeTempDir,
  parseCsv,
  removeDir,
  requireCap,
  sha256File,
  sleep,
  startAppServer,
  until,
} from "../lib/harness.mjs";

const cleanups = [];
let bin;
let caps;
let chromePath;

before(async () => {
  bin = getMsgpruneBinary(cleanups);
  caps = await detectCapabilities(bin);
  chromePath = findChrome();
});

after(() => {
  for (const fn of cleanups.reverse()) fn();
});

function decryptSealed(keyBytes, origin, appInstance, sealed) {
  const sealKey = createHmac("sha256", keyBytes)
    .update("msgprune helper seal v1")
    .digest();
  const iv = Buffer.from(sealed.iv, "base64");
  const raw = Buffer.from(sealed.data, "base64");
  const cipherText = raw.subarray(0, raw.length - 16);
  const tag = raw.subarray(raw.length - 16);
  const decipher = createDecipheriv("aes-256-gcm", sealKey, iv);
  decipher.setAAD(
    Buffer.from(`msgprune helper seal v1\n${origin}\n${appInstance}`)
  );
  decipher.setAuthTag(tag);
  const plain = Buffer.concat([decipher.update(cipherText), decipher.final()]);
  return JSON.parse(plain.toString("utf8"));
}

const askExt = (tab, extId, msg) =>
  tab.run(
    `new Promise((done) => chrome.runtime.sendMessage(${JSON.stringify(
      extId
    )}, ${JSON.stringify(msg)}, (a) => { void chrome.runtime.lastError; done(a || null); }))`
  );

describe("Tier 1 Web App & Chrome Extension", () => {
  // ---- F5: Web App Security, Origin Redirect & Session Lifecycle ----
  it("[web][F5] app --demo --no-browser prints 127.0.0.1:#k= banner and sets security headers", async () => {
    const tmp = makeTempDir("msgprune-t1w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    cleanups.push(() => srv.stop());

    assert.match(srv.stdout(), /http:\/\/127\.0\.0\.1:\d+\/#k=[0-9a-f]{48}/);
    const rootRes = await apiFetch(srv.baseUrl, srv.key, "/");
    assert.equal(rootRes.status, 200);
    assert.equal(rootRes.headers.get("cache-control"), "no-store");
    assert.equal(rootRes.headers.get("x-content-type-options"), "nosniff");
    assert.equal(rootRes.headers.get("referrer-policy"), "no-referrer");
    assert.equal(rootRes.headers.get("x-frame-options"), "DENY");
    assert.match(
      rootRes.headers.get("content-security-policy") || "",
      /default-src 'self'/
    );
    await srv.stop();
  });

  it("[web][F5] headless Chrome strips #k= from address bar and renders Demo phone state", async () => {
    assert.ok(chromePath, "Chrome executable required for Web E2E");
    const tmp = makeTempDir("msgprune-t1w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until(
        "Demo phone pill",
        async () => (await tab.text("connection")) === "Demo phone"
      );
      const href = await tab.run("location.href");
      assert.doesNotMatch(href, /#k=/, "#k= must be stripped via history.replaceState");
      assert.ok(await tab.isVisible("connect-demo"));
      assert.equal(await tab.isVisible("space"), false);
      assert.equal(await tab.isVisible("clean"), false);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F5] GET /api/state enforces X-Msgprune-Key and exposes expected non-secret fields", async () => {
    const tmp = makeTempDir("msgprune-t1w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--data-dir", tmp], {
      isolatedHome: tmp,
    });
    try {
      const unauth = await apiFetch(srv.baseUrl, "", "state", { omitKey: true });
      assert.equal(unauth.status, 403);

      const auth = await apiFetch(srv.baseUrl, srv.key, "state");
      assert.equal(auth.status, 200);
      assert.equal(auth.json.connection, "none");
      assert.match(auth.json.instance, /^[0-9a-f]{32}$/);
      assert.ok(auth.json.extension?.path);
      assert.equal(auth.json.extension?.key, undefined);
    } finally {
      await srv.stop();
    }
  });

  it("[web][F5] clicking #quit stops server cleanly and renders stopped screen", async () => {
    assert.ok(chromePath, "Chrome executable required for Web E2E");
    const tmp = makeTempDir("msgprune-t1w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("Demo phone pill", async () => (await tab.text("connection")) === "Demo phone");
      await tab.click("quit");
      await until("stopped text", async () => {
        const body = await tab.run("document.body.innerText");
        return /msgprune has stopped/.test(body);
      });
      const exit = await Promise.race([
        srv.exitPromise,
        sleep(5000).then(() => null),
      ]);
      assert.ok(exit && exit.code === 0, `expected clean exit 0, got ${JSON.stringify(exit)}`);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F5] localhost URL redirects to 127.0.0.1 preserving #k= and Unpair disconnects", async (t) => {
    if (!requireCap(t, caps, "webLocalhostRedirect", "M2")) return;
    if (!requireCap(t, caps, "webUnpair", "M2")) return;
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--fake-backend", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`http://localhost:${srv.port}/#k=${srv.key}`);
      await until("redirect to 127.0.0.1", async () =>
        (await tab.run("location.hostname")) === "127.0.0.1"
      );
      await until("connection pill", async () => (await tab.text("connection")) === "Not connected");
      await tab.setInput("connect-paste", makeCurlPaste());
      await tab.click("connect-go");
      await until("Phone connected", async () => (await tab.text("connection")) === "Phone connected");
      const unpairBtn = await tab.run(`!!document.getElementById("unpair") && !!document.getElementById("unpair-go")`);
      assert.ok(unpairBtn, "unpair and unpair-go buttons should exist");
      await tab.click("unpair");
      await until("unpair dialog open", () => tab.run(`document.getElementById("unpair-dialog").open === true`));
      await tab.click("unpair-go");
      await until("Not connected after unpair", async () => (await tab.text("connection")) === "Not connected");
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  // ---- F6: Web App Interactive Scan, Filter & Clean-Up UI ----
  it("[web][F6] Web UI Demo Scan reveals Step 3 Report and Step 4 Clean Up with exact totals", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("scan-go enabled", () => tab.run(`!document.getElementById("scan-go").disabled`));
      await tab.click("scan-go");
      await until(
        "space section revealed",
        async () => (await tab.isVisible("space")) && /33,337/.test((await tab.text("space-totals")) || ""),
        20000
      );
      assert.ok(await tab.isVisible("clean"));
      const totals = await tab.text("space-totals");
      assert.match(totals, /33,337/);
      assert.match(totals, /30,518/);
      assert.match(totals, /2,819/);
      const rows = await tab.run(`document.querySelectorAll("#space-convs tr").length`);
      assert.equal(rows, 16, "header + top 15 conversation rows");
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F6] Web UI kind checkboxes, #older-than, and #skip-list dynamically update #preview", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("scan-go ready", () => tab.run(`!document.getElementById("scan-go").disabled`));
      await tab.click("scan-go");
      await until("preview populated", async () => /video/.test((await tab.text("preview")) || ""), 20000);
      const initialBtn = await tab.text("delete-go");

      // Change older-than to 2y and verify preview shrinks
      await tab.setInput("older-than", "2y");
      await until("preview updates for 2y", async () => (await tab.text("delete-go")) !== initialBtn);
      const twoYearText = await tab.text("delete-go");

      // Skip the top conversation in #skip-list
      await tab.run(`document.querySelector("#skip-list input[type=checkbox]").click()`);
      await until("skip count updates", async () => (await tab.text("skip-count")) === "(1)");
      await until("preview updates after skip", async () => (await tab.text("delete-go")) !== twoYearText);

      // Uncheck all kinds -> disabled Delete
      await tab.run(`for (const i of document.querySelectorAll("input[name=kind]:checked")) i.click();`);
      await until("pick at least one kind", async () => /Pick at least one kind/.test((await tab.text("preview")) || ""));
      assert.equal(await tab.run(`document.getElementById("delete-go").disabled`), true);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F6] Web UI delete confirmation modal enforces typing 'delete' then executes deletion", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("scan-go ready", () => tab.run(`!document.getElementById("scan-go").disabled`));
      await tab.click("scan-go");
      await until("clean ready", () => tab.isVisible("clean"), 20000);

      // Switch to other files (818 items) + older-than 2y for fast deletion
      await tab.run(`
        document.querySelector("input[name=kind][value=video]").click();
        document.querySelector("input[name=kind][value=other]").click();
      `);
      await tab.setInput("older-than", "2y");
      await until("preview shows files", async () => /file/.test((await tab.text("preview")) || ""));
      await until("delete-go enabled", () => tab.run(`!document.getElementById("delete-go").disabled`));

      await tab.click("delete-go");
      await until("confirm dialog open", () => tab.run(`document.getElementById("confirm").open`));
      assert.equal(await tab.run(`document.getElementById("confirm-go").disabled`), true);
      await tab.setInput("confirm-word", "wrong");
      assert.equal(await tab.run(`document.getElementById("confirm-go").disabled`), true);
      await tab.setInput("confirm-word", "delete");
      assert.equal(await tab.run(`document.getElementById("confirm-go").disabled`), false);
      await tab.click("confirm-go");

      await until("delete-result visible", () => tab.isVisible("delete-result"), 20000);
      assert.match(await tab.text("delete-result"), /Deleted .* No message with text was touched/);
      await until("preview resets to Nothing matches", async () => /Nothing matches/.test((await tab.text("preview")) || ""));
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F6] Web UI searchable >30 conversation filter, --limit canary, and --save-to work end-to-end", async (t) => {
    if (!requireCap(t, caps, "webFullConvList", "M2")) return;
    if (!requireCap(t, caps, "webLimitSaveTo", "M2")) return;
    if (!requireCap(t, caps, "goIndexCsv", "M1")) return;
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1w-");
    cleanups.push(() => removeDir(tmp));
    const saveDir = join(tmp, "web-saved");
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("scan-go ready", () => tab.run(`!document.getElementById("scan-go").disabled`));
      await tab.click("scan-go");
      await until("clean ready", () => tab.isVisible("clean"), 20000);

      await tab.run(`document.getElementById("skip-box").open = true`);
      const convCheckboxes = await tab.run(`document.querySelectorAll("#skip-list input[type=checkbox]").length`);
      assert.equal(convCheckboxes, 45, "all 45 demo conversations must be selectable without 30-item cap");

      const searchId = await tab.run(`document.getElementById("skip-search") ? "skip-search" : "conv-search"`);
      await tab.setInput(searchId, "0125");
      const visibleLabels = await tab.run(
        `Array.from(document.querySelectorAll("#skip-list label")).filter((l) => !l.hidden && l.offsetParent !== null).map((l) => l.textContent.trim())`
      );
      assert.equal(visibleLabels.length, 1, `expected 1 matching conv for 0125, got: ${JSON.stringify(visibleLabels)}`);
      assert.match(visibleLabels[0], /\(415\) 555-0125/);
      await tab.run(
        `Array.from(document.querySelectorAll("#skip-list label")).filter((l) => !l.hidden && l.offsetParent !== null)[0].querySelector("input[type=checkbox]").click()`
      );
      await until("skip-count updates", async () => (await tab.text("skip-count")) === "(1)");
      await tab.setInput(searchId, "");

      const limitId = await tab.run(`document.getElementById("clean-limit") ? "clean-limit" : "limit"`);
      await tab.setInput(limitId, "3");
      await tab.setInput("save-to", saveDir);
      await until("delete-go updates to 3 messages", async () =>
        /Delete 3 messages/.test((await tab.text("delete-go")) || "")
      );
      await until("delete-go enabled", () => tab.run(`!document.getElementById("delete-go").disabled`));

      await tab.click("delete-go");
      await until("confirm open", () => tab.run(`document.getElementById("confirm").open`));
      await tab.setInput("confirm-word", "delete");
      await tab.click("confirm-go");
      await until("delete-result visible", () => tab.isVisible("delete-result"), 20000);
      assert.match(await tab.text("delete-result"), /Deleted 3/);

      const indexPath = join(saveDir, "index.csv");
      assert.ok(existsSync(indexPath), "index.csv must exist after Web UI --save-to delete");
      const rows = parseCsv(readFileSync(indexPath, "utf8"));
      assert.equal(rows.length, 3);
      for (const r of rows) {
        const filePath = join(saveDir, r.filename);
        assert.ok(existsSync(filePath), `missing saved file: ${filePath}`);
        assert.equal(statSync(filePath).size, Number(r.bytes));
        assert.equal(sha256File(filePath), r.sha256);
      }
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F6] Web UI --fake-backend manual cURL paste pairing and connectAgain error visibility", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    if (!requireCap(t, caps, "webConnectAgainError", "M2")) return;
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1w-");
    cleanups.push(() => removeDir(tmp));
    const cfgPath = join(tmp, "fake-cfg.json");
    writeFileSync(
      cfgPath,
      JSON.stringify({ accountByCookie: { "bad-mismatch": "other@example.com" } }),
      "utf8"
    );
    const srv = await startAppServer(bin, ["--fake-backend", "--data-dir", tmp], {
      isolatedHome: tmp,
      env: { MSGPRUNE_FAKE_CONFIG: cfgPath },
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("connect-paste ready", () => tab.isVisible("connect-paste"));
      await tab.setInput("connect-paste", makeCurlPaste());
      await tab.click("connect-go");
      await until("Phone connected", async () => (await tab.text("connection")) === "Phone connected");
      await tab.click("connect-again");
      await tab.setInput("connect-paste", makeCurlPaste({ SID: "bad-mismatch" }));
      await tab.click("connect-go");
      await until("connect-error visible even during connectAgain", () => tab.isVisible("connect-error"));
      assert.match(await tab.text("connect-error"), /different|account|wrong|didn't work/i);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F5] QR code pairing (#qr-go -> /api/connect/qr) renders #qr-img SVG and pairs offline", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1w-qr-");
    cleanups.push(() => removeDir(tmp));
    const cfgPath = join(tmp, "fake-qr.json");
    writeFileSync(
      cfgPath,
      JSON.stringify({ confirmDelayMs: 1200, fastTimers: true }),
      "utf8"
    );
    const srv = await startAppServer(bin, ["--fake-backend", "--data-dir", tmp], {
      isolatedHome: tmp,
      env: { MSGPRUNE_FAKE_CONFIG: cfgPath },
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("qr-go visible", () => tab.isVisible("qr-go"));
      await tab.click("qr-go");
      await until(
        "qr-img SVG rendered",
        async () => {
          if (!(await tab.isVisible("qr-box"))) return false;
          const src = await tab.run(`document.getElementById("qr-img")?.getAttribute("src") || ""`);
          return src.startsWith("data:image/svg+xml") ? src : false;
        },
        10000
      );
      const src = await tab.run(`document.getElementById("qr-img").getAttribute("src")`);
      const svgText = decodeURIComponent(src.slice(src.indexOf(",") + 1));
      assert.match(svgText, /<svg\b/);
      assert.match(svgText, /<rect\b/);
      await until(
        "Phone connected after QR pairing",
        async () => (await tab.text("connection")) === "Phone connected",
        15000
      );
      assert.ok(await tab.isVisible("connect-done"));
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F5] 1-click Google Sign-In Window (#window-go -> /api/connect/window) pairs offline", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1w-win-");
    cleanups.push(() => removeDir(tmp));
    const cfgPath = join(tmp, "fake-win.json");
    writeFileSync(
      cfgPath,
      JSON.stringify({ emoji: "🦊", confirmDelayMs: 400, fastTimers: true }),
      "utf8"
    );
    const srv = await startAppServer(bin, ["--fake-backend", "--data-dir", tmp], {
      isolatedHome: tmp,
      env: { MSGPRUNE_FAKE_CONFIG: cfgPath },
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      assert.equal(st.json.browserAvailable, true);
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("window-go visible", () => tab.isVisible("window-go"));
      await tab.click("window-go");
      await until(
        "Phone connected after window sign-in",
        async () => (await tab.text("connection")) === "Phone connected",
        15000
      );
      assert.ok(await tab.isVisible("connect-done"));
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F6] Quick Cleanup Presets and native folder picker (#pick-folder) update filters and preview", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1w-presets-");
    cleanups.push(() => removeDir(tmp));
    const pickedDir = join(tmp, "picked-backup");
    mkdirSync(pickedDir, { recursive: true });
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
      env: { MSGPRUNE_FAKE_PICK_FOLDER: pickedDir },
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      assert.ok(st.json.defaultBackupDir, "state.defaultBackupDir should be populated");
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("scan-go ready", () => tab.run(`!document.getElementById("scan-go").disabled`));
      await tab.click("scan-go");
      await until("clean ready", () => tab.isVisible("clean"), 20000);

      await tab.click("preset-try5");
      assert.equal(await tab.run(`document.getElementById("limit").value`), "5");
      assert.equal(await tab.run(`document.getElementById("older-than").value`), "");
      assert.deepEqual(
        await tab.run(`[...document.querySelectorAll("input[name=kind]:checked")].map((i) => i.value)`),
        ["video"]
      );
      await until("try5 preview", async () => /Limited to the oldest 5 messages/.test((await tab.text("preview")) || ""));

      await tab.click("preset-videos-1y");
      assert.equal(await tab.run(`document.getElementById("limit").value`), "");
      assert.equal(await tab.run(`document.getElementById("older-than").value`), "1y");
      assert.deepEqual(
        await tab.run(`[...document.querySelectorAll("input[name=kind]:checked")].map((i) => i.value)`),
        ["video"]
      );

      await tab.click("preset-backup-6mo");
      assert.equal(await tab.run(`document.getElementById("older-than").value`), "6mo");
      assert.deepEqual(
        await tab.run(`[...document.querySelectorAll("input[name=kind]:checked")].map((i) => i.value).sort()`),
        ["image", "video"]
      );
      assert.equal(
        await tab.run(`document.getElementById("save-to").value`),
        st.json.defaultBackupDir
      );

      await tab.click("pick-folder");
      await until(
        "save-to populated by #pick-folder",
        async () => (await tab.run(`document.getElementById("save-to").value`)) === pickedDir
      );
      await until("preview reflects picked backup dir", async () => {
        const p = (await tab.text("preview")) || "";
        return /Copies of .* will be saved to /.test(p) && p.includes("picked-backup");
      });
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F6] On-demand phone media backup (onDemandMsgIds) previews phoneUpload and saves verified copies", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    if (!requireCap(t, caps, "goIndexCsv", "M1")) return;
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1w-od-");
    cleanups.push(() => removeDir(tmp));
    const saveDir = join(tmp, "ondemand-backup");
    const cfgPath = join(tmp, "fake-od.json");
    writeFileSync(
      cfgPath,
      JSON.stringify({
        account: "alice@example.com",
        fastTimers: true,
        onDemandMsgIds: ["m-ondemand"],
        convs: [{ id: "c1", name: "Alice" }],
        msgs: [
          {
            id: "m-ondemand",
            conv: "c1",
            time: "2023-01-01T12:00:00Z",
            on_phone: true,
            kind: "rcs",
            media: [{ id: "med-od", key: "AQ==", mime: "video/mp4", size: 2048 }],
          },
          {
            id: "m-direct",
            conv: "c1",
            time: "2023-01-02T12:00:00Z",
            on_phone: true,
            kind: "rcs",
            media: [{ id: "med-dir", key: "AQ==", mime: "video/mp4", size: 1024 }],
          },
        ],
      }),
      "utf8"
    );
    const srv = await startAppServer(bin, ["--fake-backend", "--data-dir", tmp], {
      isolatedHome: tmp,
      env: { MSGPRUNE_FAKE_CONFIG: cfgPath },
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("window-go visible", () => tab.isVisible("window-go"));
      await tab.click("window-go");
      await until("Phone connected", async () => (await tab.text("connection")) === "Phone connected", 15000);
      await until("scan-go enabled", () => tab.run(`!document.getElementById("scan-go").disabled`));
      await tab.click("scan-go");
      await until("clean ready", () => tab.isVisible("clean"), 15000);

      await tab.setInput("save-to", saveDir);
      await until("on-demand phoneUpload preview without missing-key warning", async () => {
        const p = (await tab.text("preview")) || "";
        return (
          /Copies of 2 messages will be saved/.test(p) &&
          /1 older message will be uploaded directly from your phone on demand/.test(p)
        );
      });
      assert.doesNotMatch((await tab.text("preview")) || "", /missing a download key/);

      await until("delete-go enabled", () => tab.run(`!document.getElementById("delete-go").disabled`));
      await tab.click("delete-go");
      await until("confirm open", () => tab.run(`document.getElementById("confirm").open`));
      await tab.setInput("confirm-word", "delete");
      await tab.click("confirm-go");
      await until("delete-result visible", () => tab.isVisible("delete-result"), 20000);
      const resText = (await tab.text("delete-result")) || "";
      assert.match(resText, /Deleted 2 videos/);
      assert.match(resText, /Copies saved: 2 files/);

      const indexPath = join(saveDir, "index.csv");
      assert.ok(existsSync(indexPath), "index.csv must exist after on-demand backup");
      const rows = parseCsv(readFileSync(indexPath, "utf8"));
      assert.equal(rows.length, 2);
      for (const r of rows) {
        const filePath = join(saveDir, r.filename);
        assert.ok(existsSync(filePath), `missing saved file: ${filePath}`);
        assert.equal(statSync(filePath).size, Number(r.bytes));
        assert.ok(Number(r.bytes) > 0);
        assert.equal(sha256File(filePath), r.sha256);
      }
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F8] Built-in USB mode switcher (#mode-usb / #mode-wireless) and /api/usb/status", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1w-usb-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const usbSt = await apiFetch(srv.baseUrl, srv.key, "usb/status");
      assert.equal(usbSt.status, 200);
      assert.equal(typeof usbSt.json.adbFound, "boolean");
      assert.equal(typeof usbSt.json.adbPath, "string");

      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("Demo phone pill", async () => (await tab.text("connection")) === "Demo phone");
      assert.equal(await tab.isVisible("wireless-view"), true);
      assert.equal(await tab.isVisible("usb-panel"), false);
      assert.equal(await tab.run(`document.getElementById("mode-wireless").getAttribute("aria-pressed")`), "true");

      await tab.click("mode-usb");
      assert.equal(await tab.isVisible("usb-panel"), true);
      assert.equal(await tab.isVisible("usb-doctor-go"), true);
      assert.equal(await tab.isVisible("usb-scan-go"), true);
      assert.equal(await tab.isVisible("wireless-view"), false);
      assert.equal(await tab.run(`document.getElementById("mode-usb").getAttribute("aria-pressed")`), "true");

      await tab.click("mode-wireless");
      assert.equal(await tab.isVisible("wireless-view"), true);
      assert.equal(await tab.isVisible("usb-panel"), false);
      assert.equal(await tab.run(`document.getElementById("mode-wireless").getAttribute("aria-pressed")`), "true");
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  // ---- F7: Chrome MV3 Extension Handover & Security Isolation ----
  it("[ext][F7] non-demo app writes extension folder with 0600 install.json 32-byte key and expected ID", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1e-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      const extDir = st.json.extension.path;
      const installJson = join(extDir, "install.json");
      assert.ok(existsSync(installJson), "install.json must exist");
      if (process.platform !== "win32") {
        const mode = statSync(installJson).mode & 0o777;
        assert.equal(mode, 0o600, "install.json permissions must be 0600");
      }
      const keyBuf = Buffer.from(JSON.parse(readFileSync(installJson, "utf8")).key, "base64");
      assert.equal(keyBuf.length, 32);

      const loaded = await browser.loadUnpacked(extDir);
      assert.equal(loaded.id, st.json.extension.ids[0]);
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[ext][F7] extension hello + /api/extension/prove + prove handshake succeeds for msgprune page", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1e-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      const extId = st.json.extension.ids[0];
      await browser.loadUnpacked(st.json.extension.path);
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("helper-go visible (implies hello+prove succeeded)", () => tab.isVisible("helper-go"));
      assert.equal(await tab.isVisible("helper-setup"), false);

      const hello = await askExt(tab, extId, { type: "hello" });
      assert.equal(hello.ok, true);
      assert.equal(hello.key, true);
      assert.match(hello.nonce, /^[0-9a-f]{24}$/);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[ext][F7] approve.html enforces 700ms delay on #allow and hands over AES-GCM sealed cookies", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1e-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      const extId = st.json.extension.ids[0];
      const keyBytes = Buffer.from(
        JSON.parse(readFileSync(join(st.json.extension.path, "install.json"), "utf8")).key,
        "base64"
      );
      await browser.loadUnpacked(st.json.extension.path);
      await browser.setCookies(makeBrowserCookies());

      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("helper-go visible", () => tab.isVisible("helper-go"));
      const clickAt = Date.now();
      await tab.click("helper-go");

      const qTarget = await browser.waitForTarget(`chrome-extension://${extId}/approve.html`);
      const qTab = await browser.attachTab(qTarget.targetId);
      await until("question visible", () => qTab.isVisible("question"));
      assert.equal(await qTab.text("where"), new URL(srv.baseUrl).host);
      // Verify #allow is initially disabled before 700ms elapses
      const initiallyDisabled = await qTab.run(`document.getElementById("allow").disabled`);
      assert.equal(initiallyDisabled, true, "#allow must start disabled for anti-clickjacking");

      await until("allow button enabled after 700ms", () => qTab.run(`!document.getElementById("allow").disabled`));
      const elapsed = Date.now() - clickAt;
      assert.ok(elapsed >= 600, `700ms delay elapsed too fast: ${elapsed}ms`);

      await qTab.click("allow");

      // Verify sealed cookies can now be fetched by page and decrypted only with install.json key
      const got = await until("sealed signin response", async () => {
        const r = await askExt(tab, extId, { type: "signin", app: st.json.instance });
        return r && r.ok ? r : null;
      });
      assert.ok(got.sealed?.iv && got.sealed?.data);
      assert.doesNotMatch(JSON.stringify(got), /sid-made-up/, "page must never see plaintext cookies");
      const unlocked = decryptSealed(keyBytes, srv.baseUrl, st.json.instance, got.sealed);
      assert.deepEqual(unlocked.cookies, MADE_COOKIES);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[ext][F7] extension popup.html lists active origin and Stop sharing revokes access", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1e-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      const extId = st.json.extension.ids[0];
      await browser.loadUnpacked(st.json.extension.path);
      await browser.setCookies(makeBrowserCookies());

      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("helper-go visible", () => tab.isVisible("helper-go"));
      await tab.click("helper-go");

      const qTarget = await browser.waitForTarget(`chrome-extension://${extId}/approve.html`);
      const qTab = await browser.attachTab(qTarget.targetId);
      await until("allow enabled", () => qTab.run(`document.getElementById("allow") && !document.getElementById("allow").disabled`));
      await qTab.click("allow");
      await until("allowed active", async () => (await askExt(tab, extId, { type: "signin", app: st.json.instance }))?.ok === true);

      const popup = await browser.openTab(`chrome-extension://${extId}/popup.html`);
      const itemText = await until("popup list populated", () => popup.run(`document.querySelector("#list li span")?.textContent`));
      assert.match(itemText, new RegExp(new URL(srv.baseUrl).host));
      await popup.run(`document.querySelector("#list li button").click()`);
      await until("popup shows none", () => popup.isVisible("none"));

      const afterRevoke = await askExt(tab, extId, { type: "signin", app: st.json.instance });
      assert.deepEqual(afterRevoke, { ok: false, reason: "not-allowed" });
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[ext][F7] extension rejects non-msgprune stranger page and never opens approve.html", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1e-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    const http = await import("node:http");
    const other = http.createServer((_req, res) => {
      res.writeHead(200, { "Content-Type": "text/html" });
      res.end("<!doctype html><title>stranger</title><h1>stranger</h1>");
    });
    await new Promise((r) => other.listen(0, "127.0.0.1", r));
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      const extId = st.json.extension.ids[0];
      await browser.loadUnpacked(st.json.extension.path);
      const stranger = await browser.openTab(`http://127.0.0.1:${other.address().port}/`);
      const hello = await askExt(stranger, extId, { type: "hello" });
      assert.equal(hello.ok, true);
      const badProve = await askExt(stranger, extId, {
        type: "prove",
        app: st.json.instance,
        proof: "0".repeat(64),
      });
      assert.deepEqual(badProve, { ok: false, reason: "not-mine" });
      const askAttempt = await askExt(stranger, extId, {
        type: "signin",
        app: st.json.instance,
        ask: true,
      });
      assert.deepEqual(askAttempt, { ok: false, reason: "who" });
      assert.equal(
        await browser.findTarget(`chrome-extension://${extId}/approve.html`),
        undefined
      );
    } finally {
      other.close();
      await browser.close();
      await srv.stop();
    }
  });

  // ---- F10: Hygiene, Signals & Multi-Cycle Determinism ----
  it("[web][F10] msgprune app handles SIGTERM and SIGINT cleanly without leaving hanging process", async () => {
    const tmp = makeTempDir("msgprune-t1f10-");
    cleanups.push(() => removeDir(tmp));
    const srv1 = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const r1 = await srv1.stop("SIGTERM");
    assert.ok(
      r1.code === 0 || r1.code === 130 || (process.platform === "win32" && r1.signal === "SIGTERM"),
      `unexpected SIGTERM exit: ${JSON.stringify(r1)}`
    );

    const srv2 = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const r2 = await srv2.stop("SIGINT");
    assert.ok(
      r2.code === 0 || r2.code === 130 || (process.platform === "win32" && r2.signal === "SIGINT"),
      `unexpected SIGINT exit: ${JSON.stringify(r2)}`
    );
  });

  it("[web][F10] Web UI multi-cycle scan -> delete -> re-scan preserves deterministic remaining counts", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1f10-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("scan-go enabled", () => tab.run(`!document.getElementById("scan-go").disabled`));
      await tab.click("scan-go");
      await until("space visible", () => tab.isVisible("space"), 20000);
      const r1 = await apiFetch(srv.baseUrl, srv.key, "report");
      assert.equal(r1.json.deletable.count, 30518);

      // Delete all audio (1,612 items) via UI controls
      await tab.run(`
        document.querySelector("input[name=kind][value=video]").click();
        document.querySelector("input[name=kind][value=audio]").click();
      `);
      await until("audio preview ready", async () => /1,612/.test((await tab.text("delete-go")) || ""));
      await until("delete-go enabled", () => tab.run(`!document.getElementById("delete-go").disabled`));
      await tab.click("delete-go");
      await tab.setInput("confirm-word", "delete");
      await tab.click("confirm-go");
      await until("delete finished", () => tab.isVisible("delete-result"), 25000);

      // Re-scan via UI button ("Scan again")
      await until("scan-go enabled", () => tab.run(`!document.getElementById("scan-go").disabled`));
      await tab.click("scan-go");
      await until("rescan complete", async () => {
        const rep = await apiFetch(srv.baseUrl, srv.key, "report");
        return rep.json.deletable?.count === 30518 - 1612 ? rep.json : null;
      }, 20000);
      const r2 = await apiFetch(srv.baseUrl, srv.key, "report");
      assert.equal(r2.json.withText.count, 2819);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[ext][F10] extension setup files are idempotent across restarts and install.json key persists", async () => {
    const tmp = makeTempDir("msgprune-t1f10-");
    cleanups.push(() => removeDir(tmp));
    const srv1 = await startAppServer(bin, ["--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const st1 = await apiFetch(srv1.baseUrl, srv1.key, "state");
    const key1 = readFileSync(join(st1.json.extension.path, "install.json"), "utf8");
    await srv1.stop();

    const srv2 = await startAppServer(bin, ["--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const st2 = await apiFetch(srv2.baseUrl, srv2.key, "state");
    const key2 = readFileSync(join(st2.json.extension.path, "install.json"), "utf8");
    await srv2.stop();

    assert.equal(key1, key2, "install.json key must persist across restarts");
  });

  it("[ext][F10] extension never leaks non-Messages cookies (mail OSID, NID, youtube SID)", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t1e-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      const extId = st.json.extension.ids[0];
      const keyBytes = Buffer.from(
        JSON.parse(readFileSync(join(st.json.extension.path, "install.json"), "utf8")).key,
        "base64"
      );
      await browser.loadUnpacked(st.json.extension.path);
      await browser.setCookies(makeBrowserCookies());

      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("helper-go visible", () => tab.isVisible("helper-go"));
      await tab.click("helper-go");
      const qTarget = await browser.waitForTarget(`chrome-extension://${extId}/approve.html`);
      const qTab = await browser.attachTab(qTarget.targetId);
      await until("allow enabled", () => qTab.run(`!document.getElementById("allow").disabled`));
      await qTab.click("allow");

      const got = await until("sealed response", async () => {
        const r = await askExt(tab, extId, { type: "signin", app: st.json.instance });
        return r && r.ok ? r : null;
      });
      const unlocked = decryptSealed(keyBytes, srv.baseUrl, st.json.instance, got.sealed);
      assert.equal(unlocked.cookies.NID, undefined);
      assert.equal(unlocked.cookies.OSID, MADE_COOKIES.OSID);
      assert.equal(unlocked.cookies.SID, MADE_COOKIES.SID);
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F10] Web App creates all files inside --data-dir and leaves repo checkout clean", async () => {
    const tmp = makeTempDir("msgprune-t1f10-");
    cleanups.push(() => removeDir(tmp));
    const dataDir = join(tmp, "custom-data");
    mkdirSync(dataDir, { recursive: true });
    const srv = await startAppServer(bin, ["--demo", "--data-dir", dataDir], {
      isolatedHome: tmp,
    });
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      assert.ok(st.json.dataDir.endsWith("demo"));
      assert.ok(existsSync(join(dataDir, "demo", "msgprune.log")));
      // Ensure no stray data/ or demo/ in repo root
      assert.equal(existsSync(join(REPO_ROOT, "demo")), false);
    } finally {
      await srv.stop();
    }
  });
});
