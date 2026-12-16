package mcp

import (
	"context"
	"strings"
	"sync"
	"time"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// A DM pass (dm_from_groups) lets someone the DM gate (<NETWORK>_DM_USERS)
// refuses go on in their DM with one addon, and only it, after they used
// that addon's direct command, or pressed its button, in a group the
// addon block's chats lists by ID, and the addon then used their DM: it
// is offered for that call (offer), and given only once a post of the
// addon's goes there, or failed there and its report's result says the
// addon offered the DM link instead. It is the addon's lease on their DM,
// marked with the group that gave it (lease.Pass), so it lasts as the
// lease does: leaseLife from their last use of the addon, renewed by each
// (renewLocked), and it is saved with the lease. While it lasts, what they
// send in that DM reaches only the addons holding a pass there: their
// direct commands, their buttons and their watches. The core and the
// networks do the rest (feature.PassHooks).

// commandRun is a chat command's handler, as registered with Command.
type commandRun func(ctx context.Context, m feature.Message, args string) feature.Action

// listed is the pseudonym of the entry of the addon block's chats that
// names chat's group by ID (a Telegram topic's or a Slack thread's group
// too), and whether there is one: "all" is never one.
func (a *addon) listed(chat feature.Chat) (string, bool) {
	if chat.GroupID == "" {
		return "", false
	}
	group, _, _ := strings.Cut(chat.GroupID, "/")
	for _, c := range a.cfg.Chats {
		if c != "all" && (c == chat.GroupID || c == group) {
			return a.chatID(feature.Chat{GroupID: c}), true
		}
	}
	return "", false
}

// give leases dm to the addon with a DM pass that the listed group from
// gave, for leaseLife: a new one, where none was live, is logged on log,
// the group's, naming no one; a renewal isn't.
func (a *addon) give(log logx.L, dm feature.Chat, from string) {
	now := a.now()
	id := a.chatID(dm)
	a.mu.Lock()
	old, ok := a.leases[id]
	fresh := !ok || old.Pass == "" || !now.Before(old.Expires)
	a.leases[id] = lease{Chat: dm, Expires: now.Add(leaseLife), Pass: from}
	a.mu.Unlock()
	a.changed()
	if fresh {
		log.Infof("MCP server %s: a DM pass given, for %dh", a.server, int(leaseLife.Hours()))
	}
}

// passHeld reports whether the addon holds a live DM pass on chat, a DM.
func (a *addon) passHeld(chat feature.Chat) bool {
	if !a.cfg.DMFromGroups || chat.GroupID != "" || chat.User == "" {
		return false
	}
	now := a.now()
	id := a.chatID(chat)
	a.mu.Lock()
	defer a.mu.Unlock()
	l, ok := a.leases[id]
	return ok && l.Pass != "" && now.Before(l.Expires)
}

// holders are the addons holding a live DM pass on chat, in order.
func (k *keeper) holders(chat feature.Chat) []*addon {
	var out []*addon
	for _, a := range k.addons {
		if a.passHeld(chat) {
			out = append(out, a)
		}
	}
	return out
}

// left drops the DM passes that e's group gave each person e says left
// it (left, or removed, kicked or banned): a pass, though renewed by use
// in the DM, lasts no longer than its holder's place in the group that
// gave it, as far as the network tells. Each drop is logged on ctx's log,
// the group's, naming no one. The lease itself stays, so the addon's
// posts there go only while the DM gate allows them. A pass it offered
// them there and hasn't given yet is forgotten, unlogged.
func (a *addon) left(ctx context.Context, e feature.Event) {
	if e.Members == nil || len(e.Members.Left) == 0 || e.Chat.GroupID == "" || !a.cfg.DMFromGroups {
		return
	}
	group, _, _ := strings.Cut(e.Chat.GroupID, "/")
	froms := map[string]bool{} // a topic's entry gave passes too
	for _, c := range a.cfg.Chats {
		if g, _, _ := strings.Cut(c, "/"); c != "all" && g == group {
			froms[a.chatID(feature.Chat{GroupID: c})] = true
		}
	}
	if len(froms) == 0 {
		return
	}
	dropped := 0
	a.mu.Lock()
	for _, p := range e.Members.Left {
		if p.ID == "" {
			continue
		}
		id := a.chatID(feature.Chat{User: p.ID})
		if o := a.offers[id]; o != nil && froms[o.from] {
			delete(a.offers, id) // never given now
		}
		if l, ok := a.leases[id]; ok && froms[l.Pass] {
			l.Pass = ""
			a.leases[id] = l
			dropped++
		}
	}
	a.mu.Unlock()
	if dropped > 0 {
		a.changed()
		logx.Ctx(ctx).Infof("MCP server %s: %d DM pass(es) taken back: left the group", a.server, dropped)
	}
}

// passed reports whether any addon holds a live DM pass on chat. A
// network asks it on its reader goroutine: it only reads memory.
func (k *keeper) passed(chat feature.Chat) bool {
	for _, a := range k.addons {
		if a.passHeld(chat) {
			return true
		}
	}
	return false
}

// passMessage is the Action for a message a DM pass let in: the first
// holder's direct command (or alias, or its help) that it names, else the
// first holder's watch that takes it. Anything else, such as plain chat,
// another feature's or addon's command, or a command that would need the
// model, is left untaken, and the core refuses it as the DM gate would.
func (k *keeper) passMessage(ctx context.Context, m feature.Message) feature.Action {
	holders := k.holders(m.Chat)
	if name, args, ok := feature.ParseCommand(m.Text); ok {
		for _, a := range holders {
			if run := a.cmds[name]; run != nil {
				return run(ctx, m, args)
			}
		}
	}
	for _, a := range holders {
		if act := a.claim(ctx, m); !act.IsZero() {
			return act
		}
	}
	return feature.Action{}
}

// passPress takes a press a DM pass let in, under a holder's own answer or
// post with buttons.
func (k *keeper) passPress(ctx context.Context, p feature.Press) (string, bool) {
	for _, a := range k.holders(p.Chat) {
		if answer, ok := a.press(ctx, p); ok {
			return answer, true
		}
	}
	return "", false
}

// passEvent takes a reaction a DM pass let in, for a holder's watch.
func (k *keeper) passEvent(ctx context.Context, e feature.Event) bool {
	for _, a := range k.holders(e.Chat) {
		if a.reacted(ctx, e) {
			return true
		}
	}
	return false
}

// passOn is p marked Pass where the addon holds a live DM pass on its
// chat, so the core sends it there though the DM gate refuses its person.
func (a *addon) passOn(p feature.Post) feature.Post {
	p.Pass = a.passHeld(p.Chat)
	return p
}

// keepPass is whether a saved lease's DM pass still stands: the addon block
// still has dm_from_groups and dms, and its chats still list the group
// that gave it, by ID.
func (a *addon) keepPass(from string) bool {
	if from == "" || !a.cfg.DMFromGroups || !a.cfg.DMs {
		return false
	}
	for _, c := range a.cfg.Chats {
		if c != "all" && a.chatID(feature.Chat{GroupID: c}) == from {
			return true
		}
	}
	return false
}

// passGrace is how long after the end of an addon's call that offered a
// DM pass (offerPass) a post op to that DM, read from the outbox, still
// counts for it: an addon queues its post during the call, and the bot
// reads it once told. Tests shorten it.
var passGrace = 15 * time.Second

// offerLife is the longest an offer is kept, whatever it still waits for,
// such as a report call that never comes.
const offerLife = 10 * time.Minute

// offer is a DM pass offered to the person whose DM is dm, for a call of
// the addon in the listed group whose pseudonym is from, and not given
// yet: it is in memory only, and nothing of it is saved or logged. While
// it is open, the addon's post ops to dm, read from the outbox, may go
// there (marked Pass): the first sent gives the pass (taken), as does a
// failed one's report whose result has LinkOffered. Once it is closed
// and none of its posts is in flight, it is forgotten.
type offer struct {
	dm    feature.Chat
	from  string
	log   logx.L // the group's, for the line when the pass is given
	calls int    // the calls it was offered in still running
	open  bool   // a call runs, or one ended less than passGrace ago
	ended int    // calls ended, so a grace timer knows whether it is the last's
	posts int    // its posts in flight: being sent, or their report awaited
}

// offerPass offers a DM pass on dm, which the listed group from would
// give, for a call of the addon now starting, and returns what to call
// once the call ends (the bot has its result, or gave up on it): from
// then, passGrace more for its posts to be read.
func (a *addon) offerPass(log logx.L, dm feature.Chat, from string) (done func()) {
	id := a.chatID(dm)
	a.mu.Lock()
	o := a.offers[id]
	if o == nil {
		o = &offer{dm: dm}
		a.offers[id] = o
		time.AfterFunc(offerLife, func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.offers[id] == o {
				delete(a.offers, id)
			}
		})
	}
	o.from, o.log, o.open = from, log, true
	o.calls++
	a.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { a.callEnded(id, o) }) }
}

