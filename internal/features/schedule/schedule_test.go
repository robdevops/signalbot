package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/feature/featuretest"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

const (
	alice = "u-alice"
	bob   = "u-bob"
)

// world is the feature on a fake host, in a state directory of its own, at
// a time the test sets.
type world struct {
	t    *testing.T
	h    *featuretest.Host
	dir  string
	now  time.Time
	logs *logx.Buffer
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, h: featuretest.New(), dir: t.TempDir(), now: date("2030-01-15T12:00"), logs: &logx.Buffer{}}
	w.h.Bot = feature.Info{Name: "Botty", Network: "signal"}
	w.h.Settings["STATE_DIRECTORY"] = w.dir
	w.h.Shared = []feature.Group{{ID: "g-family", Name: "🏡 Family 🎉", Admin: true}, {ID: "g-work", Name: "Work", Admin: true}}
	t.Cleanup(logx.SetOutput(w.logs, w.logs, true))
	return w
}

func (w *world) register() error { return register(w.h, time.UTC, func() time.Time { return w.now }) }

func (w *world) start() *world {
	w.t.Helper()
	if err := w.register(); err != nil {
		w.t.Fatal(err)
	}
	return w
}

// dm is what Alice's DM to the bot says back. Its ctx carries the chat's
// network's log, as the core's does.
func (w *world) dm(text string) string {
	w.t.Helper()
	chat := feature.Chat{User: alice}
	ctx := logx.With(context.Background(), logx.For(w.h.Net(chat).Name))
	a := w.h.Message(ctx, feature.Message{Chat: chat, Sender: alice, Name: "Alice", Text: text, Addressed: true})
	if a.ToolChoice != "" || a.Context != "" {
		w.t.Fatalf("%q: got %+v", text, a)
	}
	return a.Answer
}

// saved is the schedules file.
func (w *world) saved() []entry {
	w.t.Helper()
	data, err := os.ReadFile(filepath.Join(w.dir, storeName+".json"))
	if err != nil {
		w.t.Fatal(err)
	}
	var f struct{ Schedules []entry }
	if err := json.Unmarshal(data, &f); err != nil {
		w.t.Fatal(err)
	}
	return f.Schedules
}

func (w *world) write(es ...entry) {
	w.t.Helper()
	data, _ := json.Marshal(map[string]any{"schedules": es})
	if err := os.WriteFile(filepath.Join(w.dir, storeName+".json"), data, 0o600); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) dues() []string {
	var out []string
	for _, tm := range w.h.Timers() {
		if tm.Name != timerName {
			w.t.Errorf("timer named %q", tm.Name)
		}
		out = append(out, tm.Due.UTC().Format("2006-01-02T15:04"))
	}
	return out
}

func (w *world) fire() {
	w.t.Helper()
	if !w.h.Fire(context.Background(), timerName) {
		w.t.Fatal("no timer set")
	}
}

func (w *world) noTextLogged(texts ...string) {
	w.t.Helper()
	for _, s := range texts {
		if strings.Contains(w.logs.String(), s) {
			w.t.Errorf("%q logged:\n%s", s, w.logs)
		}
	}
}

func equal(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s:\n got %q\nwant %q", what, got, want)
	}
}

func TestParse(t *testing.T) {
	for _, c := range []struct{ in, text, start, every, group string }{
		{`"Hi all" 2030-01-31T09:00`, "Hi all", "2030-01-31T09:00:00", "", ""},
		{`“Hi all” 2030-01-31T09:00 every DAY`, "Hi all", "2030-01-31T09:00:00", "P1D", ""},
		{`”Hi all” 2030-01-31T09:00 family`, "Hi all", "2030-01-31T09:00:00", "", "family"},
		{`"/forecast Paris"  2030-01-31T09:00Z every week  My  big   group `, "/forecast Paris", "2030-01-31T09:00:00Z", "P1W", "My  big   group"},
		{`"she said "hi" then “bye”" 2030-01-31T09:00 every month`, `she said "hi" then “bye”`, "2030-01-31T09:00:00", "P1M", ""},
		{`"a" 2030-01-31T09:00 everyone`, "a", "2030-01-31T09:00:00", "", "everyone"},
		{`"a" 2030-01-31 09:00`, "a", "2030-01-31T09:00:00", "", ""},
		{`"a" 2030-01-31 09:00+10:00 every day Work`, "a", "2030-01-31T09:00:00+10:00", "P1D", "Work"},
	} {
		r, problem := parse(c.in, time.UTC, "2030-01-15 12:00")
		if problem != "" || r.text != c.text || r.start != c.start || iso(r.every) != c.every || r.group != c.group {
			t.Errorf("%s: got %+v %q", c.in, r, problem)
		}
	}
	for _, c := range []struct{ in, problem string }{
		{`Hi all 2030-01-31T09:00`, "Put the message in quotes"},
		{`"Hi all 2030-01-31T09:00`, "needs a closing quote"},
		{`"Hi all"`, "Add a time after the message"},
		{`"Hi all" tomorrow`, "I couldn't read the time tomorrow. Write a date and time like 2030-01-15 12:00, with an offset, like 2030-01-15 12:00+10:00, or with a time zone, like 2030-01-15 12:00[America/New_York]."},
		{`"Hi all" 2030-01-31 09:00[Gotham]`, "I don't know the time zone Gotham. Name it like [America/New_York], or by its city, like [New York]."},
		{`"Hi all" 2030-01-31 09:00[Gotham City]`, "I don't know the time zone Gotham City."},
		{`"Hi all" 2030-01-31T09:00-04:00[America/New_York]`, "The offset in 2030-01-31T09:00-04:00[America/New_York] isn't America/New_York's at that time. Leave the offset out, like 2030-01-15 12:00[America/New_York]."},
		{`"Hi all" 2030-01-31`, "Add a time after the date, like 2030-01-31 12:00."},
		{`"Hi all" 2030-01-31 every day`, "Add a time after the date"},
		{`"Hi all" 2030-01-31T09:00 every fortnightly`, "Say how often"},
		{`"Hi all" 2030-01-31T09:00 every`, "Say how often"},
		{`"  " 2030-01-31T09:00`, "The message is empty"},
		{`"` + strings.Repeat("x", maxText+1) + `" 2030-01-31T09:00`, "too long"},
	} {
		if _, problem := parse(c.in, time.UTC, "2030-01-15 12:00"); !strings.Contains(problem, c.problem) {
			t.Errorf("%s: got %q", c.in, problem)
		}
	}
}

