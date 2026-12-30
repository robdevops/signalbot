package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode/utf16"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// maxReruns is how many direct commands' posts are kept for their buttons,
// the oldest forgotten first: a button under one forgotten does nothing.
const maxReruns = 300

// maxChartArgs caps, in bytes, the arguments the model gave a tool whose
// chart in its answer gets 🔄, as kept with the post: past it, no button.
const maxChartArgs = 1024

// Button data under a re-runnable post: refresh, or "=" and a value.
const (
	pressRefresh = "rerun"
	pressValue   = "rerun="
)

// reruns are the posts of plain servers' direct commands, feed items'
// charts, and plain servers' charts in the model's answers, each with the
// call it shows, so a button under one makes the call again, with another
// of its values or the same, and edits the post.
// Only on a network with buttons; where there are none, /name value does
// it.
type reruns struct {
	store  feature.Store
	h      feature.Host
	cmds   map[string]rerunCmd // by server and command, "server/name"
	charts map[string]drawer   // by server: plain servers, and those with a feed
	tools  map[string]bool     // "server/tool": a plain server's tools offered to the model, whose charts in its answers 🔄 draws again

	mu    sync.Mutex
	posts []rerunPost // oldest first
}

// rerunCmd is a command a post can be made again by.
type rerunCmd struct {
	d *plainDirect
	c chatCommand
}

// drawer draws a chart: tool called with args, its pictures and the text
// for its user; no pictures if it can't.
type drawer func(ctx context.Context, tool string, args map[string]any) feature.Action

// rerunPost is a post and the call it shows, as saved: a direct command,
// or a chart (Tool set): a feed item's, whose text stays as the item's, or
// one in a model's answer (Caption), whose text becomes the tool's own.
type rerunPost struct {
	Chat    feature.Chat `json:"chat"`
	Sent    int64        `json:"sent"` // the message its buttons are under
	Server  string       `json:"server"`
	Command string       `json:"command,omitempty"`
	Value   string       `json:"value,omitempty"`    // its arg's value, if any
	Picture bool         `json:"picture,omitempty"`  // it is a picture, its text the caption
	OnPress string       `json:"on_press,omitempty"` // for buttons its answer declared: the tool a press calls, with the button's data

	Tool      string         `json:"tool,omitempty"`
	Arguments map[string]any `json:"arguments,omitempty"` // with Arg's value as it is now
	Arg       string         `json:"arg,omitempty"`
	Values    []string       `json:"values,omitempty"`
	Text      string         `json:"text,omitempty"`
	Caption   bool           `json:"caption,omitempty"` // redrawn with the tool's text for its user in place of Text
}

// newReruns are the posts saved in store, if it can be read.
func newReruns(h feature.Host, store feature.Store) *reruns {
	r := &reruns{store: store, h: h, cmds: map[string]rerunCmd{}, charts: map[string]drawer{}, tools: map[string]bool{}}
	if _, err := store.Load(&r.posts); err != nil {
		logx.Warnf("MCP: the direct commands' posts can't be read, so buttons under them do nothing: %v", err)
		r.posts = nil
	}
	return r
}

// add lets name, a command of d, be made again from its posts.
func (r *reruns) add(d *plainDirect, name string, c chatCommand) {
	r.cmds[d.server+"/"+name] = rerunCmd{d, c}
}

// offer gives act, the answer to /name with value, buttons, and remembers
// the post it goes out in.
// Only an answer that goes out as one message gets them, so the buttons
// are on it and an edit can replace all of it.
func (r *reruns) offer(act *feature.Action, chat feature.Chat, d *plainDirect, name, value string) {
	if act.Answer == "" && len(act.Pictures) == 0 || !r.h.Net(chat).Caps.Buttons || !r.oneMessage(*act, chat) {
		return
	}
	act.Markup.Buttons = cmdButtons(r.cmds[d.server+"/"+name].c, value)
	pic := len(act.Pictures) > 0
	act.OnSent = func(sent []int64, dropped bool) {
		if !dropped && len(sent) == 1 {
			r.keep(rerunPost{Chat: chat, Sent: sent[0], Server: d.server, Command: name, Value: value, Picture: pic}, 0)
		}
	}
}

// oneMessage reports whether act goes out as one message: text the
// network doesn't split, or one picture with its text as the caption, where
// the network limits each. Markdown can only shorten the text, so a fit
// counted before it is one.
func (r *reruns) oneMessage(act feature.Action, chat feature.Chat) bool {
	net := r.h.Net(chat)
	caps := net.Caps
	fits := func(limit int) bool { return limit == 0 || len(utf16.Encode([]rune(act.Answer))) <= limit }
	switch len(act.Pictures) {
	case 0:
		if net.Fits != nil {
			return net.Fits(act.Answer)
		}
		return fits(caps.Text)
	case 1:
		return fits(caps.Caption)
	}
	return false
}

