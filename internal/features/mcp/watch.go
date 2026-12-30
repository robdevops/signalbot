package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

// A watch's limits.
const (
	maxWatches = 8       // live in one chat, per addon
	maxSent    = 64      // the addon's messages a reply watch knows replies to
	maxPattern = 1 << 10 // a pattern's size, in characters, as addon/schema.json counts
	maxWatchID = 64      // an ID's size, in characters
	maxGuard   = 500     // a guard's size, in runes
	maxMatches = 256     // matched messages waiting for the watch worker, per addon
	claimLife  = 48 * time.Hour
	leaseLife  = 24 * time.Hour
	// maxWatchMax is the most an addon block's watch_max may be.
	maxWatchMax = 48 * time.Hour
	tombLife    = 10 * time.Minute
)

// watchRate caps the watch worker's calls in each chat; a match past it
// waits its turn. Tests change it.
var watchRate = rateConfig{PerMinute: 120, Burst: 20}

// watch is a live watch: an addon's claim, until Until, on the messages
// matching Pattern in one chat that the bot gets while it lasts, and the
// edits of those sent from Since on. With Replies, only addressed replies
// to the addon's own messages sent while it lives, in Sent, are taken, and
// Pattern may be empty.
type watch struct {
	ID       string    `json:"id"`
	Chat     string    `json:"chat"` // the chat's pseudonym; its lease names the chat
	Pattern  string    `json:"pattern"`
	Tool     string    `json:"tool"`
	Guard    string    `json:"guard,omitempty"`
	Since    int64     `json:"since"` // the Timestamp of the command that made it, by its sender's clock: only for edits
	Until    time.Time `json:"until"`
	Pictures []int64   `json:"pictures,omitempty"` // when the bot's messages with the command's pictures were sent, as Quote.Sent names them
	Replies  bool      `json:"replies,omitempty"`
	Reacts   bool      `json:"reactions,omitempty"` // also reactions to the addon's messages it knows
	Sent     []int64   `json:"sent,omitempty"`      // a reply watch's: when the addon's messages were sent, as Quote.Sent names them; the last maxSent
	Over     string    `json:"over,omitempty"`      // the answer, for overLife after it ends, to a reply to the addon's messages it knew

	key string         // the chat's key
	re  *regexp.Regexp // Pattern
}

// claimKey names a message a watch took: its chat's key, its sender's
// pseudonym and when it was sent.
type claimKey struct {
	Chat   string `json:"chat"`
	Sender string `json:"sender"`
	Sent   int64  `json:"sent"`
}

// claim is a message a watch took, whose edits go to the same tool.
type claim struct {
	claimKey
	Tool    string    `json:"tool"`
	Got     int64     `json:"got"` // when the bot got it, in Unix seconds
	Expires time.Time `json:"expires"`
}

// lease is a chat an addon may post and react in, until it expires.
type lease struct {
	Chat    feature.Chat `json:"chat"`
	Expires time.Time    `json:"expires"`
	// Pass, for a DM, is the c_… pseudonym of the group, as the addon
	// block's chats lists it by ID, whose command or press gave the DM's
	// person a DM pass for this addon (dm_from_groups), which lasts as the
	// lease does; "" for none.
	Pass string `json:"pass,omitempty"`
}

// match is a message a watch took, for the watch worker.
type match struct {
	msg   feature.Message
	tool  string
	at    time.Time // when the bot got it
	first int64     // for an edit, when the bot got the original, in Unix seconds; 0 if unknown
	due   time.Time // when the worker may call its tool, within its chat's rate
	tries int       // calls that failed with the server down
	// reaction, for a reaction a watch took: the call's arguments are it,
	// and msg is the message reacted to, from the reactor.
	reaction *feature.Reaction
	// report, for a post's report: the call's arguments are it, with no
	// context, and msg names only the post's chat.
	report *ext.Report
	offer  *offer // a failed DM post's report's: the DM pass offered there, which its answer may give
	log    logx.L // for its chat's lines: the log of the core's work for the message
}