// A schedule is made, listed, saved and deleted, all in Alice's DM; the
// group is found ignoring capitals, emoji and symbols.
func TestAddListDel(t *testing.T) {
	w := newWorld(t).start()
	if got := w.dm(`/schedule “Morning all” 2030-02-01T09:00 every day family`); got != "Scheduled for Fri 1 Feb 2030 09:00 UTC, then every day, in 🏡 Family 🎉." {
		t.Fatalf("got %q", got)
	}
	if got := w.dm(`/schedule "/forecast Paris" 2030-03-01T07:30+10:00`); got != "Scheduled for Fri 1 Mar 2030 07:30 +1000, here." {
		t.Fatalf("got %q", got)
	}
	equal(t, "timers", w.dues(), []string{"2030-02-01T09:00", "2030-02-28T21:30"})
	if s := w.saved(); !reflect.DeepEqual(s, []entry{
		{ID: 1, User: alice, Group: "g-family", GroupName: "🏡 Family 🎉", Text: "Morning all", Start: "2030-02-01T09:00:00", Every: "P1D"},
		{ID: 2, User: alice, Text: "/forecast Paris", Start: "2030-03-01T07:30:00+10:00"},
	}) {
		t.Fatalf("saved %+v", s)
	}

	// Bob's schedules are his own.
	b := w.h.Message(context.Background(), feature.Message{Chat: feature.Chat{User: bob}, Sender: bob, Text: "/schedule list", Addressed: true})
	if !strings.HasPrefix(b.Answer, "You have no schedules.") {
		t.Fatalf("Bob got %q", b.Answer)
	}

	w.now = date("2030-02-03T10:00")
	want := "Your schedules:\n\n" +
		"**/forecast**\n" +
		"2. \"/forecast Paris\" Fri 1 Mar 2030 07:30 +1000, here\n\n" +
		"**Reminders**\n" +
		"1. \"Morning all\" Mon 4 Feb 2030 09:00 UTC, every day, in 🏡 Family 🎉"
	if got := w.dm("/schedule LIST"); got != want {
		t.Fatalf("list:\n%s", got)
	}
	// Alice leaves the group: the schedule stays, marked.
	w.h.Shared = nil
	if got := w.dm("/schedule list"); !strings.Contains(got, "in 🏡 Family 🎉 (you've left it, so it won't post)") {
		t.Fatalf("list:\n%s", got)
	}

	if got := w.dm("/schedule del 3"); !strings.HasPrefix(got, "You don't have a schedule 3.") {
		t.Fatalf("got %q", got)
	}
	if got := w.dm("/schedule del one"); !strings.HasPrefix(got, "Say which one") {
		t.Fatalf("got %q", got)
	}
	if got := w.dm("/schedule del 1"); got != `Deleted schedule 1: "Morning all".` {
		t.Fatalf("got %q", got)
	}
	equal(t, "timers", w.dues(), []string{"2030-02-28T21:30"})
	if s := w.saved(); len(s) != 1 || s[0].Text != "/forecast Paris" {
		t.Fatalf("saved %+v", s)
	}
	// The rest keep their numbers.
	if got := w.dm("/schedule list"); !strings.HasPrefix(got, "Your schedules:\n\n**/forecast**\n2. \"/forecast Paris\" ") {
		t.Fatalf("list:\n%s", got)
	}
	if got := w.dm("/schedule del 1"); !strings.HasPrefix(got, "Schedule 1 has already run or been deleted.") {
		t.Fatalf("got %q", got)
	}
	// The examples to copy are in New York (05:00 EST), in its zone and at
	// its offset, with a repeat; without tzdata, in the bot's zone.
	examples := "/schedule \"hello\" 2030-02-03 05:00 [New York] every day\n/schedule \"hello\" 2030-02-03 05:00-05:00 every day"
	if _, err := time.LoadLocation("America/New_York"); err != nil {
		examples = "/schedule \"hello\" 2030-02-03 10:00 every day\n/schedule \"hello\" 2030-02-03 10:00+00:00 every day"
	}
	examples += "\n/schedule \"hello\" 2030-02-03 10:00 every 3 days\n/schedule \"hello\" 2030-02-03 10:00 every weekday\n/schedule \"hello\" 2030-02-03 10:00 every 20 minutes on tue-sat" +
		"\n/schedule \"hello\" 2030-02-03 10:00 every mon,wed,fri"
	if got := w.dm("/schedule"); !strings.Contains(got, usage) || !strings.Contains(got, "my time zone (UTC)") || w.dm("/schedule help") != got ||
		!strings.Contains(got, "\n\nCopy and edit one of these, which have the time now: the first in a time zone, the second at a fixed offset, the others repeating every few days, every weekday, every few minutes on a range of days, and on a list of days:\n"+examples+"\n\n") ||
		!strings.Contains(got, "like 2030-02-03 10:00+10:00, or in a time zone, like 2030-02-03 10:00 [New York] or 2030-02-03 10:00[America/New_York], which follows that zone's daylight saving.\n\n- Without a group name") || !strings.HasSuffix(got, "/timer and /reminder work the same as /schedule.") {
		t.Fatalf("help %q", got)
	}
	w.noTextLogged("Morning all", "forecast Paris")
}

// A time may name its time zone, as RFC 9557 has it, attached or after a
// space, by its IANA name or its city, with or without spaces in it; what
// follows is still the repeat and the group. A bracketed word that names no
// zone is the group's name.
func TestParseZone(t *testing.T) {
	for _, c := range []struct{ in, start, every, group string }{
		{`"Close" 2030-01-31T16:30[America/New_York]`, "2030-01-31T16:30:00[America/New_York]", "", ""},
		{`"Close" 2030-01-31 16:30[New York] every day Work`, "2030-01-31T16:30:00[America/New_York]", "P1D", "Work"},
		{`"Close" 2030-01-31 16:30 [new york] every day`, "2030-01-31T16:30:00[America/New_York]", "P1D", ""},
		{`"Close" 2030-01-31 16:30 [Hong_Kong]`, "2030-01-31T16:30:00[Asia/Hong_Kong]", "", ""},
		{`"Close" 2030-01-31T16:30-05:00[!America/New_York] every week`, "2030-01-31T16:30:00[America/New_York]", "P1W", ""},
		{`"Close" 2030-01-31 16:30 [Team]`, "2030-01-31T16:30:00", "", "[Team]"},
	} {
		r, problem := parse(c.in, time.UTC, "2030-01-15 12:00")
		if problem != "" || r.start != c.start || iso(r.every) != c.every || r.group != c.group || r.text != "Close" {
			t.Errorf("%s: got %+v %q", c.in, r, problem)
		}
	}
}

