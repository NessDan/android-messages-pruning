// Package prune picks photo/video messages to delete and deletes them carefully.
//
// Safety rules, all enforced here:
//   - Only messages made entirely of attachments are candidates. Anything with text, a subject
//     or a location is never deleted.
//   - Attachments that were never downloaded or have expired aren't candidates (deleting them
//     wouldn't free anything).
//   - The first deletion is checked by reading the conversation back; if the phone says it
//     deleted a message that is still there, the run stops. Every 50th deletion is re-checked.
//   - With --save-to, each attachment is downloaded and its size checked before its message is
//     deleted; a message whose copy failed is left alone.
//   - Everything done is written to a journal (JSON lines) as it happens.
package prune

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/NessDan/android-messages-pruning/internal/gm"
	"github.com/NessDan/android-messages-pruning/internal/scan"
	"github.com/NessDan/android-messages-pruning/internal/ui"
)

// Filters say which messages to delete. There's no size filter: Google reports no size for most
// older attachments, and for videos there's nothing to estimate one from.
type Filters struct {
	Types      map[string]bool // image, video, audio, other
	Before     time.Time       // only messages older than this; zero means any age
	Only, Skip []string        // conversation names or numbers
	SkipIDs    map[string]bool // conversations to leave alone, by ID
	Limit      int
}

// DefaultFilters: photos and videos, any age, any conversation.
func DefaultFilters() Filters {
	return Filters{Types: map[string]bool{"image": true, "video": true}}
}

// Candidate is one message that would be deleted.
type Candidate struct {
	Msg  gm.Message
	Conv *scan.Conv
	Size int64
}

// Select returns the messages matching f, oldest first.
func Select(inv *scan.Inventory, f Filters) []Candidate {
	var out []Candidate
	for _, c := range inv.Convs {
		if len(f.Only) > 0 && !Matches(c.Conversation, f.Only) {
			continue
		}
		if len(f.Skip) > 0 && Matches(c.Conversation, f.Skip) {
			continue
		}
		if f.SkipIDs[c.ID] {
			continue
		}
		for _, m := range c.Items {
			if m.HasText || !m.OnPhone || len(m.Media) == 0 {
				continue
			}
			size := m.MediaSize()
			if len(f.Types) > 0 && !f.Types[m.Category()] {
				continue
			}
			if !f.Before.IsZero() && !m.Time.Before(f.Before) {
				continue
			}
			out = append(out, Candidate{Msg: m, Conv: c, Size: size})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !a.Msg.Time.Equal(b.Msg.Time) {
			return a.Msg.Time.Before(b.Msg.Time)
		}
		return a.Msg.ID < b.Msg.ID
	})
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out
}

