// Package scan walks every conversation on the phone and records the messages that carry
// photos, videos and other attachments. The result (an "inventory") is saved so later scans only
// re-read conversations that changed, and so `prune` can work without reading everything again.
//
// The inventory never contains message text: only dates, reported sizes, types and whether a
// message had any text at all.
package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/NessDan/android-messages-pruning/internal/gm"
	"github.com/NessDan/android-messages-pruning/internal/ui"
)

const inventoryVersion = 1

// ErrCorruptInventory is returned when a saved inventory file cannot be decoded or has an
// unexpected version; the unreadable file is moved aside with a .corrupt- timestamp suffix.
var ErrCorruptInventory = errors.New("corrupt inventory")

// Conv is one conversation and the attachment-carrying messages found in it.
type Conv struct {
	gm.Conversation
	Messages  int          `json:"messages"`
	ScannedAt time.Time    `json:"scanned_at"`
	Complete  bool         `json:"complete"`
	Items     []gm.Message `json:"items"` // messages with attachments only, newest first
	// Newest is the time of the newest message read, and NewestIDs are all message IDs at that
	// exact timestamp. When the conversation changes, the next scan reads only what's newer.
	Newest    time.Time `json:"newest,omitzero"`
	NewestIDs []string  `json:"newest_ids,omitempty"`
	// Resume is where to carry on reading a conversation that was only partly read.
	Resume string `json:"resume,omitempty"`
}

// count adds a message to the conversation's totals (system notices don't count).
func (c *Conv) count(m gm.Message) {
	if m.System {
		return
	}
	c.Messages++
	if len(m.Media) > 0 {
		c.Items = append(c.Items, m)
	}
}

// Inventory is everything a scan learned.
type Inventory struct {
	Version   int              `json:"version"`
	UpdatedAt time.Time        `json:"updated_at"`
	Convs     map[string]*Conv `json:"conversations"`
	// While a scan is unfinished: the conversation list it works from, so running it again
	// carries on without listing every conversation again.
	Unfinished bool              `json:"unfinished,omitempty"`
	List       []gm.Conversation `json:"list,omitempty"`
	ListedAt   time.Time         `json:"listed_at,omitzero"`
}

// listLifetime is how long an unfinished scan keeps using its conversation list. A first scan of
// a big phone can take hours, with breaks to copy the sign-in again; listing a few thousand
// conversations takes minutes each time. Changes since then are picked up by the next scan.
const listLifetime = 12 * time.Hour

func New() *Inventory {
	return &Inventory{Version: inventoryVersion, Convs: map[string]*Conv{}}
}

// Load reads a saved inventory; a missing file gives an empty one.
// If the file is corrupt or has an incompatible version, Load backs it up and returns ErrCorruptInventory.
func Load(path string) (*Inventory, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return New(), nil
	} else if err != nil {
		return nil, err
	}
	var inv Inventory
	if err := json.Unmarshal(data, &inv); err != nil || inv.Version != inventoryVersion {
		reason := fmt.Sprintf("version %d (expected %d)", inv.Version, inventoryVersion)
		if err != nil {
			reason = err.Error()
		}
		backup := corruptBackupPath(path)
		if rerr := os.Rename(path, backup); rerr != nil {
			return nil, fmt.Errorf("%w: %s (%s); also failed to back up: %v", ErrCorruptInventory, path, reason, rerr)
		}
		return nil, fmt.Errorf("%w: %s (%s); backed up to %s", ErrCorruptInventory, path, reason, backup)
	}
	if inv.Convs == nil {
		inv.Convs = map[string]*Conv{}
	}
	return &inv, nil
}

func corruptBackupPath(path string) string {
	base := fmt.Sprintf("%s.corrupt-%s", path, time.Now().Format("20060102-150405"))
	if _, err := os.Stat(base); errors.Is(err, os.ErrNotExist) {
		return base
	}
	for i := 1; ; i++ {
		cand := fmt.Sprintf("%s-%d", base, i)
		if _, err := os.Stat(cand); errors.Is(err, os.ErrNotExist) {
			return cand
		}
	}
}

