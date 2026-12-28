package bot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robdevops/signalbot/internal/chats"
	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/state"
	"github.com/robdevops/signalbot/internal/kit/txt"
	"github.com/robdevops/signalbot/internal/model"
)

// The ports. Features call them while they register, before Run.

func (b *Bot) OnMessage(fn func(context.Context, feature.Message) feature.Action) {
	b.messages = append(b.messages, fn)
}

func (b *Bot) OnRepeat(fn func(feature.Message) bool) {
	b.repeats = append(b.repeats, fn)
}

func (b *Bot) OnTurn(fn func(context.Context, feature.Message) feature.Additions) {
	b.turns = append(b.turns, fn)
}

func (b *Bot) OnEvent(fn func(context.Context, feature.Event) string) {
	b.events = append(b.events, fn)
}

func (b *Bot) OnPress(fn func(context.Context, feature.Press) (string, bool)) {
	b.presses = append(b.presses, fn)
}

func (b *Bot) Command(name string, fn func(context.Context, feature.Message, string) feature.Action) error {
	if err := b.commands.Take(name); err != nil {
		return err
	}
	b.OnMessage(feature.CommandHook(name, fn))
	return nil
}

func (b *Bot) OnPassed(hooks feature.PassHooks) error {
	switch {
	case hooks.Passed == nil:
		return errors.New("a DM pass needs Passed")
	case b.pass.Passed != nil:
		return errors.New("a DM pass is already set")
	}
	b.pass = hooks
	return nil
}

// Passable reports whether chat, a DM, could hold a DM pass: unless its
// network says it can't (DMPasser).
func (b *Bot) Passable(chat feature.Chat) bool {
	if chat.GroupID != "" || chat.User == "" {
		return false
	}
	p, ok := b.on(chat).(DMPasser)
	return !ok || p.Passable(chat)
}

// Within is the group chat is part of, where its network says (Nester).
func (b *Bot) Within(chat feature.Chat) string {
	if chat.GroupID == "" {
		return ""
	}
	if n, ok := b.on(chat).(Nester); ok {
		return n.Within(chat)
	}
	return ""
}

func (b *Bot) Fallback(fn func(context.Context, feature.Message, string, string) feature.Action) error {
	if b.fallback != nil {
		return errors.New("a catch-all for unknown commands is already set")
	}
	b.fallback = fn
	return nil
}

// Keys sets the labels that stand for commands in any DM.
func (b *Bot) Keys(keys []feature.Key) {
	b.keys.defaults(keys)
}

// ListCommands adds a group with no tools, only its name, which is kept for
// the prompt's list of what the bot has and left out of {tools}.
func (b *Bot) ListCommands(label string, names ...string) {
	if len(names) > 0 {
		b.groups = append(b.groups, feature.ToolGroup{Names: []string{"**" + label + "**: /" + strings.Join(names, ", /")}})
	}
	if b.about == nil {
		b.about = map[string]string{}
	}
	for _, n := range names {
		if _, set := b.about[n]; !set { // Describe, before, wins
			b.about[n] = label
		}
	}
}

// Describe sets what /name is about in the command menus, or, with about
// "", leaves it out of them.
func (b *Bot) Describe(name, about string) {
	if b.about == nil {
		b.about = map[string]string{}
	}
	b.about[name] = about
	if about == "" {
		if b.unlisted == nil {
			b.unlisted = map[string]bool{}
		}
		b.unlisted[name] = true
	}
}

func (b *Bot) IntroLine(line string)   { b.introLines = append(b.introLines, introLine{line, false}) }
func (b *Bot) IntroLineDM(line string) { b.introLines = append(b.introLines, introLine{line, true}) }

// OfferTools keeps g with only the tools the model's API can run, and drops
// a group whose tools it can run none of.
func (b *Bot) OfferTools(g feature.ToolGroup) (kept bool) {
	if b.ai() != nil && len(g.Tools) > 0 {
		if g.Tools = b.ai().Usable(g.Tools); len(g.Tools) == 0 {
			return false
		}
	}
	b.groups = append(b.groups, g)
	return true
}

func (b *Bot) At(name string, t time.Time, fn func(context.Context, time.Time)) (func(), error) {
	return b.timers.At(name, t, fn)
}

// The services.

func (b *Bot) Env(key, def string) string { return config.Env(key, def) }

