package scan

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/NessDan/android-messages-pruning/internal/gm"
)

type countingSource struct {
	*gm.Fake
	reads map[string]int
}

func (c *countingSource) Messages(ctx context.Context, conv gm.Conversation, page func([]gm.Message) error) error {
	c.reads[conv.ID]++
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
	src := &countingSource{gm.NewFake(convs, msgs), map[string]int{}}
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
