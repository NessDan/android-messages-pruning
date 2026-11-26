package gm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Fake is an in-memory phone used by the tests and by `msgprune --demo`. Deletions can be
// persisted to a small state file so a demo behaves consistently across commands.
type Fake struct {
	mu        sync.Mutex
	convs     []Conversation
	msgs      map[string][]Message // per conversation, newest first
	deleted   map[string]bool
	statePath string

	PageSize int
	// Test knobs.
	RefuseDeletes bool // DeleteMessage fails with ErrDeleteRefused
	IgnoreDeletes bool // DeleteMessage says yes but the message stays (StillThere keeps finding it)
	FailAfter     int  // if > 0, every delete after this many fails
	Deletes       int  // successful DeleteMessage calls
	Pages         int  // pages of messages served
	StopAfter     int  // if > 0, asking for more pages than this fails with ErrNoResponse
	// FileSizes gives the real size of attachments whose size the phone doesn't report, by media
	// ID: what DownloadMedia returns for them.
	FileSizes map[string]int64
	// A busy phone: StillThere fails with ErrNoResponse for the next SilentReads calls, and for
	// every call once SilentAfter (if > 0) deletions were made. The next SlowReads calls take
	// ReadDelay to answer.
	SilentReads int
	SilentAfter int
	SlowReads   int
	ReadDelay   time.Duration
	// Deletion notices: none with NoNotices. With NoticeEvery, the phone sends at most one per
	// NoticeEvery and the rest queue up, like a phone that's being throttled.
	NoNotices    bool
	NoticeEvery  time.Duration
	DropNotices  map[string]bool // message IDs whose notice never comes
	NoticesUntil int             // if > 0, only the first this many deletions get a notice
	DeleteErr    error           // if set, DeleteMessage fails with it
	notices      chan string
	nextNotice   time.Time
}

// Add puts new messages on the phone, as if they had just been sent or received.
func (f *Fake) Add(msgs ...Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range msgs {
		list := append(f.msgs[m.ConversationID], m)
		sort.SliceStable(list, func(i, j int) bool { return list[i].Time.After(list[j].Time) })
		f.msgs[m.ConversationID] = list
	}
}

// NewFake builds a phone from explicit data (messages in any order).
func NewFake(convs []Conversation, msgs []Message) *Fake {
	f := &Fake{convs: convs, msgs: map[string][]Message{}, deleted: map[string]bool{}, PageSize: 50,
		notices: make(chan string, 1<<16)}
	for _, m := range msgs {
		f.msgs[m.ConversationID] = append(f.msgs[m.ConversationID], m)
	}
	for id := range f.msgs {
		list := f.msgs[id]
		sort.SliceStable(list, func(i, j int) bool { return list[i].Time.After(list[j].Time) })
	}
	return f
}

func (f *Fake) Conversations(ctx context.Context) ([]Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Conversation, 0, len(f.convs))
	for _, c := range f.convs {
		c.LastTime = time.Time{}
		for _, m := range f.msgs[c.ID] {
			if !f.deleted[m.ID] {
				c.LastTime = m.Time
				break
			}
		}
		out = append(out, c)
	}
	return out, nil
}

func (f *Fake) Messages(ctx context.Context, conv Conversation, from string, page func([]Message, string) error) error {
	f.mu.Lock()
	var live []Message
	for _, m := range f.msgs[conv.ID] {
		if !f.deleted[m.ID] {
			live = append(live, m)
		}
	}
	size := f.PageSize
	f.mu.Unlock()
	if size <= 0 {
		size = 50
	}
	for start := resumeAt(live, from); start < len(live); start += size {
		if err := ctx.Err(); err != nil {
			return err
		}
		f.mu.Lock()
		if f.StopAfter > 0 && f.Pages >= f.StopAfter {
			f.mu.Unlock()
			return ErrNoResponse
		}
		f.Pages++
		f.mu.Unlock()
		end := min(start+size, len(live))
		next := ""
		if end < len(live) {
			next = fmt.Sprintf("%d:%s", live[end-1].Time.UnixNano(), live[end-1].ID)
		}
		if err := page(live[start:end], next); err != nil {
			return err
		}
	}
	return nil
}

// resumeAt finds where a resume point ("unixnano:id" of the last message read) leaves off.
func resumeAt(live []Message, from string) int {
	if from == "" {
		return 0
	}
	ts, id, _ := strings.Cut(from, ":")
	for i, m := range live {
		if m.ID == id {
			return i + 1
		}
	}
	n, _ := strconv.ParseInt(ts, 10, 64) // that message is gone: carry on with older ones
	for i, m := range live {
		if m.Time.UnixNano() < n {
			return i
		}
	}
	return len(live)
}

