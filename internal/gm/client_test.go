package gm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/util/exhttp"
	"google.golang.org/protobuf/proto"
)

func TestSlowPhoneNotice(t *testing.T) {
	var said []string
	c := &Client{log: zerolog.Nop(), notice: func(msg string) { said = append(said, msg) }}
	slow, fast := 31*time.Second, 4*time.Second

	c.notePace(slow)
	c.notePace(slow)
	c.notePace(fast) // one quick answer: start counting again
	c.notePace(slow)
	c.notePace(slow)
	if len(said) != 0 {
		t.Fatalf("spoke up too early: %q", said)
	}
	c.notePace(slow)
	if len(said) != 1 || !strings.Contains(said[0], "31s per request") || !strings.Contains(said[0], "Google Messages open") {
		t.Fatalf("want one notice about the slow phone, got %q", said)
	}
	for i := 0; i < 10; i++ {
		c.notePace(fast)
		c.notePace(slow)
		c.notePace(slow)
		c.notePace(slow)
	}
	if len(said) != 1 {
		t.Fatalf("repeated the notice: %q", said)
	}
}

// Undecryptable messages alone don't end anything (old ones arrive right after pairing again),
// but a phone that never answers after sending them is using another pairing.
func TestUndecryptableMessagesExplainAPhoneThatNeverAnswers(t *testing.T) {
	c := &Client{fatal: make(chan error, 4)}
	if err := c.noAnswer(); !errors.Is(err, ErrNoResponse) {
		t.Fatalf("with nothing undecryptable: %v", err)
	}
	log := zerolog.Nop().Hook(&decodeFailures{c: c}).Level(zerolog.DebugLevel)
	for i := 0; i < 3; i++ {
		log.Error().Str("error", "failed to decrypt data event: HMAC mismatch").Msg("Failed to decode incoming RPC message")
	}
	select {
	case err := <-c.fatal:
		t.Fatalf("undecryptable messages alone ended the connection: %v", err)
	default:
	}
	if err := c.noAnswer(); !errors.Is(err, ErrPairingReplaced) || IsTransient(err) {
		t.Fatalf("got %v", err)
	}
}

func TestTransientErrors(t *testing.T) {
	transient := []error{
		libgm.ErrPhoneNotResponding,
		fmt.Errorf("reading Mom: %w", libgm.ErrPhoneNotResponding),
		ErrNoResponse,
		fmt.Errorf("%w: %w", ErrConnectionLost, errors.New("EOF")),
		context.DeadlineExceeded,
		&net.OpError{Op: "read", Err: errors.New("connection reset by peer")},
	}
	for _, err := range transient {
		if !IsTransient(err) {
			t.Errorf("%v should be worth trying again", err)
		}
	}
	for _, err := range []error{nil, ErrSignInEnded, ErrUnpaired, context.Canceled, ErrDeleteRefused,
		fmt.Errorf("while reading %q: %w", "Mom", ErrSignInEnded)} {
		if IsTransient(err) {
			t.Errorf("%v shouldn't be retried as is", err)
		}
	}
}

// A fresher copy of the sign-in (the browser extension hands them over) goes into the saved
// pairing and into a live connection, next to the cookies Google has set since.
func TestAFresherSignInIsKeptWithThePairing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	if err := StoreSignIn(path, map[string]string{"SID": "x"}); !errors.Is(err, ErrNotPaired) {
		t.Fatalf("with no pairing: %v", err)
	}
	auth := libgm.NewAuthData()
	auth.Browser, auth.TachyonAuthToken = &gmproto.Device{}, []byte("token")
	auth.DestRegID[0] = 1 // a Google-account pairing
	auth.SetCookies(map[string]string{"SID": "old", "SIDCC": "set by Google"})
	if err := saveAuth(path, auth); err != nil {
		t.Fatal(err)
	}
	saved := func() map[string]string {
		t.Helper()
		got, err := loadAuth(path)
		if err != nil {
			t.Fatal(err)
		}
		return got.Cookies
	}

	if err := StoreSignIn(path, map[string]string{"SID": "new", "OSID": "osid"}); err != nil {
		t.Fatal(err)
	}
	if got := saved(); got["SID"] != "new" || got["OSID"] != "osid" || got["SIDCC"] != "set by Google" {
		t.Fatalf("after StoreSignIn: %v", got)
	}

	live, err := loadAuth(path)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{auth: live, path: path, log: zerolog.Nop()}
	if !c.UseSignIn(map[string]string{"SID": "newer"}) {
		t.Fatal("a live connection didn't take the sign-in")
	}
	if got := saved(); got["SID"] != "newer" || got["SIDCC"] != "set by Google" {
		t.Fatalf("after UseSignIn: %v", got)
	}
	c.closed.Store(true)
	if c.UseSignIn(map[string]string{"SID": "too late"}) || saved()["SID"] != "newer" {
		t.Fatal("a closed connection took a sign-in")
	}
}

