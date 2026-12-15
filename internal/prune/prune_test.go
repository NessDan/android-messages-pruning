package prune

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NessDan/android-messages-pruning/internal/gm"
	"github.com/NessDan/android-messages-pruning/internal/scan"
)

const MB = 1_000_000

var (
	prodLostAfter   = lostAfter
	prodSilenceStop = silenceStop
)

func TestMain(m *testing.M) {
	// Wait for a busy fake phone in milliseconds, not minutes.
	phoneWait, stillThereGrace, pollInterval = 200*time.Millisecond, 50*time.Millisecond, time.Millisecond
	slowReadBack, cooldown, checkedPace = 20*time.Millisecond, time.Millisecond, time.Millisecond
	noticeWait, firstNotice, finishWait, noticeTick = 50*time.Millisecond, 50*time.Millisecond, 200*time.Millisecond, 5*time.Millisecond
	lostAfter, silenceStop, maxBehind, resumeBelow = time.Second, 300*time.Millisecond, 5, 1
	reconcileWait = 30 * time.Millisecond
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
	all := Filters{Types: map[string]bool{"image": true, "video": true, "audio": true, "other": true}}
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
	f := DefaultFilters() // photos and videos, oldest first
	eq(t, ids(Select(inv, f)), "vid-old", "photo-small", "vid-fam", "photo-big", "vid-bob")
	if got := Kinds(Select(inv, f)); got != "3 videos, 2 photos" {
		t.Fatalf("Kinds: %q", got)
	}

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
	f.Limit = 2 // the oldest two
	eq(t, ids(Select(inv, f)), "vid-old", "photo-small")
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
	if res.Deleted != 5 || res.Failed != 0 || !res.Verified {
		t.Fatalf("unexpected result %+v", res)
	}
	// Re-scan the phone: the five are gone, everything else is still there.
	after := scanned(t, f)
	var left []string
	for _, c := range []string{"mom", "fam", "bob"} {
		for _, m := range after.Convs[c].Items {
			left = append(left, m.ID)
		}
	}
	sort.Strings(left)
	eq(t, left, "audio", "mms-with-caption", "pdf", "vid-expired")
	if after.Convs["mom"].Messages != 1 { // text1
		t.Fatalf("mom has %d messages", after.Convs["mom"].Messages)
	}
	if ev := journalEvents(t, res.Journal); ev["deleted"] != 5 || ev["run_end"] != 1 {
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
	if err != nil || res.Deleted != 5 || !res.Verified {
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
	if err != nil || res.Deleted != 5 || !res.Verified {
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
	if err != nil || res.AlreadyGone != 1 || res.Failed != 0 || res.Deleted != 4 || !res.Verified {
		t.Fatalf("second run: err=%v res=%+v", err, res)
	}
	if ev := journalEvents(t, res.Journal); ev["already_gone"] != 1 || ev["deleted"] != 4 {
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
	if err != nil || res.Deleted != 4 || res.Failed != 1 || res.Verified {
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

// A refusal where the message is still on the phone keeps it in the inventory; many in a row stop the run.
func TestStopsAfterManyRefusalsInARow(t *testing.T) {
	phone := manyVideos(40)
	phone.FailAfter = 2
	inv := scanned(t, phone)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, phone, inv))
	if !errors.Is(err, ErrStopped) || res.Deleted != 2 || res.Failed != maxRefusedInARow {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
	// Refused messages that are still on the phone stay in the inventory.
	if n := len(Select(inv, DefaultFilters())); n != 40-2 {
		t.Fatalf("%d candidates left, want %d", n, 40-2)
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
	phone.SilentReads = 1 << 30 // phone stopped both pushing notices and answering read-backs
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

// Google reports sizes only for recent attachments, so older sizes are 0 (unknown). A download
// whose size wasn't known beforehand is fine as long as it is non-empty.
func TestSaveToAcceptsAttachmentsWithUnknownSize(t *testing.T) {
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
	if len(cands) != 2 || cands[0].Msg.Media[0].Size != 0 {
		t.Fatalf("want the unsized video (size 0) and vid-bob, got %v (size=%d)", ids(cands), cands[0].Msg.Media[0].Size)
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
	cands := Select(inv, DefaultFilters()) // 5 messages
	opts := applyOpts(t, phone, inv)
	opts.Source = &signInEnds{Fake: phone, after: 2}
	res, err := Apply(context.Background(), cands, opts)
	if !errors.Is(err, gm.ErrSignInEnded) || res.Failed != 0 || res.Deleted != 2 {
		t.Fatalf("want ErrSignInEnded after 2 deletions and no failures, got err=%v res=%+v", err, res)
	}
	// After a fresh sign-in, the run carries on with exactly the three not yet deleted.
	left := StillPending(cands)
	eq(t, ids(left), ids(cands[2:])...)
	opts.Source = phone
	res, err = Apply(context.Background(), left, opts)
	if err != nil || res.Deleted != 3 {
		t.Fatalf("second pass: err=%v res=%+v", err, res)
	}
}

func TestSilenceStopWorksWithProductionRatios(t *testing.T) {
	if prodLostAfter <= prodSilenceStop {
		t.Fatalf("production constants inverted: lostAfter=%v <= silenceStop=%v", prodLostAfter, prodSilenceStop)
	}
	oldLost, oldSilence := lostAfter, silenceStop
	lostAfter = prodLostAfter / 1000
	silenceStop = prodSilenceStop / 1000
	t.Cleanup(func() { lostAfter, silenceStop = oldLost, oldSilence })

	phone := manyVideos(30)
	phone.NoticesUntil = 4
	phone.SilentReads = 1 << 30 // phone stopped both pushing notices and answering read-backs
	inv := scanned(t, phone)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, phone, inv))
	if !errors.Is(err, ErrStopped) || res.Confirmed != 4 {
		t.Fatalf("want ErrStopped with 4 confirmed under production ratio, got err=%v res=%+v", err, res)
	}
}

func TestRefusedAlreadyGoneRemovesFromInventory(t *testing.T) {
	phone := manyVideos(4)
	inv := scanned(t, phone)
	cands := Select(inv, DefaultFilters())
	// Delete m001 directly on the phone so Apply enters byNotices on m000, then hits ErrDeleteRefused on m001.
	if err := phone.DeleteMessage(context.Background(), cands[1].Msg); err != nil {
		t.Fatal(err)
	}
	res, err := Apply(context.Background(), cands, applyOpts(t, phone, inv))
	if err != nil || res.AlreadyGone != 1 || res.Failed != 0 || res.Deleted != 3 {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
	if ev := journalEvents(t, res.Journal); ev["already_gone"] != 1 || ev["delete_failed"] != 0 {
		t.Fatalf("journal: %v", ev)
	}
	if left := Select(inv, DefaultFilters()); len(left) != 0 {
		t.Fatalf("expected 0 left in inventory, got %v", ids(left))
	}
}

type transientStillThere struct {
	*gm.Fake
	err error
}

func (s *transientStillThere) StillThere(ctx context.Context, msg gm.Message) (bool, error) {
	return false, s.err
}

func TestRefusedStillThereKeepsInInventory(t *testing.T) {
	t.Run("present_on_phone", func(t *testing.T) {
		phone := manyVideos(3)
		phone.FailAfter = 1
		inv := scanned(t, phone)
		res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, phone, inv))
		if err != nil || res.Deleted != 1 || res.Failed != 2 || res.AlreadyGone != 0 {
			t.Fatalf("got err=%v res=%+v", err, res)
		}
		if left := ids(Select(inv, DefaultFilters())); len(left) != 2 {
			t.Fatalf("refused messages should remain in inventory, got %v", left)
		}
	})

	t.Run("stillthere_error_keeps_in_inventory", func(t *testing.T) {
		phone := manyVideos(2)
		phone.RefuseDeletes = true
		inv := scanned(t, phone)
		opts := applyOpts(t, phone, inv)
		opts.Source = &transientStillThere{Fake: phone, err: gm.ErrNoResponse}
		res, err := Apply(context.Background(), Select(inv, DefaultFilters()), opts)
		if err != nil || res.Failed != 2 || res.AlreadyGone != 0 {
			t.Fatalf("got err=%v res=%+v", err, res)
		}
		if left := Select(inv, DefaultFilters()); len(left) != 2 {
			t.Fatalf("unverified refused messages should stay in inventory, got %v", ids(left))
		}
	})
}

func TestCheckBackupAndPrintPlanMissingKeys(t *testing.T) {
	c1 := Candidate{Msg: gm.Message{ID: "ok", Time: day("2024-01-01"), OnPhone: true,
		Media: []gm.Media{{ID: "m1", Key: []byte{1}, MimeType: "image/jpeg", Size: 1000}}}, Conv: &scan.Conv{Conversation: gm.Conversation{ID: "c", Name: "C"}}}
	c2 := Candidate{Msg: gm.Message{ID: "nokey", Time: day("2024-01-02"), OnPhone: true,
		Media: []gm.Media{{ID: "m2", MimeType: "video/mp4", Size: 2000}}}, Conv: &scan.Conv{Conversation: gm.Conversation{ID: "c", Name: "C"}}}
	bp := CheckBackup([]Candidate{c1, c2})
	if bp.Downloadable != 1 || bp.MissingKey != 1 || bp.KnownBytes != 3000 {
		t.Fatalf("CheckBackup = %+v", bp)
	}
	var buf bytes.Buffer
	PrintPlan(&buf, []Candidate{c1, c2}, DefaultFilters(), false, "/tmp/backups")
	out := buf.String()
	if !strings.Contains(out, "missing a download key") || !strings.Contains(out, "1 message is downloadable") {
		t.Fatalf("PrintPlan missing warning:\n%s", out)
	}
}

func TestSaveToCircuitBreaker(t *testing.T) {
	var msgs []gm.Message
	for i := 0; i < 8; i++ {
		msgs = append(msgs, gm.Message{
			ID:             fmt.Sprintf("m%d", i),
			ConversationID: "c",
			Time:           day("2022-01-01").Add(time.Duration(i) * time.Hour),
			OnPhone:        true,
			Media:          []gm.Media{{ID: fmt.Sprintf("med%d", i), MimeType: "image/jpeg", Size: 100}}, // no key -> fails
		})
	}
	phone := gm.NewFake([]gm.Conversation{{ID: "c", Name: "C"}}, msgs)
	inv := scanned(t, phone)
	opts := applyOpts(t, phone, inv)
	opts.SaveTo = filepath.Join(t.TempDir(), "backups")
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), opts)
	if !errors.Is(err, ErrStopped) || res.Failed != maxFailedInARow || res.Deleted != 0 {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
}

func TestSaveToDiskSpaceGuard(t *testing.T) {
	t.Run("upfront_insufficient", func(t *testing.T) {
		phone := testPhone()
		inv := scanned(t, phone)
		opts := applyOpts(t, phone, inv)
		opts.SaveTo = filepath.Join(t.TempDir(), "backups")

		oldDisk := diskFree
		diskFree = func(string) (uint64, error) { return minFreeAfterBackup, nil } // exact spare, 0 left for candidate bytes
		t.Cleanup(func() { diskFree = oldDisk })

		res, err := Apply(context.Background(), Select(inv, DefaultFilters()), opts)
		if !errors.Is(err, ErrStopped) || res.Deleted != 0 {
			t.Fatalf("got err=%v res=%+v", err, res)
		}
	})

	t.Run("mid_run_drop_stops", func(t *testing.T) {
		phone := manyVideos(3)
		inv := scanned(t, phone)
		opts := applyOpts(t, phone, inv)
		opts.SaveTo = filepath.Join(t.TempDir(), "backups")

		calls := 0
		oldDisk := diskFree
		diskFree = func(string) (uint64, error) {
			calls++
			if calls <= 2 {
				return minFreeAfterBackup + 500*MB, nil
			}
			return minFreeAfterBackup - 1, nil
		}
		t.Cleanup(func() { diskFree = oldDisk })

		res, err := Apply(context.Background(), Select(inv, DefaultFilters()), opts)
		if !errors.Is(err, ErrStopped) || res.Deleted != 1 {
			t.Fatalf("got err=%v res=%+v (calls=%d)", err, res, calls)
		}
	})
}

func TestSaveToIndexCSVAndAtomicPartial(t *testing.T) {
	payload := []byte("fake-jpeg-payload-bytes")
	sumBytes := sha256.Sum256(payload)
	wantSum := hex.EncodeToString(sumBytes[:])

	convs := []gm.Conversation{{ID: "c", Name: "Alice"}}
	msgs := []gm.Message{{
		ID: "img1", ConversationID: "c", Time: day("2024-02-03"), OnPhone: true,
		Media: []gm.Media{{ID: "med1", MimeType: "image/jpeg", Size: int64(len(payload)), Key: []byte{1}}},
	}}
	phone := gm.NewFake(convs, msgs)
	phone.MediaData = map[string][]byte{"med1": payload}

	inv := scanned(t, phone)
	opts := applyOpts(t, phone, inv)
	opts.SaveTo = filepath.Join(t.TempDir(), "backups")
	cands := Select(inv, DefaultFilters())
	res, err := Apply(context.Background(), cands, opts)
	if err != nil || res.Saved != 1 || res.Deleted != 1 {
		t.Fatalf("first Apply = (%+v, %v)", res, err)
	}

	partials, _ := filepath.Glob(filepath.Join(opts.SaveTo, "Alice", "*.partial"))
	if len(partials) != 0 {
		t.Fatalf("leftover .partial files: %v", partials)
	}

	idxPath := filepath.Join(opts.SaveTo, "index.csv")
	fh, err := os.Open(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(fh).ReadAll()
	fh.Close()
	if err != nil || len(rows) != 2 {
		t.Fatalf("index.csv rows = %v (%v)", rows, err)
	}
	if gotHeader := strings.Join(rows[0], ","); gotHeader != "filename,conv_id,msg_id,timestamp,mime,bytes,sha256" {
		t.Fatalf("header = %q", gotHeader)
	}
	if rows[1][1] != "c" || rows[1][2] != "img1" || rows[1][5] != fmt.Sprint(len(payload)) || rows[1][6] != wantSum {
		t.Fatalf("row = %v (want sha256 %s)", rows[1], wantSum)
	}

	// Re-running with cached file present must not duplicate index.csv rows.
	phone2 := gm.NewFake(convs, msgs)
	phone2.MediaData = map[string][]byte{"med1": payload}
	inv2 := scanned(t, phone2)
	opts2 := applyOpts(t, phone2, inv2)
	opts2.SaveTo = opts.SaveTo
	if _, err := Apply(context.Background(), Select(inv2, DefaultFilters()), opts2); err != nil {
		t.Fatalf("second Apply = %v", err)
	}
	fh2, _ := os.Open(idxPath)
	rows2, _ := csv.NewReader(fh2).ReadAll()
	fh2.Close()
	if len(rows2) != 2 {
		t.Fatalf("expected 2 rows (no duplicate), got %d: %v", len(rows2), rows2)
	}
}

func TestSaveToRejectsZeroByteCachedAndDownloadedFiles(t *testing.T) {
	convs := []gm.Conversation{{ID: "c", Name: "Alice"}}
	mZeroCached := gm.Message{
		ID: "m1", ConversationID: "c", Time: day("2024-02-04"), OnPhone: true,
		Media: []gm.Media{{ID: "med1", MimeType: "video/mp4", Size: 0, Key: []byte{1}}},
	}
	phone := gm.NewFake(convs, []gm.Message{mZeroCached})
	phone.MediaData = map[string][]byte{"med1": []byte("real-video-bytes")}
	inv := scanned(t, phone)
	opts := applyOpts(t, phone, inv)
	opts.SaveTo = filepath.Join(t.TempDir(), "backups")

	// Pre-create a 0-byte file at the target path: must be rejected and re-downloaded.
	target := filepath.Join(opts.SaveTo, "Alice", "2024-02-04_12-00-00_received_m1.mp4")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), opts)
	if err != nil || res.Saved != 1 || res.Deleted != 1 {
		t.Fatalf("Apply with 0-byte cache = (%+v, %v)", res, err)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "real-video-bytes" {
		t.Fatalf("expected re-downloaded bytes, got %q (%v)", data, err)
	}

	// Downloading 0 bytes for an unsized attachment must fail and clean up .partial.
	mZeroDL := gm.Message{
		ID: "m2", ConversationID: "c", Time: day("2024-02-05"), OnPhone: true,
		Media: []gm.Media{{ID: "med2", MimeType: "video/mp4", Size: 0, Key: []byte{1}}},
	}
	phone2 := gm.NewFake(convs, []gm.Message{mZeroDL})
	phone2.MediaData = map[string][]byte{"med2": {}}
	inv2 := scanned(t, phone2)
	opts2 := applyOpts(t, phone2, inv2)
	opts2.SaveTo = filepath.Join(t.TempDir(), "backups2")
	res2, err := Apply(context.Background(), Select(inv2, DefaultFilters()), opts2)
	if err != nil || res2.Failed != 1 || res2.Deleted != 0 {
		t.Fatalf("0-byte download = (%+v, %v)", res2, err)
	}
	target2 := filepath.Join(opts2.SaveTo, "Alice", "2024-02-05_12-00-00_received_m2.mp4")
	if _, statErr := os.Stat(target2); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("0-byte file should not exist at %s", target2)
	}
	if _, statErr := os.Stat(target2 + ".partial"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf(".partial file should be removed at %s", target2+".partial")
	}
}

func TestJournalOmitsZeroSize(t *testing.T) {
	convs := []gm.Conversation{{ID: "c", Name: "Alice"}}
	msgs := []gm.Message{
		{ID: "unsized", ConversationID: "c", Time: day("2024-01-01"), OnPhone: true,
			Media: []gm.Media{{ID: "u", MimeType: "image/jpeg", Size: 0, Key: []byte{1}}}},
		{ID: "sized", ConversationID: "c", Time: day("2024-01-02"), OnPhone: true,
			Media: []gm.Media{{ID: "s", MimeType: "image/jpeg", Size: 1234, Key: []byte{1}}}},
	}
	phone := gm.NewFake(convs, msgs)
	inv := scanned(t, phone)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, phone, inv))
	if err != nil || res.Deleted != 2 {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
	fh, err := os.Open(res.Journal)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	sc := bufio.NewScanner(fh)
	seen := map[string]bool{}
	for sc.Scan() {
		var rec map[string]any
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		if rec["event"] != "deleted" {
			continue
		}
		id := rec["message"].(string)
		seen[id] = true
		_, hasSize := rec["size"]
		if id == "unsized" && hasSize {
			t.Fatalf("unsized journal entry unexpectedly recorded size: %v", rec)
		}
		if id == "sized" && !hasSize {
			t.Fatalf("sized journal entry missing size: %v", rec)
		}
	}
	if !seen["unsized"] || !seen["sized"] {
		t.Fatalf("missing deleted records: %v", seen)
	}
}

func TestSelectRichFiltersAndDescribeRules(t *testing.T) {
	convs := []gm.Conversation{
		{ID: "pin", Name: "Pinned Solo", Pinned: true, IsGroup: false},
		{ID: "grp", Name: "Group Chat", Pinned: false, IsGroup: true},
		{ID: "dm", Name: "Direct Chat", Pinned: false, IsGroup: false},
	}
	msgs := []gm.Message{
		{ID: "pin-rcs-sent", ConversationID: "pin", Time: day("2023-01-01"), OnPhone: true, Outgoing: true, Kind: "rcs",
			Media: media("image/jpeg", 100)},
		{ID: "grp-mms-recv", ConversationID: "grp", Time: day("2023-01-02"), OnPhone: true, Outgoing: false, Kind: "mms",
			Media: media("image/jpeg", 100)},
		{ID: "grp-rcs-sent", ConversationID: "grp", Time: day("2023-01-03"), OnPhone: true, Outgoing: true, Kind: "rcs",
			Media: media("video/mp4", 100)},
		{ID: "dm-rcs-recv", ConversationID: "dm", Time: day("2023-01-04"), OnPhone: true, Outgoing: false, Kind: "rcs",
			Media: media("video/mp4", 100)},
		{ID: "dm-mms-sent", ConversationID: "dm", Time: day("2023-01-05"), OnPhone: true, Outgoing: true, Kind: "mms",
			Media: media("image/jpeg", 100)},
	}
	inv := scanned(t, gm.NewFake(convs, msgs))

	f := DefaultFilters()
	f.SkipPinned = true
	eq(t, ids(Select(inv, f)), "grp-mms-recv", "grp-rcs-sent", "dm-rcs-recv", "dm-mms-sent")

	f = DefaultFilters()
	f.GroupMode = "skip"
	eq(t, ids(Select(inv, f)), "pin-rcs-sent", "dm-rcs-recv", "dm-mms-sent")

	f = DefaultFilters()
	f.GroupMode = "only"
	eq(t, ids(Select(inv, f)), "grp-mms-recv", "grp-rcs-sent")

	f = DefaultFilters()
	f.Direction = "sent"
	eq(t, ids(Select(inv, f)), "pin-rcs-sent", "grp-rcs-sent", "dm-mms-sent")

	f = DefaultFilters()
	f.Direction = "received"
	eq(t, ids(Select(inv, f)), "grp-mms-recv", "dm-rcs-recv")

	f = DefaultFilters()
	f.Protocol = "rcs"
	eq(t, ids(Select(inv, f)), "pin-rcs-sent", "grp-rcs-sent", "dm-rcs-recv")

	f = DefaultFilters()
	f.Protocol = "mms"
	eq(t, ids(Select(inv, f)), "grp-mms-recv", "dm-mms-sent")

	// Combined filters + Limit
	f = DefaultFilters()
	f.SkipPinned = true
	f.GroupMode = "all"
	f.Direction = "sent"
	f.Protocol = "rcs"
	f.Limit = 1
	eq(t, ids(Select(inv, f)), "grp-rcs-sent")

	f = DefaultFilters()
	f.SkipPinned = true
	f.GroupMode = "only"
	f.Direction = "received"
	f.Protocol = "mms"
	desc := DescribeRules(f)
	for _, want := range []string{"skipping pinned conversations", "group chats only", "received only", "MMS only"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("DescribeRules = %q; missing %q", desc, want)
		}
	}
}

func TestFiltersValidate(t *testing.T) {
	f := DefaultFilters()
	if err := f.Validate(); err != nil {
		t.Fatalf("default valid: %v", err)
	}
	for _, gmMode := range []string{"", "all", "skip", "only"} {
		f2 := f
		f2.GroupMode = gmMode
		if err := f2.Validate(); err != nil {
			t.Errorf("GroupMode %q should be valid: %v", gmMode, err)
		}
	}
	fBad := f
	fBad.GroupMode = "groups"
	if err := fBad.Validate(); err == nil {
		t.Error("expected error for invalid GroupMode")
	}
	fBad = f
	fBad.Direction = "inbound"
	if err := fBad.Validate(); err == nil {
		t.Error("expected error for invalid Direction")
	}
	fBad = f
	fBad.Protocol = "sms"
	if err := fBad.Validate(); err == nil {
		t.Error("expected error for invalid Protocol")
	}
	fBad = f
	fBad.Types = map[string]bool{"gif": true}
	if err := fBad.Validate(); err == nil {
		t.Error("expected error for unknown Types key")
	}
}

func TestSaveToDiskSpaceGuardLargeNeedNoNegativeWrap(t *testing.T) {
	convs := []gm.Conversation{{ID: "c", Name: "Alice"}}
	msgs := []gm.Message{
		{ID: "m1", ConversationID: "c", Time: day("2024-01-01"), OnPhone: true,
			Media: []gm.Media{{ID: "med1", MimeType: "video/mp4", Size: math.MaxInt64, Key: []byte{1}}}},
		{ID: "m2", ConversationID: "c", Time: day("2024-01-02"), OnPhone: true,
			Media: []gm.Media{{ID: "med2", MimeType: "video/mp4", Size: math.MaxInt64, Key: []byte{1}}}},
	}
	phone := gm.NewFake(convs, msgs)
	inv := scanned(t, phone)
	opts := applyOpts(t, phone, inv)
	opts.SaveTo = filepath.Join(t.TempDir(), "backups")

	oldDisk := diskFree
	diskFree = func(string) (uint64, error) { return 100_000_000_000, nil }
	t.Cleanup(func() { diskFree = oldDisk })

	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), opts)
	if !errors.Is(err, ErrStopped) || res.Deleted != 0 {
		t.Fatalf("got err=%v res=%+v", err, res)
	}
	msg := err.Error()
	if strings.Contains(msg, "need -") {
		t.Fatalf("disk space error wrapped negative: %s", msg)
	}
	if !strings.Contains(msg, "need ") {
		t.Fatalf("unexpected error message: %s", msg)
	}
}

