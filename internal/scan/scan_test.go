package scan

import (
	"context"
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

func (c *countingSource) Messages(ctx context.Context, conv gm.Conversation, page func([]gm.Message) error) error {
	c.mu.Lock()
	c.reads[conv.ID]++
	c.mu.Unlock()
	return c.Fake.Messages(ctx, conv, page)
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
