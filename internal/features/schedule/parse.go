package schedule

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// quotes may open or close the scheduled text: straight, and the curly ones
// phones type.
const quotes = "\"“”„"

// maxText caps the scheduled text, in runes: Signal's limit for one message.
const maxText = 2000

// exampleLayout is how the example time the help and the errors show is
// written: the current time, ready to copy and edit.
const exampleLayout = "2006-01-02 15:04"

// request is a new schedule as the user wrote it.
type request struct {
	text  string
	at    stamp   // its first time as written; for a repeat, maybe past
	start string  // at, as it is saved
	every *repeat // how often it repeats; nil for a one-off
	group string  // the group's name as typed; "" for the DM
	pin   bool    // what it posts is pinned
	// tries are, where the word pin was taken from the group's name, the
	// readings to try first, in order, each a group's name and whether it
	// pins: so a group named "Pin", "Pin Club" or "Team Pin" is found.
	tries []groupTry
}

// groupTry is one reading of the words after the time: a group's name, and
// whether the schedule pins.
type groupTry struct {
	name string
	pin  bool
}

// howOften is the answer to an "every" that can't be read.
const howOften = "Say how often, like every day, every 3 days, every 2 months, every 20 minutes, every weekday or every tue-sat; " +
	"or as ISO 8601, like every P3D or every PT20M."

// parse reads `"<text>" <time> [every <repeat>] [pin] [group name]` (pin
// also after the group name), the time one
// word or a date and a time as two. It returns what is wrong, for the user,
// if it can't, showing example as a time.
func parse(args string, loc *time.Location, example string) (request, string) {
	var r request
	args = strings.TrimSpace(args)
	q, size := utf8.DecodeRuneInString(args)
	if !strings.ContainsRune(quotes, q) {
		return r, "Put the message in quotes, then the time: " + usage
	}
	body := args[size:]
	// The closing quote is the last one followed by a time, so the text
	// may hold quotes of its own. If none is, the last one that could be
	// a closing quote says what is wrong.
	problem := "The message needs a closing quote: " + usage
	seen := false
	for end := len(body); ; {
		j := strings.LastIndexAny(body[:end], quotes)
		if j < 0 {
			return r, problem
		}
		end = j
		_, qs := utf8.DecodeRuneInString(body[j:])
		rest := body[j+qs:]
		word, after := cutField(rest)
		dateOnly := false
		if isDate(word) { // a date and a time typed as two words
			if clock, rest := cutField(after); clock != "" && strings.Contains(clock, ":") {
				word, after = word+"T"+clock, rest
			} else {
				dateOnly = true
			}
		}
		if !dateOnly {
			word, after = withZone(word, after)
		}
		switch {
		case word == "" && !seen:
			seen, problem = true, "Add a time after the message, like "+example+"."
		case word == "" || !startsWithSpace(rest):
		case dateOnly:
			if !seen {
				_, clock, _ := strings.Cut(example, " ")
				seen, problem = true, "Add a time after the date, like "+word+" "+clock+"."
			}
		default:
			at, start, ok := parseTime(word, loc)
			if !ok {
				if !seen {
					seen, problem = true, timeProblem(word, example)
				}
				continue
			}
			r.text, r.at, r.start = strings.TrimSpace(body[:j]), at, start
			if word, rest := cutField(after); strings.EqualFold(word, "every") {
				rep, used, why := parseRepeat(strings.Fields(rest))
				switch {
				case why != "":
					return r, why
				case used == 0:
					return r, howOften
				}
				r.every = &rep
				for range used {
					_, rest = cutField(rest)
				}
				after = rest
			}
			whole := strings.TrimSpace(after)
			lead := ""
			if word, rest := cutField(after); strings.EqualFold(word, "pin") {
				r.pin, after = true, rest
				lead = strings.TrimSpace(rest)
			}
			r.group = strings.TrimSpace(after)
			trail := ""
			if name, ok := cutLastWord(whole, "pin"); ok { // "… Family pin"
				trail = name
			}
			if name, ok := cutLastWord(r.group, "pin"); ok {
				r.pin, r.group = true, name
			}
			if r.pin { // the words as a whole group's name first, then with one pin taken off
				r.tries = []groupTry{{whole, false}}
				if lead != "" && lead != r.group {
					r.tries = append(r.tries, groupTry{lead, true})
				}
				if trail != "" && trail != r.group {
					r.tries = append(r.tries, groupTry{trail, true})
				}
			}
			switch {
			case r.text == "":
				return r, "The message is empty."
			case utf8.RuneCountInString(r.text) > maxText:
				return r, "The message is too long: 2,000 characters at most."
			}
			return r, ""
		}
	}
}

// withZone is word, a time, with the RFC 9557 time zone after it, such as
// [America/New_York] or [New York], when that is typed after it with or
// without a space, or with spaces inside it; and what follows it.
func withZone(word, after string) (string, string) {
	open := strings.Contains(word, "[")
	if open && strings.HasSuffix(word, "]") || !open && !strings.HasPrefix(after, "[") {
		return word, after
	}
	end := strings.IndexByte(after, ']')
	if end < 0 {
		return word, after
	}
	if open { // the zone's name holds a space, as in [New York]
		word += " "
	} else if loc, _ := zone(after[1:end]); loc == nil { // not a zone: a group named like [Team]
		return word, after
	}
	return word + after[:end+1], strings.TrimSpace(after[end+1:])
}

// timeProblem says, for the user, what is wrong with word, a time that
// couldn't be read, showing example as a time.
func timeProblem(word, example string) string {
	if clock, name, zoned := splitZone(word); zoned {
		if loc, _ := zone(name); loc == nil {
			return "I don't know the time zone " + name + ". Name it like [America/New_York], or by its city, like [New York]."
		}
		if _, _, ok := parseTime(clock, time.UTC); ok {
			return "The offset in " + word + " isn't " + name + "'s at that time. Leave the offset out, like " + example + "[" + name + "]."
		}
	}
	return "I couldn't read the time " + word + ". Write a date and time like " + example +
		", with an offset, like " + example + "+10:00, or with a time zone, like " + example + "[America/New_York]."
}

// isDate reports whether s is a date alone, such as 2030-01-31.
func isDate(s string) bool {
	_, err := time.Parse(time.DateOnly, s)
	return err == nil
}

// cutLastWord is s without its last word if that is word, in any
// capitals, after a space; ok is false if it isn't.
func cutLastWord(s, word string) (string, bool) {
	i := strings.LastIndexFunc(s, unicode.IsSpace)
	if i < 0 || !strings.EqualFold(s[i+1:], word) {
		return s, false
	}
	return strings.TrimSpace(s[:i]), true
}

// cutField splits s into its first word and the rest, both trimmed.
func cutField(s string) (string, string) {
	s = strings.TrimSpace(s)
	if i := strings.IndexFunc(s, unicode.IsSpace); i >= 0 {
		return s[:i], strings.TrimSpace(s[i:])
	}
	return s, ""
}

func startsWithSpace(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsSpace(r)
}

// plain is a group name with its emoji and symbols removed, its spaces
// collapsed, and in lower case, so "🏡 Family 🎉" is "family".
func plain(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r), unicode.IsNumber(r):
			b.WriteRune(r)
		case unicode.Is(unicode.Mn, r) && !unicode.Is(unicode.Variation_Selector, r): // an accent
			b.WriteRune(r)
		case unicode.IsSpace(r):
			b.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}
