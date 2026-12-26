package mcp

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/ogg"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

// maxPages caps the pages of one outbox read, so an addon that always has
// more can't keep the reader.
const maxPages = 100

// Reading the outbox again: after a failed read, from retryDelay, doubling
// to maxRetryDelay while reads keep failing; a post dropped before it was
// sent is posted again after retryDelay, doubling, and given up after
// maxPostTries. Tests shorten retryDelay.
var retryDelay = 10 * time.Second

const (
	maxRetryDelay = 5 * time.Minute
	maxPostTries  = 6
)

// ready subscribes to the addon's outbox, once it has started (again), if
// it takes subscriptions, then reads the outbox, for anything sent while
// the bot wasn't listening.
func (a *addon) ready(ctx context.Context, hs handshake) {
	a.reloads.Store(hs.reload)
	select {
	case a.up <- struct{}{}:
	default:
	}
	if !hs.subscribe {
		logx.Warnf("MCP server %s takes no resource subscriptions, so its outbox is off", a.server)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if _, err := a.conn.call(ctx, "resources/subscribe", map[string]string{"uri": ext.OutboxURI}); err != nil {
		logx.Warnf("MCP server %s: subscribing to its outbox failed: %s", a.server, errCode(err))
		return
	}
	a.poke()
}

// poke marks the outbox as having news, without waiting.
func (a *addon) poke() {
	select {
	case a.dirty <- struct{}{}:
	default:
	}
}

// readOutbox reads the outbox each time it has news, and again a while
// after a read fails, until ctx ends. It is the addon's one reader, so two
// reads never race, and news that comes during a read is read after it.
func (a *addon) readOutbox(ctx context.Context) {
	wait := retryDelay
	var again <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.dirty:
		case <-again:
		}
		if a.drain(ctx) {
			wait, again = retryDelay, nil
		} else {
			again = time.After(wait)
			wait = min(wait*2, maxRetryDelay)
		}
	}
}

// errNotFound is a resource the server doesn't have: -32002 in the
// 2025-06-18 spec and older SDKs, -32602 in the Go SDK.
func errNotFound(err error) bool {
	re, ok := errors.AsType[*rpcError](err)
	return ok && (re.Code == -32002 || re.Code == -32602)
}

// drain reads the outbox page by page from the cursor until it has no
// more, applying each op not applied before, and reports whether it read
// it all. What is dropped is counted in one warning.
//
// Delivery is at least once: the cursor, which lets the addon forget the
// ops before it, moves past a post only once the post is sent. Until then
// a read starts from before it, and skips it while it waits; one dropped
// before it was sent, such as while the bot stops or before the network is
// up, is posted again by a later read. A page with more after it waits for
// its posts, since reading the next lets the addon forget them.
func (a *addon) drain(ctx context.Context) bool {
	dropped := map[string]int{}
	defer func() {
		if len(dropped) == 0 {
			return
		}
		var parts []string
		n := 0
		for _, why := range slices.Sorted(maps.Keys(dropped)) {
			parts = append(parts, fmt.Sprintf("%d %s", dropped[why], why))
			n += dropped[why]
		}
		unit := "ops"
		if n == 1 {
			unit = "op"
		}
		logx.Warnf("addon %s: dropped %d %s: %s", a.server, n, unit, strings.Join(parts, ", "))
	}()
	a.mu.Lock()
	a.next = "" // only this read's end may become the cursor
	a.mu.Unlock()
	for range maxPages {
		a.mu.Lock()
		cursor := cmp.Or(a.cursor, "0")
		a.mu.Unlock()
		rctx, cancel := context.WithTimeout(ctx, callTimeout)
		res, err := a.conn.call(rctx, "resources/read", map[string]string{"uri": ext.OutboxURI + "/" + cursor})
		cancel()
		var r struct {
			Contents []struct {
				Text string `json:"text"`
			} `json:"contents"`
		}
		var p ext.Page
		switch {
		case errNotFound(err):
			logx.Warnf("MCP server %s has no outbox to read", a.server)
			return true
		case err != nil:
			logx.Warnf("MCP server %s: reading its outbox failed: %s", a.server, errCode(err))
			return false
		case json.Unmarshal(res, &r) != nil || len(r.Contents) != 1 || json.Unmarshal([]byte(r.Contents[0].Text), &p) != nil:
			logx.Warnf("MCP server %s: its outbox was malformed (%d bytes)", a.server, len(res))
			return false
		}
		a.mu.Lock()
		a.missed = false // what was missed is read again now
		a.mu.Unlock()
		for _, o := range p.Ops {
			if why := a.apply(o); why != "" {
				dropped[why]++
			}
		}
		res, r.Contents, p.Ops = nil, nil, nil // a video's page is large, and its posts may take a while
		a.mu.Lock()
		a.next = cmp.Or(p.Cursor, cursor)
		a.settle()
		a.mu.Unlock()
		a.changed()
		if !p.More {
			return true
		}
		if !a.wait(ctx) {
			return false
		}
	}
	return false
}

