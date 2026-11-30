package schedule

import (
	"strings"
	"testing"
	"time"
)

// A repeat is read from an ISO 8601 duration, a unit, a number and a unit,
// or weekdays, saved as a duration and its weekdays, and said in words.
func TestParseRepeat(t *testing.T) {
	for _, c := range []struct {
		in, iso, days, words string
		used                 int
	}{
		{"day", "P1D", "", "every day", 1},
		{"DAY Work", "P1D", "", "every day", 1},
		{"hour", "PT1H", "", "every hour", 1},
		{"week", "P1W", "", "every week", 1},
		{"fortnight", "P2W", "", "every 2 weeks", 1},
		{"month", "P1M", "", "every month", 1},
		{"quarter", "P3M", "", "every quarter", 1},
		{"year", "P1Y", "", "every year", 1},
		{"P3D", "P3D", "", "every 3 days", 1},
		{"p2m", "P2M", "", "every 2 months", 1},
		{"P6M", "P6M", "", "every 6 months", 1},
		{"P1Y6M", "P1Y6M", "", "every 18 months", 1},
		{"P2W", "P2W", "", "every 2 weeks", 1},
		{"PT20M", "PT20M", "", "every 20 minutes", 1},
		{"PT90M", "PT1H30M", "", "every 90 minutes", 1},
		{"P1DT12H", "PT36H", "", "every 36 hours", 1},
		{"PT24H", "PT24H", "", "every 24 hours", 1}, // exact, not a calendar day
		{"3 days", "P3D", "", "every 3 days", 2},
		{"2 Months Family", "P2M", "", "every 2 months", 2},
		{"20 mins", "PT20M", "", "every 20 minutes", 2},
		{"2 hours", "PT2H", "", "every 2 hours", 2},
		{"weekday", "P1D", "mon,tue,wed,thu,fri", "every weekday", 1},
		{"weekdays Work", "P1D", "mon,tue,wed,thu,fri", "every weekday", 1},
		{"weekend", "P1D", "sun,sat", "every Saturday and Sunday", 1},
		{"tue-sat", "P1D", "tue,wed,thu,fri,sat", "every Tue–Sat", 1},
		{"fri-mon", "P1D", "sun,mon,fri,sat", "every Fri–Mon", 1},
		{"mon,wed,fri", "P1D", "mon,wed,fri", "every Mon, Wed and Fri", 1},
		{"monday", "P1D", "mon", "every Monday", 1},
		{"Thursdays", "P1D", "thu", "every Thursday", 1},
		{"20 minutes on weekdays", "PT20M", "mon,tue,wed,thu,fri", "every 20 minutes on weekdays", 4},
		{"PT1H on tue-sat Work", "PT1H", "tue,wed,thu,fri,sat", "every hour on Tue–Sat", 3},
		{"day on mon,wed", "P1D", "mon,wed", "every Mon and Wed", 3},
		{"day online", "P1D", "", "every day", 1}, // "online" is the group's name
		{"second month", "P2M", "", "every 2 months", 2},
		{"other week Work", "P2W", "", "every 2 weeks", 2},
		{"third day", "P3D", "", "every 3 days", 2},
		{"100 years", "P100Y", "", "every 100 years", 2},
		{"P36600D", "P36600D", "", "every 36600 days", 1},
		{"P1DT1M", "PT24H1M", "", "every 1441 minutes", 1},
		{"P5000DT1M", "PT120000H1M", "", "every 7200001 minutes", 1}, // saved, it reads back
	} {
		r, used, why := parseRepeat(strings.Fields(c.in))
		if why != "" || used != c.used || r.ISO() != c.iso || r.Days() != c.days || r.String() != c.words {
			t.Errorf("%q: %s %q %q, %d used, %q", c.in, r.ISO(), r.Days(), r.String(), used, why)
			continue
		}
		back, ok := loadRepeat(r.ISO(), r.Days())
		if !ok || back != r {
			t.Errorf("%q: saved as %s %q, read back as %+v", c.in, r.ISO(), r.Days(), back)
		}
	}
	for in, want := range map[string]string{
		"P15300WT1H":             "at most every 100 years", // overflowed to a negative step, and next never returned
		"P100000WT1M":            "at most every 100 years",
		"P99999999999999999999D": "at most every 100 years",
		"10001 years":            "at most every 100 years",
		"9999999999 hours":       "at most every 100 years",
		"second month":           "", // read below
		"second monday":          "To run every second monday, start on one and repeat every 2 weeks.",
		"P0D":                    "can't repeat every 0",
		"PT30S":                  "at most every minute",
		"P1MT1H":                 "can't mix months or years with hours",
		"P1W on weekdays":        "Only a repeat of a day, or shorter",
		"3 days on mon":          "Only a repeat of a day, or shorter",
		"PT48H on mon":           "Only a repeat of a day, or shorter",
	} {
		if want == "" {
			continue
		}
		if _, _, why := parseRepeat(strings.Fields(in)); !strings.Contains(why, want) {
			t.Errorf("%q: %q", in, why)
		}
	}
	for _, in := range []string{"fortnightly", "often", "0 days", "PT", "P", ""} {
		if _, used, why := parseRepeat(strings.Fields(in)); used != 0 && why == "" {
			t.Errorf("%q was read", in)
		}
	}
	for _, saved := range [][2]string{{"P0D", ""}, {"PT30S", ""}, {"P1W", "mon"}, {"P1D", "funday"}, {"often", ""}} {
		if _, ok := loadRepeat(saved[0], saved[1]); ok {
			t.Errorf("%v loaded", saved)
		}
	}
}