// A schedule in a named zone is shown in that zone, named, and runs on its
// clock through daylight saving: New York's 16:30 is 21:30 UTC in winter
// and 20:30 in summer. It is saved with its zone, and read back so.
func TestZonedSchedule(t *testing.T) {
	if _, err := time.LoadLocation("America/New_York"); err != nil {
		t.Skip("no tzdata:", err)
	}
	w := newWorld(t).start()
	if got := w.dm(`/schedule "/movers close" 2030-03-08 16:30 [New York] every day Work`); got != "Scheduled for Fri 8 Mar 2030 16:30 EST (New York time), then every day, in Work." {
		t.Fatalf("got %q", got)
	}
	equal(t, "timers", w.dues(), []string{"2030-03-08T21:30"})
	if s := w.saved(); len(s) != 1 || s[0].Start != "2030-03-08T16:30:00[America/New_York]" {
		t.Fatalf("saved %+v", s)
	}
	w.now = date("2030-03-08T21:30")
	w.fire()
	w.now = date("2030-03-09T21:30")
	w.fire() // the clocks go forward on the 10th
	equal(t, "timers", w.dues(), []string{"2030-03-10T20:30"})
	if got := w.dm("/schedule list"); got != "Your schedules:\n\n**/movers**\n1. \"/movers close\" Sun 10 Mar 2030 16:30 EDT (New York time), every day, in Work" {
		t.Fatalf("list %q", got)
	}
	w2 := newWorld(t)
	w2.dir = w.dir
	w2.h.Settings["STATE_DIRECTORY"] = w.dir
	w2.now = date("2030-03-10T00:00")
	w2.start()
	equal(t, "timers after a restart", w2.dues(), []string{"2030-03-10T20:30"})
}

// The help's examples to copy are schedules that parse as they are shown:
// the zoned one in New York, the other at New York's offset then, every
// day; then every 3 days, every weekday, every 20 minutes on tue-sat (a
// range of days), and every mon,wed,fri (a list).
func TestHelpExamplesParse(t *testing.T) {
	w := newWorld(t).start()
	var got []string
	for _, ex := range (&scheduler{loc: time.UTC, now: func() time.Time { return w.now }}).examples() {
		args, _ := strings.CutPrefix(ex, "/schedule ")
		r, problem := parse(args, time.UTC, "2030-01-15 12:00")
		if problem != "" || r.text != "hello" || r.every == nil || r.group != "" {
			t.Errorf("%s: %+v %q", ex, r, problem)
			continue
		}
		got = append(got, r.every.ISO()+" "+r.every.Days())
	}
	equal(t, "repeats", got, []string{"P1D ", "P1D ", "P3D ", "P1D mon,tue,wed,thu,fri", "PT20M tue,wed,thu,fri,sat", "P1D mon,wed,fri"})
}

// The group is matched exactly first, then without emoji, symbols or extra
// spaces; no match, or more than one, is refused.
func TestGroupMatching(t *testing.T) {
	w := newWorld(t).start()
	w.h.Shared = []feature.Group{{ID: "g1", Name: "Family", Admin: true}, {ID: "g2", Name: "🏡 Family", Admin: true}, {ID: "g3", Name: "Family 🎉", Admin: true}, {ID: "g4", Name: "Mum's  Book Club!", Admin: true}}
	add := func(group string) string { return w.dm(`/schedule "hi" 2030-02-01T09:00 ` + group) }
	if got := add("FAMILY"); !strings.HasSuffix(got, ", in Family.") {
		t.Fatalf("got %q", got)
	}
	if got := add("🏡 family"); !strings.HasSuffix(got, ", in 🏡 Family.") {
		t.Fatalf("got %q", got)
	}
	if got := add("mums book club"); !strings.HasSuffix(got, ", in Mum's  Book Club!.") {
		t.Fatalf("got %q", got)
	}
	w.h.Shared = w.h.Shared[1:]
	if got := add("family"); got != "More than one of your groups is called family: 🏡 Family, Family 🎉. Rename one, then try again." {
		t.Fatalf("got %q", got)
	}
	if got := add("Chess"); got != "We aren't in a group called Chess together. Your groups with me: 🏡 Family, Family 🎉, Mum's  Book Club!." {
		t.Fatalf("got %q", got)
	}
	if got := add("🎉"); !strings.HasPrefix(got, "We aren't in a group called 🎉") {
		t.Fatalf("emoji alone matched: %q", got)
	}
	w.h.Shared = nil
	if got := add("Chess"); got != "We aren't in any groups together." {
		t.Fatalf("got %q", got)
	}
	if len(w.saved()) != 3 {
		t.Fatalf("saved %+v", w.saved())
	}
}

func TestRefusals(t *testing.T) {
	w := newWorld(t).start()
	group := feature.Message{Chat: feature.Chat{GroupID: "g-family"}, Sender: alice, Text: `/schedule "hi" 2030-02-01T09:00`, Addressed: true}
	if a := w.h.Message(context.Background(), group); !strings.HasPrefix(a.Answer, "Schedules are made in a DM with me.") {
		t.Fatalf("group got %+v", a)
	}
	if got := w.dm(`/schedule "hi" 2030-01-15T11:59`); got != "That time has passed." {
		t.Fatalf("got %q", got)
	}
	for _, text := range []string{"/schedule list", "/SCHEDULE", "@Botty /schedule del 1", "@signalbot  @botty /schedule help",
		"/timer list", "@Botty /reminder help", "/Reminder", "/timer del 1"} {
		if got := w.dm(`/schedule "` + text + `" 2030-02-01T09:00`); got != "A schedule can't make schedules." {
			t.Errorf("%s: got %q", text, got)
		}
	}
	// The bot's names are matched as the core strips them: the longest
	// first, on a word boundary. With the bot called Signal, "@signalbot"
	// is still the bot, not "@Signal" and then "bot".
	w.h.Bot.Name = "Signal"
	for _, text := range []string{"@signalbot /schedule list", "@Signal @SIGNALBOT /schedule help", "@signal\n/schedule"} {
		if got := w.dm(`/schedule "` + text + `" 2030-02-01T09:00 every hour`); got != "A schedule can't make schedules." {
			t.Errorf("%s: got %q", text, got)
		}
	}
	// Not the bot's name, so not stripped, so not a command when it runs.
	for _, text := range []string{"@Signals /schedule list", "@signal_bot /schedule list"} {
		if got := w.dm(`/schedule "` + text + `" 2030-02-01T09:00`); !strings.HasPrefix(got, "Scheduled for ") {
			t.Errorf("%s: got %q", text, got)
		}
	}
	w.h.Bot.Name = "Botty"
	w.h.TimerErr = errors.New("too many timers")
	if got := w.dm(`/schedule "hi" 2030-02-01T09:00`); got != "Sorry, I can't take more schedules right now." {
		t.Fatalf("got %q", got)
	}
	if n := len(w.saved()); n != 2 {
		t.Fatalf("saved %d", n)
	}
	if !strings.Contains(w.logs.String(), "<4>Signal: schedule refused: too many timers\n") {
		t.Fatalf("logs:\n%s", w.logs)
	}
	// Not commands of its own: carried on.
	if a := w.h.Message(context.Background(), feature.Message{Chat: feature.Chat{User: alice}, Sender: alice, Text: "/schedules", Addressed: true}); !a.IsZero() {
		t.Fatalf("got %+v", a)
	}
}