// callEnded closes o passGrace after the last call it was offered in
// ends, unless another starts meanwhile.
func (a *addon) callEnded(id string, o *offer) {
	a.mu.Lock()
	o.calls--
	o.ended++
	n := o.ended
	a.mu.Unlock()
	time.AfterFunc(passGrace, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if o.ended == n && o.calls == 0 {
			o.open = false
			a.forgetOffer(id, o)
		}
	})
}

// forgetOffer forgets o, the offer on the DM whose pseudonym is id, once
// it is closed and none of its posts is in flight. a.mu is held.
func (a *addon) forgetOffer(id string, o *offer) {
	if !o.open && o.posts <= 0 && a.offers[id] == o {
		delete(a.offers, id)
	}
}

// offered is the open offer on the DM whose pseudonym is id, for a post op
// to it, if there is one and the addon holds no live pass there (a post
// then goes as under any pass); else nil. a.mu is held.
func (a *addon) offered(id string, now time.Time) *offer {
	o := a.offers[id]
	if o == nil || !o.open {
		return nil
	}
	if l, ok := a.leases[id]; ok && l.Pass != "" && now.Before(l.Expires) && a.cfg.DMFromGroups {
		return nil
	}
	return o
}

// offering reports whether an offer on chat, a DM, is open or has posts
// in flight: its posts marked Pass may go.
func (a *addon) offering(chat feature.Chat) bool {
	if !a.cfg.DMFromGroups || chat.GroupID != "" || chat.User == "" {
		return false
	}
	id := a.chatID(chat)
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.offers[id] != nil
}

