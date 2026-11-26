package prune

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/NessDan/android-messages-pruning/internal/gm"
	"github.com/NessDan/android-messages-pruning/internal/scan"
)

const MB = 1_000_000

func TestMain(m *testing.M) {
	// Wait for a busy fake phone in milliseconds, not minutes.
	phoneWait, stillThereGrace, pollInterval = 200*time.Millisecond, 50*time.Millisecond, time.Millisecond
	slowReadBack, cooldown, checkedPace = 20*time.Millisecond, time.Millisecond, time.Millisecond
	noticeWait, firstNotice, finishWait, noticeTick = 50*time.Millisecond, 50*time.Millisecond, 200*time.Millisecond, 5*time.Millisecond
	lostAfter, silenceStop, maxBehind, resumeBelow = time.Second, 300*time.Millisecond, 5, 1
	os.Exit(m.Run())
}

var day = func(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02", s, time.Local)
	if err != nil {
		panic(err)
	}
	return t.Add(12 * time.Hour)
}

func media(mime string, size int64) []gm.Media {
	return []gm.Media{{ID: "x", MimeType: mime, Size: size, Key: []byte{1}}}
}

// A small phone: every case the filters have to get right.
func testPhone() *gm.Fake {
	convs := []gm.Conversation{
		{ID: "mom", Name: "Mom", Members: []string{"Mom"}},
		{ID: "fam", Name: "Mom, Dad, Sam", IsGroup: true, Members: []string{"Mom", "Dad", "Sam"}},
		{ID: "bob", Name: "Bob Jones", Members: []string{"+1 (415) 555-0142"}},
	}
	msgs := []gm.Message{
		{ID: "text1", ConversationID: "mom", Time: day("2020-01-01"), HasText: true, OnPhone: true},
		{ID: "vid-old", ConversationID: "mom", Time: day("2019-05-01"), OnPhone: true, Media: media("video/mp4", 80*MB)},
		{ID: "photo-small", ConversationID: "mom", Time: day("2019-06-01"), OnPhone: true, Media: media("image/jpeg", 2*MB)},
		{ID: "photo-big", ConversationID: "mom", Time: day("2023-06-01"), OnPhone: true, Media: media("image/jpeg", 9*MB)},
		{ID: "mms-with-caption", ConversationID: "fam", Time: day("2018-01-01"), OnPhone: true, HasText: true,
			Media: media("image/jpeg", 30*MB)},
		{ID: "vid-expired", ConversationID: "fam", Time: day("2018-02-01"), OnPhone: false, Media: media("video/mp4", 50*MB)},
		{ID: "vid-fam", ConversationID: "fam", Time: day("2021-02-01"), OnPhone: true, Media: media("video/mp4", 120*MB)},
		{ID: "audio", ConversationID: "fam", Time: day("2021-03-01"), OnPhone: true, Media: media("audio/mp4", 6*MB)},
		{ID: "pdf", ConversationID: "bob", Time: day("2022-03-01"), OnPhone: true, Media: media("application/pdf", 7*MB)},
		{ID: "vid-bob", ConversationID: "bob", Time: day("2024-03-01"), OnPhone: true, Media: media("video/mp4", 40*MB)},
		{ID: "tombstone", ConversationID: "bob", Time: day("2024-03-02"), System: true},
	}
	return gm.NewFake(convs, msgs)
}

func scanned(t *testing.T, f *gm.Fake) *scan.Inventory {
	t.Helper()
	inv := scan.New()
	if _, err := scan.Run(context.Background(), f, inv, scan.Options{}); err != nil {
		t.Fatal(err)
	}
	return inv
}

func ids(cands []Candidate) []string {
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.Msg.ID
	}
	return out
}