func (f *Fake) DeleteMessage(ctx context.Context, msg Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.DeleteErr != nil {
		return f.DeleteErr
	}
	if f.RefuseDeletes || (f.FailAfter > 0 && f.Deletes >= f.FailAfter) {
		return ErrDeleteRefused
	}
	found := false
	for _, m := range f.msgs[msg.ConversationID] {
		if m.ID == msg.ID && !f.deleted[m.ID] {
			found = true
		}
	}
	if !found {
		return ErrDeleteRefused
	}
	f.Deletes++
	if f.IgnoreDeletes {
		return nil
	}
	f.deleted[msg.ID] = true
	if !f.NoNotices && !f.DropNotices[msg.ID] && (f.NoticesUntil == 0 || f.Deletes <= f.NoticesUntil) {
		now := time.Now()
		at := now
		if f.NoticeEvery > 0 {
			if f.nextNotice.After(at) {
				at = f.nextNotice
			}
			f.nextNotice = at.Add(f.NoticeEvery)
		}
		id := msg.ID
		if wait := at.Sub(now); wait > 0 {
			time.AfterFunc(wait, func() { f.notices <- id })
		} else {
			f.notices <- id
		}
	}
	return f.saveState()
}

func (f *Fake) StillThere(ctx context.Context, msg Message) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.SilentReads > 0 {
		f.SilentReads--
		return false, ErrNoResponse
	}
	if f.SilentAfter > 0 && f.Deletes >= f.SilentAfter {
		return false, ErrNoResponse
	}
	if f.SlowReads > 0 {
		f.SlowReads--
		time.Sleep(f.ReadDelay)
	}
	for _, m := range f.msgs[msg.ConversationID] {
		if m.ID == msg.ID {
			return !f.deleted[m.ID], nil
		}
	}
	return false, nil
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func (f *Fake) DeletedNotices() <-chan string { return f.notices }

func (f *Fake) DownloadMedia(ctx context.Context, m Media) (io.ReadCloser, error) {
	n := m.Size
	if real, ok := f.FileSizes[m.ID]; ok {
		n = real
	}
	return io.NopCloser(io.LimitReader(zeros{}, n)), nil
}

func (f *Fake) Close() error { return nil }

