package scan

import (
	"testing"

	"github.com/NessDan/android-messages-pruning/internal/gm"
)

func TestEstimateSizesCalibratesFromThePhone(t *testing.T) {
	conv := &Conv{}
	add := func(mime string, size, w, h int64) {
		conv.Items = append(conv.Items, gm.Message{OnPhone: true,
			Media: []gm.Media{{MimeType: mime, Size: size, Width: w, Height: h}}})
	}
	for i := 0; i < 6; i++ {
		add("image/jpeg", 2_000_000, 2000, 2000) // 0.5 bytes per pixel on this phone
		add("video/mp4", 80_000_000, 1920, 1080)
	}
	add("image/jpeg", 0, 4000, 3000) // unknown: 12 MP * 0.5 = 6 MB
	add("video/mp4", 0, 1280, 720)   // unknown: this phone's typical video, 80 MB
	add("audio/mp4", 0, 0, 0)        // unknown, no samples: the default
	add("image/png", 0, 1000, 1000)  // no PNG samples: the default rate (0.5)
	inv := &Inventory{Convs: map[string]*Conv{"c": conv}}
	exact, est := EstimateSizes(inv)
	if exact != 12 || est != 4 {
		t.Fatalf("exact=%d estimated=%d", exact, est)
	}
	got := func(i int) gm.Media { return conv.Items[i].Media[0] }
	if m := got(12); m.Size != 6_000_000 || !m.Estimated {
		t.Fatalf("jpeg estimate %+v", m)
	}
	if m := got(13); m.Size != 80_000_000 || !m.Estimated {
		t.Fatalf("video estimate %+v", m)
	}
	if m := got(14); m.Size != 400_000 || !m.Estimated {
		t.Fatalf("audio default %+v", m)
	}
	if m := got(15); m.Size != 500_000 {
		t.Fatalf("png default rate %+v", m)
	}
	// Running it again keeps exact sizes exact and recomputes estimates.
	if exact, est = EstimateSizes(inv); exact != 12 || est != 4 || got(0).Estimated {
		t.Fatalf("second run: exact=%d estimated=%d", exact, est)
	}
}
