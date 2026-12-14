package ui

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestSizes(t *testing.T) {
	for n, want := range map[int64]string{999: "999 B", 2_340_000: "2.3 MB", 5_000_000: "5 MB", 216e9: "216 GB"} {
		if got := Size(n); got != want {
			t.Errorf("Size(%d) = %q, want %q", n, got, want)
		}
	}
	for n, want := range map[uint64]string{0: "0 B", 999: "999 B", 5_000_000: "5 MB", math.MaxInt64 + 1: "9223372 TB", math.MaxUint64: "18446744 TB"} {
		got := SizeUint64(n)
		if got != want {
			t.Errorf("SizeUint64(%d) = %q, want %q", n, got, want)
		}
		if strings.HasPrefix(got, "-") {
			t.Errorf("SizeUint64(%d) wrapped negative: %q", n, got)
		}
	}
	if got := Count(1234567); got != "1,234,567" {
		t.Errorf("Count = %q", got)
	}
}

func TestCutoff(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.Local)
	cases := map[string]time.Time{
		"90d":        now.AddDate(0, 0, -90),
		"2y":         now.AddDate(-2, 0, 0),
		"6mo":        now.AddDate(0, -6, 0),
		"2024-01-31": time.Date(2024, 1, 31, 0, 0, 0, 0, time.Local),
	}
	for in, want := range cases {
		got, err := ParseCutoff(in, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("ParseCutoff(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := ParseCutoff("6m", now); err == nil {
		t.Error(`"6m" is ambiguous (minutes or months) and should be refused`)
	}
}

func TestFitKeepsTheStatusLineOnOneRow(t *testing.T) {
	line := "Scanning 8/2308 conversations · 12,756 messages · 1,598 attachments · 7 min"
	if got := Fit(line, 200); got != line {
		t.Fatalf("a line that fits changed: %q", got)
	}
	if got := Fit(line, 0); got != line {
		t.Fatalf("unknown width changed the line: %q", got)
	}
	got := Fit(line, 40)
	if n := len([]rune(got)); n != 39 || got[len(got)-len("…"):] != "…" {
		t.Fatalf("Fit(40) = %q (%d runes)", got, n)
	}
}