// postOffered counts a post under o, about to be sent.
func (a *addon) postOffered(o *offer) {
	a.mu.Lock()
	o.posts++
	a.mu.Unlock()
}

// taken gives the pass o offered, on the DM whose pseudonym is id: a post
// under it was sent there, or its report's result says the addon offered
// the DM link instead. Not if it was forgotten meanwhile, such as when
// its person left the group.
func (a *addon) taken(id string, o *offer) {
	a.mu.Lock()
	ok := a.offers[id] == o
	if ok {
		delete(a.offers, id)
	}
	log, dm, from := o.log, o.dm, o.from
	a.mu.Unlock()
	if ok {
		a.give(log, dm, from)
	}
}

// postDone is a post under o done with: sent, dropped, or its report
// answered.
func (a *addon) postDone(o *offer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	o.posts--
	a.forgetOffer(a.chatID(o.dm), o)
}

// reported is a failed post's report under o answered: with linkOffered,
// the pass is given.
func (a *addon) reported(o *offer, r ext.Report, linkOffered bool) {
	if linkOffered && !r.Sent && r.Reason == ext.ReportFailed {
		a.taken(a.chatID(o.dm), o)
	}
	a.postDone(o)
}

// sends reports whether a post marked Pass may go to chat, a DM: some
// addon holds a live pass there, or has one offered.
func (k *keeper) sends(chat feature.Chat) bool {
	for _, a := range k.addons {
		if a.passHeld(chat) || a.offering(chat) {
			return true
		}
	}
	return false
}
