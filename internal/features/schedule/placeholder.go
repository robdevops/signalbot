package schedule

import (
	"regexp"
	"strconv"
	"time"
)

// yearsSince is the placeholder {years since YYYY-MM-DD}, in any capitals
// and spacing, which a schedule's text may hold, such as for a birthday.
var yearsSince = regexp.MustCompile(`(?i)\{\s*years\s+since\s+(\d{4}-\d{2}-\d{2})\s*\}`)

// badPlaceholder is the first {years since …} in text whose date isn't one,
// such as 2022-02-30; "" if every one is.
func badPlaceholder(text string) string {
	for _, m := range yearsSince.FindAllStringSubmatch(text, -1) {
		if _, err := time.Parse(time.DateOnly, m[1]); err != nil {
			return m[0]
		}
	}
	return ""
}

// fill is text with each {years since YYYY-MM-DD} as the whole years from
// that date to on, both days in loc, as an ordinal: "4th" on a fourth
// birthday, and on every day until the fifth. Before the date it is "0th".
func fill(text string, on time.Time, loc *time.Location) string {
	if loc == nil {
		loc = on.Location()
	}
	on = on.In(loc)
	return yearsSince.ReplaceAllStringFunc(text, func(m string) string {
		since, err := time.ParseInLocation(time.DateOnly, yearsSince.FindStringSubmatch(m)[1], loc)
		if err != nil {
			return m
		}
		years := on.Year() - since.Year()
		if on.Month() < since.Month() || on.Month() == since.Month() && on.Day() < since.Day() {
			years--
		}
		return ordinal(max(years, 0))
	})
}

// ordinal is n as "1st", "2nd", "3rd", "4th", "11th", "21st", "112th".
func ordinal(n int) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(n) + suffix
}
