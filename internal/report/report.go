// Package report turns an inventory into the summary `msgprune scan` prints.
//
// It counts rather than sizes things: Google reports no size for most older attachments, and for
// videos there's nothing to estimate one from, so sizes were mostly guesses (and on a real phone,
// far too low). Settings > Apps > Messages shows the real space, before and after a clean-up.
package report

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/NessDan/android-messages-pruning/internal/scan"
	"github.com/NessDan/android-messages-pruning/internal/ui"
)

var categoryNames = map[string]string{"image": "Photos", "video": "Videos", "audio": "Audio", "other": "Files"}
var categoryOrder = []string{"image", "video", "audio", "other"}

// Counts is how many messages with attachments there are of each kind.
type Counts map[string]int

// Total is the sum over all kinds.
func (c Counts) Total() int {
	n := 0
	for _, v := range c {
		n += v
	}
	return n
}

// Describe lists the kinds that are there, like "408 videos, 12 photos".
func (c Counts) Describe() string {
	var parts []string
	for _, k := range categoryOrder {
		if n := c[k]; n > 0 {
			parts = append(parts, ui.Count(n)+" "+strings.ToLower(categoryNames[k]))
		}
	}
	if len(parts) == 0 {
		return "nothing"
	}
	return strings.Join(parts, ", ")
}

// Scan renders the full report.
func Scan(inv *scan.Inventory, top int, restoring bool) string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }

	var messages, onPhone, withText, notOnPhone int
	all, deletable := Counts{}, Counts{}
	byYear := map[int]int{}
	type convCounts struct {
		c *scan.Conv
		Counts
	}
	var convs []convCounts
	for _, c := range inv.Convs {
		messages += c.Messages
		cc := convCounts{c, Counts{}}
		for _, m := range c.Items {
			if !m.OnPhone {
				notOnPhone++
				continue
			}
			onPhone++
			all[m.Category()]++
			byYear[m.Time.Year()]++
			if m.HasText {
				withText++
				continue
			}
			deletable[m.Category()]++
			cc.Counts[m.Category()]++
		}
		if cc.Total() > 0 {
			convs = append(convs, cc)
		}
	}

	w("msgprune scan, %s", time.Now().Format("2006-01-02 15:04"))
	w("  %s conversations, %s messages", ui.Count(len(inv.Convs)), ui.Count(messages))
	if restoring {
		w("  Note: your phone says Messages is still restoring from a backup; scan again when it's done.")
	}
	w("")
	w("WHAT'S ON YOUR PHONE")
	w("  %s messages with photos, videos or files:", ui.Count(onPhone))
	w("    %10s that are just a photo, video or file: msgprune can delete these", ui.Count(deletable.Total()))
	w("    %10s that also have text: always kept", ui.Count(withText))
	if notOnPhone > 0 {
		w("  Plus %s never downloaded or expired, so not using space", ui.Plural(notOnPhone, "attachment that was", "attachments that were"))
	}
	w("")
	w("  %-24s %10s %12s", "By kind", "messages", "deletable")
	for _, k := range categoryOrder {
		w("    %-22s %10s %12s", categoryNames[k], ui.Count(all[k]), ui.Count(deletable[k]))
	}
	w("")

	if top > 0 && len(convs) > 0 {
		sort.Slice(convs, func(i, j int) bool {
			if a, b := convs[i].Total(), convs[j].Total(); a != b {
				return a > b
			}
			return convs[i].c.Name < convs[j].c.Name
		})
		shown := min(top, len(convs))
		w("  Most photos, videos and files (top %d of %s conversations)", shown, ui.Count(len(inv.Convs)))
		w("    %7s %7s %7s  %s", "photos", "videos", "other", "conversation")
		for _, cc := range convs[:shown] {
			label := cc.c.Name
			if cc.c.IsGroup && !strings.Contains(label, "(group)") {
				label += "  (group)"
			}
			if cc.c.Folder == "archive" {
				label += "  [archived]"
			}
			w("    %7s %7s %7s  %s", ui.Count(cc.Counts["image"]), ui.Count(cc.Counts["video"]),
				ui.Count(cc.Counts["audio"]+cc.Counts["other"]), truncate(label, 66))
		}
		w("")
	}

	if len(byYear) > 0 {
		years := make([]int, 0, len(byYear))
		for y := range byYear {
			years = append(years, y)
		}
		sort.Ints(years)
		w("  %-24s %10s", "By year", "messages")
		for _, y := range years {
			w("    %-22d %10s", y, ui.Count(byYear[y]))
		}
		w("")
	}

	w("  For the space they take, see Settings > Apps > Messages > Storage: Google doesn't report sizes")
	w("  for most older attachments, so msgprune counts them instead.")
	w("")
	w("NEXT (previews change nothing)")
	w("  Videos older than a year:     msgprune prune --types video --older-than 1y")
	w("  All videos:                   msgprune prune --types video")
	w("  Or pick and delete in the app: msgprune")
	return b.String()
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
