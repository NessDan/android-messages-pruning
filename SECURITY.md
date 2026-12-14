# Security Policy

## Supported Versions & Scope

Security updates target the `main` branch and the latest `v*` GitHub release across:
- `msgprune` (Go CLI, local Web App, and built-in `internal/adb` USB engine in `cmd/msgprune/` and `internal/`)
- The Chrome MV3 sign-in helper extension (`cmd/msgprune/extension/`)
- `msgprune-adb` (companion Python USB/ADB tool in `adb/`)
- Official 1-line release installers (`scripts/install.ps1` and `scripts/install.sh`)

> **Protocol disclaimer:** In wireless mode, `msgprune` communicates with Google Messages using the unofficial Messages for Web protocol via `mautrix-gmessages/pkg/libgm`. It has no server of its own and sends traffic only between your computer, Google's Messages relay, and your phone. USB mode (`internal/adb` and `adb/`) runs completely offline over a USB cable.

## Local Web App Security Model (`cmd/msgprune/app.go`, `cmd/msgprune/app/app.js`)

- **Loopback-only binding:** The local server listens exclusively on `127.0.0.1:<port>`. If opened via `localhost:<port>`, `app.js` redirects client-side to `http://127.0.0.1:<port>` while preserving the `#k=` URL fragment for browser extension compatibility.
- **Per-run bearer secret & instance binding:** Each launch generates a random 24-byte hex key passed via URL fragment (`#k=<key>`) so it is never sent in HTTP `Referer` headers or server logs. `app.js` moves `#k=` into `sessionStorage` and removes it from the address bar with `history.replaceState`. A separate 16-byte random `instance` ID detects server restarts or another process listening on the same port.
- **HTTP `guard` middleware (`cmd/msgprune/app.go`):**
  - Rejects requests whose `Host` header does not match `127.0.0.1:<port>` or `localhost:<port>` (DNS-rebinding defense).
  - Requires `X-Msgprune-Key` verified with `crypto/subtle.ConstantTimeCompare` on all `/api/*` routes.
  - Rejects `/api/*` requests with a mismatched `Origin` header.
  - Caps `/api/*` request bodies at 1 MiB (`http.MaxBytesReader`).
  - Sets `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`, and a strict Content Security Policy (`default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'`). Inline QR codes render via `data:image/svg+xml` `<img id="qr-img">` with zero inline scripts or styles.

## Single-Instance Lock (`cmd/msgprune/singleinstance.go`)

- When `msgprune` runs interactively on a dynamic port (`!*noBrowser && *port == 0`), it writes `<dataDir>/running.json` atomically (`0600` temp file + rename) containing `port`, `key`, `instance`, and `pid`.
- On a second interactive launch, `tryReuseRunningInstance` reads `running.json`, probes `GET http://127.0.0.1:<port>/api/state` with `X-Msgprune-Key: <key>` (1.5s timeout), verifies HTTP 200 and an exact `instance` match, and opens `http://127.0.0.1:<port>/#k=<key>` in the browser instead of starting a second server.
- On clean shutdown, `removeRunningInstance` deletes `running.json` only if its `instance` still matches the exiting server.
- **Trust boundary:** Because `running.json` stores the active run's bearer `key` on disk (`0600`), it carries the same local OS user-account trust boundary as `session.json` and `install.json`. Any process already running as your OS user account can read files in your user config folder. Running with `--no-browser` or an explicit `--port` skips writing `running.json`.

## Folder Picker & `/api/open-folder` Restrictions (`cmd/msgprune/dialogs*.go`)