// wait waits until every post read from the outbox has been sent or
// dropped, and reports whether the cursor then moved past them.
func (a *addon) wait(ctx context.Context) bool {
	for {
		a.mu.Lock()
		n, moved := len(a.sending), a.next == ""
		a.mu.Unlock()
		if n == 0 {
			return moved
		}
		select {
		case <-ctx.Done():
			return false
		case <-a.settled:
		}
	}
}

// settle moves the cursor to where the last read ended, once every post it
// read has been sent and none was missed. a.mu is held.
func (a *addon) settle() {
	if len(a.sending) == 0 && !a.missed && a.next != "" {
		a.cursor, a.next = a.next, ""
	}
}

// failure is a post op dropped before it was sent: how often, and when it
// may be posted again.
type failure struct {
	tries int
	retry time.Time
}

// apply does what o asks, once, and returns why it was dropped, if it was.
// A post counts as applied only once it is sent; a buttons op for a post
// still being sent is held until it is.
func (a *addon) apply(o ext.Op) (why string) {
	if o.ID == "" {
		return "without an id"
	}
	now := a.now()
	a.mu.Lock()
	f, failed := a.failed[o.ID]
	again := a.done[o.ID] || a.sending[o.ID]
	switch {
	case again:
	case o.Op == "post" && failed && now.Before(f.retry):
		again, a.missed = true, true // not yet: a later read posts it
	case o.Op == "post" && a.waitsToPost(o.ReplyTo):
		again, a.missed = true, true // after the post it replies to
	case o.Op == "buttons" && o.Post != "" && (a.sending[o.Post] || a.waitsToPost(o.Post)),
		(o.Op == "edit" || o.Op == "delete") && a.waitsToPost(o.Post): // an edit or delete of a post still being sent waits in line behind it
		again = true // after its post is sent, once
		if !slices.ContainsFunc(a.held[o.Post], func(h ext.Op) bool { return h.ID == o.ID }) {
			a.held[o.Post] = append(a.held[o.Post], o)
		}
	case o.Op != "post":
		a.remember(o.ID)
	}
	a.mu.Unlock()
	if again {
		return ""
	}
	switch o.Op {
	case "post":
		reports := o.Report != "" && a.only[o.Report]
		if o.Report != "" && !reports {
			why = "posts with a report that isn't one of its tools for the bot alone"
		} else {
			why = a.post(o, failed)
		}
		if why != "" {
			a.mu.Lock()
			a.remember(o.ID)
			delete(a.failed, o.ID)
			delete(a.held, o.ID) // never sent: a later read applies them, to nothing
			l := a.leases[o.Chat]
			a.mu.Unlock()
			if reports {
				r := ext.Report{Op: o.ID, Reason: ext.ReportRefused}
				if chatPseudonym.MatchString(o.Chat) {
					r.Chat = o.Chat // else not one the bot gives, such as a typo: left out
				}
				a.report(r, l.Chat, o.Report, nil)
			}
		}
		return why
	case "react":
		if !a.cfg.React {
			return "reactions not allowed"
		}
		msg, why := a.reactTo(o, now)
		if why != "" {
			return why
		}
		if why := a.react(msg, o.Emoji); why != "" {
			return "reactions " + why
		}
	case "timer":
		return a.setTimer(o, now)
	case "typing":
		return a.startTyping(o, now)
	case "unwatch":
		a.unwatch(o.Chat, o.Watch)
	case "buttons":
		return a.rebutton(o)
	case "edit":
		return a.edit(o)
	case "delete":
		return a.delete(o)
	default:
		return "of an unknown kind"
	}
	return ""
}

