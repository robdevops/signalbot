package schedule

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// repeat is how often a schedule runs: a calendar step of months and days,
// worked out on the start's wall clock, or an exact step; and, if limited,
// the weekdays it runs on, by the start's clock.
type repeat struct {
	months, days int           // a calendar step: a year is 12 months, a week 7 days
	exact        time.Duration // an exact step, for hours, minutes and seconds, and the days given with them
	on           [7]bool       // the weekdays it runs on, by time.Weekday; none set: every day
}

// minStep is the shortest repeat: a schedule may run at most each minute.
// maxYears bounds the longest, in every unit it can be written in, so no
// step overflows a time.Duration and every one saved reads back.
const (
	minStep  = time.Minute
	maxYears = 100
	maxDays  = maxYears * 366
	maxExact = maxDays * 24 * time.Hour
)

// tooLong is the answer to a repeat past maxYears.
var tooLong = fmt.Sprintf("A schedule can repeat at most every %d years.", maxYears)

// ordinals are the words for a count that people say before a unit:
// every second month, every other week.
var ordinals = map[string]int{"other": 2, "second": 2, "2nd": 2, "third": 3, "3rd": 3, "fourth": 4, "4th": 4}

// isoDuration is an ISO 8601 duration, such as P3D, P2W, P1Y6M, PT20M or
// P1DT12H: at least one part, each a whole number.
var isoDuration = regexp.MustCompile(`^P(?:(\d+)Y)?(?:(\d+)M)?(?:(\d+)W)?(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)S)?)?$`)

// unitWords are the units a repeat may name in words, each as a repeat of
// one; a number before one says how many.
var unitWords = map[string]repeat{
	"second": {exact: time.Second}, "seconds": {exact: time.Second}, "sec": {exact: time.Second}, "secs": {exact: time.Second},
	"minute": {exact: time.Minute}, "minutes": {exact: time.Minute}, "min": {exact: time.Minute}, "mins": {exact: time.Minute},
	"hour": {exact: time.Hour}, "hours": {exact: time.Hour}, "hr": {exact: time.Hour}, "hrs": {exact: time.Hour},
	"day": {days: 1}, "days": {days: 1},
	"week": {days: 7}, "weeks": {days: 7},
	"fortnight": {days: 14}, "fortnights": {days: 14},
	"month": {months: 1}, "months": {months: 1},
	"quarter": {months: 3}, "quarters": {months: 3},
	"year": {months: 12}, "years": {months: 12},
}

// dayNames are the names a weekday goes by, each with its plural.
var dayNames = map[string]time.Weekday{}

func init() {
	for d := time.Sunday; d <= time.Saturday; d++ {
		full := strings.ToLower(d.String())
		for _, n := range []string{full, full + "s", full[:3], full[:3] + "s"} {
			dayNames[n] = d
		}
	}
	for n, d := range map[string]time.Weekday{"tues": time.Tuesday, "weds": time.Wednesday, "thur": time.Thursday, "thurs": time.Thursday} {
		dayNames[n] = d
	}
}