// A repeat may start in the past; it first runs at its next time to come.
func TestPastStartOfARepeat(t *testing.T) {
	w := newWorld(t).start()
	if got := w.dm(`/schedule "rent" 2029-10-31T08:00 every month`); got != "Scheduled for Thu 31 Jan 2030 08:00 UTC, then every month, here." {
		t.Fatalf("got %q", got)
	}
	w.now = date("2030-01-31T08:00")
	w.fire()
	equal(t, "timers", w.dues(), []string{"2030-02-28T08:00"})
}

// SCHEDULE_ALLOWED_USERS says who may schedule posts in a group: by default a
// group's admins and mods; "all" anyone; listed IDs, with "admins" or
// "mods" too if named; a mod may with "mods". A
// run is dropped once its user may no longer post there; a DM's never.
func TestWhoMayPost(t *testing.T) {
	w := newWorld(t)
	w.h.Shared[1].Admin = false // Alice is an admin of Family, not Work
	w.start()
	if got := w.dm(`/schedule "hi" 2030-01-15T13:00 work`); got != "Only Work's admins and mods can schedule posts there." {
		t.Fatalf("got %q", got)
	}
	if got := w.dm(`/schedule "hi" 2030-01-15T13:00 family`); !strings.HasPrefix(got, "Scheduled") {
		t.Fatalf("got %q", got)
	}
	if got := w.dm(`/schedule "me" 2030-01-15T13:00`); !strings.HasPrefix(got, "Scheduled") {
		t.Fatalf("a DM's: got %q", got)
	}
	w.h.Shared[0].Admin = false // no longer an admin of Family, nor a mod
	if got := w.dm("/schedule list"); !strings.Contains(got, "in 🏡 Family 🎉 (not posting: you may no longer schedule posts there)") {
		t.Fatalf("list %q", got)
	}
	w.now = date("2030-01-15T13:00").Add(time.Second)
	w.fire()
	w.fire()
	if got := w.h.Delivered(); len(got) != 1 || got[0].Chat.User != alice {
		t.Fatalf("delivered %+v", got)
	}
	if !strings.Contains(w.logs.String(), "may no longer schedule posts") {
		t.Fatalf("log %q", w.logs.String())
	}

	w = newWorld(t)
	w.h.Shared[1] = feature.Group{ID: "g-work", Name: "Work", Mod: true}
	w.h.Settings["SCHEDULE_ALLOWED_USERS"] = "mods"
	w.start()
	if got := w.dm(`/schedule "hi" 2030-01-15T13:00 work`); !strings.HasPrefix(got, "Scheduled") {
		t.Fatalf("a mod: got %q", got)
	}

	for value, want := range map[string]string{
		"all":           "Scheduled",
		alice:           "Scheduled",
		"admins, other": "Only Work's admins can",
		"mods":          "Only Work's mods can",
		"none":          "Scheduling posts in groups isn't open to you.",
	} {
		w := newWorld(t)
		w.h.Shared[1].Admin = false
		w.h.Settings["SCHEDULE_ALLOWED_USERS"] = value
		w.start()
		if got := w.dm(`/schedule "hi" 2030-01-15T13:00 work`); !strings.HasPrefix(got, want) {
			t.Errorf("%q: got %q", value, got)
		}
	}
}

// A one-off posts its text as Alice, in its chat, and is deleted.
func TestOneOffRuns(t *testing.T) {
	w := newWorld(t).start()
	w.dm(`/schedule "see you @Bob" 2030-01-15T13:00 work`)
	w.dm(`/schedule "@Botty how's the weather?" 2030-01-15T14:00`)
	w.now = date("2030-01-15T13:00").Add(time.Second)
	w.fire()
	w.now = date("2030-01-15T14:59") // 59 minutes late: still runs
	w.fire()
	got := w.h.Delivered()
	if !reflect.DeepEqual(got, []feature.Message{
		{Chat: feature.Chat{GroupID: "g-work"}, Sender: alice, Text: "see you @Bob"},
		{Chat: feature.Chat{User: alice}, Sender: alice, Text: "@Botty how's the weather?"},
	}) {
		t.Fatalf("delivered %+v", got)
	}
	if len(w.saved()) != 0 || len(w.h.Timers()) != 0 {
		t.Fatalf("left %+v %+v", w.saved(), w.h.Timers())
	}
	w.noTextLogged("see you @Bob", "the weather")
}

// A schedule's number stays the same, and is never given again, so a
// one-off that runs between /schedule list and /schedule del can't make
// del take the next one.
func TestNumbersDontShift(t *testing.T) {
	w := newWorld(t).start()
	w.dm(`/schedule "soon" 2030-01-15T12:01`)
	w.dm(`/schedule "weekly" 2030-01-16T09:00 every week`)
	if got := w.dm("/schedule list"); !strings.Contains(got, "\n1. \"soon\" ") || !strings.Contains(got, "\n2. \"weekly\" ") {
		t.Fatalf("list:\n%s", got)
	}
	w.now = date("2030-01-15T12:01")
	w.fire() // "soon" runs
	if got := w.dm("/schedule del 1"); got != "Schedule 1 has already run or been deleted. /schedule list shows yours." {
		t.Fatalf("got %q", got)
	}
	if s := w.saved(); len(s) != 1 || s[0].ID != 2 || s[0].Text != "weekly" {
		t.Fatalf("saved %+v", s)
	}

	// After a restart, a new one still gets a number never used.
	w2 := newWorld(t)
	w2.dir, w2.now = w.dir, w.now
	w2.h.Settings["STATE_DIRECTORY"] = w.dir
	w2.start()
	w2.dm(`/schedule "new" 2030-01-17T09:00`)
	if got := w2.dm("/schedule list"); !strings.Contains(got, "\n2. \"weekly\" ") || !strings.Contains(got, "\n3. \"new\" ") {
		t.Fatalf("list:\n%s", got)
	}
	// Bob's numbers are his own.
	b := w2.h.Message(context.Background(), feature.Message{Chat: feature.Chat{User: bob}, Sender: bob, Text: `/schedule "mine" 2030-01-17T09:00`, Addressed: true})
	l := w2.h.Message(context.Background(), feature.Message{Chat: feature.Chat{User: bob}, Sender: bob, Text: "/schedule list", Addressed: true})
	if !strings.HasPrefix(b.Answer, "Scheduled") || !strings.HasPrefix(l.Answer, "Your schedules:\n\n**Reminders**\n1. \"mine\" ") {
		t.Fatalf("Bob got %q, %q", b.Answer, l.Answer)
	}
}

