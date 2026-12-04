package fixtures

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
)

// captchaTilePNG renders one deterministic challenge tile.
//
// Each tile is a 100x100 RGB PNG: a background whose hue is a function of the
// index, plus a bright 20x20 marker block at a position that is also a function
// of the index. That gives a vision stub two independent, machine-checkable
// signals per tile while keeping the image a genuine PNG that a real decoder must
// handle — the point is to exercise the decode and shipping path, not to make the
// puzzle hard.
func captchaTilePNG(idx int) []byte {
	const size = 100
	img := image.NewRGBA(image.Rect(0, 0, size, size))

	// A muted background so the marker stays the only high-contrast feature.
	bg := color.RGBA{
		R: uint8(60 + (idx*13)%90),
		G: uint8(70 + (idx*29)%90),
		B: uint8(80 + (idx*47)%90),
		A: 255,
	}
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			img.SetRGBA(x, y, bg)
		}
	}

	// The marker: a bright square whose column and row are both derived from the
	// index, so position and colour together identify the tile.
	marker := color.RGBA{R: 250, G: 245, B: 90, A: 255}
	mx := 10 + (idx%3)*30
	my := 10 + (idx/3)*30
	for y := my; y < my+20 && y < size; y++ {
		for x := mx; x < mx+20 && x < size; x++ {
			img.SetRGBA(x, y, marker)
		}
	}

	var buf bytes.Buffer
	// Encode failure is impossible for an in-memory RGBA of fixed size; if it
	// somehow fails an empty body is a visible fixture bug, not a silent one.
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}
