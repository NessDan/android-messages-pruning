# msgprune

**Free up space in Google Messages: delete old photos and videos, keep every text.**

[![Tests](https://github.com/NessDan/android-messages-pruning/actions/workflows/tests.yml/badge.svg)](https://github.com/NessDan/android-messages-pruning/actions/workflows/tests.yml)
[![Latest release](https://img.shields.io/github/v/release/NessDan/android-messages-pruning?label=download)](https://github.com/NessDan/android-messages-pruning/releases/latest)
![macOS | Linux | Windows](https://img.shields.io/badge/runs%20on-macOS%20%7C%20Linux%20%7C%20Windows-lightgrey)
![No root, no cable](https://img.shields.io/badge/phone%20setup-none-brightgreen)
[![AGPL-3.0](https://img.shields.io/badge/license-AGPL--3.0-blue)](LICENSE)

<p align="center">
  <img src="docs/images/app-scan.png" width="760" alt="The msgprune app in a browser: step 1 connect your phone, step 2 scan your messages, step 3 what's on your phone: 29,400 messages with photos, videos or files, 26,581 of them just a photo, video or file that can go, 2,819 that also have text and are always kept, counted by kind and year">
</p>

Years of photos and videos can quietly grow Google Messages past 100 GB. Android has no
"delete old media but keep my texts" button, and no other app is allowed to touch Messages'
storage. **msgprune** is that button. It runs on your computer and opens in your browser,
connects to your phone the same way [Messages for Web](https://messages.google.com) does, shows
you how many photos and videos are in each conversation and year, and deletes the ones you pick.
It never deletes a message with text in it.

- 🖱️ **Point and click:** pick what to delete on a page in your browser, with a live preview. (Prefer a terminal? Every step is a command too.)
- 🔍 **See what's there:** photos, videos and files counted by conversation, year and kind, for RCS and MMS alike.
- 🧹 **Delete media, keep words:** only messages that are *just* a photo, video or file are ever deleted.
- 📱 **Nothing to set up on the phone:** no cable, no developer options, no root, no app. Pair once with your Google account.
- 🔑 **One-click sign-in:** with msgprune's small browser extension, connecting is a click and long runs stay signed in by themselves.
- 🛡️ **Careful by default:** it shows you what it will delete, asks you to type `delete`, and waits for your phone to confirm each deletion before the next.
- 🎮 **Try it without a phone:** `msgprune --demo` opens the app on a made-up phone.

> The screenshots on this page come from msgprune's built-in **demo phone** (made-up names and
> numbers), so you can see exactly what you'll get before pairing anything.

> [!IMPORTANT]
> **Unofficial and early.** msgprune uses the same protocol as Messages for Web, through
> [libgm](https://github.com/mautrix/gmessages), an open-source implementation of it. Google
> doesn't publish that protocol or support third-party clients, so a Messages update could break
> msgprune until the library catches up. It has scanned and cleaned up a real phone (a Pixel with
> 2,300 conversations), but it's new. Start with a small choice, like videos older than two
> years, and check the result on your phone. Use it at your own risk.

## Contents

- [How it works](#how-it-works)
- [Get started](#get-started)
- [The msgprune extension](#the-msgprune-extension)
- [Using the command line instead](#using-the-command-line-instead)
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

## Get started

1. **Download** the latest build for your computer from the
   [Releases page](https://github.com/NessDan/android-messages-pruning/releases/latest) and unpack it.
2. **Open `msgprune`** by double-clicking it. It opens in your browser, on a page only your own
   computer can reach. Keep the little window it starts in open while you use it.
   > On a Mac, a downloaded program is blocked the first time. If macOS says it can't check it,
   > open **System Settings › Privacy & Security** and click **Open Anyway**, or run
   > `xattr -d com.apple.quarantine msgprune` in the folder you unpacked it to.
3. **Follow the four steps on the page:**
   - **Connect your phone.** With [the msgprune extension](#the-msgprune-extension) in your browser
     it's one click; without it, you copy one request from your browser by hand (see
     [Copying the sign-in](#copying-the-sign-in)). The page shows the steps for both. Then you tap
     an emoji on your phone.
   - **Scan.** msgprune reads your conversations and notes the type and date of every photo,
     video and file. It never stores what your messages say. A big phone takes a while
     the first time; later scans only read what's new.
   - **See what's on your phone:** how many photos, videos and files, by kind, year and conversation.
   - **Clean up.** Pick what goes (videos, photos, how old, which conversations to leave alone)
     and watch the preview update. Then press **Delete** and type `delete`. To see the space it
     freed, compare **Settings › Apps › Messages › Storage** on your phone before and after.

<p align="center">
  <img src="docs/images/app-cleanup.png" width="760" alt="The Clean up step: videos of any age chosen, a preview of 1,048 videos and where most of them are, a red Delete 1,048 messages button, and the result of an earlier run: deleted 3,937 videos, the phone confirmed every deletion">
</p>

**Tips for a smooth run:**

- **Keep the phone awake,** on the charger and Wi-Fi, with Google Messages open. An idle phone
  answers much more slowly.
- **Keep msgprune's tab open** if you use [the extension](#the-msgprune-extension): that's what
  keeps msgprune signed in during a long scan or clean-up.
- **Copied the sign-in by hand? Close that browser** once a long scan or clean-up has started.
  msgprune keeps going without it. While that browser runs, it refreshes your Google sign-in, and
  msgprune's copy stops working about 20 minutes later. msgprune then asks you for a fresh copy
  (no emoji) and carries on. In testing, a copy outlasted those 20 minutes once the browser was
  closed.
- **Don't pair Messages for Web in a browser while you use msgprune.** Your phone keeps one web
  pairing at a time, so that replaces msgprune's (msgprune tells you, and **Connect again** fixes
  it).

**Or build it yourself** (needs [Go](https://go.dev/dl/) 1.27+, e.g. `brew install go`):

```bash
git clone https://github.com/NessDan/android-messages-pruning.git
cd android-messages-pruning
go build -o msgprune ./cmd/msgprune
./msgprune
```

**Or try the demo first**, no phone involved: `./msgprune --demo`.

## The msgprune extension

msgprune connects through your Google account, the way Messages for Web does, so it needs a copy of
your browser's Google sign-in. Copying it by hand works, but your browser keeps moving on to a
newer sign-in, and Google ends the copy about 20 minutes later. The **msgprune sign-in helper** is
a small browser extension that takes care of both: it hands msgprune the sign-in when you press
**Connect**, and passes on each newer one while msgprune's tab is open, so a long scan or clean-up
doesn't stop to ask.

<p align="center">
  <img src="docs/images/app-connect.png" width="760" alt="msgprune's Connect step with the extension added: one Connect button, a note that the extension shares this browser's Google sign-in for Messages once you allow it, and 'Or copy the sign-in by hand' folded away">
</p>

**Adding it** takes about a minute, once, in Chrome, Edge or Brave. msgprune's page shows these
steps too, with a button that opens the folder:

1. Open `chrome://extensions` in a new tab and turn on **Developer mode** (top right).
2. Click **Load unpacked** and choose msgprune's `extension` folder. msgprune writes it when it
   starts: `~/Library/Application Support/msgprune/extension` on a Mac,
   `~/.config/msgprune/extension` on Linux, `%AppData%\msgprune\extension` on Windows. Choose that
   folder itself, not a copy: msgprune keeps a key in it that ties the extension to your msgprune.
3. Back on msgprune's page, press **I've added it**.

It isn't in the Chrome Web Store yet, which is why Chrome wants Developer mode. Leave Developer mode
on: Chrome only runs extensions added this way while it is.

**What it does, and doesn't:**

<img src="docs/images/extension-question.png" width="380" align="right" alt="The extension's question, in a small window of its own: Share your Google sign-in with msgprune? msgprune, running on this computer at 127.0.0.1, is asking for this browser's Google sign-in for Messages. Buttons: Don't allow, Allow">

- It reads seven Google cookies, the ones in the request you'd copy by hand. That's why Chrome
  lists google.com and messages.google.com under its site access. It doesn't read or change any
  page, and it sends nothing anywhere itself.
- It works only with your msgprune. msgprune puts a key in the extension's folder, and the
  extension asks its question only for a msgprune that proves it has that key: no other page on
  your computer can make it appear.
- It hands the sign-in over only after you press **Allow**, once each time msgprune starts, and
  locked with that key. msgprune's page carries it to msgprune without being able to read it, and
  neither can another program that answers at msgprune's address after msgprune has quit.
- The Allow ends when msgprune quits or the browser closes. To end it sooner, open the helper from
  the browser's Extensions menu and press **Stop sharing**.
- msgprune keeps the sign-in where it always has: in `session.json`, on your computer. Like that
  file, the key is as private as your user account on the computer.

<br clear="right">

### Copying the sign-in

No extension? Copy the sign-in by hand instead. In Chrome (Edge and Brave are the same):

1. Open [this sign-in page](https://accounts.google.com/AccountChooser?continue=https://messages.google.com/web/config)
   and pick the Google account your phone's Messages uses. It ends on a page of plain text.
2. Right-click anywhere on that page and choose **Inspect**.

   <img src="cmd/msgprune/app/devtools-inspect.png" width="296" alt="The bottom of Chrome's right-click menu: View Page Source, then Inspect, highlighted">
3. In the panel that opens, click the **Network** tab at the top.
4. Reload the page: <kbd>Cmd</kbd>+<kbd>R</kbd> on a Mac, <kbd>Ctrl</kbd>+<kbd>R</kbd> on Windows. A list of
   requests appears in the panel.
5. Right-click **config?pli=1** at the top of that list, then choose **Copy › Copy all as cURL**.

   <img src="cmd/msgprune/app/devtools-copy.webp" width="560" alt="Chrome's developer tools on the Network tab: config?pli=1 right-clicked, with Copy, then Copy all as cURL, highlighted">
6. Paste it into msgprune (the app has a box for it; the `pair` command reads your clipboard).

Firefox works the same way, except the last menu is **Copy Value › Copy as cURL**. In Safari, first
turn on **Settings › Advanced › Show features for web developers**, then use **Inspect Element** and
**Copy as cURL**.

## Using the command line instead

Everything the app does is also a command, which is handy over SSH or in scripts. Both use the
same files, so you can mix them.

### 1. Pair with your phone

```bash
./msgprune pair
```

<img src="docs/images/pair.png" width="760" alt="msgprune pair: step 1, copy a Google sign-in from your browser (open a link, copy the config request as cURL, press Enter); step 2, tap the emoji msgprune shows on your phone's pairing request">

Google Messages now pairs Messages for Web through your Google account (QR-code pairing is
gone), and msgprune pairs the same way:

1. msgprune puts the sign-in page's address on your clipboard. Follow
   [Copying the sign-in](#copying-the-sign-in) from there.
2. Press Enter in the terminal. msgprune reads the copy from your clipboard, then clears it.
3. Your phone shows a pairing request with a few emoji. Tap the one msgprune shows.

msgprune then shows up under **Messages → Device pairing**, like a browser would.

> [!NOTE]
> **About that sign-in.** msgprune uses a copy of your browser's Google sign-in. While that browser
> runs, it refreshes the sign-in, which makes msgprune's copy stale (about 20 minutes in testing).
> When that happens, msgprune pauses, asks you to copy it again (same steps, no emoji), and
> carries on. To be asked less, quit that browser once msgprune is running, or copy the sign-in
> from a private window and close it *without signing out*. Don't want to use developer tools?
> `msgprune pair --window` opens a temporary browser window to sign in instead. The app, with
> [the extension](#the-msgprune-extension), doesn't ask at all.

### 2. Scan: see what's on your phone

```bash
./msgprune scan
```

It counts the photos, videos and files on your phone, and changes nothing:

<img src="docs/images/scan-summary.png" width="760" alt="msgprune scan: how many messages have photos, videos or files, how many of them are just a photo, video or file (msgprune can delete these) and how many also have text (always kept), by kind">

msgprune reads 4 conversations at a time (`--workers`), but every page of 100 messages makes a
round trip through Google's relay to your phone, so the first scan of a big history takes a while. Later scans only read what's new.
If a scan stops (Ctrl-C, a dropped connection, a sign-in to copy again), run it again and it picks
up where it left off, even in the middle of a long conversation. `--refresh` re-reads everything.

> [!TIP]
> **Keep the phone awake while msgprune runs.** A request that takes a few seconds on an awake
> phone can take 30 or more on an idle one. Put the phone on the charger, open Google Messages,
> and set a long screen timeout (Settings > Display > Screen timeout) until msgprune finishes.
> msgprune tells you if the phone keeps answering slowly.

**msgprune counts; Settings measures.** Google only tells Messages for Web the size of recent
attachments, and gives nothing to work out a video's size from, so msgprune counts messages
instead of guessing (on one phone, 15 videos freed about 1 GB). For the space, look at
**Settings › Apps › Messages › Storage** on your phone before and after a clean-up.

<details>
<summary><b>Show the full scan report</b> (by kind, the conversations with the most photos and videos, by year)</summary>
<br>
<img src="docs/images/scan.png" width="760" alt="The full msgprune scan report: messages with photos, videos or files by kind, the 15 conversations with the most of them, and totals by year">
</details>

### 3. Preview a cleanup (changes nothing)

```bash
./msgprune prune --types video --older-than 2y
```

<img src="docs/images/preview.png" width="760" alt="msgprune prune preview: 3,937 video messages older than two years, counted by conversation, with their dates; nothing has been changed">

### 4. Delete a few first, then the rest

```bash
./msgprune prune --types video --older-than 2y --apply --limit 5
```

<img src="docs/images/apply.png" width="760" alt="msgprune prune --apply --limit 5: asks you to type delete, deletes the 5 oldest video messages, says no message with text was touched and that the phone confirmed every deletion">

Look at those messages on your phone (the dates are listed). Happy? Run the same command
without `--limit`. If anything interrupts it, run it again and it carries on.

### 5. Unpair when you're done

```bash
./msgprune unpair
```

Or remove it on the phone under **Device pairing**.

## Prune options

`prune` works from your last `scan`, oldest messages first. All of these work in preview mode too.

| Option | What it does |
|---|---|
| `--types video` | Which kinds: `image`, `video`, `audio`, `other` (comma-separated). Default `image,video`. |
| `--older-than 1y` | Only messages older than this: `90d`, `12w`, `6mo`, `2y`, or a date like `2024-01-31`. |
| `--skip "Mom"` | Leave conversations matching a name or number alone. Can be repeated. |
| `--only "555-0101"` | Only conversations matching a name or number. Can be repeated. |
| `--limit 5` | Only the oldest this many messages. |
| `--save-to ~/Messages-media` | Download a copy of each attachment before deleting it. |
| `--no-check` | For a phone that sends no deletion notices and is too slow to read back: trust its answer to each deletion and delete one per second. |
| `--apply` | Actually delete. Without it, `prune` only previews. |
| `--yes` | Don't ask for confirmation. |

Options for every command: `--demo` (use the made-up phone), `--data-dir DIR` (where msgprune
keeps its files), `--verbose` (debug logs).

## Good to know

- **Messages for Web can only be open in one place.** While msgprune runs, an open
  messages.google.com tab will say it's being used elsewhere; click "Use here" afterwards.
- **Your phone keeps one web pairing at a time.** Pairing Messages for Web in a browser replaces
  msgprune's pairing. msgprune then says so; pair it again (`msgprune pair --force`, or
  **Connect again** in the app).
- **Your phone has to be on and online** while msgprune runs, ideally awake with Google Messages
  open and on the charger (see the tip under step 2).
- **No Trash:** Messages' Trash only keeps whole deleted conversations. Messages that msgprune
  deletes don't go there, so they're gone for good.
- **For the space, look in Settings.** Settings > Apps > Messages > Storage shows what Messages
  takes, including its database and caches, so check it before and after a clean-up. msgprune
  counts messages rather than sizing them.
- **What msgprune keeps on your computer** (in `~/Library/Application Support/msgprune` on a Mac,
  `~/.config/msgprune` on Linux, `%AppData%\msgprune` on Windows):
  - `session.json`, the pairing, including a copy of your Google sign-in. Treat it like a
    password. `msgprune unpair` removes the pairing and the file.
  - `inventory.json`, the scan: dates, sizes and types only, never message text.
  - `journals/`, a record of every deletion.
  - `extension/`, the browser extension's files, for you to add to your browser if you want it,
    with the key (`install.json`) that ties it to this msgprune.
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
needs (no emoji). [The msgprune extension](#the-msgprune-extension) passes each fresh sign-in on by
itself; without it, quitting that browser while msgprune runs avoids most of these.

**Is the extension safe?** It can read your browser's Google sign-in, which is exactly what
msgprune needs and what you'd otherwise copy by hand, so it deserves the same care. It hands it
over only after you allow it, locked so that only your own msgprune can read it, and sends
nothing anywhere itself (see [what it does, and doesn't](#the-msgprune-extension)). It's a few
hundred lines of plain JavaScript in [`cmd/msgprune/extension`](cmd/msgprune/extension), with its
rules in `helper.js`, if you'd like to read it first.

**Why doesn't it say how much space it'll free?** Google Messages only tells Messages for Web the
size of recent attachments, and nothing to work out a video's size from, so any number would be a
guess, and for videos a poor one. Settings > Apps > Messages > Storage shows the real total, and
how much it drops after a clean-up.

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
go run ./cmd/msgprune --demo                     # the app, on the demo phone
node cmd/msgprune/testdata/extension/e2e.mjs     # the app and its extension together, in a throwaway Chrome
python3 docs/screenshots/make_screenshots.py     # regenerate the terminal screenshots (needs Chrome)
python3 docs/screenshots/make_app_screenshots.py # and the app's
```

- `cmd/msgprune`: the commands, and the app (`app.go`, with its page in `cmd/msgprune/app/`).
- `cmd/msgprune/extension`: the browser extension, and `extension.go`, msgprune's side of it. The
  extension's rules are in `helper.js`, with tests in `cmd/msgprune/testdata/extension` that
  `go test` runs too when Node is installed. `e2e.mjs --shots docs/images` also retakes the two
  pictures of it above. To try it by hand, add it from the folder msgprune writes, not from the
  source: the source has no key.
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
