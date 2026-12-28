package slack

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"math"
	"strings"
	"testing"
)

// left is a second of a 440 Hz tone at 8 kHz, on the left channel alone.
//
//go:embed testdata/left.ogg
var left []byte

func TestWAV(t *testing.T) {
	w, err := wav(left)
	if err != nil {
		t.Fatal(err)
	}
	le := binary.LittleEndian
	if string(w[:4])+string(w[8:16])+string(w[36:40]) != "RIFFWAVEfmt data" || int(le.Uint32(w[4:])) != len(w)-8 || int(le.Uint32(w[40:])) != len(w)-wavHead {
		t.Fatalf("header %q", w[:wavHead])
	}
	if le.Uint16(w[22:]) != 1 || le.Uint32(w[24:]) != 8000 || le.Uint32(w[28:]) != 16000 || le.Uint16(w[34:]) != 16 {
		t.Fatalf("not mono 16-bit sound at 8 kHz: %v", w[20:36])
	}
	if n := (len(w) - wavHead) / 2; n < 7900 || n > 8200 {
		t.Fatalf("%d samples", n)
	}
	// the tone is there at half its loudness, the other channel being silent
	peak, turns, last := 0.0, 0, int16(1)
	for i := wavHead + 1000; i < len(w)-1000; i += 2 {
		v := int16(le.Uint16(w[i:]))
		peak = max(peak, math.Abs(float64(v))/math.MaxInt16)
		if v != 0 && (v < 0) != (last < 0) {
			turns++
			last = v
		}
	}
	if peak < 0.3 || peak > 0.45 || turns < 740 || turns > 830 {
		t.Fatalf("peak %.2f, %d turns", peak, turns)
	}
	for _, b := range [][]byte{nil, []byte("OggS"), left[:len(left)/8]} {
		if w, err := wav(b); err == nil && len(w) <= wavHead {
			t.Fatalf("%d bytes gave an empty clip", len(b))
		}
	}
	for i := 60; i < len(left); i += 97 { // damaged clips don't panic
		b := append([]byte(nil), left...)
		b[i] ^= 0x55
		wav(b)
	}
}

// A clip whose header claims a rate no sound has is refused, before a
// buffer for two minutes of it, a terabyte, ends the process.
func TestWAVRate(t *testing.T) {
	b := append([]byte(nil), left...)
	const rate = math.MaxInt32
	binary.LittleEndian.PutUint32(b[40:], rate)
	last := bytes.LastIndex(b, []byte("OggS"))
	binary.LittleEndian.PutUint64(b[last+6:], 119*rate)
	seal(b[:bytes.Index(b[1:], []byte("OggS"))+1])
	seal(b[last:])
	if w, err := wav(b); err == nil || !strings.Contains(err.Error(), "rate") {
		t.Fatalf("%d bytes, %v", len(w), err)
	}
}

// seal sets the checksum of an Ogg page, changed.
func seal(page []byte) {
	clear(page[22:26])
	var sum uint32
	for _, c := range page {
		sum ^= uint32(c) << 24
		for range 8 {
			if sum>>31 != 0 {
				sum = sum<<1 ^ 0x04c11db7
			} else {
				sum <<= 1
			}
		}
	}
	binary.LittleEndian.PutUint32(page[22:], sum)
}
