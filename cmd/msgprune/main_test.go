package main

import (
	"os"
	"path/filepath"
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
		{"prune", "--min-size", "50MB"},
		{"prune", "--min-size", "50MB", "--types", "video", "--apply", "--yes", "--limit", "3", "--largest-first"},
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
