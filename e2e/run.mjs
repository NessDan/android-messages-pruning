#!/usr/bin/env node
import { spawn, spawnSync } from "node:child_process";
import { existsSync, mkdirSync } from "node:fs";
import { join } from "node:path";
import { run as runNodeTests } from "node:test";
import { spec as specReporter } from "node:test/reporters";
import {
  REPO_ROOT,
  buildMsgpruneBinary,
  detectCapabilities,
  findPython,
  makeTempDir,
  removeDir,
} from "./lib/harness.mjs";

function parseArgs(argv) {
  let tier = process.env.E2E_TIER || "all";
  let suite = process.env.E2E_SUITE || "all";
  let strict =
    process.env.E2E_STRICT === "1" || process.env.E2E_STRICT === "true";

  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === "-h" || arg === "--help") {
      console.log(`Usage: node e2e/run.mjs [--tier 1|2|3|4|all] [--suite cli|web|ext|adb|all] [--strict]

Options:
  --tier   1|2|3|4|all   Run a single tier or all tiers (default: all)
  --suite  cli|web|ext|adb|all  Filter by subsystem suite (default: all)
  --strict               Fail if any pending-contract test is skipped (or set E2E_STRICT=1)
`);
      process.exit(0);
    } else if (arg === "--strict") {
      strict = true;
    } else if (arg === "--tier" && i + 1 < argv.length) {
      tier = argv[++i];
    } else if (arg.startsWith("--tier=")) {
      tier = arg.slice("--tier=".length);
    } else if (arg === "--suite" && i + 1 < argv.length) {
      suite = argv[++i];
    } else if (arg.startsWith("--suite=")) {
      suite = arg.slice("--suite=".length);
    } else {
      console.error(`Unknown or incomplete option: ${arg}`);
      process.exit(2);
    }
  }

  if (!["1", "2", "3", "4", "all"].includes(tier)) {
    console.error(`Invalid --tier ${tier}; expected 1|2|3|4|all`);
    process.exit(2);
  }
  if (!["cli", "web", "ext", "adb", "all"].includes(suite)) {
    console.error(`Invalid --suite ${suite}; expected cli|web|ext|adb|all`);
    process.exit(2);
  }
  return { tier, suite, strict };
}

function selectNodeFiles(tier, suite) {
  if (suite === "adb") return [];
  const tiers = tier === "all" ? ["1", "2", "3", "4"] : [tier];
  const files = [];
  for (const t of tiers) {
    if (t === "1") {
      if (suite === "all" || suite === "cli") {
        files.push(join(REPO_ROOT, "e2e/tiers/tier1_cli.test.mjs"));
      }
      if (suite === "all" || suite === "web" || suite === "ext") {
        files.push(join(REPO_ROOT, "e2e/tiers/tier1_web_ext.test.mjs"));
      }
    } else if (t === "2") {
      files.push(join(REPO_ROOT, "e2e/tiers/tier2_boundaries.test.mjs"));
    } else if (t === "3") {
      files.push(join(REPO_ROOT, "e2e/tiers/tier3_pairwise.test.mjs"));
    } else if (t === "4") {
      files.push(join(REPO_ROOT, "e2e/tiers/tier4_workloads.test.mjs"));
    }
  }
  return files.filter((f) => existsSync(f));
}

async function runNodeSuite(files, suite, signal) {
  if (files.length === 0) {
    return { tests: 0, passed: 0, failed: 0, skipped: 0, success: true };
  }
  const options = {
    files,
    concurrency: 1,
    isolation: "process",
    signal,
  };
  if (suite !== "all") {
    options.testNamePatterns = [new RegExp(`\\[${suite}\\]`)];
  }
  const stream = runNodeTests(options);
  let summary = null;
  stream.on("test:summary", (data) => {
    if (data.file === undefined) {
      summary = data;
    }
  });
  const reporter = new specReporter();
  stream.compose(reporter).pipe(process.stdout);

  await new Promise((resolveDone, rejectDone) => {
    stream.on("end", resolveDone);
    stream.on("error", (err) => {
      if (signal?.aborted) {
        resolveDone();
      } else {
        rejectDone(err);
      }
    });
  });

  const c = summary?.counts || { tests: 0, passed: 0, failed: 0, skipped: 0 };
  return {
    tests: c.tests ?? 0,
    passed: c.passed ?? 0,
    failed: (c.failed ?? 0) + (c.cancelled ?? 0),
    skipped: (c.skipped ?? 0) + (c.todo ?? 0),
    success: Boolean(summary?.success),
  };
}

let activeChild = null;

