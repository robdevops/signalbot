package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

// An addon's direct answers and posts with buttons are remembered, and
// saved, for pressLife, the newest maxPressPosts: a press under one
// forgotten calls nothing. Their text is kept in memory only.
const (
	maxPressPosts = 300
	pressLife     = 7 * 24 * time.Hour // a story's questions are pressed again days later
)

// pressTimeout is how long a press's call may take, while the button
// spins; tests shorten it. maxToast caps the answer shown, in characters.
var pressTimeout = 5 * time.Second

// pressDMWait bounds the check, before a press's call, of whether the bot
// may DM the presser (dm_from_groups), which a network may take 10s over,
// as the button spins meanwhile: a check that runs out gives no DM.
const pressDMWait = 2 * time.Second

const maxToast = 200

// pressPost is a direct answer or post of the addon's with buttons: the
// message they are under, and the tool their presses call; for a buttons
// op, the watch its result started or the post op's ID, in the chat with
// pseudonym ChatID, the text it was sent with (in memory only: after a
// restart, a buttons op must bring its text to edit it), if it went in
// one message, whether it had pictures or a video, and when it was sent and how
// often edited since.
type pressPost struct {
	Chat    feature.Chat `json:"chat"`
	Sent    int64        `json:"sent"`
	Tool    string       `json:"tool"`
	Expires time.Time    `json:"expires"`

	ChatID string    `json:"chatId"`
	Watch  string    `json:"watch,omitempty"`
	Post   string    `json:"post,omitempty"`
	Text   string    `json:"-"`
	Single bool      `json:"single,omitempty"`
	Pics   bool      `json:"pics,omitempty"`
	At     time.Time `json:"at"`
	Edits  int       `json:"edits,omitempty"`
}

// markup is the buttons btns under an answer or post in chat, and tool,
// which their presses call; none if there are none, if they break the rules,
// which is logged, or if chat's network shows no buttons.
func (a *addon) markup(log logx.L, chat feature.Chat, btns [][]ext.Button, tool string) (feature.Markup, string) {
	if len(btns) == 0 && tool == "" {
		return feature.Markup{}, ""
	}
	refuse := func(why string) (feature.Markup, string) {
		log.Warnf("MCP server %s: buttons left off: %s", a.server, why)
		return feature.Markup{}, ""
	}
	switch {
	case len(btns) == 0 || tool == "":
		return refuse("buttons without onPress, or onPress without buttons")
	case !a.only[tool]:
		return refuse("an onPress that isn't one of its tools for the bot alone")
	}
	mk, why := a.addonRows(chat, btns)
	if why != "" {
		return refuse(why)
	}
	if a.host == nil || !a.host.Net(chat).Caps.Buttons {
		return feature.Markup{}, ""
	}
	return mk, tool
}

// addonRows is an addon's btns as markup, or why they break the rules,
// within the limits of chat's network (buttonLimits).
func (a *addon) addonRows(chat feature.Chat, btns [][]ext.Button) (feature.Markup, string) {
	if a.host == nil {
		return buttonRows(btns)
	}
	total, rows := buttonLimits(a.host.Net(chat).Caps)
	return checkedRows(btns, total, rows)
}

// buttonLimits is how many buttons, and rows of them, a message may have
// on a network with caps: its own limits, else 5 rows of 5.
func buttonLimits(caps feature.Caps) (total, rows int) {
	return cmp.Or(caps.MaxButtons, maxRows*maxPerRow), cmp.Or(caps.ButtonRows, maxRows)
}

// buttonRows is btns as markup, or why they break the rules. Each
// button's data must be unique among them: Discord refuses a message
// whose buttons repeat one.
func buttonRows(btns [][]ext.Button) (feature.Markup, string) {
	return checkedRows(btns, maxRows*maxPerRow, maxRows)
}