// reactTo is the message a react op is for: one the bot passed the addon,
// by its ref, or the addon's own post, by its op's ID, as a replyTo names
// it; or why there is none the addon may react to.
func (a *addon) reactTo(o ext.Op, now time.Time) (feature.Message, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var msg feature.Message
	switch {
	case (o.Ref == "") == (o.Post == ""):
		return msg, "malformed reactions"
	case o.Ref != "":
		r, ok := a.refs[o.Ref]
		if !ok || !now.Before(r.expires) {
			return msg, "reactions to an unknown message"
		}
		msg = r.msg
	default:
		p, ok := a.posted[o.Post]
		l, leased := a.leases[o.Chat]
		switch {
		case !ok || p.Chat != o.Chat || !now.Before(p.Expires):
			return msg, "reactions to an unknown post"
		case !leased:
			return msg, "for a chat without a lease"
		}
		msg = feature.Message{Chat: l.Chat, Timestamp: p.Sent, Bot: true}
	}
	if l, leased := a.leases[a.chatID(msg.Chat)]; !leased || !now.Before(l.Expires) || !a.allows(msg.Chat) {
		return msg, "for a chat without a lease"
	}
	return msg, ""
}

// setTimer does a timer op: a DM's disappearing messages are turned on. It
// needs what a post needs, but isn't counted against the rate.
func (a *addon) setTimer(o ext.Op, now time.Time) (why string) {
	a.mu.Lock()
	l, ok := a.leases[o.Chat]
	a.mu.Unlock()
	switch {
	case !a.cfg.Post:
		return "timers not allowed: they need post"
	case !ok || !now.Before(l.Expires) || !a.allows(l.Chat):
		return "for a chat without a lease"
	case o.Timer < 3600 || o.Timer > 4*7*24*3600: // 4 weeks: the most Signal's own menu has
		return "timers shorter than an hour or longer than 4 weeks"
	}
	a.host.Go(func(ctx context.Context) {
		if !a.host.SetTimer(ctx, l.Chat, time.Duration(o.Timer)*time.Second) {
			a.logFor(l.Chat).Warnf("addon %s: a disappearing-messages timer wasn't set", a.server)
		}
	})
	return ""
}

// maxTyping is the longest a typing op shows the bot typing.
var maxTyping = 10 * time.Second

// startTyping does a typing op: the bot shows typing in its chat once the
// addon's posts waiting there have gone, until the addon's next post
// there, or maxTyping. It needs what a post needs, but isn't counted
// against the rate.
func (a *addon) startTyping(o ext.Op, now time.Time) (why string) {
	a.mu.Lock()
	l, ok := a.leases[o.Chat]
	a.mu.Unlock()
	switch {
	case !a.cfg.Post:
		return "typing not allowed: it needs post"
	case !ok || !now.Before(l.Expires) || !a.allows(l.Chat):
		return "for a chat without a lease"
	}
	a.send(o.Chat, &outgoing{Post: feature.Post{Chat: l.Chat}, typing: true})
	return ""
}

// typingOn is typing a typing op started: stop ends it.
type typingOn struct{ stop func() }

// stopTyping stops the typing a typing op started in the chat whose
// pseudonym is id, if it is on.
func (a *addon) stopTyping(id string) {
	a.mu.Lock()
	stop := a.typing[id]
	delete(a.typing, id)
	a.mu.Unlock()
	if stop != nil {
		stop.stop()
	}
}