func TestSaveToCorruptedCacheRedownloadUpdatesIndexCSV(t *testing.T) {
	oldPayload := []byte("stale-partial-bytes")
	newPayload := []byte("fresh-complete-jpeg-payload")
	newSumBytes := sha256.Sum256(newPayload)
	wantSum := hex.EncodeToString(newSumBytes[:])

	convs := []gm.Conversation{{ID: "c", Name: "Alice"}}
	msgs := []gm.Message{{
		ID: "img1", ConversationID: "c", Time: day("2024-02-03"), OnPhone: true,
		Media: []gm.Media{{ID: "med1", MimeType: "image/jpeg", Size: int64(len(newPayload)), Key: []byte{1}}},
	}}

	backupDir := filepath.Join(t.TempDir(), "backups")
	// Pre-seed index.csv with a stale row and a truncated cached file on disk.
	store, err := newBackupStore(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(backupDir, "Alice"), 0o700); err != nil {
		t.Fatal(err)
	}
	rel := "Alice/2024-02-03_12-00-00_received_img1.jpg"
	oldSumBytes := sha256.Sum256(oldPayload)
	if err := store.record(rel, "c", "img1", day("2024-02-03"), "image/jpeg", int64(len(oldPayload)), hex.EncodeToString(oldSumBytes[:]), false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backupDir, filepath.FromSlash(rel)), oldPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	phone := gm.NewFake(convs, msgs)
	phone.MediaData = map[string][]byte{"med1": newPayload}
	inv := scanned(t, phone)
	opts := applyOpts(t, phone, inv)
	opts.SaveTo = backupDir

	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), opts)
	if err != nil || res.Saved != 1 || res.Deleted != 1 {
		t.Fatalf("Apply = (%+v, %v)", res, err)
	}

	fh, err := os.Open(filepath.Join(backupDir, "index.csv"))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(fh).ReadAll()
	fh.Close()
	if err != nil || len(rows) != 2 {
		t.Fatalf("index.csv rows = %v (%v); want 2 rows", rows, err)
	}
	if rows[1][0] != rel || rows[1][5] != fmt.Sprint(len(newPayload)) || rows[1][6] != wantSum {
		t.Fatalf("index.csv row = %v; want bytes=%d sha256=%s", rows[1], len(newPayload), wantSum)
	}
}