// StillPending drops candidates already deleted (Apply removes them from the inventory).
func StillPending(cands []Candidate) []Candidate {
	var out []Candidate
	for _, c := range cands {
		for _, m := range c.Conv.Items {
			if m.ID == c.Msg.ID {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

var nonDigits = regexp.MustCompile(`\D`)

// Matches reports whether a conversation matches any of the names or numbers given.
func Matches(c gm.Conversation, needles []string) bool {
	hay := []string{strings.ToLower(c.Name)}
	var numbers []string
	for _, m := range c.Members {
		hay = append(hay, strings.ToLower(m))
		if d := nonDigits.ReplaceAllString(m, ""); len(d) >= 7 {
			numbers = append(numbers, lastDigits(d))
		}
	}
	for _, n := range needles {
		n = strings.ToLower(strings.TrimSpace(n))
		if n == "" {
			continue
		}
		for _, h := range hay {
			if strings.Contains(h, n) {
				return true
			}
		}
		if d := nonDigits.ReplaceAllString(n, ""); len(d) >= 7 {
			for _, num := range numbers {
				if num == lastDigits(d) {
					return true
				}
			}
		}
	}
	return false
}

func lastDigits(d string) string {
	if len(d) > 10 {
		return d[len(d)-10:]
	}
	return d
}

var typeNames = map[string][2]string{
	"image": {"photo", "photos"}, "video": {"video", "videos"}, "audio": {"audio clip", "audio clips"},
	"other": {"file", "files"},
}

// DescribeRules is a one-line summary of the filters.
func DescribeRules(f Filters) string {
	var kinds []string
	for _, k := range []string{"image", "video", "audio", "other"} {
		if len(f.Types) == 0 || f.Types[k] {
			kinds = append(kinds, typeNames[k][1])
		}
	}
	parts := []string{fmt.Sprintf("%s, in messages with no text", strings.Join(kinds, ", "))}
	if f.Before.IsZero() {
		parts = append(parts, "any age")
	} else {
		parts = append(parts, "older than "+f.Before.Format("2006-01-02"))
	}
	if len(f.Only) > 0 {
		parts = append(parts, "only conversations matching "+quoteList(f.Only))
	}
	if len(f.Skip) > 0 {
		parts = append(parts, "skipping conversations matching "+quoteList(f.Skip))
	}
	if len(f.SkipIDs) > 0 {
		parts = append(parts, "skipping "+ui.Plural(len(f.SkipIDs), "conversation", "conversations"))
	}
	return strings.Join(parts, "; ")
}

func quoteList(items []string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = fmt.Sprintf("%q", s)
	}
	return strings.Join(q, ", ")
}

// Kinds counts candidates by kind and describes them, like "408 videos, 12 photos".
func Kinds(cands []Candidate) string {
	n := map[string]int{}
	for _, c := range cands {
		n[c.Msg.Category()]++
	}
	var parts []string
	for _, k := range []string{"video", "image", "audio", "other"} {
		if n[k] > 0 {
			parts = append(parts, ui.Plural(n[k], typeNames[k][0], typeNames[k][1]))
		}
	}
	return strings.Join(parts, ", ")
}

// PrintPlan shows what a prune would do.
func PrintPlan(w io.Writer, cands []Candidate, f Filters, apply bool, saveTo string) {
	title := "PRUNE PREVIEW"
	if apply {
		title = "PRUNE PLAN"
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, title)
	fmt.Fprintf(w, "  Rules: %s\n", DescribeRules(f))
	if f.Limit > 0 {
		fmt.Fprintf(w, "  Limited to the oldest %d.\n", f.Limit)
	}
	if len(cands) == 0 {
		fmt.Fprintln(w, "  Matches no messages.")
		return
	}
	fmt.Fprintf(w, "  Matches %s: %s\n", ui.Plural(len(cands), "message", "messages"), Kinds(cands))
	byConv := map[*scan.Conv]int{}
	for _, c := range cands {
		byConv[c.Conv]++
	}
	type convCount struct {
		c *scan.Conv
		n int
	}
	var convs []convCount
	for c, n := range byConv {
		convs = append(convs, convCount{c, n})
	}
	sort.Slice(convs, func(i, j int) bool {
		if convs[i].n != convs[j].n {
			return convs[i].n > convs[j].n
		}
		return convs[i].c.Name < convs[j].c.Name
	})
	fmt.Fprintln(w, "  Conversations most affected:")
	for _, cc := range convs[:min(8, len(convs))] {
		fmt.Fprintf(w, "    %8s  %s\n", ui.Count(cc.n), truncate(cc.c.Name, 70))
	}
	if len(convs) > 8 {
		fmt.Fprintf(w, "    … and %s more conversations\n", ui.Count(len(convs)-8))
	}
	first, last := cands[0].Msg.Time, cands[0].Msg.Time
	for _, c := range cands {
		if c.Msg.Time.Before(first) {
			first = c.Msg.Time
		}
		if c.Msg.Time.After(last) {
			last = c.Msg.Time
		}
	}
	fmt.Fprintf(w, "  Message dates: %s to %s\n", first.Format("2006-01-02"), last.Format("2006-01-02"))
	fmt.Fprintln(w, "  Only messages that are just a photo/video/file are deleted. Every message with text stays.")
	fmt.Fprintln(w, "  For the space this frees, compare Settings > Apps > Messages > Storage before and after.")
	if saveTo != "" {
		fmt.Fprintf(w, "  A copy of each is downloaded to %s first.\n", ui.Home(saveTo))
	}
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// Options for Apply.
type Options struct {
	Source     gm.Source
	Inventory  *scan.Inventory
	SaveInv    func() error
	JournalDir string
	SaveTo     string // optional folder for copies
	Rules      string
	Out        io.Writer
	// NoCheck: for a phone that sends no deletion notices, don't read deletions back either (it's
	// too slow to answer); trust its answer to each deletion and make one every checkedPace.
	NoCheck bool
	// OnProgress, if set, hears how far the run is, with the status line.
	OnProgress func(Progress)
}

// Progress is how far a run is.
type Progress struct {
	Done, Total int // messages tried so far, and in all
	Line        string
}

// The pace with no way to check: at three a second, a real phone fell minutes behind.
var checkedPace = time.Second

// Result of Apply.
type Result struct {
	Deleted     int // accepted by the phone, and taken out of the inventory
	Confirmed   int // of those, confirmed by the phone's deletion notice
	Unconfirmed int // accepted, but no notice by the end of the run
	Failed      int
	Saved       int
	Journal     string
	Verified    bool // deletions could be confirmed, by notices or by reading back
	Interrupted bool
	AlreadyGone int     // no longer on the phone, e.g. deleted by a run that stopped before confirming it
	CheckedBy   string  // "notices", "read-back" or "nothing"
	PerSecond   float64 // average pace while waiting for notices
}

// ErrStopped is returned when the run stops early because something looked wrong.
var ErrStopped = errors.New("stopped")

const (
	verifyEvery = 25
	maxUnseen   = 5 // messages the read-back can't find before msgprune stops checking
)

// Pacing for a busy phone. A phone accepts deletions at once and does the work afterwards. On a
// real phone, reading a conversation back took under a second for ~700 deletions made at three a
// second, then 24 s, 57 s and finally minutes, while deletions were still accepted at once.
var (
	slowReadBack    = 5 * time.Second // a read-back slower than this: the phone is falling behind
	cooldown        = 2 * time.Minute // pause before asking a phone that's falling behind again
	pollInterval    = time.Minute     // pause before asking a phone that didn't answer again
	phoneWait       = time.Hour       // how long to keep waiting for a phone before stopping
	stillThereGrace = time.Minute     // how long a phone may keep listing a message it agreed to delete
)

var errStillThere = errors.New("still listed")

// readBack asks the phone whether msg is still there, asking again while it doesn't answer.
func readBack(ctx context.Context, src gm.Source, msg gm.Message, waiting func(time.Duration)) (bool, error) {
	began := time.Now()
	for {
		present, err := src.StillThere(ctx, msg)
		if err == nil || !gm.IsTransient(err) || time.Since(began) >= phoneWait {
			return present, err
		}
		waiting(time.Since(began))
		select {
		case <-time.After(pollInterval):
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// confirmGone reads a just-deleted message back until the phone no longer lists it, giving a
// busy phone stillThereGrace to apply a deletion it accepted.
func confirmGone(ctx context.Context, src gm.Source, msg gm.Message, waiting func(time.Duration)) error {
	var listed time.Time
	for {
		still, err := readBack(ctx, src, msg, waiting)
		if err != nil {
			return err
		}
		if !still {
			return nil
		}
		if listed.IsZero() {
			listed = time.Now()
		} else if time.Since(listed) >= stillThereGrace {
			return errStillThere
		}
		select {
		case <-time.After(stillThereGrace / 10):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// catchUp pauses until the phone reads msg back quickly again, so deletions don't pile up faster
// than it works through them. A phone that answers, however slowly, after phoneWait gets the next
// deletions anyway; one that stopped answering ends the run.
func catchUp(ctx context.Context, src gm.Source, msg gm.Message, waiting func(time.Duration)) error {
	began := time.Now()
	for {
		waiting(time.Since(began))
		select {
		case <-time.After(cooldown):
		case <-ctx.Done():
			return ctx.Err()
		}
		asked := time.Now()
		_, err := src.StillThere(ctx, msg)
		switch {
		case err == nil && time.Since(asked) <= slowReadBack:
			return nil
		case err != nil && !gm.IsTransient(err):
			return err
		case time.Since(began) >= phoneWait:
			return err // nil if it answered, slowly
		}
	}
}

func signedOut(err error) bool {
	return errors.Is(err, gm.ErrSignInEnded) || errors.Is(err, gm.ErrUnpaired)
}

// How msgprune checks and paces deletions on this phone, decided on the first one it accepts.
type checking int

const (
	learning   checking = iota // until the first deletion the phone accepts is confirmed
	byNotices                  // the phone confirms deletions with notices: pace by them
	byReadBack                 // it doesn't: read deletions back, and pace by how quickly that answers
	unchecked                  // it doesn't, and --no-check: one deletion every checkedPace
)

var checkedBy = map[checking]string{byNotices: "notices", byReadBack: "read-back", unchecked: "nothing"}

const (
	maxFailedInARow  = 5 // failures other than refusals
	maxRefusedInARow = 25
)

// Apply deletes the candidates, in order.
func Apply(ctx context.Context, cands []Candidate, o Options) (res Result, err error) {
	if err := os.MkdirAll(o.JournalDir, 0o700); err != nil {
		return res, err
	}
	res.Journal = filepath.Join(o.JournalDir, time.Now().Format("20060102-150405")+"-prune.jsonl")
	jf, err := os.OpenFile(res.Journal, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return res, err
	}
	defer jf.Close()
	journal := func(event string, fields map[string]any) {
		rec := map[string]any{"t": time.Now().Format(time.RFC3339), "event": event}
		for k, v := range fields {
			rec[k] = v
		}
		data, _ := json.Marshal(rec)
		_, _ = jf.Write(append(data, '\n'))
	}
	journal("run_start", map[string]any{"rules": o.Rules, "messages": len(cands), "save_to": o.SaveTo,
		"no_check": o.NoCheck})

	p := newPacer(o.Source.DeletedNotices())
	mode := learning
	var pacedSince time.Time // when deletions started waiting for notices
	pacedCount := 0
	defer func() {
		for _, d := range p.outstanding {
			journal("unconfirmed", d.info)
		}
		res.Unconfirmed = p.lost + len(p.outstanding)
		res.CheckedBy = checkedBy[mode]
		if took := time.Since(pacedSince); mode == byNotices && pacedCount > 1 && took > 0 {
			res.PerSecond = float64(pacedCount) / took.Seconds()
		}
		journal("run_end", map[string]any{"deleted": res.Deleted, "confirmed": res.Confirmed, "unconfirmed": res.Unconfirmed,
			"failed": res.Failed, "saved": res.Saved, "interrupted": res.Interrupted,
			"checked_by": res.CheckedBy, "per_second": res.PerSecond})
		if o.SaveInv != nil {
			_ = o.SaveInv()
		}
	}()

	progress := ui.NewProgress()
	show := func(done int, line string) {
		progress.Update(line)
		if o.OnProgress != nil {
			o.OnProgress(Progress{Done: done, Total: len(cands), Line: line})
		}
	}
	start := time.Now()
	refused, failed := 0, 0 // in a row
	canVerify := false      // byReadBack: the read-back has found a message, so it can confirm deletions
	unseen := 0             // byReadBack: messages it didn't find before that

	accept := func(c Candidate, info map[string]any) {
		res.Deleted++
		c.Conv.RemoveItem(c.Msg.ID)
		journal("deleted", info)
		if o.SaveInv != nil && res.Deleted%25 == 0 {
			_ = o.SaveInv()
		}
	}
	confirmed := func(n int) {
		res.Confirmed += n
		if n > 0 {
			res.Verified = true
		}
	}
	// notConfirmed turns a failed read-back of a deleted message into the error that stops the run.
	notConfirmed := func(c Candidate, info map[string]any, err error) error {
		switch {
		case signedOut(err):
			journal("connection_lost", merge(info, map[string]any{"error": err.Error()}))
			return err
		case errors.Is(err, errStillThere):
			journal("verify_failed", info)
			return fmt.Errorf("%w: the phone said it deleted a message from %s (%s) but it's still there, so msgprune stopped",
				ErrStopped, c.Msg.Time.Format("2006-01-02"), c.Conv.Name)
		default:
			journal("verify_unavailable", merge(info, map[string]any{"error": err.Error()}))
			return fmt.Errorf("%w: the phone accepted deleting a message from %s (%s) but then stopped answering (%v), "+
				"so msgprune couldn't confirm it. Run the same command again later to carry on",
				ErrStopped, c.Msg.Time.Format("2006-01-02"), c.Conv.Name, err)
		}
	}

loop:
	for i, c := range cands {
		if ctx.Err() != nil {
			res.Interrupted = true
			break
		}
		head := fmt.Sprintf("Deleting %s/%s", ui.Count(i), ui.Count(len(cands)))
		status := head
		if took := time.Since(pacedSince); mode == byNotices && pacedCount > 1 {
			status += fmt.Sprintf(" · %.1f a second", float64(pacedCount)/took.Seconds())
		}
		show(i, status+ui.ETA(start, i, len(cands)))
		waiting := func(waited time.Duration) {
			show(i, fmt.Sprintf("%s · waiting for the phone to answer (%s)", status, ui.Duration(waited)))
		}
		// While waiting, the line leads with that: a narrow terminal cuts off the end of it.
		confirming := func(waited time.Duration) {
			if waited >= 3*time.Second {
				show(i, fmt.Sprintf("%s · waiting for the phone to confirm (%s)", head, ui.Duration(waited)))
			}
		}
		catchingUp := func(waited time.Duration) {
			show(i, fmt.Sprintf("%s · letting the phone catch up on deletions (%s)", status, ui.Duration(waited)))
		}
		info := map[string]any{"message": c.Msg.ID, "conversation": c.Conv.Name,
			"time": c.Msg.Time.Format(time.RFC3339), "size": c.Size, "type": c.Msg.Category()}

		if o.SaveTo != "" {
			files, err := saveCopies(ctx, o.Source, c, o.SaveTo)
			if err != nil {
				if ctx.Err() != nil {
					res.Interrupted = true
					break
				}
				res.Failed++
				journal("save_failed", merge(info, map[string]any{"error": err.Error()}))
				continue
			}
			res.Saved += len(files)
			journal("saved", merge(info, map[string]any{"files": files}))
		}

		// Pace. Without notices, read the message back before deleting it: every message until
		// that has found one, then every verifyEvery-th. One that isn't there any more is skipped.
		check := mode == byReadBack && ((!canVerify && unseen < maxUnseen) || (canVerify && i%verifyEvery == 0))
		gone := false
		switch {
		case mode == byNotices:
			for _, d := range p.expire() {
				journal("unconfirmed", d.info)
			}
			if len(p.outstanding) > maxBehind {
				journal("paused", map[string]any{"unconfirmed": len(p.outstanding)})
			}
			for len(p.outstanding) > maxBehind || (p.silent() && len(p.outstanding) > resumeBelow) {
				if p.silent() {
					progress.Done("")
					return res, fmt.Errorf("%w: the phone hasn't confirmed a deletion for %s, so msgprune stopped. "+
						"Run the same command again later to carry on", ErrStopped, ui.Duration(silenceStop))
				}
				show(i, fmt.Sprintf("%s · letting the phone catch up (%d unconfirmed)", head, len(p.outstanding)))
				select {
				case id := <-p.notices:
					if p.got(id) {
						confirmed(1)
					}
				case <-time.After(noticeTick):
					for _, d := range p.expire() {
						journal("unconfirmed", d.info)
					}
				case <-ctx.Done():
					res.Interrupted = true
					break loop
				}
				if len(p.outstanding) <= resumeBelow {
					break
				}
			}
		case mode == unchecked:
			select {
			case <-time.After(checkedPace):
			case <-ctx.Done():
				res.Interrupted = true
				break loop
			}
		case check:
			asked := time.Now()
			present, err := readBack(ctx, o.Source, c.Msg, waiting)
			if err == nil {
				if took := time.Since(asked); took > slowReadBack {
					journal("phone_slow", merge(info, map[string]any{"read_back_seconds": int(took.Seconds())}))
					err = catchUp(ctx, o.Source, c.Msg, catchingUp)
				}
			}
			if err != nil {
				if ctx.Err() != nil {
					res.Interrupted = true
					break loop
				}
				progress.Done("")
				if signedOut(err) {
					journal("connection_lost", merge(info, map[string]any{"error": err.Error()}))
					return res, err
				}
				journal("verify_unavailable", merge(info, map[string]any{"error": err.Error()}))
				return res, fmt.Errorf("%w: the phone stopped answering (%v), so msgprune couldn't check its deletions. "+
					"Run the same command again later to carry on", ErrStopped, err)
			}
			switch {
			case present:
				canVerify = true
			case canVerify:
				gone = true
			default:
				gone = true
				if unseen++; unseen == maxUnseen {
					journal("verify_unavailable", merge(info, map[string]any{"error": "the read-back found none of the first messages"}))
				}
			}
		}

		if err := o.Source.DeleteMessage(ctx, c.Msg); err != nil {
			if ctx.Err() != nil {
				res.Interrupted = true
				break
			}
			if signedOut(err) {
				progress.Done("")
				journal("connection_lost", merge(info, map[string]any{"error": err.Error()}))
				return res, err
			}
			if gone && errors.Is(err, gm.ErrDeleteRefused) {
				// Most likely deleted by an earlier run that stopped before it could confirm it.
				res.AlreadyGone++
				c.Conv.RemoveItem(c.Msg.ID)
				journal("already_gone", info)
				continue
			}
			res.Failed++
			journal("delete_failed", merge(info, map[string]any{"error": err.Error()}))
			// A refusal is most likely a message that's already gone (deleted by a run that was cut
			// off before it could confirm or save that), so it leaves the inventory, where it would
			// fail again every run; a scan brings it back if it's still there. It takes many in a
			// row to stop the run.
			if errors.Is(err, gm.ErrDeleteRefused) {
				c.Conv.RemoveItem(c.Msg.ID)
				if refused++; refused >= maxRefusedInARow {
					progress.Done("")
					return res, fmt.Errorf("%w: the phone refused %d deletions in a row (last: %v); run the same command again later",
						ErrStopped, refused, err)
				}
			} else if failed++; failed >= maxFailedInARow {
				progress.Done("")
				return res, fmt.Errorf("%w: %d deletions in a row failed (last: %v); run the same command again later",
					ErrStopped, failed, err)
			}
			continue
		}
		refused, failed = 0, 0

		switch mode {
		case learning:
			// Does this phone confirm deletions with notices? The first one tells.
			p.sent(c.Msg.ID, pending{sent: time.Now(), info: info})
			n, ok := p.waitFor(ctx, c.Msg.ID, firstNotice, confirming)
			confirmed(n)
			if ok {
				mode = byNotices
				pacedSince, pacedCount = time.Now(), 1
				accept(c, info)
				journal("checking", map[string]any{"by": "notices"})
				continue
			}
			delete(p.outstanding, c.Msg.ID)
			if ctx.Err() != nil {
				res.Interrupted = true
				break loop
			}
			if o.NoCheck {
				mode = unchecked
				accept(c, info)
				journal("checking", map[string]any{"by": "nothing"})
				continue
			}
			if err := confirmGone(ctx, o.Source, c.Msg, waiting); err != nil {
				if ctx.Err() != nil {
					res.Interrupted = true
					break loop
				}
				progress.Done("")
				return res, notConfirmed(c, info, err)
			}
			mode = byReadBack
			res.Verified = true
			accept(c, info)
			journal("checking", map[string]any{"by": "read-back"})
		case byNotices:
			p.sent(c.Msg.ID, pending{sent: time.Now(), info: info})
			accept(c, info)
			pacedCount++
			n, _ := p.waitFor(ctx, c.Msg.ID, noticeWait, confirming)
			confirmed(n)
			if ctx.Err() != nil {
				res.Interrupted = true
				break loop
			}
		case byReadBack:
			if check && canVerify && !gone {
				if err := confirmGone(ctx, o.Source, c.Msg, waiting); err != nil {
					if ctx.Err() != nil {
						res.Interrupted = true
						break loop
					}
					progress.Done("")
					return res, notConfirmed(c, info, err)
				}
				res.Verified = true
			}
			accept(c, info)
		default:
			accept(c, info)
		}
	}

	// Wait for the last notices, for as long as they keep coming (up to finishWait between two).
	if mode == byNotices && !res.Interrupted {
		deadline := time.Now().Add(finishWait)
	wait:
		for len(p.outstanding) > 0 && time.Now().Before(deadline) {
			show(len(cands), fmt.Sprintf("Deleted %s/%s · waiting for the phone to confirm the last %d",
				ui.Count(res.Deleted), ui.Count(len(cands)), len(p.outstanding)))
			select {
			case id := <-p.notices:
				if p.got(id) {
					confirmed(1)
					deadline = time.Now().Add(finishWait) // still coming: keep waiting
				}
			case <-time.After(noticeTick):
			case <-ctx.Done():
				res.Interrupted = true
				break wait
			}
		}
	}
	confirmed(p.take())
	line := fmt.Sprintf("Deleted %s/%s", ui.Count(res.Deleted), ui.Count(len(cands)))
	progress.Done(line)
	return res, nil
}

func merge(a, b map[string]any) map[string]any {
	out := make(map[string]any, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

var unsafeName = regexp.MustCompile(`[^\p{L}\p{N} .,()\[\]+\-&'@#_]`)

func safeName(s string, max int) string {
	s = strings.TrimSpace(unsafeName.ReplaceAllString(s, "_"))
	s = strings.Trim(s, ".")
	if r := []rune(s); len(r) > max {
		s = strings.TrimSpace(string(r[:max]))
	}
	if s == "" {
		return "unknown"
	}
	return s
}

func extFor(m gm.Media) string {
	if ext := strings.ToLower(filepath.Ext(m.Name)); len(ext) > 1 && len(ext) <= 6 {
		return ext
	}
	switch m.MimeType {
	case "image/jpeg":
		return ".jpg"
	case "video/mp4":
		return ".mp4"
	case "audio/mp4":
		return ".m4a"
	}
	if exts, _ := mime.ExtensionsByType(m.MimeType); len(exts) > 0 {
		return exts[0]
	}
	return ".bin"
}

// saveCopies downloads every attachment of a message and checks the byte counts.
func saveCopies(ctx context.Context, src gm.Source, c Candidate, root string) ([]string, error) {
	dir := filepath.Join(root, safeName(c.Conv.Name, 80))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	dirLabel := "received"
	if c.Msg.Outgoing {
		dirLabel = "sent"
	}
	var files []string
	for n, m := range c.Msg.Media {
		name := fmt.Sprintf("%s_%s_%s", c.Msg.Time.Format("2006-01-02_15-04-05"), dirLabel, safeName(c.Msg.ID, 40))
		if len(c.Msg.Media) > 1 {
			name += fmt.Sprintf("_%d", n+1)
		}
		path := filepath.Join(dir, name+extFor(m))
		// Only a size the phone reported can check a download; most older sizes are estimates.
		known := m.Size > 0 && !m.Estimated
		if st, err := os.Stat(path); err == nil && (!known || st.Size() == m.Size) {
			files = append(files, path) // saved on an earlier run (a copy gets its name only once complete)
			continue
		}
		body, err := src.DownloadMedia(ctx, m)
		if err != nil {
			return files, fmt.Errorf("downloading: %w", err)
		}
		tmp := path + ".partial"
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			body.Close()
			return files, err
		}
		written, err := io.Copy(f, body)
		body.Close()
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil && known && written != m.Size {
			err = fmt.Errorf("got %d bytes, expected %d", written, m.Size)
		}
		if err != nil {
			os.Remove(tmp)
			return files, err
		}
		if err := os.Rename(tmp, path); err != nil {
			return files, err
		}
		_ = os.Chtimes(path, c.Msg.Time, c.Msg.Time)
		files = append(files, path)
	}
	return files, nil
}
