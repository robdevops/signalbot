package schedule

import (
	"strings"
	"testing"
	"time"
)

func TestOrdinal(t *testing.T) {
	for n, want := range map[int]string{0: "0th", 1: "1st", 2: "2nd", 3: "3rd", 4: "4th", 11: "11th", 12: "12th", 13: "13th",
		21: "21st", 22: "22nd", 101: "101st", 111: "111th", 112: "112th"} {
		if got := ordinal(n); got != want {
			t.Errorf("ordinal(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestFillYearsSince(t *testing.T) {
	syd, err := time.LoadLocation("Australia/Sydney")
	if err != nil {
		t.Skip(err)
	}
	text := "🎂 Happy {years since 2022-08-18} birthday, Sam! ({ YEARS  SINCE 2000-02-29 })"
	for on, want := range map[string]string{
		"2026-08-18T08:30:00+10:00": "🎂 Happy 4th birthday, Sam! (26th)",
		"2026-08-17T23:59:00+10:00": "🎂 Happy 3rd birthday, Sam! (26th)",
		"2026-08-17T22:30:00Z":      "🎂 Happy 4th birthday, Sam! (26th)", // 08:30 on the 18th in Sydney
		"2021-01-01T00:00:00+11:00": "🎂 Happy 0th birthday, Sam! (20th)",
		"2028-02-28T12:00:00+11:00": "🎂 Happy 5th birthday, Sam! (27th)",
		"2028-02-29T12:00:00+11:00": "🎂 Happy 5th birthday, Sam! (28th)",
	} {
		at, _ := time.Parse(time.RFC3339, on)
		if got := fill(text, at, syd); got != want {
			t.Errorf("on %s: %q, want %q", on, got, want)
		}
	}
	if got := fill("no placeholder {years since soon}", time.Now(), nil); got != "no placeholder {years since soon}" {
		t.Errorf("left alone: %q", got)
	}
}

func TestPlaceholderInASchedule(t *testing.T) {
	w := newWorld(t).start()
	if got := w.dm(`/schedule "Happy {years since 2022-02-30}!" 2030-08-18 08:30 every year`); !strings.HasPrefix(got,
		"{years since 2022-02-30} isn't a date I can read") {
		t.Errorf("a bad date: %q", got)
	}
	for _, bad := range []string{"{years since 2022-8-18}", "{Years Since 18/08/2022}", "{years since}"} {
		if got := w.dm(`/schedule "Happy ` + bad + `!" 2030-08-18 08:30 every year`); !strings.HasPrefix(got, bad+" isn't a date I can read") {
			t.Errorf("%s: %q", bad, got)
		}
	}
	if got := w.dm(`/schedule "Happy {years since 2022-08-18} birthday!" 2030-08-18 08:30 every year`); !strings.HasPrefix(got, "Scheduled") {
		t.Fatalf("got %q", got)
	}
	w.now = date("2030-08-18T08:30")
	w.fire()
	if d := w.h.Delivered(); len(d) != 1 || d[0].Text != "Happy 8th birthday!" {
		t.Errorf("delivered %+v", d)
	}
}