// reacted passes a reaction to one of the addon's own messages to the
// first of the chat's live watches that takes reactions and knows the
// message, and reports whether one did.
func (a *addon) reacted(ctx context.Context, e feature.Event) bool {
	r := e.Reaction
	if r == nil || !r.Bot || r.Sent == 0 || e.By.ID == "" || !a.allows(e.Chat) {
		return false
	}
	now := a.now()
	tool := ""
	a.mu.Lock()
	for _, w := range a.watches[e.Chat.Key()] {
		if w.Reacts && now.Before(w.Until) && slices.Contains(w.Sent, r.Sent) {
			tool = w.Tool
			break
		}
	}
	if tool != "" {
		a.renewLocked(e.Chat, now)
	}
	a.mu.Unlock()
	if tool == "" {
		return false
	}
	a.changed()
	m := feature.Message{Chat: e.Chat, Sender: e.By.ID, Name: e.By.Name, Handle: e.By.Handle, Timestamp: r.Sent}
	select {
	case a.matches <- match{msg: m, tool: tool, at: now, reaction: r, log: logx.Ctx(ctx)}:
	default:
		logx.Ctx(ctx).Warnf("addon %s: watch queue full, a reaction dropped", a.server)
	}
	return true
}

// event is the OnEvent hook: a change in a group's members takes back the
// DM passes it gave those who left (left); a reaction goes to the first
// addon whose watch takes it. Nothing is ever sent for either.
func (k *keeper) event(ctx context.Context, e feature.Event) string {
	if e.Members != nil {
		for _, a := range k.addons {
			a.left(ctx, e)
		}
		return ""
	}
	for _, a := range k.addons {
		if a.reacted(ctx, e) {
			break
		}
	}
	return ""
}

// A match whose call finds the server down waits for it to start again, up
// to downWait, and is dropped after maxTries such calls.
const (
	downWait = time.Minute
	maxTries = 3
)

// lease lets the addon post in chat for the next leaseLife, keeping its
// DM pass, if it holds a live one.
func (a *addon) lease(chat feature.Chat) {
	now := a.now()
	a.mu.Lock()
	a.renewLocked(chat, now)
	a.mu.Unlock()
	a.changed()
}

// renewLocked leases chat for leaseLife from now. A live lease's DM pass
// is kept, so it lasts leaseLife from the person's last use of the addon;
// a lapsed one's is gone. a.mu is held.
func (a *addon) renewLocked(chat feature.Chat, now time.Time) {
	id := a.chatID(chat)
	l := lease{Chat: chat, Expires: now.Add(leaseLife)}
	if old, ok := a.leases[id]; ok && now.Before(old.Expires) {
		l.Pass = old.Pass
	}
	a.leases[id] = l
}

