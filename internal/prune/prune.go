// Package prune picks photo/video messages to delete and deletes them carefully.
//
// Safety rules, all enforced here:
//   - Only messages made entirely of attachments are candidates. Anything with text, a subject
//     or a location is never deleted.
//   - Attachments that were never downloaded or have expired aren't candidates (deleting them
//     wouldn't free anything).
//   - The first deletion is checked by reading the conversation back; if the phone says it
//     deleted a message that is still there, the run stops. Every 25th deletion is re-checked.
//   - With --save-to, each attachment is downloaded and its size checked before its message is
//     deleted; a message whose copy failed is left alone.
//   - Everything done is written to a journal (JSON lines) as it happens.
package prune

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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
	OnlyIDs    map[string]bool // only these conversations, by ID
	SkipIDs    map[string]bool // conversations to leave alone, by ID
	SkipPinned bool
	GroupMode  string // "", "all", "skip", "only"
	Direction  string // "", "all", "sent", "received"
	Protocol   string // "", "all", "rcs", "mms"
	Limit      int
}

func normEnum(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// Validate checks that enum-style filter fields and media types contain supported values.
func (f Filters) Validate() error {
	for k := range f.Types {
		if _, ok := typeNames[k]; !ok {
			return fmt.Errorf("unknown media type %q (want image, video, audio, or other)", k)
		}
	}
	switch normEnum(f.GroupMode) {
	case "", "all", "skip", "only":
	default:
		return fmt.Errorf("unknown group mode %q (want all, skip, or only)", f.GroupMode)
	}
	switch normEnum(f.Direction) {
	case "", "all", "sent", "received":
	default:
		return fmt.Errorf("unknown direction %q (want all, sent, or received)", f.Direction)
	}
	switch normEnum(f.Protocol) {
	case "", "all", "rcs", "mms":
	default:
		return fmt.Errorf("unknown protocol %q (want all, rcs, or mms)", f.Protocol)
	}
	return nil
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
	groupMode := normEnum(f.GroupMode)
	direction := normEnum(f.Direction)
	protocol := normEnum(f.Protocol)
	var out []Candidate
	for _, c := range inv.Convs {
		if f.SkipPinned && c.Pinned {
			continue
		}
		switch groupMode {
		case "skip":
			if c.IsGroup {
				continue
			}
		case "only":
			if !c.IsGroup {
				continue
			}
		}
		if len(f.Only) > 0 && !Matches(c.Conversation, f.Only) {
			continue
		}
		if len(f.Skip) > 0 && Matches(c.Conversation, f.Skip) {
			continue
		}
		if len(f.OnlyIDs) > 0 && !f.OnlyIDs[c.ID] {
			continue
		}
		if f.SkipIDs[c.ID] {
			continue
		}
		for _, m := range c.Items {
			if m.HasText || !m.OnPhone || len(m.Media) == 0 {
				continue
			}
			switch direction {
			case "sent":
				if !m.Outgoing {
					continue
				}
			case "received":
				if m.Outgoing {
					continue
				}
			}
			switch protocol {
			case "rcs":
				if m.Kind != "rcs" {
					continue
				}
			case "mms":
				if m.Kind != "mms" {
					continue
				}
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
	if len(kinds) == 0 {
		kinds = []string{"no media types"}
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
	if len(f.OnlyIDs) > 0 {
		parts = append(parts, "only "+ui.Plural(len(f.OnlyIDs), "conversation", "conversations"))
	}
	if len(f.SkipIDs) > 0 {
		parts = append(parts, "skipping "+ui.Plural(len(f.SkipIDs), "conversation", "conversations"))
	}
	if f.SkipPinned {
		parts = append(parts, "skipping pinned conversations")
	}
	switch normEnum(f.GroupMode) {
	case "skip":
		parts = append(parts, "skipping group chats")
	case "only":
		parts = append(parts, "group chats only")
	}
	switch normEnum(f.Direction) {
	case "sent":
		parts = append(parts, "sent only")
	case "received":
		parts = append(parts, "received only")
	}
	switch normEnum(f.Protocol) {
	case "rcs":
		parts = append(parts, "RCS only")
	case "mms":
		parts = append(parts, "MMS only")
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

// BackupPlan summarizes how many candidates can be downloaded by --save-to.
type BackupPlan struct {
	Downloadable int
	PhoneUpload  int
	MissingKey   int
	KnownBytes   int64
}

// CheckBackup inspects candidates for --save-to: attachments need either a cached ID + decryption
// key, or a PartID so msgprune can ask the phone to upload them on demand.
func CheckBackup(cands []Candidate) BackupPlan {
	var bp BackupPlan
	for _, c := range cands {
		if len(c.Msg.Media) == 0 {
			continue
		}
		allDirect := true
		allRetrievable := true
		for _, m := range c.Msg.Media {
			direct := m.ID != "" && len(m.Key) > 0
			if !direct {
				allDirect = false
				if m.PartID == "" {
					allRetrievable = false
				}
			}
			if m.Size > 0 {
				bp.KnownBytes += m.Size
			}
		}
		switch {
		case allDirect:
			bp.Downloadable++
		case allRetrievable:
			bp.Downloadable++
			bp.PhoneUpload++
		default:
			bp.MissingKey++
		}
	}
	return bp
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
		bp := CheckBackup(cands)
		if bp.PhoneUpload > 0 {
			fmt.Fprintf(w, "  Note: %s will be requested from your phone on demand before deleting.\n",
				ui.Plural(bp.PhoneUpload, "older message", "older messages"))
		}
		if bp.MissingKey > 0 {
			fmt.Fprintf(w, "  Warning: %s missing a download key and cannot be saved (%s downloadable).\n",
				ui.Plural(bp.MissingKey, "message is", "messages are"),
				ui.Plural(bp.Downloadable, "message is", "messages are"))
		}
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
	// NoCheck: for a phone that sends no deletion notices, don't read deletions back either (it's
	// too slow to answer); trust its answer to each deletion and make one every checkedPace.
	NoCheck bool
	// FastTimers uses millisecond pacing timers locally without mutating package globals (for fake-backend tests).
	FastTimers bool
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
	Deleted      int    // accepted by the phone, and taken out of the inventory
	DeletedKinds string // kinds actually accepted, e.g. "3 videos, 2 photos"
	Confirmed    int    // of those, confirmed by the phone's deletion notice
	Unconfirmed  int    // accepted, but no notice by the end of the run
	Failed       int
	Saved        int
	Journal      string
	Verified     bool // deletions could be confirmed, by notices or by reading back
	Interrupted  bool
	AlreadyGone  int     // no longer on the phone, e.g. deleted by a run that stopped before confirming it
	CheckedBy    string  // "notices", "read-back" or "nothing"
	PerSecond    float64 // average pace while waiting for notices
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
func readBack(ctx context.Context, src gm.Source, msg gm.Message, waiting func(time.Duration), cfg pacing) (bool, error) {
	began := time.Now()
	for {
		present, err := src.StillThere(ctx, msg)
		if err == nil || !gm.IsTransient(err) || time.Since(began) >= cfg.phoneWait {
			return present, err
		}
		waiting(time.Since(began))
		select {
		case <-time.After(cfg.pollInterval):
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// confirmGone reads a just-deleted message back until the phone no longer lists it, giving a
// busy phone stillThereGrace to apply a deletion it accepted.
func confirmGone(ctx context.Context, src gm.Source, msg gm.Message, waiting func(time.Duration), cfg pacing) error {
	var listed time.Time
	for {
		still, err := readBack(ctx, src, msg, waiting, cfg)
		if err != nil {
			return err
		}
		if !still {
			return nil
		}
		if listed.IsZero() {
			listed = time.Now()
		} else if time.Since(listed) >= cfg.stillThereGrace {
			return errStillThere
		}
		select {
		case <-time.After(max(cfg.stillThereGrace/10, time.Millisecond)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// catchUp pauses until the phone reads msg back quickly again, so deletions don't pile up faster
// than it works through them. A phone that answers, however slowly, after phoneWait gets the next
// deletions anyway; one that stopped answering ends the run.
func catchUp(ctx context.Context, src gm.Source, msg gm.Message, waiting func(time.Duration), cfg pacing) error {
	began := time.Now()
	for {
		waiting(time.Since(began))
		select {
		case <-time.After(cfg.cooldown):
		case <-ctx.Done():
			return ctx.Err()
		}
		asked := time.Now()
		_, err := src.StillThere(ctx, msg)
		switch {
		case err == nil && time.Since(asked) <= cfg.slowReadBack:
			return nil
		case err != nil && !gm.IsTransient(err):
			return err
		case time.Since(began) >= cfg.phoneWait:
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

var (
	minFreeAfterBackup uint64 = 5_000_000_000
	diskFree                  = freeDiskBytes
)

// Apply deletes the candidates, in order.
func Apply(ctx context.Context, cands []Candidate, o Options) (res Result, err error) {
	if err := os.MkdirAll(o.JournalDir, 0o700); err != nil {
		return res, err
	}
	var store *backupStore
	if o.SaveTo != "" {
		if err := os.MkdirAll(o.SaveTo, 0o700); err != nil {
			return res, err
		}
		store, err = newBackupStore(o.SaveTo)
		if err != nil {
			return res, err
		}
		var need uint64
		for _, c := range cands {
			for n, m := range c.Msg.Media {
				if m.Size <= 0 {
					continue
				}
				if _, ok := validCachedBackup(backupTargetPath(o.SaveTo, c, n, m), m); ok {
					continue
				}
				sz := uint64(m.Size)
				if sz > math.MaxUint64-need {
					need = math.MaxUint64
				} else {
					need += sz
				}
			}
		}
		free, derr := diskFree(o.SaveTo)
		if derr != nil && !errors.Is(derr, errors.ErrUnsupported) {
			return res, derr
		}
		if derr == nil {
			needed := minFreeAfterBackup + need
			if need > math.MaxUint64-minFreeAfterBackup {
				needed = math.MaxUint64
			}
			if free < needed {
				return res, fmt.Errorf("%w: not enough free disk space in %s (have %s, need %s plus %s spare)",
					ErrStopped, ui.Home(o.SaveTo), ui.SizeUint64(free), ui.SizeUint64(need), ui.SizeUint64(minFreeAfterBackup))
			}
		}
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

	cfg := defaultPacing(o.FastTimers)
	p := newPacer(o.Source.DeletedNotices(), cfg)
	mode := learning
	var pacedSince time.Time // when deletions started waiting for notices
	pacedCount := 0
	var accepted []Candidate
	defer func() {
		for _, d := range p.outstanding {
			journal("unconfirmed", d.info)
		}
		res.DeletedKinds = Kinds(accepted)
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
	lastInvSave := time.Now()
	refused, failed, saveFailed := 0, 0, 0 // in a row
	canVerify := false                     // byReadBack: the read-back has found a message, so it can confirm deletions
	unseen := 0                            // byReadBack: messages it didn't find before that
	reconciledViaReadBack := false         // byNotices: push notices paused (e.g. locked screen) and StillThere reconciled them

	accept := func(c Candidate, info map[string]any) {
		res.Deleted++
		accepted = append(accepted, c)
		c.Conv.RemoveItem(c.Msg.ID)
		journal("deleted", info)
		if o.SaveInv != nil && res.Deleted%25 == 0 && time.Since(lastInvSave) >= 5*time.Second {
			_ = o.SaveInv()
			lastInvSave = time.Now()
		}
	}
	// unaccept reverses accept when StillThere confirms the phone never actually removed a message.
	unaccept := func(c Candidate) {
		found := false
		for _, m := range c.Conv.Items {
			if m.ID == c.Msg.ID {
				found = true
				break
			}
		}
		if !found {
			c.Conv.Items = append(c.Conv.Items, c.Msg)
		}
		for j := len(accepted) - 1; j >= 0; j-- {
			if accepted[j].Msg.ID == c.Msg.ID {
				accepted = append(accepted[:j], accepted[j+1:]...)
				if res.Deleted > 0 {
					res.Deleted--
				}
				break
			}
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
			"time": c.Msg.Time.Format(time.RFC3339), "type": c.Msg.Category()}
		if c.Size > 0 {
			info["size"] = c.Size
		}

		if o.SaveTo != "" {
			if free, derr := diskFree(o.SaveTo); derr == nil && free < minFreeAfterBackup {
				progress.Done("")
				journal("save_failed", merge(info, map[string]any{"error": "not enough free disk space"}))
				return res, fmt.Errorf("%w: free disk space in %s dropped below %s",
					ErrStopped, ui.Home(o.SaveTo), ui.SizeUint64(minFreeAfterBackup))
			}
			files, err := saveCopies(ctx, o.Source, c, o.SaveTo, store)
			if len(files) > 0 {
				res.Saved += len(files)
				journal("saved", merge(info, map[string]any{"files": files}))
			}
			if err != nil {
				if ctx.Err() != nil {
					res.Interrupted = true
					break
				}
				if signedOut(err) {
					progress.Done("")
					journal("connection_lost", merge(info, map[string]any{"error": err.Error()}))
					return res, err
				}
				res.Failed++
				journal("save_failed", merge(info, map[string]any{"error": err.Error()}))
				if saveFailed++; saveFailed >= maxFailedInARow {
					progress.Done("")
					return res, fmt.Errorf("%w: %d backups in a row failed (last: %v); run the same command again later",
						ErrStopped, saveFailed, err)
				}
				continue
			}
			saveFailed = 0
		}

		// Pace. Without notices, read the message back before deleting it: every message until
		// that has found one, then every verifyEvery-th. One that isn't there any more is skipped.
		check := mode == byReadBack && ((!canVerify && unseen < maxUnseen) || (canVerify && i%verifyEvery == 0))
		gone := false
		switch {
		case mode == byNotices:
			// reconcileOutstanding probes unconfirmed deletions via StillThere when push notices
			// stop arriving (e.g. Android screen locked): confirms already-deleted messages,
			// retries still-present messages once, and restores persistently undeleted items to
			// inventory.json before stopping.
			reconcileOutstanding := func() (bool, error) {
				if o.NoCheck || len(p.outstanding) == 0 {
					return false, nil
				}
				sawPresent := false
				for _, id := range p.oldestIDs() {
					if n := p.take(); n > 0 {
						confirmed(n)
					}
					if !sawPresent && len(p.outstanding) <= cfg.resumeBelow && !p.silent() {
						break
					}
					d, ok := p.outstanding[id]
					if !ok {
						continue
					}
					show(i, fmt.Sprintf("%s · checking unconfirmed deletions on your phone (%d left)", head, len(p.outstanding)))
					asked := time.Now()
					present, checkErr := o.Source.StillThere(ctx, d.cand.Msg)
					if ctx.Err() != nil {
						res.Interrupted = true
						return true, nil
					}
					if checkErr != nil {
						if signedOut(checkErr) {
							progress.Done("")
							journal("connection_lost", merge(d.info, map[string]any{"error": checkErr.Error()}))
							return false, checkErr
						}
						return false, nil
					}
					if time.Since(asked) > cfg.slowReadBack {
						return false, nil
					}
					if !present {
						if p.got(id) {
							confirmed(1)
							reconciledViaReadBack = true
							journal("confirmed_readback", d.info)
						}
						continue
					}
					sawPresent = true
					reconciledViaReadBack = true
					if !d.retried {
						delErr := o.Source.DeleteMessage(ctx, d.cand.Msg)
						if ctx.Err() != nil {
							res.Interrupted = true
							return true, nil
						}
						if delErr != nil {
							if signedOut(delErr) {
								progress.Done("")
								journal("connection_lost", merge(d.info, map[string]any{"error": delErr.Error()}))
								return false, delErr
							}
							if errors.Is(delErr, gm.ErrDeleteRefused) {
								still, rerr := o.Source.StillThere(ctx, d.cand.Msg)
								if ctx.Err() != nil {
									res.Interrupted = true
									return true, nil
								}
								if rerr == nil && !still {
									if p.got(id) {
										confirmed(1)
										reconciledViaReadBack = true
										journal("confirmed_readback", d.info)
									}
									continue
								}
							}
						} else {
							d.sent = time.Now()
							d.retried = true
							p.outstanding[id] = d
							p.waitingSince = d.sent
							journal("retried_delete", d.info)
						}
						continue
					}
					if time.Since(d.sent) >= cfg.stillThereGrace {
						restored := 0
						for _, remID := range p.oldestIDs() {
							rd, exists := p.outstanding[remID]
							if !exists {
								continue
							}
							remPresent := remID == id
							if !remPresent {
								pStill, pErr := o.Source.StillThere(ctx, rd.cand.Msg)
								if pErr == nil && !pStill {
									if p.got(remID) {
										confirmed(1)
										reconciledViaReadBack = true
										journal("confirmed_readback", rd.info)
									}
									continue
								}
								remPresent = true
							}
							if remPresent {
								unaccept(rd.cand)
								p.forget(remID)
								journal("restored_unconfirmed", rd.info)
								restored++
							}
						}
						return false, fmt.Errorf("%w: the phone accepted %s without removing them (restored to your scan list); "+
							"unlock Google Messages on your phone and try again", ErrStopped, ui.Plural(restored, "deletion", "deletions"))
					}
				}
				return false, nil
			}
			if p.silent() {
				interrupted, rerr := reconcileOutstanding()
				if interrupted {
					break loop
				}
				if rerr != nil {
					progress.Done("")
					return res, rerr
				}
				if p.silent() {
					progress.Done("")
					return res, fmt.Errorf("%w: the phone hasn't confirmed a deletion for %s, so msgprune stopped. "+
						"Run the same command again later to carry on", ErrStopped, ui.Duration(cfg.silenceStop))
				}
			}
			for _, d := range p.expire() {
				journal("unconfirmed", d.info)
			}
			if len(p.outstanding) > cfg.maxBehind {
				journal("paused", map[string]any{"unconfirmed": len(p.outstanding)})
			}
			pauseIdle := time.Now()
			for len(p.outstanding) > cfg.maxBehind || p.silent() {
				if p.silent() {
					interrupted, rerr := reconcileOutstanding()
					if interrupted {
						break loop
					}
					if rerr != nil {
						progress.Done("")
						return res, rerr
					}
					if p.silent() {
						progress.Done("")
						return res, fmt.Errorf("%w: the phone hasn't confirmed a deletion for %s, so msgprune stopped. "+
							"Run the same command again later to carry on", ErrStopped, ui.Duration(cfg.silenceStop))
					}
					pauseIdle = time.Now()
					if len(p.outstanding) <= cfg.resumeBelow {
						break
					}
				}
				show(i, fmt.Sprintf("%s · letting the phone catch up (%d unconfirmed)", head, len(p.outstanding)))
				select {
				case id := <-p.notices:
					if p.got(id) {
						confirmed(1)
						pauseIdle = time.Now()
					}
				case <-time.After(cfg.noticeTick):
					for _, d := range p.expire() {
						journal("unconfirmed", d.info)
					}
				case <-ctx.Done():
					res.Interrupted = true
					break loop
				}
				if len(p.outstanding) <= cfg.resumeBelow {
					break
				}
				if !o.NoCheck && len(p.outstanding) > cfg.maxBehind && time.Since(pauseIdle) >= cfg.reconcileWait {
					interrupted, rerr := reconcileOutstanding()
					if interrupted {
						break loop
					}
					if rerr != nil {
						progress.Done("")
						return res, rerr
					}
					pauseIdle = time.Now()
					if len(p.outstanding) <= cfg.resumeBelow {
						break
					}
				}
			}
		case mode == unchecked:
			select {
			case <-time.After(cfg.checkedPace):
			case <-ctx.Done():
				res.Interrupted = true
				break loop
			}
		case check:
			asked := time.Now()
			present, err := readBack(ctx, o.Source, c.Msg, waiting, cfg)
			if err == nil {
				if took := time.Since(asked); took > cfg.slowReadBack {
					journal("phone_slow", merge(info, map[string]any{"read_back_seconds": int(took.Seconds())}))
					err = catchUp(ctx, o.Source, c.Msg, catchingUp, cfg)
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
			if errors.Is(err, gm.ErrDeleteRefused) {
				if !gone && !o.NoCheck {
					present, checkErr := o.Source.StillThere(ctx, c.Msg)
					if ctx.Err() != nil {
						res.Interrupted = true
						break
					}
					if checkErr != nil {
						if signedOut(checkErr) {
							progress.Done("")
							journal("connection_lost", merge(info, map[string]any{"error": checkErr.Error()}))
							return res, checkErr
						}
					} else if !present {
						gone = true
					}
				}
				if gone {
					// Confirmed missing on the phone (most likely deleted by an earlier cut-off run).
					res.AlreadyGone++
					c.Conv.RemoveItem(c.Msg.ID)
					journal("already_gone", info)
					refused = 0
					continue
				}
				res.Failed++
				journal("delete_failed", merge(info, map[string]any{"error": err.Error()}))
				if refused++; refused >= maxRefusedInARow {
					progress.Done("")
					return res, fmt.Errorf("%w: the phone refused %d deletions in a row (last: %v); run the same command again later",
						ErrStopped, refused, err)
				}
				continue
			}
			res.Failed++
			journal("delete_failed", merge(info, map[string]any{"error": err.Error()}))
			if failed++; failed >= maxFailedInARow {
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
			p.sent(c.Msg.ID, pending{sent: time.Now(), cand: c, info: info})
			n, ok := p.waitFor(ctx, c.Msg.ID, cfg.firstNotice, confirming)
			confirmed(n)
			if ok {
				mode = byNotices
				pacedSince, pacedCount = time.Now(), 1
				accept(c, info)
				journal("checking", map[string]any{"by": "notices"})
				continue
			}
			p.forget(c.Msg.ID)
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
			if err := confirmGone(ctx, o.Source, c.Msg, waiting, cfg); err != nil {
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
			p.sent(c.Msg.ID, pending{sent: time.Now(), cand: c, info: info})
			accept(c, info)
			pacedCount++
			n, _ := p.waitFor(ctx, c.Msg.ID, cfg.noticeWait, confirming)
			confirmed(n)
			if ctx.Err() != nil {
				res.Interrupted = true
				break loop
			}
		case byReadBack:
			if check && canVerify && !gone {
				if err := confirmGone(ctx, o.Source, c.Msg, waiting, cfg); err != nil {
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
		deadline := time.Now().Add(cfg.finishWait)
		finishIdle := time.Now()
	wait:
		for len(p.outstanding) > 0 && time.Now().Before(deadline) {
			show(len(cands), fmt.Sprintf("Deleted %s/%s · waiting for the phone to confirm the last %d",
				ui.Count(res.Deleted), ui.Count(len(cands)), len(p.outstanding)))
			select {
			case id := <-p.notices:
				if p.got(id) {
					confirmed(1)
					deadline = time.Now().Add(cfg.finishWait) // still coming: keep waiting
					finishIdle = time.Now()
				}
			case <-time.After(cfg.noticeTick):
				if reconciledViaReadBack && !o.NoCheck && time.Since(finishIdle) >= cfg.reconcileWait {
					for _, id := range p.oldestIDs() {
						d, ok := p.outstanding[id]
						if !ok {
							continue
						}
						present, checkErr := o.Source.StillThere(ctx, d.cand.Msg)
						if ctx.Err() != nil {
							res.Interrupted = true
							break wait
						}
						if checkErr != nil {
							break
						}
						if !present && p.got(id) {
							confirmed(1)
							journal("confirmed_readback", d.info)
						}
					}
					finishIdle = time.Now()
				}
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

var safeExt = regexp.MustCompile(`^\.[a-z0-9]{1,5}$`)

func extFor(m gm.Media) string {
	if ext := strings.ToLower(filepath.Ext(strings.TrimSpace(m.Name))); safeExt.MatchString(ext) {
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

var indexHeader = []string{"filename", "conv_id", "msg_id", "timestamp", "mime", "bytes", "sha256"}

type indexEntry struct {
	bytes string
	sum   string
}

type backupStore struct {
	root      string
	indexPath string
	known     map[string]indexEntry
}

func newBackupStore(root string) (*backupStore, error) {
	s := &backupStore{
		root:      root,
		indexPath: filepath.Join(root, "index.csv"),
		known:     map[string]indexEntry{},
	}
	fh, err := os.Open(s.indexPath)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	} else if err != nil {
		return nil, err
	}
	defer fh.Close()
	r := csv.NewReader(fh)
	rows, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", s.indexPath, err)
	}
	for i, row := range rows {
		if i == 0 && len(row) > 0 && row[0] == "filename" {
			continue
		}
		if len(row) > 0 && row[0] != "" {
			var e indexEntry
			if len(row) >= 7 {
				e = indexEntry{bytes: row[5], sum: row[6]}
			}
			s.known[row[0]] = e
		}
	}
	return s, nil
}

func (s *backupStore) has(rel string) bool {
	_, ok := s.known[rel]
	return ok
}

func (s *backupStore) record(rel, convID, msgID string, ts time.Time, mimeType string, size int64, sum string, replace bool) error {
	sizeStr := strconv.FormatInt(size, 10)
	row := []string{
		rel,
		convID,
		msgID,
		ts.Format(time.RFC3339),
		mimeType,
		sizeStr,
		sum,
	}
	if prev, ok := s.known[rel]; ok {
		if !replace || (prev.bytes == sizeStr && prev.sum == sum) {
			return nil
		}
		return s.replaceRow(rel, row, indexEntry{bytes: sizeStr, sum: sum})
	}
	fh, err := os.OpenFile(s.indexPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	st, err := fh.Stat()
	if err != nil {
		fh.Close()
		return err
	}
	cw := csv.NewWriter(fh)
	if st.Size() == 0 {
		if err := cw.Write(indexHeader); err != nil {
			fh.Close()
			return err
		}
	}
	if err := cw.Write(row); err != nil {
		fh.Close()
		return err
	}
	cw.Flush()
	err = cw.Error()
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		s.known[rel] = indexEntry{bytes: sizeStr, sum: sum}
	}
	return err
}

func (s *backupStore) replaceRow(rel string, row []string, entry indexEntry) error {
	fh, err := os.Open(s.indexPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			delete(s.known, rel)
			ts, _ := time.Parse(time.RFC3339, row[3])
			sz, _ := strconv.ParseInt(row[5], 10, 64)
			return s.record(rel, row[1], row[2], ts, row[4], sz, row[6], false)
		}
		return err
	}
	rows, err := csv.NewReader(fh).ReadAll()
	fh.Close()
	if err != nil {
		return fmt.Errorf("reading %s: %w", s.indexPath, err)
	}
	out := make([][]string, 0, len(rows)+1)
	start := 0
	if len(rows) > 0 && len(rows[0]) > 0 && rows[0][0] == "filename" {
		out = append(out, rows[0])
		start = 1
	} else {
		out = append(out, indexHeader)
	}
	replaced := false
	for _, r := range rows[start:] {
		if len(r) > 0 && r[0] == rel {
			if !replaced {
				out = append(out, row)
				replaced = true
			}
			continue
		}
		out = append(out, r)
	}
	if !replaced {
		out = append(out, row)
	}
	tmp := s.indexPath + ".tmp"
	wf, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	cw := csv.NewWriter(wf)
	err = cw.WriteAll(out)
	if cerr := wf.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.indexPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	s.known[rel] = entry
	return nil
}

func backupTargetPath(root string, c Candidate, n int, m gm.Media) string {
	dir := filepath.Join(root, safeName(c.Conv.Name, 80))
	dirLabel := "received"
	if c.Msg.Outgoing {
		dirLabel = "sent"
	}
	name := fmt.Sprintf("%s_%s_%s", c.Msg.Time.Format("2006-01-02_15-04-05"), dirLabel, safeName(c.Msg.ID, 40))
	if len(c.Msg.Media) > 1 {
		name += fmt.Sprintf("_%d", n+1)
	}
	return filepath.Join(dir, name+extFor(m))
}

func validCachedBackup(path string, m gm.Media) (os.FileInfo, bool) {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return nil, false
	}
	if m.Size > 0 {
		return st, st.Size() == m.Size
	}
	return st, st.Size() > 0
}

func hashFile(path string) (string, error) {
	fh, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer fh.Close()
	h := sha256.New()
	if _, err := io.Copy(h, fh); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// saveCopies downloads every attachment of a message, verifies byte counts, writes atomically via
// .partial, and records SHA-256 checksums in index.csv.
func saveCopies(ctx context.Context, src gm.Source, c Candidate, root string, store *backupStore) ([]string, error) {
	dir := filepath.Join(root, safeName(c.Conv.Name, 80))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	var files []string
	for n, m := range c.Msg.Media {
		path := backupTargetPath(root, c, n, m)
		rel, err := filepath.Rel(root, path)
		if err != nil {
			rel = filepath.Base(path)
		}
		rel = filepath.ToSlash(rel)

		knownSize := m.Size > 0
		if st, ok := validCachedBackup(path, m); ok {
			if store != nil && !store.has(rel) {
				sum, herr := hashFile(path)
				if herr != nil {
					return files, herr
				}
				if aerr := store.record(rel, c.Conv.ID, c.Msg.ID, c.Msg.Time, m.MimeType, st.Size(), sum, false); aerr != nil {
					return files, aerr
				}
			}
			files = append(files, path) // saved on an earlier run (a copy gets its name only once complete)
			continue
		}
		var body io.ReadCloser
		if md, ok := src.(gm.MessageMediaDownloader); ok {
			body, err = md.DownloadMessageMedia(ctx, c.Msg, n, m)
		} else {
			body, err = src.DownloadMedia(ctx, m)
		}
		if err != nil {
			return files, fmt.Errorf("downloading: %w", err)
		}
		tmp := path + ".partial"
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			body.Close()
			return files, err
		}
		h := sha256.New()
		written, err := io.Copy(io.MultiWriter(f, h), body)
		body.Close()
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil && knownSize && written != m.Size {
			err = fmt.Errorf("got %d bytes, expected %d", written, m.Size)
		}
		if err == nil && !knownSize && written == 0 {
			err = errors.New("downloaded 0 bytes")
		}
		if err != nil {
			_ = os.Remove(tmp)
			return files, err
		}
		if err := os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			return files, err
		}
		_ = os.Chtimes(path, c.Msg.Time, c.Msg.Time)
		if store != nil {
			sum := hex.EncodeToString(h.Sum(nil))
			if err := store.record(rel, c.Conv.ID, c.Msg.ID, c.Msg.Time, m.MimeType, written, sum, true); err != nil {
				return files, err
			}
		}
		files = append(files, path)
	}
	return files, nil
}
