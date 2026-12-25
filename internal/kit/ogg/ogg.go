// Package ogg reads an Ogg Vorbis clip's length and loudness from its
// pages' headers, without decoding any audio.
package ogg

import (
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"time"
)

const (
	pageHead = 27        // a page's header, before its table of lengths
	noSample = 1<<64 - 1 // the place of a page no packet ends in
)

// Is reports whether b is an Ogg file's.
func Is(b []byte) bool { return len(b) > pageHead && string(b[:4]) == "OggS" }

// page is a page of sound: by its end there are end samples, and it holds
// size bytes of them.
type page struct {
	end  uint64
	size int
}

// pages are b's pages of sound, up to one that is cut short, and its
// sample rate, 0 if b isn't Ogg Vorbis.
func pages(b []byte) (rate uint32, out []page) {
	if !Is(b) || len(b) < pageHead+1+16 || b[26] != 1 || string(b[28:35]) != "\x01vorbis" {
		return 0, nil
	}
	rate = binary.LittleEndian.Uint32(b[40:])
	size := 0
	for Is(b) {
		head := pageHead + int(b[26])
		if len(b) < head {
			break
		}
		body := 0
		for _, n := range b[pageHead:head] {
			body += int(n)
		}
		if len(b) < head+body {
			break
		}
		size += body
		switch end := binary.LittleEndian.Uint64(b[6:]); end {
		case noSample:
		case 0: // the headers'
			size = 0
		default:
			out = append(out, page{end, size})
			size = 0
		}
		b = b[head+body:]
	}
	return rate, out
}

// Duration is how long the Ogg Vorbis clip b plays, by the samples its last
// page says there are. It fails on another file, and one with no sound.
func Duration(b []byte) (time.Duration, error) {
	rate, ps := pages(b)
	if rate == 0 || len(ps) == 0 {
		return 0, errors.New("ogg: no Vorbis sound")
	}
	secs := float64(ps[len(ps)-1].end) / float64(rate)
	if secs > (24 * time.Hour).Seconds() {
		return 0, errors.New("ogg: a length that can't be right")
	}
	return time.Duration(secs * float64(time.Second)), nil
}

// Waveform is b's loudness as n samples, 0 to 255, each spread evenly over
// the clip; nil for a clip Duration fails on. It is an estimate: Vorbis
// spends more bytes where there is more to hear, so a sample is the bytes
// a second of the page it falls in, between the clip's least, 0, and most,
// 255. A clip of one level is 255 throughout.
func Waveform(b []byte, n int) []byte {
	if _, err := Duration(b); err != nil || n < 1 {
		return nil
	}
	_, ps := pages(b)
	levels := make([]float64, len(ps))
	var before uint64
	for i, p := range ps {
		if p.end > before {
			levels[i] = float64(p.size) / float64(p.end-before)
			before = p.end
		}
	}
	least, most := slices.Min(levels), slices.Max(levels)
	out := make([]byte, n)
	at := 0
	for i := range out {
		mid := (float64(i) + 0.5) / float64(n) * float64(ps[len(ps)-1].end)
		for at < len(ps)-1 && float64(ps[at].end) <= mid {
			at++
		}
		out[i] = 255
		if most > least {
			out[i] = byte(math.Round((levels[at] - least) * 255 / (most - least)))
		}
	}
	return out
}