// watch makes the watch spec asks for in m's chat, after the command,
// press or matched message m, and returns it, or nil if it is refused,
// which is logged without the pattern. One with the ID of a live watch in
// the chat replaces it, keeping the addon's messages it knew.
func (a *addon) watch(ctx context.Context, m feature.Message, spec ext.Watch) *watch {
	log := logx.Ctx(ctx)
	refuse := func(why string) *watch {
		log.Warnf("MCP server %s: a watch refused: %s", a.server, why)
		return nil
	}
	now := a.now()
	until, err := time.Parse(time.RFC3339, spec.Until)
	var re *regexp.Regexp
	switch {
	case !a.cfg.Watch:
		return refuse("the addon block doesn't allow watch")
	case spec.ID == "" || utf8.RuneCountInString(spec.ID) > maxWatchID:
		return refuse("its id is empty or too long")
	case !a.bot[spec.Tool]:
		return refuse("its tool isn't one the bot may call")
	case utf8.RuneCountInString(spec.Pattern) > maxPattern:
		return refuse("its pattern is over 1,024 characters")
	case err != nil:
		return refuse("its until isn't an RFC 3339 time")
	case !until.After(now):
		return refuse("its until has passed")
	}
	if re, err = regexp.Compile(spec.Pattern); err != nil {
		return refuse("its pattern isn't RE2")
	}
	if !spec.Replies && ordinary(re) { // a reply to the addon's own message is meant for it
		return refuse("its pattern matches ordinary chat")
	}
	if latest := now.Add(a.cfg.watchMax); until.After(latest) {
		until = latest
	}
	w := &watch{ID: spec.ID, Chat: a.chatID(m.Chat), Pattern: spec.Pattern, Tool: spec.Tool, Guard: txt.Clamp(strings.TrimSpace(spec.Guard), maxGuard), Over: txt.Clamp(strings.TrimSpace(spec.Over), maxGuard),
		Since: m.Timestamp, Until: until, Replies: spec.Replies, Reacts: spec.Reactions, key: m.Chat.Key(), re: re}
	a.mu.Lock()
	tomb := w.Chat + "\x00" + w.ID
	if t, ok := a.tombs[tomb]; ok && now.Before(t) {
		delete(a.tombs, tomb)
		a.mu.Unlock()
		return refuse("the addon ended it before it began")
	}
	live := slices.DeleteFunc(a.watches[w.key], func(o *watch) bool {
		renewed := o.ID == w.ID && now.Before(o.Until)
		if renewed { // goes on as w: not over
			w.Sent, w.Pictures = o.Sent, o.Pictures
			return true
		}
		gone := o.ID == w.ID || !now.Before(o.Until)
		if gone {
			a.endedLocked(o, now)
		}
		return gone
	})
	if len(live) >= maxWatches {
		a.watches[w.key] = live
		a.mu.Unlock()
		return refuse("8 watches are already live in the chat")
	}
	a.watches[w.key] = append(live, w)
	a.mu.Unlock()
	a.changed()
	log.Infof("MCP server %s: watching a chat for %s", a.server, until.Sub(now).Round(time.Second))
	return w
}

// guarding records that w's command's pictures went out in the messages
// sent at sent, so its guard knows a reply to them.
func (a *addon) guarding(w *watch, sent []int64) {
	a.mu.Lock()
	w.Pictures = append(w.Pictures, sent...)
	a.mu.Unlock()
	a.changed()
}

// guardPosted records that a post of the addon's with pictures went out
// in chat at sent, on each of the chat's live watches with a guard, so a
// reply to a later round's picture gets the guard too.
func (a *addon) guardPosted(chat feature.Chat, sent []int64) {
	if len(sent) == 0 {
		return
	}
	now := a.now()
	found := false
	a.mu.Lock()
	for _, w := range a.watches[chat.Key()] {
		if w.Guard != "" && now.Before(w.Until) {
			w.Pictures = append(w.Pictures, sent...)
			w.Pictures = w.Pictures[max(len(w.Pictures)-maxSent, 0):]
			found = true
		}
	}
	a.mu.Unlock()
	if found {
		a.changed()
	}
}

// replied records that the addon's messages in chat went out at sent, on
// each of the chat's live reply watches, so they take replies to them.
func (a *addon) replied(chat feature.Chat, sent []int64) {
	if len(sent) == 0 {
		return
	}
	now := a.now()
	found := false
	a.mu.Lock()
	for _, w := range a.watches[chat.Key()] {
		if (w.Replies || w.Reacts) && now.Before(w.Until) {
			w.Sent = append(w.Sent, sent...)
			w.Sent = w.Sent[max(len(w.Sent)-maxSent, 0):]
			found = true
		}
	}
	a.mu.Unlock()
	if found {
		a.changed()
	}
}

// takes reports whether w takes m, apart from when: a reply watch, in a
// group, only an addressed reply to one of the addon's messages it knows,
// and in a DM any message; its pattern, if it has one, must match.
func (a *addon) takes(w *watch, m feature.Message) bool {
	// In a DM a reply watch takes every message: the chat is the player's
	// own with the bot, so there is no group chat to keep out of the game.
	if w.Replies && m.Chat.GroupID != "" {
		if !m.Addressed || m.Quote == nil || !m.Quote.Bot || m.Quote.Sent == 0 {
			return false
		}
		a.mu.Lock()
		known := slices.Contains(w.Sent, m.Quote.Sent)
		a.mu.Unlock()
		if !known {
			return false
		}
	}
	return w.re.MatchString(m.Text)
}