// A repeat runs, and sets its next run from the clock. A run it missed,
// with the bot asleep, is skipped, and the next is still from the clock.
// /schedule off pauses a schedule: its times come and go, posting nothing,
// and the list marks it; /schedule on resumes it.
func TestPauseAndResume(t *testing.T) {
	w := newWorld(t).start()
	w.dm(`/schedule "stand-up" 2030-01-15T13:00 every weekday`)
	for _, c := range [][2]string{ // in order
		{"/schedule off", "Say which one: /schedule off <number>, from /schedule list."},
		{"/schedule off 9", "You don't have a schedule 9."},
		{"/schedule pause 1", `Paused schedule 1: "stand-up". /schedule on 1 resumes it.`},
		{"/schedule off 1", `Schedule 1 is already paused: "stand-up".`},
	} {
		if got := w.dm(c[0]); !strings.HasPrefix(got, c[1]) {
			t.Errorf("%s: %q", c[0], got)
		}
	}
	if s := w.saved(); len(s) != 1 || !s[0].Off || s[0].Every != "P1D" || s[0].On != "mon,tue,wed,thu,fri" {
		t.Fatalf("saved %+v", s)
	}
	if got := w.dm("/schedule list"); got != "Your schedules:\n\n**Reminders**\n1. \"stand-up\" Tue 15 Jan 2030 13:00 UTC, every weekday, here (paused)" {
		t.Fatalf("list %q", got)
	}
	w.now = date("2030-01-15T13:00")
	w.fire()
	if n := len(w.h.Delivered()); n != 0 {
		t.Fatalf("%d delivered while paused", n)
	}
	equal(t, "timers", w.dues(), []string{"2030-01-16T13:00"}) // still set
	if got := w.dm("/schedule resume 1"); got != `Resumed schedule 1: "stand-up", next Wed 16 Jan 2030 13:00 UTC.` {
		t.Fatalf("got %q", got)
	}
	w.now = date("2030-01-16T13:00")
	w.fire()
	if n := len(w.h.Delivered()); n != 1 {
		t.Fatalf("%d delivered once resumed", n)
	}
	w.noTextLogged("stand-up")
}

// Schedules set for the same minute in the same chat go out a few seconds
// apart; another chat's, at the same time, isn't delayed.
func TestStagger(t *testing.T) {
	w := newWorld(t).start()
	w.dm(`/schedule "/movers" 2030-01-16T09:00 every day work`)
	w.dm(`/schedule "/shorts" 2030-01-16T09:00 every day work`)
	w.dm(`/schedule "/trades" 2030-01-16T09:00 every day`)
	var got []string
	for _, tm := range w.h.Timers() {
		got = append(got, tm.Due.UTC().Format("15:04:05"))
	}
	equal(t, "timers", got, []string{"09:00:00", "09:00:05", "09:00:00"})

	// A slot freed is taken by the next: never two in a chat at once.
	w.dm(`/schedule "/earnings" 2030-01-16T09:00 every day work`)
	w.dm("/schedule del 2")
	w.dm(`/schedule "/rating" 2030-01-16T09:00 every day work`)
	got = nil
	for _, tm := range w.h.Timers() {
		got = append(got, tm.Due.UTC().Format("15:04:05"))
	}
	equal(t, "timers", got, []string{"09:00:00", "09:00:00", "09:00:10", "09:00:05"})
}

// A paused one-off is dropped when its time comes, even late, posting
// nothing and telling no one.
func TestPausedOneOff(t *testing.T) {
	w := newWorld(t).start()
	w.dm(`/schedule "hi" 2030-01-15T13:00`)
	w.dm("/schedule off 1")
	w.now = date("2030-01-15T15:00") // two hours late
	w.fire()
	if d, p := w.h.Delivered(), w.h.Posts(); len(d) != 0 || len(p) != 0 {
		t.Fatalf("delivered %+v, posted %+v", d, p)
	}
	if s := w.saved(); len(s) != 0 {
		t.Fatalf("saved %+v", s)
	}
}

func TestRepeatRuns(t *testing.T) {
	w := newWorld(t).start()
	w.dm(`/schedule "stand-up" 2030-01-15T13:00 every hour`)
	w.now = date("2030-01-15T13:00").Add(2 * time.Second)
	w.fire()
	equal(t, "timers", w.dues(), []string{"2030-01-15T14:00"})
	w.now = date("2030-01-15T17:20") // asleep since before 14:00
	w.fire()
	equal(t, "timers", w.dues(), []string{"2030-01-15T18:00"})
	if n := len(w.h.Delivered()); n != 1 {
		t.Fatalf("%d delivered", n)
	}
	if !strings.Contains(w.logs.String(), "<6>Signal: a repeating schedule skipped a run missed by 3h20m0s\n") {
		t.Fatalf("logs:\n%s", w.logs)
	}
	// At the cap, it can't be set again, which is logged.
	w.h.TimerErr = errors.New("too many timers")
	w.now = date("2030-01-15T18:00")
	w.fire()
	if len(w.h.Delivered()) != 2 || !strings.Contains(w.logs.String(), "<3>Signal: a repeating schedule can't be set again: too many timers\n") {
		t.Fatalf("logs:\n%s", w.logs)
	}
	w.noTextLogged("stand-up")
}

