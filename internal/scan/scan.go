// Package scan walks every conversation on the phone and records the messages that carry
// photos, videos and other attachments. The result (an "inventory") is saved so later scans only
// re-read conversations that changed, and so `prune` can work without reading everything again.
//
// The inventory never contains message text: only dates, sizes, types and whether a message had
// any text at all.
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

// Conv is one conversation and the attachment-carrying messages found in it.
type Conv struct {
	gm.Conversation
	Messages  int          `json:"messages"`
	ScannedAt time.Time    `json:"scanned_at"`
	Complete  bool         `json:"complete"`
	Items     []gm.Message `json:"items"` // messages with attachments only
}

// Inventory is everything a scan learned.
type Inventory struct {
	Version   int              `json:"version"`
	UpdatedAt time.Time        `json:"updated_at"`
	Convs     map[string]*Conv `json:"conversations"`
}

func New() *Inventory {
	return &Inventory{Version: inventoryVersion, Convs: map[string]*Conv{}}
}

// Load reads a saved inventory; a missing file gives an empty one.
func Load(path string) (*Inventory, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return New(), nil
	} else if err != nil {
		return nil, err
	}
	inv := New()
	if err := json.Unmarshal(data, inv); err != nil || inv.Version != inventoryVersion {
		return New(), nil // unreadable or from another version: start over
	}
	if inv.Convs == nil {
		inv.Convs = map[string]*Conv{}
	}
	return inv, nil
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

// Empty reports whether nothing has been scanned yet.
func (inv *Inventory) Empty() bool { return len(inv.Convs) == 0 }

// Complete reports whether every known conversation was fully read.
func (inv *Inventory) Complete() bool {
	for _, c := range inv.Convs {
		if !c.Complete {
			return false
		}
	}
	return len(inv.Convs) > 0
}

// Sorted returns conversations, biggest attachment total first.
func (inv *Inventory) Sorted() []*Conv {
	out := make([]*Conv, 0, len(inv.Convs))
	for _, c := range inv.Convs {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].MediaOnPhone(), out[j].MediaOnPhone()
		if a != b {
			return a > b
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// MediaOnPhone is the total size of attachments actually stored on the phone.
func (c *Conv) MediaOnPhone() int64 {
	var n int64
	for _, m := range c.Items {
		if m.OnPhone {
			n += m.MediaSize()
		}
	}
	return n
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
	Refresh bool         // re-read every conversation, even unchanged ones
	Save    func() error // called every few seconds and at the end, so an interrupted scan resumes
	Workers int          // conversations read at the same time (default 1)
}

// Stats summarizes one scan run.
type Stats struct {
	Conversations int
	Reread        int
	Reused        int
	Messages      int
	Exact         int // attachments whose size the phone reported
	Estimated     int // attachments whose size msgprune estimated
	Duration      time.Duration
}

// Run brings inv up to date with the phone.
func Run(ctx context.Context, src gm.Source, inv *Inventory, opts Options) (Stats, error) {
	start := time.Now()
	progress := ui.NewProgress()
	progress.Update("Listing conversations…")
	convs, err := src.Conversations(ctx)
	if err != nil {
		progress.Done("")
		return Stats{}, err
	}
	// Biggest/most recent first, so an interrupted scan has the useful part done.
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
	st := Stats{Conversations: len(convs)}
	var media int
	var mediaBytes int64
	for _, c := range inv.Convs {
		if c.Complete {
			for _, m := range c.Items {
				if m.OnPhone {
					media++
					mediaBytes += m.MediaSize()
				}
			}
		}
	}
	// Several conversations are read at once: each request goes to the phone through Google's
	// relay and back, so most of the time is spent waiting, not working.
	workers := max(1, opts.Workers)
	var mu sync.Mutex // guards inv, st, the counters and lastSave
	done, lastSave := 0, time.Now()
	show := func() {
		progress.Update(fmt.Sprintf("Scanning %d/%d conversations · %s messages · %s photos/videos/files (%s)%s",
			done, len(convs), ui.Count(st.Messages), ui.Count(media), ui.Size(mediaBytes), ui.ETA(start, done, len(convs))))
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan gm.Conversation)
	var firstErr error
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for conv := range jobs {
				rec := &Conv{Conversation: conv}
				err := src.Messages(runCtx, conv, func(page []gm.Message) error {
					mu.Lock()
					defer mu.Unlock()
					for _, m := range page {
						if m.System {
							continue
						}
						rec.Messages++
						st.Messages++
						if len(m.Media) > 0 {
							rec.Items = append(rec.Items, m)
							if m.OnPhone {
								media++
								mediaBytes += m.MediaSize()
							}
						}
					}
					show()
					return nil
				})
				mu.Lock()
				if err != nil {
					if firstErr == nil && runCtx.Err() == nil {
						firstErr = fmt.Errorf("while reading %q: %w", conv.Name, err)
					}
					// Take back what this unfinished conversation added to the running totals.
					for _, m := range rec.Items {
						if m.OnPhone {
							media--
							mediaBytes -= m.MediaSize()
						}
					}
					st.Messages -= rec.Messages
					mu.Unlock()
					cancel()
					continue
				}
				rec.ScannedAt = time.Now()
				rec.Complete = true
				inv.Convs[conv.ID] = rec
				st.Reread++
				done++
				if opts.Save != nil && time.Since(lastSave) > 10*time.Second {
					if err := opts.Save(); err != nil && firstErr == nil {
						firstErr = err
						cancel()
					}
					lastSave = time.Now()
				}
				show()
				mu.Unlock()
			}
		}()
	}
feed:
	for _, conv := range convs {
		mu.Lock()
		old := inv.Convs[conv.ID]
		if old != nil && old.Complete && !opts.Refresh && old.LastTime.Equal(conv.LastTime) {
			old.Conversation = conv // names may have changed
			st.Reused++
			st.Messages += old.Messages
			done++
			mu.Unlock()
			continue
		}
		if old != nil && old.Complete {
			for _, m := range old.Items {
				if m.OnPhone {
					media--
					mediaBytes -= m.MediaSize()
				}
			}
		}
		mu.Unlock()
		select {
		case jobs <- conv:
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
		progress.Done("")
		return st, firstErr
	}
	if err := ctx.Err(); err != nil {
		progress.Done("")
		return st, err
	}
	st.Exact, st.Estimated = EstimateSizes(inv)
	st.Duration = time.Since(start)
	progress.Done(fmt.Sprintf("Scanned %s conversations · %s messages · %s photos/videos/files (%s)",
		ui.Count(len(convs)), ui.Count(st.Messages), ui.Count(media), ui.Size(mediaBytes)))
	return st, nil
}