// Store opens a feature's saved state in the state directory, checked the
// first time one is opened, so a bot whose features save nothing needs
// none. Each name may be opened once, and budget is the core's.
func (b *Bot) Store(name string) (feature.Store, error) {
	if err := state.CheckName(name); err != nil {
		return nil, err
	}
	if slices.Contains(b.stores, name) {
		return nil, fmt.Errorf("a saved state called %q is already open", name)
	}
	if len(b.stores) == 0 {
		if err := state.Check(state.Dir(b.cfg.StateDir)); err != nil {
			return nil, err
		}
	}
	b.stores = append(b.stores, name)
	return state.Open(state.Dir(b.cfg.StateDir), name), nil
}

func (b *Bot) Info() feature.Info {
	info := feature.Info{Name: b.net.BotName(), Network: b.net.Name(), Networks: b.networks(), Caps: b.net.Caps(), Version: b.cfg.Version,
		Images: b.images.Load(), Audio: b.audio.Load(), PDFs: b.files.Load(), CallsTools: b.callsTools.Load(), Tools: b.toolNames(false), Intro: b.intro(false), IntroDM: b.intro(true)}
	if ai := b.ai(); ai != nil {
		info.Model, info.Provider = ai.Model(), ai.Provider()
	}
	return info
}

func (b *Bot) Usage(ctx context.Context, chat feature.Chat, key bool) feature.Usage {
	var u feature.Usage
	if day := b.spending(); day != nil {
		u.Tracked = true
		u.Spent, u.Limit, u.Resets = day.usage(chat.Key())
	}
	if key && b.ai() != nil {
		k, err := b.ai().KeyUsage(ctx)
		if err != nil {
			b.log(chat).Warnf("couldn't read the API key's usage: %v", err)
		}
		u.Key = k
	}
	return u
}

func (b *Bot) CallAPI(ctx context.Context, path string, body map[string]any) (json.RawMessage, error) {
	if b.ai() == nil {
		return nil, errors.New("no model")
	}
	chat, charged := feature.ChargedChat(ctx)
	if model.Metered(ctx) || !charged { // a tool's cost counts toward its reply; with neither, Call refuses
		return b.ai().Call(ctx, path, body)
	}
	if (logx.Ctx(ctx) == logx.L{}) { // the call is logged as the chat's, whatever ctx it came with
		ctx = logx.With(ctx, b.log(chat))
	}
	key := chat.Key()
	if day := b.spending(); day != nil {
		if over, _ := day.over(key); over {
			return nil, errOverBudget
		}
	}
	ctx, spent := model.Meter(ctx)
	data, err := b.ai().Call(ctx, path, body)
	if cost, ok := spent(); ok {
		if day := b.spending(); day != nil {
			day.add(key, cost)
		}
	}
	return data, err
}

// errOverBudget refuses a call charged to a chat that has spent its daily
// budget.
var errOverBudget = errors.New("the chat has reached its daily budget")

func (b *Bot) OnReload(fn func(context.Context)) { b.reloads = append(b.reloads, fn) }

func (b *Bot) Go(fn func(context.Context)) {
	b.running.Go(func() { fn(b.ctx) })
}

func (b *Bot) Media(ctx context.Context, msg feature.Message, i int) ([]byte, error) {
	return b.net.Media(ctx, msg, i)
}

func (b *Bot) Redact(text string) string { return b.net.Redact(text) }

func (b *Bot) Groups(ctx context.Context, user string) ([]feature.Group, error) {
	return b.net.Groups(ctx, user)
}

// Group asks the group's network for it directly if the network can
// (Grouper), else finds it in what Groups lists.
func (b *Bot) Group(ctx context.Context, user, id string) (feature.Group, bool, error) {
	n := b.on(feature.Chat{GroupID: id})
	if g, ok := n.(Grouper); ok {
		return g.Group(ctx, user, id)
	}
	gs, err := n.Groups(ctx, user)
	if i := slices.IndexFunc(gs, func(g feature.Group) bool { return g.ID == id }); i >= 0 {
		return gs[i], true, nil
	}
	return feature.Group{}, false, err
}

// IDs are user and what else user's network knows them by (Aliaser).
func (b *Bot) IDs(user string) []string {
	if a, ok := b.on(feature.Chat{User: user}).(Aliaser); ok {
		return a.IDs(user)
	}
	return []string{user}
}

// Deliver acts on msg, in its chat's mailbox, as if its sender had just
// posted it.
func (b *Bot) Deliver(msg feature.Message) {
	if !b.closing.Load() {
		b.post(Posted{Message: msg})
	}
}

