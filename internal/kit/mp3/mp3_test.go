package mp3

import (
	"bytes"
	"testing"
	"time"
)

// spec is a made-up frame: its MPEG version (1, 2 or 25), bitrate and
// sample rate indexes, channels, CRC, and each granule's global_gain by
// channel, -1 for a granule with no audio coded, and its big_values (the
// lines coded), 0 where lines doesn't say.
type spec struct {
	version, bitrate, rate int
	mono, crc, pad         bool
	gains, lines           [][]int
}

// frame builds f's bytes: a Layer III header and side information, the
// rest zeros.
func frame(t *testing.T, f spec) []byte {
	t.Helper()
	vb := map[int]byte{1: 3, 2: 2, 25: 0}[f.version]
	b := []byte{0xFF, 0xE0 | vb<<3 | 1<<1, byte(f.bitrate<<4 | f.rate<<2), 0}
	if !f.crc {
		b[1] |= 1
	}
	if f.pad {
		b[2] |= 2
	}
	if f.mono {
		b[3] = 3 << 6
	}
	h, ok := parse(b, 0)
	if !ok {
		t.Fatalf("bad spec %+v", f)
	}
	b = append(b, make([]byte, h.size-4)...)
	side := b[h.data():]
	set := func(at, n, v int) {
		for i := range n {
			bit := at + i
			if v>>(n-1-i)&1 == 1 {
				side[bit/8] |= 0x80 >> (bit % 8)
			}
		}
	}
	nch := 2
	if f.mono {
		nch = 1
	}
	base, each := map[bool]int{true: 9 + 5 + 4, false: 9 + 3 + 8}[f.mono], 59
	if f.version != 1 {
		base, each = map[bool]int{true: 9, false: 10}[f.mono], 63
	}
	for g, chans := range f.gains[:min(len(f.gains), h.granules())] {
		for c, gain := range chans[:nch] {
			if gain >= 0 {
				at := base + (g*nch+c)*each
				set(at, 12, 100)
				set(at+21, 8, gain)
				if g < len(f.lines) {
					set(at+12, 9, f.lines[g][c])
				}
			}
		}
	}
	return b
}

// clip is n frames like f, each granule's gain gain(i) for frame i.
func clip(t *testing.T, f spec, n int, gain func(i int) int) []byte {
	var out []byte
	for i := range n {
		g := gain(i)
		f.gains = [][]int{{g, g}, {g, g}}
		out = append(out, frame(t, f)...)
	}
	return out
}

func flat(int) int { return 150 }

// dur is how long samples last at rate.
func dur(samples, rate int) time.Duration {
	return time.Duration(float64(samples) / float64(rate) * float64(time.Second))
}

// near reports whether d is within a microsecond of want.
func near(d, want time.Duration) bool { return (d - want).Abs() < time.Microsecond }

// MPEG-1 at 44.1 kHz: 1152 samples a frame, whatever its bitrate.
func TestScanCBRAndVBR(t *testing.T) {
	cbr := clip(t, spec{version: 1, bitrate: 9, rate: 0}, 100, flat) // 128 kbit/s
	info, err := Scan(cbr)
	if want := dur(100*1152, 44100); err != nil || info.Frames != 100 || !near(info.Duration, want) {
		t.Fatalf("CBR: %+v, %v, want %v", info, err, want)
	}
	var vbr []byte
	for i := range 60 {
		vbr = append(vbr, frame(t, spec{version: 1, bitrate: 1 + i%14, rate: 1, pad: i%3 == 0, mono: i%2 == 0, gains: [][]int{{120, 120}, {130, 130}}})...)
	}
	info, err = Scan(vbr)
	if want := dur(60*1152, 48000); err != nil || info.Frames != 60 || !near(info.Duration, want) {
		t.Fatalf("VBR: %+v, %v, want %v", info, err, want)
	}
}

// MPEG-2 and 2.5 frames hold 576 samples; a CRC moves the side information.
func TestScanMPEG2(t *testing.T) {
	b := clip(t, spec{version: 2, bitrate: 8, rate: 0, crc: true}, 50, flat) // 64 kbit/s, 22.05 kHz
	info, err := Scan(b)
	if want := dur(50*576, 22050); err != nil || info.Frames != 50 || !near(info.Duration, want) {
		t.Fatalf("MPEG-2: %+v, %v, want %v", info, err, want)
	}
	b = clip(t, spec{version: 25, bitrate: 4, rate: 2, mono: true}, 20, flat) // 32 kbit/s, 8 kHz
	info, err = Scan(b)
	if want := dur(20*576, 8000); err != nil || info.Frames != 20 || !near(info.Duration, want) {
		t.Fatalf("MPEG-2.5: %+v, %v, want %v", info, err, want)
	}
}

// An ID3v2 tag, footer and all, is skipped, even one holding a sync
// pattern; so is a Xing frame, and a tag at the end.
func TestScanSkipsTags(t *testing.T) {
	body := append([]byte{0xFF, 0xFB, 0x90, 0x00}, bytes.Repeat([]byte("x"), 196)...)
	tag := append([]byte{'I', 'D', '3', 4, 0, 0x10, 0, 0, 1, 0x48}, body...) // 200 bytes, then a footer
	tag = append(tag, "3DI\x04\x00\x10\x00\x00\x01\x48"...)
	xing := frame(t, spec{version: 1, bitrate: 9, rate: 0})
	copy(xing[4+32:], "Xing")
	b := append(append(tag, xing...), clip(t, spec{version: 1, bitrate: 9, rate: 0}, 10, flat)...)
	b = append(b, append([]byte("TAG"), make([]byte, 125)...)...)
	info, err := Scan(b)
	if err != nil || info.Frames != 10 {
		t.Fatalf("%+v, %v", info, err)
	}
}