func TestConvertMessageStatuses(t *testing.T) {
	allowed := map[gmproto.MessageStatusType]bool{
		gmproto.MessageStatusType_OUTGOING_COMPLETE:  true,
		gmproto.MessageStatusType_OUTGOING_DELIVERED: true,
		gmproto.MessageStatusType_OUTGOING_DISPLAYED: true,
		gmproto.MessageStatusType_INCOMING_COMPLETE:  true,
		gmproto.MessageStatusType_INCOMING_DELIVERED: true,
		gmproto.MessageStatusType_INCOMING_DISPLAYED: true,
	}
	for num, name := range gmproto.MessageStatusType_name {
		st := gmproto.MessageStatusType(num)
		for _, msgType := range []int64{1, 2, 3, 4} {
			m := &gmproto.Message{
				MessageID:     fmt.Sprintf("id-%d-%d", num, msgType),
				MessageStatus: &gmproto.MessageStatus{Status: st},
				Type:          msgType,
			}
			got := convertMessage(m, "conv1")
			wantOnPhone := allowed[st] && msgType != 3
			wantSystem := num >= 200 ||
				st == gmproto.MessageStatusType_OUTGOING_DELETED ||
				st == gmproto.MessageStatusType_INCOMING_DELETED
			wantOutgoing := num >= 1 && num < 100
			if got.OnPhone != wantOnPhone {
				t.Errorf("%s (%d) type=%d: OnPhone=%v, want %v", name, num, msgType, got.OnPhone, wantOnPhone)
			}
			if got.System != wantSystem {
				t.Errorf("%s (%d) type=%d: System=%v, want %v", name, num, msgType, got.System, wantSystem)
			}
			if got.Outgoing != wantOutgoing {
				t.Errorf("%s (%d) type=%d: Outgoing=%v, want %v", name, num, msgType, got.Outgoing, wantOutgoing)
			}
		}
	}
}

func TestConvertConversationFlags(t *testing.T) {
	c1 := convertConversation(&gmproto.Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		Pinned:         true,
		Unread:         true,
		IsGroupChat:    false,
	}, "inbox")
	if !c1.Pinned || !c1.Unread || c1.IsGroup || c1.Folder != "inbox" {
		t.Fatalf("c1 = %+v", c1)
	}
	c2 := convertConversation(&gmproto.Conversation{
		ConversationID: "c2",
		Name:           "Team",
		Pinned:         false,
		Unread:         false,
		IsGroupChat:    true,
	}, "archive")
	if c2.Pinned || c2.Unread || !c2.IsGroup || c2.Folder != "archive" {
		t.Fatalf("c2 = %+v", c2)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func withMockHTTP(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	oldSettings := httpClientSettings
	s := oldSettings
	s.TransportOverride = func(exhttp.ClientSettings) http.RoundTripper { return rt }
	httpClientSettings = s
	t.Cleanup(func() { httpClientSettings = oldSettings })
}

func writeTestSession(t *testing.T, google bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.json")
	auth := libgm.NewAuthData()
	auth.Browser, auth.TachyonAuthToken = &gmproto.Device{}, []byte("token")
	if google {
		auth.DestRegID[0] = 1
		auth.Mobile = &gmproto.Device{SourceID: "alice@example.com"}
	}
	if err := saveAuth(path, auth); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOpenFastFailOnFetchConfigError(t *testing.T) {
	t.Run("network_error_fails_fast", func(t *testing.T) {
		session := writeTestSession(t, true)
		withMockHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: "dial", Err: errors.New("network unreachable")}
		}))
		start := time.Now()
		_, err := Open(context.Background(), session, zerolog.Nop(), nil)
		if !errors.Is(err, ErrNetwork) {
			t.Fatalf("Open = %v; want ErrNetwork", err)
		}
		if took := time.Since(start); took > 2*time.Second {
			t.Fatalf("Open took %s; expected fast fail", took)
		}
	})

	t.Run("credential_error_fails_fast", func(t *testing.T) {
		session := writeTestSession(t, true)
		withMockHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Body:       io.NopCloser(strings.NewReader("")),
				Header:     http.Header{},
				Request:    r,
			}, nil
		}))
		_, err := Open(context.Background(), session, zerolog.Nop(), nil)
		if !errors.Is(err, ErrSignInEnded) {
			t.Fatalf("Open = %v; want ErrSignInEnded", err)
		}
	})

	t.Run("empty_email_returns_signin_ended", func(t *testing.T) {
		session := writeTestSession(t, true)
		raw, err := proto.Marshal(&gmproto.Config{ClientVersion: "20261125_00_RC00"})
		if err != nil {
			t.Fatal(err)
		}
		withMockHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(raw)),
				Header:     http.Header{"Content-Type": []string{"application/x-protobuf"}},
				Request:    r,
			}, nil
		}))
		_, err = Open(context.Background(), session, zerolog.Nop(), nil)
		if !errors.Is(err, ErrSignInEnded) {
			t.Fatalf("Open = %v; want ErrSignInEnded", err)
		}
	})

	t.Run("http_500_logs_and_continues_to_connect", func(t *testing.T) {
		session := writeTestSession(t, true)
		oldReady := readyTimeout
		readyTimeout = 50 * time.Millisecond
		t.Cleanup(func() { readyTimeout = oldReady })

		calls := 0
		withMockHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			status := http.StatusInternalServerError
			if calls > 1 {
				// Connect -> refreshAuthToken gets 401 so Connect fails immediately with credential error.
				status = http.StatusUnauthorized
			}
			return &http.Response{
				StatusCode: status,
				Body:       io.NopCloser(strings.NewReader("")),
				Header:     http.Header{},
				Request:    r,
			}, nil
		}))
		_, err := Open(context.Background(), session, zerolog.Nop(), nil)
		if !errors.Is(err, ErrSignInEnded) || calls < 2 {
			t.Fatalf("Open = %v (calls=%d); want ErrSignInEnded after continuing to Connect", err, calls)
		}
	})
}