// checkedRows is buttonRows with at most total buttons in at most rows
// rows, maxPerRow to a row on every network.
func checkedRows(btns [][]ext.Button, total, rows int) (feature.Markup, string) {
	var mk feature.Markup
	seen := map[string]bool{}
	if len(btns) == 0 || len(btns) > rows || slices.ContainsFunc(btns, func(row []ext.Button) bool { return len(row) == 0 || len(row) > maxPerRow }) {
		return mk, fmt.Sprintf("more than %d rows of %d buttons, an empty row, or none", rows, maxPerRow)
	}
	for _, row := range btns {
		if len(seen)+len(row) > total {
			return feature.Markup{}, fmt.Sprintf("more than %d buttons", total)
		}
		var out []feature.Button
		for _, b := range row {
			if !label(b.Label) || b.Data == "" || len(b.Data) > maxData {
				return feature.Markup{}, "a button's label or data empty or too long"
			}
			if seen[b.Data] {
				return feature.Markup{}, "two buttons with the same data"
			}
			seen[b.Data] = true
			var style string
			switch b.Style {
			case ext.ButtonSuccess, ext.ButtonDanger:
				style = string(b.Style)
			}
			out = append(out, feature.Button{Label: b.Label, Data: b.Data, Highlight: b.Highlight, Style: style})
		}
		mk.Buttons = append(mk.Buttons, out)
	}
	return mk, ""
}

// keepPress remembers p, the answer or post whose buttons are under p.Sent
// in p.Chat, in place of an earlier one in its chat for the same watch or
// post op.
func (a *addon) keepPress(p pressPost) {
	now := a.now()
	p.ChatID, p.At, p.Expires = a.chatID(p.Chat), now, now.Add(pressLife)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.presses = slices.DeleteFunc(a.presses, func(x pressPost) bool {
		return !now.Before(x.Expires) || x.Chat == p.Chat && x.Sent == p.Sent ||
			x.ChatID == p.ChatID && (p.Watch != "" && x.Watch == p.Watch || p.Post != "" && x.Post == p.Post)
	})
	a.presses = append(a.presses, p)
	if n := len(a.presses) - maxPressPosts; n > 0 {
		a.presses = slices.Delete(a.presses, 0, n)
	}
	a.changed()
}

// mailButtons makes the buttons op out, in its turn in the chat whose
// pseudonym is id (rebutton). One the network couldn't be reached for is
// made later, as a post is (again). The chat's next post is mailed after
// it.
func (a *addon) mailButtons(id string, out *outgoing) (why string) {
	finish := func() {
		a.sent(a.logFor(out.Chat), out, true)
		a.mailNext(id)
	}
	var failed feature.Failure
	p, why := a.rebutton(out.editOp, func(done bool) {
		if !done && a.untaken(id, out, failed) {
			return
		}
		a.answered(id, done)
		if !done {
			a.logFor(out.Chat).Warnf("addon %s: a buttons op failed", a.server)
		}
		finish()
	})
	if p == nil {
		finish()
		return why
	}
	out.Chat, p.Why = p.Chat, &failed
	a.host.Post(*p)
	return ""
}

