package img

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"

	"golang.org/x/image/draw"
)

// Backdrop is what a see-through picture is laid on where it can't be sent
// as a sticker: a dark grey, so light art drawn for a dark screen shows in
// a chat app of either theme.
var Backdrop = color.RGBA{0x33, 0x33, 0x33, 0xff}

// A sticker's longer side, exactly, and its most bytes, as Telegram has
// them for a still one.
const (
	stickerSide  = 512
	stickerBytes = 512 << 10
)

// Flatten is data, a PNG or WebP, laid on Backdrop, as a PNG; or data
// itself if nothing shows through it, or if it is another kind of image or
// one that can't be read or is too large to.
func Flatten(data []byte) []byte {
	fitting.Lock()
	defer fitting.Unlock()
	m, err := decodeStill(data)
	if err != nil {
		return data
	}
	if o, ok := m.(interface{ Opaque() bool }); ok && o.Opaque() {
		return data
	}
	dst := image.NewRGBA(image.Rect(0, 0, m.Bounds().Dx(), m.Bounds().Dy()))
	draw.Draw(dst, dst.Rect, image.NewUniform(Backdrop), image.Point{}, draw.Src)
	draw.Draw(dst, dst.Rect, m, m.Bounds().Min, draw.Over)
	var b bytes.Buffer
	if err := png.Encode(&b, dst); err != nil || b.Len() > sendLimit {
		return data
	}
	return b.Bytes()
}

// Sticker is data, a PNG or WebP, as a still sticker: a WebP, its longer
// side stickerSide pixels, what shows through it kept.
func Sticker(data []byte) ([]byte, error) { return sticker(data, false, stickerBytes) }

// SquareSticker is Sticker with see-through edges added to make it square,
// as Signal has a pack's stickers, each at most 300 KiB.
func SquareSticker(data []byte) ([]byte, error) { return sticker(data, true, 300<<10) }

func sticker(data []byte, square bool, most int) ([]byte, error) {
	fitting.Lock()
	defer fitting.Unlock()
	m, err := decodeStill(data)
	if err != nil {
		return nil, err
	}
	w, h := m.Bounds().Dx(), m.Bounds().Dy()
	long := max(w, h)
	w, h = max(w*stickerSide/long, 1), max(h*stickerSide/long, 1)
	at := image.Rect(0, 0, w, h)
	size := at
	if square {
		size = image.Rect(0, 0, stickerSide, stickerSide)
		at = at.Add(image.Pt((stickerSide-w)/2, (stickerSide-h)/2))
	}
	scaled := image.NewRGBA(size) // premultiplied, so no colour bleeds from what isn't seen
	draw.CatmullRom.Scale(scaled, at, m, m.Bounds(), draw.Src, nil)
	dst := image.NewNRGBA(scaled.Rect)
	draw.Draw(dst, dst.Rect, scaled, image.Point{}, draw.Src)
	out, err := webp(dst)
	if err == nil && len(out) > most {
		return nil, errors.New("too big for a sticker")
	}
	return out, err
}

// decodeStill is data, a PNG or WebP, decoded, if it isn't too large.
// fitting is held.
func decodeStill(data []byte) (image.Image, error) {
	if t := http.DetectContentType(data); t != "image/png" && t != "image/webp" {
		return nil, errors.New("not a PNG or WebP")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("unreadable image")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height)*bytesPerPixel(cfg.ColorModel) > decodeLimit {
		return nil, errors.New("image too large")
	}
	m, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("unreadable image")
	}
	return m, nil
}
