package addon

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

// The hash is of what a picture shows, not of how its file holds it, and
// what the schema says it is; a set's is the same in any order.
func TestPictureHash(t *testing.T) {
	straight, deep := image.NewNRGBA(image.Rect(0, 0, 3, 2)), image.NewNRGBA64(image.Rect(0, 0, 3, 2))
	straight.SetNRGBA(1, 1, color.NRGBA{10, 20, 30, 128})
	deep.SetNRGBA64(1, 1, color.NRGBA64{10 * 0x101, 20 * 0x101, 30 * 0x101, 128 * 0x101})
	straight.SetNRGBA(2, 0, color.NRGBA{9, 9, 9, 0}) // a colour nobody sees
	hash := func(m image.Image, level png.CompressionLevel) string {
		var b bytes.Buffer
		if err := (&png.Encoder{CompressionLevel: level}).Encode(&b, m); err != nil {
			t.Fatal(err)
		}
		h, err := PictureHash(b.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	a, b, c := hash(straight, png.BestCompression), hash(straight, png.NoCompression), hash(deep, png.DefaultCompression)
	const want = "5141e777c320fae83364c9b514a6da8b87e2a1ceae97ca71954a4a8efedc6fd6"
	if a != want || b != want || c != want {
		t.Errorf("hashes %s, %s and %s", a, b, c)
	}
	other := hash(image.NewNRGBA(image.Rect(0, 0, 2, 3)), png.DefaultCompression)
	if other == a || StickerSetID([]string{a, other}) != StickerSetID([]string{other, a}) || StickerSetID([]string{a}) == a {
		t.Error("another picture's hash, or a set's, is wrong")
	}
	if _, err := PictureHash([]byte("not a picture")); err == nil {
		t.Error("something else has a hash")
	}
}
