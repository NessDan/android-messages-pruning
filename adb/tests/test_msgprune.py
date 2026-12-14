"""Tests: parsers, plus end-to-end runs of the real CLI against a fake phone.

Run from the project folder:   python3 -m unittest discover -s tests -v
"""
import csv
import hashlib
import io
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
PROJECT = os.path.dirname(HERE)
SRC = os.path.join(PROJECT, "src")
FAKE_ADB = os.path.join(HERE, "fakephone", "adb")
sys.path.insert(0, SRC)
sys.path.insert(0, os.path.join(HERE, "fakephone"))

import fixture  # noqa: E402
from msgprune import __main__ as climod  # noqa: E402
from msgprune import adb as adbmod  # noqa: E402
from msgprune import util  # noqa: E402
from msgprune.inventory import Part, category  # noqa: E402
from msgprune.selection import placeholder_text  # noqa: E402

TEXT_TYPES = ("text/plain", "application/smil")


class ParserTests(unittest.TestCase):
    def test_basic_and_null(self):
        out = "Row: 0 _id=1, mid=2, ct=image/jpeg, name=NULL\nRow: 1 _id=3, mid=2, ct=text/plain, name=a.txt\n"
        rows = adbmod.parse_query_output(out, ["_id", "mid", "ct", "name"])
        self.assertEqual(rows, [
            {"_id": "1", "mid": "2", "ct": "image/jpeg", "name": None},
            {"_id": "3", "mid": "2", "ct": "text/plain", "name": "a.txt"},
        ])

    def test_commas_and_newlines_in_last_column(self):
        out = "Row: 0 _id=7, name=photo, beach, mid=1.jpg\nsecond line\nRow: 1 _id=8, name=x\n"
        rows = adbmod.parse_query_output(out, ["_id", "name"])
        self.assertEqual(rows[0]["name"], "photo, beach, mid=1.jpg\nsecond line")
        self.assertEqual(rows[1], {"_id": "8", "name": "x"})

    def test_commas_in_middle_column(self):
        out = "Row: 0 _id=7, cl=a, b.jpg, name=z\n"
        self.assertEqual(adbmod.parse_query_output(out, ["_id", "cl", "name"])[0]["cl"], "a, b.jpg")

    def test_empty(self):
        self.assertEqual(adbmod.parse_query_output("No result found.\n", ["_id"]), [])
        self.assertEqual(adbmod.parse_query_output("", ["_id"]), [])

    def test_unexpected_output_raises(self):
        with self.assertRaises(adbmod.QueryParseError):
            adbmod.parse_query_output("Row: 0 foo=1\n", ["_id"])


class UtilTests(unittest.TestCase):
    def test_sizes(self):
        self.assertEqual(util.parse_size("100KB"), 100_000)
        self.assertEqual(util.parse_size("1.5 gb"), 1_500_000_000)
        self.assertEqual(util.parse_size("2MiB"), 2 * 1024 * 1024)
        self.assertEqual(util.parse_size("512"), 512)
        with self.assertRaises(ValueError):
            util.parse_size("lots")
        self.assertEqual(util.fmt_size(2_340_000), "2.3 MB")
        self.assertEqual(util.fmt_size(999), "999 B")

    def test_cutoff(self):
        import datetime as dt
        now = dt.datetime(2026, 11, 25)
        self.assertEqual(util.parse_cutoff("90d", now), now - dt.timedelta(days=90))
        self.assertEqual(util.parse_cutoff("2y", now), now - dt.timedelta(days=730))
        self.assertEqual(util.parse_cutoff("2023-01-31", now), dt.datetime(2023, 1, 31))
        with self.assertRaises(ValueError):
            util.parse_cutoff("6m", now)  # minutes or months? refuse to guess

    def test_categories_and_placeholder(self):
        self.assertEqual(category("text/plain"), "text")
        self.assertEqual(category("application/smil"), "text")
        self.assertEqual(category("text/x-vCard"), "other")
        self.assertEqual(category("image/jpeg; name=x"), "image")
        one = [Part(1, 1, "image/jpeg", None, None, 2_300_000)]
        self.assertEqual(placeholder_text(one), "[Photo removed to save space - 2.3 MB]")
        many = one + [Part(2, 1, "image/png", None, None, 1_000_000), Part(3, 1, "video/mp4", None, None, 7_000_000)]
        self.assertEqual(placeholder_text(many), "[2 photos and 1 video removed to save space - 10.3 MB]")
        self.assertNotIn(":", placeholder_text(many))  # `content --bind` splits on colons

    def test_default_app_dir_across_platforms(self):
        with mock.patch.object(climod.sys, "platform", "darwin"):
            with mock.patch.dict(os.environ, {"HOME": "/Users/tester", "USERPROFILE": "/Users/tester"}, clear=True):
                self.assertEqual(
                    climod.default_app_dir(),
                    os.path.join("/Users/tester", "Library", "Application Support", "msgprune-adb"),
                )
        with mock.patch.object(climod.sys, "platform", "linux"):
            with mock.patch.dict(os.environ, {"HOME": "/home/tester", "USERPROFILE": "/home/tester", "XDG_DATA_HOME": "/xdg/data"}, clear=True):
                self.assertEqual(climod.default_app_dir(), os.path.join("/xdg/data", "msgprune-adb"))
            with mock.patch.dict(os.environ, {"HOME": "/home/tester", "USERPROFILE": "/home/tester"}, clear=True):
                self.assertEqual(
                    climod.default_app_dir(),
                    os.path.join("/home/tester", ".local", "share", "msgprune-adb"),
                )
        with mock.patch.object(climod.sys, "platform", "win32"):
            with mock.patch.dict(os.environ, {"LOCALAPPDATA": r"C:\Users\t\AppData\Local", "APPDATA": r"C:\Users\t\AppData\Roaming"}, clear=True):
                self.assertEqual(climod.default_app_dir(), os.path.join(r"C:\Users\t\AppData\Local", "msgprune-adb"))
            with mock.patch.dict(os.environ, {"APPDATA": r"C:\Users\t\AppData\Roaming"}, clear=True):
                self.assertEqual(climod.default_app_dir(), os.path.join(r"C:\Users\t\AppData\Roaming", "msgprune-adb"))
            with mock.patch.dict(os.environ, {"HOME": "/home/winuser", "USERPROFILE": "/home/winuser"}, clear=True):
                self.assertEqual(climod.default_app_dir(), os.path.join("/home/winuser", "msgprune-adb"))


