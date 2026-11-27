package gm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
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