func TestSignedInAsErrors(t *testing.T) {
	t.Run("network_error", func(t *testing.T) {
		withMockHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: "dial", Err: errors.New("offline")}
		}))
		_, err := signedInAs(context.Background(), zerolog.Nop(), libgm.NewAuthData(), "")
		if !errors.Is(err, ErrNetwork) {
			t.Fatalf("err = %v; want ErrNetwork", err)
		}
	})

	t.Run("http_error_rejected", func(t *testing.T) {
		withMockHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Body:       io.NopCloser(strings.NewReader("")),
				Header:     http.Header{},
				Request:    r,
			}, nil
		}))
		_, err := signedInAs(context.Background(), zerolog.Nop(), libgm.NewAuthData(), "")
		if !errors.Is(err, ErrSignInRejected) {
			t.Fatalf("err = %v; want ErrSignInRejected", err)
		}
	})

	t.Run("wrong_account", func(t *testing.T) {
		raw, err := proto.Marshal(&gmproto.Config{
			ClientVersion: "20261125_00_RC00",
			DeviceInfo:    &gmproto.Config_DeviceInfo{Email: "bob@example.com"},
		})
		if err != nil {
			t.Fatal(err)
		}
		withMockHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(raw)),
				Header:     http.Header{"Content-Type": []string{"application/x-protobuf"}},
				Request:    r,
			}, nil
		}))
		email, err := signedInAs(context.Background(), zerolog.Nop(), libgm.NewAuthData(), "alice@example.com")
		if !errors.Is(err, ErrWrongAccount) || email != "bob@example.com" {
			t.Fatalf("got (%q, %v); want (bob@example.com, ErrWrongAccount)", email, err)
		}
	})
}

func TestLiveBackendImplementsBackend(t *testing.T) {
	var b Backend = LiveBackend{}
	session := filepath.Join(t.TempDir(), "session.json")
	if b.HasPairing(session) || b.HasActiveSignIn(session) {
		t.Fatal("empty dir should not have pairing or active sign-in")
	}
	if !errors.Is(b.StoreSignIn(session, map[string]string{"SID": "x"}), ErrNotPaired) {
		t.Fatal("expected ErrNotPaired")
	}
}