class AdbCrossPlatformTests(unittest.TestCase):
    def test_push_text_writes_lf_only(self):
        dev = adbmod.Device("adb", "SER1", "Pixel")
        pushed: list[tuple[str, bytes]] = []

        def fake_push(local: str, remote: str) -> None:
            with open(local, "rb") as fh:
                pushed.append((remote, fh.read()))

        with mock.patch.object(dev, "shell", return_value=""), mock.patch.object(dev, "push", side_effect=fake_push):
            remote = dev.push_text("10\n20\n30\n", "sizes_ids_0.txt")

        self.assertEqual(remote, f"{adbmod.REMOTE_DIR}/sizes_ids_0.txt")
        self.assertEqual(len(pushed), 1)
        raw = pushed[0][1]
        self.assertNotIn(b"\r\n", raw)
        self.assertEqual(raw, b"10\n20\n30\n")

    def test_run_parallel_writes_lf_only_scripts(self):
        dev = adbmod.Device("adb", "SER1", "Pixel")
        pushed: dict[str, bytes] = {}

        def fake_push(local: str, remote: str) -> None:
            with open(local, "rb") as fh:
                pushed[remote] = fh.read()

        fake_proc = mock.Mock()
        fake_proc.stdout = io.BytesIO(b"R 1 123\nR 2 456\n")
        fake_proc.wait.return_value = 0
        lines: list[str] = []

        with (
            mock.patch.object(dev, "shell", return_value=""),
            mock.patch.object(dev, "push", side_effect=fake_push),
            mock.patch.object(adbmod.subprocess, "Popen", return_value=fake_proc),
        ):
            stray = dev.run_parallel(["echo a\necho b\n", "echo c\n"], lines.append, tag="t")

        self.assertEqual(stray, [])
        self.assertEqual(lines, ["R 1 123", "R 2 456"])
        expected_remotes = {
            f"{adbmod.REMOTE_DIR}/t_w0.sh",
            f"{adbmod.REMOTE_DIR}/t_w1.sh",
            f"{adbmod.REMOTE_DIR}/t_main.sh",
        }
        self.assertEqual(set(pushed), expected_remotes)
        for remote, raw in pushed.items():
            self.assertIn(b"\n", raw, f"expected LF in {remote}")
            self.assertNotIn(b"\r\n", raw, f"unexpected CRLF in {remote}")

    def test_find_adb_windows_discovery_and_install_hints(self):
        with tempfile.TemporaryDirectory(prefix="msgprune-winadb-") as tmp:
            # 1. %LOCALAPPDATA%\Android\Sdk\platform-tools\adb.exe (no POSIX X_OK bit)
            local_dir = os.path.join(tmp, "local")
            local_adb = os.path.join(local_dir, "Android", "Sdk", "platform-tools", "adb.exe")
            os.makedirs(os.path.dirname(local_adb), exist_ok=True)
            with open(local_adb, "wb") as fh:
                fh.write(b"MZ")
            os.chmod(local_adb, 0o644)

            with (
                mock.patch.object(adbmod.os, "name", "nt"),
                mock.patch.object(adbmod.sys, "platform", "win32"),
                mock.patch.object(adbmod.shutil, "which", return_value=None),
                mock.patch.object(adbmod, "_COMMON_ADB_PATHS", []),
                mock.patch.dict(os.environ, {"LOCALAPPDATA": local_dir, "USERPROFILE": os.path.join(tmp, "u1")}, clear=True),
            ):
                self.assertEqual(adbmod.find_adb(), local_adb)

            # 2. %USERPROFILE%\AppData\Local\Android\Sdk\platform-tools\adb.exe
            user_dir = os.path.join(tmp, "user2")
            user_adb = os.path.join(user_dir, "AppData", "Local", "Android", "Sdk", "platform-tools", "adb.exe")
            os.makedirs(os.path.dirname(user_adb), exist_ok=True)
            with open(user_adb, "wb") as fh:
                fh.write(b"MZ")

            with (
                mock.patch.object(adbmod.os, "name", "nt"),
                mock.patch.object(adbmod.sys, "platform", "win32"),
                mock.patch.object(adbmod.shutil, "which", return_value=None),
                mock.patch.object(adbmod, "_COMMON_ADB_PATHS", []),
                mock.patch.dict(os.environ, {"USERPROFILE": user_dir}, clear=True),
            ):
                self.assertEqual(adbmod.find_adb(), user_adb)

            # 3. %USERPROFILE%\Downloads\platform-tools*\platform-tools\adb.exe glob
            user_dl = os.path.join(tmp, "user3")
            dl_adb = os.path.join(user_dl, "Downloads", "platform-tools-latest", "platform-tools", "adb.exe")
            os.makedirs(os.path.dirname(dl_adb), exist_ok=True)
            with open(dl_adb, "wb") as fh:
                fh.write(b"MZ")

            with (
                mock.patch.object(adbmod.os, "name", "nt"),
                mock.patch.object(adbmod.sys, "platform", "win32"),
                mock.patch.object(adbmod.shutil, "which", return_value=None),
                mock.patch.object(adbmod, "_COMMON_ADB_PATHS", []),
                mock.patch.dict(os.environ, {"USERPROFILE": user_dl}, clear=True),
            ):
                self.assertEqual(adbmod.find_adb(), dl_adb)

            # 4. Explicit .cmd wrapper accepted on Windows without POSIX os.X_OK
            cmd_adb = os.path.join(tmp, "adb.cmd")
            with open(cmd_adb, "w", encoding="utf-8") as fh:
                fh.write("@echo off\n")
            os.chmod(cmd_adb, 0o644)

            with (
                mock.patch.object(adbmod.os, "name", "nt"),
                mock.patch.object(adbmod.os, "access", return_value=False),
                mock.patch.object(adbmod.shutil, "which", return_value=None),
                mock.patch.object(adbmod, "_COMMON_ADB_PATHS", []),
            ):
                self.assertEqual(adbmod.find_adb(cmd_adb), cmd_adb)

            # 5. OS-appropriate install instructions when missing
            empty_env = {"USERPROFILE": os.path.join(tmp, "empty"), "HOME": os.path.join(tmp, "empty")}
            for os_name, plat, expected in (
                ("nt", "win32", "winget install Google.PlatformTools"),
                ("posix", "darwin", "brew install --cask android-platform-tools"),
                ("posix", "linux", "sudo apt install adb"),
            ):
                with (
                    mock.patch.object(adbmod.os, "name", os_name),
                    mock.patch.object(adbmod.sys, "platform", plat),
                    mock.patch.object(adbmod.os.path, "isfile", return_value=False),
                    mock.patch.object(adbmod.shutil, "which", return_value=None),
                    mock.patch.object(adbmod, "_COMMON_ADB_PATHS", []),
                    mock.patch.dict(os.environ, empty_env, clear=True),
                ):
                    with self.assertRaises(adbmod.AdbError) as ctx:
                        adbmod.find_adb()
                    self.assertIn(expected, str(ctx.exception))