// Save writes the inventory atomically, readable only by you.
func (inv *Inventory) Save(path string) error {
	inv.UpdatedAt = time.Now()
	data, err := json.Marshal(inv)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// MessageCount is how many messages the inventory has read so far.
func (inv *Inventory) MessageCount() int {
	n := 0
	for _, c := range inv.Convs {
		n += c.Messages
	}
	return n
}

// Empty reports whether nothing has been scanned yet.
func (inv *Inventory) Empty() bool { return len(inv.Convs) == 0 }

// Complete reports whether the last scan finished and every conversation was fully read.
func (inv *Inventory) Complete() bool {
	if inv.Unfinished {
		return false
	}
	for _, c := range inv.Convs {
		if !c.Complete {
			return false
		}
	}
	return len(inv.Convs) > 0
}

// RemoveItem drops a message (after it was deleted on the phone).
func (c *Conv) RemoveItem(id string) {
	for i, m := range c.Items {
		if m.ID == id {
			c.Items = append(c.Items[:i], c.Items[i+1:]...)
			c.Messages--
			return
		}
	}
}

// Options controls a scan.
type Options struct {
	Refresh bool         // re-read every conversation in full, even unchanged ones
	Save    func() error // called every few seconds and at the end, so an interrupted scan resumes
	Workers int          // conversations read at the same time (default 1)
	// OnProgress, if set, hears how far the scan is, a few times a second.
	OnProgress func(Progress)
}

// Progress is how far a scan is. Total is 0 while it lists the conversations.
type Progress struct {
	Done, Total, Messages, Attachments int
	Line                               string // the same, as the status line
}

// Stats summarizes one scan run.
type Stats struct {
	Conversations int
	Reread        int // conversations read (in full, from where an earlier scan stopped, or just the newest messages)
	Reused        int // conversations unchanged since the last scan
	Messages      int
	Duration      time.Duration
	ListReused    bool // carried on with an unfinished scan's conversation list
}

// errCaughtUp stops reading a conversation once the messages are ones an earlier scan read.
var errCaughtUp = errors.New("caught up")

// How a conversation gets brought up to date.
type plan int

const (
	reuse  plan = iota // unchanged since the last scan
	whole              // read every message
	update             // read what's newer than the last scan, then finish reading if unfinished
)

func planFor(conv gm.Conversation, old *Conv, refresh bool) plan {
	switch {
	case old == nil || refresh:
		return whole
	case !old.Complete && old.Resume == "":
		return whole // stopped before its first page
	case !old.Complete:
		return update
	case old.LastTime.Equal(conv.LastTime):
		return reuse
	case old.Newest.IsZero() && old.Messages > 0:
		return whole // from a msgprune that didn't note the newest message
	}
	return update
}

type scanner struct {
	src  gm.Source
	inv  *Inventory
	opts Options

	mu       sync.Mutex // guards everything below and inv
	done     int
	total    int
	lastSave time.Time
	lastShow time.Time
	started  time.Time
	progress *ui.Progress
}

// Run brings inv up to date with the phone. Conversations come in most-recent-first order and a
// partly read conversation is saved with where to carry on, so an interrupted scan loses at most
// a few seconds of reading.
func Run(ctx context.Context, src gm.Source, inv *Inventory, opts Options) (Stats, error) {
	s := &scanner{src: src, inv: inv, opts: opts, started: time.Now(), lastSave: time.Now(), progress: ui.NewProgress()}
	// Listing a few thousand conversations takes minutes on a busy phone, so an unfinished scan
	// carries on with the list it started from. New conversations are picked up by the next scan.
	var convs []gm.Conversation
	reused := inv.Unfinished && !opts.Refresh && len(inv.List) > 0 && time.Since(inv.ListedAt) < listLifetime
	if reused {
		convs = inv.List
	}
	if convs == nil {
		s.progress.Update("Listing conversations…")
		if opts.OnProgress != nil {
			opts.OnProgress(Progress{Line: "Listing conversations…"})
		}
		var err error
		if convs, err = src.Conversations(ctx); err != nil {
			s.progress.Done("")
			return Stats{}, err
		}
		inv.List, inv.ListedAt = convs, time.Now()
	}
	convs = append([]gm.Conversation(nil), convs...)
	inv.Unfinished = true
	sort.SliceStable(convs, func(i, j int) bool { return convs[i].LastTime.After(convs[j].LastTime) })
	live := map[string]bool{}
	for _, c := range convs {
		live[c.ID] = true
	}
	for id := range inv.Convs { // conversations deleted on the phone
		if !live[id] {
			delete(inv.Convs, id)
		}
	}
	st := Stats{Conversations: len(convs), ListReused: reused}
	s.total = len(convs)

	// Several conversations are read at once: each request goes to the phone through Google's
	// relay and back, so most of the time is spent waiting, not working.
	type job struct {
		conv gm.Conversation
		old  *Conv
		plan plan
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan job)
	var firstErr error
	var wg sync.WaitGroup
	for w := 0; w < max(1, opts.Workers); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				err := s.read(runCtx, j.conv, j.old, j.plan)
				s.mu.Lock()
				if err != nil {
					if firstErr == nil && runCtx.Err() == nil {
						firstErr = fmt.Errorf("while reading %q: %w", j.conv.Name, err)
					}
					s.mu.Unlock()
					cancel()
					continue
				}
				st.Reread++
				s.done++
				if err := s.maybeSave(); err != nil && firstErr == nil {
					firstErr = err
					cancel()
				}
				s.show()
				s.mu.Unlock()
			}
		}()
	}
