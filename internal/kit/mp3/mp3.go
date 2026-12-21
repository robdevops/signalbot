// Package mp3 reads an MP3 clip's length and loudness from its frames'
// headers and side information, without decoding any audio.
package mp3

import (
	"errors"
	"time"
)

// Info is what Scan finds in a clip.
type Info struct {
	Duration time.Duration // the audio's length, exact for VBR too
	Frames   int           // the audio frames counted
}

// minChain is how many valid frames in a row, each where the one before
// ends, mark the start of the audio: a lone sync pattern in other data
// isn't one.
const minChain = 3

// Scan walks b's MPEG-1, 2 or 2.5 Layer III frames, past an ID3v2 tag,
// and adds up their samples: 1152 a frame for MPEG-1, 576 for 2 and 2.5,
// over the frame's sample rate. A bad header (or a free-format frame,
// whose length its header doesn't give) starts a search for the next run
// of minChain frames; a frame cut short at the end isn't counted, nor is a
// Xing, Info or VBRI frame, which holds no audio. It fails where it finds
// no run of frames.
func Scan(b []byte) (Info, error) {
	fs := frames(b)
	if len(fs) == 0 {
		return Info{}, errors.New("mp3: no audio frames")
	}
	var secs float64
	for _, f := range fs {
		secs += float64(f.samples()) / float64(f.rate)
	}
	return Info{Duration: time.Duration(secs * float64(time.Second)), Frames: len(fs)}, nil
}

// header is one frame's header, decoded.
type header struct {
	off     int // where the frame starts in the clip
	size    int // its length in bytes, header included
	version int // 1, 2 or 25 (MPEG-2.5)
	rate    int // samples a second
	mono    bool
	crc     bool // a 16-bit CRC follows the header
}

// samples is how many samples a frame holds a channel.
func (h header) samples() int {
	if h.version == 1 {
		return 1152
	}
	return 576
}

// granules is how many granules a frame holds: two for MPEG-1, one else.
func (h header) granules() int {
	if h.version == 1 {
		return 2
	}
	return 1
}

// sideInfo is the length of a frame's Layer III side information.
func (h header) sideInfo() int {
	switch {
	case h.version == 1 && h.mono:
		return 17
	case h.version == 1:
		return 32
	case h.mono:
		return 9
	default:
		return 17
	}
}

// data is where a frame's side information starts, from the frame's start.
func (h header) data() int {
	if h.crc {
		return 6
	}
	return 4
}

// same reports whether g can follow h in one stream: the same version and
// sample rate.
func (h header) same(g header) bool { return h.version == g.version && h.rate == g.rate }

var (
	bitrates1 = [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	bitrates2 = [16]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
	rates     = map[int][3]int{1: {44100, 48000, 32000}, 2: {22050, 24000, 16000}, 25: {11025, 12000, 8000}}
)

// parse decodes the Layer III frame header at b[off:], if one is there
// with a bitrate and sample rate it names.
func parse(b []byte, off int) (header, bool) {
	if off < 0 || off+4 > len(b) || b[off] != 0xFF || b[off+1]&0xE0 != 0xE0 {
		return header{}, false
	}
	h := header{off: off}
	switch (b[off+1] >> 3) & 3 {
	case 0:
		h.version = 25
	case 2:
		h.version = 2
	case 3:
		h.version = 1
	default:
		return header{}, false
	}
	if (b[off+1]>>1)&3 != 1 { // Layer III
		return header{}, false
	}
	h.crc = b[off+1]&1 == 0
	bi, ri := int(b[off+2]>>4), int((b[off+2]>>2)&3)
	if ri == 3 {
		return header{}, false
	}
	kbps := bitrates2[bi]
	if h.version == 1 {
		kbps = bitrates1[bi]
	}
	if kbps == 0 { // free format, or a bad index
		return header{}, false
	}
	h.rate = rates[h.version][ri]
	pad := int(b[off+2]>>1) & 1
	h.size = h.samples()/8*kbps*1000/h.rate + pad
	h.mono = b[off+3]>>6 == 3
	return h, true
}

// chain reports whether minChain frames in a row start at h, each like h.
func chain(b []byte, h header) bool {
	for range minChain - 1 {
		g, ok := parse(b, h.off+h.size)
		if !ok || !g.same(h) {
			return false
		}
		h = g
	}
	return h.off+h.size <= len(b)
}

// skipID3 is where the audio starts, past any ID3v2 tags (and a tag's
// footer, if its flags say it has one).
func skipID3(b []byte) int {
	off := 0
	for off+10 <= len(b) && string(b[off:off+3]) == "ID3" {
		sz := b[off+6 : off+10]
		if sz[0]|sz[1]|sz[2]|sz[3] >= 0x80 { // not syncsafe: not a tag
			break
		}
		n := 10 + (int(sz[0])<<21 | int(sz[1])<<14 | int(sz[2])<<7 | int(sz[3])) // the header, then the tag
		if b[off+5]&0x10 != 0 {
			n += 10
		}
		off += n
	}
	return off
}

// frames is b's audio frames, in order, each whole: those Scan counts.
func frames(b []byte) []header {
	var out []header
	var prev *header
	for off := skipID3(b); off+4 <= len(b); {
		h, ok := parse(b, off)
		if ok && prev != nil && !h.same(*prev) {
			ok = false
		}
		if ok && prev == nil && !chain(b, h) {
			ok = false
		}
		if !ok {
			prev = nil
			off++
			continue
		}
		if off+h.size > len(b) { // cut short at the end
			break
		}
		if len(out) > 0 || !tagFrame(b, h) {
			out = append(out, h)
		}
		prev = &h
		off += h.size
	}
	return out
}

// tagFrame reports whether h is a Xing, Info or VBRI frame, which an
// encoder puts first to describe the stream, holding no audio.
func tagFrame(b []byte, h header) bool {
	at := func(i int, tags ...string) bool {
		i += h.off
		for _, t := range tags {
			if i+len(t) <= h.off+h.size && string(b[i:i+len(t)]) == t {
				return true
			}
		}
		return false
	}
	return at(h.data()+h.sideInfo(), "Xing", "Info") || at(4+32, "VBRI")
}
