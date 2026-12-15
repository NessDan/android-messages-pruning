# Architecture & Assumption Audit

This document covers the architecture of `android-messages-pruning`, the full audit findings and fixes across wireless and USB modes, and the six safety invariants enforced by the codebase.

---

## 1. Audit Summary & Fixes

Every component was reviewed against the core problem (freeing Android Messages media storage without root and without losing text messages, while keeping all tests 100% offline):

| Component | Decision | Findings & Fixes |
|---|---|---|
| **Go `msgprune` + `libgm` (`internal/gm`)** | **Keep & Harden** | RCS media lives inside Google Messages' private storage, unreachable over ADB without root. `libgm` speaks the Messages for Web relay and surfaces `MESSAGE_DELETED` notices. Fixed: removed dead QR pairing (`PairWithQR`, retired by Google), added `SPAM_BLOCKED` (`"spam"`) to `Conversations()` alongside `INBOX` and `ARCHIVE`, retried `libgm.ErrHadMultipleDevices` with `GaiaHackyDeviceSwitcher` 1..2 (disconnecting between attempts), classified `ErrPhoneInactive` / `ErrPhoneNotFound` / `ErrCallerNoPermission`, and fixed `classifyFetchConfigErr` so `context.DeadlineExceeded`, `net.Error`, and HTTP `5xx`/`429` map to `ErrNetwork` instead of `ErrSignInRejected`. |
| **On-Demand Media Backup (`GetFullSizeImage`)** | **Fix (Major Gap Closed)** | Older attachments often lack cached `MediaID` + `Key` in the initial scan, which previously prevented backing them up before deletion. Added `Media.PartID` (`ActionMessageID`), `gm.MessageMediaDownloader`, `Client.DownloadMessageMedia` (direct download when cached, legacy-inventory `FetchMessages` lookup if `PartID` is absent, then `GetFullSizeImage` + 60s waiter notified by `*libgm.WrappedMessage` with a 12s fallback `FetchMessages` poll), and `BackupPlan.PhoneUpload` in `prune.CheckBackup`. |
| **Pacing, Eligibility & Run Integrity (`internal/prune`, `internal/scan`, `cmd/msgprune/run.go`)** | **Fix (Critical Safety)** | Fixed `pacer.silent()` to track `waitingSince` across `sent`/`got`/`expire`/`forget` so slow on-demand backups with empty `outstanding` never false-trigger `silenceStop`. Kept strict `isOnPhoneStatus` allowlist (`1, 2, 11, 100, 108, 109`) + `Type != 3`, `lostAfter` (`10m`) > `silenceStop` (`5m`), `StillThere` checks on `ErrDeleteRefused`, 5 GB disk guard, `.partial` atomic writes, 0-byte rejection, SHA-256 `index.csv`, 5-failure circuit breaker, and `.corrupt-<timestamp>` inventory preservation. Fixed `run.go` to propagate `Verified` and aggregate `DeletedKinds` across mid-run sign-in refreshes, and updated `handleDelete` to report `res.DeletedKinds` on partial runs. |
| **Sign-In & Browser Extension (`internal/signin`, `cmd/msgprune/extension`)** | **Expand & Polish** | Expanded Google auth cookies from 7 to 13 (6 required: `SID`, `HSID`, `SSID`, `APISID`, `SAPISID`, `OSID` plus 7 optional: `__Secure-1PSIDTS`, `__Secure-3PSIDTS`, `__Secure-1PSID`, `__Secure-3PSID`, `SIDCC`, `__Secure-1PSIDCC`, `__Secure-3PSIDCC`) in both `internal/signin/signin.go` and `cmd/msgprune/extension/helper.js`, with `*://*.google.com/*` added to `manifest.json`. Added `ProgramW6432`, Chromium, and Vivaldi to Windows `FindBrowser()`, and hardened `WithBrowser` (`--window-size=560,720` with visible HTTPS URL bar + 400ms post-redirect cookie settle). |
| **Embedded Local Web App & Server (`cmd/msgprune/`)** | **Upgrade** | Made the MV3 browser extension the #1 recommended connect path, with a temporary Google Sign-In window (`POST /api/connect/window`, `POST /api/signin/window`) and manual cURL/clipboard paste as fallbacks (dead QR pairing removed). Added Smart Cleanup Presets, native OS folder picker (`POST /api/pick-folder`) and allowlisted folder opener (`POST /api/open-folder`, `dialogs*.go`), built-in USB mode UI (`#usb-panel` wired to `/api/usb/*`), single-instance browser re-open (`singleinstance.go`, `running.json`), warm obsidian dark + studio paper light themes, and full `Show all` + per-row `Skip`/`Only` conversation actions. Fixed Windows URL launching via `ShellExecuteW` (preserving `#k=`) and Explorer quoting via `SysProcAttr.CmdLine`. |
| **Built-In Pure-Go USB Engine (`internal/adb`)** | **Add** | Implemented zero-external-dependency Go package `internal/adb` (Go stdlib only) providing `FindADB`, `Doctor`, `Scan`, `LoadScan`/`SaveScan`, `Preview`, `Prune`, and an injectable `Runner` interface. Wired into `/api/usb/{status,doctor,scan,preview,prune}` so non-technical users get Phone Doctor, MMS scanning, and caption-safe MMS part pruning right in the browser UI without installing Python. |
| **Companion Python CLI (`adb/`) & Cross-Platform E2E (`e2e/`)** | **Keep & Fix Windows** | Fixed Windows CRLF bugs breaking Android/WSL scripts by forcing `newline="\n"` on remote scripts and text pushed to the phone in `adb/src/msgprune/adb.py` and pinning `eol=lf` in `adb/.gitattributes`. Added Windows `adb.exe` search paths and `adb/msgprune-adb.cmd`. Updated `e2e/` and `cmd/msgprune/testdata/extension/e2e.mjs` for Windows (`findChrome`, `findGo`, `findPython`, case-insensitive `APPDATA`/`USERPROFILE` stripping, pure-Python `ctypes` ConPTY for TTY tests, and WSL execution for the POSIX ADB fakephone suite). |
| **Packaging & Installers (`scripts/`, `.github/workflows/`)** | **Add** | Added SHA-256 verified 1-line installers (`scripts/install.ps1` for Windows, `scripts/install.sh` for macOS/Linux) and macOS `.app` bundle packaging (`msgprune-<tag>-darwin-<arch>-app.zip`) in `.github/workflows/release.yml`. |