feed:
	for _, conv := range convs {
		s.mu.Lock()
		old := inv.Convs[conv.ID]
		p := planFor(conv, old, opts.Refresh)
		if p == reuse {
			old.Conversation = conv // names may have changed
			st.Reused++
			s.done++
			s.mu.Unlock()
			continue
		}
		s.mu.Unlock()
		select {
		case jobs <- job{conv, old, p}:
		case <-runCtx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if opts.Save != nil {
		if err := opts.Save(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		s.progress.Done("")
		return st, firstErr
	}
	if err := ctx.Err(); err != nil {
		s.progress.Done("")
		return st, err
	}
	inv.Unfinished, inv.List, inv.ListedAt = false, nil, time.Time{}
	if opts.Save != nil {
		if err := opts.Save(); err != nil {
			s.progress.Done("")
			return st, err
		}
	}
	st.Duration = time.Since(s.started)
	msgs, media := s.totals()
	st.Messages = msgs
	s.progress.Done(fmt.Sprintf("Scanned %s conversations · %s messages · %s photos/videos/files in %s",
		ui.Count(len(convs)), ui.Count(msgs), ui.Count(media), ui.Duration(st.Duration)))
	return st, nil
}

// read brings one conversation up to date.
func (s *scanner) read(ctx context.Context, conv gm.Conversation, old *Conv, p plan) error {
	rec := &Conv{Conversation: conv}
	if p == update {
		rec = old.clone()
	}
	// From here on progress is visible to Save, so an interruption keeps what was read.
	s.mu.Lock()
	s.inv.Convs[conv.ID] = rec
	s.mu.Unlock()
	if !rec.Complete {
		// Resume any unfinished pages before readNewer so equal-timestamp messages past
		// rec.Resume are read once in order and recorded in NewestIDs (unless old predates NewestIDs).
		hadNewestIDs := len(rec.NewestIDs) > 0 || rec.Newest.IsZero()
		err := s.src.Messages(ctx, conv, rec.Resume, func(batch []gm.Message, next string) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, m := range batch {
				if rec.Newest.IsZero() {
					rec.Newest = m.Time
					rec.NewestIDs = []string{m.ID}
				} else if hadNewestIDs && m.Time.Equal(rec.Newest) {
					rec.NewestIDs = append(rec.NewestIDs, m.ID)
				}
				rec.count(m)
			}
			rec.Resume = next
			s.show()
			return s.maybeSave()
		})
		if err != nil {
			return err
		}
		s.mu.Lock()
		rec.Complete, rec.Resume = true, ""
		s.mu.Unlock()
	}
	if p == update && !old.LastTime.Equal(conv.LastTime) {
		if err := s.readNewer(ctx, conv, rec); err != nil {
			return err
		}
	}
	s.mu.Lock()
	rec.Conversation = conv
	rec.ScannedAt = time.Now()
	s.mu.Unlock()
	return nil
}

// readNewer adds the messages that arrived since rec was read, newest first, stopping once it
// passes rec.Newest (using NewestIDs to tie-break equal timestamps). Attachments newer than the
// phone's newest surviving message were deleted meanwhile.
func (s *scanner) readNewer(ctx context.Context, conv gm.Conversation, rec *Conv) error {
	knownAtNewest := make(map[string]bool, len(rec.NewestIDs))
	for _, id := range rec.NewestIDs {
		knownAtNewest[id] = true
	}
	var fresh []gm.Message
	var newest time.Time
	var newestIDs []string
	seenAny := false
	seenIDs := map[string]bool{}
	err := s.src.Messages(ctx, conv, "", func(batch []gm.Message, _ string) error {
		for _, m := range batch {
			if !seenAny {
				newest, seenAny = m.Time, true
			}
			if m.Time.Equal(newest) {
				newestIDs = append(newestIDs, m.ID)
			}
			if !m.Time.Before(newest) || !m.Time.Before(rec.Newest) {
				seenIDs[m.ID] = true
			}
			if m.Time.Before(rec.Newest) && m.Time.Before(newest) {
				return errCaughtUp
			}
			if m.Time.Equal(rec.Newest) && (len(knownAtNewest) == 0 || knownAtNewest[m.ID]) {
				continue
			}
			if !m.Time.Before(rec.Newest) {
				fresh = append(fresh, m)
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, errCaughtUp) {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !seenAny {
		rec.Items = nil
		rec.Messages = 0
		rec.Newest = time.Time{}
		rec.NewestIDs = nil
		rec.ScannedAt = time.Now()
		return nil
	}
	kept := rec.Items[:0]
	keptIDs := make(map[string]bool, len(rec.Items))
	for _, m := range rec.Items {
		if m.Time.After(newest) ||
			(m.Time.Equal(newest) && !seenIDs[m.ID]) ||
			(!m.Time.Before(rec.Newest) && !seenIDs[m.ID]) {
			if rec.Messages > 0 {
				rec.Messages-- // deleted on the phone since the last scan
			}
			continue
		}
		kept = append(kept, m)
		keptIDs[m.ID] = true
	}
	older := kept
	rec.Items = nil
	for _, m := range fresh {
		if keptIDs[m.ID] {
			continue
		}
		rec.count(m)
	}
	rec.Items = append(rec.Items, older...)
	rec.Newest = newest
	rec.NewestIDs = newestIDs
	rec.ScannedAt = time.Now()
	return nil
}

func (c *Conv) clone() *Conv {
	cp := *c
	cp.Items = append([]gm.Message(nil), c.Items...)
	cp.NewestIDs = append([]string(nil), c.NewestIDs...)
	return &cp
}

// maybeSave saves the inventory every 10 seconds or so (call with s.mu held).
func (s *scanner) maybeSave() error {
	if s.opts.Save == nil || time.Since(s.lastSave) < 10*time.Second {
		return nil
	}
	s.lastSave = time.Now()
	return s.opts.Save()
}

// totals counts messages and attachments on the phone across the inventory (call with s.mu held).
func (s *scanner) totals() (msgs, media int) {
	for _, c := range s.inv.Convs {
		msgs += c.Messages
		for _, m := range c.Items {
			if m.OnPhone {
				media++
			}
		}
	}
	return msgs, media
}

// show redraws the progress line (call with s.mu held). Conversations differ wildly in size, so
// a time estimate based on them would mislead; it shows the time so far instead.
func (s *scanner) show() {
	if time.Since(s.lastShow) < 250*time.Millisecond {
		return
	}
	s.lastShow = time.Now()
	msgs, media := s.totals()
	line := fmt.Sprintf("Scanning %d/%d conversations · %s messages · %s attachments · %s",
		s.done, s.total, ui.Count(msgs), ui.Count(media), ui.Duration(time.Since(s.started)))
	s.progress.Update(line)
	if s.opts.OnProgress != nil {
		s.opts.OnProgress(Progress{Done: s.done, Total: s.total, Messages: msgs, Attachments: media, Line: line})
	}
}
