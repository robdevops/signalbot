package img

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// disc is a w by h picture of a shaded disc, soft at its edge, on nothing.
func disc(w, h int) *image.NRGBA {
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	r := min(w, h) / 2
	for y := range h {
		for x := range w {
			dx, dy := x-w/2, y-h/2
			if d := r*r - dx*dx - dy*dy; d > 0 {
				m.SetNRGBA(x, y, color.NRGBA{byte(200 + x%50), byte(150 + y%90), byte(x + y), byte(min(d/r*40, 255))})
			}
		}
	}
	return m
}

func pngOf(t *testing.T, m image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func decoded(t *testing.T, data []byte, format string) image.Image {
	t.Helper()
	m, f, err := image.Decode(bytes.NewReader(data))
	if err != nil || f != format {
		t.Fatalf("decoded as %q: %v", f, err)
	}
	return m
}

// A WebP written holds every pixel seen of the image, whatever its size and
// colours; WEBP_OUT names a folder to keep them in, for another decoder.
func TestWebP(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	fill := func(w, h int, at func(x, y int) color.NRGBA) *image.NRGBA {
		m := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := range h {
			for x := range w {
				m.SetNRGBA(x, y, at(x, y))
			}
		}
		return m
	}
	noise := func(int, int) color.NRGBA {
		return color.NRGBA{byte(r.Int()), byte(r.Int()), byte(r.Int()), byte(1 + r.IntN(255))}
	}
	skewed := func(int, int) color.NRGBA { // rare symbols, whose codes would be too long
		v := byte(1)
		for r.IntN(2) == 0 && v < 200 {
			v++
		}
		return color.NRGBA{v, v * v, v, 255}
	}
	for i, m := range []*image.NRGBA{
		disc(512, 512), disc(512, 77), disc(3, 512), fill(1, 1, noise), fill(2, 1, noise), fill(64, 64, noise), fill(700, 530, noise),
		fill(512, 512, skewed),
		fill(512, 512, func(int, int) color.NRGBA { return color.NRGBA{} }),
		fill(512, 300, func(int, int) color.NRGBA { return color.NRGBA{9, 8, 7, 255} }),
		fill(300, 200, func(x, y int) color.NRGBA { return color.NRGBA{byte(255 * (x % 2)), 0, 0, 255} }),
	} {
		data, err := webp(m)
		if err != nil {
			t.Fatal(err)
		}
		if dir := os.Getenv("WEBP_OUT"); dir != "" {
			os.WriteFile(filepath.Join(dir, strconv.Itoa(i)+".webp"), data, 0o600)
			os.WriteFile(filepath.Join(dir, strconv.Itoa(i)+".png"), pngOf(t, m), 0o600)
		}
		got := decoded(t, data, "webp")
		if got.Bounds() != m.Rect {
			t.Fatalf("image %d is %v, want %v", i, got.Bounds(), m.Rect)
		}
		for y := range m.Rect.Dy() {
			for x := range m.Rect.Dx() {
				w := m.NRGBAAt(x, y)
				if w.A == 0 {
					w = color.NRGBA{} // a colour not seen isn't kept
				}
				if g := color.NRGBAModel.Convert(got.At(x, y)); g != w {
					t.Fatalf("image %d at %d,%d: %v, want %v", i, x, y, g, w)
				}
			}
		}
	}
	if _, err := webp(image.NewNRGBA(image.Rect(0, 0, 0, 4))); err == nil {
		t.Error("an empty image was written")
	}
}

// Flatten lays a see-through picture on dark grey, and leaves any other
// data alone.
func TestFlatten(t *testing.T) {
	out := decoded(t, Flatten(pngOf(t, disc(90, 60))), "png")
	if c := color.NRGBAModel.Convert(out.At(0, 0)); c != (color.NRGBA{0x33, 0x33, 0x33, 0xff}) {
		t.Errorf("the background is %v", c)
	}
	if c := color.NRGBAModel.Convert(out.At(45, 30)).(color.NRGBA); c.A != 0xff || c != (color.NRGBA{245, 180, 75, 0xff}) {
		t.Errorf("the middle is %v", c)
	}
	if o, ok := out.(interface{ Opaque() bool }); !ok || !o.Opaque() || out.Bounds().Dx() != 90 || out.Bounds().Dy() != 60 {
		t.Errorf("flattened to %v", out.Bounds())
	}
	webpDisc, err := webp(disc(20, 20))
	if err != nil {
		t.Fatal(err)
	}
	if c := color.NRGBAModel.Convert(decoded(t, Flatten(webpDisc), "png").At(0, 0)); c != (color.NRGBA{0x33, 0x33, 0x33, 0xff}) {
		t.Errorf("a WebP's background is %v", c)
	}
	solid := image.NewGray(image.Rect(0, 0, 4, 4))
	for _, data := range [][]byte{pngOf(t, solid), []byte("GIF89a…"), []byte("\x89PNG\r\n\x1a\nxx"), nil} {
		if got := Flatten(data); !bytes.Equal(got, data) {
			t.Errorf("%q changed", data)
		}
	}
	old := decodeLimit
	decodeLimit = 100
	defer func() { decodeLimit = old }()
	if data := pngOf(t, disc(90, 60)); !bytes.Equal(Flatten(data), data) {
		t.Error("a picture over the limit was decoded")
	}
	// A palette picture takes a byte a pixel decoded, but four laid out.
	decodeLimit = 90 * 60
	if data := pngOf(t, image.NewPaletted(image.Rect(0, 0, 90, 60), color.Palette{color.NRGBA{}})); !bytes.Equal(Flatten(data), data) {
		t.Error("a palette picture was laid on a canvas over the limit")
	}
}

// Sticker's longer side is 512 pixels, whatever the picture's, and what
// shows through it still does.
func TestSticker(t *testing.T) {
	for _, c := range []struct{ w, h, wantW, wantH int }{{100, 100, 512, 512}, {1000, 500, 512, 256}, {300, 900, 170, 512}, {2000, 1, 512, 1}} {
		data, err := Sticker(pngOf(t, disc(c.w, c.h)))
		if err != nil {
			t.Fatal(err)
		}
		m := decoded(t, data, "webp")
		if m.Bounds().Dx() != c.wantW || m.Bounds().Dy() != c.wantH {
			t.Errorf("%dx%d became %v", c.w, c.h, m.Bounds())
		}
		if _, _, _, a := m.At(0, 0).RGBA(); a != 0 {
			t.Errorf("%dx%d: the corner's alpha is %d", c.w, c.h, a)
		}
		if _, _, _, a := m.At(c.wantW/2, c.wantH/2).RGBA(); c.h > 1 && a != 0xffff {
			t.Errorf("%dx%d: the middle's alpha is %d", c.w, c.h, a)
		}
	}
	noise := image.NewNRGBA(image.Rect(0, 0, 512, 512))
	r := rand.New(rand.NewPCG(1, 2))
	for i := range noise.Pix {
		noise.Pix[i] = byte(r.Int())
	}
	for _, data := range [][]byte{pngOf(t, noise), []byte("GIF89a…"), nil} {
		if _, err := Sticker(data); err == nil {
			t.Error("made a sticker of an image too big for one, or of none")
		}
	}
}