---

## 2. Dual-Mode & Dual-Tool Architecture

Android stores message attachments in two separate places depending on transport and app:

1. **Google Messages Wireless Mode (`msgprune` root Go CLI & Web App - AGPL-3.0)**
   - Connects to Google Messages through Google's Messages for Web relay (`libgm`), via the recommended MV3 browser extension, a temporary Google sign-in window, or pasted cURL.
   - Handles **both RCS and MMS** media-only messages inside Google Messages' private storage (no cable, no root, no phone app).
   - Leaves MMS messages that combine text and an attachment in the same message untouched.
2. **Built-In USB Cable Mode (`internal/adb` + Web UI USB tab - AGPL-3.0 as part of `msgprune`) & Standalone `msgprune-adb` (`adb/` Python 3.9+ CLI - MIT)**
   - Connects to Android's shared `content://mms` / `content://mms/part` store over USB (`adb shell`).
   - Provides **Phone Doctor** (comparing Google Messages storage vs the shared SMS/MMS store via `dumpsys diskstats`), exact-byte MMS scanning, and part-level MMS pruning (stripping media parts while keeping text captions, optionally adding a text placeholder).
   - Cannot reach Google Messages' private RCS storage without root.

### Package Map

```
cmd/msgprune/
├── main.go, run.go, keeper.go   # CLI subcommands (app, pair, scan, prune, status, unpair, inspect, version)
├── app.go, app/                 # Local 127.0.0.1 HTTP server & zero-build embedded Web UI (Wireless + USB)
├── dialogs.go                   # /api/pick-folder & allowlisted /api/open-folder (canonicalPath)
├── dialogs_windows.go           # Windows ShellExecuteW browser open, Explorer quoting, STA FolderBrowserDialog
├── dialogs_other.go             # macOS osascript / open & Linux zenity / kdialog / xdg-open
├── singleinstance.go            # running.json (0600) probe & browser re-open (!noBrowser && port == 0)
├── usb_api.go                   # /api/usb/{status,doctor,scan,preview,prune} wired to internal/adb
├── extension.go, extension/     # MV3 sign-in helper extension & HMAC/AES-GCM handover
├── logredact.go                 # Redacts raw "data"/"evt" protocol fields from msgprune.log
└── testdata/extension/          # Extension unit tests & offline Chrome E2E (e2e.mjs)

internal/
├── gm/                          # Backend, Source & MessageMediaDownloader, LiveBackend (libgm), FakeBackend & --demo
├── adb/                         # Pure-Go stdlib USB/ADB engine (Doctor, Scan, Preview, Prune, disk_* free space)
├── scan/                        # Incremental resumable scanner & atomic inventory.json persistence
├── prune/                       # Selection filters, CheckBackup (with PhoneUpload), backupStore, waitingSince pacer, journals
├── report/                      # Scan summary formatting & category labels
├── signin/                      # 13-cookie parser, clipboard, hidden paste, temporary CDP sign-in window
└── ui/                          # Terminal formatting, age/date cutoff parsing, typed confirmation

adb/
├── msgprune-adb                 # POSIX launcher wrapper (LF pinned via adb/.gitattributes)
├── msgprune-adb.cmd             # Windows launcher wrapper
├── src/msgprune/                # Standalone MIT Python 3.9+ package (stdlib only)
└── tests/                       # Unit tests + SQLite/shell fakephone harness

scripts/
├── install.ps1                  # Windows 1-line installer (SHA-256 verified, PATH + Start Menu + Desktop)
└── install.sh                   # macOS (.app + quarantine clear) & Linux (.desktop) 1-line installer
```

