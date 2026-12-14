package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NessDan/android-messages-pruning/internal/scan"
)

// The whole flow on the demo phone, through the real command-line entry point.
func TestDemoFlow(t *testing.T) {
	dir := t.TempDir()
	devnull, _ := os.Open(os.DevNull)
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = devnull, devnull
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()

	g := []string{"--demo", "--data-dir", dir}
	steps := [][]string{
		{"status"},
		{"scan"},
		{"prune", "--older-than", "1y"},
		{"prune", "--types", "video", "--apply", "--yes", "--limit", "3"},
		{"scan"},
		{"status"},
	}
	for _, s := range steps {
		if code := run(append(append([]string{}, g...), s...)); code != 0 {
			t.Fatalf("msgprune %v exited %d", s, code)
		}
	}
	inv, err := scan.Load(filepath.Join(dir, "demo", "inventory.json"))
	if err != nil || inv.Empty() {
		t.Fatalf("no inventory: %v", err)
	}
	journals, _ := filepath.Glob(filepath.Join(dir, "demo", "journals", "*-prune.jsonl"))
	if len(journals) != 1 {
		t.Fatalf("want one journal, got %v", journals)
	}
	state, err := os.ReadFile(filepath.Join(dir, "demo", "demo-state.json"))
	if err != nil || len(state) < 10 {
		t.Fatalf("demo deletions weren't recorded: %v %q", err, state)
	}
	if code := run([]string{"prune", "--types", "pictures"}); code == 0 {
		t.Fatal("bad --types should fail")
	}
	if code := run([]string{"--data-dir", t.TempDir(), "--demo", "prune"}); code == 0 {
		t.Fatal("prune without a scan should fail")
	}
}

func withStdinAndCapturedStdout(t *testing.T, stdinText string, fn func()) string {
	t.Helper()
	oldIn, oldOut, oldErr := os.Stdin, os.Stdout, os.Stderr
	inFile, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inFile.WriteString(stdinText); err != nil {
		t.Fatal(err)
	}
	if _, err := inFile.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	devnull, _ := os.Open(os.DevNull)
	os.Stdin, os.Stdout, os.Stderr = inFile, wOut, devnull
	defer func() {
		os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr
		inFile.Close()
		devnull.Close()
	}()
	fn()
	wOut.Close()
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, rOut)
	rOut.Close()
	return buf.String()
}