// At startup the saved schedules are set again: a one-off less than an hour
// late runs, an older one is dropped and deleted from the file, and a
// repeat skips to its next time to come. One without a number, or with a
// number another of the user's has, is given the next one.
func TestLoad(t *testing.T) {
	w := newWorld(t)
	w.write(
		entry{User: alice, Text: "recent", Start: "2030-01-15T11:30:00"},
		entry{ID: 2, User: alice, Text: "stale one", Start: "2030-01-15T10:59:00"},
		entry{ID: 2, User: alice, Group: "g-work", GroupName: "Work", Text: "weekly", Start: "2030-01-01T09:00:00Z", Every: "week"},
		entry{User: bob, Text: "", Start: "2030-01-15T11:30:00"}, // malformed
	)
	w.start()
	equal(t, "timers", w.dues(), []string{"2030-01-15T11:30", "2030-01-15T10:59", "2030-01-22T09:00"})
	w.fire()
	w.fire()
	if d := w.h.Delivered(); len(d) != 1 || d[0].Text != "recent" {
		t.Fatalf("delivered %+v", d)
	}
	if s := w.saved(); len(s) != 1 || s[0].Text != "weekly" || s[0].ID != 4 {
		t.Fatalf("saved %+v", s)
	}
	logs := w.logs.String()
	if p := w.h.Posts(); len(p) != 1 || p[0].Chat != (feature.Chat{User: alice}) || p[0].Label != "" || len(p[0].Pictures) != 0 ||
		p[0].Text != `I was offline at Tue 15 Jan 2030 10:59 UTC, so your reminder "stale one" didn't post.` {
		t.Fatalf("posted %+v", p)
	}
	for _, want := range []string{"<3>schedules.json: entry 4 skipped: no text; it will be removed at the next save\n", "<4>Signal: a one-off schedule was dropped: it was due 1h1m0s ago\n", "<5>loaded 3 schedules\n"} {
		if !strings.Contains(logs, want) {
			t.Errorf("no %q in:\n%s", want, logs)
		}
	}
	if got := w.dm("/schedule list"); got != "Your schedules:\n\n**Reminders**\n4. \"weekly\" Tue 22 Jan 2030 09:00 UTC, every week, in Work" {
		t.Fatalf("list %q", got)
	}
	w.noTextLogged("recent", "stale one", "weekly")
}

// A saved schedule that can't be set at startup is logged, and kept.
func TestLoadAtTheCap(t *testing.T) {
	w := newWorld(t)
	w.write(entry{User: alice, Text: "later", Start: "2030-02-01T09:00:00"})
	w.h.TimerErr = errors.New("too many timers")
	w.start()
	if !strings.Contains(w.logs.String(), "<3>a saved schedule can't be set: too many timers\n") {
		t.Fatalf("logs:\n%s", w.logs)
	}
	if got := w.dm("/schedule list"); !strings.Contains(got, `1. "later"`) {
		t.Fatalf("list %q", got)
	}
	if got := w.dm("/schedule del 1"); !strings.HasPrefix(got, "Deleted") || len(w.saved()) != 0 {
		t.Fatalf("got %q", got)
	}
}

// A schedules file that can't be read stops the bot, rather than being
// overwritten.
func TestUnreadableFile(t *testing.T) {
	w := newWorld(t)
	os.WriteFile(filepath.Join(w.dir, storeName+".json"), []byte("{not json"), 0o600)
	if err := w.register(); err == nil || !strings.Contains(err.Error(), "schedules: "+filepath.Join(w.dir, storeName+".json")+" can't be read") {
		t.Fatalf("got %v", err)
	}
}

// Run by hand, the schedules are saved in the working directory, and a
// failed save refuses the schedule.
func TestWorkingDirectory(t *testing.T) {
	w := newWorld(t)
	delete(w.h.Settings, "STATE_DIRECTORY")
	t.Chdir(w.dir)
	w.start()
	w.dm(`/schedule "hi" 2030-02-01T09:00`)
	if len(w.saved()) != 1 {
		t.Fatal("not saved")
	}
	os.Remove(filepath.Join(w.dir, storeName+".json"))
	os.Mkdir(filepath.Join(w.dir, storeName+".json"), 0o700) // so the rename fails
	if got := w.dm(`/schedule "hi" 2030-02-01T09:00`); got != "Sorry, I couldn't save that schedule: I can't write to my storage. Please let my owner know." || len(w.h.Timers()) != 1 {
		t.Fatalf("got %q, %d timers", got, len(w.h.Timers()))
	}
}

// A state directory the core can't use stops the bot at startup, and
// nothing is registered. (The core's message, saying how to fix it, is
// tested in kit/state.)
func TestStateDirectory(t *testing.T) {
	w := newWorld(t)
	w.h.StoreErr = errors.New("the bot can't list and write its state directory /x")
	if err := w.register(); err == nil || err.Error() != "/schedule: the bot can't list and write its state directory /x" {
		t.Fatalf("got %v", err)
	}
	if len(w.h.IntroLines()) != 0 || len(w.h.ToolGroups()) != 0 || w.dm(`/schedule list`) != "" {
		t.Fatal("registered anyway")
	}
}

// /timer and /reminder are the same command as /schedule, and the model is
// told all three, with no tools, for a near-miss such as "/time".
func TestAliases(t *testing.T) {
	w := newWorld(t).start()
	want := []feature.ToolGroup{{Names: []string{"**schedules and reminders**: /schedule, /timer, /reminder"}}}
	if g := w.h.ToolGroups(); !reflect.DeepEqual(g, want) {
		t.Fatalf("tool groups %+v", g)
	}
	for _, cmd := range []string{"/timer", "/reminder", "/schedule"} {
		if got := w.dm(cmd + ` "hi" 2030-02-01T09:00`); !strings.HasPrefix(got, "Scheduled for ") {
			t.Fatalf("%s: got %q", cmd, got)
		}
	}
	if got := w.dm("/reminder list"); !strings.Contains(got, "1.") || !strings.Contains(got, "3.") {
		t.Fatalf("list: %q", got)
	}
	if got := w.dm("/timer help"); !strings.Contains(got, "/timer and /reminder work the same as /schedule.") {
		t.Fatalf("help: %q", got)
	}
	if a := w.h.Message(context.Background(), feature.Message{Chat: feature.Chat{User: alice}, Sender: alice, Text: "/job list", Addressed: true}); !a.IsZero() {
		t.Fatalf("/job is still a command: %+v", a)
	}
}