// parseRepeat reads how often, as one word or the start of words: an ISO
// 8601 duration (P3D, PT20M), a unit (day, week, quarter) or a number and
// one (3 days, 20 minutes), or weekdays (weekdays, weekend, tue-sat,
// mon,wed,fri, monday), which run each of those days. A duration of days
// or an exact one shorter than a day may be limited to weekdays by "on"
// and them: every 20 minutes on weekdays. It returns the words it used,
// so the rest is the group's name, or ok false with why for the user.
func parseRepeat(words []string) (r repeat, used int, why string) {
	if len(words) == 0 {
		return repeat{}, 0, ""
	}
	w := strings.ToLower(words[0])
	switch {
	case isoDuration.MatchString(strings.ToUpper(w)):
		r, why = fromISO(strings.ToUpper(w))
		used = 1
	case len(words) > 1 && ordinals[w] > 0 && unitWords[strings.ToLower(words[1])] != repeat{}:
		r, used = unitWords[strings.ToLower(words[1])].times(ordinals[w]), 2 // checked before "second" alone
	case len(words) > 1 && ordinals[w] > 0 && isDayName(words[1]):
		return repeat{}, 0, fmt.Sprintf("To run every %s %s, start on one and repeat every %d weeks.", w, strings.TrimSuffix(strings.ToLower(words[1]), "s"), ordinals[w])
	case len(words) > 1 && isCount(w) && unitWords[strings.ToLower(words[1])] != repeat{}:
		n, _ := strconv.Atoi(w)
		base := unitWords[strings.ToLower(words[1])]
		if base.exact > 0 && n > int(maxExact/base.exact) || base.months > 0 && n > maxYears*12/base.months || base.days > 0 && n > maxDays/base.days {
			return repeat{}, 0, tooLong // checked before times, which would overflow
		}
		r, used = base.times(n), 2
	case unitWords[w] != repeat{}:
		r, used = unitWords[w], 1
	default:
		if on, ok := parseDays(w); ok {
			r = repeat{days: 1, on: on}
			return r, 1, ""
		}
		return repeat{}, 0, ""
	}
	if why != "" {
		return repeat{}, 0, why
	}
	if why := r.check(); why != "" {
		return repeat{}, 0, why
	}
	if len(words) > used+1 && strings.EqualFold(words[used], "on") {
		on, ok := parseDays(strings.ToLower(words[used+1]))
		if ok {
			if !r.daily() {
				return repeat{}, 0, "Only a repeat of a day, or shorter, can be limited to some days, like every 20 minutes on weekdays."
			}
			r.on, used = on, used+2
		}
	}
	return r, used, ""
}

// check says, for the user, what is wrong with r's step: none, under a
// minute, or past maxYears; "" if nothing is.
func (r repeat) check() string {
	switch {
	case r.zero():
		return "A schedule can't repeat every 0."
	case r.exact < 0 || r.months < 0 || r.days < 0 || r.months > maxYears*12 || r.days > maxDays || r.exact > maxExact:
		return tooLong
	case r.exact > 0 && r.exact < minStep:
		return "A schedule can repeat at most every minute."
	}
	return ""
}

// isCount reports whether s is a whole number of at least 1.
func isCount(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n >= 1
}

// isDayName reports whether s names a weekday.
func isDayName(s string) bool {
	_, ok := dayNames[strings.ToLower(s)]
	return ok
}

// times is r n times over.
func (r repeat) times(n int) repeat {
	return repeat{months: r.months * n, days: r.days * n, exact: r.exact * time.Duration(n), on: r.on}
}

// fromISO reads an ISO 8601 duration that isoDuration matched. Years and
// months can't be given with hours, minutes or seconds, whose sum is exact;
// days with them count as 24 hours each.
func fromISO(s string) (repeat, string) {
	m := isoDuration.FindStringSubmatch(s)
	n := func(i int) int {
		v, err := strconv.Atoi(m[i])
		if err != nil && m[i] != "" {
			return math.MaxInt // too many digits: too long
		}
		return v
	}
	if strings.HasSuffix(s, "T") || s == "P" {
		return repeat{}, "I couldn't read the repeat " + s + "."
	}
	y, mo, wk, d, h, mi, sec := n(1), n(2), n(3), n(4), n(5), n(6), n(7)
	// Each part on its own past the longest step makes the whole too long;
	// checked first, so the sums below can't overflow.
	limit := maxDays * 24 * 3600 // seconds
	if y > maxYears || mo > maxYears*12 || wk > maxDays || d > maxDays || h > limit/3600 || mi > limit/60 || sec > limit {
		return repeat{}, tooLong
	}
	if h+mi+sec > 0 {
		if y > 0 || mo > 0 {
			return repeat{}, "A repeat can't mix months or years with hours or minutes; use days, like P1DT12H, or one or the other."
		}
		secs := int64((wk*7+d)*24*3600) + int64(h)*3600 + int64(mi)*60 + int64(sec)
		if secs > int64(limit) {
			return repeat{}, tooLong
		}
		return repeat{exact: time.Duration(secs) * time.Second}, ""
	}
	return repeat{months: y*12 + mo, days: wk*7 + d}, ""
}

