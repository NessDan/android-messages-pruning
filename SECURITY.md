# Security Policy

## Supported Versions & Scope

Security updates target the `main` branch and the latest `v*` GitHub release across:
- `msgprune` (Go CLI & local Web App in `cmd/msgprune/` and `internal/`)
- The Chrome MV3 sign-in helper extension (`cmd/msgprune/extension/`)
- `msgprune-adb` (companion USB/ADB tool in `adb/`)

> **Protocol disclaimer:** `msgprune` communicates with Google Messages using the unofficial Messages for Web protocol via `mautrix-gmessages/pkg/libgm`. It has no server of its own and sends traffic only between your computer, Google's Messages relay, and your phone.

## Local Web App Security Model (`cmd/msgprune/app.go`, `cmd/msgprune/app/app.js`)

- **Loopback-only binding:** The local server listens exclusively on `127.0.0.1:<port>` (`app.go`). If opened via `localhost:<port>`, `app.js` redirects client-side to `http://127.0.0.1:<port>` while preserving the `#k=` URL fragment for browser extension compatibility.
- **Per-run bearer secret & instance binding:** Each launch generates a random 24-byte hex key passed via URL fragment (`#k=<key>`) so it is never sent in HTTP `Referer` headers or server logs. `app.js` moves `#k=` into `sessionStorage` and immediately scrubs it from the address bar with `history.replaceState`. A separate 16-byte random `instance` ID detects server restarts or another process listening on the same port.
- **HTTP `guard` middleware (`app.go`):**
  - Rejects requests whose `Host` header does not match `127.0.0.1:<port>` or `localhost:<port>` (DNS-rebinding defense).
  - Requires `X-Msgprune-Key` verified with `crypto/subtle.ConstantTimeCompare` on all `/api/*` routes.
  - Rejects `/api/*` requests with a mismatched `Origin` header.
  - Caps `/api/*` request bodies at 1 MiB (`http.MaxBytesReader`).
  - Sets `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`, and a strict Content Security Policy (`default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'`).

## Browser Extension Trust Boundary (`cmd/msgprune/extension/`, `cmd/msgprune/extension.go`)

- **`externally_connectable` & origin checks:** `manifest.json` restricts `externally_connectable` to `http://127.0.0.1/*`, and `helper.js` enforces top-frame `sender.frameId === 0` with `^http:\/\/127\.0\.0\.1(:\d{1,5})?$`.
- **Keyed instance proof (`install.json`):** `msgprune` generates a 32-byte key in `<data-dir>/extension/install.json` (`0600`). Before showing any UI, `helper.js` challenges the page with a single-use random nonce (2-minute TTL) that `msgprune` must answer via HMAC-SHA256 (`"msgprune helper proof v1\n<origin>\n<instance>\n<nonce>"`).
- **Explicit, revocable approval:** Cookie sharing requires user confirmation in a focused extension approval window (`approve.html`), scoped to that `instance` for up to 24 hours (`ALLOW_FOR`) and revocable immediately via the extension popup (**Stop sharing**), **Quit msgprune** (`forget`), or browser exit.
- **Authenticated cookie sealing:** Cookies are encrypted with AES-256-GCM using `HMAC-SHA256(installKey, "msgprune helper seal v1")`, a random 12-byte IV, AAD `"msgprune helper seal v1\n<origin>\n<instance>"`, and a 10-minute freshness window (`msgprune` rejects stale or replayed payloads). Neither the Web UI page nor another local process on the same port can decrypt the cookies.

## Credential, Clipboard & File Hygiene

- **Restrictive permissions & atomic writes:** Data directories are created with mode `0700`; `session.json`, `session.json.ended`, `install.json`, `inventory.json`, `last-scan.txt`, `msgprune.log`, and `journals/*.jsonl` are written with mode `0600` (with atomic temp-file + rename for `session.json` and `inventory.json`, and automatic `inventory.json.corrupt-<timestamp>` preservation on parse failure).
- **Strict cookie extraction (`internal/signin/signin.go`):** Only the 6 required and 1 optional Messages-for-Web auth cookies (`SID`, `HSID`, `SSID`, `APISID`, `SAPISID`, `OSID`, `__Secure-1PSIDTS`) are extracted, and values are validated against RFC 6265 characters (`cookieValueOK`) to prevent header smuggling.
- **Clipboard & temporary profile cleanup:** `msgprune pair` clears the clipboard after reading a pasted cURL sign-in (`ClearClipboard`); `--paste` hides terminal echo (`ReadHiddenPaste`); `--window` launches a temporary Chrome profile deleted on exit and sweeps stale `msgprune-signin-*` profiles older than 10 minutes.
- **Log redaction (`cmd/msgprune/logredact.go`):** `msgprune.log` passes through `redactWriter`, which replaces raw `"data"` and `"evt"` JSON fields (which can carry phone numbers, carrier info, or protocol payloads) with `"(removed)"`. Conversation names and error strings can still appear in `msgprune.log` and `journals/*.jsonl`, so inspect them before sharing.

## Destructive-Deletion Safeguards

Both tools enforce defense-in-depth against unintended data loss:
1. Text messages, subjects, locations, drafts, scheduled/sending/failed/deleted messages, and undownloaded media are excluded from deletion candidates.
2. Dry-run preview is the default; deletion requires explicit `--apply` and typed confirmation.
3. Optional backups (`--save-to` / `msgprune-adb` default backup) check free disk space (5 GB guard), write atomically, verify non-empty/integrity, write SHA-256 `index.csv` manifests, and halt on backup failures before deleting.
4. `msgprune` paces deletions against phone `MESSAGE_DELETED` notices / read-back verification (`StillThere` check before clearing refused items); `msgprune-adb` uses single-row URIs (`content://mms/part/<id>`), tests the first message as a canary, and temporarily scopes `WRITE_SMS` app-op with guaranteed restoration on exit or `Ctrl-C`.

## Reporting a Vulnerability

Please report security vulnerabilities **privately** via GitHub Security Advisories (**Security › Advisories › Report a vulnerability**) on `NessDan/android-messages-pruning`. Do not open public GitHub issues for security bugs.

When reporting:
- Describe the component, reproduction steps, and impact.
- Use `msgprune inspect` if attachment metadata is relevant.
- **Never** include `session.json`, `session.json.ended`, `install.json`, raw `Copy as cURL` text, browser cookies, or unredacted personal `inventory.json` / `journals/` / `msgprune.log` files.
