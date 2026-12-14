import csv
import datetime as dt
import hashlib
import json
import os
import re
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time
import unittest

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
ADB_DIR = os.path.join(REPO_ROOT, "adb")
FAKEPHONE_DIR = os.path.join(ADB_DIR, "tests", "fakephone")
WRAPPER_BIN = os.path.join(ADB_DIR, "msgprune-adb")

sys.path.insert(0, FAKEPHONE_DIR)
import demo as fakephone_demo  # noqa: E402
import fixture as fakephone_fixture  # noqa: E402

E2E_STRICT = os.environ.get("E2E_STRICT") in ("1", "true", "TRUE")
E2E_TIER = os.environ.get("E2E_TIER", "all")


def _adb_help_has_repo_defaults() -> bool:
    env = {**os.environ, "PYTHONPATH": os.path.join(ADB_DIR, "src")}
    for argv, marker in (
        ([sys.executable, "-m", "msgprune", "--help"], "./data/<phone>"),
        ([sys.executable, "-m", "msgprune", "prune", "--help"], "./backups/<phone>"),
    ):
        res = subprocess.run(argv, cwd=REPO_ROOT, env=env, capture_output=True, text=True)
        normalized = re.sub(r"\s+", " ", res.stdout + " " + res.stderr)
        if marker in normalized:
            return True
    return False


class _AdbBaseTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="msgprune-adb-e2e-")
        self.phone_root = os.path.join(self.tmp, "phone")
        self.data_dir = os.path.join(self.tmp, "data")
        self.backup_dir = os.path.join(self.tmp, "backup")
        self.home_dir = os.path.join(self.tmp, "home")
        os.makedirs(self.phone_root, exist_ok=True)
        os.makedirs(self.home_dir, exist_ok=True)
        fakephone_fixture.build(self.phone_root)

    def tearDown(self):
        shutil.rmtree(self.tmp, ignore_errors=True)

    def make_env(self, extra=None):
        env = dict(os.environ)
        env["PATH"] = FAKEPHONE_DIR + os.pathsep + env.get("PATH", "")
        env["FAKEPHONE_ROOT"] = self.phone_root
        env["PYTHONPATH"] = os.path.join(ADB_DIR, "src")
        env["HOME"] = self.home_dir
        env["XDG_CONFIG_HOME"] = os.path.join(self.home_dir, ".config")
        env["XDG_DATA_HOME"] = os.path.join(self.home_dir, ".local", "share")
        if extra:
            env.update(extra)
        return env

    def run_adb_cli(self, args, extra_env=None, use_wrapper=False, cwd=REPO_ROOT, timeout=30):
        cmd = [WRAPPER_BIN] + args if use_wrapper else [sys.executable, "-m", "msgprune"] + args
        return subprocess.run(
            cmd,
            cwd=cwd,
            env=self.make_env(extra_env),
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            timeout=timeout,
        )

    def db_query(self, sql, params=()):
        con = sqlite3.connect(os.path.join(self.phone_root, "telephony.db"))
        try:
            return con.execute(sql, params).fetchall()
        finally:
            con.close()

    def read_state(self):
        path = os.path.join(self.phone_root, "state.json")
        if not os.path.exists(path):
            return {}
        with open(path, encoding="utf-8") as fh:
            return json.load(fh)


