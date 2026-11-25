package scan

import (
	"sort"
	"strings"
)

// Google Messages only reports the size of recent attachments. For the rest, msgprune
// estimates: photos from their pixel count (at the bytes-per-pixel rate measured on this
// phone's own recent photos of the same format), other kinds from the typical size of this
// phone's recent attachments of that kind. Defaults cover phones with too few samples.
var (
	defaultBytesPerPixel = map[string]float64{"jpeg": 0.30, "heic": 0.20, "png": 0.50, "gif": 0.30, "webp": 0.20, "other": 0.30}
	defaultSize          = map[string]float64{"image": 1.5e6, "video": 30e6, "audio": 400e3, "other": 1e6}
)

const minSamples = 5

func imageFormat(mime string) string {
	m := strings.ToLower(mime)
	for _, f := range []string{"jpeg", "jpg", "heic", "heif", "png", "gif", "webp"} {
		if strings.Contains(m, f) {
			switch f {
			case "jpg":
				return "jpeg"
			case "heif":
				return "heic"
			}
			return f
		}
	}
	return "other"
}

func median(xs []float64) float64 {
	sort.Float64s(xs)
	return xs[len(xs)/2]
}

// EstimateSizes fills in sizes the phone didn't report and returns how many attachments have an
// exact size and how many an estimate.
func EstimateSizes(inv *Inventory) (exact, estimated int) {
	bpp := map[string][]float64{}
	sizes := map[string][]float64{}
	for _, c := range inv.Convs {
		for _, m := range c.Items {
			for _, x := range m.Media {
				if x.Estimated || x.Size <= 0 {
					continue
				}
				cat := x.Category()
				sizes[cat] = append(sizes[cat], float64(x.Size))
				if cat == "image" && x.Width > 0 && x.Height > 0 {
					f := imageFormat(x.MimeType)
					bpp[f] = append(bpp[f], float64(x.Size)/float64(x.Width*x.Height))
				}
			}
		}
	}
	rate := map[string]float64{}
	for f, d := range defaultBytesPerPixel {
		rate[f] = d
		if len(bpp[f]) >= minSamples {
			rate[f] = median(bpp[f])
		}
	}
	typical := map[string]float64{}
	for cat, d := range defaultSize {
		typical[cat] = d
		if len(sizes[cat]) >= minSamples {
			typical[cat] = median(sizes[cat])
		}
	}
	for _, c := range inv.Convs {
		for i := range c.Items {
			media := c.Items[i].Media
			for j := range media {
				x := &media[j]
				if x.Size > 0 && !x.Estimated {
					exact++
					continue
				}
				cat := x.Category()
				est := typical[cat]
				if cat == "image" && x.Width > 0 && x.Height > 0 {
					est = float64(x.Width*x.Height) * rate[imageFormat(x.MimeType)]
				}
				x.Size, x.Estimated = int64(est), true
				estimated++
			}
		}
	}
	return exact, estimated
}
