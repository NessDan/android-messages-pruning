package main

import (
	"fmt"
	"strings"

	"rsc.io/qr"
)

// qrToSVG encodes code as a crisp, self-contained SVG QR code with a 4-module quiet zone.
func qrToSVG(code string) string {
	if code == "" {
		return ""
	}
	q, err := qr.Encode(code, qr.L)
	if err != nil {
		return ""
	}
	const quiet = 4
	total := q.Size + 2*quiet
	var b strings.Builder
	b.Grow(total * total * 2)
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges">`, total, total)
	fmt.Fprintf(&b, `<rect width="%d" height="%d" fill="#ffffff"/>`, total, total)
	b.WriteString(`<g fill="#111111">`)
	for y := 0; y < q.Size; y++ {
		for x := 0; x < q.Size; {
			if !q.Black(x, y) {
				x++
				continue
			}
			runStart := x
			for x < q.Size && q.Black(x, y) {
				x++
			}
			fmt.Fprintf(&b, `<rect x="%d" y="%d" width="%d" height="1"/>`, runStart+quiet, y+quiet, x-runStart)
		}
	}
	b.WriteString(`</g></svg>`)
	return b.String()
}