func TestUnpairRemovesCorruptAndEndedSessionFiles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(session string) error
	}{
		{
			name: "corrupt_json",
			write: func(session string) error {
				if err := os.WriteFile(session, []byte("{corrupt"), 0o600); err != nil {
					return err
				}
				return os.WriteFile(session+".ended", []byte("{ended"), 0o600)
			},
		},
		{
			name: "incomplete_json",
			write: func(session string) error {
				return os.WriteFile(session, []byte("{}"), 0o600)
			},
		},
		{
			name: "ended_only",
			write: func(session string) error {
				auth := libgm.NewAuthData()
				auth.Browser, auth.TachyonAuthToken = &gmproto.Device{}, []byte("token")
				return saveAuth(session+".ended", auth)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := filepath.Join(t.TempDir(), "session.json")
			if err := tc.write(session); err != nil {
				t.Fatal(err)
			}
			err := Unpair(context.Background(), session, zerolog.Nop())
			if !errors.Is(err, ErrNotPaired) {
				t.Fatalf("Unpair = %v; want ErrNotPaired", err)
			}
			for _, p := range []string{session, session + ".ended"} {
				if _, statErr := os.Stat(p); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("expected %s to be removed, statErr=%v", p, statErr)
				}
			}
			if HasPairing(session) {
				t.Fatal("HasPairing should be false after Unpair cleanup")
			}
		})
	}
}

func TestConvertMessagePopulatesPartID(t *testing.T) {
	part1, part2 := "act-part-1", "act-part-2"
	pm := &gmproto.Message{
		MessageID:      "msg-1",
		ConversationID: "conv-1",
		Timestamp:      time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC).UnixMicro(),
		MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
		Type:           4,
		MessageInfo: []*gmproto.MessageInfo{
			{
				ActionMessageID: &part1,
				Data: &gmproto.MessageInfo_MediaContent{
					MediaContent: &gmproto.MediaContent{
						MediaID:       "mid-1",
						DecryptionKey: []byte{1, 2, 3},
						MimeType:      "image/jpeg",
						Size:          1234,
					},
				},
			},
			{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: ""},
				},
			},
			{
				ActionMessageID: &part2,
				Data: &gmproto.MessageInfo_MediaContent{
					MediaContent: &gmproto.MediaContent{
						MimeType: "video/mp4",
						Size:     5678,
					},
				},
			},
		},
	}
	got := convertMessage(pm, "conv-1")
	if len(got.Media) != 2 {
		t.Fatalf("len(Media) = %d, want 2", len(got.Media))
	}
	if got.Media[0].PartID != "act-part-1" || got.Media[0].ID != "mid-1" {
		t.Fatalf("Media[0] = %+v", got.Media[0])
	}
	if got.Media[1].PartID != "act-part-2" || got.Media[1].ID != "" || len(got.Media[1].Key) != 0 {
		t.Fatalf("Media[1] = %+v", got.Media[1])
	}
}

