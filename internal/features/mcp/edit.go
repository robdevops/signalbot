package mcp

import (
	"cmp"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

// An addon's text posts that went in one message are remembered for edit
// ops, in memory only, for editLife after they were sent, the newest
// maxEditable messages.
const (
	editLife    = postedLife
	maxEditable = maxPosted
	// maxEdits caps the edits of one message where the network has no
	// limit of its own, as edits aren't counted against the rate.
	maxEdits = 100
)

// editWindow is how long after it was sent a post of the addon's may be
// edited on a network with caps: its own limit, or how long the bot keeps
// the post's text, whichever is shorter.
func editWindow(caps feature.Caps) time.Duration {
	if caps.EditWindow > 0 {
		return min(caps.EditWindow, editLife)
	}
	return editLife
}

// editable is one message of the addon's that edit ops may change: its
// chat, and the pseudonym of it, when it was sent, the text of each post
// op that went in it, in turn (more than one when posts were merged), and
// how often it was edited since.
type editable struct {
	chat  feature.Chat
	id    string
	sent  int64
	texts []string
	at    time.Time
	edits int
}

// text is the message's text: its posts' texts merged as send merges
// them.
func (e *editable) text() string {
	var s string
	for _, t := range e.texts {
		s = merged(s, t)
	}
	return s
}

// editRef is a post op's place in an editable message.
type editRef struct {
	msg *editable
	i   int
}

// keepEditable remembers the message out went in as sent, in the chat
// whose pseudonym is id, for edits of its post ops: only one of text
// alone, sent in one message. a.mu is not held.
func (a *addon) keepEditable(id string, out *outgoing, sent []int64) {
	if len(sent) != 1 || len(out.Pictures) > 0 || len(out.Audio) > 0 || out.Video != nil || out.tool != "" || out.keyboard || len(out.texts) != len(out.ops) {
		return
	}
	now := a.now()
	e := &editable{chat: out.Chat, id: id, sent: sent[0], texts: slices.Clone(out.texts), at: now}
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, op := range out.ops {
		a.editables[op] = editRef{e, i}
	}
	a.trimEditable(now)
}

// trimEditable forgets the messages sent before editLife, and the oldest
// past maxEditable. a.mu is held.
func (a *addon) trimEditable(now time.Time) {
	var msgs []*editable
	for op, r := range a.editables {
		if now.Sub(r.msg.at) >= editLife {
			delete(a.editables, op)
		} else if !slices.Contains(msgs, r.msg) {
			msgs = append(msgs, r.msg)
		}
	}
	if len(msgs) <= maxEditable {
		return
	}
	slices.SortFunc(msgs, func(x, y *editable) int { return cmp.Or(x.at.Compare(y.at), cmp.Compare(x.sent, y.sent)) })
	old := msgs[:len(msgs)-maxEditable]
	for op, r := range a.editables {
		if slices.Contains(old, r.msg) {
			delete(a.editables, op)
		}
	}
}

// changeable is the chat of o, an edit or a delete op, and whether it may
// be queued there: the addon holds a lease on it, or o's post is still being
// sent there under a DM pass offered, and gives the lease once it goes.
// a.mu is held.
func (a *addon) changeable(o ext.Op, now time.Time) (feature.Chat, bool) {
	if l, ok := a.leases[o.Chat]; ok && now.Before(l.Expires) {
		return l.Chat, true
	}
	if of := a.offers[o.Chat]; of != nil && a.sending[o.Post] {
		return of.dm, true
	}
	return feature.Chat{}, false
}

// edit does an edit op (apply holds one for a post dropped and waiting
// to be posted again until it is sent): it is queued in its chat after
// the addon's posts there read before it, and made when its turn comes
// (mailEdit). It returns why it was dropped, if it was.
func (a *addon) edit(o ext.Op) (why string) {
	reports := o.Report != "" && a.only[o.Report]
	if o.Report != "" && !reports {
		return "edits with a report that isn't one of its tools for the bot alone"
	}
	now := a.now()
	a.mu.Lock()
	chat, leased := a.changeable(o, now)
	_, known := a.editables[o.Post]
	pending := o.Post != "" && a.sending[o.Post]
	a.mu.Unlock()
	text := ""
	if leased {
		text = txt.Clamp(a.fill(chat, strings.TrimSpace(o.Text)), maxAnswer)
	}
	switch {
	case !a.cfg.Post:
		why = "edits not allowed: they need post"
	case !leased || !a.allows(chat):
		why = "for a chat without a lease"
	case o.Post == "":
		why = "malformed edits"
	case text == "":
		why = "empty edits"
	case !known && !pending:
		why = "edits of a post it can't edit"
	}
	if why != "" {
		if reports {
			r := ext.Report{Op: o.ID, Reason: ext.ReportRefused}
			if chatPseudonym.MatchString(o.Chat) {
				r.Chat = o.Chat
			}
			a.report(r, chat, o.Report, nil)
		}
		return why
	}
	a.send(o.Chat, &outgoing{Post: feature.Post{Chat: chat, Text: text}, ops: []string{o.ID}, edit: o.Post, editOp: o, report: o.Report})
	return ""
}

// mailEdit makes the edit out, in its turn in the chat whose pseudonym is
// id: the post's message edited in place, with its new text, if the
// network can, within its limits, and the text fits in one message;
// otherwise it is dropped, never sent anew. Its report, if any, says
// which. One the network couldn't be reached for is made later, as a post
// is (again). The chat's next post is mailed after it.
func (a *addon) mailEdit(id string, out *outgoing) {
	now := a.now()
	log := a.logFor(out.Chat)
	a.mu.Lock()
	r, ok := a.editables[out.edit]
	var text string
	var e editable
	if ok {
		e = *r.msg
		texts := slices.Clone(e.texts)
		texts[r.i] = out.Text
		text = (&editable{texts: texts}).text()
	}
	a.mu.Unlock()
	var net feature.Net
	if a.host != nil {
		net = a.host.Net(out.Chat)
	}
	caps := net.Caps
	var why string
	switch {
	case !ok || e.id != id || now.Sub(e.at) >= editLife:
		why = "an edit of a post it can't edit (unknown, in another chat, not text alone in one message, or forgotten)"
	case !caps.Edit:
		why = "an edit where the network can't edit"
	case caps.EditLimit > 0 && e.edits >= caps.EditLimit, e.edits >= maxEdits, now.Sub(e.at) >= editWindow(caps):
		why = "an edit past the network's edit limits"
	case !fitsOne(net, text):
		why = "an edit too long for one message"
	}
	finish := func(edited, failed bool) {
		if edited || failed {
			a.answered(id, edited)
		}
		if out.report != "" {
			rep := ext.Report{Op: out.editOp.ID, Chat: id, Sent: edited}
			switch {
			case failed:
				rep.Reason = ext.ReportFailed
			case !edited:
				rep.Reason = ext.ReportRefused
			}
			a.report(rep, out.Chat, out.report, nil)
		}
		a.sent(log, out, true)
		a.mailNext(id)
	}
	if why != "" {
		log.Warnf("addon %s: dropped 1 op: %s", a.server, why)
		finish(false, false)
		return
	}
	var failed feature.Failure
	a.host.Post(a.passOn(feature.Post{Chat: out.Chat, Text: text, Edit: e.sent, Clips: feature.Clips{Why: &failed}, OnSent: func(sent []int64, dropped bool) {
		edited := !dropped && len(sent) == 1 && sent[0] == e.sent
		if !edited && a.untaken(id, out, failed) {
			return
		}
		if edited {
			a.mu.Lock()
			if r, ok := a.editables[out.edit]; ok && r.msg.sent == e.sent {
				r.msg.texts[r.i] = out.Text
				r.msg.edits++
			}
			a.mu.Unlock()
		} else {
			log.Warnf("addon %s: an edit failed", a.server)
		}
		finish(edited, !edited)
	}}))
}

// fitsOne reports whether text goes out as one message on net.
func fitsOne(net feature.Net, text string) bool {
	if net.Fits != nil {
		return net.Fits(text)
	}
	return net.Caps.Text == 0 || len(utf16.Encode([]rune(text))) <= net.Caps.Text
}