class Tier1AdbTests(_AdbBaseTest):
    # ---- F8: Discovery, Doctor & Scan (5 tests) ----
    def test_t1_f8_help_version_and_missing_command(self):
        h = self.run_adb_cli(["--help"])
        self.assertEqual(h.returncode, 0)
        self.assertIn("msgprune-adb", h.stdout)

        v = self.run_adb_cli(["--version"])
        self.assertEqual(v.returncode, 0)
        self.assertRegex(v.stdout.strip(), r"^msgprune \d+\.\d+\.\d+")

        missing = self.run_adb_cli([])
        self.assertEqual(missing.returncode, 2)

    def test_t1_f8_wrapper_script_devices_discovers_fakephone_on_path(self):
        res = self.run_adb_cli(["devices"], use_wrapper=True)
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("FAKE11PRO", res.stdout)
        self.assertIn("Pixel 11 Pro", res.stdout)

    def test_t1_f8_doctor_passes_all_checks(self):
        res = self.run_adb_cli(["doctor"])
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("[OK  ] Can read the SMS store", res.stdout)
        self.assertIn("[OK  ] Can read the MMS store", res.stdout)
        self.assertIn("All set.", res.stdout)

    def test_t1_f8_scan_writes_artifacts_and_counts(self):
        res = self.run_adb_cli(["--data-dir", self.data_dir, "scan"])
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("Mom", res.stdout)
        files = os.listdir(self.data_dir)
        self.assertIn("attachment-sizes.json", files)
        self.assertTrue(any(f.startswith("scan-") and f.endswith(".json") for f in files))
        self.assertTrue(any(f.startswith("scan-") and f.endswith(".txt") for f in files))

    def test_t1_f8_device_flag_matches_model_substring(self):
        res = self.run_adb_cli(["-d", "pixel 11", "--data-dir", self.data_dir, "scan"])
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("Pixel 11 Pro", res.stdout)

    # ---- F9: Safe MMS Pruning, Placeholders & Backup (5 tests) ----
    def test_t1_f9_prune_dry_run_is_non_destructive(self):
        before_parts = self.db_query("SELECT COUNT(*) FROM part")[0][0]
        res = self.run_adb_cli(
            ["--data-dir", self.data_dir, "prune", "--limit", "2", "--backup-dir", self.backup_dir]
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("Nothing has been changed", res.stdout)
        after_parts = self.db_query("SELECT COUNT(*) FROM part")[0][0]
        self.assertEqual(before_parts, after_parts)
        self.assertFalse(os.path.exists(os.path.join(self.backup_dir, "index.csv")))

    def test_t1_f9_prune_apply_deletes_and_writes_sha256_index_csv(self):
        res = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "Mom", "--limit", "2",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("Removed", res.stdout)

        index_path = os.path.join(self.backup_dir, "index.csv")
        self.assertTrue(os.path.exists(index_path))
        with open(index_path, newline="", encoding="utf-8") as fh:
            rows = list(csv.DictReader(fh))
        self.assertGreaterEqual(len(rows), 2)
        for row in rows:
            bfile = os.path.join(self.backup_dir, row["file"])
            self.assertTrue(os.path.isfile(bfile), f"missing backup {bfile}")
            with open(bfile, "rb") as bf:
                digest = hashlib.sha256(bf.read()).hexdigest()
            self.assertEqual(digest, row["sha256"])
            self.assertEqual(os.path.getsize(bfile), int(row["size"]))
            # Verify part row removed from DB
            left = self.db_query("SELECT COUNT(*) FROM part WHERE _id=?", (int(row["part_id"]),))[0][0]
            self.assertEqual(left, 0)

        journals = os.listdir(os.path.join(self.data_dir, "journals"))
        self.assertEqual(len(journals), 1)

    def test_t1_f9_prune_preserves_text_smil_sms_and_drafts(self):
        before_texts = self.db_query(
            "SELECT text FROM part WHERE ct='text/plain' ORDER BY _id"
        )
        before_sms = self.db_query("SELECT COUNT(*) FROM sms")[0][0]
        # Skip thread 3 (contains MISSING gone.jpg) so run exits 0 cleanly
        res = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--skip", "+15559870000",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(self.db_query("SELECT COUNT(*) FROM sms")[0][0], before_sms)
        # Draft (msg_box=3) must still have its draft.jpg
        draft_parts = self.db_query(
            "SELECT part.name FROM part JOIN pdu ON part.mid=pdu._id WHERE pdu.msg_box=3"
        )
        self.assertEqual(draft_parts, [("draft.jpg",)])
        # Every original text/plain must still exist
        after_texts = {
            r[0] for r in self.db_query("SELECT text FROM part WHERE ct='text/plain'")
        }
        for (txt,) in before_texts:
            self.assertIn(txt, after_texts)

    def test_t1_f9_prune_inserts_placeholder_note_unless_disabled(self):
        res = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "Mom", "--limit", "1",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        placeholders = self.db_query(
            "SELECT text FROM part WHERE ct='text/plain' AND text LIKE '[%removed to save space%'"
        )
        self.assertGreaterEqual(len(placeholders), 1)

    def test_t1_f9_prune_restores_appops_and_cleans_remote_tmp(self):
        res = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "Mom", "--limit", "1",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        state = self.read_state()
        self.assertEqual(state.get("appops", {}), {})
        self.assertFalse(
            os.path.exists(os.path.join(self.phone_root, "data", "local", "tmp", "msgprune"))
        )


class Tier2AdbTests(_AdbBaseTest):
    # ---- F8/F9/F10 Boundaries & Negative Cases (10 tests) ----
    def test_t2_f8_fakephone_disconnected_unauthorized_offline_exit_1(self):
        for bad_state in ("none", "unauthorized", "offline"):
            res = self.run_adb_cli(["devices" if bad_state == "none" else "doctor"], {"FAKEPHONE_STATE": bad_state})
            self.assertEqual(res.returncode, 1, f"expected exit 1 for FAKEPHONE_STATE={bad_state}")

    def test_t2_f8_global_flag_after_command_and_bad_types_exit_2(self):
        bad_order = self.run_adb_cli(["scan", "--data-dir", self.data_dir])
        self.assertEqual(bad_order.returncode, 2)

        bad_types = self.run_adb_cli(
            ["--data-dir", self.data_dir, "prune", "--types", "stickers"]
        )
        self.assertEqual(bad_types.returncode, 2)

    def test_t2_f8_no_contacts_uses_numbers_instead_of_names(self):
        res = self.run_adb_cli(["--data-dir", self.data_dir, "scan", "--no-contacts"])
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertNotIn("Alex, Jr.", res.stdout)
        self.assertIn("(555) 123-0001", res.stdout)

    def test_t2_f8_user_scoped_default_dirs_prevent_repo_pollution(self):
        if _adb_help_has_repo_defaults():
            if E2E_STRICT:
                self.fail("[STRICT] adb/ still defaults --data-dir/--backup-dir inside repo checkout (M3)")
            self.skipTest("[PENDING M3] adb/ user-scoped default dirs not yet implemented")
        isolated_cwd = os.path.join(self.tmp, "cwd")
        os.makedirs(isolated_cwd, exist_ok=True)
        res_scan = self.run_adb_cli(["scan"], cwd=isolated_cwd)
        self.assertEqual(res_scan.returncode, 0, res_scan.stderr)
        res_prune = self.run_adb_cli(
            ["prune", "--only", "Mom", "--limit", "1", "--apply", "--yes"],
            cwd=isolated_cwd,
        )
        self.assertEqual(res_prune.returncode, 0, res_prune.stderr)
        for root_dir in (REPO_ROOT, ADB_DIR, isolated_cwd):
            self.assertFalse(os.path.exists(os.path.join(root_dir, "data")), f"stray data/ in {root_dir}")
            self.assertFalse(os.path.exists(os.path.join(root_dir, "backups")), f"stray backups/ in {root_dir}")
        home_files = []
        for _root, _dirs, files in os.walk(self.home_dir):
            home_files.extend(files)
        self.assertIn("attachment-sizes.json", home_files)
        self.assertTrue(any(f.startswith("scan-") and f.endswith(".json") for f in home_files))
        self.assertTrue(any(f.startswith("scan-") and f.endswith(".txt") for f in home_files))
        self.assertIn("index.csv", home_files)

    def test_t2_f9_ignore_appops_aborts_on_canary_exit_2_and_restores(self):
        before_parts = self.db_query("SELECT COUNT(*) FROM part")[0][0]
        res = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "Mom", "--apply", "--yes", "--backup-dir", self.backup_dir,
            ],
            {"FAKEPHONE_IGNORE_APPOPS": "1"},
        )
        self.assertEqual(res.returncode, 2)
        self.assertIn("STOPPED:", res.stderr)
        self.assertEqual(self.db_query("SELECT COUNT(*) FROM part")[0][0], before_parts)
        self.assertEqual(self.read_state().get("appops", {}), {})

    def test_t2_f9_needs_uid_mode_escalates_and_restores_both(self):
        res = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "Mom", "--limit", "1",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ],
            {"FAKEPHONE_NEEDS_UID_MODE": "1"},
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(self.read_state().get("appops", {}), {})

    def test_t2_f9_non_tty_apply_without_yes_refuses_exit_1(self):
        before_parts = self.db_query("SELECT COUNT(*) FROM part")[0][0]
        res = self.run_adb_cli(
            ["--data-dir", self.data_dir, "prune", "--only", "Mom", "--apply", "--backup-dir", self.backup_dir]
        )
        self.assertEqual(res.returncode, 1)
        self.assertIn("Refusing to continue without a terminal", res.stdout)
        self.assertEqual(self.db_query("SELECT COUNT(*) FROM part")[0][0], before_parts)

    def test_t2_f9_missing_phone_file_records_backup_failed_and_keeps_row(self):
        # 1. Scan reports the already-missing gone.jpg cleanly without crashing
        s = self.run_adb_cli(["--data-dir", self.data_dir, "scan"])
        self.assertEqual(s.returncode, 0, s.stderr)
        self.assertIn("1 attachment couldn't be measured", s.stdout)

        # 2. Remove funny.gif (PART_16_0) after scan so prune tries to copy it, fails backup, and keeps DB row
        os.unlink(os.path.join(self.phone_root, "parts", "PART_16_0"))
        res = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "+15559870000", "--min-size", "1B",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(res.returncode, 1)
        self.assertIn("couldn't be copied", res.stdout)
        gif_left = self.db_query("SELECT COUNT(*) FROM part WHERE name='funny.gif'")[0][0]
        self.assertEqual(gif_left, 1, "unbacked-up file row must remain in DB")

    def test_t2_f9_min_size_and_older_than_boundaries(self):
        old_empty = self.run_adb_cli(
            ["--data-dir", self.data_dir, "prune", "--older-than", "1999-01-01"]
        )
        self.assertEqual(old_empty.returncode, 0)
        self.assertIn("Nothing to do.", old_empty.stdout)

        big = self.run_adb_cli(
            ["--data-dir", self.data_dir, "prune", "--min-size", "3MB"]
        )
        self.assertEqual(big.returncode, 0)
        self.assertIn("1 attachment", big.stdout)

    def test_t2_f9_limit_respects_whole_message_boundary(self):
        # Message 7 in thread 1 has TWO jpeg attachments (2MB + 150KB).
        # Remove earlier thread-1 parts (mid 1..3) and exclude Dad (thread 2) so mid=7 is oldest.
        con = sqlite3.connect(os.path.join(self.phone_root, "telephony.db"))
        con.execute("DELETE FROM part WHERE mid IN (1,2,3)")
        con.commit()
        con.close()
        res = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "Mom", "--skip", "Dad", "--limit", "1",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        # Both a.jpg and b.jpg belong to message 7, so whole-message limit removes both (2 attachments)
        left_m7 = self.db_query("SELECT COUNT(*) FROM part WHERE mid=7 AND ct LIKE 'image/%'")[0][0]
        self.assertEqual(left_m7, 0)


