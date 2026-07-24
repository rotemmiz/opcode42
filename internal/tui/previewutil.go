package tui

// previewutil.go — plan 08i: shared decode / resize / excerpt helpers for
// peek, lightbox, and hardened inline images. No new deps; nearest-neighbor
// resize is enough for terminal thumbs.

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"  // register GIF decoder for peek/lightbox thumbs
	_ "image/jpeg" // register JPEG decoder for peek/lightbox thumbs
	_ "image/png"  // register PNG decoder for peek/lightbox thumbs
	"strings"
	"unicode/utf8"
)

// Hard caps (plan 08i §B1).
const (
	previewMaxTextBytes = 64 * 1024
	previewMaxTextLines = 200
	previewMaxImgPx     = 480 // longest edge after downscale
	previewMaxDecodePx  = 8192 * 8192
	inlineImageMaxRows  = 12 // stream inline graphic row budget
)

// excerptText truncates s to the preview text caps, appending a truncation
// marker when content was cut.
func excerptText(s string) string {
	if len(s) > previewMaxTextBytes {
		s = s[:previewMaxTextBytes]
		// Avoid splitting a UTF-8 rune.
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
		s += "\n… truncated"
	}
	lines := strings.Split(s, "\n")
	if len(lines) > previewMaxTextLines {
		lines = append(lines[:previewMaxTextLines], "… truncated")
		s = strings.Join(lines, "\n")
	}
	return s
}

// decodeImageBytes decodes PNG/JPEG/GIF and rejects absurd dimensions
// (decompress-bomb guard).
func decodeImageBytes(data []byte) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("empty image")
	}
	if int64(cfg.Width)*int64(cfg.Height) > previewMaxDecodePx {
		return nil, fmt.Errorf("image too large: %dx%d", cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, err
}

// downscaleImage fits img inside maxEdge×maxEdge (longest edge). No-op when
// already small enough. Nearest-neighbor — fine for terminal thumbs.
func downscaleImage(img image.Image, maxEdge int) image.Image {
	if img == nil || maxEdge <= 0 {
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxEdge && h <= maxEdge {
		return img
	}
	scale := float64(maxEdge) / float64(w)
	if h > w {
		scale = float64(maxEdge) / float64(h)
	}
	nw := int(float64(w) * scale)
	nh := int(float64(h) * scale)
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	dst := image.NewNRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		sy := b.Min.Y + y*h/nh
		for x := 0; x < nw; x++ {
			sx := b.Min.X + x*w/nw
			dst.Set(x, y, img.At(sx, sy))
		}
	}
	return dst
}

// imageRowBudget estimates how many terminal rows an image will consume when
// rendered at roughly 1 cell ≈ 8px tall (conservative). Caps at inlineImageMaxRows.
func imageRowBudget(img image.Image) int {
	if img == nil {
		return 1
	}
	h := img.Bounds().Dy()
	rows := (h + 7) / 8
	if rows < 1 {
		rows = 1
	}
	if rows > inlineImageMaxRows {
		return inlineImageMaxRows
	}
	return rows
}

// flattenOpaque copies img onto an opaque NRGBA (drops alpha for sixel).
func flattenOpaque(img image.Image) *image.NRGBA {
	b := img.Bounds()
	dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: color.NRGBA{R: 0, G: 0, B: 0, A: 255}}, image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), img, b.Min, draw.Over)
	return dst
}
