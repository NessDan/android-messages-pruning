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
