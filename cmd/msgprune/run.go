package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/rs/zerolog"

	"github.com/NessDan/android-messages-pruning/internal/gm"
	"github.com/NessDan/android-messages-pruning/internal/prune"
	"github.com/NessDan/android-messages-pruning/internal/scan"
)

// The scan and delete loops, shared by the commands and the app. When Google ends the sign-in,
// they ask for a fresh copy (in the terminal, or in the app) and carry on where they stopped.

type scanRun struct {
	Refresh    bool
	Workers    int
	PageSize   int
	OnProgress func(scan.Progress)
}

// runScan scans until it's done. A phone that stops answering for a while gets a minute to come
// back, up to 5 times in a row without progress. A stopped scan returns context.Canceled.
func (c *common) runScan(ctx context.Context, log zerolog.Logger, inv *scan.Inventory, r scanRun) (restoring bool, err error) {
	invPath := c.path("inventory.json")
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
			Save: func() error { return inv.Save(invPath) }, OnProgress: r.OnProgress})
		firstPass = false
		restoring = restoring || rs || src.Restoring()
		src.Close()
		log.Info().Int("conversations", st.Conversations).Int("reread", st.Reread).Int("reused", st.Reused).
			Int("messages", st.Messages).Dur("took", st.Duration).Int("workers", r.Workers).
			Int("page_size", r.PageSize).Bool("list_reused", st.ListReused).Err(err).Msg("Scan pass finished")
		if saveErr := inv.Save(invPath); err == nil {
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
			SaveInv:    func() error { return inv.Save(c.path("inventory.json")) },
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
