package report

import (
	"strings"
	"testing"
	"time"

	"github.com/NessDan/android-messages-pruning/internal/gm"
	"github.com/NessDan/android-messages-pruning/internal/scan"
)

func TestCountsAndCategoryName(t *testing.T) {
	var empty Counts
	if empty.Total() != 0 {
		t.Fatalf("empty Total = %d", empty.Total())
	}
	if got := empty.Describe(); got != "nothing" {
		t.Fatalf("empty Describe = %q", got)
	}

	c := Counts{"other": 2, "video": 1200, "image": 3, "audio": 1}
	if c.Total() != 1206 {
		t.Fatalf("Total = %d", c.Total())
	}
	if got := c.Describe(); got != "3 photos, 1,200 videos, 1 audio, 2 files" {
		t.Fatalf("Describe = %q", got)
	}

	for cat, want := range map[string]string{
		"image": "Photos",
		"video": "Videos",
		"audio": "Audio",
		"other": "Files",
		"":      "",
		"weird": "",
	} {
		if got := CategoryName(cat); got != want {
			t.Errorf("CategoryName(%q) = %q, want %q", cat, got, want)
		}
	}
}

func TestScanEmptyAndRestoring(t *testing.T) {
	inv := scan.New()
	out := Scan(inv, 10, false)
	if !strings.Contains(out, "0 conversations, 0 messages") {
		t.Fatalf("empty scan report:\n%s", out)
	}
	if strings.Contains(out, "still restoring") {
		t.Fatalf("unexpected restoring note:\n%s", out)
	}
	if strings.Contains(out, "Most photos, videos and files") || strings.Contains(out, "By year") {
		t.Fatalf("unexpected sections on empty inventory:\n%s", out)
	}

	outRestoring := Scan(inv, 10, true)
	if !strings.Contains(outRestoring, "still restoring from a backup") {
		t.Fatalf("missing restoring note:\n%s", outRestoring)
	}
}

