# AGENTS.md

Long-term project guide for `android-messages-pruning` (`msgprune` and companion `msgprune-adb`).

## Overview & Licensing

- **Root Go app (`msgprune`, `cmd/msgprune/`, `internal/`):** AGPL-3.0 (`LICENSE`, required by `mautrix-gmessages/pkg/libgm`). Deletes media-only RCS and MMS messages in Google Messages over Google's Messages for Web relay, and also includes a built-in pure-Go USB/ADB MMS cleaner in the same local Web UI.
- **Companion Python CLI (`adb/`, `msgprune-adb`):** MIT (`adb/LICENSE`). Standalone zero-dependency Python 3.9+ CLI for Android's shared SMS/MMS store over USB (`adb shell`).
- **Keep both boundaries clean:** Do not import `go.mau.fi/mautrix-gmessages/pkg/libgm` outside `internal/gm`. Keep `internal/adb` pure Go stdlib (zero third-party imports) and `adb/` pure Python stdlib (zero pip dependencies).

## Architecture

- `cmd/msgprune/` - Go CLI (`app`, `pair`, `scan`, `prune`, `status`, `unpair`, `inspect`, `version`), loopback HTTP server (`app.go`), embedded zero-build Web UI (`cmd/msgprune/app/`), MV3 browser extension (`cmd/msgprune/extension/`, `extension.go`), native folder picker & allowlisted folder opener (`dialogs.go`, `dialogs_windows.go`, `dialogs_other.go`), single-instance browser re-open (`singleinstance.go`), USB API routes (`usb_api.go`), and protocol log redactor (`logredact.go`).
- `internal/gm/` - `Backend`, `Source`, and optional `MessageMediaDownloader` / `Inspector` interfaces (`model.go`), `LiveBackend` over `libgm` (`client.go`), and deterministic offline `FakeBackend` + `--demo` dataset (`fake.go`). Scans `INBOX`, `ARCHIVE`, and `SPAM_BLOCKED`.
- `internal/adb/` - Pure-Go USB/ADB engine (`FindADB`, `Doctor`, `Scan`, `LoadScan`/`SaveScan`, `Preview`, `Prune`, injectable `Runner` for offline tests). Persists `<dataDir>/usb-scan.json`, `<dataDir>/usb-sizes.json`, and `<dataDir>/journals/<timestamp>-usb-prune.jsonl` (all `0600`).
- `internal/prune/` - Candidate selection filters, `CheckBackup` (counting direct downloads, on-demand `PhoneUpload`, and `MissingKey`), `backupStore` (5 GB disk guard, `.partial` atomic writes, 0-byte rejection, SHA-256 `index.csv`), notice/read-back deletion pacing (`pace.go`), and JSONL journals.
- `internal/scan/` - Incremental resumable scanner and atomic `inventory.json` (`0600`). Preserves corrupt/unreadable inventory files as `inventory.json.corrupt-<timestamp>` instead of overwriting them.
- `internal/signin/` - Google sign-in cookie extraction (6 required: `SID`, `HSID`, `SSID`, `APISID`, `SAPISID`, `OSID` plus 7 optional: `__Secure-1PSIDTS`, `__Secure-3PSIDTS`, `__Secure-1PSID`, `__Secure-3PSID`, `SIDCC`, `__Secure-1PSIDCC`, `__Secure-3PSIDCC`) with RFC 6265 validation, cURL/clipboard/hidden-paste helpers, and temporary CDP sign-in window (`WithBrowser`).
- `internal/report/`, `internal/ui/` - Scan report formatting, category labels, age/date cutoff parsing, and terminal confirmation helpers.
- `adb/` - Standalone Python `msgprune-adb` package (`src/msgprune/`), `msgprune-adb` POSIX launcher, `msgprune-adb.cmd` Windows launcher, and SQLite/shell fakephone test harness (`tests/fakephone/`).
- `scripts/` & `.github/workflows/` - One-line installers (`install.ps1`, `install.sh` with SHA-256 verification), CI matrix (`tests.yml`), and cross-OS + macOS `.app` bundle release pipeline (`release.yml`).

## Protocol Ground Truth (Never Re-Introduce)

