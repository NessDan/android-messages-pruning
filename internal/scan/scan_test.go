package scan

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/NessDan/android-messages-pruning/internal/gm"
)

type countingSource struct {
	*gm.Fake
	mu    sync.Mutex
	reads map[string]int
}

func (c *countingSource) Messages(ctx context.Context, conv gm.Conversation, from string, page func([]gm.Message, string) error) error {
	c.mu.Lock()
	c.reads[conv.ID]++
	c.mu.Unlock()
	return c.Fake.Messages(ctx, conv, from, page)
}

func TestScanIsIncrementalAndPersists(t *testing.T) {
	t0 := time.Date(2022, 1, 1, 12, 0, 0, 0, time.Local)
	convs := []gm.Conversation{{ID: "a", Name: "A"}, {ID: "b", Name: "B"}}
	msgs := []gm.Message{
		{ID: "a1", ConversationID: "a", Time: t0, HasText: true, OnPhone: true},
		{ID: "a2", ConversationID: "a", Time: t0.Add(time.Hour), OnPhone: true,
			Media: []gm.Media{{ID: "m", MimeType: "video/mp4", Size: 10e6}}},
		{ID: "b1", ConversationID: "b", Time: t0, OnPhone: true, Media: []gm.Media{{ID: "n", MimeType: "image/png", Size: 3e6}}},
		{ID: "b2", ConversationID: "b", Time: t0.Add(time.Minute), System: true},
	}
	src := &countingSource{Fake: gm.NewFake(convs, msgs), reads: map[string]int{}}
	path := filepath.Join(t.TempDir(), "inventory.json")

	inv := New()
	if _, err := Run(context.Background(), src, inv, Options{Save: func() error { return inv.Save(path) }}); err != nil {
		t.Fatal(err)
	}
	if inv.Convs["a"].Messages != 2 || len(inv.Convs["a"].Items) != 1 || inv.Convs["b"].Messages != 1 || !inv.Complete() {
		t.Fatalf("unexpected inventory: %+v %+v", inv.Convs["a"], inv.Convs["b"])
	}

	// A second scan from disk re-reads nothing when nothing changed...
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := Run(context.Background(), src, loaded, Options{})
	if err != nil || st.Reread != 0 || st.Reused != 2 {
		t.Fatalf("second scan: %+v %v", st, err)
	}
	// ...re-reads only the conversation that changed...
	if err := src.DeleteMessage(context.Background(), msgs[1]); err != nil {
		t.Fatal(err)
	}
	st, err = Run(context.Background(), src, loaded, Options{})
	if err != nil || st.Reread != 1 || src.reads["a"] != 2 || src.reads["b"] != 1 {
		t.Fatalf("third scan: %+v %v reads=%v", st, err, src.reads)
	}
	if len(loaded.Convs["a"].Items) != 0 {
		t.Fatalf("deleted video still in inventory")
	}
	// ...and --refresh re-reads everything.
	st, err = Run(context.Background(), src, loaded, Options{Refresh: true})
	if err != nil || st.Reread != 2 {
		t.Fatalf("refresh scan: %+v %v", st, err)
	}
}

func TestInventoryNeverStoresText(t *testing.T) {
	// The model has no field for message text at all; this guards against adding one by accident.
	m := gm.Message{ID: "x", HasText: true}
	inv := New()
	inv.Convs["c"] = &Conv{Items: []gm.Message{m}}
	path := filepath.Join(t.TempDir(), "inv.json")
	if err := inv.Save(path); err != nil {
		t.Fatal(err)
	}
	back, err := Load(path)
	if err != nil || len(back.Convs["c"].Items) != 1 || !back.Convs["c"].Items[0].HasText {
		t.Fatalf("round trip failed: %v", err)
	}
}

func TestParallelScanMatchesSequential(t *testing.T) {
	phone, err := gm.DemoPhone("")
	if err != nil {
		t.Fatal(err)
	}
	totals := func(inv *Inventory) (msgs, items int, bytes int64) {
		for _, c := range inv.Convs {
			msgs += c.Messages
			items += len(c.Items)
			for _, m := range c.Items {
				bytes += m.MediaSize()
			}
		}
		return
	}
	seq, par := New(), New()
	if _, err := Run(context.Background(), phone, seq, Options{Workers: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), phone, par, Options{Workers: 8}); err != nil {
		t.Fatal(err)
	}
	m1, i1, b1 := totals(seq)
	m2, i2, b2 := totals(par)
	if m1 != m2 || i1 != i2 || b1 != b2 || len(seq.Convs) != len(par.Convs) || !par.Complete() {
		t.Fatalf("parallel scan differs: %d/%d/%d vs %d/%d/%d", m1, i1, b1, m2, i2, b2)
	}
}