// cmdButtons are the buttons of c's post with value ("" for its default).
func cmdButtons(c chatCommand, value string) [][]feature.Button {
	if value == "" {
		value, _ = c.Args[c.Arg].(string)
	}
	return buttons(c.Values, value)
}

// chart offers the buttons of a feed item's chart, drawn by server's tool
// with args, arg's values the choices (🔄 when it has none), under the post of text and pics in
// chat, if it is one message; and remembers the post.
func (r *reruns) chart(p *feature.Post, server, tool string, args map[string]any, arg string, values []string) {
	if len(p.Pictures) != 1 || !r.h.Net(p.Chat).Caps.Buttons || !r.oneMessage(feature.Action{Answer: p.Text, Pictures: p.Pictures}, p.Chat) {
		return
	}
	if arg == "" {
		values = nil // nothing says what the values are of: refresh alone
	}
	current, _ := args[arg].(string) // may be none of the values: no button is highlighted
	p.Markup.Buttons = buttons(values, current)
	post := rerunPost{Chat: p.Chat, Server: server, Picture: true, Tool: tool, Arguments: args, Arg: arg, Values: values, Text: p.Text}
	p.OnSent = func(sent []int64, dropped bool) {
		if !dropped && len(sent) == 1 {
			post.Sent = sent[0]
			r.keep(post, 0)
		}
	}
}

// toolChart is the hook of a picture that server's tool, called by the
// model with arguments (its JSON), drew: under the model's answer, if it
// is that one picture in one message, 🔄 alone (the arguments name no
// choices), and the post remembered, so a press calls the tool again and
// puts its own text under the new chart. nil if the arguments can't be
// read or are too long to keep.
func (r *reruns) toolChart(server, tool, arguments string) func(*feature.Post) {
	args := map[string]any{}
	if len(arguments) > maxChartArgs || strings.TrimSpace(arguments) != "" && json.Unmarshal([]byte(arguments), &args) != nil {
		return nil
	}
	return func(p *feature.Post) {
		if len(p.Pictures) != 1 || !r.h.Net(p.Chat).Caps.Buttons || !r.oneMessage(feature.Action{Answer: p.Text, Pictures: p.Pictures}, p.Chat) {
			return
		}
		p.Markup.Buttons = buttons(nil, "")
		post := rerunPost{Chat: p.Chat, Server: server, Picture: true, Tool: tool, Arguments: args, Caption: true}
		p.OnSent = func(sent []int64, dropped bool) {
			if !dropped && len(sent) == 1 {
				post.Sent = sent[0]
				r.keep(post, 0)
			}
		}
	}
}

// buttons are a post's buttons: one per value, the current one
// highlighted (Telegram: blue), if they fit; else refresh alone. Pressing
// the current value draws it again, so it is the refresh where there are
// values. An alert's chart may have a value that isn't one of them: then
// none is highlighted, and none draws that one again.
func buttons(values []string, value string) [][]feature.Button {
	fit := len(values) < maxRows*maxPerRow && !slices.ContainsFunc(values, func(v string) bool { return len(pressValue)+len(v) > maxData })
	var btns []feature.Button
	if fit {
		for _, v := range values {
			btns = append(btns, feature.Button{Label: clampLabel(v), Data: pressValue + v, Highlight: v == value})
		}
	}
	if len(btns) == 0 {
		btns = append(btns, feature.Button{Label: "🔄", Data: pressRefresh})
	}
	return slices.Collect(slices.Chunk(btns, maxPerRow))
}

// clampLabel is s cut to a button label's size.
func clampLabel(s string) string {
	if r := []rune(s); len(r) > maxLabel {
		return string(r[:maxLabel])
	}
	return s
}

// sameChat reports whether a post in chat could be pressed as in pressed:
// the same chat, or, on Telegram, a forum topic of the group a press under
// an older message names alone. Telegram's message IDs are the group's,
// whatever the topic.
func sameChat(chat, pressed feature.Chat) bool {
	return chat == pressed || pressed.GroupID != "" && !strings.Contains(pressed.GroupID, "/") && strings.HasPrefix(chat.GroupID, pressed.GroupID+"/")
}

// keep remembers p, in place of the post sent as old if that isn't 0, and
// saves them all.
func (r *reruns) keep(p rerunPost, old int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.posts = slices.DeleteFunc(r.posts, func(x rerunPost) bool {
		return x.Chat == p.Chat && (x.Sent == p.Sent || old != 0 && x.Sent == old)
	})
	r.posts = append(r.posts, p)
	if n := len(r.posts) - maxReruns; n > 0 {
		r.posts = slices.Delete(r.posts, 0, n)
	}
	if err := r.store.Save(r.posts); err != nil {
		logx.Warnf("MCP: the direct commands' posts can't be saved: %v", err)
	}
}