// rebutton is the post that does a buttons op: it replaces the buttons under the addon's
// remembered direct answer whose result started o.Watch, or its post op
// o.Post, in the chat o.Chat names, keeping its onPress, by an edit, within the network's edit
// limits. For a text-only post, o.Text can also replace the text.
// Pictures and their captions are kept, unless o.Video or o.Images replaces
// them, with o.Text the caption, where the network can and the addon holds a
// lease on the chat. Once it is made or
// failed, made is called. With no post it returns why the op was dropped, if
// it was; one for an answer it doesn't remember, or can't edit now, is done
// with nothing changed.
func (a *addon) rebutton(o ext.Op, made func(done bool)) (post *feature.Post, why string) {
	now := a.now()
	a.mu.Lock()
	i := slices.IndexFunc(a.presses, func(x pressPost) bool {
		return x.ChatID == o.Chat && (o.Watch != "" && x.Watch == o.Watch || o.Post != "" && x.Post == o.Post) && now.Before(x.Expires)
	})
	var p pressPost
	if i >= 0 {
		p = a.presses[i]
	}
	l, leased := a.leases[o.Chat]
	leased = leased && now.Before(l.Expires)
	a.mu.Unlock()
	if i < 0 || a.host == nil || !a.allows(p.Chat) {
		return nil, ""
	}
	if !leased && (o.Video != nil || len(o.Images) > 0) { // new content, as a post is
		return nil, "for a chat without a lease"
	}
	mk, why := a.addonRows(p.Chat, o.Buttons)
	if why != "" {
		return nil, "buttons ops with " + why
	}
	log, caps := a.logFor(p.Chat), a.host.Net(p.Chat).Caps
	switch {
	case p.Pics && !caps.EditMedia:
		return nil, "buttons ops for an answer with pictures"
	case !caps.Buttons:
		return nil, ""
	case !p.Single:
		log.Debugf("MCP server %s: buttons left as they are: the answer went in several messages", a.server)
		return nil, ""
	case caps.EditLimit > 0 && p.Edits >= caps.EditLimit, caps.EditWindow > 0 && now.Sub(p.At) >= caps.EditWindow:
		log.Debugf("MCP server %s: buttons left as they are: past the network's edit limits", a.server)
		return nil, ""
	}
	var text string
	var video *feature.Video
	var pics []feature.Picture
	if o.Video != nil || len(o.Images) > 0 {
		text = txt.Clamp(a.fill(p.Chat, strings.TrimSpace(o.Text)), maxAnswer)
	}
	if o.Video != nil {
		switch {
		case !a.cfg.Post:
			return nil, "buttons ops with a video: they need post"
		case !caps.EditVideo:
			return nil, "buttons ops with a video, which the chat's network can't replace"
		}
		if video, why = a.video(p.Chat, o.Video); why != "" {
			return nil, "buttons ops with a video: " + why
		}
	} else if len(o.Images) > 0 {
		switch {
		case !a.cfg.Post:
			return nil, "buttons ops with images: they need post"
		case !caps.EditMedia:
			return nil, "buttons ops with images, which the chat's network can't replace"
		}
		if pics = a.pictures(log, p.Chat, o.Images); len(pics) == 0 {
			return nil, "buttons ops with images: none can be shown"
		}
		for i := range pics { // a sticker can't take a picture's place
			pics[i].Sticker, pics[i].Pack = nil, nil
		}
	} else if !p.Pics { // an edit with no content changes only the picture's buttons
		text = p.Text
		if t := strings.TrimSpace(o.Text); t != "" {
			text = txt.Clamp(a.fill(p.Chat, t), maxAnswer)
		}
		if text == "" { // its text isn't saved: after a restart, only an op with text can edit it
			log.Debugf("MCP server %s: buttons left as they are: the answer's text was lost in a restart, and the op has none", a.server)
			return nil, ""
		}
	}
	edit := a.passOn(feature.Post{Chat: p.Chat, Text: text, Pictures: pics, Clips: feature.Clips{Video: video}, Edit: p.Sent, Markup: mk, OnSent: func(sent []int64, dropped bool) {
		if dropped || len(sent) == 0 {
			made(false)
			return
		}
		last := sent[len(sent)-1]
		anew := last != p.Sent || len(sent) > 1
		a.mu.Lock()
		if j := slices.IndexFunc(a.presses, func(x pressPost) bool { return x.Chat == p.Chat && x.Sent == p.Sent }); j >= 0 {
			x := &a.presses[j]
			if video != nil || pics != nil {
				x.Pics = true
			} else if !p.Pics {
				x.Text = text
			}
			if anew {
				x.Sent, x.Single, x.At, x.Edits = last, len(sent) == 1, a.now(), 0
				// and so it is to later replies, reactions and deletes; a
				// post that wasn't alone still has its first message
				if op, ok := a.posted[x.Post]; ok && op.Chat == x.ChatID && op.Alone {
					op.Sent, op.Alone = sent[0], len(sent) == 1
					a.posted[x.Post] = op
				}
			} else {
				x.Edits++
			}
		}
		a.mu.Unlock()
		if anew { // to the chat's watches it is as a post's
			a.replied(p.Chat, sent)
			if len(pics) > 0 {
				a.guardPosted(p.Chat, sent)
			}
		}
		a.changed()
		made(true)
	}})
	return &edit, ""
}

