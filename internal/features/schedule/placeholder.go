package schedule

import (
	"regexp"
	"strconv"
	"time"
)

// yearsSince is the placeholder {years since YYYY-MM-DD}, in any capitals
// and spacing, which a schedule's text may hold, such as for a birthday.
var yearsSince = regexp.MustCompile(`(?i)\{\s*years\s+since\s+(\d{4}-\d{2}-\d{2})\s*\}`)

// anyYearsSince is any {years since …}, however its date is written, so
// that one the placeholder can't read is refused rather than posted as it
// is.
var anyYearsSince = regexp.MustCompile(`(?i)\{\s*years\s+since\b[^{}]*\}`)

// badPlaceholder is the first {years since …} in text whose date isn't
// one written as YYYY-MM-DD, such as 2022-8-18 or 2022-02-30; "" if every
// one is.
func badPlaceholder(text string) string {
	for _, m := range anyYearsSince.FindAllString(text, -1) {
		d := yearsSince.FindStringSubmatch(m)
		if d == nil {
			return m
		}
		if _, err := time.Parse(time.DateOnly, d[1]); err != nil {
			return m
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
