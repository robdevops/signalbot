package addon

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"slices"
	"strings"
)

// maxHashPixels is the largest picture PictureHash reads.
const maxHashPixels = 1 << 25

// PictureHash names what a PNG shows, for a StickerSet: the SHA-256, in
// hex, of its size as "WIDTHxHEIGHT\n" and its pixels, row by row, 4 bytes
// each (red, green, blue, alpha, not premultiplied; all zero where nothing
// shows). Two files that hold the same pixels, such as an app's for Android
// and for iPhone, have the same hash however each was compressed.
func PictureHash(data []byte) (string, error) {
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxHashPixels {
		return "", errors.New("the picture is too large")
	}
	m, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	b := m.Bounds()
	h := sha256.New()
	fmt.Fprintf(h, "%dx%d\n", b.Dx(), b.Dy())
	row := make([]byte, 0, 4*b.Dx())
	straight, _ := m.(*image.NRGBA)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		row = row[:0]
		for x := b.Min.X; x < b.Max.X; x++ {
			var c color.NRGBA
			if straight != nil {
				c = straight.NRGBAAt(x, y)
			} else {
				c = color.NRGBAModel.Convert(m.At(x, y)).(color.NRGBA)
			}
			if c.A == 0 {
				c = color.NRGBA{}
			}
			row = append(row, c.R, c.G, c.B, c.A)
		}
		h.Write(row)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// StickerSetID names a set by the PictureHash of each picture in it, in any
// order: the SHA-256, in hex, of the hashes sorted, a newline after each.
func StickerSetID(hashes []string) string {
	sorted := slices.Sorted(slices.Values(hashes))
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n") + "\n"))
	return hex.EncodeToString(sum[:])
}