func eq(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestSelectNeverTakesTextOrMissingMedia(t *testing.T) {
	inv := scanned(t, testPhone())
	all := Filters{MinSize: 0, Types: map[string]bool{"image": true, "video": true, "audio": true, "other": true}}
	got := ids(Select(inv, all))
	eq(t, got, "vid-old", "photo-small", "vid-fam", "audio", "pdf", "photo-big", "vid-bob")
	for _, id := range got {
		if id == "mms-with-caption" || id == "text1" || id == "vid-expired" || id == "tombstone" {
			t.Fatalf("%s must never be selected", id)
		}
	}
}

func TestSelectFilters(t *testing.T) {
	inv := scanned(t, testPhone())
	f := DefaultFilters() // photos+videos >= 5 MB
	eq(t, ids(Select(inv, f)), "vid-old", "vid-fam", "photo-big", "vid-bob")

	f.Types = map[string]bool{"video": true}
	f.Before = day("2022-01-01")
	eq(t, ids(Select(inv, f)), "vid-old", "vid-fam")

	f = DefaultFilters()
	f.Skip = []string{"mom"} // matches "Mom" and "Mom, Dad, Sam"
	eq(t, ids(Select(inv, f)), "vid-bob")

	f = DefaultFilters()
	f.Only = []string{"415.555.0142"} // by number, any formatting
	eq(t, ids(Select(inv, f)), "vid-bob")

	f = DefaultFilters()
	f.LargestFirst, f.Limit = true, 2
	eq(t, ids(Select(inv, f)), "vid-fam", "vid-old")
}

func applyOpts(t *testing.T, f *gm.Fake, inv *scan.Inventory) Options {
	return Options{Source: f, Inventory: inv, JournalDir: filepath.Join(t.TempDir(), "journals"), Rules: "test"}
}

func journalEvents(t *testing.T, path string) map[string]int {
	t.Helper()
	fh, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	counts := map[string]int{}
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		var rec map[string]any
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		counts[rec["event"].(string)]++
	}
	return counts
}

func TestApplyDeletesExactlyTheSelection(t *testing.T) {
	f := testPhone()
	inv := scanned(t, f)
	cands := Select(inv, DefaultFilters())
	res, err := Apply(context.Background(), cands, applyOpts(t, f, inv))
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 4 || res.Failed != 0 || !res.Verified || res.Bytes != (80+120+9+40)*MB {
		t.Fatalf("unexpected result %+v", res)
	}
	// Re-scan the phone: the four are gone, everything else is still there.
	after := scanned(t, f)
	var left []string
	for _, c := range []string{"mom", "fam", "bob"} {
		for _, m := range after.Convs[c].Items {
			left = append(left, m.ID)
		}
	}
	sort.Strings(left)
	eq(t, left, "audio", "mms-with-caption", "pdf", "photo-small", "vid-expired")
	if after.Convs["mom"].Messages != 2 { // text1 + photo-small
		t.Fatalf("mom has %d messages", after.Convs["mom"].Messages)
	}
	if ev := journalEvents(t, res.Journal); ev["deleted"] != 4 || ev["run_end"] != 1 {
		t.Fatalf("journal: %v", ev)
	}
	// The inventory was updated in place too.
	if n := len(Select(inv, DefaultFilters())); n != 0 {
		t.Fatalf("%d candidates left in the inventory", n)
	}
}

func TestStopsWhenThePhoneSaysYesButKeepsTheMessage(t *testing.T) {
	f := testPhone()
	f.IgnoreDeletes = true
	inv := scanned(t, f)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, f, inv))
	if !errors.Is(err, ErrStopped) || res.Deleted != 0 || f.Deletes != 1 {
		t.Fatalf("want a stop after the first delete; got err=%v res=%+v deletes=%d", err, res, f.Deletes)
	}
}

func TestWaitsForABusyPhone(t *testing.T) {
	f := testPhone()
	f.NoNotices = true
	f.SilentReads = 3 // the first read-backs go unanswered, then the phone catches up
	inv := scanned(t, f)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, f, inv))
	if err != nil || res.Deleted != 4 || !res.Verified {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
}

// A phone that reads back slowly is falling behind on deletions: msgprune pauses until it's quick
// again instead of piling on more.
func TestLetsASlowPhoneCatchUp(t *testing.T) {
	f := testPhone()
	f.NoNotices = true
	f.SlowReads, f.ReadDelay = 2, 40*time.Millisecond
	inv := scanned(t, f)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, f, inv))
	if err != nil || res.Deleted != 4 || !res.Verified {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
	if ev := journalEvents(t, res.Journal); ev["phone_slow"] != 1 {
		t.Fatalf("want one pause for the slow phone, journal: %v", ev)
	}
}

