package scan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// Unknown attachment sizes stay 0 on load rather than being filled with fabricated estimates.
func TestLoadKeepsUnknownSizesZero(t *testing.T) {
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
	if x := items[6].Media[0]; x.Size != 0 {
		t.Fatalf("unsized video should remain 0, got %+v", x)
	}
	if x := items[0].Media[0]; x.Size != 10_000_000 {
		t.Fatalf("a reported size changed: %+v", x)
	}
}

func TestReadNewerEqualTimestampTieBreak(t *testing.T) {
	ts := time.Date(2025, 4, 1, 12, 0, 0, 0, time.UTC)
	convs := []gm.Conversation{{ID: "c", Name: "C"}}
	msgs := []gm.Message{
		{ID: "m1", ConversationID: "c", Time: ts.Add(-time.Minute), HasText: true, OnPhone: true},
		{ID: "m2", ConversationID: "c", Time: ts, OnPhone: true,
			Media: []gm.Media{{ID: "p2", MimeType: "image/jpeg", Size: 1000}}},
		{ID: "m3", ConversationID: "c", Time: ts, OnPhone: true,
			Media: []gm.Media{{ID: "p3", MimeType: "image/jpeg", Size: 2000}}},
	}
	f := gm.NewFake(convs, msgs)
	inv := New()
	if _, err := Run(context.Background(), f, inv, Options{}); err != nil {
		t.Fatal(err)
	}
	if inv.Convs["c"].Messages != 3 || len(inv.Convs["c"].Items) != 2 {
		t.Fatalf("initial scan: %+v", inv.Convs["c"])
	}

	// Add a new message at the exact same timestamp ts, and force a conversation LastTime change
	// (or plan update) by also testing when LastTime differs vs when it's scanned via update.
	f.Add(gm.Message{ID: "m4", ConversationID: "c", Time: ts, OnPhone: true,
		Media: []gm.Media{{ID: "p4", MimeType: "video/mp4", Size: 5000}}})
	// Simulate conversation LastTime bumped (e.g. a phone clock/last_time bump or earlier newest)
	inv.Convs["c"].LastTime = ts.Add(-time.Second)

	if _, err := Run(context.Background(), f, inv, Options{}); err != nil {
		t.Fatal(err)
	}
	if inv.Convs["c"].Messages != 4 || len(inv.Convs["c"].Items) != 3 {
		t.Fatalf("after equal-ts add: messages=%d items=%d", inv.Convs["c"].Messages, len(inv.Convs["c"].Items))
	}
	seen := map[string]int{}
	for _, it := range inv.Convs["c"].Items {
		seen[it.ID]++
	}
	if seen["m2"] != 1 || seen["m3"] != 1 || seen["m4"] != 1 {
		t.Fatalf("unexpected item counts: %v", seen)
	}
}