// forget drops the post sent at sent in chat, whose buttons are gone.
func (r *reruns) forget(chat feature.Chat, sent int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.posts = slices.DeleteFunc(r.posts, func(x rerunPost) bool { return x.Chat == chat && x.Sent == sent })
	if err := r.store.Save(r.posts); err != nil {
		logx.Warnf("MCP: the direct commands' posts can't be saved: %v", err)
	}
}

// press makes a post's call again, if p is under one, and edits the post
// with what comes back. It runs in the chat's slot, so presses in a chat
// take turns, and their edits go out in order.
func (r *reruns) press(ctx context.Context, p feature.Press) (answer string, ok bool) {
	r.mu.Lock()
	i := slices.IndexFunc(r.posts, func(x rerunPost) bool { return x.Sent == p.Sent && sameChat(x.Chat, p.Chat) })
	var post rerunPost
	if i >= 0 {
		post = r.posts[i]
	}
	r.mu.Unlock()
	if i < 0 {
		return "", false // an addon's, or forgotten
	}
	p.Chat = post.Chat // in a forum, its topic, which a press on an older message doesn't name
	if post.OnPress != "" {
		return r.pressed(ctx, p, post)
	}
	value, chose := strings.CutPrefix(p.Data, pressValue)
	if !chose && p.Data != pressRefresh {
		return "", false
	}
	if post.Tool != "" {
		return r.redraw(ctx, p, post, value, chose)
	}
	cmd, known := r.cmds[post.Server+"/"+post.Command]
	switch {
	case !known:
		return "That button no longer works.", true
	case !chose:
		value = post.Value
	case !slices.Contains(cmd.c.Values, value):
		return "That choice no longer works.", true
	}
	if why := r.refused(ctx, p, post.Command, cmd.c); why != "" {
		return why, true
	}
	act, onPress, done := cmd.d.call(ctx, post.Command, cmd.c, value, false, false)
	if !done {
		return act.Answer, true // told on the button, leaving the post as it was
	}
	cmd.d.nothing(&act)
	if onPress != "" { // the result declares buttons of its own: they take the place of the values
		post.Value = value
		return r.redrawn(p, post, cmd, act, onPress), true
	}
	next := post
	next.Value, next.Picture = value, len(act.Pictures) > 0
	switch {
	case !r.oneMessage(act, p.Chat):
		// Too much for one message: sent anew, without buttons, and the
		// post stays as it was, its buttons working.
		r.h.Post(feature.Post{Chat: p.Chat, Text: act.Answer, Pictures: act.Pictures, Markup: feature.Markup{Silent: cmd.d.silent, LinkTexts: cmd.d.linkTexts}})
	case next.Picture != post.Picture:
		// A picture where there was none, or none where there was one: a
		// message can't become the other, so it is a new post, with its own
		// buttons, and the old one keeps its own.
		r.h.Post(feature.Post{Chat: p.Chat, Text: act.Answer, Pictures: act.Pictures,
			Markup: feature.Markup{Buttons: cmdButtons(cmd.c, value), Silent: cmd.d.silent, LinkTexts: cmd.d.linkTexts},
			OnSent: func(sent []int64, dropped bool) {
				if !dropped && len(sent) == 1 {
					next.Sent = sent[0]
					r.keep(next, 0)
				}
			}})
	default:
		r.h.Post(feature.Post{Chat: p.Chat, Text: act.Answer, Pictures: act.Pictures, Edit: p.Sent,
			Markup: feature.Markup{Buttons: cmdButtons(cmd.c, value), Silent: cmd.d.silent, LinkTexts: cmd.d.linkTexts},
			OnSent: func(sent []int64, dropped bool) {
				if len(sent) == 1 {
					next.Sent = sent[0]
					r.keep(next, p.Sent)
				}
			}})
	}
	return "", true
}

// offerPress keeps the buttons act's result declared, whose presses call
// onPress, if the network shows buttons and act goes out as one message,
// and remembers the post they go out under; else it leaves them off.
func (r *reruns) offerPress(act *feature.Action, chat feature.Chat, d *plainDirect, name, onPress string) {
	if len(act.Markup.Buttons) == 0 || !r.h.Net(chat).Caps.Buttons || !r.oneMessage(*act, chat) {
		act.Markup.Buttons = nil
		return
	}
	post := rerunPost{Chat: chat, Server: d.server, Command: name, Picture: len(act.Pictures) > 0, OnPress: onPress}
	act.OnSent = func(sent []int64, dropped bool) {
		if !dropped && len(sent) == 1 {
			post.Sent = sent[0]
			r.keep(post, 0)
		}
	}
}