func TestFiltersEnumNormalization(t *testing.T) {
	convs := []gm.Conversation{
		{ID: "grp", Name: "Group Chat", IsGroup: true},
		{ID: "dm", Name: "Direct Chat", IsGroup: false},
	}
	msgs := []gm.Message{
		{ID: "grp-rcs-sent", ConversationID: "grp", Time: day("2023-01-01"), OnPhone: true, Outgoing: true, Kind: "rcs",
			Media: media("video/mp4", 100)},
		{ID: "dm-mms-recv", ConversationID: "dm", Time: day("2023-01-02"), OnPhone: true, Outgoing: false, Kind: "mms",
			Media: media("image/jpeg", 100)},
	}
	inv := scanned(t, gm.NewFake(convs, msgs))

	f := DefaultFilters()
	f.GroupMode = " Only "
	f.Direction = "SENT"
	f.Protocol = "RCS"
	if err := f.Validate(); err != nil {
		t.Fatalf("Validate mixed-case enums failed: %v", err)
	}
	eq(t, ids(Select(inv, f)), "grp-rcs-sent")
	desc := DescribeRules(f)
	for _, want := range []string{"group chats only", "sent only", "RCS only"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("DescribeRules = %q; missing %q", desc, want)
		}
	}
}

func TestDemoPhoneOlderThan30DaysSaveToBackup(t *testing.T) {
	phone, err := gm.DemoPhone("")
	if err != nil {
		t.Fatal(err)
	}
	inv := scanned(t, phone)

	fl := Filters{
		Types:  map[string]bool{"image": true},
		Before: time.Date(2026, 10, 1, 0, 0, 0, 0, time.Local),
		Limit:  3,
	}
	cands := Select(inv, fl)
	if len(cands) != 3 {
		t.Fatalf("selected %d candidates, want 3", len(cands))
	}
	wantSizeByMsg := make(map[string]int64, len(cands))
	for _, c := range cands {
		if len(c.Msg.Media) == 0 {
			t.Fatalf("candidate %s has no media", c.Msg.ID)
		}
		m := c.Msg.Media[0]
		if m.Size != 0 {
			t.Fatalf("expected >30d demo item %s to have Size == 0, got %d", c.Msg.ID, m.Size)
		}
		if len(m.Key) == 0 {
			t.Fatalf("expected demo item %s to have Media.Key", c.Msg.ID)
		}
		realSize := phone.FileSizes[m.ID]
		if realSize <= 0 {
			t.Fatalf("expected FileSizes[%s] > 0, got %d", m.ID, realSize)
		}
		wantSizeByMsg[c.Msg.ID] = realSize
	}

	opts := applyOpts(t, phone, inv)
	opts.SaveTo = filepath.Join(t.TempDir(), "demo-backups")
	res, err := Apply(context.Background(), cands, opts)
	if err != nil || res.Saved != 3 || res.Deleted != 3 || res.Failed != 0 {
		t.Fatalf("Apply = (%+v, %v); want Saved=3 Deleted=3 Failed=0", res, err)
	}

	fh, err := os.Open(filepath.Join(opts.SaveTo, "index.csv"))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(fh).ReadAll()
	fh.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("index.csv rows = %d (%v), want 4 (header + 3 files)", len(rows), rows)
	}
	if gotHeader := strings.Join(rows[0], ","); gotHeader != "filename,conv_id,msg_id,timestamp,mime,bytes,sha256" {
		t.Fatalf("header = %q", gotHeader)
	}
	for _, row := range rows[1:] {
		rel, msgID, bytesStr, sumHex := row[0], row[2], row[5], row[6]
		wantSize, ok := wantSizeByMsg[msgID]
		if !ok {
			t.Fatalf("unexpected msg_id %q in index.csv", msgID)
		}
		if bytesStr != fmt.Sprint(wantSize) {
			t.Fatalf("row %v bytes = %q, want %d", row, bytesStr, wantSize)
		}
		data, err := os.ReadFile(filepath.Join(opts.SaveTo, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", rel, err)
		}
		if int64(len(data)) != wantSize || len(data) == 0 {
			t.Fatalf("backed-up file %s len = %d, want %d (> 0)", rel, len(data), wantSize)
		}
		sum := sha256.Sum256(data)
		wantSum := hex.EncodeToString(sum[:])
		if sumHex != wantSum {
			t.Fatalf("row %v sha256 = %q, want %q", row, sumHex, wantSum)
		}
	}
}

