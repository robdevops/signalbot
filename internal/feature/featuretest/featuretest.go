// Package featuretest is a fake Host, so that a feature's tests run with no
// core and no other feature.
package featuretest

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/state"
)

// Host records what a feature registers and lets a test drive it. Set its
// exported fields before the feature registers.
type Host struct {
	Settings  map[string]string                                                                    // what Env reads
	Bot       feature.Info                                                                         // what Info returns
	Fetch     func(m feature.Message, i int) ([]byte, error)                                       // what Media returns; nil fails
	API       func(ctx context.Context, path string, body map[string]any) (json.RawMessage, error) // what CallAPI returns; nil fails
	Use       feature.Usage                                                                        // what Usage returns
	Shared    []feature.Group                                                                      // what Groups returns
	GroupsErr error                                                                                // if set, Groups and Group fail with it
	Find      func(user, id string) (feature.Group, bool, error)                                   // what Group returns; nil: id's entry in Shared
	Aliases   map[string][]string                                                                  // the IDs IDs adds after a user's own, such as a Signal number
	TimerErr  error                                                                                // if set, At fails with it, as the core does at its cap
	Redactor  func(string) string                                                                  // what Redact does; nil leaves text as it is
	StoreErr  error                                                                                // if set, Store fails with it, as the core does with no usable state directory
	KeysSet   []feature.Key                                                                        // what Keys was given
	Unusable  bool                                                                                 // if set, OfferTools drops a group with tools, as the core does when the API can run none
	Nets      func(feature.Chat) feature.Net                                                       // what Net returns; nil: Bot's network, name and caps, for every chat
	Reach     func(feature.Chat) bool                                                              // what Reachable returns; nil: true
	TimerSet  bool                                                                                 // what SetTimer returns
	Closing   bool                                                                                 // what Stopping returns
	PassOK    func(feature.Chat) bool                                                              // what Passable returns for a DM; nil: true
	Nest      func(feature.Chat) string                                                            // what Within returns for a group; nil: ""

	mu        sync.Mutex
	read      []string
	messages  []func(context.Context, feature.Message) feature.Action
	repeats   []func(feature.Message) bool
	fallback  func(context.Context, feature.Message, string, string) feature.Action
	turns     []func(context.Context, feature.Message) feature.Additions
	events    []func(context.Context, feature.Event) string
	presses   []func(context.Context, feature.Press) (string, bool)
	pass      *feature.PassHooks
	groups    []feature.ToolGroup
	more      []string
	timers    []*Timer
	delivered []feature.Message
	posts     []feature.Post
	reactions []Reaction
	vanish    []Vanish
	deleted   []int64
	failing   feature.Failure // why Delete fails
	typing    []feature.Chat  // Typing's chats, in order
	typingOn  int             // how many are still on
	stores    []string
	charged   []feature.Chat
	asked     int // Groups calls
	reached   int // Reachable calls
	commands  feature.Commands
	about     map[string]string // what Describe set, by command
	life      context.Context   // what Go passes; ended by Stop
	end       context.CancelFunc
	running   sync.WaitGroup
	reloads   []func(context.Context)
	takes     map[string]func(string) error
}

// Timer is a timer a feature set.
type Timer struct {
	Name string
	Due  time.Time
	Fn   func(ctx context.Context, due time.Time)
}

var _ feature.Host = (*Host)(nil)

// New is a Host with no settings.
func New() *Host { return &Host{Settings: map[string]string{}} }

func (h *Host) OnRepeat(fn func(feature.Message) bool) {
	h.repeats = append(h.repeats, fn)
}

func (h *Host) AcceptsRepeat(m feature.Message) bool {
	for _, fn := range h.repeats {
		if fn(m) {
			return true
		}
	}
	return false
}

func (h *Host) OnMessage(fn func(context.Context, feature.Message) feature.Action) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.messages = append(h.messages, fn)
}

func (h *Host) OnTurn(fn func(context.Context, feature.Message) feature.Additions) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.turns = append(h.turns, fn)
}

