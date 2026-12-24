// Package schedule is /schedule: a user schedules anything they could post,
// in a DM with the bot or a group they share with it, once or repeating.
// At each run the text acts as if they had just posted it. Schedules are
// saved as JSON and set again when the bot starts.
package schedule

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/allow"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

const (
	// storeName is the schedules' saved state, schedules.json in the state
	// directory.
	storeName = "schedules"
	// grace is how late a one-off may run, after the bot was down or asleep;
	// later than that it is dropped.
	grace = time.Hour
	// onTime is how late a repeating run may be and still count as on time;
	// later than that it was missed, and is skipped.
	onTime = time.Minute
	// recheck is how long a one-off in a group waits to run again when
	// whether its user may still post there couldn't be checked, while it
	// is within grace of its time.
	recheck = time.Minute
	// stagger spaces runs due in the same minute in the same chat.
	stagger = 5 * time.Second
	// timerName is what the core logs for each run: never the text.
	timerName = "schedule"
	// whenLayout is how a time is shown to the user.
	whenLayout = "Mon 2 Jan 2006 15:04 MST"
)

const usage = `/schedule "<message or /command>" <time> [every <how often>] [pin] [group name]`

// entry is one schedule, as saved.
type entry struct {
	ID        int     `json:"id"`                   // its number in its user's list, never reused
	User      string  `json:"user"`                 // who scheduled it, and posts it
	Group     string  `json:"group,omitempty"`      // the group's ID; "" for the DM
	GroupName string  `json:"group_name,omitempty"` // its name when scheduled, for when the user has left it
	Text      string  `json:"text"`
	Start     string  `json:"start"`            // ISO 8601: without an offset, in the bot's time zone; RFC 9557 with a [zone]
	Every     string  `json:"every,omitempty"`  // an ISO 8601 duration, such as P1D or PT20M (or hour, day, week, month, quarter or year, as saved before durations)
	On        string  `json:"on,omitempty"`     // the weekdays it runs on, such as mon,tue,wed,thu,fri; "": every day
	Off       bool    `json:"off,omitempty"`    // paused: its runs come and go without posting
	Pin       bool    `json:"pin,omitempty"`    // what it posts is pinned in its chat, where the network can
	Pinned    []int64 `json:"pinned,omitempty"` // with Pin: the messages it pinned and hasn't unpinned, oldest first

	start  stamp
	every  *repeat   // Every and On, read; nil for a one-off
	due    time.Time // when its timer is set for
	cancel func()    // its timer's; nil if none is set
}

// savedFile is the schedules file.
type savedFile struct {
	Schedules []*entry       `json:"schedules"`
	Last      map[string]int `json:"last_id,omitempty"` // the last ID each user was given
}

// scheduler is every user's schedules, in the order they were made.
type scheduler struct {
	h     feature.Host
	posts allow.Live // who may schedule posts in a group: SCHEDULE_ALLOWED_USERS
	db    feature.Store
	loc   *time.Location
	now   func() time.Time

	mu   sync.Mutex
	all  []*entry
	last map[string]int // the last ID each user was given, so none is reused
}

// Register adds /schedule to h, and sets the saved schedules again. It
// fails, stopping the bot, if the state directory can't be listed and
// written, rather than failing at the first save.
func Register(h feature.Host) error { return register(h, time.Local, time.Now) }

func register(h feature.Host, loc *time.Location, now func() time.Time) error {
	db, err := h.Store(storeName)
	if err != nil {
		return fmt.Errorf("/schedule: %w", err)
	}
	s := &scheduler{h: h, db: db, loc: loc, now: now, last: map[string]int{}}
	settings := func() error { s.posts.Read(h.Env("SCHEDULE_ALLOWED_USERS", "")); return nil }
	settings()
	h.OnSettings(settings)
	if err := s.load(); err != nil {
		return err
	}
	for _, name := range commands {
		if err := h.Command(name, s.command); err != nil {
			return err
		}
	}
	h.IntroLineDM(`Type "/schedule" for schedules and reminders.`) // made only in a DM
	// In the prompt's list of what the bot has, for a near-miss such as
	// "/time" to be pointed here.
	h.ListCommands("schedules and reminders", commands...)
	return nil
}