class Tier3AdbTests(_AdbBaseTest):
    # ---- Cross-Feature Pairwise Combinations (4 tests) ----
    def test_t3_pairwise_only_skip_types_older_than_no_placeholder(self):
        res = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "Mom", "--skip", "Dad",
                "--types", "image", "--older-than", "2020-01-01",
                "--no-placeholder", "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        placeholders = self.db_query(
            "SELECT COUNT(*) FROM part WHERE text LIKE '[%removed to save space%'"
        )[0][0]
        self.assertEqual(placeholders, 0)
        # Dad's group thread (thread 2) should be untouched by --skip Dad
        dad_parts = self.db_query(
            "SELECT COUNT(*) FROM part JOIN pdu ON part.mid=pdu._id WHERE pdu.thread_id=2 AND part.ct LIKE 'image/%'"
        )[0][0]
        self.assertEqual(dad_parts, 4)

    def test_t3_pairwise_scan_prune_reprune_idempotent(self):
        s1 = self.run_adb_cli(["--data-dir", self.data_dir, "scan"])
        self.assertEqual(s1.returncode, 0)

        p1 = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "Alex, Jr.", "--limit", "1",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(p1.returncode, 0)

        p2 = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "Alex, Jr.",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(p2.returncode, 0)

        p3 = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "Alex, Jr.",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(p3.returncode, 0)
        self.assertIn("Nothing to do.", p3.stdout)

    def test_t3_pairwise_no_backup_no_contacts_uid_mode(self):
        res = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "+15551230001", "--no-backup", "--no-contacts",
                "--limit", "2", "--apply", "--yes", "--backup-dir", self.backup_dir,
            ],
            {"FAKEPHONE_NEEDS_UID_MODE": "1"},
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertFalse(os.path.exists(os.path.join(self.backup_dir, "index.csv")))
        self.assertEqual(self.read_state().get("appops", {}), {})

    def test_t3_pairwise_backup_store_resumes_without_duplicate_index_rows(self):
        # First backup & delete 2 items
        p1 = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "Mom", "--limit", "2",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(p1.returncode, 0, p1.stderr)
        with open(os.path.join(self.backup_dir, "index.csv"), newline="", encoding="utf-8") as fh:
            rows1 = list(csv.DictReader(fh))

        # Now delete remaining eligible Mom items -> index.csv has strictly unique part_ids
        p2 = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--only", "Mom",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(p2.returncode, 0, p2.stderr)
        with open(os.path.join(self.backup_dir, "index.csv"), newline="", encoding="utf-8") as fh:
            rows2 = list(csv.DictReader(fh))
        self.assertGreater(len(rows2), len(rows1))
        part_ids = [r["part_id"] for r in rows2]
        self.assertEqual(len(part_ids), len(set(part_ids)))