// Steps of days, months and minutes, and weekday limits: a weekday
// schedule skips the weekend, minutes on weekdays skip it too, and a
// monthly step keeps the day of the month where it can.
func TestRepeatRunsOn(t *testing.T) {
	check := func(start, every, days string, after string, want ...string) {
		t.Helper()
		r, ok := loadRepeat(every, days)
		if !ok {
			t.Fatalf("%s %s", every, days)
		}
		var got []string
		at := date(after)
		for range want {
			at = next(utc(start), r, at)
			got = append(got, at.Format("Mon 2006-01-02T15:04"))
		}
		if strings.Join(got, ", ") != strings.Join(want, ", ") {
			t.Errorf("%s %s %s from %s: got %v", start, every, days, after, got)
		}
	}
	// 2030-02-01 is a Friday.
	check("2030-02-01T09:00", "P3D", "", "2030-02-01T09:00", "Mon 2030-02-04T09:00", "Thu 2030-02-07T09:00")
	check("2030-01-31T09:00", "P2M", "", "2030-01-31T09:00", "Sun 2030-03-31T09:00", "Fri 2030-05-31T09:00", "Wed 2030-07-31T09:00")
	check("2030-02-01T09:00", "P1D", "mon,tue,wed,thu,fri", "2030-02-01T09:00", "Mon 2030-02-04T09:00", "Tue 2030-02-05T09:00")
	check("2030-02-01T09:00", "P1D", "tue,wed,thu,fri,sat", "2030-02-01T09:00", "Sat 2030-02-02T09:00", "Tue 2030-02-05T09:00")
	check("2030-02-01T16:20", "PT20M", "mon,tue,wed,thu,fri", "2030-02-01T23:30", "Fri 2030-02-01T23:40", "Mon 2030-02-04T00:00")
	check("2030-02-01T09:00", "PT1H", "mon", "2035-06-01T00:00", "Mon 2035-06-04T00:00", "Mon 2035-06-04T01:00")
}

// A weekday schedule whose start falls on a day it doesn't run first runs on
// the next day it does.
func TestFirstOnAWeekday(t *testing.T) {
	r, _ := loadRepeat("P1D", "mon,tue,wed,thu,fri")
	e := &entry{start: utc("2030-02-02T09:00"), every: &r} // a Saturday
	if got := e.first(date("2030-01-15T12:00")); !got.Equal(date("2030-02-04T09:00")) {
		t.Errorf("got %v", got)
	}
}

// A step of days keeps the wall clock through daylight saving, and a step
// of hours doesn't: 3 days on from the Saturday before London's clocks go
// forward is still 9:00, 72 hours on is 10:00.
func TestRepeatAcrossDST(t *testing.T) {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	start, _, _ := parseTime("2030-03-30T09:00", loc)
	show := func(t time.Time) string { return t.In(loc).Format("2006-01-02 15:04") }
	if got := show(occurrence(start, rep("P3D"), 1)); got != "2030-04-02 09:00" {
		t.Errorf("P3D: %s", got)
	}
	if got := show(occurrence(start, rep("PT72H"), 1)); got != "2030-04-02 10:00" {
		t.Errorf("PT72H: %s", got)
	}
}