- **`POST /api/pick-folder`:** Launches the OS-native folder chooser (Windows PowerShell STA `FolderBrowserDialog`, macOS `osascript`, Linux `zenity` or `kdialog`) and returns only the selected path string (or `{"cancelled": true}`). When `MSGPRUNE_FAKE_PICK_FOLDER` is set for offline tests, that path is returned without invoking a GUI dialog.
- **`POST /api/open-folder`:** Requires the authenticated `X-Msgprune-Key` + `Host`/`Origin` guard, normalizes the requested path (`normalizeSaveTo`), creates `defaultBackupDir` (`~/Pictures/msgprune-backups` or `<dataDir>/backups`) only when the requested path matches `defaultBackupDir`, verifies the target exists and is a directory, resolves symlinks via `canonicalPath`, and refuses (`403 Forbidden`) any path unless it equals or is inside one of four locations:
  1. msgprune's data directory (`a.c.dir()`),
  2. msgprune's extension directory (`a.ext.Path`),
  3. msgprune's default backup directory (`a.defaultBackupDir()`), or
  4. an existing directory that directly contains a regular `index.csv` file (msgprune's backup manifest).
- **Honest scope of the check:** The `index.csv` rule is a lightweight filename check (not a cryptographic signature) meant to let users open custom backup folders they chose earlier while blocking arbitrary filesystem browsing. Protection against untrusted web pages comes from the `X-Msgprune-Key` and `Host`/`Origin` guard on `/api/*`.
- **Safe OS launch:** On Windows, opening the browser uses `ShellExecuteW` directly (avoiding `cmd.exe` shell interpretation and preserving `#k=`), and opening or selecting folders in `explorer.exe` strips `"` and passes an explicit quoted `SysProcAttr.CmdLine` so spaces and commas in paths cannot split arguments.

## Browser Extension Trust Boundary (`cmd/msgprune/extension/`, `cmd/msgprune/extension.go`)

- **`externally_connectable` & origin checks:** `manifest.json` restricts `externally_connectable` to `http://127.0.0.1/*`, and `helper.js` enforces top-frame `sender.frameId === 0` with `^http:\/\/127\.0\.0\.1(:\d{1,5})?$`.
- **Keyed instance proof (`install.json`):** `msgprune` generates a 32-byte key in `<data-dir>/extension/install.json` (`0600`). Before showing any prompt, `helper.js` challenges the page with a single-use random nonce (2-minute TTL) that `msgprune` must answer via HMAC-SHA256 (`"msgprune helper proof v1\n<origin>\n<instance>\n<nonce>"`).
- **Explicit, revocable approval:** Cookie sharing requires clicking **Allow** in a focused extension approval window (`approve.html`), scoped to that `instance` for up to 24 hours (`ALLOW_FOR`) and revocable immediately via the extension popup (**Stop sharing**), **Quit msgprune** (`forget`), or browser exit.
- **Authenticated cookie sealing:** Cookies are encrypted with AES-256-GCM using `HMAC-SHA256(installKey, "msgprune helper seal v1")`, a random 12-byte IV, AAD `"msgprune helper seal v1\n<origin>\n<instance>"`, and a 10-minute freshness window (`msgprune` rejects stale or replayed payloads). Neither the Web UI page nor another local process on the same port can decrypt the cookies.
- **Scoped cookie access:** `manifest.json` requests `host_permissions` for `*://google.com/*`, `*://*.google.com/*`, and `https://messages.google.com/*` solely to read the 6 required and 7 optional Messages for Web auth cookies (`SID`, `HSID`, `SSID`, `APISID`, `SAPISID`, `OSID`, `__Secure-1PSIDTS`, `__Secure-3PSIDTS`, `__Secure-1PSID`, `__Secure-3PSID`, `SIDCC`, `__Secure-1PSIDCC`, `__Secure-3PSIDCC`). The extension injects no content scripts and makes no network requests of its own.

## Credential, Clipboard, Installer & File Hygiene

- **Restrictive permissions & atomic writes:** Data directories are created with mode `0700`. `session.json`, `session.json.ended`, `install.json`, `running.json`, `inventory.json`, `last-scan.txt`, `usb-scan.json`, `usb-sizes.json`, `msgprune.log`, and `journals/*.jsonl` are written with mode `0600` (with atomic temp-file + rename for `session.json`, `inventory.json`, `running.json`, and `usb-scan.json`, plus automatic `inventory.json.corrupt-<timestamp>` preservation on parse failure). Note that on Windows, POSIX permission bits do not enforce ACL isolation on their own - files rely on standard Windows user profile directory ACLs under `%AppData%`.
- **Strict cookie extraction (`internal/signin/signin.go`):** Only the 6 required and 7 optional auth cookies listed above are extracted, and values are validated against RFC 6265 characters (`cookieValueOK`) to prevent header smuggling.
- **Clipboard & temporary profile cleanup:** `msgprune pair` clears the clipboard after reading a pasted cURL sign-in (`ClearClipboard`). `--paste` hides terminal echo (`ReadHiddenPaste`). The 1-click sign-in window (`--window` / `/api/connect/window` / `/api/signin/window`) opens a temporary `--app=` Chromium profile deleted on exit and sweeps stale `msgprune-signin-*` profiles older than 10 minutes.
- **Log redaction (`cmd/msgprune/logredact.go`):** `msgprune.log` passes through `redactWriter`, which replaces raw `"data"` and `"evt"` JSON fields (which can carry phone numbers, carrier info, or protocol payloads) with `"(removed)"`. Conversation names and error strings can still appear in `msgprune.log` and `journals/*.jsonl`, so review them before sharing.
- **Release installer integrity (`scripts/install.ps1`, `scripts/install.sh`):** Both 1-line installers download `SHA256SUMS.txt` from the GitHub release and verify the archive's SHA-256 hash before extracting or running anything.

## Destructive-Deletion Safeguards

Both wireless and USB modes enforce defense-in-depth against unintended data loss:
1. Text messages, subjects, locations, drafts, scheduled/sending/failed/deleted messages, and undownloaded media are excluded from wireless deletion candidates. USB mode (`internal/adb` and `adb/`) touches only inbox/sent (`msg_box` 1 or 2) non-text, non-SMIL, non-placeholder MMS parts.
2. Dry-run preview is the default. Deletion requires explicit `--apply` (or Web UI Delete action) and typed confirmation (`delete` / `prune`).
3. Backups (`--save-to` / Web UI backup folder / USB default backup) request older wireless attachments on demand via `GetFullSizeImage`, enforce at least 5 GB free disk space, write to `.partial` before atomic rename, reject empty files, record SHA-256 checksums in `index.csv`, halt after consecutive failures, and never delete any item whose backup failed.
4. Wireless mode paces deletions against phone `MESSAGE_DELETED` notices (using `waitingSince` so slow backups don't false-trigger `silenceStop`) or read-back verification (`StillThere` check on `ErrDeleteRefused`). USB mode uses single-row `content://mms/part/<id>` delete URIs only, canary-tests the first message, temporarily grants `WRITE_SMS` with guaranteed `defer` restoration (including `--uid` fallback on context cancellation), and removes temporary LF-only `/data/local/tmp/msgprune` scripts on exit.

## Reporting a Vulnerability

Please report security vulnerabilities **privately** via GitHub Security Advisories (**Security > Advisories > Report a vulnerability**) on `NessDan/android-messages-pruning`. Do not open public GitHub issues for security bugs.

When reporting:
- Describe the component, reproduction steps, and impact.
- Use `msgprune inspect` if anonymized attachment metadata is relevant.
- **Never** include `session.json`, `session.json.ended`, `install.json`, `running.json`, raw `Copy as cURL` text, browser cookies, or unredacted personal `inventory.json` / `usb-scan.json` / `journals/` / `msgprune.log` files.
