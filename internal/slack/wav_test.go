package slack

import (
	_ "embed"
	"encoding/binary"
	"math"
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
