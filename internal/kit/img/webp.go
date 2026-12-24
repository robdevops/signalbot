package img

import (
	"cmp"
	"encoding/binary"
	"errors"
	"image"
	"math/bits"
	"slices"
)

// The Go libraries read WebP but don't write it. This writes the lossless
// kind (VP8L, RFC 9649) with a part of what the format offers: one
// predictor for the whole image, green taken from red and blue, and runs
// of one pixel. That suits art on a transparent background; what it leaves
// out only costs bytes.

const (
	predictor  = 12       // of the pixel from L, T and TL: L+T-TL, clamped
	greenCodes = 256 + 24 // green's code also holds the run lengths
	distLeft   = 1        // the symbol of the distance to the pixel to the left
	minRun     = 3
	maxRun     = 4096
	maxCode    = 15 // the bits of the longest code
	webpSide   = 1 << 14
)

// webp is m as a lossless WebP. The colour of a fully transparent pixel is
// not kept.
func webp(m *image.NRGBA) ([]byte, error) {
	w, h := m.Rect.Dx(), m.Rect.Dy()
	if w < 1 || h < 1 || w > webpSide || h > webpSide {
		return nil, errors.New("not a size WebP takes")
	}
	var b bitWriter
	b.put(0x2f, 8) // VP8L's signature
	b.put(w-1, 14)
	b.put(h-1, 14)
	b.put(1, 1) // it has alpha
	b.put(0, 3) // the format's version

	b.put(1, 1) // a transform follows:
	b.put(0, 2) // the predictor
	b.put(7, 3) // in blocks of 512 pixels a side
	b.put(0, 1) // whose modes, a small image, have no colour cache
	for _, v := range []int{predictor, 0, 0, 0, 0} {
		b.oneSymbol(v) // the only one of its code, so the modes take no bits
	}
	b.put(1, 1) // another transform:
	b.put(2, 2) // green taken from red and blue
	b.put(0, 1) // no more of them
	b.put(0, 1) // no colour cache
	b.put(0, 1) // one set of codes for the whole image

	px := residues(m)
	// each walks px as the image is written: a pixel, or a run of n that
	// repeat the one before.
	each := func(pixel func(p [4]byte), run func(n int)) {
		for i := 0; i < len(px); {
			n := 0
			for i > 0 && n < maxRun && i+n < len(px) && px[i+n] == px[i-1] {
				n++
			}
			if n < minRun {
				pixel(px[i])
				n = 1
			} else {
				run(n)
			}
			i += n
		}
	}
	green, red, blue, alpha := make([]int, greenCodes), make([]int, 256), make([]int, 256), make([]int, 256)
	each(func(p [4]byte) {
		red[p[0]]++
		green[p[1]]++
		blue[p[2]]++
		alpha[p[3]]++
	}, func(n int) {
		sym, _, _ := runCode(n)
		green[sym]++
	})
	cg, cr, cb, ca := b.code(green), b.code(red), b.code(blue), b.code(alpha)
	b.oneSymbol(distLeft)
	each(func(p [4]byte) {
		b.symbol(cg[p[1]])
		b.symbol(cr[p[0]])
		b.symbol(cb[p[2]])
		b.symbol(ca[p[3]])
	}, func(n int) {
		sym, extra, size := runCode(n)
		b.symbol(cg[sym])
		b.put(extra, size)
	})
	return riff(b.bytes()), nil
}

// riff is chunk, a VP8L image, as a WebP file.
func riff(chunk []byte) []byte {
	pad := len(chunk) & 1
	out := binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(12+len(chunk)+pad))
	out = binary.LittleEndian.AppendUint32(append(out, "WEBPVP8L"...), uint32(len(chunk)))
	return append(append(out, chunk...), make([]byte, pad)...)
}

// residues are m's pixels, red, green, blue and alpha, each less what the
// predictor makes of those before it, then with green taken from red and
// blue.
func residues(m *image.NRGBA) [][4]byte {
	w, h := m.Rect.Dx(), m.Rect.Dy()
	out := make([][4]byte, 0, w*h)
	above, row := make([][4]byte, w), make([][4]byte, w)
	for y := range h {
		for x := range w {
			p := [4]byte(m.Pix[y*m.Stride+4*x:])
			if p[3] == 0 {
				p = [4]byte{}
			}
			row[x] = p
			var guess [4]byte
			switch {
			case x == 0 && y == 0:
				guess[3] = 0xff
			case y == 0:
				guess = row[x-1]
			case x == 0:
				guess = above[0]
			default:
				for c := range guess {
					guess[c] = byte(min(max(int(row[x-1][c])+int(above[x][c])-int(above[x-1][c]), 0), 255))
				}
			}
			for c := range p {
				p[c] -= guess[c]
			}
			p[0] -= p[1]
			p[2] -= p[1]
			out = append(out, p)
		}
		above, row = row, above
	}
	return out
}

