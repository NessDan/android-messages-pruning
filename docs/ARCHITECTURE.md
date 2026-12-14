# Architecture & Assumption Audit

This document describes the architecture of `android-messages-pruning`, the **Assumption Audit** conducted across the codebase, and the **Target Safety Model** governing both tools.

---

## 1. Assumption Audit Summary

Early development prototypes were evaluated against the problem domain (non-root freeing of Google Messages media storage without losing text messages, plus reliable offline verification):

| Component | Decision | Rationale & Evidence |
|---|---|---|
| **Go `msgprune` + `mautrix-gmessages/pkg/libgm`** | **Keep** | RCS media lives inside Google Messages' private app storage, inaccessible over ADB without root. `libgm` speaks the Google Messages relay protocol and surfaces `MESSAGE_DELETED` notices for phone-paced deletion without brittle browser DOM scraping (`internal/gm/client.go`, `internal/prune/pace.go`). |
| **Embedded Local Web App + 3-tier Auth (`//go:embed app`)** | **Keep & Improve** | Zero-build embedded UI with strong localhost isolation (`#k=`, `X-Msgprune-Key`, AES-GCM/HMAC extension handover). Improved to redirect `localhost` → `127.0.0.1` preserving `#k=`, surface typed auth/pairing errors cleanly, support mid-run sign-in retries without aborting jobs, expose full filter/limit/backup/`Unpair` parity, and lift the 30-conversation truncation on Skip/Only (`cmd/msgprune/app.go`, `cmd/msgprune/app/app.js`). |
| **`gm.Source`-only transport abstraction** | **Replace (`gm.Backend` + `gm.Source` + `FakeBackend`)** | Pairing, cookie checks, session refresh, `Open`, and `Unpair` previously bypassed `gm.Source` and called `libgm` directly, making offline E2E testing of auth and pairing impossible. Promoting the boundary to `gm.Backend` + `gm.Source` enables deterministic `FakeBackend` simulation (`internal/gm/model.go`, `internal/gm/fake.go`). |
| **Message eligibility, pacing & backup safety** | **Improve (Critical Fixes)** | Tightened `convertMessage` to an explicit `isOnPhoneStatus` allowlist (`1, 2, 11, 100, 108, 109`) with `Type != 3` (excluding drafts, scheduled, sending, failed, deleted, and undownloaded media); fixed `Open()` fast-fail on network/TLS errors; fixed `lostAfter` (`10m`) > `silenceStop` (`5m`) so the 5-minute silence stop triggers properly; added `StillThere` verification on `ErrDeleteRefused`; hardened `--save-to` (upfront `CheckBackup` key precheck, 5 GB disk guard, `.partial` atomic writes, 0-byte rejection, SHA-256 `index.csv`, 5-failure circuit breaker); fixed `readNewer` tie-break and corrupt `inventory.json` backup; sped up `Fake.saveState()` for `-race` (`internal/gm/client.go`, `internal/prune/prune.go`, `internal/prune/pace.go`, `internal/scan/scan.go`). |
| **Vestigial attachment size estimation** | **Remove** | Removed dead pre-`ed6c9f5` `EstimateSizes` / `ui.ParseSize` / `Media.Estimated` / `prune.Options.Out` logic that mutated `Media.Size` with guesses; Google Messages omits sizes for most older attachments and videos, so `msgprune` reports exact message counts instead. |
| **Companion `adb/` (`msgprune-adb`)** | **Keep & Improve** | Essential for non-Google SMS apps and MMS messages that combine a photo with a caption (part-level deletion keeps text). Moved default `--data-dir` / `--backup-dir` out of the repository checkout to OS user-scoped directories (`default_app_dir()`) and aligned docs/tests (`adb/src/msgprune/__main__.py`, `adb/src/msgprune/report.py`). |
| **CI, Documentation & Repo Hygiene** | **Improve** | Added `gofmt`, `go test -race`, extension `npm test`, offline headless Chrome E2E, full 4-tier opaque-box `e2e/` suite, `py_compile`, `CONTRIBUTING.md`, `SECURITY.md`, and aligned `README.md` + screenshots with actual behavior. |