func TestFakeBackendCLILifecycleAndFlags(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "fake.json")
	rawCfg := `{
		"account": "alice@example.com",
		"fastTimers": true,
		"pinnedConvIds": ["c-pin"],
		"convs": [
			{"id": "c-pin", "name": "Pinned", "pinned": true},
			{"id": "c-grp", "name": "Group", "group": true},
			{"id": "c-dm", "name": "Direct"}
		],
		"msgs": [
			{"id": "m-pin", "conv": "c-pin", "time": "2023-01-01T12:00:00Z", "out": true, "on_phone": true, "kind": "rcs", "media": [{"id": "med1", "key": "AQ==", "mime": "video/mp4", "size": 100}]},
			{"id": "m-grp", "conv": "c-grp", "time": "2023-01-02T12:00:00Z", "out": true, "on_phone": true, "kind": "rcs", "media": [{"id": "med2", "key": "AQ==", "mime": "video/mp4", "size": 100}]},
			{"id": "m-dm-mms", "conv": "c-dm", "time": "2023-01-03T12:00:00Z", "out": true, "on_phone": true, "kind": "mms", "media": [{"id": "med3", "key": "AQ==", "mime": "video/mp4", "size": 100}]},
			{"id": "m-dm-rcs-recv", "conv": "c-dm", "time": "2023-01-04T12:00:00Z", "out": false, "on_phone": true, "kind": "rcs", "media": [{"id": "med4", "key": "AQ==", "mime": "video/mp4", "size": 100}]},
			{"id": "m-dm-rcs-sent", "conv": "c-dm", "time": "2023-01-05T12:00:00Z", "out": true, "on_phone": true, "kind": "rcs", "media": [{"id": "med5", "key": "AQ==", "mime": "video/mp4", "size": 100}]}
		]
	}`
	if err := os.WriteFile(cfgPath, []byte(rawCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	// --demo + --fake-backend must be rejected.
	if code := run([]string{"--demo", "--fake-backend", "status"}); code == 0 {
		t.Fatal("expected --demo + --fake-backend to fail")
	}

	// Pre-command --fake-config <val> parsing must work, and pair --paste persists across CLI invocations.
	cookie := "Cookie: SID=sid1; HSID=h; SSID=s; APISID=a; SAPISID=sa; OSID=o"
	out := withStdinAndCapturedStdout(t, cookie, func() {
		if code := run([]string{"--data-dir", dir, "--fake-backend", "--fake-config", cfgPath, "pair", "--paste"}); code != 0 {
			t.Fatalf("pair failed with code %d", code)
		}
	})
	if !strings.Contains(out, "alice@example.com") {
		t.Fatalf("pair output missing account: %s", out)
	}

	// Test MSGPRUNE_FAKE_CONFIG env var on status + scan.
	t.Setenv("MSGPRUNE_FAKE_CONFIG", cfgPath)
	out = withStdinAndCapturedStdout(t, "", func() {
		if code := run([]string{"--data-dir", dir, "--fake-backend", "status"}); code != 0 {
			t.Fatalf("status failed with code %d", code)
		}
	})
	if !strings.Contains(out, "Paired with a phone.") {
		t.Fatalf("status output = %q", out)
	}
	_ = withStdinAndCapturedStdout(t, "", func() {
		if code := run([]string{"--data-dir", dir, "--fake-backend", "scan"}); code != 0 {
			t.Fatalf("scan failed with code %d", code)
		}
	})

	// Conflicting group flags must fail.
	_ = withStdinAndCapturedStdout(t, "", func() {
		if code := run([]string{"--data-dir", dir, "--fake-backend", "prune", "--skip-groups", "--only-groups"}); code == 0 {
			t.Fatal("expected --skip-groups --only-groups conflict to fail")
		}
		if code := run([]string{"--data-dir", dir, "--fake-backend", "prune", "--protocol", "sms"}); code == 0 {
			t.Fatal("expected invalid --protocol to fail")
		}
	})

	// Rich filters: --skip-pinned --skip-groups --direction sent --protocol rcs selects only m-dm-rcs-sent.
	saveDir := filepath.Join(dir, "backups")
	out = withStdinAndCapturedStdout(t, "", func() {
		if code := run([]string{"--data-dir", dir, "--fake-backend", "prune",
			"--skip-pinned", "--skip-groups", "--direction", "sent", "--protocol", "rcs",
			"--save-to", saveDir, "--apply", "--yes"}); code != 0 {
			t.Fatalf("prune failed with code %d", code)
		}
	})
	if !strings.Contains(out, "Deleted 1 message.") || !strings.Contains(out, "Copies saved: 1") {
		t.Fatalf("unexpected prune output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(saveDir, "index.csv")); err != nil {
		t.Fatalf("missing index.csv: %v", err)
	}

	// Unpair clears pairing.
	_ = withStdinAndCapturedStdout(t, "", func() {
		if code := run([]string{"--data-dir", dir, "--fake-backend", "unpair"}); code != 0 {
			t.Fatalf("unpair failed with code %d", code)
		}
	})
	out = withStdinAndCapturedStdout(t, "", func() {
		if code := run([]string{"--data-dir", dir, "--fake-backend", "status"}); code != 0 {
			t.Fatalf("status after unpair failed with code %d", code)
		}
	})
	if !strings.Contains(out, "Not paired yet") {
		t.Fatalf("status after unpair = %q", out)
	}
}

func TestPruneAlreadyGoneOutputWithoutDeletedOrFailed(t *testing.T) {
	dir := t.TempDir()
	cfg := `{
		"fastTimers": true,
		"alreadyGoneMsgIds": ["m1"],
		"convs": [{"id": "c1", "name": "Alice"}],
		"msgs": [{"id": "m1", "conv": "c1", "time": "2023-01-01T12:00:00Z", "on_phone": true, "media": [{"id": "med1", "key": "AQ==", "mime": "video/mp4", "size": 100}]}]
	}`
	cookie := "Cookie: SID=sid1; HSID=h; SSID=s; APISID=a; SAPISID=sa; OSID=o"
	_ = withStdinAndCapturedStdout(t, cookie, func() {
		if code := run([]string{"--data-dir", dir, "--fake-backend", "--fake-config", cfg, "pair", "--paste"}); code != 0 {
			t.Fatalf("pair failed: %d", code)
		}
	})
	_ = withStdinAndCapturedStdout(t, "", func() {
		if code := run([]string{"--data-dir", dir, "--fake-backend", "--fake-config", cfg, "scan"}); code != 0 {
			t.Fatalf("scan failed: %d", code)
		}
	})
	out := withStdinAndCapturedStdout(t, "", func() {
		if code := run([]string{"--data-dir", dir, "--fake-backend", "--fake-config", cfg, "prune", "--apply", "--yes"}); code != 0 {
			t.Fatalf("prune failed: %d", code)
		}
	})
	if !strings.Contains(out, "1 message was already gone") {
		t.Fatalf("expected AlreadyGone output even with Deleted=0, Failed=0; got:\n%s", out)
	}
}

func TestUnpairCorruptSessionExitsZero(t *testing.T) {
	dir := t.TempDir()
	session := filepath.Join(dir, "session.json")
	if err := os.WriteFile(session, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(session+".ended", []byte("{ended"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := withStdinAndCapturedStdout(t, "", func() {
		if code := run([]string{"--data-dir", dir, "unpair"}); code != 0 {
			t.Fatalf("unpair on corrupt session exited %d; want 0", code)
		}
	})
	if !strings.Contains(out, "Not paired; nothing to do.") {
		t.Fatalf("unexpected unpair output: %q", out)
	}
	if _, err := os.Stat(session); !os.IsNotExist(err) {
		t.Fatalf("corrupt session.json still exists: %v", err)
	}
	if _, err := os.Stat(session + ".ended"); !os.IsNotExist(err) {
		t.Fatalf("session.json.ended still exists: %v", err)
	}
}

func TestScanTopZeroAndNegativeTopCLI(t *testing.T) {
	dir := t.TempDir()
	out := withStdinAndCapturedStdout(t, "", func() {
		if code := run([]string{"--demo", "--data-dir", dir, "scan", "--top", "0"}); code != 0 {
			t.Fatalf("scan --top 0 exited %d; want 0", code)
		}
	})
	if strings.Contains(out, "Most photos, videos and files") {
		t.Fatalf("scan --top 0 unexpectedly printed conversation table:\n%s", out)
	}
	if code := run([]string{"--demo", "--data-dir", dir, "scan", "--top", "-1"}); code != 1 {
		t.Fatalf("scan --top -1 exited %d; want 1", code)
	}
}
