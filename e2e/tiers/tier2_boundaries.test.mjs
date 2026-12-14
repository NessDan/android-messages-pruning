import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import {
  cpSync,
  existsSync,
  mkdirSync,
  readdirSync,
  readFileSync,
  statSync,
  writeFileSync,
} from "node:fs";
import { join } from "node:path";
import { after, before, describe, it } from "node:test";
import {
  CdpBrowser,
  E2E_STRICT,
  REPO_ROOT,
  apiFetch,
  detectCapabilities,
  findChrome,
  getMsgpruneBinary,
  isolatedEnv,
  latestJournalRun,
  makeBrowserCookies,
  makeCurlPaste,
  makeFakeSession,
  makeTempDir,
  parseCsv,
  readJsonl,
  removeDir,
  requireCap,
  runCli,
  runCliWithPty,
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
let demoScanTemplate;

before(async () => {
  bin = getMsgpruneBinary(cleanups);
  caps = await detectCapabilities(bin);
  chromePath = findChrome();
  demoScanTemplate = makeTempDir("msgprune-t2-demo-tpl-");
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
  const dir = makeTempDir("msgprune-t2-");
  cleanups.push(() => removeDir(dir));
  cpSync(demoScanTemplate, dir, { recursive: true });
  return dir;
}

describe("Tier 2 Boundary, Corner & Negative Cases", () => {
  // ---- F1 Boundaries ----
  it("[cli][F1] prune before scan exits 1 with actionable message", async () => {
    const tmp = makeTempDir("msgprune-t2-");
    cleanups.push(() => removeDir(tmp));
    const res = await runCli(bin, ["--demo", "--data-dir", tmp, "prune"], {
      isolatedHome: tmp,
    });
    assert.equal(res.code, 1);
    assert.match(res.stderr, /no scan yet/i);
  });

  it("[cli][F1] inspect --demo exits 1 rejecting fake phone", async () => {
    const tmp = makeTempDir("msgprune-t2-");
    cleanups.push(() => removeDir(tmp));
    const res = await runCli(bin, ["--demo", "--data-dir", tmp, "inspect"], {
      isolatedHome: tmp,
    });
    assert.equal(res.code, 1);
    assert.match(res.stderr, /inspect needs a real phone/);
  });

  it("[cli][F1] global flag --data-dir works in both space-separated and equals form before subcommand", async () => {
    const tmp1 = makeTempDir("msgprune-t2-");
    const tmp2 = makeTempDir("msgprune-t2-");
    cleanups.push(() => removeDir(tmp1), () => removeDir(tmp2));

    const r1 = await runCli(bin, ["--demo", "--data-dir", tmp1, "status"], {
      isolatedHome: tmp1,
    });
    assert.equal(r1.code, 0);
    assert.ok(r1.stdout.includes("demo"));

    const r2 = await runCli(bin, ["--demo", `--data-dir=${tmp2}`, "status"], {
      isolatedHome: tmp2,
    });
    assert.equal(r2.code, 0);
    assert.ok(r2.stdout.includes("demo"));
  });

  it("[cli][F1] corrupt session.json reports unpaired cleanly in status and unpair", async () => {
    const tmp = makeTempDir("msgprune-t2-");
    cleanups.push(() => removeDir(tmp));
    writeFileSync(join(tmp, "session.json"), "{not-valid-json", "utf8");
    const st = await runCli(bin, ["--data-dir", tmp, "status"], {
      isolatedHome: tmp,
    });
    assert.equal(st.code, 0);
    assert.match(st.stdout, /Not paired yet/);
    assert.doesNotMatch(st.stdout, /Paired with a phone/);

    const unpair = await runCli(bin, ["--data-dir", tmp, "unpair"], {
      isolatedHome: tmp,
    });
    if (caps.corruptSessionUnpair) {
      assert.equal(unpair.code, 0, unpair.stderr);
      assert.match(unpair.stdout, /Not paired; nothing to do/);
      assert.equal(existsSync(join(tmp, "session.json")), false);
    } else {
      assert.equal(unpair.code, 1, `unexpected unpair exit: ${unpair.stderr}`);
      assert.match(unpair.stderr, /is damaged/i);
      if (E2E_STRICT) {
        assert.fail(
          "[STRICT] unpair on corrupt session.json still fails with exit 1 instead of clean unpaired handling (M2)"
        );
      }
    }
  });

  it("[cli][F1] --fake-backend handles ErrWrongAccount on mismatched Google account", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    const tmp = makeTempDir("msgprune-t2-fb-");
    cleanups.push(() => removeDir(tmp));
    const cfgPath = join(tmp, "fake-cfg.json");
    writeFileSync(
      cfgPath,
      JSON.stringify({ accountByCookie: { "other-account-sid": "other@example.com" } }),
      "utf8"
    );
    const p1 = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "pair", "--paste"],
      { isolatedHome: tmp, env: { MSGPRUNE_FAKE_CONFIG: cfgPath }, input: `${makeCurlPaste()}\n` }
    );
    assert.equal(p1.code, 0, p1.stderr);
    const p2 = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "pair", "--paste"],
      {
        isolatedHome: tmp,
        env: { MSGPRUNE_FAKE_CONFIG: cfgPath },
        input: `${makeCurlPaste({ SID: "other-account-sid" })}\n`,
      }
    );
    assert.equal(p2.code, 1);
    assert.match(p2.stderr, /different|account|wrong/i);
  });

  it("[cli][F1] --fake-backend handles ErrPairingReplaced and ErrUnpaired cleanly", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    const tmp = makeTempDir("msgprune-t2-fb-");
    cleanups.push(() => removeDir(tmp));
    const p1 = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "pair", "--paste"],
      { isolatedHome: tmp, input: `${makeCurlPaste()}\n` }
    );
    assert.equal(p1.code, 0, p1.stderr);

    const cfgReplaced = join(tmp, "cfg-replaced.json");
    writeFileSync(cfgReplaced, JSON.stringify({ pairingReplaced: true }), "utf8");
    const scanReplaced = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "scan"],
      { isolatedHome: tmp, env: { MSGPRUNE_FAKE_CONFIG: cfgReplaced } }
    );
    assert.equal(scanReplaced.code, 1);
    assert.match(scanReplaced.stderr, /different pairing|pair --force|stopped using/i);

    const cfgGone = join(tmp, "cfg-gone.json");
    writeFileSync(cfgGone, JSON.stringify({ pairingGone: true }), "utf8");
    const scanGone = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "scan"],
      { isolatedHome: tmp, env: { MSGPRUNE_FAKE_CONFIG: cfgGone } }
    );
    assert.equal(scanGone.code, 1);
    assert.match(scanGone.stderr, /ended this pairing|pair.*again/i);

    const unpair = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "unpair"], {
      isolatedHome: tmp,
    });
    assert.equal(unpair.code, 0, unpair.stderr);
    const scanAfter = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
    });
    assert.equal(scanAfter.code, 1);
    assert.match(scanAfter.stderr, /(?:not|isn't) paired/i);
  });

  // ---- F2 Boundaries ----
  it("[cli][F2] scan --page-size clamps out-of-range values (0 and 500) cleanly", async () => {
    const tmp = freshDemoFromTemplate();
    const rLow = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "scan", "--page-size", "0"],
      { isolatedHome: tmp }
    );
    assert.equal(rLow.code, 0, rLow.stderr);
    const rHigh = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "scan", "--page-size", "500"],
      { isolatedHome: tmp }
    );
    assert.equal(rHigh.code, 0, rHigh.stderr);
  });

  it("[cli][F2] corrupt inventory.json is backed up and surfaces explicit error instead of silent reset", async (t) => {
    if (!requireCap(t, caps, "corruptInvGuard", "M1")) return;
    const tmp = makeTempDir("msgprune-t2-");
    cleanups.push(() => removeDir(tmp));
    mkdirSync(join(tmp, "demo"), { recursive: true });
    writeFileSync(join(tmp, "demo", "inventory.json"), "{corrupt-inventory", "utf8");
    const res = await runCli(bin, ["--demo", "--data-dir", tmp, "prune"], {
      isolatedHome: tmp,
    });
    assert.equal(res.code, 1);
    const files = readdirSync(join(tmp, "demo"));
    assert.ok(
      files.some((f) => f.startsWith("inventory.json.") && f !== "inventory.json"),
      `expected backup of corrupt inventory.json, found: ${files.join(", ")}`
    );
  });

  it("[cli][F2] incremental scan after delete updates remaining counts without re-reading unchanged convs", async () => {
    const tmp = freshDemoFromTemplate();
    const del = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--only", "Priya Shah", "--apply", "--yes", "--limit", "4"],
      { isolatedHome: tmp }
    );
    assert.equal(del.code, 0, del.stderr);
    const rescan = await runCli(bin, ["--demo", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
    });
    assert.equal(rescan.code, 0, rescan.stderr);
    assert.match(rescan.stdout, /33,333/);
  });

  it("[cli][F2] --fake-backend scan recovers from mid-run ErrSignInEnded without losing progress", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    const tmp = makeTempDir("msgprune-t2-fb-");
    cleanups.push(() => removeDir(tmp));
    const pair = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "pair", "--paste"],
      { isolatedHome: tmp, input: `${makeCurlPaste()}\n` }
    );
    assert.equal(pair.code, 0, pair.stderr);

    const cfgPath = join(tmp, "cfg-signin-ended.json");
    writeFileSync(
      cfgPath,
      JSON.stringify({ failMessagesAfter: 2, messagesErr: "sign_in_ended" }),
      "utf8"
    );
    const scan1 = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "scan"],
      { isolatedHome: tmp, env: { MSGPRUNE_FAKE_CONFIG: cfgPath } }
    );
    assert.equal(scan1.code, 1);
    assert.match(scan1.stderr, /Google ended msgprune's sign-in/i);

    const inv1 = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    assert.equal(inv1.unfinished, true);
    assert.ok(Object.keys(inv1.conversations).length >= 1);
    assert.ok(
      Object.values(inv1.conversations).some((c) => c.resume || c.complete),
      "partial scan progress must be saved in inventory.json"
    );

    const refresh = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "pair", "--paste"],
      { isolatedHome: tmp, input: `${makeCurlPaste()}\n` }
    );
    assert.equal(refresh.code, 0, refresh.stderr);
    assert.match(refresh.stdout, /Signed in again/i);
    assert.doesNotMatch(refresh.stdout, /🥳/);

    const scan2 = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "scan"],
      { isolatedHome: tmp }
    );
    assert.equal(scan2.code, 0, scan2.stderr);
    assert.match(scan2.stdout, /45 conversations/);
    assert.match(scan2.stdout, /30,518/);

    const inv2 = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    assert.ok(!inv2.unfinished, "inventory should be marked complete after resumed scan");
    assert.equal(Object.keys(inv2.conversations).length, 45);
    const totalMsgs2 = Object.values(inv2.conversations).reduce((acc, c) => acc + (c.messages || 0), 0);
    assert.equal(totalMsgs2, 169888, "resumed scan must recover all 169,888 messages without loss or duplication");
    const logs = readJsonl(join(tmp, "msgprune.log"));
    const scanEntries = logs.filter((l) => "reused" in l && "reread" in l);
    const latest = scanEntries[scanEntries.length - 1];
    assert.equal(latest.reused + latest.reread, 45);
    assert.equal(latest.list_reused, true, `expected list_reused=true after resume, got ${JSON.stringify(latest)}`);
  });

  it("[cli][F2] scan --top 0 suppresses conversation table cleanly and --top -1 fails", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "scan", "--top", "0"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.doesNotMatch(res.stdout, /Most photos, videos and files/i);
    assert.doesNotMatch(res.stdout, /top \d+ of/i);
    assert.doesNotMatch(res.stdout, /photos\s+videos\s+other\s+conversation/);

    const neg = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "scan", "--top", "-1"],
      { isolatedHome: tmp }
    );
    assert.equal(neg.code, 1, `expected exit 1 for --top -1, got ${neg.code}\n${neg.stderr}`);
    assert.match(neg.stderr, /--top must be 0 or greater/);
    assert.doesNotMatch(neg.stderr, /panic:/);
  });

  // ---- F3 Boundaries ----
  it("[cli][F3] --types accepts aliases (photos, videos, files) case-insensitively", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "PHOTOS,Videos,Files", "--limit", "10"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.stdout, /PRUNE PREVIEW/);
  });

  it("[cli][F3] --types rejects unknown kind and empty string with exit 1", async () => {
    const tmp = freshDemoFromTemplate();
    const rBad = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "stickers"],
      { isolatedHome: tmp }
    );
    assert.equal(rBad.code, 1);
    assert.match(rBad.stderr, /--types takes/);

    const rEmpty = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", ""],
      { isolatedHome: tmp }
    );
    assert.equal(rEmpty.code, 1);
    assert.match(rEmpty.stderr, /needs at least one/);
  });

  it("[cli][F3] --older-than rejects '6m' ('use mo for months'), '0d', and malformed dates", async () => {
    const tmp = freshDemoFromTemplate();
    const r6m = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--older-than", "6m"],
      { isolatedHome: tmp }
    );
    assert.equal(r6m.code, 1);
    assert.match(r6m.stderr, /use mo for months/);

    for (const bad of ["0d", "-5d", "not-a-date", "2024-99-99"]) {
      const r = await runCli(
        bin,
        ["--demo", "--data-dir", tmp, "prune", "--older-than", bad],
        { isolatedHome: tmp }
      );
      assert.equal(r.code, 1, `expected exit 1 for --older-than ${bad}`);
    }
  });

  it("[cli][F3] --older-than accepts 30d, 12w, 6mo, 2y, and YYYY-MM-DD cutoffs", async () => {
    const tmp = freshDemoFromTemplate();
    for (const cutoff of ["30d", "12w", "6mo", "2y", "2016-01-01"]) {
      const r = await runCli(
        bin,
        ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--older-than", cutoff],
        { isolatedHome: tmp }
      );
      assert.equal(r.code, 0, `failed for --older-than ${cutoff}: ${r.stderr}`);
      assert.match(r.stdout, /PRUNE PREVIEW/);
    }
  });

  it("[cli][F3] prune rejects unexpected positional argument with exit 1", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "extra-arg"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 1);
    assert.match(res.stderr, /unexpected argument/);
  });

  it("[cli][F3] --only and --skip combine cleanly when overlapping", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--only", "Priya Shah", "--skip", "Priya Shah"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0);
    assert.match(res.stdout, /Nothing to do/);
  });

  it("[cli][F3] --limit 1 selects strictly 1 oldest message while --limit 0 is unlimited", async () => {
    const tmp = freshDemoFromTemplate();
    const r1 = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--limit", "1"],
      { isolatedHome: tmp }
    );
    assert.equal(r1.code, 0);
    assert.match(r1.stdout, /Limited to the oldest 1/);
    assert.match(r1.stdout, /1 video\b/);

    const r0 = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--limit", "0"],
      { isolatedHome: tmp }
    );
    assert.equal(r0.code, 0);
    assert.match(r0.stdout, /4,985 videos/);
  });

  // ---- F4 Boundaries ----
  it("[cli][F4] non-TTY prune --apply without --yes refuses deletion and mutates nothing", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--limit", "3", "--apply"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0);
    assert.match(res.stdout, /Refusing to continue without a terminal to confirm in; add --yes/);
    assert.match(res.stdout, /Cancelled; nothing was deleted/);
    assert.equal(existsSync(join(tmp, "demo", "demo-state.json")), false);
  });

  it("[cli][F4] PTY interactive confirmation: 'nope' cancels and leaves 0 deleted", async () => {
    const tmp = freshDemoFromTemplate();
    const res = runCliWithPty(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--limit", "2", "--apply"],
      "nope\n",
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.output, /Cancelled; nothing was deleted/);
    assert.equal(existsSync(join(tmp, "demo", "demo-state.json")), false);
  });

  it("[cli][F4] PTY interactive confirmation: '  DELETE  ' proceeds and deletes 2 messages", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCliWithPty(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--limit", "2", "--apply"],
      "  DELETE  \n",
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.output, /Deleted 2 messages/);
    const state = JSON.parse(readFileSync(join(tmp, "demo", "demo-state.json"), "utf8"));
    assert.equal(state.length, 2);
  });

  it("[cli][F4] re-running identical --limit 3 prune skips already deleted and deletes next 3", async () => {
    const tmp = freshDemoFromTemplate();
    const r1 = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--apply", "--yes", "--limit", "3"],
      { isolatedHome: tmp }
    );
    assert.equal(r1.code, 0);
    const ids1 = JSON.parse(readFileSync(join(tmp, "demo", "demo-state.json"), "utf8"));
    assert.equal(ids1.length, 3);

    const r2 = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--apply", "--yes", "--limit", "3"],
      { isolatedHome: tmp }
    );
    assert.equal(r2.code, 0);
    const ids2 = JSON.parse(readFileSync(join(tmp, "demo", "demo-state.json"), "utf8"));
    assert.equal(ids2.length, 6);
    assert.equal(new Set(ids2).size, 6, "no duplicate deleted IDs across runs");
  });

  it("[cli][F4] --fake-backend ErrDeleteRefused checks StillThere before pruning inventory", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    if (!requireCap(t, caps, "goIndexCsv", "M1")) return;
    const tmp = makeTempDir("msgprune-t2-fb-");
    cleanups.push(() => removeDir(tmp));

    const pair = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "pair", "--paste"],
      { isolatedHome: tmp, input: `${makeCurlPaste()}\n` }
    );
    assert.equal(pair.code, 0, pair.stderr);
    const scan = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
    });
    assert.equal(scan.code, 0, scan.stderr);

    const inv0 = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    const [m1, m2] = selectCandidatesFromInventory(inv0, { types: ["video"], limit: 2 }).map((c) => c.id);
    assert.ok(m1 && m2, "expected at least 2 video candidates");

    // Phase A: Refused while StillThere == true -> kept in inventory, delete_failed in journal
    const cfgRefuse = join(tmp, "cfg-refuse.json");
    writeFileSync(cfgRefuse, JSON.stringify({ refuseDeletes: true }), "utf8");
    const pRefuse = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "prune", "--types", "video", "--limit", "2", "--apply", "--yes"],
      { isolatedHome: tmp, env: { MSGPRUNE_FAKE_CONFIG: cfgRefuse } }
    );
    const journalsDir = join(tmp, "journals");
    const entries1 = latestJournalRun(journalsDir);
    const failEvs = entries1.filter((e) => e.event === "delete_failed");
    const end1 = entries1.find((e) => e.event === "run_end");
    assert.deepEqual(
      failEvs.map((e) => e.message).sort(),
      [m1, m2].sort()
    );
    assert.equal(entries1.filter((e) => e.event === "already_gone").length, 0);
    assert.equal(entries1.filter((e) => e.event === "deleted").length, 0);
    assert.equal(end1.failed, 2);
    assert.equal(end1.deleted, 0);

    const invAfterRefuse = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    const idsAfterRefuse = new Set(
      Object.values(invAfterRefuse.conversations).flatMap((c) => (c.items || []).map((i) => i.id))
    );
    assert.ok(idsAfterRefuse.has(m1) && idsAfterRefuse.has(m2), "refused items still on phone must remain in inventory.json");

    // Phase B: Refused because already gone (StillThere == false) -> pruned from inventory as already_gone
    const cfgGone = join(tmp, "cfg-already-gone.json");
    writeFileSync(cfgGone, JSON.stringify({ alreadyGoneMsgIds: [m1] }), "utf8");
    const pGone = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "prune", "--types", "video", "--limit", "2", "--apply", "--yes"],
      { isolatedHome: tmp, env: { MSGPRUNE_FAKE_CONFIG: cfgGone } }
    );
    assert.equal(pGone.code, 0, pGone.stderr);
    assert.match(pGone.stdout, /1 message was already gone/i);
    assert.match(pGone.stdout, /Deleted 1 message/i);

    const entries2 = latestJournalRun(journalsDir);
    assert.equal(entries2.find((e) => e.event === "already_gone")?.message, m1);
    assert.equal(entries2.find((e) => e.event === "deleted")?.message, m2);

    const invAfterGone = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    const idsAfterGone = new Set(
      Object.values(invAfterGone.conversations).flatMap((c) => (c.items || []).map((i) => i.id))
    );
    assert.equal(idsAfterGone.has(m1), false);
    assert.equal(idsAfterGone.has(m2), false);
  });

  it("[cli][F4] --fake-backend IgnoreDeletes triggers first-canary abort without deleting rest", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    const tmp = makeTempDir("msgprune-t2-fb-");
    cleanups.push(() => removeDir(tmp));

    const pair = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "pair", "--paste"],
      { isolatedHome: tmp, input: `${makeCurlPaste()}\n` }
    );
    assert.equal(pair.code, 0, pair.stderr);
    const scan = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
    });
    assert.equal(scan.code, 0, scan.stderr);

    const invBefore = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    const beforeItems = Object.values(invBefore.conversations).reduce(
      (acc, c) => acc + (c.items || []).length,
      0
    );

    const cfgIgnore = join(tmp, "cfg-ignore.json");
    writeFileSync(cfgIgnore, JSON.stringify({ ignoreDeletes: true, fastTimers: true }), "utf8");
    const res = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "prune", "--types", "video", "--limit", "5", "--apply", "--yes"],
      { isolatedHome: tmp, env: { MSGPRUNE_FAKE_CONFIG: cfgIgnore }, timeoutMs: 120000 }
    );
    assert.equal(res.code, 1);
    assert.match(res.stderr, /still there, so msgprune stopped/i);

    const journalsDir = join(tmp, "journals");
    const jFile = readdirSync(journalsDir).filter((f) => f.endsWith("-prune.jsonl")).sort().pop();
    const entries = readJsonl(join(journalsDir, jFile));
    assert.equal(entries.filter((e) => e.event === "verify_failed").length, 1);
    assert.equal(entries.filter((e) => e.event === "deleted").length, 0);
    assert.equal(entries.find((e) => e.event === "run_end")?.deleted, 0);

    const invAfter = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    const afterItems = Object.values(invAfter.conversations).reduce(
      (acc, c) => acc + (c.items || []).length,
      0
    );
    assert.equal(afterItems, beforeItems, "canary abort must leave all inventory items intact");
  });

  it("[cli][F4] --save-to missing-key precheck, 0-byte rejection, and save_failed circuit breaker", async (t) => {
    if (!requireCap(t, caps, "goIndexCsv", "M1")) return;
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    const tmp = makeTempDir("msgprune-t2-fb-");
    cleanups.push(() => removeDir(tmp));

    const pair = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "pair", "--paste"],
      { isolatedHome: tmp, input: `${makeCurlPaste()}\n` }
    );
    assert.equal(pair.code, 0, pair.stderr);
    const scan0 = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
    });
    assert.equal(scan0.code, 0, scan0.stderr);

    const inv0 = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    const [m1, m2, m3] = selectCandidatesFromInventory(inv0, { types: ["video"], limit: 3 }).map((c) => c.id);
    assert.ok(m1 && m2 && m3);

    // Sub-check 1: missing-key precheck warning + skip m1 during --save-to
    const cfgMissingKey = join(tmp, "cfg-missing-key.json");
    writeFileSync(cfgMissingKey, JSON.stringify({ missingKeyMsgIds: [m1] }), "utf8");
    const scanMissing = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "scan", "--refresh"],
      { isolatedHome: tmp, env: { MSGPRUNE_FAKE_CONFIG: cfgMissingKey } }
    );
    assert.equal(scanMissing.code, 0, scanMissing.stderr);

    const saveDir1 = join(tmp, "save-1");
    const dryMissing = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "prune", "--types", "video", "--limit", "3", "--save-to", saveDir1],
      { isolatedHome: tmp }
    );
    assert.equal(dryMissing.code, 0, dryMissing.stderr);
    assert.match(
      dryMissing.stdout,
      /Warning:\s+1 message is missing a download key and cannot be saved \(2 messages are downloadable\)/
    );

    const applyMissing = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "prune", "--types", "video", "--limit", "3", "--save-to", saveDir1, "--apply", "--yes"],
      { isolatedHome: tmp }
    );
    const journalsDir = join(tmp, "journals");
    const entries1 = latestJournalRun(journalsDir);
    const sf1 = entries1.filter((e) => e.event === "save_failed");
    assert.equal(sf1.length, 1);
    assert.equal(sf1[0].message, m1);
    assert.match(sf1[0].error || "", /no download key/i);
    assert.deepEqual(
      entries1.filter((e) => e.event === "deleted").map((e) => e.message).sort(),
      [m2, m3].sort()
    );
    const end1 = entries1.find((e) => e.event === "run_end");
    assert.equal(end1.deleted, 2);
    assert.equal(end1.saved, 2);
    assert.equal(end1.failed, 1);

    const invAfter1 = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    const idsAfter1 = new Set(
      Object.values(invAfter1.conversations).flatMap((c) => (c.items || []).map((i) => i.id))
    );
    assert.ok(idsAfter1.has(m1), "m1 without download key must not be deleted");

    // Sub-check 2: 0-byte rejection (re-scan cleanly first so m1 gets its key back)
    const scanClean = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "scan", "--refresh"],
      { isolatedHome: tmp }
    );
    assert.equal(scanClean.code, 0, scanClean.stderr);
    const invClean = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    const [m0] = selectCandidatesFromInventory(invClean, { types: ["video"], limit: 1 }).map((c) => c.id);
    const saveDir2 = join(tmp, "save-2");
    const cfgZero = join(tmp, "cfg-zero.json");
    writeFileSync(cfgZero, JSON.stringify({ zeroByteMsgIds: [m0] }), "utf8");
    await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "prune", "--types", "video", "--limit", "1", "--save-to", saveDir2, "--apply", "--yes"],
      { isolatedHome: tmp, env: { MSGPRUNE_FAKE_CONFIG: cfgZero } }
    );
    const entries2 = latestJournalRun(journalsDir);
    const sf2 = entries2.filter((e) => e.event === "save_failed");
    assert.equal(sf2.length, 1);
    assert.equal(sf2[0].message, m0);
    assert.match(sf2[0].error || "", /0 bytes/i);
    const end2 = entries2.find((e) => e.event === "run_end");
    assert.equal(end2.deleted, 0);
    assert.equal(end2.saved, 0);
    assert.equal(end2.failed, 1);
    if (existsSync(saveDir2)) {
      const walkRegularFiles = (dir) => {
        const out = [];
        for (const entry of readdirSync(dir, { withFileTypes: true })) {
          const full = join(dir, entry.name);
          if (entry.isDirectory()) out.push(...walkRegularFiles(full));
          else if (entry.isFile()) out.push({ name: entry.name, path: full });
        }
        return out;
      };
      const files2 = walkRegularFiles(saveDir2);
      assert.equal(
        files2.some((f) => f.name.endsWith(".partial")),
        false,
        "no .partial leftovers"
      );
      for (const f of files2) {
        if (f.name !== "index.csv") {
          assert.ok(statSync(f.path).size > 0, `unexpected 0-byte saved file ${f.path}`);
        }
      }
    }
    const invAfter2 = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    const idsAfter2 = new Set(
      Object.values(invAfter2.conversations).flatMap((c) => (c.items || []).map((i) => i.id))
    );
    assert.ok(idsAfter2.has(m0), "0-byte failed backup must keep m0 in inventory.json");

    // Sub-check 3: save_failed circuit breaker (5 consecutive failures abort)
    const saveDir3 = join(tmp, "save-3");
    const cfgBreak = join(tmp, "cfg-breaker.json");
    writeFileSync(cfgBreak, JSON.stringify({ downloadErr: "simulated backup failure" }), "utf8");
    const resBreak = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "prune", "--types", "video", "--limit", "10", "--save-to", saveDir3, "--apply", "--yes"],
      { isolatedHome: tmp, env: { MSGPRUNE_FAKE_CONFIG: cfgBreak } }
    );
    assert.equal(resBreak.code, 1);
    assert.match(resBreak.stderr, /5 backups in a row failed/i);
    const entries3 = latestJournalRun(journalsDir);
    assert.equal(entries3.filter((e) => e.event === "save_failed").length, 5);
    assert.equal(entries3.filter((e) => e.event === "deleted").length, 0);
    const end3 = entries3.find((e) => e.event === "run_end");
    assert.equal(end3.deleted, 0);
    assert.equal(end3.failed, 5);
  });

  // ---- F5 Boundaries ----
  it("[web][F5] HTTP guard returns 403 on missing or wrong X-Msgprune-Key", async () => {
    const tmp = makeTempDir("msgprune-t2w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    try {
      const noKey = await apiFetch(srv.baseUrl, "", "state", { omitKey: true });
      assert.equal(noKey.status, 403);
      assert.match(noKey.json.error, /Open msgprune from the address/);

      const wrongKey = await apiFetch(srv.baseUrl, "0".repeat(48), "state");
      assert.equal(wrongKey.status, 403);
    } finally {
      await srv.stop();
    }
  });

  it("[web][F5] HTTP guard rejects evil Host header (DNS rebinding protection)", async () => {
    const tmp = makeTempDir("msgprune-t2w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    try {
      const http = await import("node:http");
      const status = await new Promise((resolveStatus, rejectStatus) => {
        const req = http.request(
          {
            hostname: "127.0.0.1",
            port: srv.port,
            path: "/",
            method: "GET",
            headers: { Host: "evil.example:80" },
          },
          (res) => {
            res.resume();
            res.on("end", () => resolveStatus(res.statusCode));
          }
        );
        req.on("error", rejectStatus);
        req.end();
      });
      assert.equal(status, 403);
    } finally {
      await srv.stop();
    }
  });

  it("[web][F5] HTTP guard rejects evil Origin header on /api/* even with valid X-Msgprune-Key", async () => {
    const tmp = makeTempDir("msgprune-t2w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    try {
      const res = await apiFetch(srv.baseUrl, srv.key, "stop", {
        body: {},
        headers: { Origin: "https://evil.example" },
      });
      assert.equal(res.status, 403);
      assert.equal(res.json.error, "wrong origin");
    } finally {
      await srv.stop();
    }
  });

  it("[web][F5] HTTP API returns 400 on malformed JSON and rejects >1MiB request body", async () => {
    const tmp = makeTempDir("msgprune-t2w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    try {
      const badJson = await apiFetch(srv.baseUrl, srv.key, "preview", {
        body: "{not-json",
      });
      assert.equal(badJson.status, 400);

      const bigBody = JSON.stringify({ refresh: false, pad: "x".repeat(1100 * 1024) });
      const tooBig = await apiFetch(srv.baseUrl, srv.key, "scan", {
        body: bigBody,
      });
      assert.ok(tooBig.status >= 400, `expected 4xx for >1MiB body, got ${tooBig.status}`);
    } finally {
      await srv.stop();
    }
  });

  it("[web][F5] POST /api/delete rejects invalid confirm word with 400 and rejects empty kinds", async () => {
    const tmp = freshDemoFromTemplate();
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    try {
      const badConfirm = await apiFetch(srv.baseUrl, srv.key, "delete", {
        body: { kinds: ["video"], confirm: "yes" },
      });
      assert.equal(badConfirm.status, 400);
      assert.match(badConfirm.json.error, /Type delete to confirm/);

      const emptyKinds = await apiFetch(srv.baseUrl, srv.key, "delete", {
        body: { kinds: [], confirm: "delete" },
      });
      assert.equal(emptyKinds.status, 400);
    } finally {
      await srv.stop();
    }
  });

  it("[web][F5] handleState uses HasPairing so corrupt session.json does not falsely report paired", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    const tmp = makeTempDir("msgprune-t2w-");
    cleanups.push(() => removeDir(tmp));
    writeFileSync(join(tmp, "session.json"), "{corrupt", "utf8");
    const srv = await startAppServer(bin, ["--fake-backend", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      assert.equal(st.json.connection, "none");
    } finally {
      await srv.stop();
    }
  });

  // ---- F6 Boundaries ----
  it("[web][F6] Web UI scan stop -> page reload -> resume completes full inventory", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t2w-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("scan-go ready", () => tab.run(`!document.getElementById("scan-go").disabled`));
      await tab.click("scan-go");
      // Stop right away (whether mid-scan or just finished)
      await tab.run(`api("stop", {}).catch(() => {})`).catch(() => {});
      await until("scan not running", async () => {
        const st = await apiFetch(srv.baseUrl, srv.key, "state");
        return !st.json.job?.running;
      });
      // Reload tab (key persists in sessionStorage!) and run scan again to completion
      await tab.run("location.reload()");
      await until("Demo phone after reload", async () => (await tab.text("connection")) === "Demo phone");
      await tab.click("scan-go");
      await until("complete report", async () => {
        const st = await apiFetch(srv.baseUrl, srv.key, "state");
        return st.json.scan?.complete === true;
      }, 20000);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F6] POST /api/preview rejects unknown kind, empty kinds, and invalid olderThan ('6m') with 400", async () => {
    const tmp = freshDemoFromTemplate();
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    try {
      const r1 = await apiFetch(srv.baseUrl, srv.key, "preview", {
        body: { kinds: ["stickers"] },
      });
      assert.equal(r1.status, 400);

      const r2 = await apiFetch(srv.baseUrl, srv.key, "preview", {
        body: { kinds: [] },
      });
      assert.equal(r2.status, 400);

      const r3 = await apiFetch(srv.baseUrl, srv.key, "preview", {
        body: { kinds: ["video"], olderThan: "6m" },
      });
      assert.equal(r3.status, 400);
      assert.match(r3.json.error, /use mo for months/);
    } finally {
      await srv.stop();
    }
  });

  it("[web][F6] Web UI confirm modal cancel leaves inventory unchanged", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = freshDemoFromTemplate();
    const srv = await startAppServer(bin, ["--demo", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("clean visible", () => tab.isVisible("clean"), 15000);
      await until("preview ready", async () => /4,985/.test((await tab.text("delete-go")) || ""));
      await tab.click("delete-go");
      await until("confirm open", () => tab.run(`document.getElementById("confirm").open`));
      await tab.run(`document.querySelector('#confirm button[value="cancel"]').click()`);
      await until("confirm closed", () => tab.run(`!document.getElementById("confirm").open`));
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      assert.equal(st.json.scan.deletable.count, 30518);
      assert.equal(existsSync(join(tmp, "demo", "demo-state.json")), false);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[web][F6] Web UI --fake-backend distinguishes AlreadyGone from Failed in deleteResult", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    if (!requireCap(t, caps, "webAlreadyGone", "M2")) return;
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t2w-");
    cleanups.push(() => removeDir(tmp));

    // 1. Pair and scan cleanly so inventory.json exists
    const srv1 = await startAppServer(bin, ["--fake-backend", "--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser1 = CdpBrowser.launch({ chromePath });
    try {
      const tab1 = await browser1.openTab(`${srv1.baseUrl}/#k=${srv1.key}`);
      await until("connect-paste visible", () => tab1.isVisible("connect-paste"));
      await tab1.setInput("connect-paste", makeCurlPaste());
      await tab1.click("connect-go");
      await until("Phone connected", async () => (await tab1.text("connection")) === "Phone connected");
      await tab1.click("scan-go");
      await until("clean visible", () => tab1.isVisible("clean"), 20000);
      tab1.assertNoUncaughtErrors();
    } finally {
      await browser1.close();
      await srv1.stop();
    }

    const inv = JSON.parse(readFileSync(join(tmp, "inventory.json"), "utf8"));
    const cutoff2y = new Date(Date.now() - 2 * 365 * 24 * 3600 * 1000).toISOString();
    const otherOld = selectCandidatesFromInventory(inv, {
      types: ["other"],
      olderThanDate: cutoff2y,
      limit: 1,
    });
    assert.ok(otherOld.length === 1, "expected at least 1 old 'other' candidate");
    const mGone = otherOld[0].id;

    // 2. Phase A: mGone already deleted on phone -> AlreadyGone === 1, Failed === 0
    const cfgGone = join(tmp, "cfg-web-gone.json");
    writeFileSync(cfgGone, JSON.stringify({ alreadyGoneMsgIds: [mGone] }), "utf8");
    const srv2 = await startAppServer(bin, ["--fake-backend", "--data-dir", tmp], {
      isolatedHome: tmp,
      env: { MSGPRUNE_FAKE_CONFIG: cfgGone },
    });
    const browser2 = CdpBrowser.launch({ chromePath });
    try {
      const tab2 = await browser2.openTab(`${srv2.baseUrl}/#k=${srv2.key}`);
      await until("clean visible", () => tab2.isVisible("clean"), 15000);
      await tab2.run(`
        document.querySelector("input[name=kind][value=video]").click();
        document.querySelector("input[name=kind][value=other]").click();
      `);
      await tab2.setInput("older-than", "2y");
      await until("preview ready", async () => /file/.test((await tab2.text("preview")) || ""));
      await tab2.click("delete-go");
      await until("confirm open", () => tab2.run(`document.getElementById("confirm").open`));
      await tab2.setInput("confirm-word", "delete");
      await tab2.click("confirm-go");
      await until("delete-result visible", () => tab2.isVisible("delete-result"), 20000);

      const stA = await apiFetch(srv2.baseUrl, srv2.key, "state");
      assert.equal(stA.json.job?.result?.alreadyGone, 1);
      assert.equal(stA.json.job?.result?.failed, 0);
      const resTextA = await tab2.text("delete-result");
      assert.match(resTextA, /already gone/i);
      assert.doesNotMatch(resTextA, /couldn't be deleted/i);
      const journalsDir = join(tmp, "journals");
      assert.ok(
        latestJournalRun(journalsDir).some((e) => e.event === "already_gone" && e.message === mGone),
        "journal must record already_gone event"
      );
      tab2.assertNoUncaughtErrors();
    } finally {
      await browser2.close();
      await srv2.stop();
    }

    // 3. Phase B: refuseDeletes -> Failed >= 1, AlreadyGone === 0
    const cfgFail = join(tmp, "cfg-web-fail.json");
    writeFileSync(cfgFail, JSON.stringify({ refuseDeletes: true }), "utf8");
    const srv3 = await startAppServer(bin, ["--fake-backend", "--data-dir", tmp], {
      isolatedHome: tmp,
      env: { MSGPRUNE_FAKE_CONFIG: cfgFail },
    });
    const browser3 = CdpBrowser.launch({ chromePath });
    try {
      const tab3 = await browser3.openTab(`${srv3.baseUrl}/#k=${srv3.key}`);
      await until("clean visible", () => tab3.isVisible("clean"), 15000);
      await tab3.run(`
        document.querySelector("input[name=kind][value=video]").click();
        document.querySelector("input[name=kind][value=audio]").click();
      `);
      await tab3.setInput("older-than", "2y");
      await until("audio preview ready", async () => /audio/.test((await tab3.text("preview")) || ""));
      await tab3.click("delete-go");
      await until("confirm open", () => tab3.run(`document.getElementById("confirm").open`));
      await tab3.setInput("confirm-word", "delete");
      await tab3.click("confirm-go");
      await until("delete-result visible", () => tab3.isVisible("delete-result"), 20000);

      const stB = await apiFetch(srv3.baseUrl, srv3.key, "state");
      assert.ok((stB.json.job?.result?.failed || 0) >= 1, "expected failed >= 1");
      assert.equal(stB.json.job?.result?.alreadyGone || 0, 0);
      const resTextB = await tab3.text("delete-result");
      assert.match(resTextB, /couldn't be deleted|failed/i);
      const journalsDir = join(tmp, "journals");
      assert.ok(
        latestJournalRun(journalsDir).some((e) => e.event === "delete_failed"),
        "journal must record delete_failed event"
      );
      tab3.assertNoUncaughtErrors();
    } finally {
      await browser3.close();
      await srv3.stop();
    }
  });

  it("[web][F6] Web UI --fake-backend mid-run ErrSignInEnded opens #signin modal for manual paste or extension", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    if (!requireCap(t, caps, "fakeFaultInjection", "M2")) return;
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t2w-");
    cleanups.push(() => removeDir(tmp));
    const cfgPath = join(tmp, "cfg-web-signin.json");
    writeFileSync(
      cfgPath,
      JSON.stringify({ failMessagesAfter: 1, messagesErr: "sign_in_ended" }),
      "utf8"
    );
    const srv = await startAppServer(bin, ["--fake-backend", "--data-dir", tmp], {
      isolatedHome: tmp,
      env: { MSGPRUNE_FAKE_CONFIG: cfgPath },
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("connect-paste visible", () => tab.isVisible("connect-paste"));
      await tab.setInput("connect-paste", makeCurlPaste());
      await tab.click("connect-go");
      await until("Phone connected", async () => (await tab.text("connection")) === "Phone connected");
      await tab.click("scan-go");

      await until("signin modal open", () => tab.run(`document.getElementById("signin").open`), 20000);
      assert.match(await tab.text("signin-title"), /Copy your sign-in again/);

      // Invalid paste keeps modal open and surfaces #signin-error
      await tab.setInput("signin-paste", "not-a-curl");
      await tab.click("signin-go");
      await until("signin-error visible", () => tab.isVisible("signin-error"));
      assert.equal(await tab.run(`document.getElementById("signin").open`), true);

      // Valid paste refreshes sign-in, closes modal, and resumes scan to completion
      await tab.setInput("signin-paste", makeCurlPaste());
      await tab.click("signin-go");
      await until("signin modal closed", () => tab.run(`!document.getElementById("signin").open`), 15000);
      const st = await until(
        "resumed scan complete",
        async () => {
          const cur = await apiFetch(srv.baseUrl, srv.key, "state");
          return !cur.json?.job?.running && cur.json?.scan?.complete === true ? cur : null;
        },
        20000
      );
      await until("clean visible after resumed scan", () => tab.isVisible("clean"), 10000);
      assert.equal(st.json.scan?.complete, true);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  // ---- F7 Boundaries ----
  it("[ext][F7] missing messages.google.com OSID shows AccountChooser link and starts no job", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t2e-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      const extId = st.json.extension.ids[0];
      await browser.loadUnpacked(st.json.extension.path);
      // Plant Google cookies WITHOUT messages.google.com OSID (only mail.google.com OSID)
      await browser.setCookies(makeBrowserCookies({}, false));

      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("helper-go visible", () => tab.isVisible("helper-go"));
      await tab.click("helper-go");

      const qTarget = await browser.waitForTarget(`chrome-extension://${extId}/approve.html`);
      const qTab = await browser.attachTab(qTarget.targetId);
      await until("allow enabled", () => qTab.run(`!document.getElementById("allow").disabled`));
      await qTab.click("allow");

      await until("connect-error says signed in for Messages", async () =>
        /isn't signed in to Google for Messages/.test((await tab.text("connect-error")) || "")
      );
      const href = await tab.run(`document.querySelector("#connect-error a")?.href || ""`);
      assert.match(href, /accounts\.google\.com\/AccountChooser/);
      assert.equal((await apiFetch(srv.baseUrl, srv.key, "state")).json.job, undefined);
      tab.assertNoUncaughtErrors();
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[ext][F7] clicking Don't allow (#deny) on approve.html shows denial error and shares no cookies", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t2e-");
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
      await until("deny visible", () => qTab.isVisible("deny"));
      await qTab.click("deny");

      await until("connect-error shows Don't allow", async () =>
        /Don't allow/.test((await tab.text("connect-error")) || "")
      );
      assert.equal((await apiFetch(srv.baseUrl, srv.key, "state")).json.job, undefined);
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[ext][F7] closing approve.html popup without answering reports closed error and shares no cookies", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t2e-");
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
      await browser.send("Target.closeTarget", { targetId: qTarget.targetId });

      await until("connect-error reports closed without an answer", async () =>
        /closed without an answer/.test((await tab.text("connect-error")) || "")
      );
      assert.equal((await apiFetch(srv.baseUrl, srv.key, "state")).json.job, undefined);
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  it("[ext][F7] mismatched install.json key shows helper-setup-error and blocks signin with reason=who", async () => {
    assert.ok(chromePath, "Chrome executable required");
    const tmp = makeTempDir("msgprune-t2e-");
    cleanups.push(() => removeDir(tmp));
    const srv = await startAppServer(bin, ["--data-dir", tmp], {
      isolatedHome: tmp,
    });
    const browser = CdpBrowser.launch({ chromePath });
    try {
      const st = await apiFetch(srv.baseUrl, srv.key, "state");
      const extId = st.json.extension.ids[0];
      await browser.loadUnpacked(st.json.extension.path);
      // Overwrite install.json with a different key AFTER extension loaded/before page opens
      writeFileSync(
        join(st.json.extension.path, "install.json"),
        JSON.stringify({ key: Buffer.alloc(32, 9).toString("base64") }),
        "utf8"
      );

      const tab = await browser.openTab(`${srv.baseUrl}/#k=${srv.key}`);
      await until("helper-setup-error visible", () => tab.isVisible("helper-setup-error"));
      assert.match(
        await tab.text("helper-setup-error"),
        /not the one from this msgprune's folder/
      );
      const denied = await tab.run(
        `new Promise((done) => chrome.runtime.sendMessage(${JSON.stringify(
          extId
        )}, { type: "signin", app: ${JSON.stringify(
          st.json.instance
        )}, ask: true }, (a) => { void chrome.runtime.lastError; done(a); }))`
      );
      assert.deepEqual(denied, { ok: false, reason: "who" });
      assert.equal(
        await browser.findTarget(`chrome-extension://${extId}/approve.html`),
        undefined
      );
    } finally {
      await browser.close();
      await srv.stop();
    }
  });

  // ---- F10 Boundaries ----
  it("[cli][F10] SIGINT during scan exits cleanly and preserves resumable inventory.json", async () => {
    const tmp = makeTempDir("msgprune-t2f10-");
    cleanups.push(() => removeDir(tmp));
    const proc = spawn(
      bin,
      ["--demo", "--data-dir", tmp, "scan", "--workers", "1", "--page-size", "1"],
      {
        cwd: REPO_ROOT,
        env: isolatedEnv(tmp),
        stdio: ["ignore", "pipe", "pipe"],
      }
    );
    let stderr = "";
    let startedScan = false;
    let resolveStarted;
    const startedPromise = new Promise((r) => {
      resolveStarted = r;
    });
    proc.stderr.on("data", (d) => {
      stderr += d.toString("utf8");
      if (!startedScan && /Listing conversations/.test(stderr)) {
        startedScan = true;
        resolveStarted();
      }
    });
    const exitPromise = new Promise((resolveExit) => {
      proc.once("close", (code, signal) => resolveExit({ code, signal }));
    });
    await Promise.race([
      startedPromise,
      sleep(3000).then(() => {
        throw new Error(`scan did not start listing conversations in time (stderr: ${stderr})`);
      }),
    ]);
    await sleep(25);
    assert.equal(
      proc.exitCode,
      null,
      `scan exited (${proc.exitCode}) before SIGINT could be delivered; stderr: ${stderr}`
    );
    const sent = proc.kill("SIGINT");
    assert.equal(sent, true, "proc.kill('SIGINT') must succeed while running");
    const exit = await Promise.race([
      exitPromise,
      sleep(5000).then(() => {
        proc.kill("SIGKILL");
        throw new Error("timed out waiting for scan SIGINT exit");
      }),
    ]);
    assert.ok(
      exit.code === 0 || exit.code === 130 || (process.platform === "win32" && exit.signal === "SIGINT"),
      `expected exit 0 or 130 on SIGINT, got ${JSON.stringify(exit)} (stderr: ${stderr})`
    );
    if (exit.code === 0) {
      assert.match(stderr, /Stopped\. Run `msgprune scan` again/);
    }
    // Re-running scan completes cleanly regardless of how far the first scan got
    const resume = await runCli(bin, ["--demo", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
    });
    assert.equal(resume.code, 0, resume.stderr);
    assert.match(resume.stdout, /45 conversations/);
    assert.match(resume.stdout, /30,518/);
  });

  it("[cli][F10] prune with empty candidate set (--older-than 1999-01-01) exits 0 with 'Nothing to do.'", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--older-than", "1999-01-01", "--apply", "--yes"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.stdout, /Nothing to do\./);
    assert.equal(existsSync(join(tmp, "demo", "demo-state.json")), false);
  });
});