function toWslPath(winPath) {
  const m = winPath.match(/^([A-Za-z]):[\\/](.*)$/);
  if (!m) return winPath.replace(/\\/g, "/");
  return `/mnt/${m[1].toLowerCase()}/${m[2].replace(/\\/g, "/")}`;
}

function findWslDistro() {
  const res = spawnSync("wsl.exe", ["-l", "-q"], {
    stdio: ["ignore", "pipe", "ignore"],
  });
  if (res.status !== 0 || !res.stdout) return null;
  const raw = res.stdout.includes(0)
    ? res.stdout.toString("utf16le")
    : res.stdout.toString("utf8");
  const distros = raw
    .replace(/\uFEFF/g, "")
    .split(/\r?\n/)
    .map((s) => s.trim())
    .filter((s) => s && !/^docker-desktop/i.test(s));
  if (distros.length === 0) return null;
  const preferred = distros.find((d) => d === "Ubuntu-22.04") || distros[0];
  const check = spawnSync("wsl.exe", ["-d", preferred, "--", "which", "python3"], {
    stdio: ["ignore", "pipe", "ignore"],
  });
  return check.status === 0 ? preferred : null;
}

async function runAdbSuite(tier, strict) {
  const adbTest = join(REPO_ROOT, "e2e/tiers/adb_e2e_test.py");
  if (!existsSync(adbTest)) {
    return { tests: 0, passed: 0, failed: 0, skipped: 0, success: true };
  }
  console.log("\n=== Running Python ADB E2E Suite ===");
  let cmd;
  let args;
  let spawnOpts;
  if (process.platform === "win32") {
    const wslDistro = findWslDistro();
    if (wslDistro) {
      const wslRepo = toWslPath(REPO_ROOT);
      cmd = "wsl.exe";
      args = [
        "-d",
        wslDistro,
        "--cd",
        REPO_ROOT,
        "--",
        "env",
        `PYTHONPATH=${wslRepo}/adb/src`,
        `E2E_TIER=${tier}`,
        `E2E_STRICT=${strict ? "1" : "0"}`,
        "python3",
        "-m",
        "unittest",
        "-v",
        "e2e/tiers/adb_e2e_test.py",
      ];
      spawnOpts = {
        cwd: REPO_ROOT,
        env: process.env,
        stdio: ["ignore", "pipe", "pipe"],
      };
    } else {
      const py = findPython();
      if (!py) {
        console.error("Neither WSL (with python3) nor local Python 3 is available for ADB E2E suite.");
        return { tests: 0, passed: 0, failed: 1, skipped: 0, success: false };
      }
      cmd = py;
      args = ["-m", "unittest", "-v", "e2e/tiers/adb_e2e_test.py"];
      spawnOpts = {
        cwd: REPO_ROOT,
        env: {
          ...process.env,
          PYTHONPATH: join(REPO_ROOT, "adb/src"),
          E2E_TIER: tier,
          E2E_STRICT: strict ? "1" : "0",
        },
        stdio: ["ignore", "pipe", "pipe"],
      };
    }
  } else {
    cmd = findPython() || "python3";
    args = ["-m", "unittest", "-v", "e2e/tiers/adb_e2e_test.py"];
    spawnOpts = {
      cwd: REPO_ROOT,
      env: {
        ...process.env,
        PYTHONPATH: join(REPO_ROOT, "adb/src"),
        E2E_TIER: tier,
        E2E_STRICT: strict ? "1" : "0",
      },
      stdio: ["ignore", "pipe", "pipe"],
    };
  }
  const res = await new Promise((resolveDone, rejectDone) => {
    const child = spawn(cmd, args, spawnOpts);
    activeChild = child;
    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (d) => {
      const s = d.toString("utf8");
      stdout += s;
      process.stdout.write(s);
    });
    child.stderr.on("data", (d) => {
      const s = d.toString("utf8");
      stderr += s;
      process.stderr.write(s);
    });
    child.on("error", (err) => {
      if (activeChild === child) activeChild = null;
      rejectDone(err);
    });
    child.on("close", (code, signal) => {
      if (activeChild === child) activeChild = null;
      resolveDone({ status: code, signal, stdout, stderr });
    });
  });

  const combined = `${res.stdout || ""}\n${res.stderr || ""}`;
  const ranMatch = combined.match(/Ran (\d+) tests? in /);
  const total = ranMatch ? Number(ranMatch[1]) : 0;
  const skippedMatch = combined.match(/skipped=(\d+)/);
  const failuresMatch = combined.match(/failures=(\d+)/);
  const errorsMatch = combined.match(/errors=(\d+)/);
  const skipped = skippedMatch ? Number(skippedMatch[1]) : 0;
  const failed =
    (failuresMatch ? Number(failuresMatch[1]) : 0) +
    (errorsMatch ? Number(errorsMatch[1]) : 0);
  const passed = Math.max(0, total - skipped - failed);
  return {
    tests: total,
    passed,
    failed: res.status === 0 ? failed : Math.max(1, failed),
    skipped,
    success: res.status === 0,
  };
}

