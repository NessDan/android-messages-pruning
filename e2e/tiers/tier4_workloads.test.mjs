import assert from "node:assert/strict";
import {
  existsSync,
  readdirSync,
  readFileSync,
  statSync,
  writeFileSync,
} from "node:fs";
import http from "node:http";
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
  makeFakeSession,
  makeTempDir,
  parseCsv,
  readJsonl,
  removeDir,
  requireCap,
  runCli,
  selectCandidatesFromInventory,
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

const askExt = (tab, extId, msg) =>
  tab.run(
    `new Promise((done) => chrome.runtime.sendMessage(${JSON.stringify(
      extId
    )}, ${JSON.stringify(msg)}, (a) => { void chrome.runtime.lastError; done(a || null); }))`
  );

describe("Tier 4 Real-World Application Scenarios", () => {
  it("[cli] Scenario 1: End-to-end Go CLI --demo full cleanup lifecycle", async () => {
    const tmp = makeTempDir("msgprune-t4-s1-");
    const saveDir = join(tmp, "saved-canary");
    cleanups.push(() => removeDir(tmp));

    // 1. status -> pair -> scan
    const st0 = await runCli(bin, ["--demo", "--data-dir", tmp, "status"], {
      isolatedHome: tmp,
    });
    assert.equal(st0.code, 0);
    assert.match(st0.stdout, /No scan yet/);

    const pair = await runCli(bin, ["--demo", "--data-dir", tmp, "pair"], {
      isolatedHome: tmp,
    });
    assert.equal(pair.code, 0);
    assert.match(pair.stdout, /Paired\./);

    const scan1 = await runCli(bin, ["--demo", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
    });
    assert.equal(scan1.code, 0);
    assert.match(scan1.stdout, /45 conversations/);
    assert.match(scan1.stdout, /30,518/);

    // 2. preview -> limited canary --save-to delete
    const preview = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "audio"],
      { isolatedHome: tmp }
    );
    assert.equal(preview.code, 0);
    assert.match(preview.stdout, /1,612 audio/);

    const canary = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "audio", "--limit", "5", "--save-to", saveDir, "--apply", "--yes"],
      { isolatedHome: tmp }
    );
    assert.equal(canary.code, 0);
    assert.match(canary.stdout, /Deleted 5 messages/);
    const canaryIndex = join(saveDir, "index.csv");
    assert.ok(existsSync(canaryIndex), "canary --save-to must create index.csv");
    const canaryRows = parseCsv(readFileSync(canaryIndex, "utf8"));
    assert.equal(
      canaryRows.length,
      5,
      `expected 5 canary files in index.csv, got ${canaryRows.length}`
    );
    for (const r of canaryRows) {
      const filePath = join(saveDir, r.filename);
      assert.ok(existsSync(filePath), `missing canary saved file: ${filePath}`);
      assert.ok(Number(r.bytes) > 0);
      assert.equal(statSync(filePath).size, Number(r.bytes));
      assert.equal(sha256File(filePath), r.sha256);
    }

    // 3. full --types audio cleanup (remaining 1,607)
    const full = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "audio", "--apply", "--yes"],
      { isolatedHome: tmp }
    );
    assert.equal(full.code, 0, full.stderr);
    assert.match(full.stdout, /Deleted 1,607 messages/);

    // 4. re-scan verifies 0 audio left & 2,819 withText preserved
    const scan2 = await runCli(bin, ["--demo", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
    });
    assert.equal(scan2.code, 0);
    assert.match(scan2.stdout, /2,819\s+that also have text: always kept/);

    const dryAfter = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "audio"],
      { isolatedHome: tmp }
    );
    assert.equal(dryAfter.code, 0);
    assert.match(dryAfter.stdout, /Nothing to do\./);

    const jFiles = readdirSync(join(tmp, "demo", "journals")).filter((f) =>
      f.endsWith("-prune.jsonl")
    );
    const runEnds = jFiles.flatMap((f) =>
      readJsonl(join(tmp, "demo", "journals", f)).filter((e) => e.event === "run_end")
    );
    assert.equal(runEnds.length, 2);
    const totalDeleted = runEnds.reduce((acc, e) => acc + (e.deleted || 0), 0);
    assert.equal(totalDeleted, 1612);
  });

  it("[cli] Scenario 2: End-to-end Go CLI --fake-backend authenticated lifecycle", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    if (!requireCap(t, caps, "richFilters", "M2")) return;
    if (!requireCap(t, caps, "goIndexCsv", "M1")) return;
    const tmp = makeTempDir("msgprune-t4-s2-");
    const saveDir = join(tmp, "saved");
    cleanups.push(() => removeDir(tmp));

    // Step 1: pair + emoji
    const cfgPair = join(tmp, "cfg-pair.json");
    writeFileSync(cfgPair, JSON.stringify({ emoji: "🥳" }), "utf8");
    const pair = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "pair", "--paste"],
      { isolatedHome: tmp, env: { MSGPRUNE_FAKE_CONFIG: cfgPair }, input: `${makeCurlPaste()}\n` }
    );
    assert.equal(pair.code, 0, pair.stderr);
    assert.match(pair.stdout, /🥳/);
    assert.match(pair.stdout, /Paired\./);

    // Step 2: status
    const st = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "status"], {
      isolatedHome: tmp,
    });
    assert.equal(st.code, 0);
    assert.match(st.stdout, /Paired with a phone/);

    // Step 3: scan + mid-run ErrSignInEnded refresh -> resume scan
    const cfgInterrupt = join(tmp, "cfg-interrupt.json");
    writeFileSync(
      cfgInterrupt,
      JSON.stringify({ failMessagesAfter: 2, messagesErr: "sign_in_ended", pinnedConvIds: ["c1"] }),
      "utf8"
    );
    const scan1 = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
      env: { MSGPRUNE_FAKE_CONFIG: cfgInterrupt },
    });
    assert.equal(scan1.code, 1);
    assert.match(scan1.stderr, /sign-in/i);
    const invMid = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    assert.equal(invMid.unfinished, true);

    const refresh = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "pair", "--paste"],
      { isolatedHome: tmp, input: `${makeCurlPaste()}\n` }
    );
    assert.equal(refresh.code, 0, refresh.stderr);
    assert.match(refresh.stdout, /Signed in again/i);
    assert.doesNotMatch(refresh.stdout, /🥳/);

    const cfgPinned = join(tmp, "cfg-pinned.json");
    writeFileSync(cfgPinned, JSON.stringify({ pinnedConvIds: ["c1"] }), "utf8");
    const scan2 = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
      env: { MSGPRUNE_FAKE_CONFIG: cfgPinned },
    });
    assert.equal(scan2.code, 0, scan2.stderr);
    assert.match(scan2.stdout, /45 conversations/);

    const preInv = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    const msgById = new Map();
    for (const conv of Object.values(preInv.conversations)) {
      for (const m of conv.items || []) {
        msgById.set(m.id, { conv, msg: m });
      }
    }

    // Step 4: filtered prune --skip-pinned --direction sent --save-to
    const prune = await runCli(
      bin,
      [
        "--fake-backend",
        "--data-dir",
        tmp,
        "prune",
        "--types",
        "image,video",
        "--skip-pinned",
        "--direction",
        "sent",
        "--limit",
        "3",
        "--save-to",
        saveDir,
        "--apply",
        "--yes",
      ],
      { isolatedHome: tmp, env: { MSGPRUNE_FAKE_CONFIG: cfgPinned } }
    );
    assert.equal(prune.code, 0, prune.stderr);
    assert.match(prune.stdout, /Deleted 3 messages/);

    const jFile = readdirSync(join(tmp, "journals")).find((f) => f.endsWith("-prune.jsonl"));
    const entries = readJsonl(join(tmp, "journals", jFile));
    const deleted = entries.filter((e) => e.event === "deleted");
    assert.equal(deleted.length, 3);
    for (const d of deleted) {
      const ref = msgById.get(d.message);
      assert.ok(ref, `missing message ${d.message} in preInv`);
      assert.notEqual(ref.conv.id, "c1", "pinned c1 must be excluded");
      assert.ok(!ref.conv.pinned, "pinned conv must be excluded");
      assert.equal(ref.msg.out, true, "direction=sent must delete only outgoing messages");
      assert.ok(!ref.msg.has_text, "message with text must never be deleted");
    }

    const indexPath = join(saveDir, "index.csv");
    assert.ok(existsSync(indexPath), "index.csv must exist");
    const rows = parseCsv(readFileSync(indexPath, "utf8"));
    assert.equal(rows.length, 3);
    for (const r of rows) {
      const filePath = join(saveDir, r.filename);
      assert.ok(existsSync(filePath), `missing saved file ${filePath}`);
      assert.equal(statSync(filePath).size, Number(r.bytes));
      assert.equal(sha256File(filePath), r.sha256);
    }

    // Step 5: unpair + status
    const unpair = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "unpair"], {
      isolatedHome: tmp,
    });
    assert.equal(unpair.code, 0, unpair.stderr);
    assert.match(unpair.stdout, /Unpaired\./);

    const stAfter = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "status"], {
      isolatedHome: tmp,
    });
    assert.equal(stAfter.code, 0);
    assert.match(stAfter.stdout, /Not paired yet/);
  });

  it("[web] Scenario 3: End-to-end Local Web App --demo browser workflow", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t4-s3-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("Demo phone pill", async () => (await tab.text("connection")) === "Demo phone");
      assert.doesNotMatch(await tab.run("location.href"), /#k=/);

      // Scan
      await tab.click("scan-go");
      await until(
        "report revealed",
        async () => (await tab.isVisible("space")) && /33,337/.test((await tab.text("space-totals")) || ""),
        20000
      );
      assert.match(await tab.text("space-totals"), /33,337/);

      // Filter to 'other' files + older than 2y
      await tab.run(`
        document.querySelector("input[name=kind][value=video]").click();
        document.querySelector("input[name=kind][value=other]").click();
      `);
      await tab.setInput("older-than", "2y");
      await until("preview shows files", async () => /file/.test((await tab.text("preview")) || ""));

      // Confirm modal with typed 'delete'
      await tab.click("delete-go");
      await until("confirm open", () => tab.run(`document.getElementById("confirm").open`));
      await tab.setInput("confirm-word", "delete");
      await tab.click("confirm-go");
      await until("delete result visible", () => tab.isVisible("delete-result"), 25000);
      assert.match(await tab.text("delete-result"), /The phone confirmed every deletion/);
      await until("preview empty after deletion", async () => /Nothing matches/.test((await tab.text("preview")) || ""));

      // Quit cleanly
      await tab.click("quit");
      await until("stopped screen", async () => /msgprune has stopped/.test(await tab.run("document.body.innerText")));
      const exit = await srv.exitPromise;
      assert.equal(exit.code, 0);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[ext][web] Scenario 4: End-to-end Local Web App + Chrome Extension --fake-backend workflow", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    if (!requireCap(t, caps, "goIndexCsv", "M1")) return;
    if (!requireCap(t, caps, "webLocalhostRedirect", "M2")) return;
    if (!requireCap(t, caps, "webFullConvList", "M2")) return;
    if (!requireCap(t, caps, "webLimitSaveTo", "M2")) return;
    if (!requireCap(t, caps, "webAlreadyGone", "M2")) return;
    if (!requireCap(t, caps, "webUnpair", "M2")) return;
    assert.ok(chromePath, "Chrome executable required");

    const tmp = makeTempDir("msgprune-t4-s4-");
    const saveDir = join(tmp, "saved-web");
    cleanups.push(() => removeDir(tmp));

    // Phase 1: localhost redirect -> extension approve.html handover -> scan
    const srv1 = await startAppServer(bin, ["--fake-backend", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser1 = CdpBrowser.launch({ chromePath });
    try {
      const st = await apiFetch(srv1.baseUrl, srv1.key, "state");
      const extId = st.json.extension.ids[0];
      await browser1.loadUnpacked(st.json.extension.path);
      await browser1.setCookies(makeBrowserCookies());

      const tab = await browser1.openTab(`http://localhost:${srv1.port}/#k=${srv1.key}`);
      await until("redirected to 127.0.0.1", async () => (await tab.run("location.hostname")) === "127.0.0.1");
      assert.doesNotMatch(await tab.run("location.href"), /#k=/);
      await until("helper-go visible", () => tab.isVisible("helper-go"));
      await tab.click("helper-go");
      const qTab = await browser1.attachTab(
        (await browser1.waitForTarget(`chrome-extension://${extId}/approve.html`)).targetId
      );
      await until("allow enabled", () => qTab.run(`!document.getElementById("allow").disabled`));
      await qTab.click("allow");
      await until("Phone connected", async () => (await tab.text("connection")) === "Phone connected");
      await tab.click("scan-go");
      await until("space & clean visible", async () => (await tab.isVisible("space")) && (await tab.isVisible("clean")), 20000);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser1.close();
      await srv1.stop();
    }

    // Pick oldest deletable video outside skipped tail conv "(415) 555-0125" to trigger AlreadyGone
    const inv = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    const cands = selectCandidatesFromInventory(inv, {
      types: ["video"],
      skipNames: ["(415) 555-0125"],
      limit: 1,
    });
    assert.equal(cands.length, 1);
    const mGone = cands[0].id;

    // Phase 2: restart with alreadyGoneMsgIds -> >30 conv search/skip -> --limit 4 -> --save-to -> delete -> AlreadyGone + index.csv -> Unpair
    const cfgGone = join(tmp, "cfg-s4-gone.json");
    writeFileSync(cfgGone, JSON.stringify({ alreadyGoneMsgIds: [mGone] }), "utf8");
    const srv2 = await startAppServer(bin, ["--fake-backend", "--data-dir", tmp], {
      isolatedHome: tmp,
      env: { MSGPRUNE_FAKE_CONFIG: cfgGone },
    });
    const browser2 = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser2.openTab(`${srv2.baseUrl}/#k=${srv2.key}`);
      await until("clean visible", () => tab.isVisible("clean"), 15000);

      await tab.run(`document.getElementById("skip-box").open = true`);
      const convCount = await tab.run(`document.querySelectorAll("#skip-list input[type=checkbox]").length`);
      assert.equal(convCount, 45);
      const searchId = await tab.run(`document.getElementById("skip-search") ? "skip-search" : "conv-search"`);
      await tab.setInput(searchId, "0125");
      await tab.run(
        `Array.from(document.querySelectorAll("#skip-list label")).filter((l) => !l.hidden && l.offsetParent !== null)[0].querySelector("input[type=checkbox]").click()`
      );
      await until("skip-count updated", async () => (await tab.text("skip-count")) === "(1)");
      await tab.setInput(searchId, "");

      const limitId = await tab.run(`document.getElementById("clean-limit") ? "clean-limit" : "limit"`);
      await tab.setInput(limitId, "4");
      await tab.setInput("save-to", saveDir);
      await until("preview shows 4 messages", async () =>
        /Delete [1-4] messages?/.test((await tab.text("delete-go")) || "")
      );

      await tab.click("delete-go");
      await until("confirm open", () => tab.run(`document.getElementById("confirm").open`));
      await tab.setInput("confirm-word", "delete");
      await tab.click("confirm-go");
      await until("delete-result visible", () => tab.isVisible("delete-result"), 25000);

      const stAfter = await apiFetch(srv2.baseUrl, srv2.key, "state");
      assert.equal(stAfter.json.job?.result?.deleted, 3);
      assert.equal(stAfter.json.job?.result?.alreadyGone, 1);
      assert.equal(stAfter.json.job?.result?.saved, 4);
      assert.match(await tab.text("delete-result"), /already gone/i);

      const indexPath = join(saveDir, "index.csv");
      assert.ok(existsSync(indexPath), "index.csv must exist");
      const rows = parseCsv(readFileSync(indexPath, "utf8"));
      assert.equal(rows.length, 4, "all 4 candidates are saved to index.csv before DeleteMessage detects alreadyGone");
      for (const r of rows) {
        const filePath = join(saveDir, r.filename);
        assert.ok(existsSync(filePath), `missing saved file ${filePath}`);
        assert.equal(statSync(filePath).size, Number(r.bytes));
        assert.equal(sha256File(filePath), r.sha256);
      }

      await tab.click("unpair");
      await until("unpair dialog open", () => tab.run(`document.getElementById("unpair-dialog").open === true`));
      await tab.click("unpair-go");
      await until("Not connected", async () => (await tab.text("connection")) === "Not connected");
      assert.equal(existsSync(join(tmp, "session.json")), false);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser2.close();
      await srv2.stop();
    }
  });

  it("[ext][web] Scenario 5: Extension & Web App Security/Squatter Isolation Soak", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t4-s5-");
    cleanups.push(() => removeDir(tmp));
    // Pre-create session.json so Web UI enters "paired" state and shows #keep-go
    makeFakeSession(tmp);

    const srv = await startAppServer(bin, ["--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    const caught = [];
    let squatter = null;
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      assert.equal(st.json.connection, "paired");
      const extId = st.json.extension.ids[0];

      // 1. Verify HTTP isolation against evil key / Origin
      assert.equal((await apiFetch(srv.baseUrl, "", "state", { omitKey: true })).status, 403);
      assert.equal(
        (
          await apiFetch(srv.baseUrl, srv.key, "stop", {
            body: {},
            headers: { Origin: "https://evil.example" },
          })
        ).status,
        403
      );

      // 2. Load extension, plant cookies, open Web UI, approve Keep-Signed-In
      await browser.loadUnpacked(st.json.extension.path);
      await browser.setCookies(makeBrowserCookies());
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("keep-go visible", () => tab.isVisible("keep-go"));
      await tab.click("keep-go");
      const qTab = await browser.attachTab(
        (await browser.waitForTarget(`chrome-extension://${extId}/approve.html`)).targetId
      );
      await until("allow enabled", () => qTab.run(`!document.getElementById("allow").disabled`));
      await qTab.click("allow");
      await until(
        "extension allowed active",
        async () => (await askExt(tab, extId, { type: "signin", app: st.json.instance }))?.ok === true
      );
      // Wait for keep-go's initial POST /api/signin attempt to finish before stopping msgprune
      await until("keep-go finished", () => tab.run(`!document.getElementById("keep-go").disabled`), 20000);

      // 3. Stop msgprune cleanly, then immediately bind a squatter on the exact same 127.0.0.1:port!
      const port = srv.port;
      await srv.stop();
      squatter = http.createServer((req, res) => {
        let body = "";
        req.on("data", (d) => {
          body += d;
        });
        req.on("end", () => {
          caught.push(`${req.method} ${req.url} ${body}`);
          res.statusCode = 500;
          res.end("{}");
        });
      });
      await new Promise((r) => squatter.listen(port, "127.0.0.1", r));

      // 4. Verify tab detects outage (#alert) and revokes extension sharing (reason: "who")
      await until(
        "tab shows disconnect alert",
        async () => /isn't answering|isn't from the msgprune/.test((await tab.text("alert")) || ""),
        20000
      );
      await until(
        "extension sharing revoked after 3 misses",
        async () => (await askExt(tab, extId, { type: "signin", app: st.json.instance }))?.reason === "who",
        25000
      );

      // 5. Rotate Google cookie in Chrome while squatter listens -> squatter must receive ZERO cookies/signin!
      await browser.setCookies([
        {
          name: "__Secure-1PSIDTS",
          value: "ts-squatter-must-never-see",
          domain: ".google.com",
          path: "/",
          httpOnly: true,
          secure: true,
        },
      ]);
      await sleep(3200);
      assert.ok(caught.length > 0, "page should have polled squatter /api/state");
      const leaked = caught.filter((c) => !c.startsWith("GET /api/state"));
      assert.deepEqual(
        leaked,
        [],
        `squatter must never receive POST /api/signin or cookies, saw: ${leaked[0]}`
      );
    } finally {
      if (squatter) squatter.close();
      await browser.close();
      await srv.stop();
    }
  });
});