// A phone with one long conversation (every 10th message a photo) and a short one.
func longPhone() (*gm.Fake, time.Time) {
	t0 := time.Date(2020, 1, 1, 12, 0, 0, 0, time.Local)
	var msgs []gm.Message
	for i := 0; i < 1000; i++ {
		m := gm.Message{ID: fmt.Sprintf("big%d", i), ConversationID: "big", Time: t0.Add(time.Duration(i) * time.Minute),
			OnPhone: true, HasText: true}
		if i%10 == 0 {
			m.HasText = false
			m.Media = []gm.Media{{ID: m.ID, MimeType: "image/jpeg", Size: 2e6}}
		}
		msgs = append(msgs, m)
	}
	for i := 0; i < 5; i++ {
		msgs = append(msgs, gm.Message{ID: fmt.Sprintf("small%d", i), ConversationID: "small",
			Time: t0.Add(-time.Duration(i+1) * time.Hour), OnPhone: true, HasText: true})
	}
	f := gm.NewFake([]gm.Conversation{{ID: "big", Name: "Big"}, {ID: "small", Name: "Small"}}, msgs)
	f.PageSize = 50
	return f, t0.Add(1000 * time.Minute)
}

func sameAsFreshScan(t *testing.T, f *gm.Fake, inv *Inventory) {
	t.Helper()
	fresh := New()
	if _, err := Run(context.Background(), f, fresh, Options{}); err != nil {
		t.Fatal(err)
	}
	for id, want := range fresh.Convs {
		got := inv.Convs[id]
		if got == nil || !got.Complete || got.Resume != "" || got.Messages != want.Messages || len(got.Items) != len(want.Items) {
			t.Fatalf("%s: got %+v, want %d messages and %d items", id, got, want.Messages, len(want.Items))
		}
		for i := range want.Items {
			if got.Items[i].ID != want.Items[i].ID {
				t.Fatalf("%s: item %d is %s, want %s (newest first)", id, i, got.Items[i].ID, want.Items[i].ID)
			}
		}
	}
}

func TestInterruptedScanCarriesOnMidConversation(t *testing.T) {
	f, later := longPhone()
	f.StopAfter = 7 // the connection drops after 350 messages
	inv := New()
	if _, err := Run(context.Background(), f, inv, Options{Workers: 1}); err == nil {
		t.Fatal("want the scan to stop")
	}
	big := inv.Convs["big"]
	if big == nil || big.Complete || big.Resume == "" || big.Messages != 350 || len(big.Items) != 35 {
		t.Fatalf("partly read conversation not kept: %+v", big)
	}
	// Meanwhile three messages arrive, one with a photo.
	f.Add(gm.Message{ID: "new1", ConversationID: "big", Time: later.Add(time.Minute), OnPhone: true, HasText: true},
		gm.Message{ID: "new2", ConversationID: "big", Time: later.Add(2 * time.Minute), OnPhone: true,
			Media: []gm.Media{{ID: "p", MimeType: "image/jpeg", Size: 3e6}}},
		gm.Message{ID: "new3", ConversationID: "big", Time: later.Add(3 * time.Minute), OnPhone: true, HasText: true})

	f.StopAfter, f.Pages = 0, 0
	inv.ListedAt = time.Now().Add(-2 * listLifetime) // carrying on later: the list is listed again
	if _, err := Run(context.Background(), f, inv, Options{Workers: 1}); err != nil {
		t.Fatal(err)
	}
	// One page for the new messages, the 13 pages it hadn't read yet, and the short conversation.
	if f.Pages != 15 {
		t.Fatalf("read %d pages; a scan that carries on should need 15", f.Pages)
	}
	sameAsFreshScan(t, f, inv)
}