---

## 3. Offline Testability Boundaries

- **Wireless (`gm.Backend` + `gm.Source` + `gm.MessageMediaDownloader`):** All application logic in `cmd/msgprune`, `internal/scan`, and `internal/prune` depends only on interfaces in `internal/gm/model.go`. `libgm` is isolated inside `internal/gm/client.go`.
  - `--demo` runs against a synthetic demo phone in `<data-dir>/demo/`.
  - `--fake-backend` / `--fake-config` (or `MSGPRUNE_FAKE_CONFIG`) runs the full CLI and Web App against stateful `FakeBackend`, simulating Google Account pairing, window sign-in cookies, emoji confirmation, cookie expiry, wrong-account errors, pairing replacement, on-demand `GetFullSizeImage` uploads (`OnDemandMsgIDs`), silent-drop vs notice-emitting phones, `ErrDeleteRefused`, and download failures.
- **USB (`adb.Runner` + `adb.Client`):** `internal/adb` takes an injectable `Runner` and `FreeSpace` hook so all 12 Go test suites run 100% offline with zero device attached. `adb/` runs its full CLI against a SQLite-backed shell `fakephone` harness.
- **Native dialogs (`MSGPRUNE_FAKE_PICK_FOLDER`):** `/api/pick-folder` returns `MSGPRUNE_FAKE_PICK_FOLDER` when set, allowing deterministic offline E2E tests without popping OS dialogs.

---

## 4. Target Safety Model (Invariants 1-6)

1. **Strict Candidate Eligibility:**
   - Wireless: Only messages with no text, no subject, no location, downloaded media (`Type != 3`), and an on-phone status in `isOnPhoneStatus` (`1, 2, 11, 100, 108, 109`) are deletable (`System` tombstones `23, 117, 200+`, drafts `3`, scheduled `16`, sending/failed/canceled, and undownloaded media `101-107, 110-118` are excluded).
   - USB (`internal/adb` and `adb/`): Only inbox/sent MMS (`msg_box` 1 or 2) are eligible. `text/plain`, `application/smil`, text categories, and `msgprune_ph_*` placeholders are unconditionally excluded.
2. **Dry-Run Default & Explicit Confirmation:** `prune` defaults to preview mode (`--apply` required for CLI, preview before Delete button in Web UI) and requires typing `delete` (or `prune` in USB/ADB) unless CLI `--yes` is passed explicitly.
3. **Resumable Incremental Scanning:** `scan` checkpoints progress atomically to `inventory.json` (`0600`). Corrupt or incompatible inventory files are preserved as `inventory.json.corrupt-<timestamp>` with an explicit error instead of being overwritten. USB mode persists `usb-scan.json` and `usb-sizes.json` (`0600`).
4. **Hardened Backup-Before-Delete (with On-Demand `GetFullSizeImage`):**
   - `CheckBackup` reports direct downloads, on-demand phone uploads (`PhoneUpload`), and missing-key items up front in preview.
   - During backup, `DownloadMessageMedia` downloads cached attachments directly or requests older ones from the phone via `GetFullSizeImage` (waiting up to 60s for `*libgm.WrappedMessage` with a 12s `FetchMessages` fallback poll).
   - Both wireless (`--save-to`) and USB backups enforce at least 5 GB free disk space (`minFreeAfterBackup`), write to `.partial` before atomic rename, reject empty files, record SHA-256 digests in `index.csv`, stop after 5 consecutive backup failures, and never delete an item whose backup failed.