// Reachable asks chat's network whether the bot may post there on its own
// now, as say does before it sends; false while the bot stops.
func (b *Bot) Reachable(ctx context.Context, chat feature.Chat) bool {
	return !b.closing.Load() && b.net.Reachable(ctx, chat)
}

// mayActIn reports whether the bot may change something in chat now: it may
// post there, on its own or, in a DM, under a DM pass. It is false once the
// bot stops, also where that began during the lookup.
func (b *Bot) mayActIn(ctx context.Context, chat feature.Chat) bool {
	return (b.passSends(chat) || b.Reachable(ctx, chat)) && !b.closing.Load() // a pass first: no lookup
}

// Stopping reports whether shutdown has begun.
func (b *Bot) Stopping() bool { return b.closing.Load() }

// Post sends p from the bot, in its chat's mailbox. Its OnSent is called
// once, whatever happens to it.
func (b *Bot) Post(p feature.Post) {
	p.OnSent = once(p.OnSent)
	if p.Edit != 0 {
		p.Label, p.Audio, p.ReplyTo = "", nil, 0
	}
	switch {
	case b.closing.Load(), p.Text == "" && len(p.Pictures) == 0 && len(p.Audio) == 0 && p.Video == nil &&
		(p.Edit == 0 || len(p.Markup.Buttons) == 0):
		p.OnSent(nil, true)
	default:
		b.post(Outgoing{Post: p})
	}
}

// once is onSent made safe to call more than once, the calls after the
// first doing nothing; nil does nothing.
func once(onSent func(sent []int64, dropped bool)) func(sent []int64, dropped bool) {
	var o sync.Once
	return func(sent []int64, dropped bool) {
		o.Do(func() {
			if onSent != nil {
				onSent(sent, dropped)
			}
		})
	}
}

// videoEditor is a network whose Caps have EditVideo: EditVideo is Net's
// Edit, with the clips' video in place of the pictures.
type videoEditor interface {
	EditVideo(chat feature.Chat, sent int64, text string, clips *feature.Clips, known map[string]string, mk feature.Markup) []int64
}

// say sends a post in its chat's slot, if the bot may still post there
// (or, for one marked Pass, while its DM holds a DM pass, or one being
// given: PassHooks.Sends), with @Name linked to the chat's known names.
// With a label, history keeps it as the bot's own entry, "[Label] text",
// clamped, unless the send fails; without one, nothing.
func (b *Bot) say(ctx context.Context, p feature.Post) {
	defer p.OnSent(nil, true) // if it is never sent
	l := logx.Ctx(ctx)
	if !(p.Pass && b.passSends(p.Chat)) && !b.net.Reachable(ctx, p.Chat) { // a pass first: no lookup
		l.Infof("dropped a post: its chat isn't reachable")
		b.unreached(p, feature.Unsure)
		return
	}
	key := p.Chat.Key()
	text, kept := captioned(p.Text, p.Pictures)
	p.Markup = b.stale(p.Chat, p.Markup)
	if p.Edit != 0 {
		if n, ok := b.on(p.Chat).(videoEditor); ok && p.Video != nil {
			sent := n.EditVideo(p.Chat, p.Edit, text, &p.Clips, b.chats.Names(key), p.Markup)
			if len(sent) == 0 {
				b.unreached(p, feature.Refused)
			}
			p.OnSent(sent, false)
			return
		}
		sent := b.net.Edit(p.Chat, p.Edit, text, p.Pictures, b.chats.Names(key), &p.Clips, p.Markup)
		if len(sent) == 0 {
			b.unreached(p, feature.Refused)
		}
		p.OnSent(sent, false)
		return
	}
	if len(p.Audio) > 0 {
		kept = strings.TrimSpace(kept + " [sent an audio clip]")
	}
	if p.Video != nil {
		kept = strings.TrimSpace(kept + " [sent a video]")
	}
	if p.Label == "" || b.ai() == nil { // with no model, nothing would read it
		sent := b.net.Send(p.Chat, text, p.Pictures, b.chats.Names(key), p.ReplyTo, &p.Clips, p.Markup)
		if len(sent) == 0 {
			b.unreached(p, feature.Refused)
		}
		b.keyboard(l, p, sent)
		p.OnSent(sent, len(sent) == 0)
		return
	}
	ref := b.pending()
	b.chats.Add(key, b.now(), 0, chats.Entry{Role: "assistant", Content: txt.Clamp("["+p.Label+"] "+kept, maxPostKept), Refs: []chats.Ref{ref}})
	sent := b.net.Send(p.Chat, text, p.Pictures, b.chats.Names(key), p.ReplyTo, &p.Clips, p.Markup)
	if len(sent) == 0 {
		b.chats.Withdraw(key, ref.ID) // the chat never saw it, and it may be posted again
		b.unreached(p, feature.Refused)
	} else {
		b.chats.Retag(key, ref.ID, botRefs(sent))
	}
	b.keyboard(l, p, sent)
	p.OnSent(sent, len(sent) == 0)
}

