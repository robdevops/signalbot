// Package mdstyle turns a reply's Markdown into plain text with each rune's
// styles, and links if kept, as chat networks that take styled text want:
// Signal's text styles, Telegram's entities. Offsets they need are UTF-16.
package mdstyle

import (
	"strings"
	"unicode"
)

// Style is a rune's text styles, as bits.
type Style uint8

// The styles.
const (
	Bold Style = 1 << iota
	Italic
	Strike
	Mono
	Spoiler
)

// Styles is every style, in bit order.
var Styles = [...]Style{Bold, Italic, Strike, Mono, Spoiler}

// delims are the inline markers, longest first, and their styles.
var delims = []struct {
	marker string
	style  Style
}{{"**", Bold}, {"__", Bold}, {"~~", Strike}, {"||", Spoiler}, {"*", Italic}, {"_", Italic}}

// Text is plain text with each rune's styles, and its links if kept.
type Text struct {
	Runes  []rune
	Styles []Style
	Links  []Link

	keepLinks bool // Parse's: links kept as Links
}

// Link is runes [Start, End) of a Text shown as a link to URL.
type Link struct {
	Start, End int
	URL        string
}

// Add appends rs, each with style st.
func (s *Text) Add(rs []rune, st Style) {
	s.Runes = append(s.Runes, rs...)
	for range rs {
		s.Styles = append(s.Styles, st)
	}
}

// Parse converts a reply's Markdown to plain text and styles. A fenced
// code block is its content in monospace, a "# Heading" its text in bold,
// and [text](url) its text kept as a Link if keepLinks, for a network that
// shows a link under its own text, else "text (url)"; lists, tables and
// quotes stay as written. Inline markers open and close only at word
// boundaries, an unmatched one stays literal, and nothing in code or a
// bare URL, nor a "_" in a file name (fileNames), is converted.
func Parse(md string, keepLinks bool) Text {
	s := Text{}
	s.keepLinks = keepLinks
	lines := strings.Split(md, "\n")
	for i := 0; i < len(lines); i++ {
		if i > 0 {
			s.Add([]rune{'\n'}, 0)
		}
		line := lines[i]
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			if end := fenceEnd(lines, i+1); end > 0 {
				s.Add([]rune(strings.Join(lines[i+1:end], "\n")), Mono)
				i = end
				continue
			}
		}
		if h := strings.TrimLeft(line, "#"); len(line)-len(h) <= 6 && h != line && strings.HasPrefix(h, " ") {
			s.line(strings.TrimSpace(h), Bold)
			continue
		}
		s.line(line, 0)
	}
	return s
}

// fenceEnd is the index of the line that closes a code block whose content
// starts at lines[from], or -1 if none does.
func fenceEnd(lines []string, from int) int {
	for i := from; i < len(lines); i++ {
		if t := strings.TrimSpace(lines[i]); strings.HasPrefix(t, "```") && strings.Trim(t, "`") == "" {
			return i
		}
	}
	return -1
}

// line adds a line, converted, with st as well.
func (s *Text) line(line string, st Style) {
	rs := []rune(line)
	s.inline(rs, fileNames(rs), st)
}

// inline adds a line's text, or part of it, converting its code spans,
// links and styled spans, with st as well. lit says which runes are no
// markers.
func (s *Text) inline(rs []rune, lit []bool, st Style) {
	for i := 0; i < len(rs); {
		i += s.span(rs, lit, i, st)
	}
}

// span adds the code span, link or styled span at rs[i], else the rune
// itself, and returns the runes it took.
func (s *Text) span(rs []rune, lit []bool, i int, st Style) int {
	switch rs[i] {
	case '`':
		n := repeats(rs, i)
		if end := codeEnd(rs, i+n, n); end >= 0 {
			s.Add(rs[i+n:end], st|Mono)
			return end + n - i
		}
		s.Add(rs[i:i+n], st) // unmatched, so literal
		return n
	case '[':
		if text, url, n := link(rs[i:]); n > 0 {
			switch {
			case string(text) == string(url):
				s.Add(url, st)
			case s.keepLinks:
				start := len(s.Runes)
				s.inline(text, lit[i+1:], st)
				s.Links = append(s.Links, Link{start, len(s.Runes), string(url)})
			default:
				s.inline(text, lit[i+1:], st)
				s.Add([]rune(" ("+string(url)+")"), st)
			}
			return n
		}
	case 'h', 'H':
		if n := bareURL(rs[i:]); n > 0 { // as it is, with any marker in it
			s.Add(rs[i:i+n], st)
			return n
		}
	}
	for _, d := range delims {
		c, n := rune(d.marker[0]), len(d.marker)
		if lit[i] || !opens(rs, i, c, n) {
			continue
		}
		if j := closes(rs, lit, i+n, c, n); j > 0 {
			s.inline(rs[i+n:j], lit[i+n:j], st|d.style)
			return j + n - i
		}
	}
	s.Add(rs[i:i+1], st)
	return 1
}

// repeats is how many times rs[i] repeats from i.
func repeats(rs []rune, i int) int {
	n := 1
	for i+n < len(rs) && rs[i+n] == rs[i] {
		n++
	}
	return n
}

// codeEnd is where a run of exactly n backticks starts at or after from,
// closing a code span, or -1.
func codeEnd(rs []rune, from, n int) int {
	for j := from; j < len(rs); j += repeats(rs, j) {
		if rs[j] == '`' && repeats(rs, j) == n {
			return j
		}
	}
	return -1
}