---

## 2. Dual-Tool Architecture

Android stores messages in two separate places depending on transport and app:

1. **`msgprune` (Root Go CLI & Web App — AGPL-3.0)**
   - Talks to Google Messages on your phone through Google's Messages for Web relay (`libgm`).
   - Handles **both RCS and MMS** media-only messages inside Google Messages' private storage (no USB cable, no root, no phone app install).
   - Leaves MMS messages that combine text + attachment in the same message untouched.
2. **`msgprune-adb` (`adb/` Python 3.9+ CLI — MIT)**
   - Talks to Android's shared `content://mms` / `content://mms/part` store over USB (`adb shell`).
   - Handles **MMS attachments only** (including stripping media parts from MMS messages that also carry a text caption, optionally inserting a placeholder text part), for non-Google SMS apps or older shared-store setups.
   - Cannot reach Google Messages' private RCS storage.

### Package Map

```
cmd/msgprune/
├── main.go, run.go, keeper.go   # CLI subcommands (app, pair, scan, prune, status, unpair, inspect, version)
├── app.go, app/                 # Local 127.0.0.1 HTTP server & zero-build embedded Web UI
├── extension.go, extension/     # MV3 sign-in helper extension & HMAC/AES-GCM handover
├── logredact.go                 # Redacts raw "data"/"evt" protocol fields from msgprune.log
└── testdata/extension/          # Extension unit tests & offline Chrome E2E (e2e.mjs)

internal/
├── gm/                          # Backend & Source interfaces, LiveBackend (libgm), FakeBackend & --demo
├── scan/                        # Incremental resumable scanner & atomic inventory.json persistence
├── prune/                       # Selection filters, CheckBackup, backupStore, notice/read-back pacing, JSONL journals
├── report/                      # Scan summary formatting & category labels
├── signin/                      # Cookie/cURL parsing, clipboard, hidden paste, temporary CDP sign-in window
└── ui/                          # Terminal formatting, age/date cutoff parsing, typed confirmation

adb/
├── msgprune-adb                 # Zero-dependency launcher wrapper
├── src/msgprune/                # __main__, adb, inventory, selection, prune, report, util
└── tests/                       # Unit tests + SQLite/shell fakephone harness
```

---

## 3. `gm.Backend` / `gm.Source` & Offline Testability

All application logic in `cmd/msgprune`, `internal/scan`, and `internal/prune` programs against two interfaces in `internal/gm/model.go`:

- **`gm.Backend`** (`LiveBackend` in production, `FakeBackend` for offline tests):
  - `HasPairing(sessionPath)` / `HasActiveSignIn(sessionPath)`
  - `Open(ctx, sessionPath, log, events)` → opens a `gm.Source`
  - `PairWithGoogle(...)` / `PairWithQR(...)`
  - `CheckSignIn(...)` / `RefreshSignIn(...)` / `StoreSignIn(...)`
  - `Unpair(...)`
- **`gm.Source`** (`Live` or `Fake`):
  - `Conversations`, `Messages`, `DeleteMessage`, `StillThere`, `DeletedNotices`, `DownloadMedia`, `UseSignIn`, `Restoring`, `SetPageSize`, `Close`

**Offline execution modes:**
- `--demo`: Runs `msgprune` against an isolated synthetic demo dataset (`<data-dir>/demo/`) with pre-populated conversations and attachments.
- `--fake-backend` and `--fake-config <json|path>` (or `MSGPRUNE_FAKE_CONFIG`): Runs the full CLI/Web App against stateful `FakeBackend` persisted in `<data-dir>`, supporting simulated pairing, emoji confirmation, cookie expiry/wrong-account errors, pairing replacement, silent-drop vs notice-emitting phones, `ErrDeleteRefused`, and download failures.
- Verified end-to-end by `go test -race ./...`, `npm --prefix cmd/msgprune/extension test`, `node cmd/msgprune/testdata/extension/e2e.mjs`, `adb` `unittest`, and the 4-tier opaque-box `e2e/run.mjs --tier all --strict` suite.