class FakePhoneCase(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="msgprune-test-")
        self.root = os.path.join(self.tmp, "phone")
        fixture.build(self.root)
        self.data = os.path.join(self.tmp, "data")
        self.backups = os.path.join(self.tmp, "backups")
        self.env = dict(os.environ, FAKEPHONE_ROOT=self.root, MSGPRUNE_ADB=FAKE_ADB, PYTHONPATH=SRC)
        self.before = self.snapshot()

    def tearDown(self):
        shutil.rmtree(self.tmp, ignore_errors=True)

    def cli(self, *args, **env):
        cp = subprocess.run([sys.executable, "-m", "msgprune", "--data-dir", self.data, *args],
                            env=dict(self.env, **env), capture_output=True, text=True, timeout=300,
                            stdin=subprocess.DEVNULL)
        return cp.returncode, cp.stdout, cp.stderr

    def db(self):
        return sqlite3.connect(os.path.join(self.root, "telephony.db"))

    def snapshot(self):
        """part rows + sha256 of each attachment file."""
        con = self.db()
        rows = {}
        for r in con.execute("SELECT _id, mid, ct, cl, text, _data FROM part"):
            digest = None
            if r[5] and os.path.exists(r[5]):
                with open(r[5], "rb") as fh:
                    digest = hashlib.sha256(fh.read()).hexdigest()
            rows[r[0]] = {"mid": r[1], "ct": r[2], "cl": r[3], "text": r[4], "data": r[5], "sha": digest,
                          "size": os.path.getsize(r[5]) if r[5] and os.path.exists(r[5]) else None}
        con.close()
        return rows

    def expected_targets(self, min_size=100_000, before_day=None, threads=None, types=None):
        con = self.db()
        boxes = {r[0]: (r[1], r[2], r[3]) for r in con.execute("SELECT _id, msg_box, thread_id, date FROM pdu")}
        con.close()
        out = set()
        for pid, p in self.before.items():
            box, thread, date = boxes[p["mid"]]
            if box not in (1, 2) or p["ct"] in TEXT_TYPES or not p["size"] or p["size"] < min_size:
                continue
            if before_day and date >= fixture.ts(before_day) - 12 * 3600:
                continue
            if threads and thread not in threads:
                continue
            if types and category(p["ct"]) not in types:
                continue
            out.add(pid)
        return out

    def appops_state(self):
        try:
            with open(os.path.join(self.root, "state.json")) as fh:
                return json.load(fh)["appops"]
        except OSError:
            return {}

    def assert_text_untouched(self, after):
        for pid, p in self.before.items():
            if p["ct"] in TEXT_TYPES:
                self.assertIn(pid, after, f"text part {pid} disappeared")
                self.assertEqual(after[pid]["text"], p["text"])


