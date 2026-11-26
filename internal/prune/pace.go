package prune

import (
	"context"
	"time"
)

// Pacing by the phone's deletion notices. The phone accepts a deletion at once and confirms it
// with a notice once it has done it, normally within a quarter of a second. msgprune sends the
// next deletion as soon as that notice arrives, or after noticeWait if it hasn't (a few never
// come), so it goes as fast as the phone keeps up. If more than maxBehind deletions are waiting
// for notices, it pauses until the phone catches up: on a real phone, deleting three a second
// without waiting made the notices fall minutes behind, and every other request then waited
// behind them for hours.
var (
	noticeWait  = time.Second      // wait this long for each deletion's notice, then go on
	maxBehind   = 25               // more unconfirmed deletions than this: pause until the phone catches up
	resumeBelow = 5                // ... to this many
	lostAfter   = 2 * time.Minute  // a notice that hasn't come by then won't: that deletion stays unconfirmed
	silenceStop = 5 * time.Minute  // no notice at all for this long, with deletions unconfirmed: stop
	firstNotice = 30 * time.Second // no notice for the first deletion by then: the phone doesn't send them
	finishWait  = 30 * time.Second // at the end, how long to wait for notices still on their way
	noticeTick  = time.Second      // how often the status line updates while waiting
)

// pending is a deletion the phone accepted but hasn't confirmed yet.
type pending struct {
	sent time.Time
	info map[string]any
}

type pacer struct {
	notices     <-chan string
	outstanding map[string]pending
	lastConfirm time.Time // when a notice last confirmed one of this run's deletions
	lost        int       // deletions whose notice never came (see lostAfter)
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
	p.lastConfirm = time.Now()
	return true
}

// expire gives up on notices older than lostAfter and returns those deletions.
func (p *pacer) expire() []pending {
	var gone []pending
	for id, d := range p.outstanding {
		if time.Since(d.sent) >= lostAfter {
			delete(p.outstanding, id)
			gone = append(gone, d)
			p.lost++
		}
	}
	return gone
}

// silent reports whether the phone has stopped confirming: deletions are waiting, and no notice
// has come for silenceStop.
func (p *pacer) silent() bool {
	return len(p.outstanding) > 0 && time.Since(p.lastConfirm) >= silenceStop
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