func TestClientDownloadMessageMedia(t *testing.T) {
	oldTimeout, oldPoll := fullSizeWaitTimeout, fullSizePollInterval
	fullSizeWaitTimeout = 200 * time.Millisecond
	fullSizePollInterval = 30 * time.Millisecond
	t.Cleanup(func() {
		fullSizeWaitTimeout, fullSizePollInterval = oldTimeout, oldPoll
	})

	msgTime := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("direct_key", func(t *testing.T) {
		calledGetFull := false
		c := &Client{
			log:   zerolog.Nop(),
			fatal: make(chan error, 4),
			getFullSizeImageFn: func(context.Context, string, string) (*gmproto.GetFullSizeImageResponse, error) {
				calledGetFull = true
				return &gmproto.GetFullSizeImageResponse{}, nil
			},
			downloadMediaFn: func(_ context.Context, mediaID string, key []byte) (io.ReadCloser, error) {
				if mediaID != "m-direct" || !bytes.Equal(key, []byte{9}) {
					return nil, fmt.Errorf("unexpected download args %q %v", mediaID, key)
				}
				return io.NopCloser(strings.NewReader("direct-bytes")), nil
			},
		}
		msg := Message{ID: "msg1", ConversationID: "c1", Time: msgTime}
		rc, err := c.DownloadMessageMedia(context.Background(), msg, 0, Media{ID: "m-direct", Key: []byte{9}})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(rc)
		rc.Close()
		if string(data) != "direct-bytes" || calledGetFull {
			t.Fatalf("got %q calledGetFull=%v", data, calledGetFull)
		}
	})

	t.Run("on_demand_push_event", func(t *testing.T) {
		partID := "part-42"
		var c *Client
		c = &Client{
			log:          zerolog.Nop(),
			fatal:        make(chan error, 4),
			mediaWaiters: map[string][]chan *gmproto.Message{},
			getFullSizeImageFn: func(_ context.Context, msgID, gotPartID string) (*gmproto.GetFullSizeImageResponse, error) {
				if msgID != "msg42" || gotPartID != partID {
					return nil, fmt.Errorf("unexpected GetFullSizeImage(%q, %q)", msgID, gotPartID)
				}
				go func() {
					time.Sleep(10 * time.Millisecond)
					c.handleEvent(&libgm.WrappedMessage{
						Message: &gmproto.Message{
							MessageID: "msg42",
							MessageInfo: []*gmproto.MessageInfo{{
								ActionMessageID: &partID,
								Data: &gmproto.MessageInfo_MediaContent{
									MediaContent: &gmproto.MediaContent{
										MediaID:       "uploaded-42",
										DecryptionKey: []byte{7, 8},
									},
								},
							}},
						},
					})
				}()
				return &gmproto.GetFullSizeImageResponse{}, nil
			},
			downloadMediaFn: func(_ context.Context, mediaID string, key []byte) (io.ReadCloser, error) {
				if mediaID != "uploaded-42" || !bytes.Equal(key, []byte{7, 8}) {
					return nil, fmt.Errorf("unexpected download args %q %v", mediaID, key)
				}
				return io.NopCloser(strings.NewReader("phone-uploaded-bytes")), nil
			},
		}
		msg := Message{ID: "msg42", ConversationID: "c1", Time: msgTime}
		rc, err := c.DownloadMessageMedia(context.Background(), msg, 0, Media{PartID: partID})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(rc)
		rc.Close()
		if string(data) != "phone-uploaded-bytes" {
			t.Fatalf("got %q", data)
		}
		c.mediaMu.Lock()
		remaining := len(c.mediaWaiters)
		c.mediaMu.Unlock()
		if remaining != 0 {
			t.Fatalf("waiter leaked: %d entries left", remaining)
		}
	})

	t.Run("on_demand_fallback_poll", func(t *testing.T) {
		partID := "part-poll"
		polls := 0
		c := &Client{
			log:          zerolog.Nop(),
			fatal:        make(chan error, 4),
			mediaWaiters: map[string][]chan *gmproto.Message{},
			getFullSizeImageFn: func(context.Context, string, string) (*gmproto.GetFullSizeImageResponse, error) {
				// Push event is dropped; fallback poll must pick it up.
				return &gmproto.GetFullSizeImageResponse{}, nil
			},
			fetchMessagesFn: func(_ context.Context, convID string, _ int64, _ *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
				polls++
				if polls < 2 {
					return &gmproto.ListMessagesResponse{}, nil
				}
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{{
						MessageID:      "msg-poll",
						ConversationID: convID,
						MessageInfo: []*gmproto.MessageInfo{{
							ActionMessageID: &partID,
							Data: &gmproto.MessageInfo_MediaContent{
								MediaContent: &gmproto.MediaContent{
									MediaID:       "polled-media",
									DecryptionKey: []byte{4, 5},
								},
							},
						}},
					}},
				}, nil
			},
			downloadMediaFn: func(_ context.Context, mediaID string, key []byte) (io.ReadCloser, error) {
				if mediaID != "polled-media" || !bytes.Equal(key, []byte{4, 5}) {
					return nil, fmt.Errorf("unexpected download args %q %v", mediaID, key)
				}
				return io.NopCloser(strings.NewReader("polled-bytes")), nil
			},
		}
		msg := Message{ID: "msg-poll", ConversationID: "c1", Time: msgTime}
		rc, err := c.DownloadMessageMedia(context.Background(), msg, 0, Media{PartID: partID})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(rc)
		rc.Close()
		if string(data) != "polled-bytes" || polls < 2 {
			t.Fatalf("got %q polls=%d", data, polls)
		}
	})

	t.Run("legacy_inventory_already_has_key", func(t *testing.T) {
		calledGetFull := false
		c := &Client{
			log:   zerolog.Nop(),
			fatal: make(chan error, 4),
			fetchMessagesFn: func(_ context.Context, convID string, count int64, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
				if convID != "c1" || count != 10 || cursor.GetLastItemTimestamp() != msgTime.UnixMilli()+1 {
					return nil, fmt.Errorf("unexpected fetch args: conv=%q count=%d ts=%d", convID, count, cursor.GetLastItemTimestamp())
				}
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{{
						MessageID: "legacy-1",
						MessageInfo: []*gmproto.MessageInfo{{
							Data: &gmproto.MessageInfo_MediaContent{
								MediaContent: &gmproto.MediaContent{
									MediaID:       "fresh-id",
									DecryptionKey: []byte{3},
								},
							},
						}},
					}},
				}, nil
			},
			getFullSizeImageFn: func(context.Context, string, string) (*gmproto.GetFullSizeImageResponse, error) {
				calledGetFull = true
				return &gmproto.GetFullSizeImageResponse{}, nil
			},
			downloadMediaFn: func(_ context.Context, mediaID string, key []byte) (io.ReadCloser, error) {
				if mediaID != "fresh-id" || !bytes.Equal(key, []byte{3}) {
					return nil, fmt.Errorf("unexpected download args %q %v", mediaID, key)
				}
				return io.NopCloser(strings.NewReader("legacy-direct")), nil
			},
		}
		msg := Message{ID: "legacy-1", ConversationID: "c1", Time: msgTime}
		rc, err := c.DownloadMessageMedia(context.Background(), msg, 0, Media{})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(rc)
		rc.Close()
		if string(data) != "legacy-direct" || calledGetFull {
			t.Fatalf("got %q calledGetFull=%v", data, calledGetFull)
		}
	})

	t.Run("legacy_inventory_resolves_part_id", func(t *testing.T) {
		partID := "legacy-part-9"
		var c *Client
		c = &Client{
			log:          zerolog.Nop(),
			fatal:        make(chan error, 4),
			mediaWaiters: map[string][]chan *gmproto.Message{},
			fetchMessagesFn: func(context.Context, string, int64, *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{{
						MessageID: "legacy-2",
						MessageInfo: []*gmproto.MessageInfo{{
							ActionMessageID: &partID,
							Data: &gmproto.MessageInfo_MediaContent{
								MediaContent: &gmproto.MediaContent{MimeType: "image/jpeg"},
							},
						}},
					}},
				}, nil
			},
			getFullSizeImageFn: func(_ context.Context, msgID, gotPartID string) (*gmproto.GetFullSizeImageResponse, error) {
				if msgID != "legacy-2" || gotPartID != partID {
					return nil, fmt.Errorf("unexpected GetFullSizeImage(%q, %q)", msgID, gotPartID)
				}
				go func() {
					c.handleEvent(&libgm.WrappedMessage{
						Message: &gmproto.Message{
							MessageID: "legacy-2",
							MessageInfo: []*gmproto.MessageInfo{{
								ActionMessageID: &partID,
								Data: &gmproto.MessageInfo_MediaContent{
									MediaContent: &gmproto.MediaContent{
										MediaID:       "legacy-uploaded",
										DecryptionKey: []byte{6},
									},
								},
							}},
						},
					})
				}()
				return &gmproto.GetFullSizeImageResponse{}, nil
			},
			downloadMediaFn: func(_ context.Context, mediaID string, key []byte) (io.ReadCloser, error) {
				if mediaID != "legacy-uploaded" || !bytes.Equal(key, []byte{6}) {
					return nil, fmt.Errorf("unexpected download args %q %v", mediaID, key)
				}
				return io.NopCloser(strings.NewReader("legacy-uploaded-bytes")), nil
			},
		}
		msg := Message{ID: "legacy-2", ConversationID: "c1", Time: msgTime}
		rc, err := c.DownloadMessageMedia(context.Background(), msg, 0, Media{})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(rc)
		rc.Close()
		if string(data) != "legacy-uploaded-bytes" {
			t.Fatalf("got %q", data)
		}
	})

	t.Run("no_key_no_part_id", func(t *testing.T) {
		c := &Client{
			log:   zerolog.Nop(),
			fatal: make(chan error, 4),
			fetchMessagesFn: func(context.Context, string, int64, *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
				return &gmproto.ListMessagesResponse{}, nil
			},
		}
		msg := Message{ID: "missing", ConversationID: "c1", Time: msgTime}
		if _, err := c.DownloadMessageMedia(context.Background(), msg, 0, Media{}); err == nil || !strings.Contains(err.Error(), "no download key") {
			t.Fatalf("got err=%v; want no download key", err)
		}
	})

	t.Run("timeout_waiting_for_phone", func(t *testing.T) {
		c := &Client{
			log:          zerolog.Nop(),
			fatal:        make(chan error, 4),
			mediaWaiters: map[string][]chan *gmproto.Message{},
			getFullSizeImageFn: func(context.Context, string, string) (*gmproto.GetFullSizeImageResponse, error) {
				return &gmproto.GetFullSizeImageResponse{}, nil
			},
			fetchMessagesFn: func(context.Context, string, int64, *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
				return &gmproto.ListMessagesResponse{}, nil
			},
		}
		msg := Message{ID: "slow", ConversationID: "c1", Time: msgTime}
		if _, err := c.DownloadMessageMedia(context.Background(), msg, 0, Media{PartID: "part-slow"}); !errors.Is(err, ErrNoResponse) {
			t.Fatalf("got err=%v; want ErrNoResponse", err)
		}
	})
}