func TestStopsWhenThePhoneStaysSilent(t *testing.T) {
	f := testPhone()
	f.NoNotices = true
	f.SilentReads = 1 << 30
	inv := scanned(t, f)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, f, inv))
	if !errors.Is(err, ErrStopped) || res.Deleted != 0 || f.Deletes != 1 {
		t.Fatalf("want a stop after the first, unconfirmable deletion; got err=%v res=%+v deletes=%d", err, res, f.Deletes)
	}
}

// What happened on a real phone: after ~950 deletions it accepted one more but stopped answering
// read-backs, so msgprune stopped without confirming it. The next run skips it and carries on.
func TestCarriesOnAfterThePhoneStoppedAnswering(t *testing.T) {
	f := testPhone()
	f.NoNotices = true
	inv := scanned(t, f)
	f.SilentAfter = 1
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, f, inv))
	if !errors.Is(err, ErrStopped) || res.Deleted != 0 || f.Deletes != 1 {
		t.Fatalf("want a stop after one unconfirmed deletion; got err=%v res=%+v deletes=%d", err, res, f.Deletes)
	}
	f.SilentAfter = 0
	res, err = Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, f, inv))
	if err != nil || res.Failed != 1 || res.Deleted != 3 || !res.Verified {
		t.Fatalf("second run: err=%v res=%+v", err, res)
	}
	if ev := journalEvents(t, res.Journal); ev["delete_failed"] != 1 || ev["deleted"] != 3 {
		t.Fatalf("journal: %v", ev)
	}
	if n := len(Select(inv, DefaultFilters())); n != 0 {
		t.Fatalf("%d candidates left in the inventory", n)
	}
}

// --no-check, for a phone too slow to read back: it never reads back, and a message an earlier
// run already deleted (the phone refuses it) doesn't stop the run.
func TestNoCheckDeletesWithoutReadingBack(t *testing.T) {
	f := testPhone()
	inv := scanned(t, f)
	cands := Select(inv, DefaultFilters())
	if err := f.DeleteMessage(context.Background(), cands[0].Msg); err != nil { // an earlier, unconfirmed deletion
		t.Fatal(err)
	}
	f.NoNotices = true
	f.SilentReads = 1 << 30 // any read-back would hang the run
	opts := applyOpts(t, f, inv)
	opts.NoCheck = true
	res, err := Apply(context.Background(), cands, opts)
	if err != nil || res.Deleted != 3 || res.Failed != 1 || res.Verified {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
	if f.SilentReads != 1<<30 {
		t.Fatalf("read back %d times", 1<<30-f.SilentReads)
	}
}

func manyVideos(n int) *gm.Fake {
	var msgs []gm.Message
	for i := 0; i < n; i++ {
		msgs = append(msgs, gm.Message{ID: fmt.Sprintf("m%03d", i), ConversationID: "c",
			Time: day("2020-01-01").Add(time.Duration(i) * time.Hour), OnPhone: true, Media: media("video/mp4", 10*MB)})
	}
	return gm.NewFake([]gm.Conversation{{ID: "c", Name: "C"}}, msgs)
}

// A refusal is most likely a message that's already gone, so only many in a row stop the run.
func TestStopsAfterManyRefusalsInARow(t *testing.T) {
	phone := manyVideos(40)
	phone.FailAfter = 2
	inv := scanned(t, phone)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, phone, inv))
	if !errors.Is(err, ErrStopped) || res.Deleted != 2 || res.Failed != maxRefusedInARow {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
	// Refused messages leave the inventory, so the next run doesn't trip over them again.
	if n := len(Select(inv, DefaultFilters())); n != 40-2-maxRefusedInARow {
		t.Fatalf("%d candidates left", n)
	}
}