// IntroLine records an introduction line, ending " (DM only)" if dmOnly;
// IntroLines returns them.
func (h *Host) OnEvent(fn func(context.Context, feature.Event) string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, fn)
}

// Event runs the OnEvent hooks on e, as the core does, and returns the reply
// the core would send: the first non-empty one.
func (h *Host) Event(ctx context.Context, e feature.Event) string {
	h.mu.Lock()
	hooks := slices.Clone(h.events)
	h.mu.Unlock()
	for _, fn := range hooks {
		if r := fn(ctx, e); r != "" {
			return r
		}
	}
	return ""
}

func (h *Host) OnPress(fn func(context.Context, feature.Press) (string, bool)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.presses = append(h.presses, fn)
}

// Press runs the OnPress hooks on p, as the core does, and returns the
// answer of the first that takes it, and whether one did.
func (h *Host) Press(ctx context.Context, p feature.Press) (string, bool) {
	h.mu.Lock()
	hooks := slices.Clone(h.presses)
	h.mu.Unlock()
	for _, fn := range hooks {
		if a, ok := fn(ctx, p); ok {
			return a, true
		}
	}
	return "", false
}

// OnPassed records the DM pass, as the core does: one, with Passed.
func (h *Host) OnPassed(hooks feature.PassHooks) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case hooks.Passed == nil:
		return errors.New("a DM pass needs Passed")
	case h.pass != nil:
		return errors.New("a DM pass is already set")
	}
	h.pass = &hooks
	return nil
}

// Within is "" for a DM, else what Nest says.
func (h *Host) Within(chat feature.Chat) string {
	if chat.GroupID == "" || h.Nest == nil {
		return ""
	}
	return h.Nest(chat)
}

// Passable is false for a group, else what PassOK says.
func (h *Host) Passable(chat feature.Chat) bool {
	if chat.GroupID != "" || chat.User == "" {
		return false
	}
	h.mu.Lock()
	ok := h.PassOK
	h.mu.Unlock()
	return ok == nil || ok(chat)
}

// passHooks is what OnPassed registered, or nil.
func (h *Host) passHooks() *feature.PassHooks {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pass
}

// Passed is what the DM pass's Passed says of chat, as a network asks it;
// false with no pass, or for a group.
func (h *Host) Passed(chat feature.Chat) bool {
	p := h.passHooks()
	return p != nil && chat.GroupID == "" && p.Passed(chat)
}

// PassSends is what the core asks of a post marked Pass to chat: the DM
// pass's Sends, or else Passed; false with no pass, or for a group.
func (h *Host) PassSends(chat feature.Chat) bool {
	p := h.passHooks()
	switch {
	case p == nil || chat.GroupID != "" || chat.User == "":
		return false
	case p.Sends != nil:
		return p.Sends(chat)
	}
	return p.Passed(chat)
}

// PassMessage gives m, marked Pass, to the DM pass's Message hook, as the
// core does, and returns its Action, without what the core strips (it
// never asks the model or keeps history for it): zero when untaken or
// with no pass.
func (h *Host) PassMessage(ctx context.Context, m feature.Message) feature.Action {
	p := h.passHooks()
	if p == nil || p.Message == nil {
		return feature.Action{}
	}
	m.Pass, m.Addressed = true, true
	a := p.Message(ctx, m)
	a.ToolChoice, a.Context = "", ""
	return a
}

// PassPress gives p, marked Pass, to the DM pass's Press hook, as the core
// does.
func (h *Host) PassPress(ctx context.Context, pr feature.Press) (string, bool) {
	p := h.passHooks()
	if p == nil || p.Press == nil {
		return "", false
	}
	pr.Pass = true
	return p.Press(ctx, pr)
}

// PassEvent gives e, marked Pass, to the DM pass's Event hook, as the core
// does, and reports whether it took it.
func (h *Host) PassEvent(ctx context.Context, e feature.Event) bool {
	p := h.passHooks()
	if p == nil || p.Event == nil {
		return false
	}
	e.Pass = true
	return p.Event(ctx, e)
}

// IntroLine records line; IntroLineDM records it marked " (DM only)".
func (h *Host) IntroLine(line string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.more = append(h.more, line)
}

