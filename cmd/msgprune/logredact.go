package main

import (
	"bytes"
	"encoding/json"
	"io"
)

// redactedFields are fields libgm adds to some log lines with raw protocol data: a base64 payload
// ("data") or a whole event ("evt"). The settings event, for one, carries the phone's own number
// and carrier. msgprune.log is meant to be safe to look through and share, so they're removed.
var redactedFields = []string{"data", "evt"}

// redactWriter removes redactedFields from each JSON log line before writing it.
type redactWriter struct{ w io.Writer }

func (r redactWriter) Write(p []byte) (int, error) {
	if !bytes.Contains(p, []byte(`"data":`)) && !bytes.Contains(p, []byte(`"evt":`)) {
		return r.w.Write(p)
	}
	var rec map[string]any
	if err := json.Unmarshal(p, &rec); err != nil {
		return len(p), nil // can't tell what's in it: leave it out
	}
	for _, k := range redactedFields {
		if _, ok := rec[k]; ok {
			rec[k] = "(removed)"
		}
	}
	out, err := json.Marshal(rec)
	if err != nil {
		return len(p), nil
	}
	if _, err := r.w.Write(append(out, '\n')); err != nil {
		return 0, err
	}
	return len(p), nil
}