// parseDays reads a set of weekdays: weekdays, weekend, a day (tue,
// tuesday, tuesdays), a range of them (tue-sat, fri-mon) or a list (mon,wed,fri).
func parseDays(s string) ([7]bool, bool) {
	var on [7]bool
	switch s {
	case "weekday", "weekdays":
		return [7]bool{false, true, true, true, true, true, false}, true
	case "weekend", "weekends":
		return [7]bool{true, false, false, false, false, false, true}, true
	}
	for _, part := range strings.Split(s, ",") {
		from, to, ranged := strings.Cut(part, "-")
		a, ok := dayNames[from]
		if !ok {
			return on, false
		}
		b := a
		if ranged {
			if b, ok = dayNames[to]; !ok {
				return on, false
			}
		}
		for d := a; ; d = (d + 1) % 7 {
			on[d] = true
			if d == b {
				break
			}
		}
	}
	return on, true
}

// legacy are the repeats saved by name before durations, as their
// durations.
var legacy = map[string]string{"hour": "PT1H", "day": "P1D", "week": "P1W", "month": "P1M", "quarter": "P3M", "year": "P1Y"}

// loadRepeat reads a saved repeat: every, an ISO 8601 duration or one of
// the names saved before them, and on, its weekdays, as String writes them.
func loadRepeat(every, on string) (repeat, bool) {
	if d, ok := legacy[every]; ok {
		every = d
	}
	if !isoDuration.MatchString(every) {
		return repeat{}, false
	}
	r, why := fromISO(every)
	if why != "" || r.check() != "" {
		return repeat{}, false
	}
	if on != "" {
		days, ok := parseDays(on)
		if !ok || !r.daily() {
			return repeat{}, false
		}
		r.on = days
	}
	return r, true
}

func (r repeat) zero() bool { return r.months == 0 && r.days == 0 && r.exact == 0 }

// limited reports whether r runs on some weekdays only.
func (r repeat) limited() bool {
	return r.on != [7]bool{} && r.on != [7]bool{true, true, true, true, true, true, true}
}

// daily reports whether r steps at most a day, so a weekday limit can hold:
// a day, or an exact step shorter than one.
func (r repeat) daily() bool {
	return r.months == 0 && (r.days == 1 && r.exact == 0 || r.days == 0 && r.exact > 0 && r.exact <= 24*time.Hour)
}

// ISO is r's step as an ISO 8601 duration, as saved: P3D, P2W, P1Y6M,
// PT20M; a whole number of weeks in weeks.
func (r repeat) ISO() string {
	if r.exact > 0 {
		// Always in hours and less, never days, which read back as calendar
		// days: PT24H stays 24 exact hours.
		d := r.exact
		var b strings.Builder
		b.WriteString("PT")
		h, m, s := int(d/time.Hour), int(d%time.Hour/time.Minute), int(d%time.Minute/time.Second)
		for _, p := range []struct {
			n    int
			unit string
		}{{h, "H"}, {m, "M"}, {s, "S"}} {
			if p.n > 0 {
				fmt.Fprintf(&b, "%d%s", p.n, p.unit)
			}
		}
		return b.String()
	}
	var b strings.Builder
	b.WriteString("P")
	if y, m := r.months/12, r.months%12; y > 0 {
		fmt.Fprintf(&b, "%dY", y)
		if m > 0 {
			fmt.Fprintf(&b, "%dM", m)
		}
	} else if m > 0 {
		fmt.Fprintf(&b, "%dM", m)
	}
	if r.days > 0 && r.days%7 == 0 && r.months == 0 {
		fmt.Fprintf(&b, "%dW", r.days/7)
	} else if r.days > 0 {
		fmt.Fprintf(&b, "%dD", r.days)
	}
	return b.String()
}