func (h *Host) IntroLineDM(line string) { h.IntroLine(line + " (DM only)") }

func (h *Host) Command(name string, fn func(context.Context, feature.Message, string) feature.Action) error {
	if err := h.commands.Take(name); err != nil {
		return err
	}
	h.OnMessage(feature.CommandHook(name, fn))
	return nil
}

// ListCommands records a group with only its name, as the core keeps it.
func (h *Host) ListCommands(label string, names ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.groups = append(h.groups, feature.ToolGroup{Names: []string{"**" + label + "**: /" + strings.Join(names, ", /")}})
}

// Keys records the keys whose labels stand for commands in any DM.
func (h *Host) Keys(keys []feature.Key) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.KeysSet = keys
}

// Describe records how a command shows in the menus.
func (h *Host) Describe(name, about string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.about == nil {
		h.about = map[string]string{}
	}
	h.about[name] = about
}

// Described is what Describe set, by command: "" for one left out of the
// menus.
func (h *Host) Described() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return maps.Clone(h.about)
}

func (h *Host) IntroLines() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.more)
}

func (h *Host) OfferTools(g feature.ToolGroup) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.Unusable && len(g.Tools) > 0 {
		return false
	}
	h.groups = append(h.groups, g)
	return true
}

func (h *Host) At(name string, t time.Time, fn func(context.Context, time.Time)) (func(), error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.TimerErr != nil {
		return nil, h.TimerErr
	}
	tm := &Timer{name, t, fn}
	h.timers = append(h.timers, tm)
	return func() { h.remove(tm) }, nil
}

func (h *Host) remove(tm *Timer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.timers = slices.DeleteFunc(h.timers, func(x *Timer) bool { return x == tm })
}

func (h *Host) Env(key, def string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.read = append(h.read, key)
	if v := strings.TrimSpace(h.Settings[key]); v != "" {
		return v
	}
	return def
}

func (h *Host) Info() feature.Info { return h.Bot }

// Net is Nets' answer, else what Bot says.
func (h *Host) Net(chat feature.Chat) feature.Net {
	if h.Nets != nil {
		return h.Nets(chat)
	}
	intro := h.Bot.Intro
	if chat.GroupID == "" {
		intro = h.Bot.IntroDM
	}
	return feature.Net{Name: h.Bot.Network, Bot: h.Bot.Name, Caps: h.Bot.Caps, Intro: intro}
}

// Reachable returns what Reach does, and counts the calls for Reached.
func (h *Host) Reachable(_ context.Context, chat feature.Chat) bool {
	h.mu.Lock()
	h.reached++
	reach := h.Reach
	h.mu.Unlock()
	return reach == nil || reach(chat)
}

// Reached is how often Reachable was called.
func (h *Host) Reached() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reached
}

// Stopping returns Closing.
func (h *Host) Stopping() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.Closing
}

// Usage returns Use.
func (h *Host) Usage(context.Context, feature.Chat, bool) feature.Usage { return h.Use }

// CallAPI returns what API does; nil fails. It records the chat ctx is
// charged to, if any, for Charged.
func (h *Host) CallAPI(ctx context.Context, path string, body map[string]any) (json.RawMessage, error) {
	if chat, ok := feature.ChargedChat(ctx); ok {
		h.mu.Lock()
		h.charged = append(h.charged, chat)
		h.mu.Unlock()
	}
	if h.API == nil {
		return nil, errors.New("no API")
	}
	return h.API(ctx, path, body)
}

// Charged lists the chats CallAPI's calls were charged to, in order.
func (h *Host) Charged() []feature.Chat {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.charged)
}

// Store opens a saved state as the core does, in the directory
// Settings["STATE_DIRECTORY"] names (the working directory if unset): each
// name once, refusing the names the core refuses, and failing with StoreErr
// if set, which stands for a state directory the core can't use.
func (h *Host) Store(name string) (feature.Store, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.StoreErr != nil:
		return nil, h.StoreErr
	case state.CheckName(name) != nil:
		return nil, state.CheckName(name)
	case slices.Contains(h.stores, name):
		return nil, errors.New("a saved state called " + name + " is already open")
	}
	h.stores = append(h.stores, name)
	return state.Open(state.Dir(h.Settings["STATE_DIRECTORY"]), name), nil
}

