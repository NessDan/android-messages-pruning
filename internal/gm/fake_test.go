package gm

import (
	"context"
	"testing"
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
