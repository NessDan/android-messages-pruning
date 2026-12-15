# msgprune

**Free up space in Google Messages - delete old photos and videos, keep every text.**

[![Tests](https://github.com/NessDan/android-messages-pruning/actions/workflows/tests.yml/badge.svg)](https://github.com/NessDan/android-messages-pruning/actions/workflows/tests.yml)
[![Latest release](https://img.shields.io/github/v/release/NessDan/android-messages-pruning?label=download)](https://github.com/NessDan/android-messages-pruning/releases/latest)
![Windows | macOS | Linux](https://img.shields.io/badge/runs%20on-Windows%20%7C%20macOS%20%7C%20Linux-lightgrey)
![No root needed](https://img.shields.io/badge/root-not%20needed-brightgreen)
[![AGPL-3.0](https://img.shields.io/badge/license-AGPL--3.0-blue)](LICENSE)

Years of photos and videos can quietly grow Google Messages past 100 GB. Android has no "delete old media but keep my texts" button, and no other phone app is allowed to touch Google Messages' storage. **msgprune** is that button. It runs on your computer, opens in your browser, connects to your phone the same way [Messages for Web](https://messages.google.com) does, shows what's taking up space, backs up copies if you want, and deletes only the attachments you pick. It never deletes a message with text in it.

<p align="center">
  <img src="docs/images/app-scan.png" width="760" alt="msgprune in a browser: step 1 connect your phone, step 2 scan your messages, step 3 what's on your phone broken down by kind, year and conversation">
</p>

## Install (1 minute)

Pick your computer below. Both installers check the download's SHA-256 checksum and open msgprune when done.

**Windows** - open PowerShell and run:

```powershell
irm https://github.com/NessDan/android-messages-pruning/releases/latest/download/install.ps1 | iex
```

This installs `msgprune.exe` to `%LOCALAPPDATA%\Programs\msgprune`, adds Start Menu and Desktop shortcuts, adds `msgprune` to your PATH, and opens it in your browser. Or download `msgprune.exe` directly from the [Releases page](https://github.com/NessDan/android-messages-pruning/releases/latest) and double-click it.

**Mac & Linux** - open Terminal and run:

```bash
curl -fsSL https://github.com/NessDan/android-messages-pruning/releases/latest/download/install.sh | sh
```

On a Mac, this installs `msgprune.app` into `~/Applications`, clears macOS's download warning automatically, links `msgprune` into `~/.local/bin`, and opens it. On Linux, it installs `~/.local/bin/msgprune` plus an app launcher and opens it. You can also grab `msgprune.app` (Mac) or the binary directly from the [Releases page](https://github.com/NessDan/android-messages-pruning/releases/latest). (If you download the Mac app by hand instead of using the command above, right-click and open it or run `xattr -dr com.apple.quarantine msgprune.app`.)

**Want to try it without a phone?** Run `msgprune --demo` to open the app on a made-up demo phone. All the screenshots on this page come from that demo phone.

> [!IMPORTANT]
> **Unofficial and early.** Google doesn't publish the Messages for Web protocol or support third-party clients, so a Google Messages update could break msgprune until [libgm](https://github.com/mautrix/gmessages) catches up. Start small (use the **Try 5 oldest videos** preset first) and check the result on your phone. Use at your own risk.

## What's built in

- **Easy Google Account connection** right inside the browser UI:
  1. **Recommended - built-in browser extension (Chrome, Edge, Brave):** 1-minute one-time setup, uses the Google sign-in your browser already has, connects in one click, and keeps msgprune signed in automatically during multi-hour scans and cleanups
  2. **Separate Google sign-in window:** opens a temporary browser window to sign in once and tap the matching emoji on your phone (no extension setup needed)
  3. **Manual fallback (Firefox, Safari, or any browser):** copy the `config?pli=1` request by hand and paste or click **Paste from clipboard & connect**
- **Smart cleanup presets:** one click to pick **Try 5 oldest videos**, **Videos older than 1 year**, **Photos & videos older than 2 years**, or **6+ months old (backup first)**, plus full filters for kind, age/custom date, pinned chats, group chats, sent/received, RCS/MMS, and searchable Skip/Only conversations.
- **Native folder picker & on-demand backup before delete:** pick any backup folder with your OS folder chooser (or use the default `~/Pictures/msgprune-backups` folder and open it right from the page). msgprune saves a verified copy of each attachment before deleting it - even older photos and videos are requested straight from your phone (`GetFullSizeImage`) before deletion. If a copy fails, that message stays untouched.
- **Built-in USB Cable Mode (Phone Doctor & MMS Cleaner):** switch to the **USB / Other Apps** tab at the top of the page. No Python needed. Great for Samsung Messages, non-Google SMS apps, checking where your storage actually lives, and stripping attachments out of old MMS messages that have both a photo and a text caption.
- **Safe by default:** previews everything first, asks you to type `delete`, paces deletions against your phone's confirmations, and logs every run to a journal. Double-clicking msgprune while it's already running just re-opens your browser tab instead of starting a second copy.

## How to use it

When msgprune opens in your browser (`http://127.0.0.1:<port>` - only reachable from your own computer), follow the four cards down the page:

### 1. Connect your phone

Google Messages pairs through your Google account (you sign in, then tap a matching emoji on your phone). Pick the option that fits your browser:

- **Recommended - msgprune browser extension (Chrome, Edge, Brave):** Step 1 walks you through loading the built-in [msgprune sign-in helper](#the-browser-extension-recommended) once (about a minute). After that, connecting is **one click** using the Google account you are already signed into, and the extension keeps msgprune signed in automatically throughout multi-hour scans and cleanups.
- **Alternative - separate Google sign-in window:** click **Open Google sign-in window**, sign in to the same Google account your phone's Messages uses, and tap the matching emoji on your phone. msgprune closes the temporary window and deletes its temp profile right away.
- **Fallback (Firefox, Safari, or manual):** expand **Or copy the sign-in by hand** to copy the `config?pli=1` request from DevTools and connect from your clipboard.

<p align="center">
  <img src="docs/images/app-connect.png" width="760" alt="msgprune Step 1 Connect your phone showing one-click connection options">
</p>

### 2. Scan your messages

Click **Scan**. msgprune reads your inbox, archive, and spam folders to count photos, videos, audio clips, and files. It never stores what your messages say.

A first scan of a big phone takes a while because every page of 100 messages goes to your phone. Stopping is safe - the next scan picks up right where it left off, and later scans only read new messages.

**Tip:** keep your phone awake, plugged in, on Wi-Fi, with Google Messages open. An idle phone answers much more slowly.

### 3. See what's on your phone

Step 3 breaks down every attachment by kind, by year, and by conversation (with a **Show all** toggle and one-click **Skip** / **Only** pills on every row).

Google Messages doesn't send file sizes for most older attachments or videos, so msgprune counts messages instead of guessing. Check **Settings > Apps > Messages > Storage** on your phone before and after a cleanup to see the exact GB freed (on one real phone, 15 videos freed about 1 GB).

### 4. Clean up (with optional backup)

Click one of the **Quick presets** or dial in your own filters, optionally pick a backup folder under **Save copies first**, check the live preview, then press **Delete** and type `delete`.

<p align="center">
  <img src="docs/images/app-cleanup.png" width="760" alt="msgprune Step 4 Clean up showing quick presets, filters, backup folder picker, live preview and completed deletion summary">
</p>

**On-demand backup before delete:** when you set a backup folder, msgprune checks which attachments are ready to download directly and which older ones it will ask your phone to upload on demand (`GetFullSizeImage`). Every saved file is written atomically, checked for non-zero size, and logged with a SHA-256 checksum in `index.csv`. msgprune also checks for at least 5 GB of free disk space before saving, and never deletes a message whose backup failed.

## Built-in USB Cable Mode (Samsung Messages & other apps)

At the top of the page, click **USB / Other Apps** to switch to built-in USB mode. Plug your phone in with a data cable and turn on **USB debugging** on your phone (Settings > About phone > tap Build number 7 times, then Settings > System > Developer options > USB debugging). You also need Android's `adb` tool installed (`winget install Google.PlatformTools` on Windows, `brew install --cask android-platform-tools` on Mac, `sudo apt install adb` on Debian/Ubuntu).

Inside the **USB / Other Apps** tab you get three steps - all built into the single `msgprune` app with no Python required:

1. **Phone Doctor (USB):** checks `adb`, compares Google Messages' private storage against Android's shared SMS/MMS database, and tells you which mode will actually free space on your phone.
2. **Scan MMS over USB:** reads Android's shared MMS database and measures exact byte sizes for every attachment, broken down by kind, year, and conversation.
3. **Clean MMS attachments:** removes only selected MMS media parts (leaving text captions, SMIL layouts, and drafts intact), with verified SHA-256 backups on by default, optional placeholder notes, and a canary test on the first message before touching the rest.

Google Messages keeps RCS media in private storage that USB/ADB cannot reach without root, so use **Google Messages** mode for RCS chats and **USB / Other Apps** mode for Samsung Messages, other SMS apps, or MMS messages that combine a photo and a text caption.

(Prefer a standalone Python CLI for USB mode? The separate MIT-licensed [`adb/`](adb/README.md) tool is still included too.)

## How it works

<p align="center">
  <img src="docs/images/how-it-works.png" width="820" alt="How msgprune works: msgprune on your computer talks to Google Messages on your phone through Google's Messages relay, the same path messages.google.com uses. The phone does the deleting and texts are always kept.">
</p>

In **Google Messages** mode, msgprune pairs just like Messages for Web and asks your phone to delete the specific media-only messages you picked. In RCS chats every photo or video is its own message separate from the text around it, so your words stay intact. (Old MMS messages that carry a photo and a text caption together are left alone in Google Messages mode - use **USB / Other Apps** mode if you want to strip just the photo part from those.)

## The browser extension (recommended)

Your browser rotates its Google sign-in about every 20 minutes while it stays open. The built-in **msgprune sign-in helper** extension (Chrome, Edge, Brave) is the easiest way to use msgprune - it uses the Google sign-in your browser already has, connects in one click, and keeps passing fresh sign-ins while msgprune's tab stays open so long scans never stop.

<img src="docs/images/extension-question.png" width="380" align="right" alt="The extension approval dialog asking whether to share your Google sign-in with msgprune on 127.0.0.1">

**Installing it (once, about a minute):**

1. Open `chrome://extensions` and turn on **Developer mode** (top right).
2. Click **Show the folder** in msgprune Step 1 and drag the `extension` folder straight onto `chrome://extensions` - or click **Load unpacked** and choose that folder (`%AppData%\msgprune\extension` on Windows, `~/Library/Application Support/msgprune/extension` on Mac, `~/.config/msgprune/extension` on Linux). Use that folder itself, not a copy - it contains the key tying the extension to your msgprune.
3. Back in msgprune, click **I've added it**, then click **Connect**.

**Privacy & security:** the extension only reads the Google Messages auth cookies (6 required, 7 optional), never reads or edits web pages, sends nothing anywhere itself, only talks to your local msgprune after proving the 32-byte key in `install.json`, asks you to click **Allow** once per run, and encrypts the cookies with AES-256-GCM so nothing else on your computer can read them. Click **Stop sharing** in the extension popup any time to revoke it.

<br clear="right">

<details>
<summary><b>Manual fallback: copy the sign-in by hand (Firefox, Safari, or no extension)</b></summary>
<br>

If you are using Firefox or Safari, or would rather not use the extension or sign-in window:

1. Open [this Google sign-in page](https://accounts.google.com/AccountChooser?continue=https://messages.google.com/web/config) and pick the Google account your phone's Messages uses (it lands on plain text).
2. Right-click anywhere on the page and click **Inspect**.
3. Open the **Network** tab and reload (`Ctrl+R` on Windows/Linux, `Cmd+R` on Mac).
4. Right-click **config?pli=1** at the top of the list and choose **Copy > Copy all as cURL** (in Firefox: **Copy Value > Copy as cURL**).
5. Click **Paste from clipboard & connect** (or paste into the box) under **Copy the sign-in by hand** in msgprune. Once a long scan or cleanup starts, closing that browser window helps the copied sign-in last longer.

</details>

## Safety

- **Text is never deleted.** Only downloaded attachments with no text, subject, or location are candidates in Google Messages mode (drafts, scheduled, sending, failed, canceled, deleted, and undownloaded messages are excluded). USB mode only touches inbox/sent MMS media parts and never touches text, SMIL layouts, or drafts.
- **Preview first, type to confirm.** Nothing is deleted until you review the preview and type `delete`.
- **Phone-paced & verified.** After each deletion, msgprune waits for your phone's deletion notice (pausing if more than 25 are pending and stopping if the phone goes quiet for 5 minutes while deletions are waiting, with slow on-demand backups never tripping the silence timer). If a phone doesn't send notices, msgprune reads messages back to verify they actually disappeared. It also stops after 5 consecutive errors or 25 refusals (checking `StillThere` on refusals).
- **Verified backups.** Backups require at least 5 GB free disk space, write to `.partial` before atomic rename, reject empty files, record SHA-256 digests in `index.csv`, stop after 5 consecutive backup failures, and never delete anything whose backup failed.
- **No Trash:** Google Messages' Trash only keeps whole deleted conversations. Individual deleted messages are gone for good unless you backed them up first.

## Good to know & FAQ

**Does it work with Samsung Messages or other texting apps?**
Yes! Switch to the **USB / Other Apps** tab at the top of msgprune and plug your phone in over USB. It runs Phone Doctor, scans Android's shared MMS store, and cleans MMS attachments with verified backups right in the browser UI.

**Can I back up older photos and videos before deleting them?**
Yes! When you choose a backup folder under **Save copies first**, msgprune downloads recent attachments directly and asks your phone to upload older ones on demand (`GetFullSizeImage`) before deleting them. If your phone can't upload an item, msgprune leaves that message alone.

**Can I undo a deletion?**
No - Google Messages doesn't put single deleted messages in Trash. Turn on **Save copies first** so you have verified local copies and an `index.csv` manifest before anything is removed.

**Does anything go to a third-party server?**
No. msgprune has no server of its own. Wireless mode sends only the same traffic Messages for Web sends between your computer, Google's relay, and your phone. USB mode doesn't touch the internet at all.

**Is it safe for my Google account?**
msgprune does only what Messages for Web does, at a steady phone-confirmed pace. Because Google doesn't officially support third-party clients, there's always some risk, just like other unofficial Messages clients.

**Does it work on iPhone?**
No. This is for Android phones.

**Where does msgprune keep its files?**
Under `%AppData%\msgprune` (Windows), `~/Library/Application Support/msgprune` (Mac), or `~/.config/msgprune` (Linux), with folder permissions `0700` and file permissions `0600`:
- `session.json` - your phone pairing (treat it like a password, and `msgprune unpair` deletes it)
- `inventory.json` and `last-scan.txt` - wireless scan metadata (dates and attachment types only, never message text)
- `usb-scan.json` and `usb-sizes.json` - USB MMS scan cache
- `journals/` - JSON-lines record of every wireless and USB deletion run
- `extension/` - unpacked browser extension files plus `install.json`
- `running.json` - temporary lock while the interactive Web App is open so re-launching re-opens your browser tab (deleted on quit)
- `msgprune.log` - troubleshooting log with raw protocol payloads automatically redacted (check before sharing since chat names can appear)
- Default backups go to `~/Pictures/msgprune-backups` (or any folder you choose).

## Command line (advanced users)

Everything the wireless Web App does is also a terminal command, sharing the same data folder:

```bash
msgprune                                       # open the Web App in your browser (default)
msgprune --demo                                # try the Web App on the built-in demo phone
msgprune pair --window                         # pair with a temporary Google sign-in window
msgprune pair                                  # pair by copying a cURL request (or --paste)
msgprune scan                                  # count attachments (resumable, --refresh re-reads all)
msgprune prune --types video --older-than 2y   # dry-run preview (changes nothing)
msgprune prune --types video --older-than 2y --save-to ~/Pictures/msgprune-backups --apply --limit 5
msgprune status                                # show pairing and last scan
msgprune unpair                                # unlink from your phone and remove session.json
```

<details>
<summary><b>CLI flags & options reference</b></summary>
<br>

| Flag | What it does |
|---|---|
| `--types video,image` | Kinds to match: `image`, `video`, `audio`, `other` (CLI default `image,video`) |
| `--older-than 1y` | Age cutoff (`90d`, `12w`, `6mo`, `2y`) or date (`2024-01-31`) |
| `--skip "Mom"` / `--only "555-0101"` | Exclude or include conversations by name or number (repeatable) |
| `--skip-pinned` | Skip pinned conversations |
| `--groups all\|skip\|only` | Filter group chats (shortcuts: `--skip-groups`, `--only-groups`) |
| `--direction all\|sent\|received` | Filter by sent or received messages |
| `--protocol all\|rcs\|mms` | Filter by RCS or MMS |
| `--limit 5` | Only touch the oldest N matching messages |
| `--save-to DIR` | Back up verified copies (including on-demand `GetFullSizeImage` uploads) before deleting |
| `--apply` / `--yes` | Actually delete (`--yes` skips the typed `delete` prompt, CLI only) |
| `--no-check` | CLI only: trust delete responses at 1/sec without notices or read-back |

Other flags: `app` (`--port N`, `--no-browser`), `pair` (`--force`, `--window`, `--paste`), `scan` (`--refresh`, `--top N`, `--workers N`, `--page-size 1..100`), global (`--demo`, `--data-dir DIR`, `--verbose`, `--fake-backend`, `--fake-config SPEC`). For bug reports, `msgprune inspect` prints anonymized attachment metadata with no names, numbers, or text.

</details>

## Build from source & development

Needs [Go](https://go.dev/dl/) 1.27+:

```bash
git clone https://github.com/NessDan/android-messages-pruning.git
cd android-messages-pruning
go build -o msgprune ./cmd/msgprune
./msgprune --demo
```

All tests run 100% offline with zero live Google account or physical phone needed:

```bash
test -z "$(gofmt -l .)"
go vet ./...
go test -race -count=1 ./...
npm --prefix cmd/msgprune/extension test
node cmd/msgprune/testdata/extension/e2e.mjs
node e2e/run.mjs --tier all --strict
```

See [AGENTS.md](AGENTS.md) for the repo overview and cross-platform gotchas, [CONTRIBUTING.md](CONTRIBUTING.md) for contributor setup, [SECURITY.md](SECURITY.md) for the security model, and [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the full architecture and audit record.

## Credits & license

msgprune talks to Google Messages through **libgm**, part of [mautrix-gmessages](https://github.com/mautrix/gmessages) by Tulir Asokan and contributors. Thank you!

Because libgm is AGPL-3.0, msgprune is AGPL-3.0 too ([LICENSE](LICENSE)). The standalone Python [msgprune-adb](adb/) tool in `adb/` is MIT ([adb/LICENSE](adb/LICENSE)). msgprune is an independent project and is not affiliated with Google.