// watchesReply checks whether the watch machinery would claim this text,
// without renewing a watch or enqueueing a reply.
func (a *addon) watchesReply(m feature.Message) bool {
	if m.Text == "" || !a.allows(m.Chat) {
		return false
	}
	now := a.now()
	key := m.Chat.Key()
	a.mu.Lock()
	live := slices.Clone(a.watches[key])
	a.mu.Unlock()
	if len(live) == 0 && m.Edited == 0 {
		return false
	}
	_, tool, _ := a.replyWatch(m, live, now)
	return tool != ""
}

func (a *addon) replyWatch(m feature.Message, live []*watch, now time.Time) (claimKey, string, int64) {
	c := claimKey{m.Chat.Key(), a.userID(m.Chat, m.Sender), m.Timestamp}
	if m.Edited != 0 {
		a.mu.Lock()
		old, ok := a.claims[c]
		a.mu.Unlock()
		if ok && now.Before(old.Expires) {
			return c, old.Tool, old.Got
		}
	}
	for _, w := range live {
		if now.Before(w.Until) && (m.Edited == 0 || m.Timestamp >= w.Since) && a.takes(w, m) {
			return c, w.Tool, 0
		}
	}
	return c, "", 0
}

// claim is the Action for m if one of the addon's watches takes it: Done,
// with m sent to the watch worker. So is an edit of a message one took. An
// addressed message that quotes the pictures of a watch with a guard, even
// with no text, gets the guard. It runs on the network's reader goroutine
// for an unaddressed message, so it changes only what is in memory, and
// never waits.
//
// An original is taken whenever the bot gets it while a watch lasts, not by
// its Timestamp: on Signal that is its sender's clock, which may be behind.
// An edit's original must be from Since on, so an older message's edit is
// never taken. A reply watch takes only what takes says.
func (a *addon) claim(ctx context.Context, m feature.Message) feature.Action {
	if !a.allows(m.Chat) {
		return feature.Action{}
	}
	now := a.now()
	key := m.Chat.Key()
	a.mu.Lock()
	live := slices.Clone(a.watches[key]) // their patterns never change
	a.mu.Unlock()
	if m.Text == "" || len(live) == 0 && m.Edited == 0 {
		return a.guard(m, live, now)
	}
	c, tool, first := a.replyWatch(m, live, now)
	got := match{msg: m, at: now, log: logx.Ctx(ctx), tool: tool, first: first}
	if got.tool == "" {
		return a.guard(m, live, now)
	}
	a.mu.Lock()
	if _, ok := a.claims[c]; !ok {
		a.claims[c] = claim{c, got.tool, now.Unix(), now.Add(claimLife)}
	}
	a.renewLocked(m.Chat, now)
	a.mu.Unlock()
	a.changed()
	select {
	case a.matches <- got:
	default:
		logx.Ctx(ctx).Warnf("addon %s: watch queue full, a matched message dropped", a.server)
	}
	return feature.Action{Done: true}
}

