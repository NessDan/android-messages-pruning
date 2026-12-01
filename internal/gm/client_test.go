package gm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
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
