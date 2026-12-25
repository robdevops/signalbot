package ogg

import (
	"encoding/binary"
	"slices"
	"testing"
	"time"
)

// file is an Ogg Vorbis file of 1,000 samples a second, a page of size
// bytes for each of sizes, half a second each, after its headers.
func file(sizes ...int) []byte {
	head := binary.LittleEndian.AppendUint32([]byte("\x01vorbis\x00\x00\x00\x00\x01"), 1000)
	b := add(nil, 0, append(head, make([]byte, 14)...))
	b = add(b, 0, make([]byte, 300))
	for i, n := range sizes {
		b = add(b, uint64(i+1)*500, make([]byte, n))
	}
	return b
}

func add(b []byte, end uint64, body []byte) []byte {
	b = append(b, "OggS\x00\x00"...)
	b = binary.LittleEndian.AppendUint64(b, end)
	b = append(b, make([]byte, 12)...)
	b = append(b, byte(len(body)/255+1))
	for n := len(body); ; n -= 255 {
		b = append(b, byte(min(n, 255)))
		if n < 255 {
			break
		}
	}
	return append(b, body...)
}

func TestOgg(t *testing.T) {
	b := file(100, 300, 200)
	if d, err := Duration(b); err != nil || d != 1500*time.Millisecond || !Is(b) {
		t.Errorf("%v, %v", d, err)
	}
	if w := Waveform(b, 6); !slices.Equal(w, []byte{0, 0, 255, 255, 128, 128}) {
		t.Errorf("waveform %v", w)
	}
	if w := Waveform(file(100, 100), 2); !slices.Equal(w, []byte{255, 255}) {
		t.Errorf("a clip of one level: %v", w)
	}
	for name, bad := range map[string][]byte{"nothing": nil, "an MP3": []byte("ID3"), "no sound": file(), "cut short": b[:60],
		"another kind": append([]byte("OggS\x00\x02"), make([]byte, 80)...)} {
		if d, err := Duration(bad); err == nil || Waveform(bad, 5) != nil {
			t.Errorf("%s: %v", name, d)
		}
	}
	for n := range b { // cut anywhere, it is read without a panic
		Waveform(b[:n], 3)
	}
}
