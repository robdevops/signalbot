package slack

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/jfreymuth/oggvorbis"

	"github.com/robdevops/signalbot/internal/kit/ogg"
)

const (
	wavHead = 44              // the size of a WAV file's header
	wavMost = 2 * time.Minute // the longest clip made one, about 11 MB
	maxRate = 192000          // the most samples a second: the clip's header is an addon's, and memory is set aside by it
)

// wav is the Ogg Vorbis clip b as a WAV file of 16-bit sound, its channels
// averaged into one: Slack's phone apps play that in place, and hand Ogg to
// another app.
func wav(b []byte) (out []byte, err error) {
	defer func() { // the decoder reads what an addon sent
		if p := recover(); p != nil {
			out, err = nil, fmt.Errorf("ogg: %v", p)
		}
	}()
	d, err := ogg.Duration(b)
	if err != nil {
		return nil, err
	}
	if d > wavMost {
		return nil, fmt.Errorf("ogg: a clip over %v", wavMost)
	}
	r, err := oggvorbis.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	rate, chans := r.SampleRate(), r.Channels()
	if rate < 1 || rate > maxRate || chans < 1 {
		return nil, fmt.Errorf("ogg: no sound: a rate of %d, %d channels", rate, chans)
	}
	most := wavHead + 2*int((wavMost+time.Second).Seconds())*rate // its pages may hold more than they say
	out = make([]byte, wavHead, wavHead+2*int(d.Seconds()*float64(rate)+1))
	for buf := make([]float32, 1024*chans); ; {
		n, err := r.Read(buf)
		for at := 0; at+chans <= n; at += chans {
			var sum float64
			for _, v := range buf[at : at+chans] {
				sum += float64(v)
			}
			v := max(-1, min(1, sum/float64(chans)))
			out = binary.LittleEndian.AppendUint16(out, uint16(int16(math.Round(v*math.MaxInt16))))
		}
		if len(out) > most {
			return nil, fmt.Errorf("ogg: a clip over %v", wavMost)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	h, le := out[:0], binary.LittleEndian
	h = le.AppendUint32(append(h, "RIFF"...), uint32(len(out)-8))
	h = le.AppendUint32(append(h, "WAVEfmt "...), 16)
	h = le.AppendUint16(le.AppendUint16(h, 1), 1) // plain samples, one channel
	h = le.AppendUint32(le.AppendUint32(h, uint32(rate)), uint32(2*rate))
	h = le.AppendUint16(le.AppendUint16(h, 2), 16) // bytes and bits a sample
	le.AppendUint32(append(h, "data"...), uint32(len(out)-wavHead))
	return out, nil
}
