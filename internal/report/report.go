// Package report turns an inventory into the summary `msgprune scan` prints.
package report

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/NessDan/android-messages-pruning/internal/prune"
	"github.com/NessDan/android-messages-pruning/internal/scan"
	"github.com/NessDan/android-messages-pruning/internal/ui"
)

var categoryNames = map[string]string{"image": "Photos", "video": "Videos", "audio": "Audio", "other": "Files"}
var categoryOrder = []string{"image", "video", "audio", "other"}

type tally struct {
	n     int
	bytes int64
}

func (t *tally) add(b int64) { t.n++; t.bytes += b }

// Scan renders the full report.
func Scan(inv *scan.Inventory, top int, restoring bool) string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }

	var messages, exact, estimated int
	var onPhone, withText, deletable, notOnPhone tally
	byType := map[string]*tally{}
	byYear := map[int]*tally{}
	for _, c := range inv.Convs {
		messages += c.Messages
		for _, m := range c.Items {
			size := m.MediaSize()
			if !m.OnPhone {
				notOnPhone.add(size)
				continue
			}
			for _, x := range m.Media {
				if x.Estimated {
					estimated++
				} else {
					exact++
				}
			}
			onPhone.add(size)
			if m.HasText {
				withText.add(size)
			} else {
				deletable.add(size)
			}
			cat := m.Category()
			if byType[cat] == nil {
				byType[cat] = &tally{}
			}
			byType[cat].add(size)
			y := m.Time.Year()
			if byYear[y] == nil {
				byYear[y] = &tally{}
			}
			byYear[y].add(size)
		}
	}

	w("msgprune scan, %s", time.Now().Format("2006-01-02 15:04"))
	w("  %s conversations, %s messages", ui.Count(len(inv.Convs)), ui.Count(messages))
	if restoring {
		w("  Note: your phone says Messages is still restoring from a backup; scan again when it's done.")
	}
	w("")
	sz := ui.Size
	if estimated > 0 {
		sz = func(n int64) string { return "≈ " + ui.Size(n) }
	}
	w("WHERE THE SPACE IS")
	w("  %-38s %11s   in %s messages", "Photos, videos & files on your phone", sz(onPhone.bytes), ui.Count(onPhone.n))
	w("  %-38s %11s   %s", "  in photo/video-only messages", sz(deletable.bytes), "msgprune can delete these")
	w("  %-38s %11s   %s", "  in messages that also have text", sz(withText.bytes), "always kept")
	if estimated > 0 {
		w("  ≈ Google reports sizes only for recent attachments: %s exact, %s estimated from their",
			ui.Count(exact), ui.Count(estimated))
		w("    type and dimensions. Counts are exact; video sizes especially are rough.")
	}
	if notOnPhone.n > 0 {
		w("  Plus %s never downloaded or expired, so not using space", ui.Plural(notOnPhone.n, "attachment that was", "attachments that were"))
	}
	w("")

	w("  %-24s %10s %11s", "By type", "messages", "size")
	for _, c := range categoryOrder {
		t := byType[c]
		if t == nil {
			t = &tally{}
		}
		w("    %-22s %10s %11s", categoryNames[c], ui.Count(t.n), sz(t.bytes))
	}
	w("")

	buckets := []struct {
		lo, hi int64
		label  string
	}{{0, 1e6, "under 1 MB"}, {1e6, 5e6, "1-5 MB"}, {5e6, 20e6, "5-20 MB"}, {20e6, 100e6, "20-100 MB"},
		{100e6, 1 << 62, "100 MB and up"}}
	w("  %-24s %10s %11s", "By size (per message)", "messages", "size")
	for _, bk := range buckets {
		var t tally
		for _, c := range inv.Convs {
			for _, m := range c.Items {
				if s := m.MediaSize(); m.OnPhone && s >= bk.lo && s < bk.hi {
					t.add(s)
				}
			}
		}
		w("    %-22s %10s %11s", bk.label, ui.Count(t.n), sz(t.bytes))
	}
	w("")

	w("  What `msgprune prune` would free (photo/video-only messages, sent and received):")
	def := prune.DefaultFilters()
	for _, min := range []int64{1e6, 5e6, 20e6, 50e6, 100e6} {
		f := def
		f.MinSize = min
		sel := prune.Select(inv, f)
		var total int64
		for _, c := range sel {
			total += c.Size
		}
		mark := ""
		if min == def.MinSize {
			mark = "   <- default"
		}
		w("    --min-size %-8s %9s messages %11s%s", sizeArg(min), ui.Count(len(sel)), sz(total), mark)
	}
	w("")

	convs := inv.Sorted()
	if len(convs) > 0 {
		shown := min(top, len(convs))
		w("  Biggest conversations (top %d of %s)", shown, ui.Count(len(convs)))
		w("    %11s %8s  %s", "size", "messages", "conversation")
		for _, c := range convs[:shown] {
			n := 0
			for _, m := range c.Items {
				if m.OnPhone {
					n++
				}
			}
			label := c.Name
			if c.IsGroup && !strings.Contains(label, "(group)") {
				label += "  (group)"
			}
			if c.Folder == "archive" {
				label += "  [archived]"
			}
			w("    %11s %8s  %s", sz(c.MediaOnPhone()), ui.Count(n), truncate(label, 70))
		}
		w("")
	}

	if len(byYear) > 0 {
		years := make([]int, 0, len(byYear))
		for y := range byYear {
			years = append(years, y)
		}
		sort.Ints(years)
		w("  %-24s %10s %11s", "By year", "messages", "size")
		for _, y := range years {
			w("    %-22d %10s %11s", y, ui.Count(byYear[y].n), sz(byYear[y].bytes))
		}
		w("")
	}

	w("NEXT (previews change nothing)")
	w("  Videos older than a year:     msgprune prune --types video --older-than 1y")
	w("  Photos and videos over 5 MB:  msgprune prune")
	w("  Or pick and delete in the app: msgprune")
	return b.String()
}

func sizeArg(n int64) string {
	return strings.ReplaceAll(ui.Size(n), " ", "")
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// CategoryName is the label used for a media category in reports.
func CategoryName(cat string) string { return categoryNames[cat] }
