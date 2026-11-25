package gm

import (
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"google.golang.org/protobuf/encoding/protowire"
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

func TestUnknownFieldsShowNumbersButNotBytes(t *testing.T) {
	var b []byte
	b = protowire.AppendTag(b, 13, protowire.VarintType)
	b = protowire.AppendVarint(b, 42000)
	b = protowire.AppendTag(b, 20, protowire.BytesType)
	b = protowire.AppendBytes(b, []byte("secret text"))
	got := strings.Join(unknownFields(b), " ")
	if got != "13=42000 20=<12 bytes>" || strings.Contains(got, "secret") {
		t.Fatalf("unknownFields = %q", got)
	}
}