// waitsToPost reports whether the post op called id was dropped and waits
// to be posted again. a.mu is held.
func (a *addon) waitsToPost(id string) bool {
	_, failed := a.failed[id]
	return id != "" && failed && !a.sending[id]
}

// post posts o in its chat, if the addon may: one it holds a lease on, or
// a DM a pass is offered in (offered). One posted again, after it was
// dropped, isn't counted against the rate again.
func (a *addon) post(o ext.Op, again bool) (why string) {
	now := a.now()
	a.mu.Lock()
	l, ok := a.leases[o.Chat]
	of := a.offered(o.Chat, now) // a DM pass offered there: its post may go, and give it
	if of != nil {
		// Counted at once, under the lock it was found under, so the
		// offer isn't forgotten (callEnded's grace) while this is built.
		of.posts++
	}
	a.mu.Unlock()
	if of != nil {
		defer func() {
			if why != "" {
				a.postDone(of) // refused: not sent under it after all
			}
		}()
	}
	leased := ok && now.Before(l.Expires)
	if of != nil {
		l.Chat, leased = of.dm, true // for this post alone: nothing is leased or kept
	}
	switch {
	case !a.cfg.Post:
		return "posts not allowed"
	case !leased || !a.allows(l.Chat):
		return "for a chat without a lease"
	}
	out := &outgoing{Post: feature.Post{Chat: l.Chat, Label: a.title, Text: txt.Clamp(a.fill(l.Chat, strings.TrimSpace(o.Text)), maxAnswer), Pictures: a.pictures(a.logFor(l.Chat), l.Chat, o.Images)},
		ops: []string{o.ID}, replyTo: o.ReplyTo, report: o.Report, offer: of}
	out.texts = []string{out.Text}
	if len(out.Pictures) > 0 {
		var caps feature.Caps
		if a.host != nil && len(out.Pictures) == 1 {
			caps = a.host.Net(l.Chat).Caps
		}
		for i := range out.Pictures {
			if p := &out.Pictures[i]; !caps.Stickers && !(caps.StickerPacks && p.Pack != nil) {
				p.Sticker, p.Pack = nil, nil // a picture like any other here
			}
		}
	}
	if o.Audio != nil {
		clip, err := base64.StdEncoding.DecodeString(o.Audio.Data)
		mime := o.Audio.MimeType
		if err != nil || mime != "audio/mpeg" && mime != "audio/ogg" || ogg.Is(clip) != (mime == "audio/ogg") || len(clip) == 0 || len(clip) > maxPictureBytes {
			return "audio that isn't an MP3 or Ogg clip of at most 2 MB"
		}
		out.Audio = clip
	}
	if o.Video != nil {
		v, why := a.video(l.Chat, o.Video)
		if why != "" {
			a.logFor(l.Chat).Warnf("addon %s: a post goes without its video: %s", a.server, why)
		}
		out.Video = v
	}
	if len(o.Buttons) > 0 || o.OnPress != "" {
		out.Markup, out.tool = a.markup(a.logFor(l.Chat), l.Chat, o.Buttons, o.OnPress)
	}
	out.Markup.Silent = o.Silent
	if why := a.keyboardOf(l.Chat, o, out); why != "" {
		return why
	}
	switch {
	case out.Text == "" && len(out.Pictures) == 0 && len(out.Audio) == 0 && out.Video == nil:
		return "empty posts"
	case !again && !a.posts.allow(l.Chat.Key(), now):
		return "posts over the rate limit"
	}
	a.send(o.Chat, out)
	return ""
}

// video is v for a post in chat, or why it can't have it: it isn't an MP4
// in base64, or is larger than the chat's network takes, which may be less
// than the bot told the addon when it is on several.
func (a *addon) video(chat feature.Chat, v *ext.Video) (*feature.Video, string) {
	limit := feature.MaxVideo
	if a.host != nil {
		limit = min(limit, a.host.Net(chat).Caps.Video)
	}
	if v.MimeType != "video/mp4" || v.Data == "" {
		return nil, "it isn't an MP4"
	}
	if n := base64.StdEncoding.DecodedLen(len(v.Data)) - 2; n > limit { // its padding is at most 2
		return nil, fmt.Sprintf("it is %d bytes, and the chat's network takes %d", n, limit)
	}
	data, err := base64.StdEncoding.DecodeString(v.Data)
	switch {
	case err != nil:
		return nil, "it isn't base64"
	case len(data) > limit:
		return nil, fmt.Sprintf("it is %d bytes, and the chat's network takes %d", len(data), limit)
	}
	return &feature.Video{Data: data, Name: v.Name}, ""
}

