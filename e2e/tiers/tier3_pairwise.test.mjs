import assert from "node:assert/strict";
import { createHmac, createDecipheriv } from "node:crypto";
import {
  cpSync,
  existsSync,
  readdirSync,
  readFileSync,
  statSync,
  writeFileSync,
} from "node:fs";
import { join } from "node:path";
import { after, before, describe, it } from "node:test";
import {
  CdpBrowser,
  apiFetch,
  detectCapabilities,
  findChrome,
  getMsgpruneBinary,
  makeBrowserCookies,
  makeCurlPaste,
  makeTempDir,
  parseCsv,
  readJsonl,
  removeDir,
  requireCap,
  runCli,
  sha256File,
  sleep,
  startAppServer,
  until,
} from "../lib/harness.mjs";

const cleanups = [];
let bin;
let caps;
let chromePath;
let demoScanTemplate;

before(async () => {
  bin = getMsgpruneBinary(cleanups);
  caps = await detectCapabilities(bin);
  chromePath = findChrome();
  demoScanTemplate = makeTempDir("msgprune-t3-demo-tpl-");
  cleanups.push(() => removeDir(demoScanTemplate));
  const res = await runCli(bin, ["--demo", "--data-dir", demoScanTemplate, "scan"], {
    isolatedHome: demoScanTemplate,
  });
  assert.equal(res.code, 0, res.stderr);
});

after(() => {
  for (const fn of cleanups.reverse()) fn();
});

function freshDemoFromTemplate() {
  const dir = makeTempDir("msgprune-t3-");
  cleanups.push(() => removeDir(dir));
  cpSync(demoScanTemplate, dir, { recursive: true });
  return dir;
}

function decryptSealed(keyBytes, origin, appInstance, sealed) {
  const sealKey = createHmac("sha256", keyBytes)
    .update("msgprune helper seal v1")
    .digest();
  const iv = Buffer.from(sealed.iv, "base64");
  const raw = Buffer.from(sealed.data, "base64");
  const decipher = createDecipheriv("aes-256-gcm", sealKey, iv);
  decipher.setAAD(Buffer.from(`msgprune helper seal v1\n${origin}\n${appInstance}`));
  decipher.setAuthTag(raw.subarray(raw.length - 16));
  const plain = Buffer.concat([
    decipher.update(raw.subarray(0, raw.length - 16)),
    decipher.final(),
  ]);
  return JSON.parse(plain.toString("utf8"));
}

const askExt = (tab, extId, msg) =>
  tab.run(
    `new Promise((done) => chrome.runtime.sendMessage(${JSON.stringify(
      extId
    )}, ${JSON.stringify(msg)}, (a) => { void chrome.runtime.lastError; done(a || null); }))`
  );

