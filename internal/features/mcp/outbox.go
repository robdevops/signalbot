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

// How far the outbox is read ahead of posts still waiting to be sent, so
// one chat's outage doesn't stop the others: the next page is read while
// those waiting are under maxAheadBytes, which has room for a stuck video.
// At that, a chat whose network has been down for maxFull makes room (shed):
// well within the hour an addon holds ops, or the other chats' would be lost.
// At maxAheadOps ops read past the cursor, whose IDs are all remembered, it
// moves on past the oldest page, sent or not. A page can take it over either.
const (
	maxAheadBytes = 24 << 20
	maxAheadOps   = 5000
	maxFull       = 15 * time.Minute
)

// opSize is about what an op takes in memory besides its text and media.
const opSize = 1 << 10

// aPage is about how many bytes of media fill one page of the outbox, in
// base64: with that many waiting, news waits for them as a page with more
// after it does.
const aPage = 2 << 20

// Reading the outbox again: after a failed read, from retryDelay, doubling
// to maxRetryDelay while reads keep failing. Tests shorten retryDelay.
var retryDelay = 10 * time.Second

const maxRetryDelay = 5 * time.Minute

// Sending a post again that was dropped before it was sent, while the
// chat's later ones wait behind it: after postRetry, doubling. One the
// network refused is given up after maxPostTries, about a minute; while
// the network can't be reached, posts are tried for maxDown, at least
// every maxDownRetry.
const (
	postRetry    = 2 * time.Second
	maxPostTries = 6
	maxDownRetry = time.Minute
	maxDown      = 24 * time.Hour
)

// ready subscribes to the addon's outbox, once it has started (again), if
// it takes subscriptions, then reads the outbox, for anything sent while
// the bot wasn't listening.
func (a *addon) ready(ctx context.Context, hs handshake) {
	a.reloads.Store(hs.reload)
	a.exited()
	a.mu.Lock()
	a.ahead = hs.ahead
	a.mu.Unlock()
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

// exited notes that the addon's process ended, before another starts, as
// that may be read before it is ready. The next may hold every op again,
// from before the cursor too: it is read from there, with every ID kept
// until all have been read.
func (a *addon) exited() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pages, a.past, a.unseen = nil, nil, maps.Clone(a.done)
	maps.Copy(a.unseen, a.sending)
	a.runs++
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
// ops before it, moves past a post only once the post is sent. One dropped
// before it was sent, such as while the bot stops or before the network is
// up, is posted again, and the chat's later ones wait behind it, so they
// arrive in order (again). Meanwhile the pages after it are read
// ahead, each read naming the cursor and where its page starts, while there
// is room (room); after a restart all of them are read again, and what was
// applied is skipped. An older addon takes the cursor alone: each read starts there,
// and a page with more after it waits for its posts.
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
	for i := range maxPages {
		a.mu.Lock()
		ahead := a.ahead
		a.mu.Unlock()
		if (ahead || i > 0) && !a.wait(ctx, i > 0) {
			return false
		}
		a.mu.Lock()
		for a.ahead && a.aheadOps() >= maxAheadOps {
			// The addon forgets a post still waiting there, so only a restart
			// of the bot loses it, and by then the addon has mostly dropped it.
			a.pass()
		}
		cursor := cmp.Or(a.cursor, "0")
		from, uri := cursor, ext.OutboxURI+"/"+cursor
		if n := len(a.pages); a.ahead && n > 0 {
			from = a.pages[n-1].end
			uri += ext.OutboxFrom + from
		}
		a.behind = from != cursor
		past := len(a.past) // the ops this read lets the addon forget
		runs := a.runs
		a.mu.Unlock()
		params := map[string]any{"uri": uri}
		if waits := a.waitingAt(); ahead && len(waits) > 0 {
			params["_meta"] = map[string]any{ext.KeyWaiting: waits}
		}
		rctx, cancel := context.WithTimeout(ctx, callTimeout)
		res, err := a.conn.call(rctx, "resources/read", params)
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
		restarted := a.runs != runs
		if !restarted {
			a.past = a.past[past:]
			a.trimApplied()
		}
		a.mu.Unlock()
		if restarted { // the page is the last run's: read again, from the cursor
			return false
		}
		var ids []string
		video := false
		for _, o := range p.Ops {
			video = video || o.Video != nil
			if why := a.apply(o); why != "" {
				dropped[why]++
			}
			ids = append(ids, o.ID)
		}
		res, r.Contents, p.Ops = nil, nil, nil                  // a video's page is large, and its posts may take a while
		stuck := p.More && (p.Cursor == "" || p.Cursor == from) // the next read would give this page again
		a.mu.Lock()
		if a.runs == runs && !stuck {
			if !a.ahead {
				a.pages = nil // read again from the cursor, so this page has them all
			}
			a.pageRead(cmp.Or(p.Cursor, from), ids)
			if !p.More {
				a.unseen = nil
				clear(a.charged) // any left are no longer in the outbox
			}
			if video && len(a.sending) > 0 {
				a.tellWaits() // the next read lets the addon drop the video (ext.Server.DropVideo)
			}
		}
		a.mu.Unlock()
		a.changed()
		if stuck {
			logx.Warnf("MCP server %s: its outbox was malformed: more to read, but no later cursor", a.server)
			return false
		}
		if !p.More {
			return true
		}
	}
	return false
}

