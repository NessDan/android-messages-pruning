package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

func TestLogLeavesOutRawPhoneData(t *testing.T) {
	var buf bytes.Buffer
	log := zerolog.New(redactWriter{&buf})
	log.Debug().Str("data", "KzE1NTUwMTAwMDAw").Msg("Got settings event")
	log.Debug().Any("evt", map[string]string{"number": "+15550100000"}).Msg("Gaia event")
	log.Debug().Str("message_action", "LIST_MESSAGES").Msg("Sending request to phone")
	out := buf.String()
	if strings.Contains(out, "KzE1NTUwMTAwMDAw") || strings.Contains(out, "+15550100000") {
		t.Fatalf("raw data reached the log:\n%s", out)
	}
	if strings.Count(out, "(removed)") != 2 || !strings.Contains(out, `"message":"Sending request to phone"`) ||
		strings.Count(out, "\n") != 3 {
		t.Fatalf("unexpected log:\n%s", out)
	}
}