func TestClientConversationsIncludesSpamFolder(t *testing.T) {
	var requested []gmproto.ListConversationsRequest_Folder
	c := &Client{
		log:   zerolog.Nop(),
		fatal: make(chan error, 4),
		listConvsFn: func(_ context.Context, req *gmproto.ListConversationsRequest) (*gmproto.ListConversationsResponse, error) {
			requested = append(requested, req.Folder)
			switch req.Folder {
			case gmproto.ListConversationsRequest_INBOX:
				return &gmproto.ListConversationsResponse{
					Conversations: []*gmproto.Conversation{{ConversationID: "c-in", Name: "Inbox Chat"}},
				}, nil
			case gmproto.ListConversationsRequest_ARCHIVE:
				return &gmproto.ListConversationsResponse{
					Conversations: []*gmproto.Conversation{{ConversationID: "c-ar", Name: "Archive Chat"}},
				}, nil
			case gmproto.ListConversationsRequest_SPAM_BLOCKED:
				return &gmproto.ListConversationsResponse{
					Conversations: []*gmproto.Conversation{
						{ConversationID: "c-in", Name: "Duplicate"},
						{ConversationID: "c-sp", Name: "Spam Chat"},
					},
				}, nil
			default:
				return &gmproto.ListConversationsResponse{}, nil
			}
		},
	}
	convs, err := c.Conversations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(requested) != 3 ||
		requested[0] != gmproto.ListConversationsRequest_INBOX ||
		requested[1] != gmproto.ListConversationsRequest_ARCHIVE ||
		requested[2] != gmproto.ListConversationsRequest_SPAM_BLOCKED {
		t.Fatalf("folders requested = %v", requested)
	}
	if len(convs) != 3 || convs[0].Folder != "inbox" || convs[1].Folder != "archive" || convs[2].Folder != "spam" || convs[2].ID != "c-sp" {
		t.Fatalf("convs = %+v", convs)
	}
}