// wait waits until there is room to read another page, made if need be
// (shed), and reports whether there is: false if ctx ended. more is that the
// page follows another, not news.
func (a *addon) wait(ctx context.Context, more bool) bool {
	for {
		ok, in := a.room(more)
		if ok {
			return true
		}
		if a.shed() {
			continue
		}
		var due <-chan time.Time
		if in > 0 {
			due = time.After(in)
		}
		select {
		case <-ctx.Done():
			return false
		case <-a.settled:
		case <-due:
		}
	}
}

// room reports whether another page may be read now, or if only the rate
// is in the way, how long till it may. Posts are counted against the rate
// as they are read, and dropped over it, so a backlog of pages is read no
// faster than if each waited for the last one's posts: it is read ahead
// only of chats where sending fails, or did and posts still wait from then,
// each with its whole burst back.
func (a *addon) room(more bool) (ok bool, in time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case len(a.sending) == 0:
		return true, 0
	case !a.ahead || a.held >= maxAheadBytes:
		return false, 0
	case !more && a.held < aPage:
		return true, 0
	}
	for id := range a.waiting {
		if _, failing := a.trouble[id]; !failing {
			return false, 0
		}
		if l, ok := a.leases[id]; ok {
			in = max(in, a.posts.full(l.Chat.Key(), a.now()))
		}
	}
	return in == 0, in
}