func TestChangedConversationReadsOnlyWhatsNew(t *testing.T) {
	f, later := longPhone()
	inv := New()
	if _, err := Run(context.Background(), f, inv, Options{}); err != nil {
		t.Fatal(err)
	}
	f.Add(gm.Message{ID: "new1", ConversationID: "big", Time: later.Add(time.Minute), OnPhone: true,
		Media: []gm.Media{{ID: "v", MimeType: "video/mp4", Size: 30e6}}})
	f.Pages = 0
	st, err := Run(context.Background(), f, inv, Options{})
	if err != nil || st.Reread != 1 || st.Reused != 1 || f.Pages != 1 {
		t.Fatalf("want one page read for one new message: %+v, %d pages, %v", st, f.Pages, err)
	}
	sameAsFreshScan(t, f, inv)
	if inv.Convs["big"].Items[0].ID != "new1" {
		t.Fatalf("new video isn't first: %s", inv.Convs["big"].Items[0].ID)
	}
}

func TestOlderInventoriesAreReadInFull(t *testing.T) {
	conv := gm.Conversation{ID: "c", LastTime: time.Now()}
	old := &Conv{Conversation: gm.Conversation{ID: "c", LastTime: time.Now().Add(-time.Hour)}, Messages: 10, Complete: true}
	if p := planFor(conv, old, false); p != whole {
		t.Fatalf("a changed conversation from an inventory without Newest got plan %d", p)
	}
	old.LastTime = conv.LastTime
	if p := planFor(conv, old, false); p != reuse {
		t.Fatalf("an unchanged conversation got plan %d", p)
	}
}

func TestUnfinishedScanCarriesOnWithItsConversationList(t *testing.T) {
	f, _ := longPhone()
	f.StopAfter = 3
	inv := New()
	if _, err := Run(context.Background(), f, inv, Options{Workers: 1}); err == nil {
		t.Fatal("want the scan to stop")
	}
	if inv.Complete() || len(inv.List) != 2 {
		t.Fatalf("unfinished scan: complete=%v list=%d", inv.Complete(), len(inv.List))
	}
	// A message that arrives now is left for the next scan, which lists the conversations again.
	f.Add(gm.Message{ID: "n", ConversationID: "small", Time: time.Now(), OnPhone: true,
		Media: []gm.Media{{ID: "n", MimeType: "image/jpeg", Size: 1e6}}})
	f.StopAfter = 0
	st, err := Run(context.Background(), f, inv, Options{Workers: 1})
	if err != nil || !st.ListReused || !inv.Complete() || inv.List != nil || inv.Unfinished {
		t.Fatalf("carrying on: %+v %v (list %d, unfinished %v)", st, err, len(inv.List), inv.Unfinished)
	}
	st, err = Run(context.Background(), f, inv, Options{})
	if err != nil || st.ListReused || st.Reread != 1 || st.Reused != 1 {
		t.Fatalf("a new scan should list again and read the new message: %+v %v", st, err)
	}
	sameAsFreshScan(t, f, inv)
}

// An unfinished scan is saved before sizes are estimated; loading it must fill them in, or
// previews would count only the few attachments Google reported a size for.
func TestLoadEstimatesSizesOfAnUnfinishedScan(t *testing.T) {
	inv := New()
	inv.Unfinished = true
	c := &Conv{Conversation: gm.Conversation{ID: "c", Name: "C"}}
	for i := 0; i < 6; i++ {
		c.Items = append(c.Items, gm.Message{ID: fmt.Sprint("sized", i), OnPhone: true,
			Media: []gm.Media{{ID: fmt.Sprint("m", i), MimeType: "video/mp4", Size: int64(10+i) * 1_000_000}}})
	}
	c.Items = append(c.Items, gm.Message{ID: "unsized", OnPhone: true,
		Media: []gm.Media{{ID: "u", MimeType: "video/mp4"}}})
	inv.Convs["c"] = c
	path := filepath.Join(t.TempDir(), "inventory.json")
	if err := inv.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	items := got.Convs["c"].Items
	if x := items[6].Media[0]; !x.Estimated || x.Size != 13_000_000 {
		t.Fatalf("unsized video: want this phone's typical 13 MB, marked as an estimate; got %+v", x)
	}
	if x := items[0].Media[0]; x.Estimated || x.Size != 10_000_000 {
		t.Fatalf("a reported size changed: %+v", x)
	}
}
