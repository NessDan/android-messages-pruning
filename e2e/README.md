# Offline Opaque-Box E2E Test Suite (`e2e/`)

This directory contains the 100% offline, deterministic, opaque-box 4-tier end-to-end test suite for `msgprune` (Go CLI, Local Web App, Chrome MV3 Extension) and `msgprune-adb` (Python USB/ADB CLI).

## Prerequisites

- **Go** (`go` 1.24+) — builds `./cmd/msgprune` once per test run into a temporary directory
- **Node.js** (`node` v22+, verified on v24) — zero external `npm` dependencies (built-in `node:test`, `node:assert/strict`, `node:child_process`, `node:http`, `node:crypto`)
- **Python 3** (`python3` 3.9+) — runs `adb_e2e_test.py` with `adb/tests/fakephone` on `PATH`
- **Google Chrome / Chromium** — driven headless via `--headless=new --remote-debugging-pipe --enable-unsafe-extension-debugging` (override path with `CHROME=/path/to/chrome`)

## Running the Suite

```bash
# Run all tiers and all suites (baseline mode: pending M1/M2/M3 contracts skip cleanly)
node e2e/run.mjs

# Run a single tier
node e2e/run.mjs --tier 1
node e2e/run.mjs --tier 2
node e2e/run.mjs --tier 3
node e2e/run.mjs --tier 4

# Filter by subsystem suite
node e2e/run.mjs --suite cli
node e2e/run.mjs --suite web
node e2e/run.mjs --suite ext
node e2e/run.mjs --suite adb

# Strict mode (zero skips permitted; required for M4 Final Milestone)
node e2e/run.mjs --strict
# or: E2E_STRICT=1 node e2e/run.mjs
```

## Tier Descriptions

| Tier | File(s) | Purpose |
|------|---------|---------|
| **Tier 1** | `tiers/tier1_cli.test.mjs`, `tiers/tier1_web_ext.test.mjs`, `tiers/adb_e2e_test.py` (`Tier1AdbTests`) | Fast smoke & feature contract checks across all 10 features (F1–F10) |
| **Tier 2** | `tiers/tier2_boundaries.test.mjs`, `tiers/adb_e2e_test.py` (`Tier2AdbTests`) | Boundary Value Analysis (BVA), invalid input combinations, fault injection, and security/permission edges |
| **Tier 3** | `tiers/tier3_pairwise.test.mjs`, `tiers/adb_e2e_test.py` (`Tier3AdbTests`) | Cross-feature pairwise combinations & CLI ↔ Web ↔ Extension parity |
| **Tier 4** | `tiers/tier4_workloads.test.mjs`, `tiers/adb_e2e_test.py` (`Tier4AdbTests`) | End-to-end user lifecycles, squatter/origin isolation soak, and high-volume `fakephone` workloads |

## Baseline vs. `--strict` Behavior

- **Baseline mode** (default): All baseline tests (`--demo`, existing Web App & Extension handover/security, `adb/tests/fakephone`) run and must pass 100%. Tests covering planned M1/M2/M3 features (`--fake-backend`, `MSGPRUNE_FAKE_CONFIG` fault injection, `--skip-pinned`/`--skip-groups`/`--only-groups`/`--direction`/`--protocol`, Go `index.csv`, corrupt `inventory.json` backup, corrupt `session.json` `unpair`, `localhost`→`127.0.0.1` redirect, Web UI >30-conv search/`--limit`/`--save-to`/`Unpair`/`AlreadyGone`/`connectAgain`, `adb/` user-scoped default dirs) probe the compiled binary/UI behaviorally via `detectCapabilities()` and skip cleanly with `[PENDING M1/M2/M3]` when not yet present.
- **Strict mode** (`--strict` or `E2E_STRICT=1`): Capability gating is enforced as hard assertions and `e2e/run.mjs` exits non-zero if any test is skipped.

## `--fake-backend` Fault-Injection Contract (`MSGPRUNE_FAKE_CONFIG`)

When `--fake-backend` is implemented (M2), CLI and `app` commands persist state in `<dataDir>/fake-backend.json` and optionally load a JSON fault/fixture config from `MSGPRUNE_FAKE_CONFIG`:

- `emoji`, `accountByCookie`, `rejectedCookies`, `pairingReplaced`, `pairingGone`, `signInEnded`
- `failMessagesAfter`, `messagesErr` (`"sign_in_ended"` | `"no_response"`)
- `refuseDeletes`, `ignoreDeletes`, `alreadyGoneMsgIds`, `fastTimers`
- `missingKeyMsgIds`, `zeroByteMsgIds`, `downloadErr`, `pinnedConvIds`

## Isolation & Opaque-Box Guarantees

- Zero imports of Go `internal/*` packages or Python `msgprune.*` internals in assertions.
- Zero external network calls (`messages.google.com` and `accounts.google.com` are never contacted).
- Every test isolates its own temporary `HOME`, `XDG_*`, `--data-dir`, `--save-to`/`--backup-dir`, and `FAKEPHONE_ROOT`, and cleans up processes and temp directories on exit.
