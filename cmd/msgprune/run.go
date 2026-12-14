package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/NessDan/android-messages-pruning/internal/gm"
	"github.com/NessDan/android-messages-pruning/internal/prune"
	"github.com/NessDan/android-messages-pruning/internal/scan"
	"github.com/NessDan/android-messages-pruning/internal/ui"
)

// The scan and delete loops, shared by the commands and the app. When Google ends the sign-in,
// they ask for a fresh copy (in the terminal, or in the app) and carry on where they stopped.

type scanRun struct {
	Refresh    bool
	Workers    int
	PageSize   int
	OnProgress func(scan.Progress)
}

// loadInventory and saveInventory serialize access to inventory.json so concurrent HTTP polling
// (GET /api/state) never collides with atomic Save rewrites on Windows NTFS.
func (c *common) loadInventory() (*scan.Inventory, error) {
	c.invMu.Lock()
	defer c.invMu.Unlock()
	return scan.Load(c.path("inventory.json"))
}

func (c *common) saveInventory(inv *scan.Inventory) error {
	c.invMu.Lock()
	defer c.invMu.Unlock()
	return inv.Save(c.path("inventory.json"))
}

// runScan scans until it's done. A phone that stops answering for a while gets a minute to come
// back, up to 5 times in a row without progress. A stopped scan returns context.Canceled.
func (c *common) runScan(ctx context.Context, log zerolog.Logger, inv *scan.Inventory, r scanRun) (restoring bool, err error) {
	firstPass := true
	failures := 0
	retryLater := func(err error, progressed bool) bool {
		if !gm.IsTransient(err) || ctx.Err() != nil {
			return false
		}
		if progressed {
			failures = 0
		}
		if failures++; failures > 5 {
			return false
		}
		if c.notify != nil {
			c.notify(fmt.Sprintf("%v. Trying again in a minute; the scan keeps its place.", err))
		} else {
			fmt.Fprintf(os.Stderr, "\n! %v\n  Trying again in a minute (Ctrl-C to stop; the scan keeps its place either way).\n", err)
		}
		wait := time.Minute
		if c.fastTimers {
			wait = 10 * time.Millisecond
		}
		select {
		case <-time.After(wait):
			return true
		case <-ctx.Done():
			return false
		}
	}
	for {
		before := inv.MessageCount()
		src, rs, err := c.open(ctx, log)
		if err != nil {
			if c.canRefresh(err) {
				if _, err := refreshSignIn(ctx, c, log, true); err != nil {
					return restoring, err
				}
				continue
			}
			if retryLater(err, false) {
				continue
			}
			if ctx.Err() != nil {
				return restoring, context.Canceled
			}
			return restoring, err
		}
		if r.PageSize > 0 {
			src.SetPageSize(int64(r.PageSize))
		}
		// Only the first pass honours Refresh; after a sign-in refresh, carry on where it stopped.
		st, err := scan.Run(ctx, src, inv, scan.Options{Refresh: r.Refresh && firstPass, Workers: r.Workers,
			Save: func() error { return c.saveInventory(inv) }, OnProgress: r.OnProgress})
		firstPass = false
		restoring = restoring || rs || src.Restoring()
		src.Close()
		log.Info().Int("conversations", st.Conversations).Int("reread", st.Reread).Int("reused", st.Reused).
			Int("messages", st.Messages).Dur("took", st.Duration).Int("workers", r.Workers).
			Int("page_size", r.PageSize).Bool("list_reused", st.ListReused).Err(err).Msg("Scan pass finished")
		if saveErr := c.saveInventory(inv); err == nil {
			err = saveErr
		}
		if c.canRefresh(err) {
			if _, err := refreshSignIn(ctx, c, log, true); err != nil {
				return restoring, err
			}
			continue
		}
		if err != nil {
			if retryLater(err, inv.MessageCount() > before) {
				continue
			}
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return restoring, context.Canceled
			}
			return restoring, err
		}
		return restoring, nil
	}
}

type pruneRun struct {
	SaveTo     string
	NoCheck    bool
	Rules      string
	OnProgress func(prune.Progress)
}

// runPrune deletes the candidates, carrying on with the rest after a fresh sign-in.
func (c *common) runPrune(ctx context.Context, log zerolog.Logger, inv *scan.Inventory, cands []prune.Candidate,
	r pruneRun) (prune.Result, error) {
	var res prune.Result
	deletedKinds := map[string]int{}
	remaining := cands
	for {
		src, _, err := c.open(ctx, log)
		if err != nil {
			if c.canRefresh(err) {
				if _, err := refreshSignIn(ctx, c, log, true); err != nil {
					return res, err
				}
				continue
			}
			return res, err
		}
		got, err := prune.Apply(ctx, remaining, prune.Options{
			Source:     src,
			Inventory:  inv,
			SaveInv:    func() error { return c.saveInventory(inv) },
			JournalDir: c.path("journals"),
			SaveTo:     r.SaveTo,
			NoCheck:    r.NoCheck,
			FastTimers: c.fastTimers,
			Rules:      r.Rules,
			OnProgress: r.OnProgress,
		})
		src.Close()
		res.Deleted += got.Deleted
		res.Failed += got.Failed
		res.Saved += got.Saved
		res.AlreadyGone += got.AlreadyGone
		res.Confirmed += got.Confirmed
		res.Unconfirmed += got.Unconfirmed
		res.Verified = res.Verified || got.Verified
		addDeletedKinds(deletedKinds, got.DeletedKinds)
		res.DeletedKinds = formatDeletedKinds(deletedKinds)
		if got.CheckedBy != "" {
			res.CheckedBy, res.PerSecond = got.CheckedBy, got.PerSecond
		}
		res.Interrupted = got.Interrupted
		res.Journal = got.Journal
		if c.canRefresh(err) {
			if _, err := refreshSignIn(ctx, c, log, true); err != nil {
				return res, err
			}
			remaining = prune.StillPending(remaining)
			continue
		}
		return res, err
	}
}

func addDeletedKinds(totals map[string]int, s string) {
	if s == "" {
		return
	}
	for _, part := range strings.Split(s, ", ") {
		numStr, noun, ok := strings.Cut(strings.TrimSpace(part), " ")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(strings.ReplaceAll(numStr, ",", ""))
		if err != nil || n <= 0 {
			continue
		}
		switch strings.TrimSpace(noun) {
		case "video", "videos":
			totals["video"] += n
		case "photo", "photos":
			totals["image"] += n
		case "audio clip", "audio clips":
			totals["audio"] += n
		case "file", "files":
			totals["other"] += n
		}
	}
}

func formatDeletedKinds(totals map[string]int) string {
	order := []struct {
		key, one, many string
	}{
		{"video", "video", "videos"},
		{"image", "photo", "photos"},
		{"audio", "audio clip", "audio clips"},
		{"other", "file", "files"},
	}
	var parts []string
	for _, o := range order {
		if n := totals[o.key]; n > 0 {
			parts = append(parts, ui.Plural(n, o.one, o.many))
		}
	}
	return strings.Join(parts, ", ")
}
