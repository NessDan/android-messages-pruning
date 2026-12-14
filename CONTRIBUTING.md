# Contributing to msgprune

Contributions, bug reports from real phones, and pull requests are welcome. All automated tests run **100% offline** with no live Google account or physical Android device required.

## Prerequisites

- **Go 1.27+** (see `go.mod`) for `msgprune`
- **Node.js 22+** (uses built-in `node:test`, zero external `npm` dependencies) for browser extension tests
- **Google Chrome or Chromium** for headless browser E2E tests (set `CHROME=/path/to/chrome` if installed at a non-standard location)
- **Python 3.9+** (standard library only, zero `pip` packages) for the companion `adb/` (`msgprune-adb`) package and test suite
- **`adb` (`android-platform-tools`)** only when testing against a physical Android phone

## Local Verification Suite (Offline)

Run these checks before opening a pull request:

```bash
# 1. Go formatting & static analysis
test -z "$(gofmt -l .)"
go vet ./...

# 2. Go unit + integration suite (race detector on Linux/macOS; omit -race on Windows)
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

# 7. Companion msgprune-adb syntax + fake-phone tests
(cd adb && python3 -m py_compile src/msgprune/*.py tests/*.py tests/fakephone/*.py screenshots/*.py && python3 -m unittest discover -s tests -v)

# 8. Clean CLI --demo smoke check in a throwaway directory
go run ./cmd/msgprune --demo --data-dir "$(mktemp -d)" scan
```

## Architecture & Safety Rules for PRs

1. **Preserve the `gm.Backend` / `gm.Source` boundary.** `cmd/msgprune`, `internal/scan`, and `internal/prune` must depend only on `gm.Backend` and `gm.Source` interfaces; do not import `mautrix-gmessages/pkg/libgm` outside `internal/gm`.
2. **Never weaken deletion safety invariants:**
   - Messages with text, subjects, locations, drafts, scheduled/sending/failed/canceled/deleted statuses, or undownloaded media (`!isOnPhoneStatus(...) || Type == 3`) must never be marked deletable.
   - `prune` must default to dry-run preview; actual deletion requires `--apply` and explicit `"delete"` confirmation (or explicit `--yes` in CLI / confirmed dialog in Web UI).
   - Keep notice pacing (`noticeWait = 1s`, `maxBehind = 25`, `resumeBelow = 5`, `lostAfter = 10m > silenceStop = 5m`), read-back verification (`verifyEvery = 25`, `maxUnseen = 5`), consecutive failure/refusal circuit breakers (`maxFailedInARow = 5`, `maxRefusedInARow = 25`), and `StillThere` verification on `ErrDeleteRefused`.
   - Keep `--save-to` safeguards intact: `CheckBackup` upfront key precheck, 5 GB free disk guard, `.partial` atomic writes, 0-byte rejection, SHA-256 `index.csv`, and `saveFailed` circuit breaker.
3. **Never commit secrets or phone data:** Do not commit Google cookies, `session.json`, `install.json`, `inventory.json`, `backups/`, `data/`, or built binaries (`./msgprune`, `dist/`, `build/`).
4. **Respect dual licensing:**
   - The root Go project (`msgprune`) is **AGPL-3.0** (`LICENSE`, matching `libgm`).
   - The companion `adb/` (`msgprune-adb`) tool is **MIT** (`adb/LICENSE`). Keep `adb/` pure Python standard library with zero external runtime dependencies.

## Reporting Bugs

For issues on a real phone, include your phone model, Android version, Google Messages version, and what a small `--limit 5` run did. Run `msgprune inspect` to generate anonymized attachment metadata (types, dimensions, sizes — no names, phone numbers, or message text). **Never** attach `session.json`, `session.json.ended`, `install.json`, or raw `Copy as cURL` text to an issue.
