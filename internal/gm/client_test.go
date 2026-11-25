package gm

import (
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestSlowPhoneNotice(t *testing.T) {
	var said []string
	c := &Client{log: zerolog.Nop(), notice: func(msg string) { said = append(said, msg) }}
	slow, fast := 31*time.Second, 4*time.Second

	c.notePace(slow)
	c.notePace(slow)
	c.notePace(fast) // one quick answer means the phone is awake: start counting again
	c.notePace(slow)
	c.notePace(slow)
	if len(said) != 0 {
		t.Fatalf("spoke up too early: %q", said)
	}
	c.notePace(slow)
	if len(said) != 1 || !strings.Contains(said[0], "31s per request") || !strings.Contains(said[0], "open Google Messages") {
		t.Fatalf("want one notice about the slow phone, got %q", said)
	}
	for i := 0; i < 10; i++ {
		c.notePace(slow)
	}
	if len(said) != 1 {
		t.Fatalf("repeated the notice within %v: %q", slowNoticeEvery, said)
	}
	c.slowSaid.Store(time.Now().Add(-slowNoticeEvery).Unix()) // ten minutes later, still slow
	c.notePace(slow)
	c.notePace(slow)
	c.notePace(slow)
	if len(said) != 2 {
		t.Fatalf("want a reminder after %v, got %q", slowNoticeEvery, said)
	}
}