- **QR code pairing is permanently dead and retired by Google - NEVER suggest, document, or re-introduce it.** Google removed QR pairing from Google Messages (`a512f40`). Even though `mautrix-gmessages/pkg/libgm` still carries legacy `StartLogin` QR code routines, scanning those `https://support.google.com/messages/?p=web_computer#?c=...` codes only opens a Google Support page stating QR pairing no longer works. On real Android phones, Google Messages > Device pairing only lists active sessions and instructs users under "How to pair" to sign in to Messages for Web with their Google account (no QR scanner and no "Switch to QR pairing" option exists).
- **Google Account pairing (`PairWithGoogle` + emoji tap) is the only wireless pairing path.** Push the built-in MV3 **browser extension helper** (`cmd/msgprune/extension/`) as the **#1 recommended** connection method in the Web App and docs (1-click connect using the browser's existing Google sign-in + automatic 20-minute cookie refresh during long scans), with the temporary Google sign-in window (`/api/connect/window`) and manual `https://messages.google.com/web/config` cURL paste strictly as folded fallbacks.

## Safety Invariants (Never Weaken)

1. **Strict candidate eligibility:**
   - Wireless (`internal/gm`, `internal/prune`): Only messages with no text, no subject, no location, downloaded media (`Type != 3`), and an on-phone status in `isOnPhoneStatus` (`1, 2, 11, 100, 108, 109`) are deletable. Drafts, scheduled, sending, failed, canceled, deleted/system tombstones, and undownloaded media are always excluded.
   - USB (`internal/adb`, `adb/`): Only inbox/sent MMS (`msg_box` 1 or 2) are touched. `text/plain`, `application/smil`, text categories, and `msgprune_ph_*` placeholder parts are unconditionally excluded.
2. **Dry-run default & explicit confirmation:** `prune` previews by default. Deletion requires `--apply` (or clicking Delete in the Web UI) and typing `delete` (or `prune` in USB/ADB) unless CLI `--yes` is passed.
3. **Resumable incremental scanning:** `scan` writes `inventory.json` (`0600`) atomically and resumes mid-conversation. Corrupt files are preserved as `inventory.json.corrupt-<timestamp>`.
4. **Hardened backup-before-delete & on-demand `GetFullSizeImage`:**
   - `Client.DownloadMessageMedia` downloads directly when `MediaID` and `Key` are cached. Otherwise it resolves `PartID` (`ActionMessageID`, fetching the message if an older inventory lacks it), calls `GetFullSizeImage`, and waits up to 60s for `*libgm.WrappedMessage` (with a 12s fallback `FetchMessages` poll).
   - Both wireless (`--save-to`) and USB backups enforce at least 5 GB free disk space (`minFreeAfterBackup`), write to `.partial` before atomic rename, reject empty files, record SHA-256 digests in `index.csv`, halt after 5 consecutive failures, and never delete an item whose backup failed.
5. **Phone-paced deletion & verification:**
   - Wireless notice mode (`byNotices`): `noticeWait = 1s`, `maxBehind = 25`, `resumeBelow = 5`, `reconcileWait = 3s`, `silenceStop = 5m`, `lostAfter = 10m`. `pacer.silent()` uses `waitingSince` (set when `outstanding` becomes non-empty, updated on `got`, cleared on empty `outstanding` in `got`/`expire`/`forget`) so slow on-demand backups never false-trigger `silenceStop`. When `outstanding > maxBehind` stalls without notices (e.g., Android screen locks and suppresses `MESSAGE_DELETED` push updates while still processing RPCs), `Apply` reconciles unconfirmed items via `StillThere`, retries a still-present item once, and restores persistently undeleted items to `inventory.json` before stopping.
   - Wireless read-back mode (`byReadBack`): verifies before deleting until seen on phone, then every `verifyEvery = 25` items, stopping on the first verified item still present after `stillThereGrace = 1m` (disabling read-back with `verify_unavailable` if the first `maxUnseen = 5` cannot be found beforehand).
   - Circuit breakers: stop on `maxFailedInARow = 5` or `maxRefusedInARow = 25`. On `ErrDeleteRefused`, verify with `StillThere` before removing from `inventory.json`. Propagate `Verified` and `DeletedKinds` across mid-run sign-in refreshes (`run.go`).
   - USB (`internal/adb`, `adb/`): single-row delete URIs (`content://mms/part/<id>`) only, canary-verify the first message before batching, temporary `WRITE_SMS` app-op with guaranteed `defer` restore (including `--uid` escalation/restore even on context cancellation), and clean up remote `/data/local/tmp/msgprune` scripts on exit.