// keyboardOf puts o's reply keyboard, or its taking away, on out, in a
// DM whose network shows one and on a post without buttons; elsewhere it
// is left off. It is why o's keyboard can't be one, or "".
const maxAddonReplyKey = 128

func (a *addon) keyboardOf(chat feature.Chat, o ext.Op, out *outgoing) string {
	switch {
	case len(o.Keyboard) > maxRows:
		return fmt.Sprintf("a keyboard of more than %d keys", maxRows)
	case slices.ContainsFunc(o.Keyboard, func(k string) bool {
		return k == "" || strings.TrimSpace(k) != k || utf8.RuneCountInString(k) > maxAddonReplyKey
	}):
		return fmt.Sprintf("a keyboard key that isn't a label (up to %d characters)", maxAddonReplyKey)
	case len(o.Keyboard) == 0 && !o.NoKeyboard:
		return ""
	}
	out.keyboard = true // a message of its own, as it sets the chat's keyboard
	if chat.GroupID != "" || len(out.Markup.Buttons) > 0 || a.host == nil || !a.host.Net(chat).Caps.Keyboard {
		return ""
	}
	for _, k := range o.Keyboard {
		out.Markup.Keyboard = append(out.Markup.Keyboard, []feature.Key{{Label: k}})
	}
	out.Markup.NoKeyboard = len(o.Keyboard) == 0
	return ""
}

// outgoing is a post of the addon's, the ops it carries, the ID of the
// post op it replies to, if any, the tool its buttons' presses call, if
// it has buttons, its report tool, if it has one, and the DM pass it may
// give, if one is offered in its chat.
type outgoing struct {
	feature.Post
	ops      []string
	replyTo  string
	tool     string
	report   string
	typing   bool     // not a post: typing shown until the next
	keyboard bool     // sets or takes away the chat's reply keyboard
	offer    *offer   // the DM pass offered in its DM, which its sending, or its report, may give
	texts    []string // each op's text, in turn, as merged into Text
	// edit is not a post but an edit op's: the ID of the post op whose
	// text it replaces with Text; editOp is the edit op itself.
	edit   string
	editOp ext.Op
	// del is not a post but a delete op's: the ID of the post op it deletes.
	del string
}

// fits reports whether p can join o in one post: their pictures, and
// their texts whole, so a merge never cuts a post that fit on its own.
// A reply joins no other post, and none joins it, so it stays a message
// of its own and a later post a new one; so does a post with buttons, one
// with a report, which is one op's alone, one under a DM pass offered, and
// a sticker, which has no caption to hold another's text.
func (o *outgoing) fits(p *outgoing) bool {
	if o.replyTo != "" || p.replyTo != "" || len(o.Audio) > 0 || len(p.Audio) > 0 || o.Video != nil || p.Video != nil || o.tool != "" || p.tool != "" || o.typing || p.typing || o.edit != "" || p.edit != "" || o.del != "" || p.del != "" ||
		o.report != "" || p.report != "" || o.offer != nil || p.offer != nil || o.keyboard || p.keyboard {
		return false // a reply, a clip or video, buttons, a report or a DM pass offered make a message of its own
	}
	if o.sticker() || p.sticker() {
		return false
	}
	if o.Markup.Silent != p.Markup.Silent {
		return false // a post that notifies is never folded into a silent one, or the reverse
	}
	size := 0
	for _, pic := range append(slices.Clone(o.Pictures), p.Pictures...) {
		size += len(pic.Data)
	}
	return len(o.Pictures)+len(p.Pictures) <= maxAddonPictures && size <= maxPictureBytes &&
		utf8.RuneCountInString(merged(o.Text, p.Text)) <= maxAnswer
}