// press calls the onPress tool of the addon's answer or post whose buttons p was
// pressed under, with the button's data and the presser's context, and
// returns the result's text, shown to the presser; ok is false if the
// answer isn't one of the addon's it remembers. The press leases the chat,
// so the addon can post what it does. Only the call's outcome, time and
// size are logged.
func (a *addon) press(ctx context.Context, p feature.Press) (answer string, ok bool) {
	if p.Sent == 0 {
		return "", false
	}
	now := a.now()
	a.mu.Lock()
	i := slices.IndexFunc(a.presses, func(x pressPost) bool { return x.Sent == p.Sent && sameChat(x.Chat, p.Chat) && now.Before(x.Expires) })
	var post pressPost
	if i >= 0 {
		post = a.presses[i]
	}
	a.mu.Unlock()
	if i < 0 {
		return "", false
	}
	p.Chat = post.Chat // in a forum, its topic, which a press on an older message doesn't name
	log := logx.Ctx(ctx)
	switch {
	case !a.allows(p.Chat) || p.By.ID == "":
		return "", true
	case !a.only[post.Tool]:
		log.Warnf("MCP server %s: a press refused: its tool isn't one for the bot alone", a.server)
		return "", true
	}
	select {
	case a.busy <- struct{}{}:
		defer func() { <-a.busy }()
	default:
		log.Warnf("MCP server %s: a press refused: %d calls already in flight", a.server, maxDirect)
		return a.title + " is busy, try again in a moment.", true
	}
	a.lease(p.Chat)
	dctx, dcancel := context.WithTimeout(ctx, pressDMWait)
	dm, done := a.dmFrom(dctx, p.Chat, p.By.ID) // before its time starts
	dcancel()
	defer done() // the call's end, for a DM pass offered
	ctx, cancel := context.WithTimeout(ctx, pressTimeout)
	defer cancel()
	start := time.Now()
	cc := a.context(feature.Message{Chat: p.Chat, Sender: p.By.ID, Name: p.By.Name, Handle: p.By.Handle, Timestamp: p.Sent, Bot: true, Addressed: true}, now)
	cc.Deadline = start.Add(pressTimeout).Unix()
	cc.DM, cc.DMLink = dm.DM, dm.DMLink
	res, err := a.conn.call(ctx, "tools/call", map[string]any{
		"name":      post.Tool,
		"arguments": ext.Press{Press: p.Data},
		"_meta":     map[string]any{ext.KeyContext: cc},
	})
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
	log.Infof("MCP server %s: a press called %s: %s in %dms, %d bytes", a.server, post.Tool, outcome, time.Since(start).Milliseconds(), len(res))
	if outcome != "ok" {
		return a.title + " couldn't do that just now.", true
	}
	if r.Meta.Watch != nil {
		a.watch(ctx, feature.Message{Chat: p.Chat, Sender: p.By.ID, Timestamp: p.Sent}, *r.Meta.Watch)
	}
	var parts []string
	for _, c := range r.Content {
		if c.Type == "text" {
			parts = append(parts, c.Text)
		}
	}
	return txt.Clamp(a.fill(p.Chat, strings.TrimSpace(strings.Join(parts, "\n"))), maxToast-1), true
}
