# msgprune-adb

**The USB-cable tool for MMS attachments.** Most people want the main tool,
[msgprune](../README.md), which works through Google Messages and handles everything (RCS too).

msgprune-adb is for the other case: phones whose texting app keeps MMS photos and videos in
Android's shared SMS/MMS store, where any app with the right permission can reach them. That
includes many non-Google texting apps, and older Google Messages setups. It talks to the phone
over USB with adb, removes the attachments you pick, and keeps all the text.

> On a phone set up by transferring from an old one, Google Messages may keep everything,
> including old MMS photos, in its own storage, leaving the shared store with no attachments.
> `./msgprune-adb doctor` tells you which case you're in. If it reports no MMS photos/videos,
> use [msgprune](../README.md) instead.

```
./msgprune-adb doctor        # check the setup (read-only)
./msgprune-adb scan          # where is the space going? (read-only)
./msgprune-adb prune         # preview what would be removed (changes nothing)
./msgprune-adb prune --apply --limit 5   # do it for real, on the 5 oldest first
```

<p align="center">
  <img src="../docs/images/adb/scan-summary.png" width="760" alt="msgprune-adb scan: storage split between Google Messages and the SMS/MMS store, with MMS attachment totals by type">
</p>

## What it can and can't remove

Your message history lives in **two places** on the phone, and that decides what any tool can do:

<p align="center">
  <img src="../docs/images/adb/how-it-works.png" width="820" alt="How msgprune-adb works: your computer talks to the phone over a USB cable (adb). It can remove MMS photos and videos from Android's SMS/MMS store, copying each one to a backups folder first. It has no access to Google Messages' own storage, where RCS photos and videos live.">
</p>