// commands are the command and its aliases, all the same command.
var commands = []string{"schedule", "timer", "reminder"}

// verbs are the subcommands, by every word that names one.
var verbs = map[string]string{
	"help": "help",
	"list": "list", "ls": "list",
	"del": "del", "delete": "del", "remove": "del", "cancel": "del", "rm": "del",
	"off": "off", "pause": "off", "stop": "off",
	"on": "on", "resume": "on", "start": "on",
}

// load reads the saved schedules and sets their timers. A file that can't
// be read stops the bot, rather than being overwritten by the next save.
func (s *scheduler) load() error {
	var f savedFile
	if _, err := s.db.Load(&f); err != nil {
		return fmt.Errorf("schedules: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.Last != nil {
		s.last = f.Last
	}
	type userID struct {
		user string
		id   int
	}
	taken := map[userID]bool{}
	for i, e := range f.Schedules {
		if bad := e.malformed(s.loc); bad != "" {
			logx.Errorf("%s.json: entry %d skipped: %s; it will be removed at the next save", storeName, i+1, bad)
			continue
		}
		if k := (userID{e.User, e.ID}); e.ID > 0 && !taken[k] {
			taken[k] = true
			s.last[e.User] = max(s.last[e.User], e.ID)
		} else {
			e.ID = 0 // given one below, once every ID in use is known
		}
		s.all = append(s.all, e)
	}
	for _, e := range s.all {
		if e.ID == 0 {
			s.last[e.User]++
			e.ID = s.last[e.User]
		}
		if err := s.arm(e, e.first(s.now())); err != nil {
			logx.Errorf("a saved schedule can't be set: %v", err)
		}
	}
	logx.Noticef("loaded %d schedules", len(s.all))
	return nil
}

// malformed says what is wrong with a saved entry, naming the field and
// never its value, and sets its start; "" if nothing is.
func (e *entry) malformed(loc *time.Location) string {
	var ok bool
	switch {
	case e == nil:
		return "empty"
	case e.User == "":
		return "no user"
	case e.Text == "":
		return "no text"
	case e.Every == "" && e.On != "":
		return "on without every"
	}
	if e.Every != "" {
		r, ok := loadRepeat(e.Every, e.On)
		if !ok {
			return "bad every or on"
		}
		e.every = &r
	}
	if e.start, _, ok = parseTime(e.Start, loc); !ok {
		return "bad start"
	}
	return ""
}

// first is e's first run from now: a one-off's own time, past or not, so
// that a late one is judged when it runs; a repeat's next time to come.
func (e *entry) first(now time.Time) time.Time {
	at := e.start.at()
	if e.every == nil || at.After(now) && e.every.runsOn(at, e.start.loc) {
		return at
	}
	return next(e.start, *e.every, now) // a start to come, but not on one of its weekdays, moves to the next that is
}

// save writes every schedule, whole. s.mu is held.
func (s *scheduler) save() error { return s.db.Save(savedFile{Schedules: s.all, Last: s.last}) }

// arm sets e's timer for t, or, if another schedule in the same chat is
// set for then, the first of t, t+5s, t+10s, … that none is, so a chat's
// 9:00 reports go out one after another, not at once. s.mu is held.
func (s *scheduler) arm(e *entry, t time.Time) error {
	taken := map[int64]bool{} // by instant, whatever zone each is in
	for _, x := range s.all {
		if x != e && x.cancel != nil && x.chat() == e.chat() {
			taken[x.due.UnixNano()] = true
		}
	}
	e.due = t
	for taken[e.due.UnixNano()] {
		e.due = e.due.Add(stagger)
	}
	cancel, err := s.h.At(timerName, e.due, func(ctx context.Context, due time.Time) { s.run(ctx, e, due) })
	e.cancel = cancel
	return err
}

// run is e's timer, due at dueAt: it delivers e's text if settle says to,
// and, in a group, if its user may still schedule posts there. A one-off
// is deleted only once that is decided: one whose user may no longer post
// there is dropped, its owner told by DM; one where that couldn't be
// checked runs again a minute later, while within grace of its time, and
// is then dropped the same way. A repeat skips the run either way.
func (s *scheduler) run(ctx context.Context, e *entry, dueAt time.Time) {
	// A timer is no chat's, so its lines name the network of e's chat.
	ctx = logx.With(ctx, logx.For(s.h.Net(e.chat()).Name))
	log := logx.Ctx(ctx)
	if !s.settle(ctx, e, dueAt) {
		return
	}
	if e.Group != "" {
		ok, err := s.mayPost(ctx, e.User, e.Group)
		switch {
		case ok:
		case err != nil && e.every != nil:
			log.Warnf("a scheduled post skipped: whether its user may still schedule posts in the group couldn't be checked: %v", err)
			return
		case err != nil && s.recheck(e):
			log.Warnf("a one-off schedule waits %s: whether its user may still schedule posts in the group couldn't be checked: %v", recheck, err)
			return
		case err != nil:
			log.Warnf("a one-off schedule was dropped: whether its user may still schedule posts in the group couldn't be checked: %v", err)
			s.drop(ctx, e, "I couldn't check that you may still schedule posts there")
			return
		default:
			log.Infof("a scheduled post dropped: its user may no longer schedule posts in the group (SCHEDULE_ALLOWED_USERS)")
			if e.every == nil {
				s.drop(ctx, e, "you may no longer schedule posts there")
			}
			return
		}
	}
	if e.every == nil {
		s.mu.Lock()
		there := s.remove(ctx, e)
		s.mu.Unlock()
		if !there {
			return // deleted while its group was asked about
		}
	}
	msg := feature.Message{Chat: e.chat(), Sender: e.User, Text: fill(e.Text, dueAt, e.start.loc)}
	if e.Pin {
		s.mu.Lock()
		if n := len(e.Pinned) - (keepPinned - 1); n > 0 {
			msg.Unpin = slices.Clone(e.Pinned[:n]) // all but the newest kept, once this run's is pinned
		}
		s.mu.Unlock()
		msg.Pin, msg.Pinned = true, func(sent int64, unpinned []int64) { s.notePinned(ctx, e, sent, unpinned) }
	}
	s.h.Deliver(msg)
}

// keepPinned is how many of a schedule's posts stay pinned: a run pins its
// post, and unpins the one this many runs before.
const keepPinned = 2

// maxPinned caps the posts a schedule remembers pinned, for ones it keeps
// failing to unpin: the oldest past it are forgotten.
const maxPinned = 10

// notePinned keeps sent as e's newest pinned post, and forgets those the
// network unpinned (one it couldn't is asked again at the next run); saved,
// unless e was deleted meanwhile.
func (s *scheduler) notePinned(ctx context.Context, e *entry, sent int64, unpinned []int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.Pinned = slices.DeleteFunc(slices.Clone(e.Pinned), func(m int64) bool { return slices.Contains(unpinned, m) })
	e.Pinned = append(e.Pinned, sent)
	if n := len(e.Pinned); n > maxPinned {
		e.Pinned = slices.Clone(e.Pinned[n-maxPinned:])
	}
	if !slices.Contains(s.all, e) {
		return
	}
	if err := s.save(); err != nil {
		logx.Ctx(ctx).Errorf("schedules not saved: %v", err)
	}
}

// recheck sets one-off e to run again in a minute, if it is still saved
// and that is within grace of its time, and reports whether it did.
func (s *scheduler) recheck(e *entry) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := s.now().Add(recheck)
	if !slices.Contains(s.all, e) || at.Sub(e.start.at()) >= grace {
		return false
	}
	return s.arm(e, at) == nil
}