// sticker reports whether o goes as a sticker, its text after it.
func (o *outgoing) sticker() bool { return len(o.Pictures) == 1 && o.Pictures[0].Sticker != nil }

// merged is two posts' texts as one.
func merged(a, b string) string { return strings.TrimSpace(a + "\n\n" + b) }

// send posts out in the chat whose pseudonym is id, unless a post of the
// addon's still waits in that chat's mailbox: then out is held, merged with
// the last one held if they fit in one post, and posted once
// those before it have gone. So an addon never takes more than one place in
// a chat's mailbox.
func (a *addon) send(id string, out *outgoing) {
	a.mu.Lock()
	for _, op := range out.ops {
		a.sending[op] = true
	}
	if held, waiting := a.waiting[id]; waiting {
		if n := len(held); n > 0 && held[n-1].fits(out) {
			last := held[n-1]
			last.Text = merged(last.Text, out.Text)
			last.Pictures = append(last.Pictures, out.Pictures...)
			last.ops = append(last.ops, out.ops...)
			last.texts = append(last.texts, out.texts...)
		} else {
			a.waiting[id] = append(held, out)
		}
		a.mu.Unlock()
		return
	}
	a.waiting[id] = nil
	a.mu.Unlock()
	a.mail(id, out)
}

// mail puts out in its chat's mailbox, as a reply to the post it replies
// to if that was sent in the same chat and is still remembered; otherwise
// as an ordinary post. Posts in a chat are mailed in turn, so a post sent
// before this one is remembered by now. A reply to a post that was dropped
// and waits to be posted again waits too, and is posted after it.
func (a *addon) mail(id string, out *outgoing) {
	a.stopTyping(id) // a post ends it; so does a new typing op
	if out.typing {
		on := &typingOn{a.host.Typing(out.Chat)}
		a.mu.Lock()
		a.typing[id] = on
		a.mu.Unlock()
		time.AfterFunc(maxTyping, func() {
			on.stop()
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.typing[id] == on {
				delete(a.typing, id)
			}
		})
		a.mailNext(id)
		return
	}
	if out.edit != "" {
		a.mailEdit(id, out)
		return
	}
	if out.del != "" {
		a.mailDelete(id, out)
		return
	}
	p := out.Post
	if out.replyTo != "" {
		a.mu.Lock()
		pending, retry := a.waitsToPost(out.replyTo), a.failed[out.replyTo].retry
		if t, ok := a.posted[out.replyTo]; ok && t.Chat == id && a.now().Before(t.Expires) {
			p.ReplyTo = t.Sent
		} else if sent, ok := a.pressPosted(id, out.replyTo); ok {
			p.ReplyTo = sent
		}
		a.mu.Unlock()
		if pending {
			a.postpone(out.ops, retry)
			if out.offer != nil {
				a.postDone(out.offer) // read again later, under the offer if still open
			}
			a.mailNext(id)
			return
		}
	}
	p.OnSent = func(sent []int64, dropped bool) {
		if !dropped {
			a.replied(p.Chat, sent)
			if len(p.Pictures) > 0 {
				a.guardPosted(p.Chat, sent)
			}
			a.rememberPosted(id, out.ops, sent)
			a.keepEditable(id, out, sent)
			if out.tool != "" && len(sent) > 0 {
				// its buttons are under its last message; after a
				// sticker or an album, that is all of its text, in a
				// message of its own
				after := out.sticker() && p.Text != "" && len(sent) == 2 || a.textAfter(p.Chat, p.Text, p.Pictures, sent)
				a.keepPress(pressPost{Chat: p.Chat, Sent: sent[len(sent)-1], Tool: out.tool, Post: out.ops[0],
					Text: p.Text, Single: len(sent) == 1 || after, Pics: (len(p.Pictures) > 0 || p.Video != nil) && !after})
			}
		}
		// A post with a report is tried once, unless it was dropped as the
		// bot stops: that one is posted after the restart, and reported then.
		report := out.report != "" && (!dropped || !a.host.Stopping())
		// A DM pass offered is given by the post sent, before the ops held
		// for it (buttons) are applied, so they go under the pass; or else,
		// maybe, by its report's answer.
		if out.offer != nil && !dropped {
			a.taken(id, out.offer)
		}
		a.sent(a.logFor(p.Chat), out.ops, !dropped, report)
		var of *offer
		switch {
		case out.offer == nil:
		case !dropped:
			a.postDone(out.offer)
		case report:
			of = out.offer
		default:
			a.postDone(out.offer)
		}
		if report {
			r := ext.Report{Op: out.ops[0], Chat: id, Sent: !dropped}
			if dropped {
				r.Reason = ext.ReportFailed
			}
			a.report(r, p.Chat, out.report, of)
		}
		a.mailNext(id)
	}
	p = a.passOn(p)
	if out.offer != nil {
		p.Pass = true // to a DM a pass is offered in (PassHooks.Sends)
	}
	a.host.Post(p)
}

