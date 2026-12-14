package gm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestDemoPhoneShape(t *testing.T) {
	f, err := DemoPhone("")
	if err != nil {
		t.Fatal(err)
	}
	convs, _ := f.Conversations(context.Background())
	var msgs, media int
	var bytes int64
	for _, c := range convs {
		_ = f.Messages(context.Background(), c, "", func(page []Message, _ string) error {
			for _, m := range page {
				msgs++
				if len(m.Media) > 0 && m.OnPhone {
					media++
					bytes += m.MediaSize()
				}
			}
			return nil
		})
	}
	t.Logf("demo phone: %d conversations, %d messages, %d media messages, %.1f GB", len(convs), msgs, media, float64(bytes)/1e9)
	if len(convs) < 40 || msgs < 100000 || media < 20000 || bytes <= 0 {
		t.Fatalf("demo phone too small")
	}
}

func TestFakeBackendLifecycle(t *testing.T) {
	ctx := context.Background()
	log := zerolog.Nop()
	confirm := make(chan struct{})
	b := &FakeBackend{
		Account:         "alice@example.com",
		Emoji:           "🎉",
		ConfirmCh:       confirm,
		RejectedCookies: map[string]bool{"bad": true},
		AccountByCookie: map[string]string{"other": "bob@example.com"},
		RestoringFlag:   true,
	}
	var _ Backend = b
	session := filepath.Join(t.TempDir(), "session.json")

	if b.HasPairing(session) || b.HasActiveSignIn(session) {
		t.Fatal("should start unpaired")
	}
	if _, err := b.Open(ctx, session, log, nil); !errors.Is(err, ErrNotPaired) {
		t.Fatalf("Open unpaired = %v", err)
	}
	if err := b.PairWithGoogle(ctx, session, log, map[string]string{"SID": "bad"}, PairCallbacks{}); !errors.Is(err, ErrSignInRejected) {
		t.Fatalf("rejected cookies = %v", err)
	}

	var gotAccount, gotEmoji string
	confirmed := false
	pairDone := make(chan error, 1)
	emojiShown := make(chan string, 1)
	go func() {
		pairDone <- b.PairWithGoogle(ctx, session, log, map[string]string{"SID": "good1"}, PairCallbacks{
			OnAccount:   func(e string) { gotAccount = e },
			OnEmoji:     func(em string) { gotEmoji = em; emojiShown <- em },
			OnConfirmed: func() { confirmed = true },
		})
	}()
	if em := <-emojiShown; em != "🎉" {
		t.Fatalf("emoji = %q", em)
	}
	close(confirm)
	if err := <-pairDone; err != nil {
		t.Fatalf("PairWithGoogle = %v", err)
	}
	if gotAccount != "alice@example.com" || gotEmoji != "🎉" || !confirmed {
		t.Fatalf("callbacks: account=%q emoji=%q confirmed=%v", gotAccount, gotEmoji, confirmed)
	}
	if !b.HasPairing(session) || !b.HasActiveSignIn(session) {
		t.Fatal("should be paired with active sign-in")
	}

	src, err := b.Open(ctx, session, log, nil)
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	if !src.Restoring() {
		t.Fatal("expected Restoring() == true")
	}
	src.SetPageSize(25)
	if !src.UseSignIn(map[string]string{"SID": "good2", "OSID": "o2"}) {
		t.Fatal("UseSignIn should return true while open")
	}
	if b.Cookies["SID"] != "good2" || b.Cookies["OSID"] != "o2" {
		t.Fatalf("cookies after UseSignIn: %v", b.Cookies)
	}

	if _, err := b.CheckSignIn(ctx, session, log, map[string]string{"SID": "other"}); !errors.Is(err, ErrWrongAccount) {
		t.Fatalf("CheckSignIn wrong account = %v", err)
	}
	if _, err := b.CheckSignIn(ctx, session, log, map[string]string{"SID": "bad"}); !errors.Is(err, ErrSignInRejected) {
		t.Fatalf("CheckSignIn bad = %v", err)
	}
	if email, err := b.CheckSignIn(ctx, session, log, map[string]string{"SID": "good2"}); err != nil || email != "alice@example.com" {
		t.Fatalf("CheckSignIn good = (%q, %v)", email, err)
	}

	// Simulate sign-in ended -> Open fails -> RefreshSignIn recovers -> Open succeeds.
	src.Close()
	if src.UseSignIn(map[string]string{"SID": "late"}) {
		t.Fatal("UseSignIn should return false after Close")
	}
	b.SignInEnded = true
	if b.HasActiveSignIn(session) || !b.HasPairing(session) {
		t.Fatal("expected HasPairing=true, HasActiveSignIn=false when SignInEnded")
	}
	if _, err := b.Open(ctx, session, log, nil); !errors.Is(err, ErrSignInEnded) {
		t.Fatalf("Open while SignInEnded = %v", err)
	}
	if _, err := b.RefreshSignIn(ctx, session, log, map[string]string{"SID": "good3"}); err != nil {
		t.Fatalf("RefreshSignIn = %v", err)
	}
	if _, err := b.Open(ctx, session, log, nil); err != nil {
		t.Fatalf("Open after refresh = %v", err)
	}

	// PairingReplaced / PairingGone / NetworkErr.
	b.PairingReplaced = true
	if _, err := b.Open(ctx, session, log, nil); !errors.Is(err, ErrPairingReplaced) {
		t.Fatalf("PairingReplaced = %v", err)
	}
	b.PairingReplaced = false
	b.PairingGone = true
	if _, err := b.Open(ctx, session, log, nil); !errors.Is(err, ErrUnpaired) {
		t.Fatalf("PairingGone = %v", err)
	}
	b.NetworkErr = errors.New("offline")
	if _, err := b.Open(ctx, session, log, nil); !errors.Is(err, ErrNetwork) {
		t.Fatalf("NetworkErr = %v", err)
	}
	b.NetworkErr = nil

	if err := b.Unpair(ctx, session, log); err != nil {
		t.Fatalf("Unpair = %v", err)
	}
	if b.HasPairing(session) || b.HasActiveSignIn(session) {
		t.Fatal("Unpair should clear pairing")
	}
}