func TestOnlyIDsAndDescribeRulesAllFalseTypes(t *testing.T) {
	inv := scanned(t, testPhone())
	f := DefaultFilters()
	f.OnlyIDs = map[string]bool{"mom": true}
	eq(t, ids(Select(inv, f)), "vid-old", "photo-small", "photo-big")
	if desc := DescribeRules(f); !strings.Contains(desc, "only 1 conversation") {
		t.Fatalf("DescribeRules(OnlyIDs) = %q", desc)
	}

	emptyTypes := Filters{Types: map[string]bool{"image": false, "video": false}}
	desc := DescribeRules(emptyTypes)
	if strings.HasPrefix(desc, ",") {
		t.Fatalf("DescribeRules with all-false Types has leading comma: %q", desc)
	}
	if !strings.Contains(desc, "no media types, in messages with no text") {
		t.Fatalf("DescribeRules(all-false) = %q", desc)
	}
}

func TestApplyFastTimersRaceFreeWithIgnoreDeletes(t *testing.T) {
	// Temporarily restore production globals to prove FastTimers finishes in <1s without reading/mutating globals.
	oldFirst, oldGrace := firstNotice, stillThereGrace
	firstNotice, stillThereGrace = 30*time.Second, time.Minute
	t.Cleanup(func() { firstNotice, stillThereGrace = oldFirst, oldGrace })

	f := testPhone()
	f.IgnoreDeletes = true
	inv := scanned(t, f)
	opts := applyOpts(t, f, inv)
	opts.FastTimers = true

	start := time.Now()
	_, err := Apply(context.Background(), Select(inv, DefaultFilters()), opts)
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("got err=%v; want ErrStopped", err)
	}
	if took := time.Since(start); took >= time.Second {
		t.Fatalf("FastTimers Apply took %s; want <1s", took)
	}
}

