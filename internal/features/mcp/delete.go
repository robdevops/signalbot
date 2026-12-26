package mcp

import (
	"context"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
)

// delete does a delete op: it is queued in its chat after the addon's
// posts there read before it, so a post that sets the next reply keyboard
// is there before the one that set the last is gone, and made when its
// turn comes (mailDelete). It returns why it was dropped, if it was.
func (a *addon) delete(o ext.Op) (why string) {
	now := a.now()
	a.mu.Lock()
	l, leased := a.leases[o.Chat]
	leased = leased && now.Before(l.Expires)
	_, known := a.posted[o.Post]
	known = known || a.sending[o.Post] || a.waitsToPost(o.Post)
	a.mu.Unlock()
	switch {
	case !a.cfg.Post:
		return "deletes not allowed: they need post"
	case !leased || !a.allows(l.Chat):
		return "for a chat without a lease"
	case o.Post == "":
		return "malformed deletes"
	case !known:
		return "deletes of an unknown post"
	case a.host == nil || !a.host.Net(l.Chat).Caps.Delete:
		return "deletes where the network can't"
	}
	a.send(o.Chat, &outgoing{Post: feature.Post{Chat: l.Chat}, del: o.Post, editOp: o})
	return ""
}

// mailDelete makes the delete out, in its turn in the chat whose pseudonym
// is id: the post's message is deleted if it went alone in one, there. One
// of a post dropped after the delete was queued, and waiting to be posted
// again, is held until that post goes out. The chat's next post is mailed
// after it.
func (a *addon) mailDelete(id string, out *outgoing) {
	a.mu.Lock()
	p, ok := a.posted[out.del]
	if !ok && a.waitsToPost(out.del) {
		a.held[out.del] = append(a.held[out.del], out.editOp)
		a.mu.Unlock()
		a.mailNext(id)
		return
	}
	ok = ok && p.Chat == id && p.Alone && a.now().Before(p.Expires)
	a.mu.Unlock()
	if !ok {
		a.logFor(out.Chat).Warnf("addon %s: dropped 1 op: a delete of a post it can't delete (unknown, in another chat, not alone in one message, or forgotten)", a.server)
		a.mailNext(id)
		return
	}
	a.host.Go(func(ctx context.Context) {
		defer a.mailNext(id)
		if !a.host.Delete(ctx, out.Chat, p.Sent) {
			a.logFor(out.Chat).Warnf("addon %s: a delete failed", a.server)
			return
		}
		a.mu.Lock()
		delete(a.posted, out.del)
		delete(a.editables, out.del)
		a.mu.Unlock()
		a.changed()
	})
}