const { tier, suite, strict } = parseArgs(process.argv.slice(2));
const runTmp = makeTempDir("msgprune-e2e-run-");
const runScratch = join(runTmp, "tmp");
mkdirSync(runScratch, { recursive: true });
process.env.TMPDIR = runScratch;
process.env.TMP = runScratch;
process.env.TEMP = runScratch;

const ac = new AbortController();
let interrupting = false;
let nodeSuitePromise = null;

async function onSignal(sig) {
  if (interrupting) {
    removeDir(runTmp);
    process.exit(sig === "SIGINT" ? 130 : 143);
  }
  interrupting = true;
  ac.abort();
  if (activeChild && activeChild.exitCode === null) {
    activeChild.kill(sig);
    await Promise.race([
      new Promise((r) => activeChild.once("close", r)),
      new Promise((r) => setTimeout(r, 1500)),
    ]);
    if (activeChild && activeChild.exitCode === null) {
      activeChild.kill("SIGKILL");
    }
  }
  if (nodeSuitePromise) {
    await Promise.race([
      nodeSuitePromise.catch(() => {}),
      new Promise((r) => setTimeout(r, 2000)),
    ]);
  }
  await new Promise((r) => setTimeout(r, 250));
  removeDir(runTmp);
  process.exit(sig === "SIGINT" ? 130 : 143);
}

process.on("SIGINT", () => void onSignal("SIGINT"));
process.on("SIGTERM", () => void onSignal("SIGTERM"));

let exitCode = 0;

try {
  const nodeFiles = selectNodeFiles(tier, suite);
  let nodeStats = { tests: 0, passed: 0, failed: 0, skipped: 0, success: true };
  let adbStats = { tests: 0, passed: 0, failed: 0, skipped: 0, success: true };

  process.env.E2E_STRICT = strict ? "1" : "0";
  process.env.E2E_TIER = tier;
  process.env.E2E_SUITE = suite;

  if (nodeFiles.length > 0) {
    console.log("Building ./cmd/msgprune once for E2E run...");
    const bin = buildMsgpruneBinary(runTmp);
    process.env.E2E_BIN = bin;
    const caps = await detectCapabilities(bin);
    process.env.E2E_CAPS_JSON = JSON.stringify(caps);
    console.log("Detected binary capabilities:", JSON.stringify(caps));
    console.log(`\n=== Running Node E2E Suites (tier=${tier}, suite=${suite}) ===`);
    process.env.E2E_TEST_WORKER = "1";
    nodeSuitePromise = runNodeSuite(nodeFiles, suite, ac.signal);
    nodeStats = await nodeSuitePromise;
    nodeSuitePromise = null;
  }

  if (!interrupting && (suite === "all" || suite === "adb")) {
    adbStats = await runAdbSuite(tier, strict);
  }

  const totalTests = nodeStats.tests + adbStats.tests;
  const totalPassed = nodeStats.passed + adbStats.passed;
  const totalFailed = nodeStats.failed + adbStats.failed;
  const totalSkipped = nodeStats.skipped + adbStats.skipped;

  console.log("\n============================================================");
  console.log(`E2E Summary (tier=${tier}, suite=${suite}, strict=${strict})`);
  console.log(
    `  Node (CLI/Web/Ext): total=${nodeStats.tests} passed=${nodeStats.passed} failed=${nodeStats.failed} skipped=${nodeStats.skipped}`
  );
  console.log(
    `  Python (ADB):       total=${adbStats.tests} passed=${adbStats.passed} failed=${adbStats.failed} skipped=${adbStats.skipped}`
  );
  console.log(
    `  Combined:           total=${totalTests} passed=${totalPassed} failed=${totalFailed} skipped=${totalSkipped}`
  );
  console.log("============================================================");

  if (!nodeStats.success || !adbStats.success || totalFailed > 0) {
    exitCode = 1;
  } else if (strict && totalSkipped > 0) {
    console.error(
      `[STRICT] ${totalSkipped} test(s) were skipped; zero skips permitted in --strict mode.`
    );
    exitCode = 1;
  }
} finally {
  removeDir(runTmp);
}

process.exit(exitCode);