func (h *Host) Media(_ context.Context, m feature.Message, i int) ([]byte, error) {
	if h.Fetch == nil {
		return nil, errors.New("no media")
	}
	return h.Fetch(m, i)
}

func (h *Host) Deliver(m feature.Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.delivered = append(h.delivered, m)
}

// Post records p; Posts returns what was posted. OnSent is never called:
// a test calls it to say the post was sent or dropped.
func (h *Host) Post(p feature.Post) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.posts = append(h.posts, p)
}

// Posts is the posts passed to Post, in order.
func (h *Host) Posts() []feature.Post {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.posts)
}

// Reaction is a reaction passed to React.
type Reaction struct {
	Chat    feature.Chat
	Message feature.Message
	Emoji   string
}

func (h *Host) React(chat feature.Chat, msg feature.Message, emoji string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reactions = append(h.reactions, Reaction{chat, msg, emoji})
}

// Vanish is a disappearing-messages timer passed to SetTimer.
type Vanish struct {
	Chat feature.Chat
	D    time.Duration
}

// SetTimer records the timer, and returns TimerSet.
func (h *Host) SetTimer(_ context.Context, chat feature.Chat, d time.Duration) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.vanish = append(h.vanish, Vanish{chat, d})
	return h.TimerSet
}

// Vanishes is the timers passed to SetTimer, in order.
func (h *Host) Vanishes() []Vanish {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.vanish)
}

// Delete records the message, and says it is gone, unless the network is
// failing (SetFailing).
func (h *Host) Delete(_ context.Context, _ feature.Chat, sent int64) (gone bool, why feature.Failure) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failing != feature.Refused {
		return false, h.failing
	}
	h.deleted = append(h.deleted, sent)
	return true, feature.Refused
}

// SetFailing sets why Delete fails; with Refused it doesn't.
func (h *Host) SetFailing(why feature.Failure) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failing = why
}

// Deleted is the messages passed to Delete, in order.
func (h *Host) Deleted() []int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.deleted)
}

// Typing records chat, and that it is on until stop.
func (h *Host) Typing(chat feature.Chat) (stop func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.typing = append(h.typing, chat)
	h.typingOn++
	var o sync.Once
	return func() {
		o.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.typingOn--
		})
	}
}

// Typings is the chats passed to Typing, in order, and how many of those
// calls are still on.
func (h *Host) Typings() ([]feature.Chat, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.typing), h.typingOn
}

// Reactions is the reactions passed to React, in order.
func (h *Host) Reactions() []Reaction {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.reactions)
}

// Groups is Shared, or fails with GroupsErr, and counts the call.
func (h *Host) Groups(context.Context, string) ([]feature.Group, error) {
	h.mu.Lock()
	h.asked++
	h.mu.Unlock()
	if h.GroupsErr != nil {
		return nil, h.GroupsErr
	}
	return h.Shared, nil
}

// Group is what Find returns, else id's entry in Shared, or fails with
// GroupsErr, and counts the call with Groups'.
func (h *Host) Group(ctx context.Context, user, id string) (feature.Group, bool, error) {
	if h.Find != nil {
		h.mu.Lock()
		h.asked++
		h.mu.Unlock()
		return h.Find(user, id)
	}
	gs, err := h.Groups(ctx, user)
	if i := slices.IndexFunc(gs, func(g feature.Group) bool { return g.ID == id }); i >= 0 {
		return gs[i], true, nil
	}
	return feature.Group{}, false, err
}

// IDs is user, then Aliases[user].
func (h *Host) IDs(user string) []string { return append([]string{user}, h.Aliases[user]...) }

// GroupsAsked is how many times Groups or Group has been called.
func (h *Host) GroupsAsked() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.asked
}

// Redact runs Redactor, if set.
func (h *Host) Redact(text string) string {
	if h.Redactor == nil {
		return text
	}
	return h.Redactor(text)
}