func TestScanBreakdownsFormattingAndTopCap(t *testing.T) {
	t2021 := time.Date(2021, 3, 4, 12, 0, 0, 0, time.UTC)
	t2023 := time.Date(2023, 7, 8, 12, 0, 0, 0, time.UTC)

	longRuneName := strings.Repeat("é", 75) // multi-byte UTF-8 > 66 runes

	inv := scan.New()
	inv.Convs["alpha"] = &scan.Conv{
		Conversation: gm.Conversation{ID: "alpha", Name: "Team", IsGroup: true, Folder: "archive"},
		Messages:     10,
		Items: []gm.Message{
			{ID: "a1", Time: t2023, OnPhone: true, Media: []gm.Media{{MimeType: "image/jpeg", Size: 100}}},
			{ID: "a2", Time: t2021, OnPhone: true, Media: []gm.Media{{MimeType: "video/mp4", Size: 200}}},
			{ID: "a3", Time: t2021, OnPhone: true, Media: []gm.Media{{MimeType: "audio/mp4", Size: 50}}},
			{ID: "a4", Time: t2023, OnPhone: true, Media: []gm.Media{{MimeType: "application/pdf", Size: 75}}},
			{ID: "a5", Time: t2023, OnPhone: true, HasText: true, Media: []gm.Media{{MimeType: "image/png", Size: 50}}},
			{ID: "a6", Time: t2021, OnPhone: false, Media: []gm.Media{{MimeType: "video/mp4", Size: 500}}},
		},
	}
	inv.Convs["beta"] = &scan.Conv{
		Conversation: gm.Conversation{ID: "beta", Name: "Family (group)", IsGroup: true, Folder: "inbox"},
		Messages:     5,
		Items: []gm.Message{
			{ID: "b1", Time: t2023, OnPhone: true, Media: []gm.Media{{MimeType: "image/jpeg", Size: 100}}},
			{ID: "b2", Time: t2023, OnPhone: true, Media: []gm.Media{{MimeType: "image/jpeg", Size: 100}}},
			{ID: "b3", Time: t2023, OnPhone: true, Media: []gm.Media{{MimeType: "image/jpeg", Size: 100}}},
			{ID: "b4", Time: t2023, OnPhone: true, Media: []gm.Media{{MimeType: "image/jpeg", Size: 100}}},
		},
	}
	inv.Convs["gamma"] = &scan.Conv{
		Conversation: gm.Conversation{ID: "gamma", Name: longRuneName, Folder: "inbox"},
		Messages:     4,
		Items: []gm.Message{
			{ID: "g1", Time: t2023, OnPhone: true, Media: []gm.Media{{MimeType: "image/jpeg", Size: 100}}},
			{ID: "g2", Time: t2023, OnPhone: true, Media: []gm.Media{{MimeType: "image/jpeg", Size: 100}}},
			{ID: "g3", Time: t2023, OnPhone: true, Media: []gm.Media{{MimeType: "image/jpeg", Size: 100}}},
			{ID: "g4", Time: t2023, OnPhone: true, Media: []gm.Media{{MimeType: "image/jpeg", Size: 100}}},
		},
	}
	inv.Convs["textonly"] = &scan.Conv{
		Conversation: gm.Conversation{ID: "textonly", Name: "Text Only", Folder: "inbox"},
		Messages:     3,
		Items: []gm.Message{
			{ID: "t1", Time: t2023, OnPhone: true, HasText: true, Media: []gm.Media{{MimeType: "image/jpeg", Size: 100}}},
		},
	}

	// top = 3 shows all 3 deletable convs (excludes textonly):
	// beta (4) and gamma (4) tie -> Family (group) < ééé..., then alpha (4) -> Family (group), Team, éé...
	out := Scan(inv, 3, false)
	for _, want := range []string{
		"4 conversations, 22 messages",
		"14 messages with photos, videos or files:",
		"12 that are just a photo, video or file: msgprune can delete these",
		"2 that also have text: always kept",
		"Plus 1 attachment that was never downloaded or expired, so not using space",
		"Team  (group)  [archived]",
		"Family (group)",
		strings.Repeat("é", 65) + "…",
		"top 3 of 4 conversations",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Scan output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Family (group)  (group)") {
		t.Errorf("duplicated (group) tag in:\n%s", out)
	}
	if strings.Contains(out, "Text Only") {
		t.Errorf("text-only conversation shouldn't appear in top table:\n%s", out)
	}

	// Verify year ascending order: 2021 before 2023.
	idx2021 := strings.Index(out, "2021")
	idx2023 := strings.Index(out, "2023")
	if idx2021 < 0 || idx2023 < 0 || idx2021 > idx2023 {
		t.Errorf("years not sorted ascending: 2021=%d 2023=%d\n%s", idx2021, idx2023, out)
	}

	// Plural notOnPhone and top=2 cap.
	inv.Convs["alpha"].Items = append(inv.Convs["alpha"].Items,
		gm.Message{ID: "a7", Time: t2021, OnPhone: false, Media: []gm.Media{{MimeType: "video/mp4"}}})
	outTop2 := Scan(inv, 2, false)
	if !strings.Contains(outTop2, "Plus 2 attachments that were never downloaded or expired") {
		t.Errorf("expected plural expired message:\n%s", outTop2)
	}
	if !strings.Contains(outTop2, "top 2 of 4 conversations") {
		t.Errorf("expected top 2 cap:\n%s", outTop2)
	}
}

func TestScanZeroAndNegativeTopOmitsTableAndDoesNotPanic(t *testing.T) {
	t2023 := time.Date(2023, 7, 8, 12, 0, 0, 0, time.UTC)
	inv := scan.New()
	inv.Convs["alpha"] = &scan.Conv{
		Conversation: gm.Conversation{ID: "alpha", Name: "Alice"},
		Messages:     3,
		Items: []gm.Message{
			{ID: "a1", Time: t2023, OnPhone: true, Media: []gm.Media{{MimeType: "image/jpeg", Size: 100}}},
		},
	}

	for _, top := range []int{0, -1, -42} {
		out := Scan(inv, top, false)
		if !strings.Contains(out, "WHAT'S ON YOUR PHONE") || !strings.Contains(out, "By year") {
			t.Fatalf("Scan(top=%d) missing summary sections:\n%s", top, out)
		}
		if strings.Contains(out, "Most photos, videos and files") || strings.Contains(out, "photos   videos") {
			t.Fatalf("Scan(top=%d) unexpectedly included conversation table header:\n%s", top, out)
		}
	}
}
