package mcp

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/img"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

const (
	// maxDirect is how many direct calls may be in flight on one server; a
	// command past them is told the addon is busy, so a slow addon can't
	// take every slot.
	maxDirect = 2
	// maxAnswer caps a direct command's answer, in runes: the most any
	// network sends as one reply (its maxReply), split into messages there.
	maxAnswer = 8000
	// An addon's answer or post has at most maxAddonPictures pictures, of
	// at most maxPictureBytes in all.
	maxAddonPictures = 2
	maxPictureBytes  = 2 << 20
)

// directTimeout is how long a direct call may take, unless its command sets
// a timeout, and a watch's call; short of callTimeout so a hung addon can't
// hold a message's slot long; tests shorten it. maxDirectTimeout is the
// longest a command may set.
var directTimeout = 15 * time.Second

const maxDirectTimeout = 2 * time.Minute

// direct answers /name in m by calling the addon's tool c.Tool itself, with
// args and m's context, for at most c's timeout: the result's text and
// pictures, sent without the model. The context says when the bot stops
// waiting, so the addon can give up in time rather than act on a call
// nobody will see; one that runs past it is cancelled.
// A failure is told in words for people; the server's own text is never
// shown or logged.
func (a *addon) direct(ctx context.Context, m feature.Message, name string, c chatCommand, args string) feature.Action {
	if !a.allows(m.Chat) {
		return feature.Action{Answer: "/" + name + " isn't available in this chat."}
	}
	select {
	case a.busy <- struct{}{}:
		defer func() { <-a.busy }()
	default:
		logx.Ctx(ctx).Warnf("MCP server %s: /%s refused: %d calls already in flight", a.server, name, maxDirect)
		return feature.Action{Answer: a.title + " is busy, try again in a moment."}
	}
	a.lease(m.Chat)
	var dm ext.Context
	if !m.Delivered {
		var done func()
		dm, done = a.dmFrom(ctx, m.Chat, m.Sender)
		defer done() // the call's end, for a DM pass offered
	}
	timeout := cmp.Or(c.timeout, directTimeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	cc := a.context(m, a.now())
	cc.Deadline = start.Add(timeout).Unix() // rounded down, so never late
	cc.DM, cc.DMLink = dm.DM, dm.DMLink
	res, err := a.conn.call(ctx, "tools/call", map[string]any{
		"name":      c.Tool,
		"arguments": map[string]string{"args": args},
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
	logx.Ctx(ctx).Infof("MCP server %s: /%s called %s: %s in %dms, %d bytes", a.server, name, c.Tool, outcome, time.Since(start).Milliseconds(), len(res))
	if outcome != "ok" {
		return feature.Action{Answer: a.title + " couldn't do that just now."}
	}
	act := a.action(logx.Ctx(ctx), m.Chat, r)
	var w *watch
	if r.Meta.Watch != nil {
		w = a.watch(ctx, m, *r.Meta.Watch)
	}
	if !act.IsZero() {
		mk, tool := a.markup(logx.Ctx(ctx), m.Chat, r.Meta.Buttons, r.Meta.OnPress)
		act.Markup = mk
		// When the answer went out: for the guard, if it has pictures, for
		// the chat's reply watches, and for presses of its buttons, which
		// are under its last message.
		pics := w != nil && len(act.Pictures) > 0
		kept := pressPost{Chat: m.Chat, Tool: tool, Text: act.Answer, Pics: len(act.Pictures) > 0}
		if r.Meta.Watch != nil {
			kept.Watch = r.Meta.Watch.ID // the addon's name for it, even if refused
		}
		act.OnSent = func(sent []int64, dropped bool) {
			if pics {
				a.guarding(w, sent)
			}
			if !dropped {
				a.replied(m.Chat, sent)
			}
			if !dropped && len(sent) > 0 && tool != "" {
				kept.Sent, kept.Single = sent[len(sent)-1], len(sent) == 1
				a.keepPress(kept)
			}
		}
	}
	if act.IsZero() {
		act.Done = true // nothing to say: still the addon's, not the model's
	}
	return act
}

// dmFrom is, with the addon block's dm_from_groups, in a group, the DM
// link of the group's network and, where the addon may go on in sender's
// DM, the pseudonym of that DM: only DM and DMLink are set; and what to
// call once the call it is for ends. The addon may if the bot may DM them
// now (<NETWORK>_DM_USERS, asked of the network, which may take up to
// 10s): the DM is leased to it. Else, if the addon block's chats lists the
// group by ID (never "all"), with a DM pass for this addon: one they hold
// is renewed (give); otherwise one is offered (offerPass), given only if
// the addon uses the DM for this call. Nothing in a DM or without the
// permission.
func (a *addon) dmFrom(ctx context.Context, chat feature.Chat, sender string) (ext.Context, func()) {
	var c ext.Context
	done := func() {}
	if !a.cfg.DMFromGroups || chat.GroupID == "" || sender == "" || a.host == nil {
		return c, done
	}
	c.DMLink = a.host.Net(chat).DMLink
	dm := feature.Chat{User: sender}
	if !a.allows(dm) {
		return c, done
	}
	from, listed := a.listed(chat)
	switch {
	case a.host.Reachable(ctx, dm): // the DM gate lets them: no pass needed
		a.lease(dm)
	case listed && a.host.Passable(dm) && a.passHeld(dm):
		a.give(logx.Ctx(ctx), dm, from)
	case listed && a.host.Passable(dm):
		done = a.offerPass(logx.Ctx(ctx), dm, from)
	default: // a group "all" lets in, or a sender the bot can't DM
		return c, done
	}
	c.DM = a.chatID(dm)
	return c, done
}

// action is what a direct call's result says in chat: its text, with
// placeholders filled in, and its images made safe.
func (a *addon) action(log logx.L, chat feature.Chat, r toolResult) feature.Action {
	var parts []string
	var images []ext.Image
	for _, p := range r.Content {
		switch p.Type {
		case "text":
			parts = append(parts, p.Text)
		case "image":
			images = append(images, ext.Image{Data: p.Data})
		}
	}
	text := strings.TrimSpace(strings.Join(parts, "\n"))
	return feature.Action{Answer: txt.Clamp(a.fill(chat, text), maxAnswer), Pictures: a.pictures(log, images)}
}

// The most pictures a set of stickers has, and their most bytes in all.
const (
	maxSetPictures = 30
	maxSetBytes    = 2 << 20
)

// What a set's ID and a picture's hash, and a pack's ID and its key, look like.
var (
	contentHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
	packID      = regexp.MustCompile(`^[0-9a-f]{32}$`)
	packKey     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// stickerSet is s checked, or nil if it is none or wrong. Its pictures are
// kept only if they are all sound and hash to s's own ID, so the ID names
// what would be published, and only for a network that publishes them.
func (a *addon) stickerSet(log logx.L, s *ext.StickerSet) *feature.StickerSet {
	if s == nil {
		return nil
	}
	if !contentHash.MatchString(s.ID) || !contentHash.MatchString(s.Picture) {
		log.Warnf("MCP server %s: a sticker's set ignored: its ID or picture isn't a SHA-256 in lower-case hex", a.server)
		return nil
	}
	set := &feature.StickerSet{ID: s.ID, Picture: s.Picture}
	if p := s.Pack; p != nil {
		if !packID.MatchString(p.ID) || !packKey.MatchString(p.Key) || p.Number < 0 {
			log.Warnf("MCP server %s: a sticker's pack ignored: its ID, key or number isn't one", a.server)
			return nil // rather than publish what the addon says is published
		}
		set.Pack, set.Key, set.Number = p.ID, p.Key, p.Number
		return set
	}
	if len(s.Pictures) == 0 || a.host == nil || !a.host.Info().Caps.StickerUpload {
		return set
	}
	byHash, total := map[string][]byte{}, 0
	for _, b64 := range s.Pictures[:min(len(s.Pictures), maxSetPictures+1)] {
		data, err := base64.StdEncoding.DecodeString(b64)
		total += len(data)
		if err != nil || total > maxSetBytes {
			break
		}
		hash, err := ext.PictureHash(data)
		if err != nil {
			break
		}
		byHash[hash] = data
	}
	hashes := slices.Sorted(maps.Keys(byHash))
	if len(byHash) != len(s.Pictures) || len(byHash) > maxSetPictures || byHash[s.Picture] == nil || ext.StickerSetID(hashes) != s.ID {
		log.Warnf("MCP server %s: a set of stickers can't be published: its pictures aren't all different PNGs, at most %d of %d MB in all, that its ID names", a.server, maxSetPictures, maxSetBytes>>20)
		return set
	}
	for _, h := range hashes {
		set.Pictures, set.Hashes = append(set.Pictures, byHash[h]), append(set.Hashes, h)
	}
	return set
}

// pictures are images made safe: at most maxAddonPictures, of at most
// maxPictureBytes in all. Those left out are counted in the log. One marked
// as a sticker is laid on dark grey, for wherever it goes as a picture, and
// keeps its own bytes as the sticker.
func (a *addon) pictures(log logx.L, images []ext.Image) []feature.Picture {
	var pics []feature.Picture
	total, left := 0, 0
	for _, im := range images {
		data, err := base64.StdEncoding.DecodeString(im.Data)
		if err == nil {
			data, err = img.Safe(data)
		}
		if err != nil || len(pics) == maxAddonPictures || total+len(data) > maxPictureBytes {
			left++
			continue
		}
		total += len(data)
		pic := feature.Picture{Data: data}
		if im.Sticker {
			pic.Data, pic.Sticker = img.Flatten(data), data
			pic.Set = a.stickerSet(log, im.Set)
		}
		pics = append(pics, pic)
	}
	if left > 0 {
		log.Warnf("MCP server %s: %d images left out: not images, or past %d images or %d MB", a.server, left, maxAddonPictures, maxPictureBytes>>20)
	}
	return pics
}

// errCode says what went wrong with a call for the log: an error's code,
// never a server's text.
func errCode(err error) string {
	if re, ok := errors.AsType[*rpcError](err); ok {
		return fmt.Sprintf("rpc error %d", re.Code)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "no answer in time"
	}
	return err.Error()
}