class Tier4AdbTests(_AdbBaseTest):
    # ---- Real-World Workloads & High-Volume Tests (2 tests) ----
    def _build_scaled_demo_phone(self, root, n_per_thread=35):
        """Builds a scaled demo.py-format phone (~350 virtual attachments, 5k SMS, diskstats.json)."""
        os.makedirs(os.path.join(root, "data", "local", "tmp"), exist_ok=True)
        path = os.path.join(root, "telephony.db")
        if os.path.exists(path):
            os.unlink(path)
        con = sqlite3.connect(path)
        con.executescript(fakephone_fixture.SCHEMA)
        canon = {}
        next_canon = [1]

        def cid(addr):
            if addr not in canon:
                canon[addr] = next_canon[0]
                next_canon[0] += 1
            return canon[addr]

        con.executemany(
            "INSERT INTO phones (data1, display_name) VALUES (?,?)",
            [(f"(415) 555-{s}", name) for name, s in fakephone_demo.CONTACTS.items()],
        )
        mid = 0
        total = 0
        pdus, parts = [], []
        threads = list(fakephone_demo.THREADS[:10])
        for tid, (people, _) in enumerate(threads, start=1):
            addrs = [fakephone_demo.number(fakephone_demo.CONTACTS.get(p, p)) for p in people]
            con.execute(
                "INSERT INTO threads VALUES (?,?,?,?)",
                (tid, " ".join(str(cid(a)) for a in addrs), 0, 0),
            )
            for idx in range(n_per_thread):
                mid += 1
                year = 2016 if idx % 2 == 0 else 2022
                ts_val = int(dt.datetime(year, 5, 10, 12).timestamp())
                ct, _, _, _, lo, _ = fakephone_demo.KINDS[idx % len(fakephone_demo.KINDS)]
                size = max(150 * 1000, lo)
                total += size
                ext = fakephone_demo.EXT[ct]
                pdus.append((mid, tid, ts_val, 1 if idx % 2 == 0 else 2, 132, 0, 1))
                parts.append((mid, -1, "application/smil", None, 106, "<smil>", "smil.xml", None, "<smil/>"))
                parts.append((mid, 0, ct, f"IMG_{mid}.{ext}", None, "<p0>", f"part0.{ext}", f"virtual:{size}", None))
                if idx % 3 == 0:
                    parts.append((mid, 1, "text/plain", None, 106, "<text>", "text.txt", None, "(caption)"))
        # Add 2 drafts
        for d in range(2):
            mid += 1
            pdus.append((mid, 1, int(dt.datetime(2016, 1, 1).timestamp()), 3, 128, 0, 1))
            parts.append((mid, 0, "image/jpeg", f"draft_{d}.jpg", None, "<d>", f"draft_{d}.jpg", "virtual:800000", None))

        con.executemany("INSERT INTO canonical_addresses VALUES (?,?)", [(i, a) for a, i in canon.items()])
        con.executemany("INSERT INTO pdu VALUES (?,?,?,?,?,?,?)", pdus)
        con.executemany("INSERT INTO part (mid, seq, ct, name, chset, cid, cl, _data, text) VALUES (?,?,?,?,?,?,?,?,?)", parts)
        con.executemany(
            "INSERT INTO sms (thread_id, address, date, type, body) VALUES (?,?,?,?,?)",
            [(1 + i % len(threads), "", 0, 1, "") for i in range(5000)],
        )
        con.commit()
        con.close()
        with open(os.path.join(root, "diskstats.json"), "w", encoding="utf-8") as fh:
            json.dump(
                {
                    "messages": [118 * 10**6, 31 * 10**9, 412 * 10**6],
                    "telephony": [2 * 10**6, total + 10**8, 0],
                    "free_k": 288 * 10**9 // 1024,
                    "total_k": 512 * 10**9 // 1024,
                },
                fh,
            )

    def test_t4_high_volume_virtual_scan_cache_prune_and_idempotency(self):
        self._build_scaled_demo_phone(self.phone_root, n_per_thread=200)
        # 1. Uncached scan with parallel workers (2,000 attachments -> triggers 2k cache checkpoint)
        t0 = time.monotonic()
        s1 = self.run_adb_cli(["--data-dir", self.data_dir, "scan", "--workers", "8"], timeout=60)
        t1 = time.monotonic() - t0
        self.assertEqual(s1.returncode, 0, s1.stderr)
        sizes_path = os.path.join(self.data_dir, "attachment-sizes.json")
        self.assertTrue(os.path.exists(sizes_path))
        with open(sizes_path, encoding="utf-8") as fh:
            self.assertEqual(len(json.load(fh)), 2002)  # 10*200 thread attachments + 2 draft attachments

        # 2. Cached re-scan completes significantly faster using cached sizes
        t0 = time.monotonic()
        s2 = self.run_adb_cli(["--data-dir", self.data_dir, "scan", "--workers", "8"], timeout=60)
        t2 = time.monotonic() - t0
        self.assertEqual(s2.returncode, 0, s2.stderr)
        self.assertLess(t2, t1, f"expected cached scan ({t2:.2f}s) to be faster than uncached ({t1:.2f}s)")

        # 3. Prune videos older than 2019-01-01 with parallel download workers + SHA-256 index.csv
        p1 = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--types", "video", "--older-than", "2019-01-01",
                "--workers", "8", "--download-workers", "4",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(p1.returncode, 0, p1.stderr)
        with open(os.path.join(self.backup_dir, "index.csv"), newline="", encoding="utf-8") as fh:
            rows = list(csv.DictReader(fh))
        self.assertGreater(len(rows), 0)
        for r in rows:
            bfile = os.path.join(self.backup_dir, r["file"])
            with open(bfile, "rb") as bf:
                self.assertEqual(hashlib.sha256(bf.read()).hexdigest(), r["sha256"])

        # 4. Second identical run is completely idempotent
        p2 = self.run_adb_cli(
            [
                "--data-dir", self.data_dir,
                "prune", "--types", "video", "--older-than", "2019-01-01",
                "--apply", "--yes", "--backup-dir", self.backup_dir,
            ]
        )
        self.assertEqual(p2.returncode, 0, p2.stderr)
        self.assertIn("Nothing to do.", p2.stdout)

    def test_t4_demo_py_full_db_devices_and_doctor(self):
        # Build full ~8,384-attachment demo.py dataset and verify devices + doctor cleanly
        meta = fakephone_demo.build(self.phone_root)
        self.assertGreater(meta["messages"], 5000)

        dev_res = self.run_adb_cli(["devices"], {"FAKEPHONE_MODEL": "Pixel_9_Pro", "FAKEPHONE_SERIAL": "DEMO9PRO"})
        self.assertEqual(dev_res.returncode, 0, dev_res.stderr)
        self.assertIn("DEMO9PRO", dev_res.stdout)

        doc_res = self.run_adb_cli(["doctor"], {"FAKEPHONE_MODEL": "Pixel_9_Pro", "FAKEPHONE_SERIAL": "DEMO9PRO"})
        self.assertEqual(doc_res.returncode, 0, doc_res.stderr)
        self.assertIn("All set.", doc_res.stdout)
        self.assertIn("photos/videos found", doc_res.stdout)


def load_tests(loader, tests, pattern):
    suite = unittest.TestSuite()
    tier_map = {
        "1": [Tier1AdbTests],
        "2": [Tier2AdbTests],
        "3": [Tier3AdbTests],
        "4": [Tier4AdbTests],
    }
    classes = (
        tier_map[E2E_TIER]
        if E2E_TIER in tier_map
        else [Tier1AdbTests, Tier2AdbTests, Tier3AdbTests, Tier4AdbTests]
    )
    for cls in classes:
        suite.addTests(loader.loadTestsFromTestCase(cls))
    return suite


if __name__ == "__main__":
    unittest.main(verbosity=2)