// pressed calls the tool of post, a plain server's answer with buttons it
// declared, with the button's data, if the presser may run its command (its
// allowed), and edits the post with what comes back, as press does a
// rerun's: the result's own buttons, or none, under it. An empty result
// changes nothing, but shows its toast (_meta's), if any, to the presser,
// such as why the press can't be done; a failure is told on the button.
func (r *reruns) pressed(ctx context.Context, p feature.Press, post rerunPost) (string, bool) {
	cmd, known := r.cmds[post.Server+"/"+post.Command]
	if !known {
		return "That button no longer works.", true
	}
	if why := r.refused(ctx, p, post.Command, cmd.c); why != "" {
		return why, true
	}
	act, onPress, toast, done := cmd.d.invokeToast(ctx, "a press", "a press called "+post.OnPress, cmd.c, "tools/call",
		map[string]any{"name": post.OnPress, "arguments": map[string]any{"press": p.Data}}, false)
	switch {
	case !done:
		return act.Answer, true // told on the button, leaving the post as it was
	case act.Answer == "" && len(act.Pictures) == 0:
		return toast, true
	}
	return r.redrawn(p, post, cmd, act, onPress), true
}

// refused is why p's presser may not run name, c, by its allowed; "" if
// they may, as anyone may a command without one.
func (r *reruns) refused(ctx context.Context, p feature.Press, name string, c chatCommand) string {
	if c.Allowed == nil {
		return ""
	}
	return refusal(ctx, r.h, feature.Message{Chat: p.Chat, Sender: p.By.ID}, name, c.allowed)
}

// redrawn posts act, what a press under post brought, in place of post,
// under the buttons act declared, whose presses call onPress, or none.
func (r *reruns) redrawn(p feature.Press, post rerunPost, cmd rerunCmd, act feature.Action, onPress string) string {
	next := post
	next.Picture, next.OnPress = len(act.Pictures) > 0, onPress
	markup := feature.Markup{Buttons: act.Markup.Buttons, Silent: cmd.d.silent, LinkTexts: cmd.d.linkTexts}
	keep := func(old int64) func([]int64, bool) {
		return func(sent []int64, dropped bool) {
			switch {
			case dropped || len(sent) != 1:
			case next.OnPress != "":
				next.Sent = sent[0]
				r.keep(next, old)
			case old != 0: // edited, its buttons gone with the result's none
				r.forget(p.Chat, old)
			}
		}
	}
	switch {
	case !r.oneMessage(act, p.Chat):
		// Too much for one message: sent anew, without buttons, and the
		// post stays as it was, its buttons working.
		r.h.Post(feature.Post{Chat: p.Chat, Text: act.Answer, Pictures: act.Pictures, Markup: feature.Markup{Silent: cmd.d.silent, LinkTexts: cmd.d.linkTexts}})
	case next.Picture != post.Picture:
		// A message can't turn from text into a picture, or back: a new
		// post, with its own buttons; the old one keeps its own.
		r.h.Post(feature.Post{Chat: p.Chat, Text: act.Answer, Pictures: act.Pictures, Markup: markup, OnSent: keep(0)})
	default:
		r.h.Post(feature.Post{Chat: p.Chat, Text: act.Answer, Pictures: act.Pictures, Edit: p.Sent, Markup: markup, OnSent: keep(p.Sent)})
	}
	return ""
}

// redraw makes a chart again, with value as its arg if chose, else as it
// was, and edits the post: the item's text over the new chart, or, for a
// chart in a model's answer, the tool's text for its user, left out if it
// is too long for a caption.
func (r *reruns) redraw(ctx context.Context, p feature.Press, post rerunPost, value string, chose bool) (string, bool) {
	draw, known := r.charts[post.Server]
	switch {
	case !known, post.Caption && !r.tools[post.Server+"/"+post.Tool]: // a tool since blocked, or no longer the model's
		return "That button no longer works.", true
	case chose && !slices.Contains(post.Values, value):
		return "That choice no longer works.", true
	}
	args := maps.Clone(post.Arguments)
	if args == nil {
		args = map[string]any{}
	}
	if chose {
		args[post.Arg] = value
	}
	act := draw(ctx, post.Tool, args)
	if len(act.Pictures) == 0 {
		return "The chart couldn't be drawn just now.", true
	}
	pics, text := act.Pictures[:1], post.Text
	if post.Caption {
		if text = act.Answer; !r.oneMessage(feature.Action{Answer: text, Pictures: pics}, p.Chat) {
			text = ""
		}
	}
	next := post
	next.Arguments = args
	current, _ := args[post.Arg].(string)
	r.h.Post(feature.Post{Chat: p.Chat, Text: text, Pictures: pics, Edit: p.Sent,
		Markup: feature.Markup{Buttons: buttons(post.Values, current)},
		OnSent: func(sent []int64, dropped bool) {
			if len(sent) == 1 {
				next.Sent = sent[0]
				r.keep(next, p.Sent)
			}
		}})
	return "", true
}