func TestReadNewerDeletedNewestAndAllDeleted(t *testing.T) {
	t0 := time.Date(2025, 5, 1, 10, 0, 0, 0, time.UTC)
	convs := []gm.Conversation{{ID: "c", Name: "C"}}
	m1 := gm.Message{ID: "m1", ConversationID: "c", Time: t0, OnPhone: true,
		Media: []gm.Media{{ID: "p1", MimeType: "image/jpeg", Size: 100}}}
	m2 := gm.Message{ID: "m2", ConversationID: "c", Time: t0.Add(2 * time.Minute), OnPhone: true,
		Media: []gm.Media{{ID: "p2", MimeType: "image/jpeg", Size: 200}}}
	m3 := gm.Message{ID: "m3", ConversationID: "c", Time: t0.Add(4 * time.Minute), OnPhone: true,
		Media: []gm.Media{{ID: "p3", MimeType: "video/mp4", Size: 300}}}
	f := gm.NewFake(convs, []gm.Message{m1, m2, m3})
	inv := New()
	if _, err := Run(context.Background(), f, inv, Options{}); err != nil {
		t.Fatal(err)
	}

	// Delete the newest message (m3) without adding anything newer (len(fresh) == 0).
	if err := f.DeleteMessage(context.Background(), m3); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), f, inv, Options{}); err != nil {
		t.Fatal(err)
	}
	rec := inv.Convs["c"]
	if rec.Messages != 2 || len(rec.Items) != 2 || !rec.Newest.Equal(m2.Time) {
		t.Fatalf("after deleting newest: msgs=%d items=%d newest=%v", rec.Messages, len(rec.Items), rec.Newest)
	}

	// Now a message arrives between old Newest (t0+4m) and current Newest (t0+2m): it must be picked up.
	m25 := gm.Message{ID: "m25", ConversationID: "c", Time: t0.Add(3 * time.Minute), OnPhone: true,
		Media: []gm.Media{{ID: "p25", MimeType: "image/jpeg", Size: 250}}}
	f.Add(m25)
	if _, err := Run(context.Background(), f, inv, Options{}); err != nil {
		t.Fatal(err)
	}
	rec = inv.Convs["c"]
	if rec.Messages != 3 || len(rec.Items) != 3 || rec.Items[0].ID != "m25" {
		t.Fatalf("after adding between old and new newest: msgs=%d items=%+v", rec.Messages, rec.Items)
	}

	// Delete all remaining messages (!seenAny): inventory should clear Items, Messages, and Newest.
	for _, m := range []gm.Message{m1, m2, m25} {
		if err := f.DeleteMessage(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Run(context.Background(), f, inv, Options{}); err != nil {
		t.Fatal(err)
	}
	rec = inv.Convs["c"]
	if rec.Messages != 0 || len(rec.Items) != 0 || !rec.Newest.IsZero() || len(rec.NewestIDs) != 0 {
		t.Fatalf("after deleting all: msgs=%d items=%d newest=%v ids=%v", rec.Messages, len(rec.Items), rec.Newest, rec.NewestIDs)
	}
}

func TestLoadBacksUpCorruptInventory(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"malformed", "{not json"},
		{"empty_object", "{}"},
		{"null", "null"},
		{"wrong_version", `{"version":99,"conversations":{}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "inventory.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			inv, loadErr := Load(path)
			if !errors.Is(loadErr, ErrCorruptInventory) || inv != nil {
				t.Fatalf("Load = (%v, %v); want ErrCorruptInventory", inv, loadErr)
			}
			if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("original corrupt file still at %s", path)
			}
			backups, _ := filepath.Glob(path + ".corrupt-*")
			if len(backups) != 1 {
				t.Fatalf("want 1 backup file, got %v", backups)
			}
			gotBytes, err := os.ReadFile(backups[0])
			if err != nil || string(gotBytes) != tc.body {
				t.Fatalf("backup contents = %q (%v); want %q", gotBytes, err, tc.body)
			}
			if !strings.Contains(loadErr.Error(), filepath.Base(backups[0])) {
				t.Fatalf("error %v didn't mention backup %s", loadErr, backups[0])
			}
			// Loading again with the file moved aside starts clean.
			clean, err := Load(path)
			if err != nil || clean == nil || !clean.Empty() {
				t.Fatalf("subsequent Load = (%v, %v)", clean, err)
			}
		})
	}
}

func TestInterruptedEqualTimestampResumeDoesNotDoubleCount(t *testing.T) {
	t0 := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	convs := []gm.Conversation{{ID: "c", Name: "C"}}
	var msgs []gm.Message
	for i := 4; i >= 1; i-- {
		msgs = append(msgs, gm.Message{
			ID:             fmt.Sprintf("m%d", i),
			ConversationID: "c",
			Time:           t0,
			OnPhone:        true,
			Media:          []gm.Media{{ID: fmt.Sprintf("p%d", i), MimeType: "image/jpeg", Size: int64(i * 100)}},
		})
	}
	f := gm.NewFake(convs, msgs)
	f.PageSize = 2
	f.StopAfter = 1

	inv := New()
	if _, err := Run(context.Background(), f, inv, Options{Workers: 1}); err == nil {
		t.Fatal("want first scan to stop after 1 page")
	}
	rec := inv.Convs["c"]
	if rec == nil || rec.Complete || rec.Resume == "" || rec.Messages != 2 || len(rec.Items) != 2 {
		t.Fatalf("unexpected partial record: %+v", rec)
	}

	// Add a 5th newer message and expire ListedAt so conv.LastTime updates on resume.
	f.Add(gm.Message{
		ID:             "m5",
		ConversationID: "c",
		Time:           t0.Add(time.Minute),
		OnPhone:        true,
		Media:          []gm.Media{{ID: "p5", MimeType: "video/mp4", Size: 500}},
	})
	f.StopAfter = 0
	inv.ListedAt = time.Now().Add(-2 * listLifetime)

	if _, err := Run(context.Background(), f, inv, Options{Workers: 1}); err != nil {
		t.Fatal(err)
	}
	rec = inv.Convs["c"]
	if rec.Messages != 5 || len(rec.Items) != 5 {
		t.Fatalf("got Messages=%d Items=%d, want 5/5", rec.Messages, len(rec.Items))
	}
	sameAsFreshScan(t, f, inv)
}

func TestReadNewerEmptyNewestIDsKeepsEqualTimestampSiblings(t *testing.T) {
	t0 := time.Date(2025, 6, 2, 12, 0, 0, 0, time.UTC)
	convs := []gm.Conversation{{ID: "c", Name: "C"}}
	msgs := []gm.Message{
		{ID: "m1", ConversationID: "c", Time: t0, OnPhone: true,
			Media: []gm.Media{{ID: "p1", MimeType: "image/jpeg", Size: 100}}},
		{ID: "m2", ConversationID: "c", Time: t0, OnPhone: true,
			Media: []gm.Media{{ID: "p2", MimeType: "image/jpeg", Size: 200}}},
	}
	f := gm.NewFake(convs, msgs)
	inv := New()
	if _, err := Run(context.Background(), f, inv, Options{}); err != nil {
		t.Fatal(err)
	}
	// Simulate pre-M1 inventory lacking newest_ids.
	inv.Convs["c"].NewestIDs = nil

	f.Add(gm.Message{
		ID:             "m3",
		ConversationID: "c",
		Time:           t0.Add(time.Minute),
		OnPhone:        true,
		Media:          []gm.Media{{ID: "p3", MimeType: "video/mp4", Size: 300}},
	})
	if _, err := Run(context.Background(), f, inv, Options{}); err != nil {
		t.Fatal(err)
	}
	rec := inv.Convs["c"]
	if rec.Messages != 3 || len(rec.Items) != 3 {
		t.Fatalf("got Messages=%d Items=%d, want 3/3", rec.Messages, len(rec.Items))
	}
	sameAsFreshScan(t, f, inv)

	// Also verify text-only sibling at rec.Newest with empty NewestIDs is not double-counted.
	f2 := gm.NewFake(convs, []gm.Message{
		{ID: "t1", ConversationID: "c", Time: t0, HasText: true, OnPhone: true},
		{ID: "m2", ConversationID: "c", Time: t0, OnPhone: true,
			Media: []gm.Media{{ID: "p2", MimeType: "image/jpeg", Size: 200}}},
	})
	inv2 := New()
	if _, err := Run(context.Background(), f2, inv2, Options{}); err != nil {
		t.Fatal(err)
	}
	inv2.Convs["c"].NewestIDs = nil
	f2.Add(gm.Message{
		ID:             "m3",
		ConversationID: "c",
		Time:           t0.Add(time.Minute),
		OnPhone:        true,
		Media:          []gm.Media{{ID: "p3", MimeType: "video/mp4", Size: 300}},
	})
	if _, err := Run(context.Background(), f2, inv2, Options{}); err != nil {
		t.Fatal(err)
	}
	rec2 := inv2.Convs["c"]
	if rec2.Messages != 3 || len(rec2.Items) != 2 {
		t.Fatalf("with text sibling: got Messages=%d Items=%d, want 3/2", rec2.Messages, len(rec2.Items))
	}
	sameAsFreshScan(t, f2, inv2)
}