// link reads "[text](url)" at the start of rs, with a url without spaces,
// and returns the runes it took, or 0.
func link(rs []rune) (text, url []rune, n int) {
	k := 1
	for k < len(rs) && rs[k] != ']' {
		k++
	}
	if k < 2 || k+2 >= len(rs) || rs[k+1] != '(' || rs[k+2] == ')' {
		return nil, nil, 0
	}
	depth := 0 // a URL's own parentheses, as Wikipedia's have: the ) that closes the link is the first unbalanced one
	for m := k + 2; m < len(rs) && !unicode.IsSpace(rs[m]); m++ {
		switch {
		case rs[m] == '(':
			depth++
		case rs[m] == ')' && depth > 0:
			depth--
		case rs[m] == ')':
			u := rs[k+2 : m]
			if len(u) > 2 && u[0] == '<' && u[len(u)-1] == '>' { // [text](<url>): the URL without its brackets
				u = u[1 : len(u)-1]
			}
			return rs[1:k], u, m + 1
		}
	}
	return nil, nil, 0
}

// bareURL is the length of the http(s) URL at the start of rs, or 0. It
// ends at white space, a bracket it doesn't open, a character no URL has,
// full-width punctuation, a long dash or ellipsis, or a * or ~ after a
// letter that isn't ASCII, which styles the text after a URL with no space
// between.
func bareURL(rs []rune) int {
	if len(rs) == 0 || rs[0] != 'h' && rs[0] != 'H' {
		return 0
	}
	if head := strings.ToLower(string(rs[:min(len(rs), len("https://"))])); !strings.HasPrefix(head, "http://") && head != "https://" {
		return 0
	}
	depth := 0
	for i, r := range rs {
		switch {
		case unicode.IsSpace(r), strings.ContainsRune("<>\"`|，、。；：！？（）「」『』【】《》“”—…", r),
			(r == '*' || r == '~') && rs[i-1] > unicode.MaxASCII:
			return i
		case r == '(' || r == '[':
			depth++
		case (r == ')' || r == ']') && depth == 0:
			return i
		case r == ')' || r == ']':
			depth--
		}
	}
	return len(rs)
}

// fileNames says which runes of rs are a "_" in a file name with Han, kana
// or Hangul in it, whose "_" no word boundary keeps from being a marker, as
// it does in an ASCII name. Such text has no spaces, so a name is taken to
// start where the text before it can't be a name's; a "_" there may still
// be a marker around the name, as may one after its extension.
func fileNames(rs []rune) []bool {
	lit := make([]bool, len(rs))
	for i := 0; i < len(rs); {
		if n := bareURL(rs[i:]); n > 0 {
			i += n
			continue
		}
		if notInName(rs[i]) || rs[i] == '_' {
			i++
			continue
		}
		start, end, cjk := i, i, false // end is after the last extension
		for ; i < len(rs) && !notInName(rs[i]) && bareURL(rs[i:]) == 0; i++ {
			cjk = cjk || WordRune(rs[i]) && !spaced(rs[i])
			if n := extension(rs, i); n > 0 && cjk {
				end = i + n
			}
		}
		for j := start; j < end; j++ {
			lit[j] = rs[j] == '_'
		}
	}
	return lit
}

// notInName reports whether r ends a file name: white space, a character
// file systems reserve or Markdown uses, or a sentence's punctuation.
func notInName(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune("*~|`[]<>\":?!,;，、。；：！？…—「」『』“”", r)
}

// extension is the length of the file extension at rs[i], a dot and 1 to 5
// ASCII letters and digits, one a letter at least, or 0.
func extension(rs []rune, i int) int {
	if rs[i] != '.' || i == 0 || rs[i-1] == '.' {
		return 0
	}
	letter := false
	j := i + 1
	for ; j < len(rs) && rs[j] <= unicode.MaxASCII && rs[j] != '_' && WordRune(rs[j]); j++ {
		letter = letter || unicode.IsLetter(rs[j])
	}
	if !letter || j-i-1 > 5 || j < len(rs) && rs[j] != '_' && spaced(rs[j]) {
		return 0
	}
	return j - i
}

// opens reports whether n of c at rs[i] open a styled span: at the start
// of a word, followed by text.
func opens(rs []rune, i int, c rune, n int) bool {
	return rs[i] == c && repeats(rs, i) >= n && i+n < len(rs) && !unicode.IsSpace(rs[i+n]) && (i == 0 || !spaced(rs[i-1]))
}

// closes is where n of c close a span whose text starts at rs[from], at the
// end of a word, skipping code spans; -1 if nowhere. In a run of three,
// "**" closes at its end, so "***x***" is bold and italic. In a bare URL
// "_" is the URL's, and so is another marker if the URL goes on after it.
func closes(rs []rune, lit []bool, from int, c rune, n int) int {
	url := 0 // where the last bare URL ends, less the punctuation after it
	for j := from; j < len(rs); {
		if u := bareURL(rs[j:]); u > 0 && j >= url {
			for url = j + u; strings.ContainsRune(".,:;!?'*_~", rs[url-1]); {
				url--
			}
		}
		l := repeats(rs, j)
		switch {
		case rs[j] == '`':
			if end := codeEnd(rs, j+l, l); end >= 0 {
				l = end + l - j
			}
		case rs[j] == c && !lit[j] && (l == n || n == 2 && l == 3 && c != '~' && c != '|') && j > from &&
			!unicode.IsSpace(rs[j-1]) && (j+l == len(rs) || !spaced(rs[j+l])) &&
			(j >= url || c != '_' && !strings.ContainsRune("/.?&=", rs[j+l])):
			return j + l - n
		}
		j += l
	}
	return -1
}