// mailNext mails the next post held for the chat whose pseudonym is id, if
// one is.
func (a *addon) mailNext(id string) {
	a.mu.Lock()
	held := a.waiting[id]
	if len(held) == 0 {
		delete(a.waiting, id)
	} else {
		a.waiting[id] = held[1:]
	}
	a.mu.Unlock()
	if len(held) > 0 {
		a.mail(id, held[0])
	}
}

// posted is a post op the addon sent: the pseudonym of its chat, the first
// of the timestamps it went out in, which a reply names, and until when a
// later post may reply to it.
type posted struct {
	Chat    string    `json:"chat"`
	Sent    int64     `json:"sent"`
	Expires time.Time `json:"expires"`
	// Alone is that it went in one message with no other post, so a delete
	// op may delete that.
	Alone bool `json:"alone,omitempty"`
}

// How long a post op is remembered for a later post's replyTo, and how
// many are.
const (
	postedLife = 24 * time.Hour
	maxPosted  = 256
)

// rememberPosted records that the post carrying ops went out in the chat whose
// pseudonym is chat, first as sent[0], so a later post may reply to it.
func (a *addon) rememberPosted(chat string, ops []string, sent []int64) {
	if len(sent) == 0 {
		return
	}
	until := a.now().Add(postedLife)
	a.mu.Lock()
	for _, id := range ops {
		a.posted[id] = posted{Chat: chat, Sent: sent[0], Expires: until, Alone: len(ops) == 1 && len(sent) == 1}
	}
	a.trimPosted()
	a.mu.Unlock()
}

// pressPosted is when the post op postID, with buttons, went out in the
// chat whose pseudonym is chat, from the presses kept for it: a post with
// buttons stays a reply's target as long as its buttons work, past
// postedLife and the last maxPosted. a.mu is held.
func (a *addon) pressPosted(chat, postID string) (int64, bool) {
	now := a.now()
	for _, x := range a.presses {
		if x.Post == postID && x.ChatID == chat && now.Before(x.Expires) {
			return x.Sent, true
		}
	}
	return 0, false
}

// trimPosted forgets the posts that expire soonest past maxPosted. a.mu is
// held.
func (a *addon) trimPosted() {
	if len(a.posted) <= maxPosted {
		return
	}
	ids := slices.SortedFunc(maps.Keys(a.posted), func(x, y string) int {
		return cmp.Or(a.posted[x].Expires.Compare(a.posted[y].Expires), strings.Compare(x, y))
	})
	for _, id := range ids[:len(ids)-maxPosted] {
		delete(a.posted, id)
	}
}