func TestStopsAfterFiveFailuresInARow(t *testing.T) {
	phone := manyVideos(12)
	phone.DeleteErr = gm.ErrNoResponse
	inv := scanned(t, phone)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, phone, inv))
	if !errors.Is(err, ErrStopped) || res.Deleted != 0 || res.Failed != maxFailedInARow {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
}

// With notices, each deletion waits for the last one's: never more than one in flight, however
// slowly the phone confirms them.
func TestPacesByNotices(t *testing.T) {
	phone := manyVideos(20)
	phone.NoticeEvery = 10 * time.Millisecond
	inv := scanned(t, phone)
	began := time.Now()
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, phone, inv))
	if err != nil || res.Deleted != 20 || res.Confirmed != 20 || res.Unconfirmed != 0 || res.CheckedBy != "notices" {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
	if took := time.Since(began); took < 19*phone.NoticeEvery {
		t.Fatalf("20 deletions took %s, faster than the phone confirms them", took)
	}
	if ev := journalEvents(t, res.Journal); ev["deleted"] != 20 {
		t.Fatalf("journal: %v", ev)
	}
}

func TestGoesOnWhenANoticeIsLost(t *testing.T) {
	phone := manyVideos(6)
	phone.DropNotices = map[string]bool{"m002": true}
	inv := scanned(t, phone)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, phone, inv))
	if err != nil || res.Deleted != 6 || res.Confirmed != 5 || res.Unconfirmed != 1 {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
	if ev := journalEvents(t, res.Journal); ev["unconfirmed"] != 1 {
		t.Fatalf("journal: %v", ev)
	}
}

// A phone that confirms more slowly than msgprune deletes: once more than maxBehind deletions
// wait for notices, it pauses until the phone catches up, and every deletion gets confirmed.
func TestPausesWhenThePhoneFallsBehind(t *testing.T) {
	phone := manyVideos(15)
	phone.NoticeEvery = 120 * time.Millisecond // slower than noticeWait
	inv := scanned(t, phone)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, phone, inv))
	if err != nil || res.Deleted != 15 || res.Confirmed != 15 || res.Unconfirmed != 0 {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
	if ev := journalEvents(t, res.Journal); ev["paused"] == 0 {
		t.Fatalf("never paused for the phone, journal: %v", ev)
	}
}

// A phone that stops confirming has fallen behind: stop rather than pile on more.
func TestStopsWhenTheNoticesStop(t *testing.T) {
	phone := manyVideos(30)
	phone.NoticesUntil = 4
	inv := scanned(t, phone)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, phone, inv))
	if !errors.Is(err, ErrStopped) || res.Confirmed != 4 || res.Deleted != 4+maxBehind+1 {
		t.Fatalf("want a stop once %d deletions waited and the phone stayed silent; got err=%v res=%+v", maxBehind+1, err, res)
	}
}