func (f *Fake) saveState() error {
	if f.statePath == "" {
		return nil
	}
	ids := make([]string, 0, len(f.deleted))
	for id := range f.deleted {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	data, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return os.WriteFile(f.statePath, data, 0o600)
}

// ----- the demo phone -----------------------------------------------------------------------------

// DemoPhone is a realistic made-up phone: ~45 conversations and years of RCS and MMS history.
// Names are invented and numbers use the 555-01xx range reserved for fiction.
func DemoPhone(statePath string) (*Fake, error) {
	rng := rand.New(rand.NewPCG(2026, 11))
	type thread struct {
		people []string
		weight float64 // how chatty (and media-heavy) the conversation is
	}
	threads := []thread{
		{[]string{"Mom", "Dad", "Jordan Lee"}, 10}, {[]string{"Mom"}, 7}, {[]string{"Priya Shah"}, 6},
		{[]string{"Sam Rivera", "Taylor Brooks", "Chris Park", "Priya Shah", "Morgan Diaz", "Riley Chen"}, 6.5},
		{[]string{"Alex Kim"}, 4}, {[]string{"Dad"}, 3}, {[]string{"Morgan Diaz"}, 2.5},
		{[]string{"Avery Johnson", "Drew Patel", "Quinn Murphy"}, 2.5}, {[]string{"Riley Chen"}, 1.8},
		{[]string{"Jordan Lee"}, 1.6}, {[]string{"Casey Nguyen"}, 1.2}, {[]string{"Harper Wells"}, 1},
		{[]string{"Rowan Ellis"}, 0.8}, {[]string{"Skyler Gray"}, 0.6}, {[]string{"Logan Reyes"}, 0.5},
		{[]string{"Emerson Hall"}, 0.4},
	}
	for i := 0; i < 29; i++ {
		threads = append(threads, thread{[]string{fmt.Sprintf("(415) 555-01%02d", 20+i)}, 0.05 + float64(i%5)*0.04})
	}
	start := time.Date(2014, 3, 1, 9, 0, 0, 0, time.Local)
	rcsSince := time.Date(2020, 6, 1, 0, 0, 0, 0, time.Local)
	end := time.Date(2026, 11, 24, 20, 0, 0, 0, time.Local)
	span := end.Sub(start)

	var convs []Conversation
	var msgs []Message
	n := 0
	for i, t := range threads {
		conv := Conversation{ID: fmt.Sprintf("c%d", i+1), Name: joinNames(t.people), IsGroup: len(t.people) > 1,
			Members: t.people, Folder: "inbox"}
		if i == 9 || i == 13 {
			conv.Folder = "archive"
		}
		convs = append(convs, conv)
		count := int(t.weight * 3200)
		for k := 0; k < count; k++ {
			n++
			when := start.Add(time.Duration(math.Pow(rng.Float64(), 0.7) * float64(span)))
			rcs := when.After(rcsSince) && rng.Float64() < 0.9
			msg := Message{ID: fmt.Sprintf("m%d", n), ConversationID: conv.ID, Time: when,
				Outgoing: rng.Float64() < 0.45, OnPhone: true, Kind: "sms"}
			if rcs {
				msg.Kind = "rcs"
			}
			r := rng.Float64()
			switch {
			case r < 0.80: // plain text
				msg.HasText = true
			case r < 0.955: // photo
				msg.Media = []Media{demoMedia(rng, n, "image/jpeg", rcs)}
				if !rcs {
					msg.Kind = "mms"
					msg.HasText = rng.Float64() < 0.25 // MMS can carry a caption in the same message
				}
			case r < 0.985: // video
				msg.Media = []Media{demoMedia(rng, n, "video/mp4", rcs)}
				if !rcs {
					msg.Kind = "mms"
				}
			case r < 0.995: // voice note
				msg.Media = []Media{demoMedia(rng, n, "audio/mp4", rcs)}
			default: // a file
				msg.Media = []Media{demoMedia(rng, n, "application/pdf", rcs)}
			}
			if len(msg.Media) > 0 && !msg.Outgoing && rng.Float64() < 0.03 {
				msg.OnPhone = false // never downloaded / expired
			}
			if len(msg.Media) > 0 && end.Sub(when) > 30*24*time.Hour {
				// Like the real thing: Google only reports sizes for recent attachments.
				msg.Media[0].Size = 0
			}
			msgs = append(msgs, msg)
		}
	}
	f := NewFake(convs, msgs)
	f.PageSize = 100
	f.statePath = statePath
	if statePath != "" {
		if data, err := os.ReadFile(statePath); err == nil {
			var ids []string
			if err := json.Unmarshal(data, &ids); err != nil {
				return nil, fmt.Errorf("demo state %s is damaged: %w", statePath, err)
			}
			for _, id := range ids {
				f.deleted[id] = true
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return f, nil
}

func demoMedia(rng *rand.Rand, n int, mime string, rcs bool) Media {
	const kb, mb = 1000.0, 1000.0 * 1000
	var median, spread, lo, hi float64
	ext := "jpg"
	switch mime {
	case "image/jpeg":
		median, spread, lo, hi = 2.6*mb, 0.45, 0.4*mb, 9*mb
		if !rcs {
			median, spread, lo, hi = 420*kb, 0.5, 40*kb, 1.2*mb
		}
	case "video/mp4":
		ext = "mp4"
		median, spread, lo, hi = 38*mb, 0.9, 2*mb, 400*mb
		if !rcs {
			median, spread, lo, hi = 1.4*mb, 0.4, 0.3*mb, 3.5*mb
		}
	case "audio/mp4":
		ext = "m4a"
		median, spread, lo, hi = 400*kb, 0.6, 20*kb, 6*mb
	default:
		ext = "pdf"
		median, spread, lo, hi = 900*kb, 1.0, 30*kb, 40*mb
	}
	size := math.Exp(math.Log(median) + spread*rng.NormFloat64())
	size = math.Max(lo, math.Min(hi, size))
	w, h := int64(0), int64(0)
	switch mime {
	case "image/jpeg":
		w, h = 4032, 3024
		if !rcs {
			w, h = 1024, 768
		}
		size = float64(w*h) * 0.21 * math.Exp(0.3*rng.NormFloat64())
	case "video/mp4":
		w, h = 1920, 1080
		if !rcs {
			w, h = 640, 480
		}
	}
	return Media{ID: fmt.Sprintf("media%d", n), Name: fmt.Sprintf("file%d.%s", n, ext), MimeType: mime,
		Size: int64(size), Key: []byte{1}, Width: w, Height: h}
}

func joinNames(people []string) string {
	if len(people) <= 4 {
		out := ""
		for i, p := range people {
			if i > 0 {
				out += ", "
			}
			out += p
		}
		return out
	}
	return joinNames(people[:4]) + fmt.Sprintf(" +%d more", len(people)-4)
}
