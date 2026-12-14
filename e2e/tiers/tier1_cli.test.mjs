import assert from "node:assert/strict";
import {
  cpSync,
  existsSync,
  mkdirSync,
  readdirSync,
  readFileSync,
  statSync,
} from "node:fs";
import { join } from "node:path";
import { after, before, describe, it } from "node:test";
import {
  detectCapabilities,
  getMsgpruneBinary,
  makeCurlPaste,
  makeTempDir,
  parseCsv,
  readJsonl,
  removeDir,
  requireCap,
  runCli,
  sha256File,
} from "../lib/harness.mjs";

const cleanups = [];
let bin;
let caps;
let demoScanTemplate;

before(async () => {
  bin = getMsgpruneBinary(cleanups);
  caps = await detectCapabilities(bin);
  // Pre-build one clean read-only --demo scan snapshot so F3/F4 tests can copy it into isolated temp dirs quickly.
  demoScanTemplate = makeTempDir("msgprune-t1-demo-tpl-");
  cleanups.push(() => removeDir(demoScanTemplate));
  const res = await runCli(bin, ["--demo", "--data-dir", demoScanTemplate, "scan"], {
    isolatedHome: demoScanTemplate,
  });
  assert.equal(res.code, 0, `template scan failed: ${res.stderr}`);
});

after(() => {
  for (const fn of cleanups.reverse()) fn();
});

function freshDemoFromTemplate() {
  const dir = makeTempDir("msgprune-t1-");
  cleanups.push(() => removeDir(dir));
  cpSync(demoScanTemplate, dir, { recursive: true });
  return dir;
}