func TestFakeFaultInjection(t *testing.T) {
	convs := []Conversation{{ID: "c", Name: "C"}}
	m1 := Message{ID: "m1", ConversationID: "c", Time: time.Now(), OnPhone: true,
		Media: []Media{{ID: "k1", Key: []byte{1}, Size: 5}}}
	m2 := Message{ID: "m2", ConversationID: "c", Time: time.Now(), OnPhone: true,
		Media: []Media{{ID: "nokey"}}}
	f := NewFake(convs, []Message{m1, m2})
	f.MediaData = map[string][]byte{"k1": []byte("hello")}

	// Missing key rejected.
	if _, err := f.DownloadMedia(context.Background(), m2.Media[0]); err == nil {
		t.Fatal("expected error for missing media key")
	}
	// MediaData returned verbatim.
	rc, err := f.DownloadMedia(context.Background(), m1.Media[0])
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "hello" {
		t.Fatalf("MediaData = %q", got)
	}

	// Context-aware StillThere sleep.
	f.SlowReads = 1
	f.ReadDelay = time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if _, err := f.StillThere(ctx, m1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StillThere ctx cancel = %v", err)
	}

	// RefuseDeletes & IgnoreDeletes.
	f.RefuseDeletes = true
	if err := f.DeleteMessage(context.Background(), m1); !errors.Is(err, ErrDeleteRefused) {
		t.Fatalf("RefuseDeletes = %v", err)
	}
	f.RefuseDeletes = false
	f.IgnoreDeletes = true
	if err := f.DeleteMessage(context.Background(), m1); err != nil {
		t.Fatalf("IgnoreDeletes = %v", err)
	}
	if still, err := f.StillThere(context.Background(), m1); err != nil || !still {
		t.Fatalf("IgnoreDeletes StillThere = (%v, %v)", still, err)
	}
}