describe("Tier 3 Cross-Feature Pairwise Combinations", () => {
  it("[cli] Pairwise: --types image,audio + --older-than 2018-01-01 + --only + --skip + --limit 4 + --save-to", async () => {
    const tmp = freshDemoFromTemplate();
    const saveDir = join(tmp, "saved");
    const res = await runCli(
      bin,
      [
        "--demo",
        "--data-dir",
        tmp,
        "prune",
        "--types",
        "image,audio",
        "--older-than",
        "2018-01-01",
        "--only",
        "Priya Shah",
        "--skip",
        "Jordan Lee",
        "--limit",
        "4",
        "--save-to",
        saveDir,
        "--apply",
        "--yes",
      ],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.stdout, /Deleted 4 messages/);

    const jFile = readdirSync(join(tmp, "demo", "journals")).find((f) =>
      f.endsWith("-prune.jsonl")
    );
    const events = readJsonl(join(tmp, "demo", "journals", jFile));
    const deleted = events.filter((e) => e.event === "deleted");
    assert.equal(deleted.length, 4);
    for (const d of deleted) {
      assert.match(d.conversation, /Priya Shah/);
      assert.ok(new Date(d.time) < new Date("2018-01-01T00:00:00Z"));
    }
    const end = events.find((e) => e.event === "run_end");
    const saved = events.filter((e) => e.event === "saved");
    assert.equal(saved.length, 4);
    assert.equal(end.saved, 4);
    for (const s of saved) {
      assert.ok(Array.isArray(s.files) && s.files.length > 0, `missing files in ${JSON.stringify(s)}`);
      for (const file of s.files) {
        assert.ok(existsSync(file) && statSync(file).size > 0, `missing/empty saved file: ${file}`);
      }
    }
    const indexPath = join(saveDir, "index.csv");
    assert.ok(existsSync(indexPath), "index.csv must exist");
    const csvRows = parseCsv(readFileSync(indexPath, "utf8"));
    assert.equal(csvRows.length, 4);
    for (const r of csvRows) {
      const filePath = join(saveDir, r.filename);
      assert.ok(existsSync(filePath), `missing file from index.csv: ${filePath}`);
      assert.equal(statSync(filePath).size, Number(r.bytes));
      assert.equal(sha256File(filePath), r.sha256);
    }
  });

  it("[cli] Pairwise: CLI scan -> delete --limit 5 -> status -> incremental scan -> delete next 5", async () => {
    const tmp = freshDemoFromTemplate();
    const d1 = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "other", "--apply", "--yes", "--limit", "5"],
      { isolatedHome: tmp }
    );
    assert.equal(d1.code, 0);
    const st1 = await runCli(bin, ["--demo", "--data-dir", tmp, "status"], {
      isolatedHome: tmp,
    });
    assert.match(st1.stdout, /33,332 messages/);

    const scan2 = await runCli(bin, ["--demo", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
    });
    assert.equal(scan2.code, 0);

    const d2 = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "other", "--apply", "--yes", "--limit", "5"],
      { isolatedHome: tmp }
    );
    assert.equal(d2.code, 0);
    const ids = JSON.parse(readFileSync(join(tmp, "demo", "demo-state.json"), "utf8"));
    assert.equal(ids.length, 10);
    assert.equal(new Set(ids).size, 10);
  });

  it("[cli] Pairwise: --no-check + --save-to + --types other + --limit 4", async () => {
    const tmp = freshDemoFromTemplate();
    const saveDir = join(tmp, "saved-other");
    const res = await runCli(
      bin,
      [
        "--demo",
        "--data-dir",
        tmp,
        "prune",
        "--types",
        "other",
        "--limit",
        "4",
        "--save-to",
        saveDir,
        "--no-check",
        "--apply",
        "--yes",
      ],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.stdout, /Deleted 4 messages/);
    const jFile = readdirSync(join(tmp, "demo", "journals")).find((f) =>
      f.endsWith("-prune.jsonl")
    );
    const entries = readJsonl(join(tmp, "demo", "journals", jFile));
    const end = entries.find((e) => e.event === "run_end");
    const check = entries.find((e) => e.event === "checking");
    assert.ok(check && (check.by === "nothing" || check.by === "notices"));
    assert.equal(end.deleted, 4);
    assert.ok(end.saved >= 4, `expected >=4 saved files, got ${end.saved}`);
    const savedEvents = entries.filter((e) => e.event === "saved");
    assert.equal(savedEvents.length, 4);
    for (const s of savedEvents) {
      assert.ok(Array.isArray(s.files) && s.files.length > 0);
      for (const file of s.files) {
        assert.ok(existsSync(file) && statSync(file).size > 0, `saved file missing/empty: ${file}`);
      }
    }
    const indexPath = join(saveDir, "index.csv");
    assert.ok(existsSync(indexPath), "index.csv must exist for --save-to");
    const rows = parseCsv(readFileSync(indexPath, "utf8"));
    assert.equal(rows.length, end.saved);
    for (const r of rows) {
      const filePath = join(saveDir, r.filename);
      assert.ok(existsSync(filePath), `missing file from index.csv: ${filePath}`);
      assert.equal(statSync(filePath).size, Number(r.bytes));
      assert.equal(sha256File(filePath), r.sha256);
    }
  });

  it("[cli] Pairwise: --fake-backend + --save-to + --skip-pinned + --only-groups + --direction sent", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    if (!requireCap(t, caps, "richFilters", "M2")) return;
    if (!requireCap(t, caps, "goIndexCsv", "M1")) return;
    const tmp = makeTempDir("msgprune-t3-fb-");
    const saveDir = join(tmp, "saved-fb");
    cleanups.push(() => removeDir(tmp));

    const cfgPath = join(tmp, "cfg-pinned.json");
    writeFileSync(cfgPath, JSON.stringify({ pinnedConvIds: ["c1"] }), "utf8");
    const env = { MSGPRUNE_FAKE_CONFIG: cfgPath };

    const pair = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "pair", "--paste"],
      { isolatedHome: tmp, env, input: `${makeCurlPaste()}\n` }
    );
    assert.equal(pair.code, 0, pair.stderr);
    assert.match(pair.stdout, /Paired\./);

    const scan = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
      env,
    });
    assert.equal(scan.code, 0, scan.stderr);

    const preInv = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    const msgById = new Map();
    const convById = new Map();
    for (const conv of Object.values(preInv.conversations)) {
      convById.set(conv.id, conv);
      for (const m of conv.items || []) {
        msgById.set(m.id, { conv, msg: m });
      }
    }
    assert.ok(
      Array.from(convById.values()).some((c) => c.pinned),
      "expected at least one pinned conversation in preInv so --skip-pinned cannot pass vacuously"
    );

    const dry = await runCli(
      bin,
      [
        "--fake-backend",
        "--data-dir",
        tmp,
        "prune",
        "--types",
        "image,video",
        "--skip-pinned",
        "--only-groups",
        "--direction",
        "sent",
      ],
      { isolatedHome: tmp, env }
    );
    assert.equal(dry.code, 0, dry.stderr);
    assert.match(dry.stdout, /PRUNE PREVIEW/);
    assert.match(dry.stdout, /skipping pinned conversations/);
    assert.match(dry.stdout, /group chats only/);
    assert.match(dry.stdout, /sent only/);

    const apply = await runCli(
      bin,
      [
        "--fake-backend",
        "--data-dir",
        tmp,
        "prune",
        "--types",
        "image,video",
        "--skip-pinned",
        "--only-groups",
        "--direction",
        "sent",
        "--limit",
        "4",
        "--save-to",
        saveDir,
        "--apply",
        "--yes",
      ],
      { isolatedHome: tmp, env }
    );
    assert.equal(apply.code, 0, apply.stderr);
    assert.match(apply.stdout, /Deleted 4 messages/);

    const jFile = readdirSync(join(tmp, "journals")).find((f) => f.endsWith("-prune.jsonl"));
    const entries = readJsonl(join(tmp, "journals", jFile));
    const runStart = entries.find((e) => e.event === "run_start");
    assert.equal(runStart.save_to, saveDir);
    const deleted = entries.filter((e) => e.event === "deleted");
    assert.equal(deleted.length, 4);
    for (const d of deleted) {
      const ref = msgById.get(d.message);
      assert.ok(ref, `deleted message ${d.message} must exist in preInv`);
      assert.equal(ref.conv.group, true, `expected group chat for ${d.message}`);
      assert.ok(!ref.conv.pinned, `expected non-pinned chat for ${d.message}`);
      assert.equal(ref.msg.out, true, `expected sent message for ${d.message}`);
      assert.ok(!ref.msg.has_text, `expected no text on ${d.message}`);
    }
    const saved = entries.filter((e) => e.event === "saved");
    assert.equal(saved.length, 4);
    for (const s of saved) {
      assert.ok(Array.isArray(s.files) && s.files.length > 0);
      for (const file of s.files) {
        assert.ok(existsSync(file) && statSync(file).size > 0);
      }
    }
    const end = entries.find((e) => e.event === "run_end");
    assert.equal(end.deleted, 4);
    assert.equal(end.saved, 4);
    assert.equal(end.failed, 0);

    const indexPath = join(saveDir, "index.csv");
    assert.ok(existsSync(indexPath), "index.csv must exist");
    const rows = parseCsv(readFileSync(indexPath, "utf8"));
    assert.equal(rows.length, 4);
    for (const r of rows) {
      const filePath = join(saveDir, r.filename);
      assert.ok(existsSync(filePath), `missing file from index.csv: ${filePath}`);
      assert.equal(statSync(filePath).size, Number(r.bytes));
      assert.equal(sha256File(filePath), r.sha256);
    }

    const unpair = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "unpair"], {
      isolatedHome: tmp,
      env,
    });
    assert.equal(unpair.code, 0, unpair.stderr);
    assert.match(unpair.stdout, /Unpaired\./);
  });

  it("[web] Pairwise: Web UI Scan -> Stop -> Reload -> Resume -> Filter -> Delete", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t3w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("scan-go ready", () => tab.run(`!document.getElementById("scan-go").disabled`));
      await tab.click("scan-go");
      await tab.run(`api("stop", {}).catch(() => {})`).catch(() => {});
      await until("idle", async () => !(await apiFetch(srv.baseUrl, srv.key, "state")).json.job?.running);

      await tab.run("location.reload()");
      await until("Demo phone", async () => (await tab.text("connection")) === "Demo phone");
      await tab.click("scan-go");
      await until(
        "resumed scan complete and idle",
        async () => {
          const st = await apiFetch(srv.baseUrl, srv.key, "state");
          return st.json?.scan?.complete === true && !st.json?.job?.running && (await tab.isVisible("clean"));
        },
        20000
      );

      // Select other files + 2y + skip top conv
      await tab.run(`
        document.querySelector("input[name=kind][value=video]").click();
        document.querySelector("input[name=kind][value=other]").click();
      `);
      await tab.setInput("older-than", "2y");
      await tab.run(`document.querySelector("#skip-list input[type=checkbox]").click()`);
      await until(
        "preview ready and delete-go enabled",
        async () =>
          /file/.test((await tab.text("preview")) || "") &&
          (await tab.run(`!document.getElementById("delete-go").disabled`))
      );
      await tab.click("delete-go");
      await until("confirm dialog open", () => tab.run(`document.getElementById("confirm").open === true`));
      await tab.setInput("confirm-word", "delete");
      await tab.click("confirm-go");
      await until("delete result", () => tab.isVisible("delete-result"), 25000);
      assert.match(await tab.text("delete-result"), /Deleted /);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web] Pairwise: Web UI Scan+Delete -> CLI status & incremental scan cross-surface parity", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t3w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await tab.click("scan-go");
      await until("clean visible", () => tab.isVisible("clean"), 20000);
      await tab.run(`
        document.querySelector("input[name=kind][value=video]").click();
        document.querySelector("input[name=kind][value=other]").click();
      `);
      await until("818 files preview", async () => /818/.test((await tab.text("delete-go")) || ""));
      await tab.click("delete-go");
      await tab.setInput("confirm-word", "delete");
      await tab.click("confirm-go");
      await until("delete result", () => tab.isVisible("delete-result"), 25000);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }

    // Now verify via CLI on the exact same --data-dir
    const st = await runCli(bin, ["--demo", "--data-dir", tmp, "status"], {
      isolatedHome: tmp,
    });
    assert.equal(st.code, 0);
    assert.match(st.stdout, /32,519 messages/); // 33,337 - 818
    const cliDryRun = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "other"],
      { isolatedHome: tmp }
    );
    assert.equal(cliDryRun.code, 0);
    assert.match(cliDryRun.stdout, /Nothing to do\./);
  });

  it("[web] Pairwise: CLI scan -> Web UI immediate Step 3/4 load -> Preview & Delete", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = freshDemoFromTemplate();
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until(
        "space & clean visible immediately from CLI scan",
        async () => (await tab.isVisible("clean")) && /33,337/.test((await tab.text("space-totals")) || ""),
        10000
      );
      assert.match(await tab.text("space-totals"), /33,337/);
      await tab.run(`
        document.querySelector("input[name=kind][value=video]").click();
        document.querySelector("input[name=kind][value=other]").click();
      `);
      await tab.setInput("older-than", "2y");
      await until("preview ready", async () => /file/.test((await tab.text("preview")) || ""));
      await tab.click("delete-go");
      await tab.setInput("confirm-word", "delete");
      await tab.click("confirm-go");
      await until("delete result", () => tab.isVisible("delete-result"), 25000);
      assert.match(await tab.text("delete-result"), /Deleted /);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[ext][web] Pairwise: Extension approve + Chrome cookie refresh (__Secure-1PSIDTS rotated) yields new sealed payload", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t3e-");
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

      const first = await until("first sealed", async () => {
        const r = await askExt(tab, extId, { type: "signin", app: st.json.instance });
        return r && r.ok ? r : null;
      });
      assert.deepEqual(
        await askExt(tab, extId, { type: "signin", app: st.json.instance, have: first.print }),
        { ok: true, same: true, print: first.print }
      );

      // Rotate __Secure-1PSIDTS in Chrome
      await browser.setCookies([
        {
          name: "__Secure-1PSIDTS",
          value: "ts-made-up-rotated-2",
          domain: ".google.com",
          path: "/",
          httpOnly: true,
          secure: true,
        },
      ]);
      const second = await askExt(tab, extId, {
        type: "signin",
        app: st.json.instance,
        have: first.print,
      });
      assert.equal(second.ok, true);
      assert.notEqual(second.print, first.print);
      const unlocked = decryptSealed(keyBytes, srv.baseUrl, st.json.instance, second.sealed);
      assert.equal(unlocked.cookies["__Secure-1PSIDTS"], "ts-made-up-rotated-2");
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[ext][web] Pairwise: Extension approve -> popup.html Stop sharing -> Web UI re-prompts approve.html cleanly", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t3e-");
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

      const q1 = await browser.attachTab(
        (await browser.waitForTarget(`chrome-extension://${extId}/approve.html`)).targetId
      );
      await until("allow1 enabled", () => q1.run(`!document.getElementById("allow").disabled`));
      await q1.click("allow");
      await until("allowed", async () => (await askExt(tab, extId, { type: "signin", app: st.json.instance }))?.ok === true);

      const popup = await browser.openTab(`chrome-extension://${extId}/popup.html`);
      await until("popup item", () => popup.run(`document.querySelector("#list li button") !== null`));
      await popup.run(`document.querySelector("#list li button").click()`);
      await until("popup empty", () => popup.isVisible("none"));

      // Bring original tab back to front and trigger helper-go again -> new approve.html must appear
      await tab.front();
      await sleep(150);
      await tab.click("helper-go");
      const q2Target = await browser.waitForTarget(`chrome-extension://${extId}/approve.html`);
      const q2 = await browser.attachTab(q2Target.targetId);
      await until("allow2 enabled", () => q2.run(`!document.getElementById("allow").disabled`));
      await q2.click("allow");
      await until("re-allowed", async () => (await askExt(tab, extId, { type: "signin", app: st.json.instance }))?.ok === true);
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[ext][web] Pairwise: Extension handover + localhost->127.0.0.1 redirect + --fake-backend scan + Unpair", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "webLocalhostRedirect", "M2")) return;
    if (!requireCap(t, caps, "webUnpair", "M2")) return;
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t3e-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--fake-backend", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      const extId = st.json.extension.ids[0];
      await browser.loadUnpacked(st.json.extension.path);
      await browser.setCookies(makeBrowserCookies());

      const tab = await browser.openTab(`http://localhost:${srv.port}/#k=${srv.key}`);
      await until("redirect to 127.0.0.1", async () => (await tab.run("location.hostname")) === "127.0.0.1");
      await until("helper-go visible", () => tab.isVisible("helper-go"));
      await tab.click("helper-go");
      const qTab = await browser.attachTab(
        (await browser.waitForTarget(`chrome-extension://${extId}/approve.html`)).targetId
      );
      await until("allow enabled", () => qTab.run(`!document.getElementById("allow").disabled`));
      await qTab.click("allow");
      await until("Phone connected", async () => (await tab.text("connection")) === "Phone connected");
      await tab.click("scan-go");
      await until("clean visible", () => tab.isVisible("clean"), 20000);
      await tab.click("unpair");
      await until("unpair dialog open", () => tab.run(`document.getElementById("unpair-dialog").open === true`));
      await tab.click("unpair-go");
      await until("Not connected", async () => (await tab.text("connection")) === "Not connected");
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[cli] Pairwise: --workers 1 --page-size 25 scan -> prune --types video --older-than 6mo --limit 10", async () => {
    const tmp = makeTempDir("msgprune-t3-");
    cleanups.push(() => removeDir(tmp));
    const scan = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "scan", "--workers", "1", "--page-size", "25"],
      { isolatedHome: tmp }
    );
    assert.equal(scan.code, 0, scan.stderr);
    const prune = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--older-than", "6mo", "--limit", "10", "--apply", "--yes"],
      { isolatedHome: tmp }
    );
    assert.equal(prune.code, 0, prune.stderr);
    assert.match(prune.stdout, /Deleted 10 messages/);
  });

  it("[web] Pairwise: #quit during active job handles window.confirm() and stops server cleanly", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t3w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("scan-go ready", () => tab.run(`!document.getElementById("scan-go").disabled`));
      await tab.click("scan-go");
      // Immediately click #quit (auto-accepts confirm dialog if busy)
      await tab.click("quit");
      await until("stopped message", async () =>
        /msgprune has stopped/.test(await tab.run("document.body.innerText"))
      );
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
});