// Go runs fn until Stop.
func (h *Host) Go(fn func(context.Context)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.life == nil {
		h.life, h.end = context.WithCancel(context.Background())
	}
	ctx := h.life
	h.running.Go(func() { fn(ctx) })
}

// OnReload registers fn for Reload.
func (h *Host) OnReload(fn func(context.Context)) { h.reloads = append(h.reloads, fn) }

// OnSetting registers take for ReadSettings.
func (h *Host) OnSetting(key string, take func(string) error) {
	if h.takes == nil {
		h.takes = map[string]func(string) error{}
	}
	h.takes[key] = take
}

// ReadSettings makes the setting key value, as the core does on a reload,
// unless its OnSetting function fails on it.
func (h *Host) ReadSettings(key, value string) error {
	if take := h.takes[key]; take != nil {
		if err := take(value); err != nil {
			return err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.Settings == nil {
		h.Settings = map[string]string{}
	}
	h.Settings[key] = value
	return nil
}

// Reload runs the OnReload hooks, as the core does on SIGHUP.
func (h *Host) Reload(ctx context.Context) {
	for _, fn := range h.reloads {
		fn(ctx)
	}
}

// Stop ends the ctx of what runs with Go, as the core does when the bot
// stops, and waits for it to return.
func (h *Host) Stop() {
	h.mu.Lock()
	end := h.end
	h.mu.Unlock()
	if end != nil {
		end()
	}
	h.running.Wait()
}

// Message runs the OnMessage hooks on m and returns the first Action that is
// non-zero, counting only what applies to m, as the core does.
func (h *Host) Message(ctx context.Context, m feature.Message) feature.Action {
	h.mu.Lock()
	hooks, fallback := slices.Clone(h.messages), h.fallback
	h.mu.Unlock()
	for _, fn := range hooks {
		if a := fn(ctx, m).For(m); !a.IsZero() {
			return a
		}
	}
	if word, args, ok := feature.ParseCommand(m.Text); ok && m.Addressed && fallback != nil && !h.commands.Has(word) {
		return fallback(ctx, m, word, args).For(m)
	}
	return feature.Action{}
}

// Fallback records the catch-all, which Message calls as the core does; a
// second fails.
func (h *Host) Fallback(fn func(context.Context, feature.Message, string, string) feature.Action) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fallback != nil {
		return errors.New("a catch-all for unknown commands is already set")
	}
	h.fallback = fn
	return nil
}

// Turn runs the OnTurn hooks on m and returns what each added.
func (h *Host) Turn(ctx context.Context, m feature.Message) []feature.Additions {
	h.mu.Lock()
	hooks := slices.Clone(h.turns)
	h.mu.Unlock()
	var out []feature.Additions
	for _, fn := range hooks {
		out = append(out, fn(ctx, m))
	}
	return out
}

// Fire runs the earliest timer named name, as the core would when it is due,
// and reports whether there was one.
func (h *Host) Fire(ctx context.Context, name string) bool {
	h.mu.Lock()
	var next *Timer
	for _, tm := range h.timers {
		if tm.Name == name && (next == nil || tm.Due.Before(next.Due)) {
			next = tm
		}
	}
	h.mu.Unlock()
	if next == nil {
		return false
	}
	h.remove(next)
	next.Fn(ctx, next.Due)
	return true
}

// ToolGroups is the tool groups offered, in order.
func (h *Host) ToolGroups() []feature.ToolGroup {
	h.mu.Lock()
	groups := slices.Clone(h.groups)
	h.mu.Unlock()
	return slices.DeleteFunc(groups, func(g feature.ToolGroup) bool { return g.Off != nil && g.Off() })
}

// Timers is the timers set and not yet run or cancelled.
func (h *Host) Timers() []Timer {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Timer
	for _, tm := range h.timers {
		out = append(out, *tm)
	}
	return out
}

// Delivered is the messages passed to Deliver, in order.
func (h *Host) Delivered() []feature.Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.delivered)
}

// EnvRead is the settings read, in order.
func (h *Host) EnvRead() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.read)
}