class EndToEndTests(FakePhoneCase):
    def test_devices_and_doctor(self):
        rc, out, err = self.cli("devices")
        self.assertEqual(rc, 0, err)
        self.assertIn("Pixel 11 Pro", out)
        rc, out, err = self.cli("doctor")
        self.assertEqual(rc, 0, out + err)
        self.assertIn("Can read the MMS attachments store", out)
        self.assertIn("Default SMS app: Google Messages", out)

    def test_no_phone(self):
        rc, out, err = self.cli("scan", FAKEPHONE_STATE="none")
        self.assertEqual(rc, 1)
        self.assertIn("USB debugging", err)
        rc, out, err = self.cli("scan", FAKEPHONE_STATE="unauthorized")
        self.assertIn("Allow USB debugging", err)

    def test_scan(self):
        rc, out, err = self.cli("scan")
        self.assertEqual(rc, 0, out + err)
        self.assertIn("Google Messages app storage", out)
        self.assertIn("64.4 GB", out)
        self.assertIn("Alex, Jr.", out)
        self.assertIn("Mom, Dad, Sis", out)
        self.assertIn("couldn't be measured", out)
        scans = [f for f in os.listdir(self.data) if f.endswith(".json") and f.startswith("scan-")]
        with open(os.path.join(self.data, scans[0])) as fh:
            data = json.load(fh)
        est = {e["min_size"]: e for e in data["prune_estimates"]}
        expected = self.expected_targets(100_000)
        self.assertEqual(est[100_000]["count"], len(expected))
        self.assertEqual(est[100_000]["bytes"], sum(self.before[p]["size"] for p in expected))
        self.assertEqual(self.snapshot(), self.before, "scan must not change anything")
        self.assertFalse(os.path.exists(os.path.join(self.root, "data/local/tmp/msgprune")))
        # second scan uses the size cache
        rc, out2, err = self.cli("scan")
        self.assertEqual(rc, 0)
        self.assertNotIn("Measuring attachment sizes", err)

    def test_preview_changes_nothing(self):
        rc, out, err = self.cli("prune")
        self.assertEqual(rc, 0, out + err)
        self.assertIn("PRUNE PREVIEW", out)
        self.assertIn("Nothing has been changed", out)
        self.assertEqual(self.snapshot(), self.before)
        self.assertFalse(os.path.exists(self.backups))

    def test_apply_full_run(self):
        expected = self.expected_targets()
        rc, out, err = self.cli("prune", "--apply", "--yes", "--backup-dir", self.backups)
        self.assertEqual(rc, 0, out + err)
        after = self.snapshot()
        # 1. exactly the expected attachments are gone, files included
        gone = set(self.before) - set(after)
        self.assertEqual(gone, expected)
        for pid in expected:
            self.assertFalse(os.path.exists(self.before[pid]["data"]))
        # 2. all text survives; everything not targeted is byte-identical (draft included)
        self.assert_text_untouched(after)
        for pid, p in self.before.items():
            if pid not in expected:
                self.assertEqual(after[pid]["sha"], p["sha"])
        # 3. one placeholder per pruned message, describing what was removed
        new = {pid: p for pid, p in after.items() if pid not in self.before}
        pruned_mids = {self.before[pid]["mid"] for pid in expected}
        self.assertEqual(sorted(p["mid"] for p in new.values()), sorted(pruned_mids))
        texts = {p["mid"]: p["text"] for p in new.values()}
        self.assertTrue(all(p["ct"] == "text/plain" for p in new.values()))
        self.assertEqual(texts[7], f"[2 photos removed to save space - {util.fmt_size(2_150_000)}]")
        self.assertEqual(texts[3], "[Video removed to save space - 3.5 MB]")
        # 4. backups are byte-identical and indexed
        with open(os.path.join(self.backups, "index.csv"), newline="") as fh:
            index = {int(r["part_id"]): r for r in csv.DictReader(fh)}
        self.assertEqual(set(index), expected)
        for pid, row in index.items():
            with open(os.path.join(self.backups, row["file"]), "rb") as fh:
                self.assertEqual(hashlib.sha256(fh.read()).hexdigest(), self.before[pid]["sha"])
        self.assertTrue(any("Mom [1]" in r["file"] for r in index.values()))
        # 5. permission put back, phone temp files cleaned, journal written
        self.assertEqual(self.appops_state(), {})
        self.assertFalse(os.path.exists(os.path.join(self.root, "data/local/tmp/msgprune")))
        journals = os.listdir(os.path.join(self.data, "journals"))
        with open(os.path.join(self.data, "journals", journals[0])) as fh:
            events = [json.loads(line) for line in fh]
        self.assertEqual(events[-1]["event"], "run_end")
        self.assertEqual(events[-1]["deleted"], len(expected))
        self.assertIn(f"Removed {len(expected)} attachments", out)
        # 6. running again finds nothing left and adds no duplicate notes
        rc, out, err = self.cli("prune", "--apply", "--yes", "--backup-dir", self.backups)
        self.assertEqual(rc, 0, out + err)
        self.assertIn("Nothing to do", out)
        self.assertEqual(self.snapshot(), after)

    def test_phone_ignores_writes(self):
        rc, out, err = self.cli("prune", "--apply", "--yes", "--backup-dir", self.backups,
                                FAKEPHONE_IGNORE_APPOPS="1")
        self.assertEqual(rc, 2, out + err)
        self.assertIn("didn't accept the change on the first message", err)
        self.assertEqual(self.snapshot(), self.before)
        self.assertEqual(self.appops_state(), {})

    def test_uid_mode_fallback(self):
        rc, out, err = self.cli("prune", "--apply", "--yes", "--no-backup", FAKEPHONE_NEEDS_UID_MODE="1")
        self.assertEqual(rc, 0, out + err)
        self.assertEqual(set(self.before) - set(self.snapshot()), self.expected_targets())
        self.assertEqual(self.appops_state(), {})

    def test_limit_takes_oldest_whole_message(self):
        rc, out, err = self.cli("prune", "--apply", "--yes", "--limit", "1", "--no-backup")
        self.assertEqual(rc, 0, out + err)
        gone = set(self.before) - set(self.snapshot())
        # message 1 (2016-03-01 photo) is the oldest eligible one; the 2015 draft never is
        self.assertEqual(gone, {pid for pid in self.expected_targets() if self.before[pid]["mid"] == 1})

    def test_filters(self):
        rc, out, err = self.cli("prune", "--apply", "--yes", "--no-backup", "--skip", "Mom",
                                "--older-than", "2024-01-15", "--types", "image,video")
        self.assertEqual(rc, 0, out + err)
        gone = set(self.before) - set(self.snapshot())
        # thread 1 is "Mom"; thread 2 "Mom, Dad, Sis" also matches "Mom", so only threads 3 and 4 qualify
        self.assertEqual(gone, self.expected_targets(before_day="2024-01-15", threads={3, 4},
                                                     types={"image", "video"}))

    def test_only_by_number_without_placeholder(self):
        rc, out, err = self.cli("prune", "--apply", "--yes", "--no-backup", "--no-placeholder",
                                "--only", "555.123.0005")
        self.assertEqual(rc, 0, out + err)
        after = self.snapshot()
        self.assertEqual(set(self.before) - set(after), self.expected_targets(threads={4}))
        self.assertEqual(set(after) - set(self.before), set(), "no placeholder notes expected")

    def test_default_dirs_are_user_scoped_and_never_pollute_cwd_or_repo(self):
        home = os.path.join(self.tmp, "home")
        xdg = os.path.join(self.tmp, "xdg-data")
        cwd = os.path.join(self.tmp, "cwd")
        os.makedirs(home, exist_ok=True)
        os.makedirs(cwd, exist_ok=True)
        env = dict(self.env, HOME=home, XDG_DATA_HOME=xdg)
        for cmd in (["doctor"], ["scan"], ["prune", "--only", "Mom", "--limit", "1", "--apply", "--yes"]):
            cp = subprocess.run([sys.executable, "-m", "msgprune", *cmd],
                                cwd=cwd, env=env, capture_output=True, text=True, timeout=300,
                                stdin=subprocess.DEVNULL)
            self.assertEqual(cp.returncode, 0, cp.stdout + cp.stderr)
        for root_dir in (PROJECT, cwd):
            self.assertFalse(os.path.exists(os.path.join(root_dir, "data")), f"stray data/ in {root_dir}")
            self.assertFalse(os.path.exists(os.path.join(root_dir, "backups")), f"stray backups/ in {root_dir}")
        app_root = os.path.join(home, "Library", "Application Support", "msgprune-adb") if sys.platform == "darwin" else os.path.join(xdg, "msgprune-adb")
        found = []
        for _r, _d, files in os.walk(app_root):
            found.extend(files)
        self.assertIn("attachment-sizes.json", found)
        self.assertIn("index.csv", found)
        self.assertTrue(any(f.startswith("scan-") and f.endswith(".json") for f in found))