describe("Tier 1 Go CLI [cli]", () => {
  // ---- F1: Lifecycle, Help, Exit Codes & Pairing ----
  it("[cli][F1] version subcommand and --version/-version exit 0 with version string", async () => {
    const tmp = makeTempDir("msgprune-t1-");
    cleanups.push(() => removeDir(tmp));
    for (const args of [["version"], ["--version"], ["-version"]]) {
      const res = await runCli(bin, args, { isolatedHome: tmp });
      assert.equal(res.code, 0, `${args.join(" ")} exit code`);
      assert.match(res.stdout.trim(), /^msgprune \d+\.\d+\.\d+/);
    }
  });

  it("[cli][F1] --help, help, and subcommand -h flags exit 0 with usage text", async () => {
    const tmp = makeTempDir("msgprune-t1-");
    cleanups.push(() => removeDir(tmp));
    for (const args of [
      ["--help"],
      ["-h"],
      ["help"],
      ["scan", "-h"],
      ["prune", "-h"],
      ["app", "-h"],
      ["pair", "-h"],
      ["status", "-h"],
      ["unpair", "-h"],
    ]) {
      const res = await runCli(bin, args, { isolatedHome: tmp });
      assert.equal(res.code, 0, `${args.join(" ")} should exit 0`);
      assert.ok(
        (res.stdout + res.stderr).includes("msgprune"),
        `${args.join(" ")} should print msgprune help`
      );
    }
  });

  it("[cli][F1] unknown subcommand exits 2 and bad subcommand flag exits 1", async () => {
    const tmp = makeTempDir("msgprune-t1-");
    cleanups.push(() => removeDir(tmp));
    const unknown = await runCli(bin, ["nonexistent-cmd"], { isolatedHome: tmp });
    assert.equal(unknown.code, 2, "unknown subcommand must exit 2");
    assert.match(unknown.stderr, /Unknown command/);

    const badFlag = await runCli(bin, ["scan", "--nonexistent-flag"], {
      isolatedHome: tmp,
    });
    assert.equal(badFlag.code, 1, "bad subcommand flag must exit 1");
  });

  it("[cli][F1] --demo status (before scan), pair, and unpair exit 0 without creating session.json", async () => {
    const tmp = makeTempDir("msgprune-t1-");
    cleanups.push(() => removeDir(tmp));
    const st = await runCli(bin, ["--demo", "--data-dir", tmp, "status"], {
      isolatedHome: tmp,
    });
    assert.equal(st.code, 0);
    assert.match(st.stdout, /Demo mode: using a made-up phone/);
    assert.match(st.stdout, /No scan yet/);

    const pair = await runCli(bin, ["--demo", "--data-dir", tmp, "pair"], {
      isolatedHome: tmp,
    });
    assert.equal(pair.code, 0);
    assert.match(pair.stdout, /you@example\.com/);
    assert.match(pair.stdout, /Paired\./);
    assert.equal(existsSync(join(tmp, "demo", "session.json")), false);

    const unpair = await runCli(bin, ["--demo", "--data-dir", tmp, "unpair"], {
      isolatedHome: tmp,
    });
    assert.equal(unpair.code, 0);
    assert.match(unpair.stdout, /Demo mode has nothing to unpair/);
  });

  it("[cli][F1] non-demo status and unpair on empty data-dir report unpaired cleanly", async () => {
    const tmp = makeTempDir("msgprune-t1-");
    cleanups.push(() => removeDir(tmp));
    const st = await runCli(bin, ["--data-dir", tmp, "status"], {
      isolatedHome: tmp,
    });
    assert.equal(st.code, 0);
    assert.match(st.stdout, /Not paired yet/);

    const unpair = await runCli(bin, ["--data-dir", tmp, "unpair"], {
      isolatedHome: tmp,
    });
    assert.equal(unpair.code, 0);
    assert.match(unpair.stdout, /Not paired; nothing to do/);
  });

  it("[cli][F1] --fake-backend pair, status, and unpair offline lifecycle", async (t) => {
    if (!requireCap(t, caps, "fakeBackend", "M2")) return;
    const tmp = makeTempDir("msgprune-t1-fb-");
    cleanups.push(() => removeDir(tmp));
    const pair = await runCli(
      bin,
      ["--fake-backend", "--data-dir", tmp, "pair", "--paste"],
      { isolatedHome: tmp, input: `${makeCurlPaste()}\n` }
    );
    assert.equal(pair.code, 0, `fake-backend pair failed: ${pair.stderr}`);
    assert.match(pair.stdout, /Paired\./);

    const st1 = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "status"], {
      isolatedHome: tmp,
    });
    assert.equal(st1.code, 0);
    assert.match(st1.stdout, /Paired with a phone/);

    const unpair = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "unpair"], {
      isolatedHome: tmp,
    });
    assert.equal(unpair.code, 0);
    assert.match(unpair.stdout, /Unpaired\./);

    const st2 = await runCli(bin, ["--fake-backend", "--data-dir", tmp, "status"], {
      isolatedHome: tmp,
    });
    assert.equal(st2.code, 0);
    assert.match(st2.stdout, /Not paired yet/);
  });

  // ---- F2: Scanning & Resumable Inventory ----
  it("[cli][F2] --demo scan writes inventory.json, last-scan.txt, msgprune.log with deterministic counts", async () => {
    const tmp = makeTempDir("msgprune-t1-");
    cleanups.push(() => removeDir(tmp));
    const res = await runCli(bin, ["--demo", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
    });
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.stdout, /45 conversations/);
    assert.match(res.stdout, /169,888 messages/);
    assert.match(res.stdout, /33,337/);
    assert.match(res.stdout, /30,518/);
    assert.match(res.stdout, /2,819/);

    const invPath = join(tmp, "demo", "inventory.json");
    const lastScanPath = join(tmp, "demo", "last-scan.txt");
    const logPath = join(tmp, "demo", "msgprune.log");
    assert.ok(existsSync(invPath), "inventory.json must exist");
    assert.ok(existsSync(lastScanPath), "last-scan.txt must exist");
    assert.ok(existsSync(logPath), "msgprune.log must exist");

    const inv = JSON.parse(readFileSync(invPath, "utf8"));
    assert.equal(inv.version, 1);
    assert.equal(Object.keys(inv.conversations).length, 45);
    assert.match(readFileSync(lastScanPath, "utf8"), /45 conversations/);
  });

  it("[cli][F2] incremental second --demo scan reuses all 45 conversations with reread=0", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(bin, ["--demo", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
    });
    assert.equal(res.code, 0, res.stderr);
    const logs = readJsonl(join(tmp, "demo", "msgprune.log"));
    const scanEntries = logs.filter((l) => "reused" in l && "reread" in l);
    assert.ok(scanEntries.length >= 2);
    const latest = scanEntries[scanEntries.length - 1];
    assert.equal(latest.conversations, 45);
    assert.equal(latest.reused, 45);
    assert.equal(latest.reread, 0);
  });

  it("[cli][F2] --demo scan --refresh forces full re-read of all 45 conversations", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "scan", "--refresh"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    const logs = readJsonl(join(tmp, "demo", "msgprune.log"));
    const scanEntries = logs.filter((l) => "reused" in l && "reread" in l);
    const latest = scanEntries[scanEntries.length - 1];
    assert.equal(latest.reread, 45);
    assert.equal(latest.reused, 0);
  });

  it("[cli][F2] --demo scan --top 3 limits conversation rows in stdout and last-scan.txt", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(bin, ["--demo", "--data-dir", tmp, "scan", "--top", "3"], {
      isolatedHome: tmp,
    });
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.stdout, /top 3 of 45 conversations/);
    assert.match(readFileSync(join(tmp, "demo", "last-scan.txt"), "utf8"), /top 3 of 45 conversations/);
  });

  it("[cli][F2] --demo scan --workers 2 --page-size 50 matches full scan totals", async () => {
    const tmp = makeTempDir("msgprune-t1-");
    cleanups.push(() => removeDir(tmp));
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "scan", "--workers", "2", "--page-size", "50"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.stdout, /45 conversations/);
    assert.match(res.stdout, /30,518/);
  });

  // ---- F3: Selection Filters & Non-Destructive Dry-Run ----
  it("[cli][F3] --demo prune dry-run prints PRUNE PREVIEW and creates no journal or demo-state.json", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--older-than", "1y"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.stdout, /PRUNE PREVIEW/);
    assert.match(res.stdout, /Nothing has been changed/);
    assert.equal(existsSync(join(tmp, "demo", "demo-state.json")), false);
    assert.equal(existsSync(join(tmp, "demo", "journals")), false);
  });

  it("[cli][F3] --demo prune --types audio --older-than 1y dry-run selects only audio", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "audio", "--older-than", "1y"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.stdout, /PRUNE PREVIEW/);
    assert.match(res.stdout, /Rules: audio clips/);
    assert.match(res.stdout, /\d[\d,]* audio clips/);
    assert.doesNotMatch(res.stdout, /\b\d[\d,]* videos?\b/);
    assert.doesNotMatch(res.stdout, /\b\d[\d,]* photos?\b/);
  });

  it("[cli][F3] --demo prune --only and --skip filter conversations deterministically", async () => {
    const tmp = freshDemoFromTemplate();
    const onlyMom = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--only", "Priya Shah"],
      { isolatedHome: tmp }
    );
    assert.equal(onlyMom.code, 0);
    assert.match(onlyMom.stdout, /Priya Shah/);
    assert.doesNotMatch(onlyMom.stdout, /Alex Kim/);

    const skipPriya = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--skip", "Priya Shah"],
      { isolatedHome: tmp }
    );
    assert.equal(skipPriya.code, 0);
    assert.match(skipPriya.stdout, /PRUNE PREVIEW/);
    // Priya Shah must not appear in "Conversations most affected:" when skipped
    const affectedSection = skipPriya.stdout.split("Conversations most affected:")[1] || "";
    assert.ok(affectedSection.length > 0, "expected Conversations most affected section");
    assert.doesNotMatch(affectedSection, /Priya Shah/);
  });

  it("[cli][F3] --demo prune --limit 5 selects oldest 5 candidates", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--limit", "5"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.stdout, /Limited to the oldest 5/);
    assert.match(res.stdout, /5 videos/);
  });

  it("[cli][F3] rich selection flags --skip-pinned, --skip-groups/--only-groups, --direction, --protocol", async (t) => {
    if (!requireCap(t, caps, "richFilters", "M2")) return;
    const tmp = freshDemoFromTemplate();
    const inv = JSON.parse(readFileSync(join(tmp, "demo", "inventory.json"), "utf8"));
    const momConv = Object.values(inv.conversations).find((c) => c.name === "Mom");
    const groupConv = Object.values(inv.conversations).find((c) => c.name === "Mom, Dad, Jordan Lee");
    assert.ok(momConv && !momConv.group, "Mom should be non-group in demo inventory");
    assert.ok(groupConv && groupConv.group, "Mom, Dad, Jordan Lee should be group in demo inventory");

    const skipGroups = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--skip-groups", "--skip-pinned"],
      { isolatedHome: tmp }
    );
    assert.equal(skipGroups.code, 0, skipGroups.stderr);
    assert.match(skipGroups.stdout, /skipping group chats/);
    assert.match(skipGroups.stdout, /skipping pinned conversations/);
    const affectedSkip = skipGroups.stdout.split("Conversations most affected:")[1] || "";
    assert.ok(affectedSkip.length > 0, "expected Conversations most affected section for --skip-groups");
    assert.doesNotMatch(affectedSkip, /Mom, Dad, Jordan Lee/);

    const onlyGroups = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--only-groups", "--direction", "sent", "--protocol", "rcs"],
      { isolatedHome: tmp }
    );
    assert.equal(onlyGroups.code, 0, onlyGroups.stderr);
    assert.match(onlyGroups.stdout, /PRUNE PREVIEW/);
    assert.match(onlyGroups.stdout, /group chats only/);
    assert.match(onlyGroups.stdout, /sent only/);
    assert.match(onlyGroups.stdout, /RCS only/);
    const affectedOnly = onlyGroups.stdout.split("Conversations most affected:")[1] || "";
    assert.ok(affectedOnly.length > 0, "expected Conversations most affected section for --only-groups");
    assert.doesNotMatch(affectedOnly, /\bMom\b(?!,)/);
  });

  // ---- F4: Safe Deletion, --save-to Backup & Recovery ----
  it("[cli][F4] --demo prune --apply --yes --limit 3 updates demo-state.json, inventory.json, and writes JSONL journal", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--older-than", "1y", "--apply", "--yes", "--limit", "3"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.stdout, /Deleted 3 messages\. No message with text was touched\./);
    assert.match(res.stdout, /The phone confirmed every deletion/);

    const deletedIds = JSON.parse(readFileSync(join(tmp, "demo", "demo-state.json"), "utf8"));
    assert.equal(deletedIds.length, 3);

    const journalsDir = join(tmp, "demo", "journals");
    const jFiles = readdirSync(journalsDir).filter((f) => f.endsWith("-prune.jsonl"));
    assert.equal(jFiles.length, 1);
    const entries = readJsonl(join(journalsDir, jFiles[0]));
    assert.equal(entries[0].event, "run_start");
    const delEvents = entries.filter((e) => e.event === "deleted");
    assert.equal(delEvents.length, 3);
    const endEvent = entries.find((e) => e.event === "run_end");
    assert.equal(endEvent.deleted, 3);
    assert.equal(endEvent.confirmed, 3);
    assert.equal(endEvent.failed, 0);

    const st = await runCli(bin, ["--demo", "--data-dir", tmp, "status"], {
      isolatedHome: tmp,
    });
    assert.match(st.stdout, /33,334 messages/);
  });

  it("[cli][F4] --demo prune --apply --yes --limit 3 --save-to downloads attachments with preserved mtimes", async () => {
    const tmp = freshDemoFromTemplate();
    const saveDir = join(tmp, "saved");
    // Use recent messages (<30d from 2026-11-24) OR older-than 1y: note after M1 removes EstimateSizes,
    // attachments >30d in DemoPhone have Size==0 unless Fake.FileSizes is set; --limit 3 on video still deletes 3,
    // and recent 2026 media always has Size > 0. Here we verify saved files match journal `saved` events!
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--older-than", "1y", "--apply", "--yes", "--limit", "3", "--save-to", saveDir],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    const journalsDir = join(tmp, "demo", "journals");
    const jFiles = readdirSync(journalsDir).filter((f) => f.endsWith("-prune.jsonl"));
    const entries = readJsonl(join(journalsDir, jFiles[0]));
    const savedEvents = entries.filter((e) => e.event === "saved");
    const endEvent = entries.find((e) => e.event === "run_end");
    assert.ok(endEvent.saved >= 1, `expected --save-to to save >=1 attachment, got saved=${endEvent.saved}`);
    assert.ok(savedEvents.length >= 1, "expected at least one saved journal event");
    const totalSavedFiles = savedEvents.reduce(
      (acc, ev) => acc + (Array.isArray(ev.files) ? ev.files.length : 0),
      0
    );
    assert.equal(totalSavedFiles, endEvent.saved);
    for (const ev of savedEvents) {
      assert.ok(
        Array.isArray(ev.files) && ev.files.length > 0,
        `saved event missing files array: ${JSON.stringify(ev)}`
      );
      for (const file of ev.files) {
        assert.ok(file && existsSync(file), `saved file missing: ${file}`);
        const st = statSync(file);
        assert.ok(st.size > 0, `saved file empty: ${file}`);
        assert.ok(st.mtime.getUTCFullYear() >= 2014 && st.mtime.getUTCFullYear() <= 2026);
      }
    }
  });

  it("[cli][F4] --demo prune --apply --yes --no-check deletes cleanly without read-back", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "video", "--older-than", "1y", "--apply", "--yes", "--limit", "2", "--no-check"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.stdout, /Deleted 2 messages/);
    const journalsDir = join(tmp, "demo", "journals");
    const jFiles = readdirSync(journalsDir).filter((f) => f.endsWith("-prune.jsonl"));
    const entries = readJsonl(join(journalsDir, jFiles[0]));
    const endEvent = entries.find((e) => e.event === "run_end");
    const checkEvent = entries.find((e) => e.event === "checking");
    assert.equal(endEvent.deleted, 2);
    assert.ok(checkEvent && (checkEvent.by === "nothing" || checkEvent.by === "notices"));
  });

  it("[cli][F4] --demo prune never deletes messages with text (2,819 withText invariant)", async () => {
    const tmp = freshDemoFromTemplate();
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "image", "--older-than", "2y", "--apply", "--yes", "--limit", "25"],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    assert.match(res.stdout, /Deleted 25 messages/);

    const rescan = await runCli(bin, ["--demo", "--data-dir", tmp, "scan"], {
      isolatedHome: tmp,
    });
    assert.equal(rescan.code, 0, rescan.stderr);
    assert.match(rescan.stdout, /2,819\s+that also have text: always kept/);
  });

  it("[cli][F4] --save-to writes SHA-256 index.csv manifest matching downloaded files", async (t) => {
    if (!requireCap(t, caps, "goIndexCsv", "M1")) return;
    const tmp = freshDemoFromTemplate();
    const saveDir = join(tmp, "saved-index");
    mkdirSync(saveDir, { recursive: true });
    const res = await runCli(
      bin,
      ["--demo", "--data-dir", tmp, "prune", "--types", "image,video", "--apply", "--yes", "--limit", "3", "--save-to", saveDir],
      { isolatedHome: tmp }
    );
    assert.equal(res.code, 0, res.stderr);
    const indexPath = join(saveDir, "index.csv");
    assert.ok(existsSync(indexPath), "index.csv must be created by --save-to");
    const rows = parseCsv(readFileSync(indexPath, "utf8"));
    assert.ok(rows.length >= 1, "index.csv must contain saved rows");
    for (const r of rows) {
      assert.ok(r.filename && r.conv_id && r.msg_id && r.sha256, `missing fields in row: ${JSON.stringify(r)}`);
      const filePath = join(saveDir, r.filename);
      assert.ok(existsSync(filePath), `file listed in index.csv missing: ${filePath}`);
      assert.equal(statSync(filePath).size, Number(r.bytes));
      assert.equal(sha256File(filePath), r.sha256);
    }
  });
});