// The subcommands have the words people reach for; anything else that isn't
// quoted and holds no time is named back, with what to try, while one with
// a time is a schedule missing its quotes.
func TestSubcommands(t *testing.T) {
	w := newWorld(t).start()
	for range 3 {
		w.dm(`/schedule "hi" 2030-02-01 09:00`)
	}
	for _, del := range []string{"del 1", "DELETE 2", "remove 3"} {
		if got := w.dm("/schedule " + del); !strings.HasPrefix(got, "Deleted schedule ") {
			t.Errorf("%s: got %q", del, got)
		}
	}
	for _, del := range []string{"cancel 1", "rm 1"} {
		if got := w.dm("/schedule " + del); !strings.HasPrefix(got, "Schedule 1 has already run") {
			t.Errorf("%s: got %q", del, got)
		}
	}
	if got := w.dm("/schedule ls"); !strings.HasPrefix(got, "You have no schedules.") {
		t.Errorf("ls: got %q", got)
	}
	if got := w.dm("/schedule erase 1"); got != `I don't know "/schedule erase". Try /schedule list, /schedule del <number>, or /schedule help.` {
		t.Errorf("got %q", got)
	}
	if got := w.dm("/timer 10m"); got != `I don't know "/timer 10m". Try /schedule list, /schedule del <number>, or /schedule help.` {
		t.Errorf("got %q", got)
	}
	if got := w.dm("/schedule take the bins out 2030-02-01 09:00"); !strings.HasPrefix(got, "Put the message in quotes, then the time") {
		t.Errorf("got %q", got)
	}
}

// A one-off whose user may no longer post in its group is dropped at its
// time, and they are told by DM, not left to wonder.
func TestOneOffLostAccess(t *testing.T) {
	w := newWorld(t).start()
	w.dm(`/schedule "hi all" 2030-01-15T13:00 family`)
	w.h.Shared[0].Admin = false
	w.now = date("2030-01-15T13:00").Add(time.Second)
	w.fire()
	if got := w.h.Delivered(); len(got) != 0 {
		t.Fatalf("delivered %+v", got)
	}
	posts := w.h.Posts()
	if len(posts) != 1 || posts[0].Chat != (feature.Chat{User: alice}) ||
		posts[0].Text != `Your reminder "hi all" for Tue 15 Jan 2030 13:00 UTC didn't post in 🏡 Family 🎉: you may no longer schedule posts there.` {
		t.Fatalf("posts %+v", posts)
	}
	if len(w.saved()) != 0 || len(w.h.Timers()) != 0 {
		t.Fatalf("left %+v %+v", w.saved(), w.h.Timers())
	}
	w.noTextLogged("hi all")
}

// When whether its user may still post in the group can't be checked, a
// one-off is kept and tried again a minute later, within the hour, then
// dropped with a DM; a repeat skips that run. Neither is taken for a
// refusal.
func TestGroupLookupFails(t *testing.T) {
	w := newWorld(t).start()
	w.dm(`/schedule "hi all" 2030-01-15T13:00 family`)
	w.h.GroupsErr = errors.New("timeout")
	w.now = date("2030-01-15T13:00").Add(time.Second)
	w.fire()
	if got := w.h.Delivered(); len(got) != 0 {
		t.Fatalf("delivered %+v", got)
	}
	if len(w.saved()) != 1 || len(w.h.Posts()) != 0 {
		t.Fatalf("saved %+v, posts %+v", w.saved(), w.h.Posts())
	}
	equal(t, "dues", w.dues(), []string{"2030-01-15T13:01"})
	if !strings.Contains(w.logs.String(), "couldn't be checked: timeout") || strings.Contains(w.logs.String(), "may no longer schedule") {
		t.Fatalf("log %q", w.logs.String())
	}
	w.h.GroupsErr = nil
	w.now = date("2030-01-15T13:01").Add(time.Second)
	w.fire()
	if got := w.h.Delivered(); len(got) != 1 || got[0].Text != "hi all" || len(w.saved()) != 0 {
		t.Fatalf("delivered %+v, saved %+v", got, w.saved())
	}

	w = newWorld(t).start()
	w.dm(`/schedule "hi all" 2030-01-15T13:00 family`)
	w.h.GroupsErr = errors.New("timeout")
	w.now = date("2030-01-15T13:59").Add(time.Second) // the next try would be over the hour
	w.fire()
	if posts := w.h.Posts(); len(w.saved()) != 0 || len(posts) != 1 ||
		!strings.HasSuffix(posts[0].Text, "didn't post in 🏡 Family 🎉: I couldn't check that you may still schedule posts there.") {
		t.Fatalf("saved %+v, posts %+v", w.saved(), posts)
	}

	w = newWorld(t).start()
	w.dm(`/schedule "daily" 2030-01-15T13:00 every day family`)
	w.h.GroupsErr = errors.New("timeout")
	w.now = date("2030-01-15T13:00").Add(time.Second)
	w.fire()
	if len(w.h.Delivered()) != 0 || len(w.saved()) != 1 || len(w.h.Posts()) != 0 {
		t.Fatalf("delivered %+v, saved %+v, posts %+v", w.h.Delivered(), w.saved(), w.h.Posts())
	}
	equal(t, "dues", w.dues(), []string{"2030-01-16T13:00"})
}

// At a run, the group is asked about directly, not found among the user's
// groups: on Telegram after a restart, those list only groups seen since.
func TestRunAsksTheGroup(t *testing.T) {
	w := newWorld(t).start()
	w.dm(`/schedule "daily" 2030-01-15T13:00 every day family`)
	w.h.Shared = nil // not seen since the restart
	w.h.Find = func(user, id string) (feature.Group, bool, error) {
		return feature.Group{ID: id, Admin: user == alice && id == "g-family"}, true, nil
	}
	if got := w.dm("/schedule list"); !strings.Contains(got, "in 🏡 Family 🎉") || strings.Contains(got, "left it") {
		t.Fatalf("list %q", got)
	}
	w.now = date("2030-01-15T13:00").Add(time.Second)
	w.fire()
	if got := w.h.Delivered(); len(got) != 1 || got[0].Chat.GroupID != "g-family" {
		t.Fatalf("delivered %+v", got)
	}
}

// A Signal user listed in SCHEDULE_ALLOWED_USERS by number may schedule
// posts, though they post by UUID.
func TestListedByNumber(t *testing.T) {
	w := newWorld(t)
	w.h.Shared[1].Admin = false
	w.h.Settings["SCHEDULE_ALLOWED_USERS"] = "+61400000000"
	w.h.Aliases = map[string][]string{alice: {"+61400000000"}}
	w.start()
	if got := w.dm(`/schedule "hi" 2030-01-15T13:00 work`); !strings.HasPrefix(got, "Scheduled") {
		t.Fatalf("got %q", got)
	}
	if got := w.dm("/schedule list"); strings.Contains(got, "not posting") {
		t.Fatalf("list %q", got)
	}
	w.now = date("2030-01-15T13:00").Add(time.Second)
	w.fire()
	if got := w.h.Delivered(); len(got) != 1 {
		t.Fatalf("delivered %+v", got)
	}
}