// drop deletes one-off e, which didn't post in its group, if it is still
// saved, and tells its owner why by DM.
func (s *scheduler) drop(ctx context.Context, e *entry, why string) {
	s.mu.Lock()
	there := s.remove(ctx, e)
	s.mu.Unlock()
	if there {
		s.h.Post(feature.Post{Chat: feature.Chat{User: e.User}, Text: "Your reminder \"" + txt.Clamp(strings.Join(strings.Fields(e.Text), " "), 80) +
			"\" for " + e.when(e.start.at()) + " didn't post in " + e.GroupName + ": " + why + "."})
	}
}

// remove deletes e, saving the rest, and reports whether it was there.
// s.mu is held.
func (s *scheduler) remove(ctx context.Context, e *entry) bool {
	if !slices.Contains(s.all, e) {
		return false
	}
	s.all = slices.DeleteFunc(s.all, func(x *entry) bool { return x == e })
	if err := s.save(); err != nil {
		logx.Ctx(ctx).Errorf("schedules not saved: %v", err)
	}
	return true
}

// mayPost reports whether user may schedule posts in group: by
// SCHEDULE_ALLOWED_USERS, as listed by any ID they go by, or as one of
// its admins or mods, the group asked of its network directly. err is a
// lookup that failed, which leaves it false but decides nothing.
func (s *scheduler) mayPost(ctx context.Context, user, group string) (ok bool, err error) {
	ok = s.posts.Allows(func() (bool, bool) {
		var g feature.Group
		g, _, err = s.h.Group(ctx, user, group)
		return g.Admin, g.Mod
	}, s.h.IDs(user)...)
	return ok, err
}