func TestExtForSanitizesUntrustedExtensions(t *testing.T) {
	cases := []struct {
		name string
		m    gm.Media
		want string
	}{
		{name: "valid webp", m: gm.Media{Name: "sticker.webp", MimeType: "image/jpeg"}, want: ".webp"},
		{name: "valid uppercase JPG", m: gm.Media{Name: "IMG_001.JPG", MimeType: "image/png"}, want: ".jpg"},
		{name: "newline injection", m: gm.Media{Name: "evil.a\nb", MimeType: "image/jpeg"}, want: ".jpg"},
		{name: "nul byte injection", m: gm.Media{Name: "evil.\x00pg", MimeType: "image/jpeg"}, want: ".jpg"},
		{name: "colon in ext", m: gm.Media{Name: "evil.a:b", MimeType: "video/mp4"}, want: ".mp4"},
		{name: "slash in ext", m: gm.Media{Name: "evil.a/b", MimeType: "image/jpeg"}, want: ".jpg"},
		{name: "backslash in ext", m: gm.Media{Name: `evil.a\b`, MimeType: "image/jpeg"}, want: ".jpg"},
		{name: "too long ext", m: gm.Media{Name: "file.abcdef", MimeType: "image/jpeg"}, want: ".jpg"},
		{name: "trailing dot", m: gm.Media{Name: "file.", MimeType: "image/jpeg"}, want: ".jpg"},
		{name: "unknown mime fallback", m: gm.Media{Name: "evil.a\nb", MimeType: "application/x-unknown-msgprune"}, want: ".bin"},
	}
	for _, tc := range cases {
		if got := extFor(tc.m); got != tc.want {
			t.Errorf("%s: extFor(%+v) = %q, want %q", tc.name, tc.m, got, tc.want)
		}
	}

	// Verify full Apply with --save-to writes clean .jpg files and single-line index.csv rows.
	convs := []gm.Conversation{{ID: "c", Name: "Alice"}}
	msgs := []gm.Message{
		{ID: "m1", ConversationID: "c", Time: day("2024-01-01"), OnPhone: true,
			Media: []gm.Media{{ID: "med1", Name: "evil.a\nb", MimeType: "image/jpeg", Size: 5, Key: []byte{1}}}},
		{ID: "m2", ConversationID: "c", Time: day("2024-01-02"), OnPhone: true,
			Media: []gm.Media{{ID: "med2", Name: "evil.\x00pg", MimeType: "image/jpeg", Size: 5, Key: []byte{1}}}},
	}
	phone := gm.NewFake(convs, msgs)
	phone.MediaData = map[string][]byte{"med1": []byte("hello"), "med2": []byte("world")}
	inv := scanned(t, phone)
	opts := applyOpts(t, phone, inv)
	opts.SaveTo = filepath.Join(t.TempDir(), "backups")
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), opts)
	if err != nil || res.Saved != 2 || res.Deleted != 2 || res.Failed != 0 {
		t.Fatalf("Apply = (%+v, %v); want Saved=2 Deleted=2 Failed=0", res, err)
	}
	rawCSV, err := os.ReadFile(filepath.Join(opts.SaveTo, "index.csv"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawCSV)), "\n")
	if len(lines) != 3 {
		t.Fatalf("index.csv lines = %d, want 3:\n%s", len(lines), rawCSV)
	}
	for _, l := range lines[1:] {
		if !strings.Contains(l, ".jpg,") {
			t.Fatalf("expected sanitized .jpg filename in index.csv row: %q", l)
		}
	}
}

