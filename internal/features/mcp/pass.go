package mcp

import (
	"context"
	"strings"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// A DM pass (dm_from_groups) lets someone the DM gate (<NETWORK>_DM_USERS)
// refuses go on in their DM with one addon, and only it, after they used
// that addon's direct command, or pressed its button, in a group the
// addon block's chats lists by ID. It is the addon's lease on their DM,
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
// gave, for leaseLife: a new one, where none was live, is logged on ctx's
// log, the group's, naming no one; a renewal isn't.
func (a *addon) give(ctx context.Context, dm feature.Chat, from string) {
	now := a.now()
	id := a.chatID(dm)
	a.mu.Lock()
	old, ok := a.leases[id]
	fresh := !ok || old.Pass == "" || !now.Before(old.Expires)
	a.leases[id] = lease{Chat: dm, Expires: now.Add(leaseLife), Pass: from}
	a.mu.Unlock()
	a.changed()
	if fresh {
		logx.Ctx(ctx).Infof("MCP server %s: a DM pass given, for %dh", a.server, int(leaseLife.Hours()))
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
// posts there go only while the DM gate allows them.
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