// unreached tells p, which didn't go, whether that was because its network
// can't be reached (Clips.Why), for a post that asks, where the network
// didn't say why itself: it doesn't answer the bot now either. Where it
// does, it was other: Unsure for a chat that isn't reachable, as the lookup
// that says so may have failed alone.
func (b *Bot) unreached(p feature.Post, other feature.Failure) {
	if p.Why == nil || *p.Why != feature.Refused || b.closing.Load() {
		return
	}
	if feature.Unsure.Settled(b.on(p.Chat).Up) == feature.Down {
		other = feature.Down
	}
	p.Failed(other)
}

// keyboard remembers the reply keyboard a post sent in a DM set or took
// away, where the network shows one, so a message of one of its labels is
// handled as its command.
func (b *Bot) keyboard(l logx.L, p feature.Post, sent []int64) {
	mk := p.Markup
	switch {
	case len(sent) == 0 || p.Chat.GroupID != "" || !b.on(p.Chat).Caps().Keyboard:
	case mk.NoKeyboard:
		b.keys.set(l, p.Chat.Key(), nil, true)
	case len(mk.Keyboard) > 0:
		b.keys.set(l, p.Chat.Key(), mk.Keyboard, false)
	}
}

// stale is mk without its keyboard where that keyboard goes only where it
// is stale (KeyboardIfStale) and the DM's is not: the same, or turned off.
func (b *Bot) stale(chat feature.Chat, mk feature.Markup) feature.Markup {
	if mk.KeyboardIfStale && len(mk.Keyboard) > 0 && (chat.GroupID != "" || b.keys.fresh(chat.Key(), mk.Keyboard)) {
		mk.Keyboard = nil
	}
	mk.KeyboardIfStale = false
	return mk
}

// pressed runs the OnPress hooks for a press in its chat's slot, and
// answers it with the answer of the first that takes it, or nothing.
func (b *Bot) pressed(ctx context.Context, r Pressed) {
	answer := ""
	defer func() { r.Answer(answer) }() // also if a hook panics
	for _, fn := range b.presses {
		if a, ok := fn(ctx, r.Press); ok {
			answer = a
			return
		}
	}
}

// onceAnswer is answer made safe to call more than once, the calls after
// the first doing nothing; nil does nothing.
func onceAnswer(answer func(string)) func(string) {
	var o sync.Once
	return func(text string) {
		o.Do(func() {
			if answer != nil {
				answer(text)
			}
		})
	}
}

// maxPostKept caps what history keeps of a post.
const maxPostKept = 500

// React puts emoji on msg, in chat's mailbox at low priority, merged with
// the reactions already waiting there: a later one on the same message
// replaces the earlier, and past maxReactions the oldest is dropped.
func (b *Bot) React(chat feature.Chat, msg feature.Message, emoji string) {
	if b.closing.Load() || emoji == "" || msg.Timestamp == 0 { // a message the bot made can't be reacted to
		return
	}
	msg.Chat = chat
	add := Reacted{Chat: chat, Reactions: []Reaction{{Message: msg, Emoji: emoji}}}
	l := b.log(chat)
	merge := func(waiting, m Received) Received { return mergeReactions(l, waiting, m) }
	if err := b.chats.PostLow(chat.Key(), add, merge); err != nil {
		b.dropped(add, err)
	}
}

// SetTimer turns on a DM's disappearing-messages timer, where its network
// can and the bot may post, if only under a DM pass.
func (b *Bot) SetTimer(ctx context.Context, chat feature.Chat, d time.Duration) bool {
	n, ok := b.on(chat).(TimerSetter)
	return ok && chat.GroupID == "" && b.mayActIn(ctx, chat) && n.SetTimer(ctx, chat, d)
}