6. **Least-privilege local server, single-instance lock & extension boundary:**
   - Binds to `127.0.0.1:<port>` only, validates `Host` and `Origin`, checks `X-Msgprune-Key` with `subtle.ConstantTimeCompare`, enforces 1 MiB body limit and strict CSP (`default-src 'self'`, `img-src 'self' data:`).
   - Single-instance re-open (`singleinstance.go`) writes `<dataDir>/running.json` (`0600`) **only** when `!*noBrowser && *port == 0` so parallel E2E/CLI runs never collide. Before re-opening, it probes `GET /api/state` (1.5s timeout) and verifies `instance` matches.
   - `/api/open-folder` (`dialogs.go`) resolves symlinks (`canonicalPath`) and allows only existing directories inside `a.c.dir()`, `a.ext.Path`, `a.defaultBackupDir()`, or a directory directly containing a regular `index.csv` file.
   - Extension handover (`extension.go`, `helper.js`): `externally_connectable` limited to `http://127.0.0.1/*` top frame, 32-byte key in `install.json` (`0600`), 2-minute HMAC-SHA256 challenge nonce, explicit per-instance user approval (24h max, revocable), and AES-256-GCM cookie sealing with 10-minute freshness window.

## Verification Commands (All Offline)

```bash
# Go formatting, static analysis, unit & fake-phone tests
test -z "$(gofmt -l .)"
go vet ./...
go test -race -count=1 ./...        # Linux/macOS (or Windows with CGO/gcc); omit -race on Windows without gcc

# Cross-OS compile check
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ./...

# Extension JS syntax & unit tests (Node 22+)
npm --prefix cmd/msgprune/extension test

# Offline headless Chrome Web App + Extension E2E (add --shots docs/images to retake extension shots)
node cmd/msgprune/testdata/extension/e2e.mjs

# Full 4-tier opaque-box E2E suite (CLI, Web App, Extension, ADB)
node e2e/run.mjs --tier all --strict

# Companion adb/ Python checks (macOS/Linux, or inside WSL on Windows for full fakephone suite)
(cd adb && python3 -m py_compile src/msgprune/*.py tests/*.py tests/fakephone/*.py screenshots/*.py && python3 -m unittest discover -s tests -v)

# Installer syntax checks
sh -n scripts/install.sh
```

Windows-specific checks:
- PowerShell installer parse check:
  `pwsh -NoProfile -Command "$e=$null; [void][System.Management.Automation.Language.Parser]::ParseFile((Resolve-Path scripts/install.ps1), [ref]$null, [ref]$e); if ($e) { $e; exit 1 }"`
- ADB fakephone suite on Windows (via WSL):
  `node e2e/run.mjs --suite adb --tier all --strict`
  or `wsl.exe -d Ubuntu-22.04 --cd <repo> -- python3 -m unittest discover -s adb/tests -v`
- Screenshot regeneration (needs Chrome):
  `node cmd/msgprune/testdata/extension/e2e.mjs --shots docs/images`
  `python docs/screenshots/make_app_screenshots.py`

## Cross-Platform Gotchas

- **Go 1.27+ required:** `go.mod` targets `go 1.27.4`. On Windows, if `go` isn't on the inherited `PATH`, the E2E harness also checks `%USERPROFILE%\sdk\go*\go\bin\go.exe`.
- **LF-only scripts for Android & WSL:** Remote scripts written to `/data/local/tmp/msgprune` (in both `internal/adb` and `adb/src/msgprune/adb.py`) must always use `\n` (`newline="\n"` in Python), never CRLF. `adb/.gitattributes` pins `eol=lf` for `msgprune-adb`, `tests/fakephone/adb`, `tests/fakephone/bin/*`, and `*.sh` so Windows `core.autocrlf=true` doesn't break WSL or Android execution.
- **Windows `APPDATA` / `USERPROFILE` env isolation:** Windows environment dictionaries can contain mixed-case keys (`AppData` vs `APPDATA`). When spawning isolated `msgprune` test processes, strip case-insensitive `APPDATA`, `LOCALAPPDATA`, `HOME`, and `USERPROFILE` before setting temp paths.
- **Windows browser & Explorer launching (`dialogs_windows.go`):** Opening the Web UI uses `ShellExecuteW` directly so `#k=<key>` URL fragments are preserved without spawning `cmd.exe` or getting stripped by `rundll32`. Opening/selecting folders passes an explicit quoted `SysProcAttr.CmdLine` to `explorer.exe` so paths with spaces or commas work reliably.
- **Windows ConPTY in E2E tests:** `e2e/lib/harness.mjs` uses a Python `ctypes` `CreatePseudoConsole` helper on `win32` so Go `term.IsTerminal(os.Stdin)` sees a real TTY during CLI confirmation tests.
- **macOS Gatekeeper quarantine:** `scripts/install.sh` installs `msgprune.app` into `~/Applications/msgprune.app` and runs `xattr -dr com.apple.quarantine` automatically. Manual downloads from Releases need Open Anyway or `xattr -dr com.apple.quarantine`.