func TestSaveCopiesPartialMultiAttachmentCountsSaved(t *testing.T) {
	convs := []gm.Conversation{{ID: "c", Name: "Alice"}}
	msgs := []gm.Message{{
		ID: "multi", ConversationID: "c", Time: day("2024-03-01"), OnPhone: true,
		Media: []gm.Media{
			{ID: "ok1", MimeType: "image/jpeg", Size: 4, Key: []byte{1}},
			{ID: "bad2", MimeType: "image/jpeg", Size: 4, Key: nil}, // missing key fails on 2nd attachment
		},
	}}
	phone := gm.NewFake(convs, msgs)
	phone.MediaData = map[string][]byte{"ok1": []byte("jpeg")}
	inv := scanned(t, phone)
	opts := applyOpts(t, phone, inv)
	opts.SaveTo = filepath.Join(t.TempDir(), "backups")

	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Saved != 1 || res.Failed != 1 || res.Deleted != 0 {
		t.Fatalf("Apply = %+v; want Saved=1 Failed=1 Deleted=0", res)
	}
	// File 1 must be on disk and in index.csv, and message must remain on phone.
	fh, err := os.Open(filepath.Join(opts.SaveTo, "index.csv"))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(fh).ReadAll()
	fh.Close()
	if err != nil || len(rows) != 2 {
		t.Fatalf("index.csv rows = %v (%v); want 2 rows", rows, err)
	}
	if still, _ := phone.StillThere(context.Background(), msgs[0]); !still {
		t.Fatal("message with partial backup failure must not be deleted")
	}
}