func TestFakeSaveStateBatchingAndAtomicity(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "demo-state.json")
	convs := []Conversation{{ID: "c", Name: "C"}}
	const total = 3500
	msgs := make([]Message, total)
	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < total; i++ {
		msgs[i] = Message{
			ID:             fmt.Sprintf("m%04d", i),
			ConversationID: "c",
			Time:           t0.Add(time.Duration(i) * time.Second),
			OnPhone:        true,
		}
	}
	f := NewFake(convs, msgs)
	f.statePath = statePath
	f.NoNotices = true

	start := time.Now()
	for _, m := range msgs {
		if err := f.DeleteMessage(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("3500 deletes took %s; too slow", took)
	}
	if _, err := os.Stat(statePath + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("leftover .tmp file")
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		t.Fatal(err)
	}
	if len(ids) != total {
		t.Fatalf("saved %d ids, want %d", len(ids), total)
	}
}

func TestDemoPhoneOlderMediaDownloadsNonZero(t *testing.T) {
	ctx := context.Background()
	f, err := DemoPhone("")
	if err != nil {
		t.Fatal(err)
	}
	convs, err := f.Conversations(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var zeroSizeCount, downloaded int
	for _, c := range convs {
		err := f.Messages(ctx, c, "", func(page []Message, _ string) error {
			for _, m := range page {
				for _, med := range m.Media {
					if len(med.Key) == 0 {
						t.Fatalf("demo media %s (msg %s) missing Key", med.ID, m.ID)
					}
					wantSize := f.FileSizes[med.ID]
					if wantSize <= 0 {
						t.Fatalf("demo media %s (msg %s) missing FileSizes entry: %d", med.ID, m.ID, wantSize)
					}
					if med.Size == 0 {
						zeroSizeCount++
						if downloaded < 10 {
							rc, err := f.DownloadMedia(ctx, med)
							if err != nil {
								t.Fatalf("DownloadMedia(%s): %v", med.ID, err)
							}
							n, err := io.Copy(io.Discard, rc)
							rc.Close()
							if err != nil {
								t.Fatalf("reading DownloadMedia(%s): %v", med.ID, err)
							}
							if n != wantSize || n <= 0 {
								t.Fatalf("DownloadMedia(%s) = %d bytes, want %d (> 0)", med.ID, n, wantSize)
							}
							downloaded++
						}
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if zeroSizeCount == 0 || downloaded == 0 {
		t.Fatalf("expected >30d zero-size demo media items, got zeroSizeCount=%d downloaded=%d", zeroSizeCount, downloaded)
	}

	// Generic Fake with Size == 0 and unset FileSizes/MediaData must still simulate a 0-byte download.
	generic := NewFake([]Conversation{{ID: "c", Name: "C"}}, []Message{{
		ID:             "m0",
		ConversationID: "c",
		Time:           time.Now(),
		OnPhone:        true,
		Media:          []Media{{ID: "zero", MimeType: "video/mp4", Size: 0, Key: []byte{1}}},
	}})
	rc, err := generic.DownloadMedia(ctx, Media{ID: "zero", Size: 0, Key: []byte{1}})
	if err != nil {
		t.Fatalf("generic DownloadMedia: %v", err)
	}
	n, err := io.Copy(io.Discard, rc)
	rc.Close()
	if err != nil || n != 0 {
		t.Fatalf("generic DownloadMedia = (%d, %v), want (0, nil)", n, err)
	}
}

func TestFakeConfigPersistenceAndFaults(t *testing.T) {
	ctx := context.Background()
	log := zerolog.Nop()
	dir := t.TempDir()

	cfgPath := filepath.Join(dir, "cfg.json")
	rawCfg := `{
		"emoji": "🐙",
		"account": "alice@example.com",
		"accountByCookie": {"other-sid": "other@example.com"},
		"rejectedCookies": {"bad": true},
		"alreadyGoneMsgIds": ["m-gone"],
		"missingKeyMsgIds": ["m-nokey"],
		"zeroByteMsgIds": ["m-zero"],
		"pinnedConvIds": ["c1"],
		"fastTimers": true,
		"convs": [{"id": "c1", "name": "Alice"}, {"id": "c2", "name": "Bob"}],
		"msgs": [
			{"id": "m-gone", "conv": "c1", "time": "2023-01-01T00:00:00Z", "on_phone": true, "media": [{"id": "med1", "key": "AQ==", "mime": "video/mp4", "size": 100}]},
			{"id": "m-nokey", "conv": "c2", "time": "2023-01-02T00:00:00Z", "on_phone": true, "media": [{"id": "med2", "key": "AQ==", "mime": "image/jpeg", "size": 200}]},
			{"id": "m-zero", "conv": "c2", "time": "2023-01-03T00:00:00Z", "on_phone": true, "media": [{"id": "med3", "key": "AQ==", "mime": "video/mp4", "size": 300}]}
		]
	}`
	if err := os.WriteFile(cfgPath, []byte(rawCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFakeConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	b1, err := NewFakeBackend(dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	session := filepath.Join(dir, "session.json")
	if err := b1.PairWithGoogle(ctx, session, log, map[string]string{"SID": "good1"}, PairCallbacks{}); err != nil {
		t.Fatal(err)
	}

	// Second process loads persisted pairing from fake-backend.json.
	b2, err := NewFakeBackend(dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !b2.HasPairing(session) || !b2.HasActiveSignIn(session) {
		t.Fatalf("expected persisted pairing in b2: paired=%v active=%v", b2.HasPairing(session), b2.HasActiveSignIn(session))
	}
	src, err := b2.Open(ctx, session, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	convs, err := src.Conversations(ctx)
	if err != nil || len(convs) != 2 {
		t.Fatalf("convs = (%v, %v)", convs, err)
	}
	if !convs[0].Pinned || convs[1].Pinned {
		t.Fatalf("unexpected pinned flags: %+v", convs)
	}
	var gotMsgs []Message
	for _, c := range convs {
		if err := src.Messages(ctx, c, "", func(batch []Message, _ string) error {
			gotMsgs = append(gotMsgs, batch...)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(gotMsgs) != 3 {
		t.Fatalf("expected all 3 messages (including alreadyGone) during scan, got %d", len(gotMsgs))
	}
	for _, m := range gotMsgs {
		switch m.ID {
		case "m-nokey":
			if len(m.Media[0].Key) != 0 {
				t.Fatalf("m-nokey still has Key: %v", m.Media[0].Key)
			}
		case "m-zero":
			if m.Media[0].Size != 0 {
				t.Fatalf("m-zero size = %d, want 0", m.Media[0].Size)
			}
			rc, err := src.DownloadMedia(ctx, m.Media[0])
			if err != nil {
				t.Fatal(err)
			}
			n, _ := io.Copy(io.Discard, rc)
			rc.Close()
			if n != 0 {
				t.Fatalf("m-zero downloaded %d bytes, want 0", n)
			}
		case "m-gone":
			if err := src.DeleteMessage(ctx, m); !errors.Is(err, ErrDeleteRefused) {
				t.Fatalf("m-gone DeleteMessage = %v; want ErrDeleteRefused", err)
			}
			if still, err := src.StillThere(ctx, m); err != nil || still {
				t.Fatalf("m-gone StillThere = (%v, %v); want (false, nil)", still, err)
			}
		}
	}
	src.Close()

	// RefreshSignIn clears ErrSignInEnded on b2.Phone.
	b2.Phone.SetMessagesFault(1, ErrSignInEnded)
	if _, err := b2.RefreshSignIn(ctx, session, log, map[string]string{"SID": "good2"}); err != nil {
		t.Fatal(err)
	}
	if b2.Phone.MessagesErr != nil || b2.Phone.FailMessagesAfter != 0 {
		t.Fatalf("RefreshSignIn did not clear Phone messages fault: err=%v after=%d", b2.Phone.MessagesErr, b2.Phone.FailMessagesAfter)
	}

	// Unpair removes fake-backend.json.
	if err := b2.Unpair(ctx, session, log); err != nil {
		t.Fatal(err)
	}
	b3, err := NewFakeBackend(dir, FakeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if b3.HasPairing(session) {
		t.Fatal("expected Unpair to clear persisted pairing")
	}
}

func TestBuildFakePhoneDefaultPinnedDoesNotMutateDemoPhone(t *testing.T) {
	demo, err := DemoPhone("")
	if err != nil {
		t.Fatal(err)
	}
	demoConvs, _ := demo.Conversations(context.Background())
	for _, c := range demoConvs {
		if c.Pinned {
			t.Fatalf("DemoPhone should keep all convs unpinned, got %s pinned", c.ID)
		}
	}
	fakePhone, err := BuildFakePhone("", FakeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	fakeConvs, _ := fakePhone.Conversations(context.Background())
	var pinnedCount int
	for _, c := range fakeConvs {
		if c.Pinned {
			pinnedCount++
		}
	}
	if pinnedCount != 1 {
		t.Fatalf("BuildFakePhone default pinnedCount = %d, want 1", pinnedCount)
	}
}

func TestBuildFakePhoneZeroByteAfterCustomScan(t *testing.T) {
	ctx := context.Background()
	convs := []Conversation{{ID: "c1", Name: "Alice"}}
	msgs := []Message{{
		ID:             "m1",
		ConversationID: "c1",
		Time:           time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC),
		OnPhone:        true,
		Media:          []Media{{ID: "med1", MimeType: "video/mp4", Size: 512, Key: []byte{1}}},
	}}

	// Simulate an initial scan without ZeroByteMsgIDs (inventory records Size: 512).
	scanPhone, err := BuildFakePhone("", FakeConfig{Convs: convs, Msgs: msgs})
	if err != nil {
		t.Fatal(err)
	}
	scannedMedia := Media{ID: "med1", MimeType: "video/mp4", Size: 512, Key: []byte{1}}
	rc, err := scanPhone.DownloadMedia(ctx, scannedMedia)
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, rc)
	rc.Close()
	if err != nil || n != 512 {
		t.Fatalf("initial DownloadMedia = (%d, %v); want (512, nil)", n, err)
	}

	// Rebuild with ZeroByteMsgIDs: ["m1"] using custom Convs/Msgs (where NewFake starts with FileSizes == nil).
	// Downloading using the cached inventory Media (Size: 512) must return 0 bytes, not 512.
	prunePhone, err := BuildFakePhone("", FakeConfig{
		Convs:          convs,
		Msgs:           msgs,
		ZeroByteMsgIDs: []string{"m1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if prunePhone.FileSizes == nil {
		t.Fatal("expected FileSizes to be initialized when ZeroByteMsgIDs is set")
	}
	if got, ok := prunePhone.FileSizes["med1"]; !ok || got != 0 {
		t.Fatalf("FileSizes[med1] = (%d, %v); want (0, true)", got, ok)
	}
	rc, err = prunePhone.DownloadMedia(ctx, scannedMedia)
	if err != nil {
		t.Fatal(err)
	}
	n, err = io.Copy(io.Discard, rc)
	rc.Close()
	if err != nil || n != 0 {
		t.Fatalf("zeroByte DownloadMedia = (%d, %v); want (0, nil)", n, err)
	}
}

func TestFakeOnDemandPartIDAndMissingKey(t *testing.T) {
	ctx := context.Background()

	// DemoPhone sets PartID on every media attachment.
	demo, err := DemoPhone("")
	if err != nil {
		t.Fatal(err)
	}
	demoConvs, _ := demo.Conversations(ctx)
	var demoSample Message
	for _, c := range demoConvs {
		_ = demo.Messages(ctx, c, "", func(batch []Message, _ string) error {
			for _, m := range batch {
				if len(m.Media) > 0 && m.Media[0].Size == 0 && demoSample.ID == "" {
					demoSample = m
				}
			}
			return nil
		})
		if demoSample.ID != "" {
			break
		}
	}
	if demoSample.ID == "" || demoSample.Media[0].PartID != fmt.Sprintf("part-%s-0", demoSample.ID) {
		t.Fatalf("demo sample PartID = %+v", demoSample)
	}

	// OnDemandMsgIDs on DemoPhone strips Key/ID, keeps PartID, and downloads full real size via DownloadMessageMedia.
	onDemandDemo, err := BuildFakePhone("", FakeConfig{
		OnDemandMsgIDs: []string{demoSample.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	var stripped Message
	for _, c := range demoConvs {
		if c.ID != demoSample.ConversationID {
			continue
		}
		_ = onDemandDemo.Messages(ctx, c, "", func(batch []Message, _ string) error {
			for _, m := range batch {
				if m.ID == demoSample.ID {
					stripped = m
				}
			}
			return nil
		})
	}
	if stripped.ID == "" || len(stripped.Media[0].Key) != 0 || stripped.Media[0].ID != "" || stripped.Media[0].PartID == "" {
		t.Fatalf("expected stripped Key/ID with non-empty PartID, got %+v", stripped.Media)
	}
	rc, err := onDemandDemo.DownloadMessageMedia(ctx, stripped, 0, stripped.Media[0])
	if err != nil {
		t.Fatalf("DownloadMessageMedia on-demand demo: %v", err)
	}
	gotBytes, _ := io.Copy(io.Discard, rc)
	rc.Close()
	wantBytes := demo.FileSizes[demoSample.Media[0].ID]
	if gotBytes != wantBytes || gotBytes <= 0 || onDemandDemo.OnDemandFetches != 1 {
		t.Fatalf("on-demand demo bytes=%d want=%d fetches=%d", gotBytes, wantBytes, onDemandDemo.OnDemandFetches)
	}

	// Custom BuildFakePhone: missingKeyMsgIds clears BOTH Key and PartID; onDemandMsgIds serves MediaData/Size.
	convs := []Conversation{{ID: "c1", Name: "Alice"}}
	msgs := []Message{
		{
			ID: "m-nokey", ConversationID: "c1", Time: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), OnPhone: true,
			Media: []Media{{ID: "med1", PartID: "part-custom", Key: []byte{1}, MimeType: "image/jpeg", Size: 100}},
		},
		{
			ID: "m-ondemand", ConversationID: "c1", Time: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC), OnPhone: true,
			Media: []Media{{ID: "med2", Key: []byte{1}, MimeType: "video/mp4", Size: 256}},
		},
	}
	f, err := BuildFakePhone("", FakeConfig{
		Convs:            convs,
		Msgs:             msgs,
		MissingKeyMsgIDs: []string{"m-nokey"},
		OnDemandMsgIDs:   []string{"m-ondemand"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []Message
	_ = f.Messages(ctx, convs[0], "", func(batch []Message, _ string) error {
		got = append(got, batch...)
		return nil
	})
	for _, m := range got {
		switch m.ID {
		case "m-nokey":
			if len(m.Media[0].Key) != 0 || m.Media[0].PartID != "" {
				t.Fatalf("m-nokey must clear both Key and PartID, got %+v", m.Media[0])
			}
			if _, err := f.DownloadMessageMedia(ctx, m, 0, m.Media[0]); err == nil {
				t.Fatal("m-nokey DownloadMessageMedia should fail")
			}
		case "m-ondemand":
			if len(m.Media[0].Key) != 0 || m.Media[0].PartID != "part-m-ondemand-0" {
				t.Fatalf("m-ondemand media = %+v", m.Media[0])
			}
			rc, err := f.DownloadMessageMedia(ctx, m, 0, m.Media[0])
			if err != nil {
				t.Fatalf("m-ondemand DownloadMessageMedia: %v", err)
			}
			n, _ := io.Copy(io.Discard, rc)
			rc.Close()
			if n != 256 {
				t.Fatalf("m-ondemand bytes = %d, want 256", n)
			}
		}
	}
}

func TestFakeBackendPairWithQRAndWindowSignInCookies(t *testing.T) {
	ctx := context.Background()
	log := zerolog.Nop()
	dir := t.TempDir()
	session := filepath.Join(dir, "session.json")

	// Default WindowSignInCookies returns standard valid fake cookies.
	bDefault, err := NewFakeBackend(dir, FakeConfig{ConfirmDelayMs: 15})
	if err != nil {
		t.Fatal(err)
	}
	defCookies := bDefault.WindowSignInCookies()
	for _, k := range []string{"SID", "HSID", "SSID", "APISID", "SAPISID", "OSID"} {
		if defCookies[k] == "" {
			t.Fatalf("default WindowSignInCookies missing %s: %v", k, defCookies)
		}
	}

	// Custom WindowCookies from FakeConfig.
	bCustom, err := NewFakeBackend(dir, FakeConfig{
		WindowCookies: map[string]string{"SID": "custom-sid", "OSID": "custom-osid"},
	})
	if err != nil {
		t.Fatal(err)
	}
	gotCustom := bCustom.WindowSignInCookies()
	if gotCustom["SID"] != "custom-sid" || gotCustom["OSID"] != "custom-osid" {
		t.Fatalf("custom WindowSignInCookies = %v", gotCustom)
	}

	// PairWithQR emits expected URL, respects confirmDelayMs, and writes a valid non-Google session.json.
	var gotCode string
	var gotAttempt int
	start := time.Now()
	if err := bDefault.PairWithQR(ctx, session, log, func(code string, attempt int) {
		gotCode, gotAttempt = code, attempt
	}, 3); err != nil {
		t.Fatalf("PairWithQR: %v", err)
	}
	if time.Since(start) < 10*time.Millisecond {
		t.Fatalf("PairWithQR returned too quickly; confirmDelayMs not honoured")
	}
	if gotCode != "https://support.google.com/messages/?p=web_computer#?c=FAKE_QR_CODE" || gotAttempt != 1 {
		t.Fatalf("showQR got (%q, %d)", gotCode, gotAttempt)
	}
	if !bDefault.HasPairing(session) || !bDefault.HasActiveSignIn(session) {
		t.Fatal("FakeBackend should report HasPairing and HasActiveSignIn after PairWithQR")
	}
	if !HasPairing(session) || !HasActiveSignIn(session) {
		t.Fatal("session.json on disk should report HasPairing and HasActiveSignIn")
	}
	auth, err := loadAuth(session)
	if err != nil {
		t.Fatalf("loadAuth(session): %v", err)
	}
	if auth.IsGoogleAccount() {
		t.Fatal("QR session.json must have IsGoogleAccount() == false")
	}

	// PairWithQR respects ctx cancellation while waiting.
	cancelCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	bSlow := &FakeBackend{ConfirmDelay: time.Second}
	if err := bSlow.PairWithQR(cancelCtx, "", log, nil, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled PairWithQR = %v; want DeadlineExceeded", err)
	}

	// Unpair cleans up session.json.
	if err := bDefault.Unpair(ctx, session, log); err != nil {
		t.Fatalf("Unpair: %v", err)
	}
	if _, err := os.Stat(session); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected session.json removed after Unpair, stat=%v", err)
	}
}