| Message type | What it is | Can msgprune-adb remove its attachments? |
|---|---|---|
| **SMS** | Plain texts | Nothing to remove: text only, tiny |
| **MMS** | Picture/video/group messages sent through your carrier: older chats, and group chats with iPhones before iOS 18 | ✅ **Yes.** The attachment goes, the text stays |
| **RCS** | "Chat features" in Google Messages: full-quality photos/videos, typing dots, read receipts | ❌ **No.** Only Google Messages can delete these ([here's how](#clearing-rcs-photos-and-videos)) |

`./msgprune-adb scan` shows how *your* phone splits between the two, so you know which part of
this page matters to you.

## Install

You need a Mac, Linux, or Windows computer with Python 3.9+ (macOS already has it) and a USB cable
that carries data.

**1. Install adb**, Android's USB debugging tool:

- **macOS:** `brew install --cask android-platform-tools`
- **Debian/Ubuntu:** `sudo apt install adb`
- **Windows:** `winget install Google.PlatformTools`

**2. Download msgprune-adb:**

```bash
git clone https://github.com/NessDan/android-messages-pruning.git
cd android-messages-pruning/adb
```

There's nothing else to install: no `pip`, no packages. On Windows, run `.\msgprune-adb.cmd` in
place of `./msgprune-adb` below.

**3. Turn on USB debugging** on the phone:

1. **Settings > About phone**: tap **Build number** 7 times until it says you're a developer.
2. **Settings > System > Developer options**: turn on **USB debugging**.
3. Plug the phone into your computer, unlock it, and tap **Allow** on *"Allow USB debugging?"*.

## Walkthrough

### 1. Check the setup

```bash
./msgprune-adb doctor
```

<img src="../docs/images/adb/doctor.png" width="760" alt="msgprune-adb doctor: a checklist confirming adb, the phone, the default SMS app and read access to messages and contacts">

`doctor` only reads. Fix anything marked `FAIL` before going on.

### 2. See where the space goes

```bash
./msgprune-adb scan
```

This is the report at the top of this page. It splits the space between Google Messages' own
storage and the SMS/MMS store, then breaks the MMS attachments down by type, size,
conversation and year. It also shows how much each `--min-size` choice would free. The first
scan measures every attachment, which can take several minutes for tens of thousands of them.
Later scans are fast.

<details>
<summary><b>Show the full scan report</b></summary>
<br>
<img src="../docs/images/adb/scan.png" width="760" alt="The full msgprune-adb scan report, including the biggest conversations and attachments by year">
</details>

### 3. Preview a prune (changes nothing)

```bash
./msgprune-adb prune --min-size 250KB --older-than 2y
```

<img src="../docs/images/adb/preview.png" width="760" alt="msgprune-adb prune preview: 7,183 attachments in 5,694 messages, 5.3 GB, listed by type and conversation; nothing has been changed">

Without `--apply`, `prune` only shows what it *would* do.

### 4. Do it, a few at a time first

```bash
./msgprune-adb prune --min-size 250KB --older-than 2y --apply --limit 5
```

<img src="../docs/images/adb/apply.png" width="760" alt="msgprune-adb prune --apply: asks you to type prune, backs up 6 attachments, removes them, and confirms no text was removed">

`--limit 5` handles the 5 oldest matching attachments. Look at those messages on the phone
(the dates are in the output). Then run the same command without `--limit` for the rest. If
anything interrupts a run, run the same command again and it continues where it stopped.

### 5. Your backups

Every removed attachment is saved under your user app data folder (`~/Library/Application Support/msgprune-adb/backups/<phone>` on macOS, `~/.local/share/msgprune-adb/backups/<phone>` on Linux), in one folder per conversation. Files are
named by the message's date, and each file's date is set to when the message was sent.
`index.csv` lists them all.

<img src="../docs/images/adb/backups.png" width="760" alt="The backups folder: one folder per conversation, files named by date and direction, plus index.csv">

## Options

All of these work in preview mode too (global options like `--data-dir`, `--device`, and `--adb` go *before* `scan` or `prune`).

| Option | What it does |
|---|---|
| `--min-size 500KB` | Only attachments at least this big. Default `100KB`. Carriers cap MMS at roughly 0.3–3 MB, so 100KB catches nearly every real photo. |
| `--types image,video` | Which kinds: `image`, `video`, `audio`, `other`. Default: all four. |
| `--older-than 1y` | Only messages older than this: `90d`, `12w`, `6mo`, `2y`, or a date like `2024-01-31`. |
| `--skip "Mom"` | Leave conversations matching a name or number alone. Can be repeated. |
| `--only "555-0101"` | Only conversations matching a name or number. Can be repeated. |
| `--limit 5` | Stop after about this many attachments, oldest first. |
| `--apply` | Actually remove attachments (without `--apply`, `prune` only previews). |
| `--yes` | Don't ask for confirmation when running `prune --apply`. |
| `--backup-dir /Volumes/USB/msgs` | Where the copies go. Default: `~/Library/Application Support/msgprune-adb/backups/<phone>` on macOS, `~/.local/share/msgprune-adb/backups/<phone>` on Linux. |
| `--no-backup` | Don't copy to the computer first. Only if you have another full backup. |
| `--no-placeholder` | Don't add the `[Photo removed …]` note to pruned messages. |
| `--no-contacts` | Don't read contact names (show phone numbers instead; works on `scan` and `prune`). |
| `--workers 6` | Parallel jobs on the phone (default `6`; works on `scan` and `prune`). |
| `--download-workers 4` | Parallel backup copies to this computer (default `4`). |
| `--top 15` | How many conversations to list in `scan` (default `15`). |
| `--data-dir DIR` | Global option (before the command): where scans, the size cache and journals go. Default: `~/Library/Application Support/msgprune-adb/data/<phone>` on macOS, `~/.local/share/msgprune-adb/data/<phone>` on Linux. |
| `--device "Pixel 9"` | Global option (`-d` / `--device`, before the command): which phone, if more than one is plugged in (see `./msgprune-adb devices`). |
| `--adb PATH` | Global option (before the command): path to `adb` (default: found automatically). |

Long runs: keep a Mac awake with `caffeinate -i ./msgprune-adb prune …`.

## What Google Messages shows afterwards

Every message keeps its text. msgprune-adb also adds a short note to each pruned message, like
`[Photo removed to save space - 2.3 MB]`.

Google Messages keeps its own copy of your message list and doesn't re-read messages it
already knows about. So **in the app**, a pruned picture will most likely show up as an empty
or "couldn't load" tile next to the text, and the note may not appear. The note is stored in
Android's SMS/MMS store, so it shows up wherever that store is read fresh: backup apps,
exports, and your next phone.

That's the main reason to start with `--limit 5`: see what your phone does before pruning
thousands.

## Clearing RCS photos and videos

RCS media lives inside Google Messages' private storage, which adb can't reach. Use the main
tool, [msgprune](../README.md), for that: it works through Google Messages itself (the way Messages
for Web does) and handles RCS and MMS alike.

## Safety

msgprune-adb changes things on the phone only when you run `prune --apply` and confirm. Then:

- **Text is never a candidate.** Message text and the MMS layout part are always kept. Drafts,
  unsent and failed messages are never touched.
- **Copy first.** Each attachment is copied to your computer and checked (size + SHA-256)
  before removal. If a copy fails, that attachment stays on the phone.
- **One item at a time.** Every change names exactly one attachment or message. There are no
  bulk "delete where…" commands that a mistake could widen.
- **Tests the first change.** The first message is done on its own and verified. If the phone
  silently ignored the change (that's how Android refuses), msgprune-adb stops there.
- **Permission is temporary.** Normally only your default SMS app can change messages.
  msgprune-adb turns on the adb shell's permission (`WRITE_SMS`) for the length of the run, then
  puts back whatever was there before, even if you press Ctrl-C.
- **Journal.** Everything it does is written to `<data-dir>/journals/*.jsonl` as it happens (`~/Library/Application Support/msgprune-adb/data/<phone>/journals/*.jsonl` on macOS, `~/.local/share/msgprune-adb/data/<phone>/journals/*.jsonl` on Linux).

**If you're moving to a new phone:** let the transfer copy everything, prune the *new* phone,
and keep the old phone untouched until you're happy with the result.

## FAQ

**Do I need to root the phone?** No. It uses USB debugging and Android's built-in `content`
tool.

**Will it delete my texts?** No. Only attachments that match your filters are removed. The
text in the same message stays.

**Can I undo it?** The removed files are in your backup folder (by default under `~/Library/Application Support/msgprune-adb/backups/<phone>` on macOS or `~/.local/share/msgprune-adb/backups/<phone>` on Linux), listed in `index.csv`, so you can open
or keep them. Putting them back into the phone isn't automated yet.

**Which phones work?** It uses standard Android commands, so it should work on most Android
phones with USB debugging. It was built for Google Messages on Pixel. Samsung Messages keeps
RCS chats in its own storage too, so the same MMS-only rule applies.

**Windows?** Supported. Install adb (`winget install Google.PlatformTools`) and run
`.\msgprune-adb.cmd doctor`, `.\msgprune-adb.cmd scan`, and `.\msgprune-adb.cmd prune` (or use
`python -m msgprune` with `src` on `PYTHONPATH`). Backups and data go under
`%LOCALAPPDATA%\msgprune-adb\`.

**Where's my data going?** Nowhere. Everything stays between your phone and your computer.
msgprune-adb never connects to the internet.

## How it works under the hood

Everything goes through `adb shell` and Android's own command-line tools:

| Step | Command on the phone |
|---|---|
| List conversations, messages, attachments | `content query --uri content://mms-sms/conversations?simple=true`, `content://mms`, `content://mms/part` |
| Name conversations | `content query --uri content://com.android.contacts/data/phones` |
| Measure each attachment (on the phone, nothing crosses the cable) | `content read --uri content://mms/part/<id> \| wc -c`, several at a time |
| Copy an attachment to the computer | `content read --uri content://mms/part/<id>` |
| Storage numbers per app | `dumpsys diskstats` (Android refreshes it about once a day) |
| Allow writes for the run, then restore | `appops set com.android.shell WRITE_SMS allow` / previous mode |
| Add the note | `content insert --uri content://mms/<message>/part --bind ct:s:text/plain --bind text:s:…` |
| Remove an attachment | `content delete --uri content://mms/part/<id>` |

Every write is checked by reading back, because Android doesn't report refused writes as errors.

## Development

```bash
python3 -m py_compile src/msgprune/*.py tests/*.py tests/fakephone/*.py screenshots/*.py
python3 -m unittest discover -s tests -v      # unit and fake-phone tests, about 30 seconds
```

The tests run the real CLI against a **fake phone**: a stand-in `adb` (`tests/fakephone/adb`)
backed by a SQLite copy of Android's SMS/MMS tables. It behaves like Android where it matters
for safety. For example, writes are silently ignored until the `WRITE_SMS` app-op is allowed,
and there are switches to simulate a phone that refuses.

Try the whole thing without a phone, using the demo phone from the screenshots:

```bash
python3 tests/fakephone/demo.py /tmp/demo-phone
export FAKEPHONE_ROOT=/tmp/demo-phone MSGPRUNE_ADB=$PWD/tests/fakephone/adb \
       FAKEPHONE_MODEL=Pixel_9_Pro FAKEPHONE_SERIAL=DEMO9PRO
./msgprune-adb scan
```

Regenerate the screenshots (needs Google Chrome): `python3 screenshots/make_screenshots.py`.

Issues and pull requests are welcome, especially reports from real phones: model, Android
version, and what Google Messages showed after a `--limit 5` run.

## License

This folder (msgprune-adb) is [MIT](LICENSE). It's an independent project and isn't affiliated with Google.