func TestHandleEventAccountChange(t *testing.T) {
	t.Run("qr_session_enabled_triggers_switched_to_google", func(t *testing.T) {
		qrAuth := libgm.NewAuthData()
		c := &Client{auth: qrAuth, log: zerolog.Nop(), fatal: make(chan error, 4)}
		c.handleEvent(&events.AccountChange{
			AccountChangeOrSomethingEvent: &gmproto.AccountChangeOrSomethingEvent{Account: "user@example.com", Enabled: true},
			IsFake:                        false,
		})
		select {
		case err := <-c.fatal:
			if !errors.Is(err, ErrSwitchedToGoogle) {
				t.Fatalf("fatal = %v; want ErrSwitchedToGoogle", err)
			}
			if IsTransient(err) {
				t.Fatal("ErrSwitchedToGoogle must not be transient")
			}
		default:
			t.Fatal("expected ErrSwitchedToGoogle on fatal channel")
		}
	})

	t.Run("fake_or_disabled_or_google_session_ignored", func(t *testing.T) {
		qrAuth := libgm.NewAuthData()
		cQR := &Client{auth: qrAuth, log: zerolog.Nop(), fatal: make(chan error, 4)}
		cQR.handleEvent(&events.AccountChange{
			AccountChangeOrSomethingEvent: &gmproto.AccountChangeOrSomethingEvent{Enabled: true},
			IsFake:                        true,
		})
		cQR.handleEvent(&events.AccountChange{
			AccountChangeOrSomethingEvent: &gmproto.AccountChangeOrSomethingEvent{Enabled: false},
			IsFake:                        false,
		})
		select {
		case err := <-cQR.fatal:
			t.Fatalf("unexpected fatal error on QR session: %v", err)
		default:
		}

		googleAuth := libgm.NewAuthData()
		googleAuth.DestRegID[0] = 1
		cGoogle := &Client{auth: googleAuth, log: zerolog.Nop(), fatal: make(chan error, 4)}
		cGoogle.handleEvent(&events.AccountChange{
			AccountChangeOrSomethingEvent: &gmproto.AccountChangeOrSomethingEvent{Enabled: true},
			IsFake:                        false,
		})
		select {
		case err := <-cGoogle.fatal:
			t.Fatalf("unexpected fatal error on Google session: %v", err)
		default:
		}
	})
}

func TestClassifyFetchConfigErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"deadline_exceeded", fmt.Errorf("wrapped: %w", context.DeadlineExceeded), ErrNetwork},
		{"net_error", &net.OpError{Op: "dial", Err: errors.New("refused")}, ErrNetwork},
		{"http_500", events.HTTPError{Action: "config", Resp: &http.Response{StatusCode: http.StatusInternalServerError}}, ErrNetwork},
		{"http_503", events.HTTPError{Action: "config", Resp: &http.Response{StatusCode: http.StatusServiceUnavailable}}, ErrNetwork},
		{"http_429", events.HTTPError{Action: "config", Resp: &http.Response{StatusCode: http.StatusTooManyRequests}}, ErrNetwork},
		{"http_401", events.HTTPError{Action: "config", Resp: &http.Response{StatusCode: http.StatusUnauthorized}}, ErrSignInRejected},
		{"http_403", events.HTTPError{Action: "config", Resp: &http.Response{StatusCode: http.StatusForbidden}}, ErrSignInRejected},
		{"other", errors.New("unexpected"), ErrSignInRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyFetchConfigErr(tc.err); !errors.Is(got, tc.want) {
				t.Fatalf("classifyFetchConfigErr(%v) = %v; want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestGaiaPairingRetryAndErrorClassification(t *testing.T) {
	t.Run("retries_multiple_devices_up_to_attempt_2", func(t *testing.T) {
		var attempts []int
		disconnects := 0
		emoji, _, cancel, err := startGaiaPairingWithRetry(
			context.Background(),
			zerolog.Nop(),
			func(_ context.Context, _ context.Context, attempt int) (string, *libgm.PairingSession, error) {
				attempts = append(attempts, attempt)
				if attempt < 2 {
					return "", nil, fmt.Errorf("%w (%w)", libgm.ErrPairingInitTimeout, libgm.ErrHadMultipleDevices)
				}
				return "🐙", nil, nil
			},
			func() { disconnects++ },
		)
		defer cancel()
		if err != nil || emoji != "🐙" || disconnects != 2 || len(attempts) != 3 || attempts[0] != 0 || attempts[1] != 1 || attempts[2] != 2 {
			t.Fatalf("got emoji=%q err=%v attempts=%v disconnects=%d", emoji, err, attempts, disconnects)
		}
	})

	t.Run("stops_after_2_retries_and_classifies_errors", func(t *testing.T) {
		var attempts []int
		_, _, cancel, err := startGaiaPairingWithRetry(
			context.Background(),
			zerolog.Nop(),
			func(_ context.Context, _ context.Context, attempt int) (string, *libgm.PairingSession, error) {
				attempts = append(attempts, attempt)
				return "", nil, fmt.Errorf("%w (%w)", libgm.ErrPairingInitTimeout, libgm.ErrHadMultipleDevices)
			},
			func() {},
		)
		defer cancel()
		if len(attempts) != 3 || !errors.Is(err, libgm.ErrHadMultipleDevices) {
			t.Fatalf("attempts=%v err=%v", attempts, err)
		}
		if msg := classifyGaiaStartErr("alice@example.com", err).Error(); !strings.Contains(msg, "multiple phones") {
			t.Fatalf("ErrHadMultipleDevices msg = %q", msg)
		}

		// ErrPhoneInactive is wrapped with ErrPairingInitTimeout by libgm and must still get the inactive message.
		inactiveErr := fmt.Errorf("%w (%w)", libgm.ErrPairingInitTimeout, libgm.ErrPhoneInactive)
		if msg := classifyGaiaStartErr("alice@example.com", inactiveErr).Error(); !strings.Contains(msg, "hasn't been active") {
			t.Fatalf("ErrPhoneInactive msg = %q", msg)
		}
		if msg := classifyGaiaStartErr("alice@example.com", libgm.ErrPhoneNotFound).Error(); !strings.Contains(msg, "couldn't find your phone") {
			t.Fatalf("ErrPhoneNotFound msg = %q", msg)
		}
		if msg := classifyGaiaStartErr("alice@example.com", events.ErrCallerNoPermission).Error(); !strings.Contains(msg, "Google didn't allow pairing") {
			t.Fatalf("ErrCallerNoPermission msg = %q", msg)
		}
		if msg := classifyGaiaFinishErr("alice@example.com", events.ErrCallerNoPermission).Error(); !strings.Contains(msg, "Google didn't allow pairing") {
			t.Fatalf("Finish ErrCallerNoPermission msg = %q", msg)
		}
	})
}