// waitingAt is what the addon is told waits here (ext.KeyWaiting), by chat.
// A chat's network is down if its own posts say so, or those of another chat
// there and nothing went out in this one since that began.
func (a *addon) waitingAt() map[string]ext.Waiting {
	waits, chats, down := map[string]ext.Waiting{}, map[string]feature.Chat{}, map[string]time.Time{}
	a.mu.Lock()
	for id, n := range a.heldIn {
		t := a.trouble[id]
		if t.down > 0 {
			down[id] = t.since
		}
		if t.down > 0 || n >= ext.LargeWait {
			waits[id] = ext.Waiting{Bytes: n, Down: t.down > 0}
		}
	}
	if len(down) > 0 {
		for id, l := range a.leases {
			chats[id] = l.Chat
		}
	}
	a.mu.Unlock()
	nets, since := map[string]string{}, map[string]time.Time{} // each chat's network, and when the last outage there began
	for id, chat := range chats {
		nets[id] = a.host.Net(chat).Name
		if t := down[id]; t.After(since[nets[id]]) {
			since[nets[id]] = t
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, net := range nets {
		if t := since[net]; !t.IsZero() && !a.reached[id].After(t) {
			waits[id] = ext.Waiting{Bytes: a.heldIn[id], Down: true}
		}
	}
	a.told = waits
	maps.DeleteFunc(a.reached, func(id string, _ time.Time) bool { _, ok := a.leases[id]; return !ok })
	return waits
}

// tellWaits has the addon told again what waits (waitingAt), by a read. a.mu is
// held.
func (a *addon) tellWaits() {
	if a.ahead {
		a.poke()
	}
}

// notDown has the addon told, if it was last told that the network of the
// chat whose pseudonym is id is down, that it may not be. a.mu is held.
func (a *addon) notDown(id string) {
	if a.told[id].Down {
		a.tellWaits()
	}
}

// reach notes that an op went out in the chat whose pseudonym is id. a.mu is
// held.
func (a *addon) reach(id string) {
	if a.reached == nil {
		a.reached = map[string]time.Time{}
	}
	a.reached[id] = a.now()
	a.notDown(id)
}

// shed gives up a post, if those waiting fill maxAheadBytes, of the chat
// that holds the most of the ones whose network has been down for maxFull, so
// that chat's outage doesn't stop the others, and reports whether it did.
func (a *addon) shed() bool {
	now := a.now()
	a.mu.Lock()
	if !a.ahead || a.held < maxAheadBytes || a.host.Stopping() {
		a.mu.Unlock()
		return false
	}
	var id string
	most := 0
	for c, n := range a.heldIn {
		if t := a.trouble[c]; n > most && t.down > 0 && now.Sub(t.since) >= maxFull {
			id, most = c, n
		}
	}
	held, t := a.waiting[id], a.trouble[id]
	switch {
	case most == 0:
		a.mu.Unlock()
		return false
	case len(held) > 0: // the oldest but the one being tried
		a.waiting[id] = held[1:]
		a.mu.Unlock()
		a.giveUp(id, held[0])
		return true
	}
	stopped := t.again != nil && t.again.Stop() // else it is being tried: that settles it
	if stopped {
		a.outages[id] = outage{t.since, now}
	}
	a.mu.Unlock()
	if stopped {
		a.giveUp(id, t.out)
		a.mailNext(id)
	}
	return stopped
}

// page is one read of the outbox past the cursor: where it ended, and the
// IDs of its ops.
type page struct {
	end string
	ids []string
}

// pageRead records a page read, of the ops ids, up to end. a.mu is held.
func (a *addon) pageRead(end string, ids []string) {
	if n := len(a.pages); n > 0 && !a.waits(ids) {
		last := &a.pages[n-1] // nothing to wait for but the page before
		last.end, last.ids = end, append(last.ids, ids...)
	} else {
		a.pages = append(a.pages, page{end, ids})
	}
	a.settle()
}

// settle moves the cursor past each page, from the oldest, whose every op
// has been made or given up. a.mu is held.
func (a *addon) settle() {
	for len(a.pages) > 0 && !a.waits(a.pages[0].ids) {
		a.pass()
	}
}

// pass moves the cursor past the oldest page. a.mu is held.
func (a *addon) pass() {
	a.cursor, a.past = a.pages[0].end, append(a.past, a.pages[0].ids...)
	a.pages = a.pages[1:]
}

// aheadOps is how many ops were read past the cursor. a.mu is held.
func (a *addon) aheadOps() (n int) {
	for _, p := range a.pages {
		n += len(p.ids)
	}
	return n
}

// waits reports whether any of the ops ids is still to be made. a.mu is held.
func (a *addon) waits(ids []string) bool {
	return slices.ContainsFunc(ids, func(id string) bool { return a.sending[id] })
}

// trouble is how sending has gone in a chat since a post last went out
// there: how often in a row the network refused one, or couldn't be reached,
// and since when it couldn't. A chat keeps one, if with nothing counted,
// until none waits there.
type trouble struct {
	refused, down int
	since         time.Time
	out           *outgoing   // what is tried again
	again         *time.Timer // and when
}

// outage is that of a chat whose last waiting post was given up to make
// room (shed): since when, and when that was. Its next post, if it fails too
// within maxFull, is part of it, or each would stop the other chats anew.
type outage struct{ since, shed time.Time }

// apply does what o asks, once, and returns why it was dropped, if it was.
// A post, an edit, a delete or a buttons op counts as applied only once it
// is made, in line behind its chat's posts, as is a reaction to a post
// still being sent.
func (a *addon) apply(o ext.Op) (why string) {
	if o.ID == "" {
		return "without an id"
	}
	now := a.now()
	a.mu.Lock()
	again := a.done[o.ID] || a.sending[o.ID]
	charged := a.charged[o.ID]
	delete(a.charged, o.ID)
	early := o.Op == "react" && o.Post != "" && a.sending[o.Post] // before its post is sent
	switch {
	case again || early:
	case o.Op == "post", o.Op == "edit", o.Op == "delete", o.Op == "buttons": // once made
	default:
		a.remember(o.ID)
	}
	l := a.leases[o.Chat]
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
			why = a.post(o, charged)
		}
		if why != "" {
			a.mu.Lock()
			a.remember(o.ID)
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
		if early {
			return a.send(o.Chat, &outgoing{Post: feature.Post{Chat: l.Chat}, ops: []string{o.ID}, react: true,
				editOp: ext.Op{Chat: o.Chat, Ref: o.Ref, Post: o.Post, Emoji: o.Emoji}})
		}
		return a.doReact(o)
	case "timer":
		return a.setTimer(o, now)
	case "typing":
		return a.startTyping(o, now)
	case "unwatch":
		a.unwatch(o.Chat, o.Watch)
	case "buttons":
		o.Audio, o.Keyboard = nil, nil // not used, so not kept while it waits
		return a.send(o.Chat, &outgoing{Post: feature.Post{Chat: l.Chat}, ops: []string{o.ID}, buttons: true, editOp: o})
	case "edit", "delete":
		if o.Op == "edit" {
			why = a.edit(o)
		} else {
			why = a.delete(o)
		}
		if why != "" {
			a.mu.Lock()
			a.remember(o.ID)
			a.mu.Unlock()
		}
		return why
	default:
		return "of an unknown kind"
	}
	return ""
}

// doReact does a react op, and returns why it was dropped, if it was.
func (a *addon) doReact(o ext.Op) (why string) {
	if !a.cfg.React {
		return "reactions not allowed"
	}
	msg, why := a.reactTo(o, a.now())
	if why != "" {
		return why
	}
	if why := a.react(msg, o.Emoji); why != "" {
		return "reactions " + why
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

// post posts o in its chat, if the addon may: one it holds a lease on, or
// a DM a pass is offered in (offered). One charged was counted against the
// rate before the bot restarted, and isn't again.
func (a *addon) post(o ext.Op, charged bool) (why string) {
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
	case !charged && !a.posts.allow(l.Chat.Key(), now):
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
	tries    int      // how often it was dropped
	size     int      // its bytes in memory, counted in addon.held until it is made
	id       string   // the pseudonym of its chat, as counted in addon.heldIn
	// edit is not a post but an edit op's: the ID of the post op whose
	// text it replaces with Text.
	edit string
	// del is not a post but a delete op's: the ID of the post op it deletes.
	del string
	// buttons and react are not posts but editOp's, a buttons or a react
	// op, made in its turn in the chat.
	buttons, react bool
	editOp         ext.Op
}

// fits reports whether p can join o in one post: their pictures, and
// their texts whole, so a merge never cuts a post that fit on its own.
// A reply joins no other post, and none joins it, so it stays a message
// of its own and a later post a new one; so does a post with buttons, one
// with a report, which is one op's alone, one under a DM pass offered, and
// a sticker, which has no caption to hold another's text.
func (o *outgoing) fits(p *outgoing) bool {
	if o.replyTo != "" || p.replyTo != "" || len(o.Audio) > 0 || len(p.Audio) > 0 || o.Video != nil || p.Video != nil || o.tool != "" || p.tool != "" || o.typing || p.typing || o.edit != "" || p.edit != "" || o.del != "" || p.del != "" ||
		o.buttons || p.buttons || o.react || p.react ||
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

// bytes is about how much memory o takes, with its text and media, and its
// op's, if it is made from that.
func (o *outgoing) bytes() int {
	n := opSize + len(o.Text) + len(o.Audio) + len(o.editOp.Text)
	for _, p := range o.Pictures {
		n += len(p.Data) + len(p.Sticker)
	}
	if o.Video != nil {
		n += len(o.Video.Data)
	}
	for _, im := range o.editOp.Images {
		n += len(im.Data)
	}
	if v := o.editOp.Video; v != nil {
		n += len(v.Data)
	}
	for _, row := range o.editOp.Buttons {
		for _, b := range row {
			n += len(b.Label) + len(b.Data)
		}
	}
	return n
}

// sticker reports whether o goes as a sticker, its text after it.
func (o *outgoing) sticker() bool { return len(o.Pictures) == 1 && o.Pictures[0].Sticker != nil }

// merged is two posts' texts as one.
func merged(a, b string) string { return strings.TrimSpace(a + "\n\n" + b) }

// send posts out in the chat whose pseudonym is id, unless a post of the
// addon's still waits in that chat's mailbox: then out is held, merged with
// the last one held if they fit in one post, and posted once
// those before it have gone. So an addon never takes more than one place in
// a chat's mailbox. It returns why out was dropped, if it is a buttons or a
// react op that was, at once.
func (a *addon) send(id string, out *outgoing) (why string) {
	a.mu.Lock()
	for _, op := range out.ops {
		a.sending[op] = true
	}
	if len(out.ops) > 0 { // not typing, which nothing waits for
		out.id, out.size = id, out.bytes()
		a.held += out.size
		if a.heldIn == nil {
			a.heldIn = map[string]int{}
		}
		a.heldIn[id] += out.size
	}
	if held, waiting := a.waiting[id]; waiting {
		if n := len(held); n > 0 && held[n-1].fits(out) {
			last := held[n-1]
			last.Text = merged(last.Text, out.Text)
			last.Pictures = append(last.Pictures, out.Pictures...)
			last.ops = append(last.ops, out.ops...)
			last.texts = append(last.texts, out.texts...)
			last.size += out.size
		} else {
			a.waiting[id] = append(held, out)
		}
		a.mu.Unlock()
		return ""
	}
	a.waiting[id] = nil
	a.mu.Unlock()
	return a.mail(id, out)
}

// mail puts out in its chat's mailbox, as a reply to the post it replies
// to if that was sent in the same chat and is still remembered; otherwise
// as an ordinary post. Posts in a chat are mailed in turn, so a post sent
// before this one is remembered by now. One dropped before it was sent
// keeps its turn, and is mailed again (again). It returns why a buttons or a
// react op was dropped, if it was.
func (a *addon) mail(id string, out *outgoing) (why string) {
	switch {
	case out.buttons:
		return a.mailButtons(id, out)
	case out.react:
		if a.host.Stopping() { // it wouldn't go: read again after the restart
			a.again(id, out, true)
			return ""
		}
		why = a.doReact(out.editOp)
		a.sent(a.logFor(out.Chat), out, true)
		a.mailNext(id)
		return why
	}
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
		return ""
	}
	if out.edit != "" {
		a.mailEdit(id, out)
		return ""
	}
	if out.del != "" {
		a.mailDelete(id, out)
		return ""
	}
	p := out.Post
	if out.replyTo != "" {
		a.mu.Lock()
		if t, ok := a.posted[out.replyTo]; ok && t.Chat == id && a.now().Before(t.Expires) {
			p.ReplyTo = t.Sent
		} else if sent, ok := a.pressPosted(id, out.replyTo); ok {
			p.ReplyTo = sent
		}
		a.mu.Unlock()
	}
	var failed feature.Failure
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
		// A post with a report is tried once,
		// unless it was dropped as the bot stops: that one is posted after
		// the restart, and reported then.
		stopping := dropped && a.host.Stopping()
		if dropped && (stopping || out.report == "") && a.again(id, out, failed == feature.Down) {
			return
		}
		report := out.report != "" && !stopping
		// A DM pass offered is given by the post sent, before the next, such
		// as a buttons op for it, so that goes under the pass; or else,
		// maybe, by its report's answer.
		if out.offer != nil && !dropped {
			a.taken(id, out.offer)
		}
		a.sent(a.logFor(p.Chat), out, !dropped)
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
	p.Why = &failed
	if out.offer != nil {
		p.Pass = true // to a DM a pass is offered in (PassHooks.Sends)
	}
	a.host.Post(p)
	return ""
}

// mailLate mails out, held or tried before: a buttons or a react op dropped
// is logged here, as no read counts it.
func (a *addon) mailLate(id string, out *outgoing) {
	if why := a.mail(id, out); why != "" {
		a.logFor(out.Chat).Warnf("addon %s: dropped 1 op: %s", a.server, why)
	}
}

// answered notes that the network answered, to an edit, a delete or a
// buttons op in the chat whose pseudonym is id: it is reached, and if ok
// took it.
func (a *addon) answered(id string, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.outages, id)
	if t, had := a.trouble[id]; had {
		if ok {
			t.refused = 0
		}
		a.trouble[id] = trouble{refused: t.refused}
	}
	a.reach(id)
}

// mailNext mails the next post held for the chat whose pseudonym is id, if
// one is and it may still go there (retry). A buttons and a react op check
// that themselves, as buttons alone may change without a lease.
func (a *addon) mailNext(id string) {
	a.mu.Lock()
	held := a.waiting[id]
	if len(held) == 0 {
		delete(a.waiting, id)
		delete(a.trouble, id) // it was these posts': the next starts afresh
		a.notDown(id)
	} else {
		a.waiting[id] = held[1:]
	}
	a.mu.Unlock()
	if len(held) == 0 {
		a.signalSettled()
		return
	}
	if out := held[0]; out.buttons || out.react {
		a.mailLate(id, out)
	} else {
		a.retry(id, out)
	}
}

// untaken is again for an edit, a delete or a buttons op that failed as why
// says: one the network refused isn't made again, and false.
func (a *addon) untaken(id string, out *outgoing, why feature.Failure) bool {
	if why == feature.Refused && !a.host.Stopping() {
		return false
	}
	return a.again(id, out, why == feature.Down || a.host.Stopping())
}

// maySend reports whether out may still go in the chat whose pseudonym is
// id, now: the addon holds a lease there, or out goes under a DM pass that
// is still offered.
func (a *addon) maySend(id string, out *outgoing, now time.Time) bool {
	a.mu.Lock()
	l, ok := a.leases[id]
	ok = ok && now.Before(l.Expires)
	if !ok && out.offer != nil && a.offers[id] == out.offer {
		l.Chat, ok = out.offer.dm, true
	}
	a.mu.Unlock()
	return ok && a.allows(l.Chat)
}

// again keeps out, dropped before it was sent, first in the chat whose
// pseudonym is id, and mails it again a while later, the chat's later ones
// waiting behind it, so they always arrive in the order the addon sent
// them. down is that the network couldn't be reached or asked to wait, or
// that there was no room for it. It
// reports false where out is to be given up instead: it may not go there
// any more (maySend), or it was refused or down for too long. Once one is,
// each waiting behind it is tried just once until one goes out, so a chat
// nothing can be sent in is soon done with.
func (a *addon) again(id string, out *outgoing, down bool) bool {
	out.tries++
	if a.host.Stopping() { // read and posted again after the restart
		time.AfterFunc(maxDownRetry, func() { a.retry(id, out) }) // if it isn't stopping after all
		return true
	}
	now := a.now()
	if !a.maySend(id, out, now) {
		return false
	}
	a.mu.Lock()
	t, chat := a.trouble[id], out.Chat
	var wait time.Duration
	first := false
	if down {
		if t.down == 0 {
			t.since, first = now, true
			if o, ok := a.outages[id]; ok && now.Sub(o.shed) < maxFull {
				t.since, first = o.since, false
			}
		}
		if t.down == 0 {
			a.tellWaits()
		}
		wait = min(postRetry<<min(t.down, 10), maxDownRetry)
		t.down++
	} else {
		wait = postRetry << min(t.refused, maxPostTries)
		t.refused, t.down = t.refused+1, 0
		a.notDown(id)
	}
	delete(a.outages, id) // t has it from here, or the network answered
	over := down && now.Sub(t.since) >= maxDown || !down && t.refused >= maxPostTries
	if !over {
		t.out, t.again = out, time.AfterFunc(wait, func() { a.retry(id, out) })
	}
	a.trouble[id] = t
	a.mu.Unlock()
	a.signalSettled()
	if over {
		return false
	}
	if first { // out may be on its way again
		a.logFor(chat).Warnf("addon %s: posts wait: the network can't be reached, or there is no room", a.server)
	}
	return true
}

// retry mails out, which waited, if it may still go there (maySend);
// otherwise it is given up, and the next goes.
func (a *addon) retry(id string, out *outgoing) {
	if a.maySend(id, out, a.now()) {
		a.mailLate(id, out)
		return
	}
	a.giveUp(id, out)
	a.mailNext(id)
}

// giveUp gives up out, which waited in the chat whose pseudonym is id.
func (a *addon) giveUp(id string, out *outgoing) {
	if out.offer != nil {
		a.postDone(out.offer)
	}
	if out.report != "" {
		a.report(ext.Report{Op: out.ops[0], Chat: id, Reason: ext.ReportFailed}, out.Chat, out.report, nil)
	}
	a.sent(a.logFor(out.Chat), out, false)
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

// sent records that out, a post or another op made in its turn, was made,
// or given up.
func (a *addon) sent(log logx.L, out *outgoing, ok bool) {
	a.mu.Lock()
	if ok && out.edit == "" && out.del == "" && !out.buttons && !out.react { // those say so themselves (answered)
		id := a.chatID(out.Chat)
		delete(a.outages, id)
		if a.trouble[id] != (trouble{}) {
			a.trouble[id] = trouble{}
		}
		a.reach(id)
	}
	for _, id := range out.ops {
		delete(a.sending, id)
		a.remember(id)
	}
	a.held -= out.size
	if out.size > 0 {
		id := out.id
		was := a.heldIn[id]
		if a.heldIn[id] -= out.size; a.heldIn[id] <= 0 {
			delete(a.heldIn, id)
		}
		if was >= ext.LargeWait && a.heldIn[id] < ext.LargeWait {
			a.tellWaits()
		}
	}
	a.settle()
	if len(a.sending) == 0 && a.behind { // the addon still holds what was read ahead: a read lets it go
		a.behind = false
		a.poke()
	}
	a.mu.Unlock()
	a.changed()
	if !ok && out.report == "" && !out.typing { // with a report, the addon is told
		log.Warnf("addon %s: %d posts dropped: not sent after %d tries", a.server, len(out.ops), max(out.tries, 1))
	}
	a.signalSettled()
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

// signalSettled tells a read waiting for room that there may be some: a
// post was sent, failed or was given up.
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
