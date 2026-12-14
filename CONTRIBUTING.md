# Contributing to msgprune

Contributions, real-phone test reports, and pull requests are welcome. All automated tests run **100% offline** with no live Google account or physical Android phone required.

## Prerequisites

- **Go 1.27+** (see `go.mod`) for `msgprune` (including built-in `internal/adb`)
- **Node.js 22+** (uses built-in `node:test`, zero external `npm` packages) for extension and E2E suites
- **Google Chrome or Chromium** for headless browser E2E tests and screenshot regeneration (set `CHROME=/path/to/chrome` if installed in a non-standard location)
- **Python 3.9+** (standard library only, zero `pip` packages) for the companion `adb/` (`msgprune-adb`) package and screenshot scripts
- **WSL (Windows only)** if you want to run the full POSIX `adb/` fakephone suite locally on Windows (`e2e/run.mjs --suite adb` invokes WSL automatically on `win32`)
- **`adb` (`android-platform-tools`)** only when testing against a physical Android phone

## Local Verification Suite (Offline)

Run the targeted tests for what you changed while iterating, and run the relevant checks below before opening a pull request:

```bash
# 1. Go formatting & static analysis
test -z "$(gofmt -l .)"
go vet ./...

# 2. Go unit + integration suite (includes ./internal/adb/... and fake-phone tests)
# Use -race on Linux/macOS (or Windows with gcc/CGO). Omit -race on Windows without a C compiler.
go test -race -count=1 ./...

# 3. Cross-OS compile check
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ./...

# 4. Chrome MV3 extension syntax & unit tests
npm --prefix cmd/msgprune/extension test

# 5. Offline headless Chrome Web App + Extension E2E
node cmd/msgprune/testdata/extension/e2e.mjs

# 6. Full 4-tier opaque-box E2E suite (CLI, Web App, Extension, ADB)
node e2e/run.mjs --tier all --strict

# 7. Companion adb/ Python syntax + fake-phone tests (Linux/macOS, or inside WSL on Windows)
(cd adb && python3 -m py_compile src/msgprune/*.py tests/*.py tests/fakephone/*.py screenshots/*.py && python3 -m unittest discover -s tests -v)

# 8. Installer script syntax checks
sh -n scripts/install.sh

# 9. Clean CLI --demo smoke check in a throwaway directory
go run ./cmd/msgprune --demo --data-dir "$(mktemp -d)" scan
```

On Windows PowerShell:

```powershell
# PowerShell installer syntax check
$errors = $null
[void][System.Management.Automation.Language.Parser]::ParseFile((Resolve-Path scripts/install.ps1), [ref]$null, [ref]$errors)
if ($errors -and $errors.Count -gt 0) { $errors | ForEach-Object { Write-Error $_.Message }; exit 1 }

# Windows ADB unit tests (plus full fakephone suite via WSL)
python -m unittest adb.tests.test_msgprune.ParserTests adb.tests.test_msgprune.UtilTests adb.tests.test_msgprune.AdbCrossPlatformTests
node e2e/run.mjs --suite adb --tier all --strict
```

To regenerate Web UI and extension screenshots (requires Chrome):

```bash
node cmd/msgprune/testdata/extension/e2e.mjs --shots docs/images
python3 docs/screenshots/make_app_screenshots.py
```

## Architecture & Safety Rules for PRs

1. **Preserve package boundaries:**
   - `cmd/msgprune`, `internal/scan`, and `internal/prune` must depend only on `gm.Backend`, `gm.Source`, and optional interfaces in `internal/gm/model.go`. Do not import `mautrix-gmessages/pkg/libgm` outside `internal/gm`.
   - Keep `internal/adb` pure Go standard library (zero external dependencies) and keep `adb/` pure Python 3.9+ standard library.
2. **Never weaken deletion safety invariants:**
   - Wireless messages with text, subjects, locations, drafts, scheduled/sending/failed/canceled/deleted statuses, or undownloaded media (`!isOnPhoneStatus(...) || Type == 3`) must never be marked deletable.
   - USB/ADB mode must only touch inbox/sent (`msg_box` 1 or 2) non-text, non-SMIL, non-placeholder MMS parts via single-row `content://mms/part/<id>` URIs, canary-test the first message, and restore `WRITE_SMS` on exit or cancellation.
   - `prune` must default to dry-run preview, requiring `--apply` and explicit `"delete"` (or `"prune"`) confirmation unless CLI `--yes` is passed.
   - Keep notice pacing (`noticeWait = 1s`, `maxBehind = 25`, `resumeBelow = 5`, `lostAfter = 10m > silenceStop = 5m`, `waitingSince` tracking so slow backups never false-trigger `silenceStop`), read-back verification (`verifyEvery = 25`, `maxUnseen = 5`, `stillThereGrace = 1m`), consecutive failure/refusal circuit breakers (`maxFailedInARow = 5`, `maxRefusedInARow = 25`), and `StillThere` checks on `ErrDeleteRefused`.
   - Keep backup safeguards intact: `CheckBackup` upfront precheck (`Downloadable` / `PhoneUpload` / `MissingKey`), on-demand `GetFullSizeImage` retrieval, 5 GB free disk guard, `.partial` atomic writes, 0-byte rejection, SHA-256 `index.csv`, and the 5-failure circuit breaker.
3. **Preserve local server & cross-platform guards:**
   - Keep `/api/open-folder` restricted by `canonicalPath` allowlisting (`a.c.dir()`, `a.ext.Path`, `a.defaultBackupDir()`, or regular `index.csv`).
   - Keep single-instance `running.json` (`0600`) gated on `!*noBrowser && *port == 0` so parallel tests and CLI runs never collide.
   - Always write LF-only (`\n`) scripts for Android `/data/local/tmp/msgprune` and preserve `adb/.gitattributes` LF rules for POSIX scripts.
4. **Never commit secrets or personal data:** Do not commit Google cookies, `session.json`, `install.json`, `running.json`, `inventory.json`, `usb-scan.json`, `backups/`, `data/`, or built binaries (`./msgprune`, `msgprune.exe`, `dist/`, `build/`).
5. **Respect dual licensing:**
   - The root Go project (`msgprune`) is **AGPL-3.0** (`LICENSE`, matching `libgm`).
   - The companion `adb/` (`msgprune-adb`) tool is **MIT** (`adb/LICENSE`).

## Reporting Bugs

For issues on a real phone, include your phone model, Android version, Google Messages version, and what a small `--limit 5` run did. Run `msgprune inspect` for anonymized attachment metadata (types, dimensions, sizes - no names, phone numbers, or message text). **Never** attach `session.json`, `session.json.ended`, `install.json`, `running.json`, or raw `Copy as cURL` text to an issue.