// sent records that the post carrying ops was sent, or dropped before it
// was: a dropped one is read and posted again later, until it has been
// tried maxPostTries times, or at once if once. The buttons ops held for
// it are applied once it is sent, and dropped with it once it is given
// up.
func (a *addon) sent(log logx.L, ops []string, ok, once bool) {
	now := a.now()
	given, retries := 0, map[time.Duration]bool{}
	var held, gone []ext.Op
	a.mu.Lock()
	for _, id := range ops {
		delete(a.sending, id)
		f := a.failed[id]
		switch {
		case ok:
			a.remember(id)
			delete(a.failed, id)
			held = append(held, a.held[id]...)
			delete(a.held, id)
		case once || f.tries+1 >= maxPostTries:
			a.remember(id)
			delete(a.failed, id)
			if !once {
				given++
			}
			gone = append(gone, a.held[id]...)
			delete(a.held, id)
		default:
			retry := min(retryDelay<<f.tries, maxRetryDelay)
			a.failed[id] = failure{f.tries + 1, now.Add(retry)}
			a.missed, retries[retry] = true, true
		}
	}
	for _, o := range slices.Concat(held, gone) {
		a.remember(o.ID)
	}
	a.settle()
	settled := len(a.sending) == 0
	a.mu.Unlock()
	// Buttons ops held for a post sent are applied now that its buttons
	// are remembered.
	for _, o := range held {
		apply := a.rebutton
		switch o.Op {
		case "edit":
			apply = a.edit
		case "delete":
			apply = a.delete
		}
		if why := apply(o); why != "" {
			log.Warnf("addon %s: dropped 1 op: %s", a.server, why)
		}
	}
	for _, o := range gone {
		if o.Op == "edit" && o.Report != "" && a.only[o.Report] {
			a.report(ext.Report{Op: o.ID, Chat: o.Chat, Reason: ext.ReportRefused}, feature.Chat{}, o.Report, nil)
		}
	}
	a.changed()
	if given > 0 {
		log.Warnf("addon %s: %d posts dropped: not sent after %d tries", a.server, given, maxPostTries)
	}
	if len(gone) > 0 {
		log.Warnf("addon %s: dropped %d buttons, edit or delete ops: their post was dropped", a.server, len(gone))
	}
	for retry := range retries {
		time.AfterFunc(retry, a.poke)
	}
	if settled {
		a.signalSettled()
	}
}

// report queues the call of a post op's report tool with r, for the watch
// worker: once, within the rate of chat, the post's chat (zero if the
// addon has no lease on it). A sent post's report's result may start a
// watch in chat; a failed post's under of, a DM pass offered in its DM,
// may give the pass.
func (a *addon) report(r ext.Report, chat feature.Chat, tool string, of *offer) {
	log := a.logFor(chat)
	select {
	case a.matches <- match{msg: feature.Message{Chat: chat}, tool: tool, at: a.now(), report: &r, offer: of, log: log}:
	default:
		log.Warnf("addon %s: watch queue full, a post's report dropped", a.server)
		if of != nil {
			a.postDone(of)
		}
	}
}

// postpone puts the post carrying ops back, to be read and posted again
// from until, without counting a try: the post it replies to wasn't sent
// yet, and is posted again then.
func (a *addon) postpone(ops []string, until time.Time) {
	a.mu.Lock()
	for _, id := range ops {
		delete(a.sending, id)
		a.failed[id] = failure{a.failed[id].tries, until}
	}
	a.missed = true
	settled := len(a.sending) == 0
	a.mu.Unlock()
	a.changed()
	if settled {
		a.signalSettled()
	}
}

// signalSettled tells a read waiting for its posts that none is being
// sent.
func (a *addon) signalSettled() {
	select {
	case a.settled <- struct{}{}:
	default:
	}
}

// unwatch ends the watch called id in the chat whose pseudonym is chat;
// if it hasn't begun, it is ended before it does, for tombLife.
func (a *addon) unwatch(chat, id string) {
	a.mu.Lock()
	found := false
	for key, ws := range a.watches {
		a.watches[key] = slices.DeleteFunc(ws, func(w *watch) bool {
			gone := w.Chat == chat && w.ID == id
			if gone {
				a.endedLocked(w, a.now())
			}
			found = found || gone
			return gone
		})
	}
	if !found {
		a.tombs[chat+"\x00"+id] = a.now().Add(tombLife)
	}
	a.mu.Unlock()
	a.changed()
}