func TestListGroupedByCommand(t *testing.T) {
	w := newWorld(t).start()
	for _, text := range []string{`"tea" 2030-01-16 09:00`, `"/movers close" 2030-01-16 09:00`, `"/forecast Paris" 2030-01-16 09:00`,
		`"/Movers premarket" 2030-01-16 09:00`, `"/forecast@Botty Rome" 2030-01-16 09:00`, `"lunch" 2030-01-16 09:00`,
		`"@Botty /forecast Oslo" 2030-01-16 09:00`, `"//x" 2030-01-16 09:00`} {
		if got := w.dm("/schedule " + text); !strings.HasPrefix(got, "Scheduled") {
			t.Fatalf("%s: %q", text, got)
		}
	}
	got := w.dm("/schedule list")
	var order []string
	for _, line := range strings.Split(got, "\n") {
		if line != "" {
			order = append(order, strings.SplitN(line, " Wed", 2)[0])
		}
	}
	equal(t, "list", order, []string{"Your schedules:", "**/movers**", `2. "/movers close"`, `4. "/Movers premarket"`,
		"**/forecast**", `3. "/forecast Paris"`, `7. "@Botty /forecast Oslo"`, "**Reminders**", `1. "tea"`,
		`5. "/forecast@Botty Rome"`, `6. "lunch"`, `8. "//x"`})
}

// pin, after the time and how often or after the group's name, pins what a
// schedule posts: saved, listed, said in the confirmation (or that the
// network can't), and set on what it delivers.
func TestPin(t *testing.T) {
	w := newWorld(t)
	w.h.Bot.Caps.Pin = true
	w.start()
	if got := w.dm(`/schedule "/earnings" 2030-02-01 09:00 every month pin Family`); got != "Scheduled for Fri 1 Feb 2030 09:00 UTC, then every month, in 🏡 Family 🎉, pinned." {
		t.Fatalf("got %q", got)
	}
	if got := w.dm(`/schedule "tea" 2030-01-16 09:00 Work PIN`); !strings.HasSuffix(got, ", in Work, pinned.") {
		t.Fatalf("pin after the group: %q", got)
	}
	if got := w.dm(`/schedule "/forecast pin" 2030-01-16 09:00`); !strings.HasSuffix(got, ", here.") {
		t.Fatalf("pin in the text: %q", got)
	}
	if s := w.saved(); len(s) != 3 || !s[0].Pin || !s[1].Pin || s[2].Pin {
		t.Fatalf("saved %+v", s)
	}
	if got := w.dm("/schedule list"); strings.Count(got, ", pinned") != 2 {
		t.Fatalf("list:\n%s", got)
	}
	w.now = date("2030-01-16T09:00")
	w.fire()
	w.fire()
	if len(w.h.Delivered()) != 2 {
		t.Fatalf("delivered %+v", w.h.Delivered())
	}
	for _, m := range w.h.Delivered() {
		if m.Pin != (m.Text == "tea") {
			t.Errorf("delivered %q with Pin %v", m.Text, m.Pin)
		}
	}
	w.h.Bot.Caps.Pin = false
	if got := w.dm(`/schedule "x" 2030-01-17 09:00 pin`); !strings.HasSuffix(got, ", here, unpinned: Signal can't pin posts.") {
		t.Fatalf("on a network that can't pin: %q", got)
	}
	w.h.Bot.Caps.Pin = true
	// A group whose name is or holds the word Pin is that group, unpinned.
	w.h.Shared = append(w.h.Shared, feature.Group{ID: "g-pin", Name: "Pin", Admin: true}, feature.Group{ID: "g-team", Name: "Team Pin", Admin: true})
	for _, name := range []string{"Pin", "pin", "Team Pin"} {
		if got := w.dm(`/schedule "y" 2030-01-17 09:00 ` + name); got != "Scheduled for Thu 17 Jan 2030 09:00 UTC, in "+map[string]string{"Pin": "Pin", "pin": "Pin", "Team Pin": "Team Pin"}[name]+"." {
			t.Errorf("group %q: %q", name, got)
		}
	}
	if got := w.dm(`/schedule "y" 2030-01-17 09:00 pin Team Pin`); got != "Scheduled for Thu 17 Jan 2030 09:00 UTC, in Team Pin, pinned." {
		t.Errorf("pin, then a group with Pin in its name: %q", got)
	}
}

// A pinning schedule keeps its last two posts pinned: from the third run
// on, each run asks to unpin the post of two runs before, and what is kept
// is saved.
func TestPinKeepsTwo(t *testing.T) {
	w := newWorld(t)
	w.h.Bot.Caps.Pin = true
	w.start()
	if got := w.dm(`/schedule "/earnings" 2030-01-16 09:00 every day pin`); !strings.HasSuffix(got, ", pinned.") {
		t.Fatalf("got %q", got)
	}
	var unpins []string
	for i := range 4 {
		w.now = date("2030-01-16T09:00").AddDate(0, 0, i)
		w.fire()
		d := w.h.Delivered()
		m := d[len(d)-1]
		unpins = append(unpins, fmt.Sprint(m.Unpin))
		m.Pinned(int64(101+i), m.Unpin)
	}
	equal(t, "unpins", unpins, []string{"[]", "[]", "[101]", "[102]"})
	if s := w.saved(); len(s) != 1 || !slices.Equal(s[0].Pinned, []int64{103, 104}) {
		t.Fatalf("saved %+v", s)
	}
}

// An earlier post the network couldn't unpin is remembered, and asked
// again at the next run with the others; one it did unpin is forgotten.
func TestPinRetriesAnUnpin(t *testing.T) {
	w := newWorld(t)
	w.h.Bot.Caps.Pin = true
	w.start()
	w.dm(`/schedule "/earnings" 2030-01-16 09:00 every day pin`)
	run := func(i int, sent int64, unpinned ...int64) feature.Message {
		w.now = date("2030-01-16T09:00").AddDate(0, 0, i)
		w.fire()
		d := w.h.Delivered()
		m := d[len(d)-1]
		m.Pinned(sent, unpinned)
		return m
	}
	run(0, 101)
	run(1, 102)
	if m := run(2, 103); !slices.Equal(m.Unpin, []int64{101}) { // couldn't unpin 101
		t.Fatalf("unpin %v", m.Unpin)
	}
	if m := run(3, 104, 101, 102); !slices.Equal(m.Unpin, []int64{101, 102}) {
		t.Fatalf("asked again: unpin %v", m.Unpin)
	}
	if s := w.saved(); !slices.Equal(s[0].Pinned, []int64{103, 104}) {
		t.Fatalf("saved %v", s[0].Pinned)
	}
}