type slowSecondDownload struct {
	*gm.Fake
	delay time.Duration
	calls int
}

func (s *slowSecondDownload) DownloadMessageMedia(ctx context.Context, msg gm.Message, mediaIndex int, m gm.Media) (io.ReadCloser, error) {
	s.calls++
	if s.calls == 2 {
		time.Sleep(s.delay)
	}
	return s.Fake.DownloadMessageMedia(ctx, msg, mediaIndex, m)
}

func TestSlowBackupDoesNotTriggerSilenceStop(t *testing.T) {
	// Pacer unit check: a gap longer than silenceStop while outstanding is empty must not trigger silent().
	cfg := defaultPacing(true)
	cfg.silenceStop = 40 * time.Millisecond
	p := newPacer(make(chan string, 4), cfg)
	p.sent("m1", pending{sent: time.Now()})
	if !p.got("m1") {
		t.Fatal("expected m1 confirmed")
	}
	if !p.waitingSince.IsZero() {
		t.Fatal("waitingSince must clear when outstanding becomes empty")
	}
	time.Sleep(cfg.silenceStop + 20*time.Millisecond)
	p.sent("m2", pending{sent: time.Now()})
	if p.silent() {
		t.Fatal("silent() fired immediately after an idle gap while outstanding was empty")
	}
	time.Sleep(cfg.silenceStop + 20*time.Millisecond)
	if !p.silent() {
		t.Fatal("silent() must fire once an unconfirmed deletion waits >= silenceStop")
	}
	p.forget("m2")
	if !p.waitingSince.IsZero() || p.silent() {
		t.Fatal("forget() must clear waitingSince when outstanding becomes empty")
	}

	// End-to-end Apply check: deletion 1 confirms (outstanding empty), backup 2 takes longer than
	// silenceStop (and notice for deletion 2 lags past noticeWait so deletion 3 checks p.silent()).
	oldSilence, oldNoticeWait := silenceStop, noticeWait
	silenceStop = 60 * time.Millisecond
	noticeWait = 10 * time.Millisecond
	t.Cleanup(func() { silenceStop, noticeWait = oldSilence, oldNoticeWait })

	convs := []gm.Conversation{{ID: "c", Name: "Alice"}}
	msgs := []gm.Message{
		{ID: "m1", ConversationID: "c", Time: day("2024-01-01"), OnPhone: true,
			Media: []gm.Media{{ID: "med1", MimeType: "video/mp4", Size: 10, Key: []byte{1}}}},
		{ID: "m2", ConversationID: "c", Time: day("2024-01-02"), OnPhone: true,
			Media: []gm.Media{{ID: "med2", MimeType: "video/mp4", Size: 10, Key: []byte{1}}}},
		{ID: "m3", ConversationID: "c", Time: day("2024-01-03"), OnPhone: true,
			Media: []gm.Media{{ID: "med3", MimeType: "video/mp4", Size: 10, Key: []byte{1}}}},
	}
	phone := gm.NewFake(convs, msgs)
	phone.NoticeEvery = 25 * time.Millisecond
	inv := scanned(t, phone)
	opts := applyOpts(t, phone, inv)
	opts.Source = &slowSecondDownload{Fake: phone, delay: silenceStop + 40*time.Millisecond}
	opts.SaveTo = filepath.Join(t.TempDir(), "backups")

	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), opts)
	if err != nil || res.Deleted != 3 || res.Confirmed != 3 || res.Saved != 3 {
		t.Fatalf("slow backup falsely aborted prune: err=%v res=%+v", err, res)
	}
}

func TestCheckBackupAndApplyOnDemandPhoneUpload(t *testing.T) {
	cDirect := Candidate{
		Msg: gm.Message{ID: "direct", Time: day("2024-01-01"), OnPhone: true,
			Media: []gm.Media{{ID: "m1", Key: []byte{1}, MimeType: "image/jpeg", Size: 100}}},
		Conv: &scan.Conv{Conversation: gm.Conversation{ID: "c", Name: "C"}},
	}
	cOnDemand := Candidate{
		Msg: gm.Message{ID: "ondemand", Time: day("2024-01-02"), OnPhone: true,
			Media: []gm.Media{{PartID: "part-ondemand-0", MimeType: "video/mp4", Size: 200}}},
		Conv: &scan.Conv{Conversation: gm.Conversation{ID: "c", Name: "C"}},
	}
	cMixedOnDemand := Candidate{
		Msg: gm.Message{ID: "mixed", Time: day("2024-01-03"), OnPhone: true,
			Media: []gm.Media{
				{ID: "m3a", Key: []byte{1}, MimeType: "image/jpeg", Size: 50},
				{PartID: "part-mixed-1", MimeType: "image/jpeg", Size: 50},
			}},
		Conv: &scan.Conv{Conversation: gm.Conversation{ID: "c", Name: "C"}},
	}
	cMissing := Candidate{
		Msg: gm.Message{ID: "missing", Time: day("2024-01-04"), OnPhone: true,
			Media: []gm.Media{{ID: "m4", MimeType: "image/jpeg", Size: 300}}},
		Conv: &scan.Conv{Conversation: gm.Conversation{ID: "c", Name: "C"}},
	}

	bp := CheckBackup([]Candidate{cDirect, cOnDemand, cMixedOnDemand, cMissing})
	if bp.Downloadable != 3 || bp.PhoneUpload != 2 || bp.MissingKey != 1 || bp.KnownBytes != 700 {
		t.Fatalf("CheckBackup = %+v; want Downloadable=3 PhoneUpload=2 MissingKey=1 KnownBytes=700", bp)
	}
	var buf bytes.Buffer
	PrintPlan(&buf, []Candidate{cDirect, cOnDemand, cMissing}, DefaultFilters(), false, "/tmp/backups")
	if out := buf.String(); !strings.Contains(out, "requested from your phone on demand") {
		t.Fatalf("PrintPlan missing on-demand note:\n%s", out)
	}

	// End-to-end Apply with BuildFakePhone + OnDemandMsgIDs.
	phone, err := gm.BuildFakePhone("", gm.FakeConfig{
		Convs: []gm.Conversation{{ID: "c1", Name: "Alice"}},
		Msgs: []gm.Message{{
			ID: "m-od", ConversationID: "c1", Time: day("2024-02-01"), OnPhone: true,
			Media: []gm.Media{{ID: "med-od", Key: []byte{1}, MimeType: "video/mp4", Size: 128}},
		}},
		OnDemandMsgIDs: []string{"m-od"},
	})
	if err != nil {
		t.Fatal(err)
	}
	inv := scanned(t, phone)
	cands := Select(inv, DefaultFilters())
	if bp2 := CheckBackup(cands); bp2.Downloadable != 1 || bp2.PhoneUpload != 1 || bp2.MissingKey != 0 {
		t.Fatalf("scanned on-demand CheckBackup = %+v", bp2)
	}
	opts := applyOpts(t, phone, inv)
	opts.SaveTo = filepath.Join(t.TempDir(), "od-backups")
	res, err := Apply(context.Background(), cands, opts)
	if err != nil || res.Saved != 1 || res.Deleted != 1 || phone.OnDemandFetches != 1 {
		t.Fatalf("on-demand Apply = (%+v, %v) fetches=%d", res, err, phone.OnDemandFetches)
	}
}