// role is g's Admin and Mod, for Allows.
func role(g feature.Group) func() (bool, bool) { return func() (bool, bool) { return g.Admin, g.Mod } }

// settle settles e's run that was due at dueAt, and reports whether to
// deliver it: a one-off is dropped if it is an hour late, its owner told
// by DM, and is otherwise left for run to delete; a repeat is set again,
// worked out from the clock, and skips a run it missed. A paused schedule delivers nothing: a repeat is
// still set again, and a one-off is deleted, its owner not told, as they
// paused it.
func (s *scheduler) settle(ctx context.Context, e *entry, dueAt time.Time) (deliver bool) {
	log := logx.Ctx(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains(s.all, e) {
		return false // deleted as it came due
	}
	now := s.now()
	late := now.Sub(dueAt)
	e.cancel = nil
	if e.every != nil {
		after := now
		if dueAt.After(now) { // the clock went back
			after = dueAt
		}
		if err := s.arm(e, next(e.start, *e.every, after)); err != nil {
			log.Errorf("a repeating schedule can't be set again: %v", err)
		}
		switch {
		case e.Off:
			log.Debugf("a paused schedule skipped a run")
			return false
		case late >= onTime:
			log.Infof("a repeating schedule skipped a run missed by %s", late.Round(time.Second))
			return false
		}
		return true
	}
	if e.Off || late >= grace {
		s.remove(ctx, e)
	}
	if e.Off {
		log.Debugf("a paused one-off schedule was dropped at its time")
		return false
	}
	if late >= grace {
		log.Warnf("a one-off schedule was dropped: it was due %s ago", late.Round(time.Minute))
		s.h.Post(feature.Post{Chat: feature.Chat{User: e.User}, Text: "I was offline at " + dueAt.In(s.loc).Format(whenLayout) + ", so your reminder \"" +
			txt.Clamp(strings.Join(strings.Fields(e.Text), " "), 80) + "\" didn't post."})
		return false
	}
	return true
}

func (e *entry) chat() feature.Chat {
	if e.Group != "" {
		return feature.Chat{GroupID: e.Group}
	}
	return feature.Chat{User: e.User}
}

// command answers /schedule, in a DM only: the network only passes on a DM
// from someone its <NETWORK>_DM_USERS allows.
func (s *scheduler) command(ctx context.Context, m feature.Message, args string) feature.Action {
	if m.Chat.GroupID != "" {
		return answer("Schedules are made in a DM with me. /schedule help there says how.")
	}
	word, rest := cutField(args)
	switch verbs[strings.ToLower(word)] {
	case "help":
		return answer(s.help())
	case "list":
		return answer(s.list(ctx, m.Sender))
	case "del":
		return answer(s.del(ctx, m.Sender, rest))
	case "off", "on":
		return answer(s.pause(ctx, m.Sender, rest, verbs[strings.ToLower(word)] == "off"))
	}
	q, _ := utf8.DecodeRuneInString(args)
	switch {
	case args == "":
		return answer(s.help())
	case !strings.ContainsRune(quotes, q) && !s.looksLikeASchedule(args):
		name, _, _ := feature.ParseCommand(m.Text)
		return answer("I don't know \"/" + cmp.Or(name, "schedule") + " " + txt.Clamp(word, 30) + "\". " +
			"Try /schedule list, /schedule del <number>, or /schedule help.")
	}
	return answer(s.add(ctx, m, args))
}

// looksLikeASchedule reports whether args, which don't start with a quote,
// hold a time, so that they are a new schedule missing its quotes rather
// than an unknown subcommand.
func (s *scheduler) looksLikeASchedule(args string) bool {
	for w := range strings.FieldsSeq(args) {
		if _, _, ok := parseTime(w, s.loc); ok || isDate(w) {
			return true
		}
	}
	return false
}

// example is the current time, as the help and the errors show a time.
func (s *scheduler) example() string { return s.now().In(s.loc).Format(exampleLayout) }

// examples are the help's schedules to copy, each at the current time:
// one in New York's time zone, which keeps its clock through daylight
// saving, and the same time at New York's offset now, which stays fixed;
// every day, so they show a repeat; then four in the bot's zone that
// repeat otherwise: every 3 days, every weekday, every 20 minutes on a
// range of days (tue-sat), and on a list of days (mon,wed,fri). Where New York
// can't be loaded, the first two are in the bot's zone, and at its offset
// now.
func (s *scheduler) examples() []string {
	loc, zone := s.loc, ""
	if ny, err := time.LoadLocation("America/New_York"); err == nil {
		loc, zone = ny, " [New York]"
	}
	now, here := s.now().In(loc), s.example()
	return []string{
		`/schedule "hello" ` + now.Format(exampleLayout) + zone + " every day",
		`/schedule "hello" ` + now.Format(exampleLayout+"-07:00") + " every day",
		`/schedule "hello" ` + here + " every 3 days",
		`/schedule "hello" ` + here + " every weekday",
		`/schedule "hello" ` + here + " every 20 minutes on tue-sat",
		`/schedule "hello" ` + here + " every mon,wed,fri",
	}
}

func answer(text string) feature.Action { return feature.Action{Answer: text} }

func (s *scheduler) help() string {
	example := s.example()
	return strings.Join([]string{
		"Schedule a message, or a /command, to post as if you'd sent it:\n\n" + usage,
		"Copy and edit one of these, which have the time now: the first in a time zone, the second at a fixed offset, " +
			"the others repeating every few days, every weekday, every few minutes on a range of days, and on a list of days:\n" +
			strings.Join(s.examples(), "\n"),
		"- The time is a date and time in my time zone (" + s.now().In(s.loc).Format("MST") +
			"), with an offset, like " + example + "+10:00, or in a time zone, like " + example +
			" [New York] or " + example + "[America/New_York], which follows that zone's daylight saving.",
		"- Without a group name it's posted here. A message that @mentions me gets my answer.",
		"- How often: every day, every 3 days, every 2 weeks, every 2 months, every quarter, every year, every 20 minutes, " +
			"every weekday, every tue-sat or every mon,wed,fri; every 20 minutes on weekdays; or an ISO 8601 duration, like every P3D or every PT20M.",
		"- A monthly schedule from the 31st runs on the last day of shorter months.",
		"- {years since 2022-08-18} in the text is posted as the whole years since that date, like 4th, for a birthday or an anniversary.",
		"- pin, after the time and how often, pins what it posts, where the bot may pin (not on Signal).",
		"/schedule list: your schedules, numbered, grouped by the command each runs",
		"/schedule off <number>: pause one, and /schedule on <number> to resume it",
		"/schedule del <number>: delete one",
		"/timer and /reminder work the same as /schedule.",
	}, "\n\n")
}

// add makes a schedule from args.
func (s *scheduler) add(ctx context.Context, m feature.Message, args string) string {
	r, problem := parse(args, s.loc, s.example())
	if problem != "" {
		return problem
	}
	if s.schedulesItself(m.Chat, r.text) {
		return "A schedule can't make schedules."
	}
	if bad := badPlaceholder(r.text); bad != "" {
		return bad + " isn't a date I can read: write it as {years since 2022-08-18}."
	}
	now := s.now()
	e := &entry{User: m.Sender, Text: r.text, Start: r.start, start: r.at, every: r.every, Pin: r.pin}
	if r.every != nil {
		e.Every, e.On = r.every.ISO(), r.every.Days()
	}
	if e.every == nil && !e.start.at().After(now) {
		return "That time has passed."
	}
	where := "here"
	for _, try := range r.tries { // a group named "Pin", "Pin Club" or "Team Pin" is that group
		if _, problem := s.findGroup(ctx, m.Sender, try.name); problem == "" {
			r.group, e.Pin = try.name, try.pin
			break
		}
	}
	if r.group != "" {
		g, problem := s.findGroup(ctx, m.Sender, r.group)
		if problem != "" {
			return problem
		}
		if !s.posts.Allows(role(g), s.h.IDs(m.Sender)...) {
			if who := s.posts.Who(); who != "" {
				return "Only " + g.Name + "'s " + who + " can schedule posts there."
			}
			return "Scheduling posts in groups isn't open to you."
		}
		e.Group, e.GroupName, where = g.ID, g.Name, "in "+g.Name
	}
	first := e.first(now)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.arm(e, first); err != nil {
		logx.Ctx(ctx).Warnf("schedule refused: %v", err)
		return "Sorry, I can't take more schedules right now."
	}
	s.last[e.User]++
	e.ID = s.last[e.User]
	s.all = append(s.all, e)
	if err := s.save(); err != nil {
		logx.Ctx(ctx).Errorf("schedules not saved: %v", err)
		e.cancel()
		s.all = s.all[:len(s.all)-1]
		s.last[e.User]--
		return "Sorry, I couldn't save that schedule: I can't write to my storage. Please let my owner know."
	}
	repeat := ""
	if e.every != nil {
		repeat = ", then " + e.every.String()
	}
	pinned := ""
	switch {
	case e.Pin && s.h.Net(e.chat()).Caps.Pin:
		pinned = ", pinned"
	case e.Pin:
		pinned = ", unpinned: " + networkName(s.h.Net(e.chat()).Name) + " can't pin posts"
	}
	return "Scheduled for " + e.when(first) + repeat + ", " + where + pinned + "."
}

// schedulesItself reports whether text is /schedule, even after @mentions
// of the bot, which the core strips when the text is delivered. It matches
// them as the core does: the longest name first, on a word boundary.
func (s *scheduler) schedulesItself(chat feature.Chat, text string) bool {
	name, ok := s.runs(chat, text)
	return ok && slices.Contains(commands, name)
}

// runs is the /command text runs when it is delivered in chat, after
// any leading @mentions of the bot, which the core takes out first; ok is
// false for text that doesn't start with one.
func (s *scheduler) runs(chat feature.Chat, text string) (string, bool) {
	names := []string{"@" + s.h.Net(chat).Bot, "@signalbot"}
	slices.SortFunc(names, func(a, b string) int { return utf8.RuneCountInString(b) - utf8.RuneCountInString(a) })
	for t := strings.TrimSpace(text); ; {
		rest, ok := "", false
		for _, n := range names {
			if rest, ok = cutAt(t, n); ok {
				break
			}
		}
		if !ok {
			name, _, ok := feature.ParseCommand(t)
			return name, ok
		}
		t = strings.TrimSpace(rest)
	}
}

// cutAt is t after a leading @name, matched ignoring capitals and only when
// no letter, digit or '_' follows it.
func cutAt(t, name string) (string, bool) {
	rs, n := []rune(t), utf8.RuneCountInString(name)
	if n < 2 || len(rs) < n || strings.ToLower(string(rs[:n])) != strings.ToLower(name) {
		return "", false
	}
	if len(rs) > n && (unicode.IsLetter(rs[n]) || unicode.IsDigit(rs[n]) || rs[n] == '_') {
		return "", false
	}
	return string(rs[n:]), true
}

// findGroup is the group the user shares with the bot called name, ignoring
// capitals: an exact match, else one ignoring emoji, symbols and extra
// spaces. It returns what is wrong, for the user, if there isn't just one.
func (s *scheduler) findGroup(ctx context.Context, user, name string) (feature.Group, string) {
	gs, err := s.h.Groups(ctx, user)
	if err != nil {
		logx.Ctx(ctx).Warnf("listing groups failed: %v", err)
		return feature.Group{}, "Sorry, I couldn't look up your groups right now."
	}
	match := func(same func(g feature.Group) bool) []feature.Group {
		var out []feature.Group
		for _, g := range gs {
			if same(g) {
				out = append(out, g)
			}
		}
		return out
	}
	found := match(func(g feature.Group) bool { return strings.EqualFold(strings.TrimSpace(g.Name), name) })
	if p := plain(name); len(found) == 0 && p != "" {
		found = match(func(g feature.Group) bool { return plain(g.Name) == p })
	}
	switch {
	case len(found) == 1:
		return found[0], ""
	case len(found) > 1:
		return feature.Group{}, "More than one of your groups is called " + name + ": " + names(found) + ". Rename one, then try again."
	case len(gs) == 0:
		return feature.Group{}, "We aren't in any groups together."
	}
	return feature.Group{}, "We aren't in a group called " + name + " together. Your groups with me: " + names(gs) + "."
}

func names(gs []feature.Group) string {
	var out []string
	for _, g := range gs {
		out = append(out, g.Name)
	}
	return strings.Join(out, ", ")
}

// when is t, one of e's runs, as the user is shown it: in e's own time zone,
// named, if it has one, such as "Tue 1 Dec 2026 16:30 EST (New York time)".
func (e *entry) when(t time.Time) string {
	if name := zoneName(e.Start); name != "" {
		return t.Format(whenLayout) + " (" + name + ")"
	}
	return t.Format(whenLayout)
}

// mine is the user's schedules, in order. s.mu is held.
func (s *scheduler) mine(user string) []*entry {
	var out []*entry
	for _, e := range s.all {
		if e.User == user {
			out = append(out, e)
		}
	}
	return out
}

// list shows the user's schedules, each with its ID and next run.
func (s *scheduler) list(ctx context.Context, user string) string {
	s.mu.Lock()
	mine := s.mine(user)
	s.mu.Unlock()
	if len(mine) == 0 {
		return "You have no schedules. /schedule help says how to make one."
	}
	var current map[string]feature.Group // the user's groups, by ID
	if slices.ContainsFunc(mine, func(e *entry) bool { return e.Group != "" }) {
		gs, err := s.h.Groups(ctx, user)
		if err != nil {
			logx.Ctx(ctx).Warnf("listing groups failed: %v", err)
		} else {
			current = map[string]feature.Group{}
			for _, g := range gs {
				current[g.ID] = g
			}
		}
	}
	asked, unsure := map[string]bool{}, map[string]bool{} // unsure: groups that couldn't be asked about
	for _, e := range mine {
		// Groups may list only some (on Telegram, those seen since the bot
		// started), so one it leaves out is asked about directly.
		if _, ok := current[e.Group]; e.Group == "" || ok || current == nil || asked[e.Group] {
			continue
		}
		asked[e.Group] = true
		switch g, in, err := s.h.Group(ctx, user, e.Group); {
		case err != nil:
			logx.Ctx(ctx).Warnf("looking up a group failed: %v", err)
			unsure[e.Group] = true
		case in:
			current[e.Group] = g
		}
	}
	now := s.now()
	var b strings.Builder
	b.WriteString("Your schedules:")
	section := ""
	ordered, heads := s.grouped(mine)
	for _, e := range ordered {
		if h := heads[e]; h != section {
			b.WriteString("\n\n**" + h + "**")
			section = h
		}
		text := txt.Clamp(strings.Join(strings.Fields(e.Text), " "), 80)
		fmt.Fprintf(&b, "\n%d. \"%s\" %s", e.ID, text, e.when(e.first(now)))
		if e.every != nil {
			b.WriteString(", " + e.every.String())
		}
		switch g, ok := current[e.Group]; {
		case e.Group == "":
			b.WriteString(", here")
		case ok && !s.posts.Allows(role(g), s.h.IDs(user)...):
			b.WriteString(", in " + cmp.Or(g.Name, e.GroupName) + " (not posting: you may no longer schedule posts there)")
		case ok || current == nil || unsure[e.Group]:
			b.WriteString(", in " + cmp.Or(g.Name, e.GroupName))
		default:
			b.WriteString(", in " + e.GroupName + " (you've left it, so it won't post)")
		}
		if e.Pin {
			b.WriteString(", pinned")
		}
		if e.Off {
			b.WriteString(" (paused)")
		}
	}
	return b.String()
}

// networkName is a network's name as people write it: "Signal" for
// "signal"; "this network" for none.
func networkName(n string) string {
	if n == "" {
		return "this network"
	}
	r, size := utf8.DecodeRuneInString(n)
	return string(unicode.ToUpper(r)) + n[size:]
}

// heading is the group /schedule list shows e under: the command its text
// starts with, such as "/movers" (after any @mention of the bot), or
// "Reminders" for a text to post. Only a name a command can have counts,
// so "/forecast@Botty" or "//x", which are posted as written, are
// reminders.
func (s *scheduler) heading(e *entry) string {
	if name, ok := s.runs(e.chat(), e.Text); ok && commandName.MatchString(name) {
		return "/" + name
	}
	return "Reminders"
}

// commandName is what a command's name may be (feature.Host.Command).
var commandName = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// grouped is the schedules in the order /schedule list shows them, each
// with its heading: those of each command together, the commands in the
// order of their first schedule, then the reminders; each group in its own
// order.
func (s *scheduler) grouped(mine []*entry) ([]*entry, map[*entry]string) {
	heads, first := map[*entry]string{}, map[string]int{}
	for i, e := range mine {
		h := s.heading(e)
		heads[e] = h
		if _, ok := first[h]; !ok && h != "Reminders" {
			first[h] = i
		}
	}
	rank := func(e *entry) int {
		if r, ok := first[heads[e]]; ok {
			return r
		}
		return len(mine) // reminders last
	}
	out := slices.Clone(mine)
	slices.SortStableFunc(out, func(a, b *entry) int { return cmp.Compare(rank(a), rank(b)) })
	return out, heads
}

// pause pauses (off) or resumes the user's schedule with the number their
// list shows: a paused one keeps its times, and its runs post nothing; a
// paused one-off is dropped when its time comes.
func (s *scheduler) pause(ctx context.Context, user, arg string, off bool) string {
	verb := map[bool]string{true: "off", false: "on"}[off]
	n, err := strconv.Atoi(arg)
	if err != nil {
		return "Say which one: /schedule " + verb + " <number>, from /schedule list."
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.all, func(e *entry) bool { return e.User == user && e.ID == n })
	if i < 0 {
		return fmt.Sprintf("You don't have a schedule %d. /schedule list shows yours.", n)
	}
	e := s.all[i]
	text := txt.Clamp(strings.Join(strings.Fields(e.Text), " "), 80)
	if e.Off == off {
		return fmt.Sprintf("Schedule %d is already %s: \"%s\".", n, map[bool]string{true: "paused", false: "on"}[off], text)
	}
	e.Off = off
	if err := s.save(); err != nil {
		e.Off = !off
		logx.Ctx(ctx).Errorf("schedules not saved, so none was changed: %v", err)
		return "Sorry, I couldn't change that schedule: I can't write to my storage. Please let my owner know."
	}
	if off {
		return fmt.Sprintf("Paused schedule %d: \"%s\". /schedule on %d resumes it.", n, text, n)
	}
	return fmt.Sprintf("Resumed schedule %d: \"%s\", next %s.", n, text, e.when(e.first(s.now())))
}

// del deletes the user's schedule with the number their list shows. The
// numbers never change or come back, so one that has run since the list
// can't name another.
func (s *scheduler) del(ctx context.Context, user, arg string) string {
	n, err := strconv.Atoi(arg)
	if err != nil {
		return "Say which one: /schedule del <number>, from /schedule list."
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.all, func(e *entry) bool { return e.User == user && e.ID == n })
	switch {
	case i < 0 && n >= 1 && n <= s.last[user]:
		return fmt.Sprintf("Schedule %d has already run or been deleted. /schedule list shows yours.", n)
	case i < 0:
		return fmt.Sprintf("You don't have a schedule %d. /schedule list shows yours.", n)
	}
	e := s.all[i]
	old := s.all
	s.all = slices.DeleteFunc(slices.Clone(old), func(x *entry) bool { return x == e })
	if err := s.save(); err != nil {
		s.all = old
		logx.Ctx(ctx).Errorf("schedules not saved, so none was deleted: %v", err)
		return "Sorry, I couldn't delete that schedule: I can't write to my storage. Please let my owner know."
	}
	if e.cancel != nil {
		e.cancel()
	}
	return fmt.Sprintf("Deleted schedule %d: \"%s\".", n, txt.Clamp(strings.Join(strings.Fields(e.Text), " "), 80))
}