// Data with no run of frames isn't an MP3, whatever sync patterns it holds.
func TestScanRejectsGarbage(t *testing.T) {
	one := frame(t, spec{version: 1, bitrate: 9, rate: 0})
	for name, b := range map[string][]byte{
		"empty":    nil,
		"text":     []byte("not audio at all, just words"),
		"syncs":    bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x00, 0x12}, 400),
		"one":      append(append([]byte("junk"), one...), "junk"...),
		"lone":     clip(t, spec{version: 1, bitrate: 9, rate: 0}, 5, flat)[:4],
		"free":     bytes.Repeat(append([]byte{0xFF, 0xFB, 0x00, 0x00}, make([]byte, 413)...), 5), // free format: no length
		"layer II": bytes.Repeat(append([]byte{0xFF, 0xFD, 0x90, 0x00}, make([]byte, 413)...), 5),
	} {
		if info, err := Scan(b); err == nil {
			t.Errorf("%s: %+v", name, info)
		}
		if w := Waveform(b, 10); w != nil {
			t.Errorf("%s: waveform %v", name, w)
		}
	}
}

// A frame cut short at the end isn't counted; garbage in the middle is
// skipped, the frames after it found again.
func TestScanTruncatedAndResync(t *testing.T) {
	b := clip(t, spec{version: 1, bitrate: 9, rate: 0}, 10, flat)
	if info, err := Scan(b[:len(b)-200]); err != nil || info.Frames != 9 {
		t.Fatalf("truncated: %+v, %v", info, err)
	}
	mid := append(append(slicesClone(b[:417*4]), "\xff\xfbgarbage"...), b[417*4:]...)
	if info, err := Scan(mid); err != nil || info.Frames != 10 {
		t.Fatalf("resync: %+v, %v", info, err)
	}
}

func slicesClone(b []byte) []byte { return append([]byte(nil), b...) }

// The waveform has one sample for each granule bucket, at most n, at least
// one; louder granules give larger samples, silence 0.
func TestWaveform(t *testing.T) {
	f := spec{version: 1, bitrate: 9, rate: 0}
	b := clip(t, f, 100, func(i int) int { // quiet, loud, silent, quieter
		switch {
		case i < 25:
			return 140
		case i < 50:
			return 200
		case i < 75:
			return -1
		default:
			return 120
		}
	})
	w := Waveform(b, 4)
	if len(w) != 4 || !(w[1] == 255 && w[0] > w[3] && w[3] == 0 && w[2] == 0 && w[0] > 0) {
		t.Fatalf("waveform %v", w)
	}
	if w := Waveform(b, 1000); len(w) != 200 { // two granules a frame
		t.Fatalf("%d samples of 200", len(w))
	}
	if w := Waveform(b, 0); w != nil {
		t.Fatalf("0 samples: %v", w)
	}
	// the louder channel counts, in stereo
	f.gains = [][]int{{100, 180}, {100, 180}}
	one := frame(t, f)
	f.gains = [][]int{{100, 100}, {100, 100}}
	two := frame(t, f)
	b = append(bytes.Repeat(one, 5), bytes.Repeat(two, 5)...)
	if w := Waveform(b, 2); len(w) != 2 || w[0] != 255 || w[1] != 0 {
		t.Fatalf("stereo %v", w)
	}
	// a pure tone coded finely in few lines is quieter than one coded
	// coarsely in many
	f.gains, f.lines = [][]int{{150, 150}, {150, 150}}, [][]int{{15, 15}, {15, 15}}
	quiet := frame(t, f)
	f.gains, f.lines = [][]int{{140, 140}, {140, 140}}, [][]int{{67, 67}, {67, 67}}
	loud := frame(t, f)
	f.lines = nil
	b = append(bytes.Repeat(quiet, 5), bytes.Repeat(loud, 5)...)
	if w := Waveform(b, 2); len(w) != 2 || w[0] != 0 || w[1] != 255 {
		t.Fatalf("lines coded %v", w)
	}
	// MPEG-2 mono, one granule a frame
	b = clip(t, spec{version: 2, bitrate: 8, rate: 0, mono: true}, 10, func(i int) int { return 100 + i*10 })
	w = Waveform(b, 10)
	for i := 1; i < len(w); i++ {
		if w[i] <= w[i-1] {
			t.Fatalf("MPEG-2 %v", w)
		}
	}
	if len(w) != 10 || w[0] != 0 || w[9] != 255 {
		t.Fatalf("MPEG-2 %v", w)
	}
	// one level throughout
	if w := Waveform(clip(t, spec{version: 1, bitrate: 9, rate: 0}, 10, flat), 5); !bytes.Equal(w, []byte{255, 255, 255, 255, 255}) {
		t.Fatalf("flat %v", w)
	}
}