class BackupSpaceTests(FakePhoneCase):
    def test_refuses_when_mac_is_nearly_full(self):
        os.environ["FAKEPHONE_ROOT"] = self.root
        from msgprune import inventory, prune
        dev = adbmod.Device(FAKE_ADB, "FAKE11PRO", "Pixel 11 Pro")
        inv = inventory.gather(dev, self.data, quiet=True)
        parts = [p for p in inv.parts() if p.category != "text" and p.size]
        store = prune.BackupStore(self.backups)
        journal = prune.Journal(os.path.join(self.data, "j.jsonl"))
        fake_usage = mock.Mock(free=prune.MIN_FREE_AFTER_BACKUP + 1000)
        with mock.patch("msgprune.prune.shutil.disk_usage", return_value=fake_usage):
            with self.assertRaises(prune.PruneAborted) as ctx:
                prune.backup_all(dev, inv, parts, store, 2, journal)
        self.assertIn("Not enough space", str(ctx.exception))
        journal.close()

    def test_fetch_one_handles_oserror_and_cleans_partial(self):
        os.environ["FAKEPHONE_ROOT"] = self.root
        from msgprune import inventory, prune
        dev = adbmod.Device(FAKE_ADB, "FAKE11PRO", "Pixel 11 Pro")
        inv = inventory.gather(dev, self.data, quiet=True)
        part = next(p for p in inv.parts() if p.category != "text" and p.size)
        store = prune.BackupStore(self.backups)
        target = os.path.join(store.root, prune.backup_relpath(inv, part))
        partial = target + ".partial"
        with mock.patch("msgprune.prune.os.replace", side_effect=OSError("read-only filesystem")):
            got_p, row, err = prune._fetch_one(dev, inv, store, part)
        self.assertEqual(got_p.id, part.id)
        self.assertIsNone(row)
        self.assertIn("read-only filesystem", err)
        self.assertFalse(os.path.exists(partial), "stale .partial must be removed on OSError")

    def test_unwritable_backup_dir_exits_cleanly_without_traceback(self):
        os.makedirs(self.backups, exist_ok=True)
        os.chmod(self.backups, 0o500)
        try:
            rc, out, err = self.cli(
                "prune", "--only", "Mom", "--limit", "1",
                "--apply", "--yes", "--backup-dir", self.backups,
            )
        finally:
            os.chmod(self.backups, 0o700)
        if hasattr(os, "geteuid") and os.geteuid() != 0:
            self.assertEqual(rc, 1, out + err)
            self.assertNotIn("Traceback", err)
            self.assertIn("couldn't be copied", out)

    def test_truncated_index_csv_does_not_crash_has_good_copy(self):
        os.makedirs(self.backups, exist_ok=True)
        index_path = os.path.join(self.backups, "index.csv")
        # Row 1 missing file & sha256 columns (DictReader gives file=None); Row 2 has blank file.
        with open(index_path, "w", newline="", encoding="utf-8") as fh:
            fh.write("part_id,message_id,conversation,date,direction,type,size,sha256,file\n")
            fh.write("2,1,Mom,2016-03-01 12:00:00,received,image/jpeg,250000\n")
            fh.write("3,2,Mom,2016-03-02 12:00:00,received,image/jpeg,300000,,   \n")
        from msgprune import prune
        store = prune.BackupStore(self.backups)
        self.assertFalse(store.has_good_copy(Part(2, 1, "image/jpeg", None, None, 250000)))
        self.assertFalse(store.has_good_copy(Part(3, 2, "image/jpeg", None, None, 300000)))
        rc, out, err = self.cli(
            "prune", "--only", "Mom", "--limit", "1",
            "--apply", "--yes", "--backup-dir", self.backups,
        )
        self.assertEqual(rc, 0, out + err)

    def test_negative_top_and_limit_rejected_and_top_zero_omits_table(self):
        rc_top, out_top, err_top = self.cli("scan", "--top", "-1")
        self.assertEqual(rc_top, 2, out_top + err_top)
        self.assertIn("must be 0 or greater", err_top)

        rc_lim, out_lim, err_lim = self.cli("prune", "--limit", "-1")
        self.assertEqual(rc_lim, 2, out_lim + err_lim)
        self.assertIn("must be 0 or greater", err_lim)

        rc_zero, out_zero, err_zero = self.cli("scan", "--top", "0")
        self.assertEqual(rc_zero, 0, out_zero + err_zero)
        self.assertNotIn("Biggest conversations by MMS attachments", out_zero)

    def test_backup_dir_unwritable_parent_raises_and_exits_cleanly(self):
        from msgprune import prune
        with mock.patch("msgprune.prune.os.makedirs", side_effect=PermissionError(13, "Permission denied")):
            with self.assertRaises(prune.PruneAborted) as ctx:
                prune.BackupStore(os.path.join(self.tmp, "nope", "sub"))
        self.assertIn("Cannot prepare backup folder", str(ctx.exception))

        parent = os.path.join(self.tmp, "b_parent")
        os.makedirs(parent, exist_ok=True)
        os.chmod(parent, 0o500)
        try:
            rc, out, err = self.cli(
                "prune", "--only", "Mom", "--limit", "1",
                "--apply", "--yes", "--backup-dir", os.path.join(parent, "sub"),
            )
        finally:
            os.chmod(parent, 0o700)
        if hasattr(os, "geteuid") and os.geteuid() != 0:
            self.assertEqual(rc, 2, out + err)
            self.assertNotIn("Traceback", err)
            self.assertIn("Cannot prepare backup folder", err)
            self.assertEqual(self.snapshot(), self.before)

    def test_backup_dir_regular_file_exits_cleanly_without_traceback(self):
        reg_file = os.path.join(self.tmp, "backup-as-file")
        with open(reg_file, "w", encoding="utf-8") as fh:
            fh.write("not a directory")
        rc, out, err = self.cli(
            "prune", "--only", "Mom", "--limit", "1",
            "--apply", "--yes", "--backup-dir", reg_file,
        )
        self.assertEqual(rc, 2, out + err)
        self.assertNotIn("Traceback", err)
        self.assertIn("Cannot prepare backup folder", err)
        self.assertEqual(self.snapshot(), self.before)

    def test_corrupt_nul_index_csv_exits_cleanly_without_traceback(self):
        os.makedirs(self.backups, exist_ok=True)
        with open(os.path.join(self.backups, "index.csv"), "wb") as fh:
            fh.write(b"part_id,file\n1,\x00bad\n")
        from msgprune import prune
        with self.assertRaises(prune.PruneAborted) as ctx:
            prune.BackupStore(self.backups)
        self.assertIn("Cannot prepare backup folder", str(ctx.exception))

        rc, out, err = self.cli(
            "prune", "--only", "Mom", "--limit", "1",
            "--apply", "--yes", "--backup-dir", self.backups,
        )
        self.assertEqual(rc, 2, out + err)
        self.assertNotIn("Traceback", err)
        self.assertIn("Cannot prepare backup folder", err)
        self.assertEqual(self.snapshot(), self.before)

    def test_readonly_index_csv_records_backup_failed_and_keeps_phone_attachment(self):
        os.environ["FAKEPHONE_ROOT"] = self.root
        from msgprune import inventory, prune
        dev = adbmod.Device(FAKE_ADB, "FAKE11PRO", "Pixel 11 Pro")
        inv = inventory.gather(dev, self.data, quiet=True)
        parts = [p for p in inv.parts() if p.category != "text" and p.size][:1]
        store = prune.BackupStore(self.backups)
        journal = prune.Journal(os.path.join(self.data, "j_ro.jsonl"))
        with mock.patch.object(store, "record", side_effect=PermissionError(13, "Permission denied")):
            ok, failed = prune.backup_all(dev, inv, parts, store, 1, journal)
        journal.close()
        self.assertEqual(ok, set())
        self.assertEqual(len(failed), 1)
        self.assertEqual(failed[0][0].id, parts[0].id)

        with mock.patch("msgprune.prune.shutil.disk_usage", side_effect=OSError("statvfs failed")):
            j2 = prune.Journal(os.path.join(self.data, "j_du.jsonl"))
            try:
                with self.assertRaises(prune.PruneAborted) as ctx:
                    prune.backup_all(dev, inv, parts, store, 1, j2)
                self.assertIn("Cannot check free space", str(ctx.exception))
            finally:
                j2.close()

        index_path = os.path.join(self.backups, "index.csv")
        with open(index_path, "w", newline="", encoding="utf-8") as fh:
            fh.write(",".join(prune.INDEX_FIELDS) + "\n")
        os.chmod(index_path, 0o400)
        try:
            rc, out, err = self.cli(
                "prune", "--only", "Mom", "--limit", "1",
                "--apply", "--yes", "--backup-dir", self.backups,
            )
        finally:
            os.chmod(index_path, 0o600)
        if hasattr(os, "geteuid") and os.geteuid() != 0:
            self.assertEqual(rc, 1, out + err)
            self.assertNotIn("Traceback", err)
            self.assertIn("couldn't be copied", out)
            self.assertEqual(self.snapshot(), self.before, "attachment must stay on the phone")

    def test_unwritable_data_dir_scan_and_prune_exit_cleanly_without_traceback(self):
        parent = os.path.join(self.tmp, "d_parent")
        os.makedirs(parent, exist_ok=True)
        bad_data_dir = os.path.join(parent, "sub")
        os.chmod(parent, 0o500)
        try:
            for cmd in (["scan"], ["prune", "--only", "Mom", "--limit", "1"]):
                cp = subprocess.run(
                    [sys.executable, "-m", "msgprune", "--data-dir", bad_data_dir, *cmd],
                    env=self.env, capture_output=True, text=True, timeout=300,
                    stdin=subprocess.DEVNULL,
                )
                if hasattr(os, "geteuid") and os.geteuid() != 0:
                    self.assertEqual(cp.returncode, 1, cp.stdout + cp.stderr)
                    self.assertNotIn("Traceback", cp.stderr)
                    self.assertIn("Cannot write to data directory", cp.stderr)
        finally:
            os.chmod(parent, 0o700)

        reg_file = os.path.join(self.tmp, "data-as-file")
        with open(reg_file, "w", encoding="utf-8") as fh:
            fh.write("not a dir")
        cp_file = subprocess.run(
            [sys.executable, "-m", "msgprune", "--data-dir", reg_file, "scan"],
            env=self.env, capture_output=True, text=True, timeout=300,
            stdin=subprocess.DEVNULL,
        )
        self.assertEqual(cp_file.returncode, 1, cp_file.stdout + cp_file.stderr)
        self.assertNotIn("Traceback", cp_file.stderr)
        self.assertIn("Cannot write to data directory", cp_file.stderr)

    def test_load_size_cache_rejects_non_dict_and_invalid_utf8(self):
        from msgprune import inventory
        os.makedirs(self.data, exist_ok=True)
        cache_path = os.path.join(self.data, "attachment-sizes.json")
        for raw in (b"[]", b"123", b'"str"', b"null", b"\xff\xfe{bad-utf8"):
            with open(cache_path, "wb") as fh:
                fh.write(raw)
            self.assertEqual(inventory.load_size_cache(self.data), {})

    def test_malformed_size_cache_scan_and_prune_recover_cleanly(self):
        os.makedirs(self.data, exist_ok=True)
        cache_path = os.path.join(self.data, "attachment-sizes.json")
        sample_pid = next(
            pid for pid, p in self.before.items()
            if p["mid"] == 1 and p["ct"] == "image/jpeg"
        )
        sample = self.before[sample_pid]
        sample_mid, sample_ct, sample_size = sample["mid"], sample["ct"], sample["size"]
        expected_total = sum(p["size"] or 0 for p in self.before.values() if p["ct"] not in TEXT_TYPES)
        expected_100k = self.expected_targets(100_000)
        expected_100k_bytes = sum(self.before[p]["size"] for p in expected_100k)

        malformed_cases = [
            ("top_level_list", []),
            ("int_entry", {str(sample_pid): 123}),
            ("short_list_entry", {str(sample_pid): [sample_mid]}),
            ("dict_entry", {str(sample_pid): {"0": sample_mid}}),
            ("str_size_entry", {str(sample_pid): [sample_mid, sample_ct, "bad"]}),
            ("bool_size_entry", {str(sample_pid): [sample_mid, sample_ct, True]}),
            ("bool_mid_entry", {str(sample_pid): [True, sample_ct, 123]}),
            ("negative_size_entry", {str(sample_pid): [sample_mid, sample_ct, -5]}),
        ]

        for label, payload in malformed_cases:
            with self.subTest(case=label, cmd="scan"):
                for f in os.listdir(self.data):
                    if f.startswith("scan-"):
                        os.unlink(os.path.join(self.data, f))
                with open(cache_path, "w", encoding="utf-8") as fh:
                    json.dump(payload, fh)
                rc, out, err = self.cli("scan")
                self.assertEqual(rc, 0, out + err)
                self.assertNotIn("Traceback", out + err)
                self.assertIn(util.fmt_size(expected_total), out)
                scans = [f for f in os.listdir(self.data) if f.startswith("scan-") and f.endswith(".json")]
                self.assertEqual(len(scans), 1)
                with open(os.path.join(self.data, scans[0]), encoding="utf-8") as fh:
                    scan_data = json.load(fh)
                self.assertEqual(sum(v["bytes"] for v in scan_data["by_type"].values()), expected_total)
                est = {e["min_size"]: e for e in scan_data["prune_estimates"]}
                self.assertEqual(est[100_000]["bytes"], expected_100k_bytes)
                with open(cache_path, encoding="utf-8") as fh:
                    repaired = json.load(fh)
                self.assertIsInstance(repaired, dict)
                self.assertEqual(repaired.get(str(sample_pid)), [sample_mid, sample_ct, sample_size])

            with self.subTest(case=label, cmd="prune_preview"):
                with open(cache_path, "w", encoding="utf-8") as fh:
                    json.dump(payload, fh)
                rc, out, err = self.cli("prune", "--only", "Mom", "--limit", "1")
                self.assertEqual(rc, 0, out + err)
                self.assertNotIn("Traceback", out + err)
                self.assertIn("PRUNE PREVIEW", out)
                self.assertIn(util.fmt_size(sample_size), out)
                with open(cache_path, encoding="utf-8") as fh:
                    repaired = json.load(fh)
                self.assertIsInstance(repaired, dict)
                self.assertEqual(repaired.get(str(sample_pid)), [sample_mid, sample_ct, sample_size])

        with open(cache_path, "w", encoding="utf-8") as fh:
            json.dump({str(sample_pid): [sample_mid, sample_ct, True]}, fh)
        rc, out, err = self.cli("prune", "--only", "Mom", "--limit", "1", "--apply", "--yes", "--no-backup")
        self.assertEqual(rc, 0, out + err)
        self.assertNotIn("Traceback", out + err)
        after = self.snapshot()
        self.assertNotIn(sample_pid, after)
        placeholders = [p for pid, p in after.items() if pid not in self.before and p["mid"] == sample_mid]
        self.assertEqual(len(placeholders), 1)
        self.assertIn(util.fmt_size(sample_size), placeholders[0]["text"])


if __name__ == "__main__":
    unittest.main()