// Days is r's weekdays as saved, such as mon-fri or mon,wed,fri; "" for
// every day.
func (r repeat) Days() string {
	if !r.limited() {
		return ""
	}
	var parts []string
	for d := time.Sunday; d <= time.Saturday; d++ {
		if r.on[d] {
			parts = append(parts, strings.ToLower(d.String()[:3]))
		}
	}
	return strings.Join(parts, ",")
}

// String is how often r runs, in words: every 3 days, every 20 minutes on
// weekdays, every month.
func (r repeat) String() string {
	var step string
	switch {
	case r.exact > 0:
		step = count(r.exact, []unit{{time.Hour, "hour"}, {time.Minute, "minute"}, {time.Second, "second"}}) // hours, never days, which keep the wall clock
	case r.months == 0 && r.days%7 == 0:
		step = plural(r.days/7, "week")
	case r.months == 0:
		step = plural(r.days, "day")
	case r.days > 0:
		step = plural(r.months, "month") + " and " + plural(r.days, "day")
	case r.months == 3:
		step = "quarter"
	case r.months%12 == 0:
		step = plural(r.months/12, "year")
	default:
		step = plural(r.months, "month")
	}
	if r.limited() && r.days == 1 && r.months == 0 && r.exact == 0 { // each of some days
		switch words := r.dayWords(); words {
		case "weekdays":
			return "every weekday"
		case "weekends":
			return "every Saturday and Sunday"
		default:
			return "every " + strings.TrimSuffix(words, "s")
		}
	}
	s := "every " + step
	if r.limited() {
		s += " on " + r.dayWords()
	}
	return s
}

// dayWords names r's weekdays: weekdays, weekends, Tue–Sat, Mon, Wed and Fri.
func (r repeat) dayWords() string {
	switch r.on {
	case [7]bool{false, true, true, true, true, true, false}:
		return "weekdays"
	case [7]bool{true, false, false, false, false, false, true}:
		return "weekends"
	}
	var names []string
	for d := time.Monday; d <= time.Saturday+1; d++ { // Monday to Sunday
		if r.on[d%7] {
			names = append(names, (d % 7).String()[:3])
		}
	}
	if n := len(names); n >= 3 {
		if first, run := longestRun(r.on); run == n {
			return first.String()[:3] + "–" + ((first + time.Weekday(n-1)) % 7).String()[:3]
		}
	}
	if len(names) == 1 {
		for d := time.Sunday; d <= time.Saturday; d++ {
			if r.on[d] {
				return d.String() + "s" // Mondays
			}
		}
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// longestRun is the first day of on's longest run of days in a row, Monday
// first, wrapping into Sunday, and its length.
func longestRun(on [7]bool) (time.Weekday, int) {
	best, bestLen := time.Monday, 0
	for start := time.Sunday; start <= time.Saturday; start++ {
		if !on[start] || on[(start+6)%7] { // not the start of a run
			continue
		}
		n := 0
		for on[(start+time.Weekday(n))%7] && n < 7 {
			n++
		}
		if n > bestLen {
			best, bestLen = start, n
		}
	}
	return best, bestLen
}

type unit struct {
	d    time.Duration
	name string
}

// count is d in the largest unit it is a whole number of: 2 hours, 90
// minutes, 36 hours.
func count(d time.Duration, units []unit) string {
	for _, u := range units {
		if d%u.d == 0 {
			return plural(int(d/u.d), u.name)
		}
	}
	return d.String()
}

// plural is n name, or name alone for one: "3 days", "day".
func plural(n int, name string) string {
	if n == 1 {
		return name
	}
	return strconv.Itoa(n) + " " + name + "s"
}

// longest is the most time a step of r can take: a month is at most 31
// days, a day 25 hours when the clocks go back.
func (r repeat) longest() time.Duration {
	if r.exact > 0 {
		return r.exact
	}
	return time.Duration(r.months)*31*24*time.Hour + time.Duration(r.days)*24*time.Hour + time.Hour
}