---

## 4. Target Safety Model (Invariants 1–6)

1. **Strict Candidate Eligibility:** Only messages with no text, no subject, no location, downloaded media (`Type != 3`), and an on-phone status (`isOnPhoneStatus` allowlist: `1, 2, 11, 100, 108, 109`) are deletable (`System` tombstones `23, 117, 200+`, drafts `3`, scheduled `16`, sending/failed/canceled, and undownloaded media `101–107, 110–118` are excluded). In `msgprune-adb`, only non-text/non-SMIL parts from received/sent MMS (`msg_box` in `(1, 2)`) are eligible.
2. **Dry-Run Default & Explicit Confirmation:** `prune` defaults to preview mode (`--apply` required for CLI; preview before Delete button in Web UI) and requires typing `delete` (or `prune` in `msgprune-adb`) unless `--yes` is passed explicitly on the CLI.
3. **Resumable Incremental Scanning:** `scan` checkpoints progress atomically to `inventory.json` (`0600`). Corrupt or incompatible inventory files are preserved as `inventory.json.corrupt-<timestamp>` with an explicit error rather than silently discarded.
4. **Hardened Backup-Before-Delete (`--save-to`):** Upfront `CheckBackup` reports downloadable vs missing-key attachments in preview. During apply, `backupStore` enforces ≥ 5 GB free disk space (`minFreeAfterBackup`), writes to `.partial` before atomic rename, rejects 0-byte cached downloads, maintains a SHA-256 `index.csv` manifest, halts after 5 consecutive backup failures (`saveFailed`), and never deletes a message whose backup failed.
5. **Phone-Paced Deletion & Verification:**
   - **Notice mode (`byNotices`):** Waits up to `noticeWait` (`1s`) per delete, pauses when pending exceeds `maxBehind` (`25`) until `resumeBelow` (`5`), stops after `silenceStop` (`5m`) without progress (`lostAfter` = `10m`).
   - **Read-back mode (`byReadBack`):** Reads back before deleting until a message is seen on the phone (then every `verifyEvery` = `25` items), stopping immediately (`ErrStopped`) on the first verified item still present after `stillThereGrace` (`1m`); if the first `maxUnseen` (`5`) consecutive messages cannot be found beforehand, it logs `verify_unavailable` and stops read-back checks.
   - **Refusal & failure circuit breakers:** Stops on `maxFailedInARow` (`5`) or `maxRefusedInARow` (`25`). On `ErrDeleteRefused`, checks `StillThere` before removing from `inventory.json` (unless `--no-check`) and surfaces `AlreadyGone` counts separately.
6. **Least-Privilege Local & ADB Operation:** Local Web App binds only to `127.0.0.1` with `#k=`, `X-Msgprune-Key`, `Host`/`Origin` validation, strict CSP, and AES-256-GCM/HMAC-SHA256 extension handover. `msgprune-adb` uses single-row URIs (`content://mms/part/<id>`), canary-tests the first message, and restores the prior `WRITE_SMS` app-op on exit or `Ctrl-C`.

---

## 5. End-to-End Lifecycle Data Flow

```
  Pair / Auth (Extension AES-GCM | cURL Paste | CDP Window | --qr)
        │
        ▼
  Incremental Scan  ──►  inventory.json (0600) + last-scan.txt (0600)
        │
        ▼
  Select & Preview  ──►  Filters (types, older-than, only/skip, pinned, groups, direction, protocol, limit)
        │                + CheckBackup (missing-key precheck)
        ▼
  Backup (--save-to) ─►  5 GB disk guard ─► .partial ─► atomic rename + SHA-256 index.csv
        │
        ▼
  Paced Delete      ──►  DeleteMessage ─► byNotices / byReadBack / unchecked + StillThere check
        │
        ▼
  Journal           ──►  journals/<timestamp>-prune.jsonl (0600)
```