func TestResultDeletedKindsPartialRun(t *testing.T) {
	f := testPhone()
	f.FailAfter = 2 // vid-old (video) and photo-small (photo) succeed; remaining 3 are refused
	inv := scanned(t, f)
	cands := Select(inv, DefaultFilters()) // 3 videos, 2 photos
	res, err := Apply(context.Background(), cands, applyOpts(t, f, inv))
	if err != nil || res.Deleted != 2 || res.Failed != 3 {
		t.Fatalf("Apply = (%+v, %v)", res, err)
	}
	if res.DeletedKinds != "1 video, 1 photo" {
		t.Fatalf("DeletedKinds = %q; want %q", res.DeletedKinds, "1 video, 1 photo")
	}
}

// When Android's screen locks, Google Messages keeps accepting DeleteMessage and answering
// FetchMessages (StillThere) while suppressing MESSAGE_DELETED push notices. Apply must
// verify those unconfirmed deletions via StillThere and finish all 30 without stalling.
func TestLockedScreenStoppedNoticesContinuesViaReadBack(t *testing.T) {
	phone := manyVideos(30)
	phone.NoticesUntil = 4
	inv := scanned(t, phone)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, phone, inv))
	if err != nil {
		t.Fatalf("Apply failed instead of reconciling via StillThere: err=%v res=%+v", err, res)
	}
	if res.Deleted != 30 || res.Confirmed != 30 || res.Unconfirmed != 0 || res.Failed != 0 {
		t.Fatalf("got res=%+v; want 30 deleted, 30 confirmed, 0 unconfirmed, 0 failed", res)
	}
	if left := Select(inv, DefaultFilters()); len(left) != 0 {
		t.Fatalf("%d candidates left in inventory", len(left))
	}
	if ev := journalEvents(t, res.Journal); ev["confirmed_readback"] == 0 {
		t.Fatalf("expected confirmed_readback events in journal, got %v", ev)
	}
}

// dropOnceSource drops DeleteMessage (returning nil without deleting or emitting a notice)
// on the first attempt for messages in dropIDs, then deletes normally on retry (simulating
// a phone that dropped requests while sleeping and succeeds once unlocked).
type dropOnceSource struct {
	*gm.Fake
	dropIDs map[string]bool
	dropped map[string]bool
}

func (d *dropOnceSource) DeleteMessage(ctx context.Context, msg gm.Message) error {
	if d.dropIDs[msg.ID] && !d.dropped[msg.ID] {
		d.dropped[msg.ID] = true
		return nil
	}
	return d.Fake.DeleteMessage(ctx, msg)
}

func TestLockedScreenDroppedDeletesRetriesAndRecovers(t *testing.T) {
	phone := manyVideos(12)
	dropIDs := map[string]bool{}
	for i := 4; i < 10; i++ {
		dropIDs[fmt.Sprintf("m%03d", i)] = true
	}
	inv := scanned(t, phone)
	opts := applyOpts(t, phone, inv)
	opts.Source = &dropOnceSource{Fake: phone, dropIDs: dropIDs, dropped: map[string]bool{}}
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), opts)
	if err != nil {
		t.Fatalf("Apply should retry dropped deletes and recover; err=%v res=%+v", err, res)
	}
	if res.Deleted != 12 || res.Confirmed != 12 || res.Unconfirmed != 0 {
		t.Fatalf("got res=%+v; want 12 deleted, 12 confirmed, 0 unconfirmed", res)
	}
	if ev := journalEvents(t, res.Journal); ev["retried_delete"] != 6 {
		t.Fatalf("expected 6 retried_delete events, got %v", ev)
	}
	after := scanned(t, phone)
	if left := Select(after, DefaultFilters()); len(left) != 0 {
		t.Fatalf("%d messages still on phone after recovery: %v", len(left), ids(left))
	}
}

// If a sleeping phone keeps accepting DeleteMessage without removing messages even after retry,
// Apply stops safely and restores every still-present item back into inventory.json so nothing
// disappears from the scan list.
func TestLockedScreenPersistentIgnoredDeletesRestoresInventory(t *testing.T) {
	phone := manyVideos(30)
	phone.NoticesUntil = 4
	phone.IgnoreDeletesAfter = 4
	inv := scanned(t, phone)
	res, err := Apply(context.Background(), Select(inv, DefaultFilters()), applyOpts(t, phone, inv))
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("want ErrStopped when phone ignores deletes, got err=%v res=%+v", err, res)
	}
	if res.Deleted != 4 || res.Confirmed != 4 || res.Unconfirmed != 0 {
		t.Fatalf("want 4 deleted/confirmed after restoring ignored items, got res=%+v", res)
	}
	left := Select(inv, DefaultFilters())
	if len(left) != 26 {
		t.Fatalf("expected all 26 undeleted messages restored to inventory, got %d", len(left))
	}
	if ev := journalEvents(t, res.Journal); ev["restored_unconfirmed"] != maxBehind+1 {
		t.Fatalf("expected %d restored_unconfirmed events, got %v", maxBehind+1, ev)
	}
}
