# msgprune

**Free up space in Google Messages: delete the big photos and videos, keep every text.**

[![Tests](https://github.com/NessDan/android-messages-pruning/actions/workflows/tests.yml/badge.svg)](https://github.com/NessDan/android-messages-pruning/actions/workflows/tests.yml)
[![Latest release](https://img.shields.io/github/v/release/NessDan/android-messages-pruning?label=download)](https://github.com/NessDan/android-messages-pruning/releases/latest)
![macOS | Linux | Windows](https://img.shields.io/badge/runs%20on-macOS%20%7C%20Linux%20%7C%20Windows-lightgrey)
![No root, no cable](https://img.shields.io/badge/phone%20setup-none-brightgreen)
[![AGPL-3.0](https://img.shields.io/badge/license-AGPL--3.0-blue)](LICENSE)

<p align="center">
  <img src="docs/images/scan-summary.png" width="820" alt="msgprune scan: 216 GB of photos, videos and files on the phone, 214 GB of it in photo/video-only messages that msgprune can delete, 1.3 GB in messages with text that are always kept, broken down by type">
</p>

Years of photos and videos can quietly grow Google Messages past 100 GB. Android has no
"delete old media but keep my texts" button, and no other app is allowed to touch Messages'
storage. **msgprune** is that button. It connects to your phone the same way
[Messages for Web](https://messages.google.com) does, shows you exactly where the space goes,
and deletes the photo and video messages you pick. It never deletes a message with text in it.

- 🔍 **See where the space is:** by conversation, year, type and size, for RCS and MMS alike.
- 🧹 **Delete media, keep words:** only messages that are *just* a photo, video or file are ever deleted.
- 📱 **Nothing to set up on the phone:** no cable, no developer options, no root, no app. Pair once with your Google account.
- 🛡️ **Careful by default:** it previews unless you add `--apply`, asks you to type `delete`, and waits for your phone to confirm each deletion before the next.
- 💾 **Keep copies if you like:** `--save-to` downloads each file before deleting it.
- 🎮 **Try it without a phone:** `msgprune --demo scan` runs everything on a made-up phone.

> The screenshots on this page come from msgprune's built-in **demo phone** (made-up names and
> numbers), so you can see exactly what you'll get before pairing anything.

> [!IMPORTANT]
> **Unofficial and early.** msgprune uses the same protocol as Messages for Web, through
> [libgm](https://github.com/mautrix/gmessages), an open-source implementation of it. Google
> doesn't publish that protocol or support third-party clients, so a Messages update could break
> msgprune until the library catches up. msgprune is tested end to end against a simulated phone,
> but it's new. Start with `--limit 5` and check the result on your phone. Use it at your own risk.

## Contents

- [How it works](#how-it-works)
- [Install](#install)
- [Walkthrough](#walkthrough)
- [Prune options](#prune-options)
- [Good to know](#good-to-know)
- [Safety](#safety)
- [FAQ](#faq)
- [Other texting apps: msgprune-adb](#other-texting-apps-msgprune-adb)
- [Development](#development)

## How it works

<p align="center">
  <img src="docs/images/how-it-works.png" width="820" alt="How msgprune works: msgprune on your computer talks to Google Messages on your phone through Google's Messages relay, the same path messages.google.com uses once it's paired with your Google account. The phone does the deleting; texts are always kept.">
</p>

Google Messages keeps photos and videos in storage only Google Messages can open. Messages
for Web is Google's own way in: after you pair it, it can read your conversations and delete
messages, and the phone carries out the deletions. msgprune pairs the same way and uses the same
requests. It reads conversations to measure attachments, and when you say so, it asks the phone to
delete specific messages.

In RCS chats every photo or video is its own message, separate from the text around it, so
deleting them doesn't remove any words. (Older MMS messages can hold a photo *and* a caption in
one message; msgprune leaves those alone.)

## Install

**Download** the latest build for your computer from the
[Releases page](https://github.com/NessDan/android-messages-pruning/releases/latest), unpack it,
and run `msgprune` from a terminal.

> On a Mac, a downloaded command-line tool is blocked until you allow it. Run
> `xattr -d com.apple.quarantine ./msgprune` in the folder you unpacked it to.

**Or build it** (needs [Go](https://go.dev/dl/) 1.27+, e.g. `brew install go`):

```bash
git clone https://github.com/NessDan/android-messages-pruning.git
cd android-messages-pruning
go build -o msgprune ./cmd/msgprune
```

**Or try the demo first**, no phone involved: `./msgprune --demo scan`.

## Walkthrough

### 1. Pair with your phone

```bash
./msgprune pair
```

<img src="docs/images/pair.png" width="760" alt="msgprune pair: step 1, copy a Google sign-in from your browser (open a link, copy the config request as cURL, press Enter); step 2, tap the emoji msgprune shows on your phone's pairing request">

Google Messages now pairs Messages for Web through your Google account (QR-code pairing is
gone), and msgprune pairs the same way:

1. msgprune puts a link on your clipboard. Open it in your browser and pick the Google account your
   phone's Messages uses. It lands on a plain-text page.
2. Open the developer tools on that page, click **Network** and reload. Right-click the **config**
   request → **Copy** → **Copy all as cURL**.
3. Press Enter in the terminal. msgprune reads the copy from your clipboard, then clears it.
4. Your phone shows a pairing request with a few emoji. Tap the one msgprune shows.

msgprune then shows up under **Messages → Device pairing**, like a browser would.

> [!NOTE]
> **About that sign-in.** msgprune uses a copy of your browser's Google sign-in. Browsers refresh
> their sign-ins every so often, which makes the copy stale (about 20 minutes in testing). When that
> happens, msgprune pauses, asks you to copy it again (same steps, no emoji), and carries on. To be
> asked less, copy it from a private window and then close that window *without signing out*:
> that sign-in lasts much longer. If it never works from Chrome, try Firefox or Safari, since
> Chrome can lock its sign-ins to the browser. Don't want to use developer tools?
> `msgprune pair --window` opens a temporary browser window to sign in instead.

### 2. See what's using the space

```bash
./msgprune scan
```

This is the report at the top of this page. It's read-only. msgprune reads 4 conversations at a
time (`--workers`), but every page of 100 messages makes a round trip through Google's relay to
your phone, so the first scan of a big history takes a while. Later scans only read what's new.
If a scan stops (Ctrl-C, a dropped connection, a sign-in to copy again), run it again and it picks
up where it left off, even in the middle of a long conversation. `--refresh` re-reads everything.

> [!TIP]
> **Keep the phone awake while msgprune runs.** A request that takes a few seconds on an awake
> phone can take 30 or more on an idle one. Put the phone on the charger, open Google Messages,
> and set a long screen timeout (Settings > Display > Screen timeout) until msgprune finishes.
> msgprune tells you if the phone keeps answering slowly.

**Sizes marked ≈ are estimates.** Google only reports file sizes for recent attachments. For older
ones msgprune estimates: photos from their dimensions (calibrated on your own recent photos), other
kinds from your typical size for that kind. Counts are always exact. Video sizes are the roughest,
so choosing by type and age (`--types video --older-than 1y`) is more dependable than `--min-size`.

<details>
<summary><b>Show the full scan report</b> (sizes, biggest conversations, years, what each choice would free)</summary>
<br>
<img src="docs/images/scan.png" width="760" alt="The full msgprune scan report: sizes per message, what each --min-size would free, the biggest conversations and totals by year">
</details>

### 3. Preview a cleanup (changes nothing)

```bash
./msgprune prune --types video --min-size 20MB --older-than 2y
```

<img src="docs/images/preview.png" width="760" alt="msgprune prune preview: 1,482 video messages over 20 MB older than two years, 105 GB, listed by conversation with the largest ones; nothing has been changed">

### 4. Delete a few first, then the rest

```bash
./msgprune prune --types video --min-size 20MB --older-than 2y --apply --limit 5
```

<img src="docs/images/apply.png" width="760" alt="msgprune prune --apply --limit 5: asks you to type delete, deletes 5 video messages (279 MB) and confirms no message with text was touched">

Look at those messages on your phone (the dates are listed). Happy? Run the same command
without `--limit`. If anything interrupts it, run it again and it carries on.

### 5. Unpair when you're done

```bash
./msgprune unpair
```

Or remove it on the phone under **Device pairing**.

## Prune options

`prune` works from your last `scan`. All of these work in preview mode too. `--min-size` uses the
estimated sizes for older attachments.

| Option | What it does |
|---|---|
| `--min-size 20MB` | Only messages whose attachments add up to at least this. Default `5MB`. |
| `--types video` | Which kinds: `image`, `video`, `audio`, `other` (comma-separated). Default `image,video`. |
| `--older-than 1y` | Only messages older than this: `90d`, `12w`, `6mo`, `2y`, or a date like `2024-01-31`. |
| `--skip "Mom"` | Leave conversations matching a name or number alone. Can be repeated. |
| `--only "555-0101"` | Only conversations matching a name or number. Can be repeated. |
| `--limit 5` | Stop after this many messages. |
| `--largest-first` | Take the biggest first instead of the oldest first (great with `--limit`). |
| `--save-to ~/Messages-media` | Download a copy of each attachment before deleting it. |
| `--no-check` | For a phone that sends no deletion notices and is too slow to read back: trust its answer to each deletion and delete one per second. |
| `--apply` | Actually delete. Without it, `prune` only previews. |
| `--yes` | Don't ask for confirmation. |

Options for every command: `--demo` (use the made-up phone), `--data-dir DIR` (where msgprune
keeps its files), `--verbose` (debug logs).

## Good to know

- **Messages for Web can only be open in one place.** While msgprune runs, an open
  messages.google.com tab will say it's being used elsewhere; click "Use here" afterwards.
- **Your phone has to be on and online** while msgprune runs, ideally awake with Google Messages
  open and on the charger (see the tip under step 2).
- **No Trash:** Messages' Trash only keeps whole deleted conversations. Messages that msgprune
  deletes don't go there, so they're gone for good.
- **Settings shows more than the scan.** Settings > Apps > Messages counts Messages' database,
  caches and anything else it keeps. The scan counts attachments, which is what you can delete.
- **What msgprune keeps on your computer** (in `~/Library/Application Support/msgprune` on a Mac,
  `~/.config/msgprune` on Linux, `%AppData%\msgprune` on Windows):
  - `session.json`, the pairing, including a copy of your Google sign-in. Treat it like a
    password. `msgprune unpair` removes the pairing and the file.
  - `inventory.json`, the scan: dates, sizes and types only, never message text.
  - `journals/`, a record of every deletion.
  - `msgprune.log`, debug logs for troubleshooting: requests, timings and errors (an error can name
    a conversation), never message text. Look through it before sharing it.

## Safety

- **Text is never deleted.** Only messages made entirely of attachments are candidates. Anything
  with text, a subject line or a location stays, and so does media that was never downloaded.
- **You see it first.** `prune` previews unless you add `--apply`, then asks you to type `delete`.
- **It checks itself, at your phone's pace.** After each deletion, your phone sends Messages for
  Web a notice once it has actually done it, usually within a quarter of a second. msgprune waits
  up to a second for that notice before the next deletion, so it goes about as fast as your phone
  keeps up. If more than 25 deletions are ever waiting for notices, it pauses until the phone
  catches up (deleting faster than the phone keeps up can jam Messages for Web for hours), and it
  stops if the phone confirms nothing for 5 minutes. A phone that sends no notices gets its
  deletions read back instead, and if one is still there, msgprune stops. It also stops after
  five failed deletions in a row, or 25 refusals (a refusal is usually a message that's already
  gone).
- **Copies on request.** With `--save-to`, each file is downloaded and its size checked *before*
  its message is deleted. If a download fails, that message is left alone.
- **Everything is logged** to a journal as it happens.

## FAQ

**Is it safe for my Google account?** msgprune does only what Messages for Web does, at a normal
pace. But Google doesn't officially support third-party clients, so there's always some risk. It's
the same trade-off as other unofficial Messages clients.

**Why does it ask me to copy the sign-in again?** Your browser refreshed its Google sign-in, which
makes msgprune's copy stale. The pairing with your phone is unaffected, so a fresh copy is all it
needs (no emoji). Copying from a private window that you then close avoids most of these.

**Why are the sizes approximate?** Google Messages only tells Messages for Web the size of recent
attachments, so msgprune estimates the rest (see [step 2](#2-see-whats-using-the-space)). Settings >
Apps > Messages shows the real total, and how much it drops after a prune.

**Does it work with Samsung Messages or other texting apps?** No, it needs Google Messages. For
other apps, see [msgprune-adb](#other-texting-apps-msgprune-adb).

**Can I undo a deletion?** No. Messages' Trash only keeps whole conversations, and msgprune deletes
single messages. For a copy that's yours, use `--save-to`. It can only copy attachments Google can
still hand out, mostly recent ones, and msgprune won't delete a message whose copy failed.

**Does anything go to a server?** Only the same traffic Messages for Web sends, between your
computer, Google's relay and your phone. msgprune has no server of its own and sends nothing anywhere else.

**Does it work on iPhone?** No. This is about Google Messages on Android.

## Other texting apps: msgprune-adb

The [`adb/`](adb/README.md) folder has **msgprune-adb**, an earlier tool that works over a USB
cable with Android's shared SMS/MMS store instead of through Google Messages. It only handles MMS
attachments, but it doesn't depend on Google Messages, so it's the one to use with other
texting apps. Its README explains when it applies.

## Development

```bash
go test ./...                                    # unit + end-to-end tests against the fake phone
go run ./cmd/msgprune --demo scan                # the demo phone
python3 docs/screenshots/make_screenshots.py     # regenerate the screenshots (needs Chrome)
```

- `cmd/msgprune`: the command line.
- `internal/gm`: the connection to Google Messages (through libgm), plus the fake/demo phone.
- `internal/scan`, `internal/prune`, `internal/report`: reading, deleting and reporting.

For bug reports, `msgprune inspect` prints anonymized details about the attachments in your most
recent conversations (types, sizes, dimensions; no names, numbers or text).

Pushing a tag like `v0.2.0` builds release binaries for macOS, Linux and Windows
(`.github/workflows/release.yml`). Issues and pull requests are welcome. Reports from real phones
are especially welcome: phone model, Messages version, and what a `--limit 5` run did.

## Credits & license

msgprune talks to Google Messages through **libgm**, part of
[mautrix-gmessages](https://github.com/mautrix/gmessages) by Tulir Asokan and contributors. Thank you!

Because libgm is AGPL-3.0, msgprune is too ([LICENSE](LICENSE)). The separate
[msgprune-adb](adb/) tool in `adb/` is MIT. msgprune is an independent project, not affiliated
with Google.
