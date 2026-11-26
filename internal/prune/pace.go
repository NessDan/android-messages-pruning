package prune

import (
	"context"
	"time"
)

// Pacing by the phone's deletion notices. The phone accepts a deletion at once and confirms it
// with a notice once it has done it. msgprune sends the next deletion as soon as that notice
// arrives, so it goes exactly as fast as the phone keeps up and slows down with it. On a real
// phone, deleting three a second without waiting made the notices fall minutes behind, and every
// other request then waited behind them for hours.
var (
	// A notice normally comes back within a second. On a real phone, 1 in 200 never came, so after
	// noticeWait the run goes on (and stops after maxNoNoticeRow in a row).
	noticeWait     = 15 * time.Second
	maxNoNoticeRow = 5                // deletions in a row without a notice before stopping
	firstNotice    = 30 * time.Second // no notice for the first deletion by then: the phone doesn't send them
	finishWait     = 2 * time.Minute  // at the end, how long to wait for notices still on their way
	noticeTick     = time.Second      // how often the status line updates while waiting
)

// pending is a deletion the phone accepted but hasn't confirmed yet.
type pending struct {
	sent time.Time
	info map[string]any
}

type pacer struct {
	notices     <-chan string
	outstanding map[string]pending
}

func newPacer(notices <-chan string) *pacer {
	return &pacer{notices: notices, outstanding: map[string]pending{}}
}

func (p *pacer) sent(id string, d pending) { p.outstanding[id] = d }

// got handles one notice and reports whether it confirms one of this run's deletions. Notices for
// anything else (deletions elsewhere, older runs) are ignored.
func (p *pacer) got(id string) bool {
	if _, ok := p.outstanding[id]; !ok {
		return false
	}
	delete(p.outstanding, id)
	return true
}

// take handles the notices that have arrived and returns how many deletions they confirm.
func (p *pacer) take() int {
	n := 0
	for {
		select {
		case id := <-p.notices:
			if p.got(id) {
				n++
			}
		default:
			return n
		}
	}
}

// waitFor waits up to within for the notice confirming id, calling waiting every noticeTick, and
// returns how many deletions the notices it got confirm (id's among them, if it came).
func (p *pacer) waitFor(ctx context.Context, id string, within time.Duration, waiting func(time.Duration)) (int, bool) {
	began := time.Now()
	tick := time.NewTicker(noticeTick)
	defer tick.Stop()
	n := 0
	for {
		if _, open := p.outstanding[id]; !open {
			return n, true
		}
		left := within - time.Since(began)
		if left <= 0 {
			return n, false
		}
		select {
		case got := <-p.notices:
			if p.got(got) {
				n++
			}
		case <-tick.C:
			if waiting != nil {
				waiting(time.Since(began))
			}
		case <-time.After(left):
		case <-ctx.Done():
			return n, false
		}
	}
}