5. **Phone-Paced Deletion & Verification:**
   - **Notice mode (`byNotices`):** Waits up to `noticeWait` (`1s`) per delete, pauses when pending exceeds `maxBehind` (`25`) until `resumeBelow` (`5`), and stops after `silenceStop` (`5m`) without progress (`lostAfter` = `10m`). `pacer.silent()` measures elapsed time from `waitingSince` (set when `outstanding` becomes non-empty, updated on `got`, cleared when `outstanding` empties in `got`/`expire`/`forget`), preventing slow on-demand backups from tripping `silenceStop`. When `outstanding > maxBehind` stalls for `reconcileWait` (`3s`) without notices (for example, when Android locks its screen and suppresses `MESSAGE_DELETED` push updates), `Apply` probes outstanding messages via `StillThere` to confirm deletions that already completed, retries still-present messages once, and restores persistently undeleted items back into `inventory.json` before stopping.
   - **Read-back mode (`byReadBack`):** Reads back before deleting until seen on the phone (then every `verifyEvery` = `25` items), stopping immediately (`ErrStopped`) on the first verified item still present after `stillThereGrace` (`1m`). If the first `maxUnseen` (`5`) consecutive messages cannot be found beforehand, it logs `verify_unavailable` and stops read-back checks.
   - **Refusal & failure circuit breakers:** Stops on `maxFailedInARow` (`5`) or `maxRefusedInARow` (`25`). On `ErrDeleteRefused`, checks `StillThere` before removing from `inventory.json` (unless `--no-check`) and reports `AlreadyGone` separately.
   - **USB safety (`internal/adb` and `adb/`):** Single-row delete URIs (`content://mms/part/<id>`) only, canary-verifies the first message before batching, temporarily allows `WRITE_SMS` with guaranteed `defer` restore (including `--uid` escalation/restore even on `ctx` cancellation), and removes temporary LF-only `/data/local/tmp/msgprune` scripts on exit.
6. **Least-Privilege Local Server, Single-Instance Lock & Extension Boundary:**
   - Local Web App binds only to `127.0.0.1`, enforcing `#k=`, constant-time `X-Msgprune-Key`, `Host`/`Origin` validation, 1 MiB request cap, strict CSP, and AES-256-GCM/HMAC-SHA256 extension handover.
   - Single-instance lock (`running.json`, `0600`) is active only when `!*noBrowser && *port == 0` and verifies a matching `instance` via `GET /api/state` (1.5s timeout) before re-opening the browser.
   - `/api/open-folder` enforces symlink-resolved `canonicalPath` checks against msgprune's data dir, extension dir, default backup dir, or a directory containing a regular `index.csv` file.

---

## 5. End-to-End Lifecycle Data Flow

```
  Wireless Mode (Google Messages)
  -------------------------------
  Connect (Extension AES-GCM | Temporary CDP Window | cURL/Clipboard Paste)
        |
        v
  Incremental Scan  -->  INBOX + ARCHIVE + SPAM_BLOCKED -> inventory.json (0600)
        |
        v
  Select & Preview  -->  Presets & Filters + CheckBackup (direct / phoneUpload / missingKey)
        |
        v
  Backup (--save-to) ->  Direct or GetFullSizeImage (60s wait / 12s poll)
                         -> 5 GB guard -> .partial -> atomic rename + SHA-256 index.csv
        |
        v
  Paced Delete      -->  DeleteMessage -> byNotices (waitingSince) / byReadBack + StillThere
        |
        v
  Journal           -->  journals/<timestamp>-prune.jsonl (0600)


  USB Mode (Phone Doctor & MMS Cleaner)
  -------------------------------------
  Phone Doctor      -->  adb dumpsys diskstats + content provider checks -> DoctorReport
        |
        v
  Scan MMS          -->  content://mms + content://mms/part + parallel LF size probe
                         -> usb-scan.json + usb-sizes.json (0600)
        |
        v
  Backup & Prune    -->  5 GB guard -> SHA-256 .partial backup + index.csv
                         -> temp WRITE_SMS (defer restore) -> canary -> content://mms/part/<id>
        |
        v
  Journal           -->  journals/<timestamp>-usb-prune.jsonl (0600)
```