// guard is the guard of a watch in live, live at now, if m is addressed to
// the bot and quotes its pictures.
func (a *addon) guard(m feature.Message, live []*watch, now time.Time) feature.Action {
	if !m.Addressed || m.Quote == nil || !m.Quote.Bot || m.Quote.Sent == 0 {
		return feature.Action{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, w := range live {
		if w.Guard != "" && now.Before(w.Until) && slices.Contains(w.Pictures, m.Quote.Sent) {
			return feature.Action{Answer: w.Guard}
		}
	}
	// A reply to a finished watch's messages: its set answer, not the model's.
	for _, w := range live { // ended by its time, not yet let go of
		if w.Over != "" && !now.Before(w.Until) && now.Before(w.Until.Add(overLife)) &&
			(slices.Contains(w.Sent, m.Quote.Sent) || slices.Contains(w.Pictures, m.Quote.Sent)) {
			return feature.Action{Answer: w.Over}
		}
	}
	for _, e := range a.over[m.Chat.Key()] {
		if now.Before(e.until) && slices.Contains(e.sent, m.Quote.Sent) {
			return feature.Action{Answer: e.text}
		}
	}
	return feature.Action{}
}

// ended is a finished watch's set answer to replies to the addon's
// messages it knew, until when.
type ended struct {
	sent  []int64
	text  string
	until time.Time
}

// How long a finished watch's set answer lasts, and how many a chat keeps.
const (
	overLife = time.Hour
	maxOver  = 8
)

// endedLocked keeps w's set answer, if it has one, for overLife after it
// ends: in memory only. a.mu is held.
func (a *addon) endedLocked(w *watch, now time.Time) {
	if w.Over == "" {
		return
	}
	if a.over == nil {
		a.over = map[string][]ended{}
	}
	key := w.key
	until := w.Until
	if now.Before(until) { // ended early, by an unwatch or a new watch
		until = now
	}
	list := slices.DeleteFunc(a.over[key], func(e ended) bool { return !now.Before(e.until) })
	list = append(list, ended{slices.Concat(w.Sent, w.Pictures), w.Over, until.Add(overLife)})
	a.over[key] = list[max(len(list)-maxOver, 0):]
}

// work passes each matched message to its watch's tool, until ctx ends: in
// each chat in turn and within the chat's rate, a match past the rate
// waiting its turn without holding up other chats'. A match whose call finds
// the server down is kept, and goes first once it has started again.
func (a *addon) work(ctx context.Context) {
	var queue []match // oldest first; a chat's are due in order
	var down <-chan struct{}
	for ctx.Err() == nil {
		in := a.matches
		if len(queue) >= maxMatches {
			in = nil // claim drops what can't wait
		}
		var wake <-chan time.Time
		switch {
		case down != nil:
			wake = time.After(downWait)
		case len(queue) > 0:
			i := 0
			for j, m := range queue {
				if m.due.Before(queue[i].due) {
					i = j
				}
			}
			if d := time.Until(queue[i].due); d > 0 {
				wake = time.After(d)
				break
			}
			m := queue[i]
			queue = slices.Delete(queue, i, i+1)
			select {
			case <-a.up: // a start before this call
			default:
			}
			if a.forward(ctx, m) {
				if m.tries++; m.tries < maxTries {
					queue, down = slices.Insert(queue, 0, m), a.up
				} else {
					m.log.Warnf("addon %s: a matched message dropped: the server was down for %d calls", a.server, maxTries)
					if m.offer != nil {
						a.postDone(m.offer)
					}
				}
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case m := <-in:
			m.due = time.Now().Add(a.calls.take(m.msg.Chat.Key(), a.now()))
			queue = append(queue, m)
		case <-down:
			down = nil
		case <-wake:
			down = nil
		}
	}
}

// forward calls m's tool with its text and context, and puts the reaction
// the result asks for on it, and reports whether the call found the server
// down. A post's report has no context, and its result only a watch, when
// the post was sent, and, when a DM post failed under a DM pass offered,
// LinkOffered, which gives the pass. Only the call's outcome, time and size are logged.
func (a *addon) forward(ctx context.Context, m match) (down bool) {
	params := map[string]any{"name": m.tool, "arguments": args(m)}
	what := "a watch"
	if m.report == nil {
		c := a.context(m.msg, m.at)
		if m.first != 0 {
			c.Sent = m.first
		}
		if m.reaction != nil { // a reaction doesn't tell it
			c.Timer = nil
		}
		params["_meta"] = map[string]any{ext.KeyContext: c}
	} else {
		what = "a report"
	}
	ctx, cancel := context.WithTimeout(ctx, directTimeout)
	defer cancel()
	start := time.Now()
	res, err := a.conn.call(ctx, "tools/call", params)
	var r toolResult
	outcome := "ok"
	switch {
	case err != nil:
		outcome = errCode(err)
	case json.Unmarshal(res, &r) != nil:
		outcome = "a malformed result"
	case r.IsError:
		outcome = "an error result"
	}
	m.log.Infof("MCP server %s: %s called %s: %s in %dms, %d bytes", a.server, what, m.tool, outcome, time.Since(start).Milliseconds(), len(res))
	down = errors.Is(err, errNotRunning) || errors.Is(err, errExited)
	if m.offer != nil && !down { // answered, or never will be
		a.reported(m.offer, *m.report, outcome == "ok" && r.Meta.LinkOffered)
	}
	if outcome == "ok" && r.Meta.Watch != nil && (m.report == nil || m.report.Sent) {
		a.watch(logx.With(ctx, m.log), m.msg, *r.Meta.Watch)
	}
	if outcome == "ok" && r.Meta.React != "" && m.reaction == nil && m.report == nil { // never a reaction to the bot's own message
		msg := feature.Message{Chat: m.msg.Chat, Sender: m.msg.Sender, Timestamp: m.msg.Timestamp, Edited: m.msg.Edited} // without its text
		if why := a.react(msg, r.Meta.React); why != "" {
			m.log.Warnf("addon %s: a reaction dropped: %s", a.server, why)
		}
	}
	return down
}

// args are a watch call's arguments: a message's text, a reaction, or a
// post's report.
func args(m match) any {
	if m.report != nil {
		return *m.report
	}
	if r := m.reaction; r != nil {
		return map[string]any{"reaction": r.Emoji, "removed": r.Removed}
	}
	return map[string]any{"text": m.msg.Text}
}

// react puts emoji on msg, if the addon may, and returns why not if not.
// Reactions have a rate of their own, so a burst of them never costs the
// addon a post.
func (a *addon) react(msg feature.Message, emoji string) (why string) {
	switch {
	case !a.cfg.React:
		return "the addon block doesn't allow react"
	case !txt.SingleEmoji(emoji):
		return "not one emoji"
	case !a.reacts.allow(msg.Chat.Key(), a.now()):
		return "over the rate limit"
	}
	a.host.React(msg.Chat, msg, emoji)
	return ""
}

// limiter is a token bucket for each chat: rate.PerMinute tokens a minute,
// up to rate.Burst.
type limiter struct {
	every time.Duration // a token comes back each
	burst float64

	mu      sync.Mutex
	buckets map[string]*bucket // by chat key
}

type bucket struct {
	tokens float64
	at     time.Time // when tokens was counted
}

func newLimiter(rate rateConfig) *limiter {
	return &limiter{every: time.Minute / time.Duration(max(rate.PerMinute, 1)), burst: float64(max(rate.Burst, 1)), buckets: map[string]*bucket{}}
}

// hourly is a limiter of m.PerHour tokens an hour, all of them at once if
// saved up; nil if m is.
func hourly(m *modelConfig) *limiter {
	if m == nil {
		return nil
	}
	n := max(m.PerHour, 1)
	return &limiter{every: time.Hour / time.Duration(n), burst: float64(n), buckets: map[string]*bucket{}}
}

// fill is chat's bucket at now, with what came back since. l.mu is held.
func (l *limiter) fill(chat string, now time.Time) *bucket {
	if len(l.buckets) > 1000 {
		for k, b := range l.buckets {
			if b.tokens+float64(now.Sub(b.at))/float64(l.every) >= l.burst {
				delete(l.buckets, k) // full: the same as none
			}
		}
	}
	b := l.buckets[chat]
	if b == nil {
		b = &bucket{l.burst, now}
		l.buckets[chat] = b
	}
	b.tokens = min(l.burst, b.tokens+float64(now.Sub(b.at))/float64(l.every))
	b.at = now
	return b
}

// allow takes a token for chat, if there is one.
func (l *limiter) allow(chat string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.fill(chat, now)
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// full is how long until chat has its whole burst.
func (l *limiter) full(chat string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return time.Duration((l.burst - l.fill(chat, now).tokens) * float64(l.every))
}

// take takes a token for chat, owing it if there is none, and returns how
// long to wait until it is due.
func (l *limiter) take(chat string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.fill(chat, now)
	b.tokens--
	if b.tokens >= 0 {
		return 0
	}
	return time.Duration(-b.tokens * float64(l.every))
}