// Delete deletes the bot's own message in chat, where its network can and
// the bot may post, if only under a DM pass.
func (b *Bot) Delete(ctx context.Context, chat feature.Chat, sent int64) (gone bool, why feature.Failure) {
	n, ok := b.on(chat).(Deleter)
	if !ok {
		return false, feature.Refused
	}
	other := feature.Unsure
	if b.mayActIn(ctx, chat) {
		if gone, why = n.Delete(ctx, chat, sent); gone {
			return true, feature.Refused
		}
		other = feature.Refused
	}
	b.unreached(feature.Post{Chat: chat, Clips: feature.Clips{Why: &why}}, other)
	return false, why
}

// Typing shows the bot typing in chat until stop is called.
func (b *Bot) Typing(chat feature.Chat) (stop func()) {
	if b.closing.Load() {
		return func() {}
	}
	var o sync.Once
	s := b.net.Typing(chat)
	return func() { o.Do(s) }
}

// mergeReactions adds m's reactions to those waiting: one on a message
// that already has one waiting replaces it, and past maxReactions the
// oldest is dropped, which is logged to l, the chat's network's log.
func mergeReactions(l logx.L, waiting, m Received) Received {
	w := waiting.(Reacted)
	w.Reactions = slices.Clone(w.Reactions)
	for _, r := range m.(Reacted).Reactions {
		w.Reactions = slices.DeleteFunc(w.Reactions, func(x Reaction) bool {
			return x.Message.Sender == r.Message.Sender && x.Message.Bot == r.Message.Bot && x.Message.Timestamp == r.Message.Timestamp
		})
		if len(w.Reactions) >= maxReactions {
			l.Warnf("dropped a reaction: %d already wait in its chat", maxReactions)
			w.Reactions = w.Reactions[1:]
		}
		w.Reactions = append(w.Reactions, r)
	}
	return w
}

// maxReactions caps the reactions waiting in one chat.
const maxReactions = 16

// react puts the waiting reactions on their messages in their chat's slot,
// skipping any message deleted or replaced by an edit since. A reaction the
// network refuses posts nothing: a feature's is an acknowledgement, not a
// message.
func (b *Bot) react(r Reacted) {
	for _, x := range r.Reactions {
		if !b.gone(x.Message) {
			if on, _ := b.net.React(r.Chat, x.Message, x.Emoji); !on {
				b.log(r.Chat).Debugf("a feature's reaction didn't go on")
			}
		}
	}
}

// event runs the OnEvent hooks in its chat's slot, and sends the first
// non-empty reply, with @Name linked to the chat's known names and the
// event's people, so a welcome can mention a newcomer.
func (b *Bot) event(ctx context.Context, e feature.Event) {
	for _, fn := range b.events {
		reply := fn(ctx, e)
		if reply == "" {
			continue
		}
		known := b.chats.Names(e.Chat.Key())
		if known == nil {
			known = map[string]string{}
		}
		people := []feature.Person{e.By}
		if m := e.Members; m != nil {
			people = append(append(people, m.Joined...), m.Left...)
		}
		for _, p := range people {
			chats.Claim(known, p.Name, p.ID)
		}
		b.net.Send(e.Chat, reply, nil, known, 0, nil, feature.Markup{})
		return
	}
}

// delivered handles a delivered message in its chat's slot. One that
// mentions the bot, or that a hook acts on, is answered like any addressed
// message; anything else the bot posts as written, with @Name linked to
// the group's members.
func (b *Bot) delivered(ctx context.Context, msg feature.Message) {
	r, ok := b.net.Delivered(ctx, msg)
	if !ok {
		return
	}
	pin, unpin, pinned := msg.Pin, msg.Unpin, msg.Pinned
	msg = r.Message
	msg.Delivered = true // whatever the network made of it, Deliver made it
	msg.Pin, msg.Unpin, msg.Pinned = pin, unpin, pinned
	key := msg.Chat.Key()
	if msg.Chat.GroupID != "" {
		b.chats.Learn(key, msg.Name, msg.Sender)
	}
	msg.Addressed = true
	if act := b.hooked(ctx, msg); !act.IsZero() || r.Mentioned {
		b.respond(ctx, msg, act, prompt(msg), nil)
		return
	}
	known := map[string]string{}
	for _, m := range r.Members {
		chats.Claim(known, m.Name, m.ID)
	}
	p := b.pending()
	if b.ai() != nil { // with no model, nothing would read it
		b.chats.Add(key, b.now(), msg.Expires, chats.Entry{Role: "user", Content: cmp.Or(msg.Name, "someone") + ": " + msg.Text, Context: true, Refs: []chats.Ref{p}})
	}
	b.sendKept(key, p, msg.Chat, msg.Text, nil, known, pinMarkup(msg))
}