func TestSaveToKeepsCopiesBeforeDeleting(t *testing.T) {
	f := testPhone()
	inv := scanned(t, f)
	opts := applyOpts(t, f, inv)
	opts.SaveTo = filepath.Join(t.TempDir(), "copies")
	fl := DefaultFilters()
	fl.Only = []string{"Bob"}
	res, err := Apply(context.Background(), Select(inv, fl), opts)
	if err != nil || res.Deleted != 1 || res.Saved != 1 {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
	path := filepath.Join(opts.SaveTo, "Bob Jones", "2024-03-01_12-00-00_received_vid-bob.mp4")
	st, err := os.Stat(path)
	if err != nil || st.Size() != 40*MB || !st.ModTime().Equal(day("2024-03-01")) {
		t.Fatalf("copy: %v %v", st, err)
	}
}

// Google reports sizes only for recent attachments, so most sizes are msgprune's estimates. A
// download that doesn't match an estimate is fine.
func TestSaveToAcceptsAttachmentsWhoseSizeWasEstimated(t *testing.T) {
	f := testPhone()
	f.Add(gm.Message{ID: "vid-unsized", ConversationID: "bob", Time: day("2022-05-01"), OnPhone: true,
		Media: []gm.Media{{ID: "unsized", MimeType: "video/mp4", Key: []byte{1}}}})
	f.FileSizes = map[string]int64{"unsized": 12 * MB}
	inv := scanned(t, f)
	opts := applyOpts(t, f, inv)
	opts.SaveTo = filepath.Join(t.TempDir(), "copies")
	fl := DefaultFilters()
	fl.Only = []string{"Bob"}
	cands := Select(inv, fl)
	if len(cands) != 2 || !cands[0].Msg.HasEstimate() {
		t.Fatalf("want the unsized video (with an estimated size) and vid-bob, got %v", ids(cands))
	}
	res, err := Apply(context.Background(), cands, opts)
	if err != nil || res.Deleted != 2 || res.Saved != 2 {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
	path := filepath.Join(opts.SaveTo, "Bob Jones", "2022-05-01_12-00-00_received_vid-unsized.mp4")
	if st, err := os.Stat(path); err != nil || st.Size() != 12*MB {
		t.Fatalf("copy: %v %v", st, err)
	}
}

func TestInterruptStopsCleanly(t *testing.T) {
	f := testPhone()
	inv := scanned(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := Apply(ctx, Select(inv, DefaultFilters()), applyOpts(t, f, inv))
	if err != nil || !res.Interrupted || res.Deleted != 0 || f.Deletes != 0 {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
}

// A source whose Google sign-in ends after a few deletions, like a real one copied from a browser
// that keeps refreshing it.
type signInEnds struct {
	*gm.Fake
	after int
}

func (s *signInEnds) DeleteMessage(ctx context.Context, msg gm.Message) error {
	if s.Deletes >= s.after {
		return gm.ErrSignInEnded
	}
	return s.Fake.DeleteMessage(ctx, msg)
}

func TestSignInEndingStopsWithoutCountingFailures(t *testing.T) {
	phone := testPhone()
	inv := scanned(t, phone)
	cands := Select(inv, DefaultFilters()) // 4 messages
	opts := applyOpts(t, phone, inv)
	opts.Source = &signInEnds{Fake: phone, after: 2}
	res, err := Apply(context.Background(), cands, opts)
	if !errors.Is(err, gm.ErrSignInEnded) || res.Failed != 0 || res.Deleted != 2 {
		t.Fatalf("want ErrSignInEnded after 2 deletions and no failures, got err=%v res=%+v", err, res)
	}
	// After a fresh sign-in, the run carries on with exactly the two not yet deleted.
	left := StillPending(cands)
	if len(left) != 2 || left[0].Msg.ID != cands[2].Msg.ID || left[1].Msg.ID != cands[3].Msg.ID {
		t.Fatalf("StillPending gave %v", ids(left))
	}
	opts.Source = phone
	res, err = Apply(context.Background(), left, opts)
	if err != nil || res.Deleted != 2 {
		t.Fatalf("second pass: err=%v res=%+v", err, res)
	}
}

// Google gives no size for most older videos, so they all get the same guess. A default minimum
// shouldn't keep or drop all of them at once; one you typed still applies.
func TestUnknownSizesPassTheDefaultMinimum(t *testing.T) {
	inv := scan.New()
	c := &scan.Conv{Conversation: gm.Conversation{ID: "c", Name: "C"}}
	c.Items = []gm.Message{
		{ID: "old-video", ConversationID: "c", Time: day("2023-01-01"), OnPhone: true,
			Media: []gm.Media{{ID: "v", MimeType: "video/mp4", Size: 3 * MB, Estimated: true}}},
		{ID: "small-photo", ConversationID: "c", Time: day("2023-01-02"), OnPhone: true,
			Media: []gm.Media{{ID: "p", MimeType: "image/jpeg", Size: 3 * MB, Estimated: true, Width: 4000, Height: 3000}}},
	}
	inv.Convs["c"] = c
	eq(t, ids(Select(inv, DefaultFilters())), "old-video")
	typed := DefaultFilters()
	typed.UnknownSizes = false
	if n := len(Select(inv, typed)); n != 0 {
		t.Fatalf("a typed minimum let %d through", n)
	}
}