// runCode is a run of n pixels as green's symbol for it, and the extra
// bits that follow, size of them.
func runCode(n int) (sym, extra, size int) {
	n--
	if n < 4 {
		return 256 + n, 0, 0
	}
	size = bits.Len(uint(n)) - 2
	return 256 + 2*size + n>>size, n & (1<<size - 1), size
}

// bitWriter packs bits, the least significant first.
type bitWriter struct {
	out  []byte
	acc  uint64
	held int
}

func (b *bitWriter) put(v, n int) {
	b.acc |= uint64(v) << b.held
	for b.held += n; b.held >= 8; b.held -= 8 {
		b.out = append(b.out, byte(b.acc))
		b.acc >>= 8
	}
}

func (b *bitWriter) bytes() []byte {
	if b.held > 0 {
		b.put(0, 8-b.held)
	}
	return b.out
}

// huffCode is a symbol's code, its bits in the order they are written.
type huffCode struct{ bits, len int }

func (b *bitWriter) symbol(c huffCode) { b.put(c.bits, c.len) }

// oneSymbol writes a code whose one symbol is v, under 256, which then
// takes no bits.
func (b *bitWriter) oneSymbol(v int) {
	b.put(1, 1) // a simple code
	b.put(0, 1) // of one symbol
	b.put(1, 1) // given in 8 bits
	b.put(v, 8)
}

// code writes the code for symbols used as often as freq says, one of them
// under 256 at least, and returns it.
func (b *bitWriter) code(freq []int) []huffCode {
	used, last := 0, 0
	for s, n := range freq {
		if n > 0 {
			used, last = used+1, s
		}
	}
	if used == 1 {
		b.oneSymbol(last)
		return make([]huffCode, len(freq))
	}
	lens := codeLengths(freq, maxCode)
	// The lengths are written in a code of their own, whose lengths go
	// first, in the format's order.
	lfreq := make([]int, 19)
	for _, n := range lens {
		lfreq[n]++
	}
	if len(slices.DeleteFunc(slices.Clone(lfreq), func(n int) bool { return n == 0 })) == 1 {
		lfreq[0]++ // a code needs two symbols; no lengths but 0 can't be, as two symbols are used
	}
	llens := codeLengths(lfreq, 7)
	b.put(0, 1) // not a simple code
	b.put(19-4, 4)
	for _, s := range [19]int{17, 18, 0, 1, 2, 3, 4, 5, 16, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15} {
		b.put(llens[s], 3)
	}
	b.put(0, 1) // every symbol's length follows
	lcode := canonical(llens)
	for _, n := range lens {
		b.symbol(lcode[n])
	}
	return canonical(lens)
}

// codeLengths are the lengths of the Huffman code of symbols used as often
// as freq says, two of them at least, none over limit; 0 for one not used.
func codeLengths(freq []int, limit int) []int {
	type node struct{ n, sym, a, b int } // a leaf's sym, or -1 and its two nodes
	for floor := 1; ; floor *= 2 {       // rarer symbols count as floor, so none gets too long
		var nodes []node
		for s, n := range freq {
			if n > 0 {
				nodes = append(nodes, node{n: max(n, floor), sym: s})
			}
		}
		slices.SortStableFunc(nodes, func(x, y node) int { return cmp.Compare(x.n, y.n) })
		// Leaves, then the nodes made of them, are each in order: the
		// least two are at the head of either.
		leaves := len(nodes)
		leaf, made := 0, leaves
		least := func() int {
			if leaf < leaves && (made == len(nodes) || nodes[leaf].n <= nodes[made].n) {
				leaf++
				return leaf - 1
			}
			made++
			return made - 1
		}
		for range leaves - 1 {
			x, y := least(), least()
			nodes = append(nodes, node{n: nodes[x].n + nodes[y].n, sym: -1, a: x, b: y})
		}
		lens, depth, longest := make([]int, len(freq)), make([]int, len(nodes)), 0
		for i := len(nodes) - 1; i >= 0; i-- {
			if n := nodes[i]; n.sym < 0 {
				depth[n.a], depth[n.b] = depth[i]+1, depth[i]+1
			} else {
				lens[n.sym], longest = depth[i], max(longest, depth[i])
			}
		}
		if longest <= limit {
			return lens
		}
	}
}

// canonical is the code its lengths give.
func canonical(lens []int) []huffCode {
	out, next := make([]huffCode, len(lens)), 0
	for n := 1; n <= maxCode; n++ {
		next <<= 1
		for s, l := range lens {
			if l == n {
				out[s] = huffCode{int(bits.Reverse32(uint32(next)) >> (32 - n)), n}
				next++
			}
		}
	}
	return out
}
