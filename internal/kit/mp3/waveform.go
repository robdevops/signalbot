package mp3

import "math"

// Waveform is b's loudness as n samples, 0 to 255, each spread evenly
// over the clip, fewer where it has fewer granules (at least one, or none
// for a clip Scan fails on). It is read without decoding, from each Layer
// III granule's side information (level): its global_gain, the step its
// audio is quantised with, larger where it is louder, and its big_values,
// how many of its lines are coded. It is an estimate, which orders loud
// and quiet, not their difference in dB. A sample is the loudest of its
// granules, each the loudest of its channels; a granule with no audio
// coded (part2_3_length 0) is silence. The samples are spread between the
// clip's quietest sample, 0, and its loudest, 255; silence is 0, and a
// clip of one level is 255 where it isn't silent.
func Waveform(b []byte, n int) []byte {
	var levels []int // a granule's level, or -1 for silence
	for _, h := range frames(b) {
		levels = append(levels, granules(b, h)...)
	}
	n = min(n, len(levels))
	if n < 1 {
		return nil
	}
	buckets := make([]int, n)
	for i := range buckets {
		buckets[i] = -1
		for _, l := range levels[i*len(levels)/n : (i+1)*len(levels)/n] {
			buckets[i] = max(buckets[i], l)
		}
	}
	floor, peak := math.MaxInt, -1
	for _, v := range buckets {
		if v >= 0 {
			floor, peak = min(floor, v), max(peak, v)
		}
	}
	out := make([]byte, n)
	for i, v := range buckets {
		switch {
		case v < 0:
		case peak == floor:
			out[i] = 255
		default:
			out[i] = byte((v - floor) * 255 / (peak - floor))
		}
	}
	return out
}

// granules is each of h's granules' level: the largest of its channels',
// or -1 if none of them has any audio coded.
func granules(b []byte, h header) []int {
	nch := 2
	if h.mono {
		nch = 1
	}
	side := b[h.off+h.data() : min(h.off+h.data()+h.sideInfo(), h.off+h.size)]
	if len(side) < h.sideInfo() {
		return nil
	}
	// where the first granule's first channel starts, and how long each is,
	// in bits
	base, each := 8, 63
	switch {
	case h.version == 1 && h.mono:
		base, each = 9+5+4, 59
	case h.version == 1:
		base, each = 9+3+8, 59
	case h.mono:
		base++
	default:
		base += 2
	}
	out := make([]int, h.granules())
	for g := range out {
		out[g] = -1
		for c := range nch {
			at := base + (g*nch+c)*each
			if bits(side, at, 12) > 0 { // part2_3_length
				out[g] = max(out[g], level(bits(side, at+21, 8), bits(side, at+12, 9))) // global_gain, big_values
			}
		}
	}
	return out
}

// level is a granule channel's loudness, in quarter steps, from its
// global_gain and big_values: the gain alone can read a quiet pure tone,
// coded finely in few lines, louder than a loud one coded coarsely in
// many, so each doubling of the lines coded adds 8 steps (12 dB).
func level(gain, bigValues int) int {
	return 4*gain + int(math.Round(32*math.Log2(float64(bigValues+1))))
}

// bits is the n bits of b from bit at, most significant first.
func bits(b []byte, at, n int) int {
	v := 0
	for i := at; i < at+n; i++ {
		v = v<<1 | int(b[i/8]>>(7-i%8))&1
	}
	return v
}
