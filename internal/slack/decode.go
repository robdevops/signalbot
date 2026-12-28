package slack

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robdevops/signalbot/internal/bot"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/img"
	"github.com/robdevops/signalbot/internal/kit/mdstyle"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

// event is an Events API event: the parts the bot reads.
type event struct {
	Type        string    `json:"type"`
	Subtype     string    `json:"subtype"`
	Channel     string    `json:"channel"`
	ChannelType string    `json:"channel_type"` // im, mpim, channel or group
	User        string    `json:"user"`
	BotID       string    `json:"bot_id"`
	Text        string    `json:"text"`
	TS          string    `json:"ts"`
	ThreadTS    string    `json:"thread_ts"`
	Files       []file    `json:"files"`
	Hidden      bool      `json:"hidden"`
	Message     *event    `json:"message"`          // message_changed's new version
	Previous    *event    `json:"previous_message"` // message_changed's and message_deleted's old one
	DeletedTS   string    `json:"deleted_ts"`
	Reaction    string    `json:"reaction"`
	ItemUser    string    `json:"item_user"`
	Item        *struct { // what a reaction is on
		Type    string `json:"type"`
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	} `json:"item"`
	Inviter string `json:"inviter"`
	Profile *struct {
		DisplayName string `json:"display_name"`
		RealName    string `json:"real_name"`
		Name        string `json:"name"` // their username
	} `json:"user_profile"`
}

type file struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MimeType string `json:"mimetype"`
	Size     int    `json:"size"`
}

// action is an interactive payload: a press of a button under one of the
// bot's messages.
type action struct {
	Type string `json:"type"`
	User struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"user"`
	Channel struct {
		ID string `json:"id"`
	} `json:"channel"`
	Container struct {
		MessageTS string `json:"message_ts"`
		ThreadTS  string `json:"thread_ts"`
	} `json:"container"`
	Message *struct {
		TS       string `json:"ts"`
		ThreadTS string `json:"thread_ts"`
	} `json:"message"`
	Actions []struct {
		Value string `json:"value"`
	} `json:"actions"`
}

// slash is a slash command's payload.
type slash struct {
	Command   string `json:"command"`
	Text      string `json:"text"`
	ChannelID string `json:"channel_id"`
	UserID    string `json:"user_id"`
	UserName  string `json:"user_name"`
}

// tsInt is Slack's ts, "1700000000.000200", as microseconds, the int64 the
// core names messages by; 0 if it can't be read.
func tsInt(ts string) int64 {
	sec, frac, _ := strings.Cut(ts, ".")
	n, err := strconv.ParseInt(sec, 10, 64)
	f, ferr := strconv.ParseInt((frac + "000000")[:6], 10, 64)
	if err != nil || ferr != nil || n <= 0 {
		return 0
	}
	return n*1_000_000 + f
}

// tsString is tsInt's inverse, with Slack's six decimals.
func tsString(n int64) string { return fmt.Sprintf("%d.%06d", n/1_000_000, n%1_000_000) }

// chatIn is the chat of a message in channel, its DM channel_type, and
// thread: a DM with its user, a channel, or a thread in it, which is a
// conversation of its own. user is who posted it.
func (c *Client) chatIn(channel, channelType, thread, ts, user string) feature.Chat {
	if channelType == "im" || strings.HasPrefix(channel, "D") {
		c.mu.Lock()
		if u := c.imUser[channel]; u != "" {
			user = u
		} else if user != "" && user != c.selfID() {
			c.noteIM(user, channel)
		}
		c.mu.Unlock()
		if user == "" || user == c.selfID() {
			return feature.Chat{}
		}
		return feature.Chat{User: prefix + user}
	}
	if thread != "" && thread != ts {
		return feature.Chat{GroupID: prefix + channel + "/" + thread}
	}
	return feature.Chat{GroupID: prefix + channel}
}

// noteIM remembers user's DM channel with the bot, under c.mu.
func (c *Client) noteIM(user, channel string) {
	if _, ok := c.ims[user]; ok || len(c.ims) < 10000 {
		c.ims[user], c.imUser[channel] = channel, user
	}
}

// events is env as the core gets it; none if the core has nothing to do
// with it.
func (c *Client) events(env envelope) []bot.Received {
	switch env.Type {
	case "events_api":
		var p struct {
			Event event `json:"event"`
		}
		if json.Unmarshal(env.Payload, &p) != nil {
			return nil
		}
		return c.event(&p.Event)
	case "interactive":
		var a action
		if json.Unmarshal(env.Payload, &a) != nil || a.Type != "block_actions" {
			return nil
		}
		return c.pressed(&a)
	case "slash_commands":
		var s slash
		if json.Unmarshal(env.Payload, &s) != nil {
			return nil
		}
		return c.command(&s)
	}
	return nil
}

func one(r bot.Received, ok bool) []bot.Received {
	if !ok {
		return nil
	}
	return []bot.Received{r}
}

// event is an Events API event as the core gets it, decided without waiting
// on the network.
func (c *Client) event(e *event) []bot.Received {
	switch e.Type {
	case "message":
		switch e.Subtype {
		case "", "file_share", "thread_broadcast", "me_message":
			return one(c.received(e, e, 0))
		case "message_changed":
			if m := e.Message; m != nil && (m.Subtype == "tombstone" || m.Hidden) {
				return one(c.tombstone(e))
			}
			if m, p := e.Message, e.Previous; m != nil && (p == nil || m.Text != p.Text || len(m.Files) != len(p.Files)) { // not an unfurl
				return one(c.received(e, m, tsInt(e.TS)))
			}
		case "message_deleted":
			return one(c.deleted(e))
		}
	case "reaction_added", "reaction_removed":
		if c.watch.Load() {
			return one(c.reacted(e))
		}
	case "member_joined_channel", "member_left_channel":
		return c.membership(e)
	}
	return nil
}

// received is m, a message in e's channel, or with edited an edit of one,
// as the core gets it: the bot's own and other bots' are skipped.
func (c *Client) received(e, m *event, edited int64) (bot.Received, bool) {
	self := c.selfID()
	if m.BotID != "" || m.Subtype == "bot_message" || m.User == "" || self == "" || m.User == self {
		return nil, false
	}
	ch := c.chatIn(e.Channel, e.ChannelType, m.ThreadTS, m.TS, m.User)
	if ch == (feature.Chat{}) {
		return nil, false
	}
	if ch.GroupID != "" {
		c.seen(e.Channel, m.User)
		if m.ThreadTS != "" && m.ThreadTS != m.TS {
			c.noteThread(e.Channel, m.TS, m.ThreadTS)
		}
	}
	if m.Profile != nil {
		c.learnName(m.User, cmp.Or(m.Profile.DisplayName, m.Profile.RealName))
		c.learnHandle(m.User, m.Profile.Name, false)
	}
	msg := c.message(ch, m, edited)
	dm := ch.GroupID == ""
	switch {
	case msg.Text == "" && len(msg.Media) == 0:
		return nil, false
	case dm && !c.dmReader(m.User):
		return nil, false
	case msg.Addressed || m.ThreadTS != "" && m.ThreadTS != m.TS && c.sentByBot(e.Channel, m.ThreadTS):
		msg.Addressed = true
		return bot.Incoming{Chat: ch, Load: func(ctx context.Context, learn func(name, id string)) (feature.Message, bool) {
			pass := false
			if dm {
				var ok bool
				if ok, pass = c.dmLoad(ctx, m.User); !ok {
					return feature.Message{}, false
				}
			}
			c.names(ctx, append([]string{m.User}, mentions(m.Text)...))
			full := c.message(ch, m, edited) // with the names just fetched
			full.Addressed, full.Pass = true, pass
			if ch.GroupID != "" {
				for _, id := range append([]string{m.User}, mentions(m.Text)...) {
					if n := c.nameOf(id); n != "" && id != self {
						learn(n, prefix+id)
					}
				}
			}
			return full, true
		}}, true
	case ch.GroupID != "":
		c.namesLater(append([]string{m.User}, mentions(m.Text)...))
		return bot.Chatter{Message: msg}, true
	}
	return nil, false
}

// message is m as the core and features see it: its text with the bot's
// own mention taken out and other people's as @Name, and its files.
func (c *Client) message(ch feature.Chat, m *event, edited int64) feature.Message {
	text, mentioned := c.plain(m.Text)
	msg := feature.Message{Chat: ch, Sender: prefix + m.User, Name: c.nameOf(m.User), Handle: c.usernameOf(m.User), Text: text, Timestamp: tsInt(m.TS), Edited: edited,
		Addressed: ch.GroupID == "" || mentioned}
	var images, files []feature.Media
	for _, f := range m.Files {
		switch {
		case f.ID == "":
		case img.Supported(f.MimeType) && f.Size <= img.MaxReceived && len(images) < feature.MaxPictures:
			images = append(images, feature.Media{ID: f.ID})
		case len(files) < feature.MaxFiles:
			id := f.ID
			if f.Size > img.MaxReceived {
				id = "" // too big to fetch: noted, not fetched
			}
			files = append(files, feature.Media{ID: id, File: true, Name: f.Name, MIME: f.MimeType, Size: f.Size})
		}
	}
	msg.Media = slices.Concat(images, files)
	return msg
}

// markup is Slack's <…> in a message's text: a mention, a channel, a
// special mention or a link.
var markup = regexp.MustCompile(`<([^<>]*)>`)

// mentions are the user IDs text mentions.
func mentions(text string) []string {
	var out []string
	for _, m := range markup.FindAllStringSubmatch(text, -1) {
		if id, ok := strings.CutPrefix(m[1], "@"); ok {
			id, _, _ = strings.Cut(id, "|")
			out = append(out, id)
		}
	}
	return out
}

// plain is a message's text as people read it: mentions as @Name, the
// bot's own taken out (mentioned says it was there), channels as #name,
// links as their text and address, and Slack's escapes undone.
func (c *Client) plain(s string) (string, bool) {
	self, mentioned := c.selfID(), false
	s = markup.ReplaceAllStringFunc(s, func(m string) string {
		in := m[1 : len(m)-1]
		body, label, _ := strings.Cut(in, "|")
		switch {
		case strings.HasPrefix(body, "@"):
			id := body[1:]
			if id == self {
				mentioned = true
				return ""
			}
			return "@" + cmp.Or(c.nameOf(id), txt.SafeName(label), "[unnamed user]")
		case strings.HasPrefix(body, "#"):
			return "#" + cmp.Or(label, "channel")
		case strings.HasPrefix(body, "!"):
			return cmp.Or(label, "@"+strings.TrimPrefix(body, "!"))
		case label == "" || label == body:
			return body
		}
		return label + " (" + body + ")"
	})
	s = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&").Replace(s)
	return strings.TrimSpace(strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == ' ' }), " ")), mentioned
}

// deleted is a message deleted, or the bot's own.
func (c *Client) deleted(e *event) (bot.Received, bool) {
	p := e.Previous
	if p == nil || e.DeletedTS == "" {
		return nil, false
	}
	self := c.selfID()
	byBot := p.User == self && self != ""
	ch := c.chatIn(e.Channel, e.ChannelType, p.ThreadTS, e.DeletedTS, p.User)
	if ch == (feature.Chat{}) || p.User == "" {
		return nil, false
	}
	return bot.Deleted{Chat: ch, Sender: prefix + p.User, Bot: byBot, Sent: tsInt(e.DeletedTS), At: tsInt(e.TS)}, true
}

// tombstone is a deleted thread parent, which Slack sends as an edit that
// leaves a placeholder by USLACKBOT in its place: a delete of the message
// it replaced, of every version.
func (c *Client) tombstone(e *event) (bot.Received, bool) {
	p := e.Previous
	if p == nil || p.User == "" || p.TS == "" {
		return nil, false
	}
	self := c.selfID()
	ch := c.chatIn(e.Channel, e.ChannelType, p.ThreadTS, p.TS, p.User)
	if ch == (feature.Chat{}) {
		return nil, false
	}
	return bot.Deleted{Chat: ch, Sender: prefix + p.User, Bot: self != "" && p.User == self, Sent: tsInt(p.TS), At: math.MaxInt64}, true
}

// reacted is a reaction as the core gets it, but the bot's own. A name
// the table doesn't know, a workspace's own emoji, is :name:, its name
// made safe, as on Discord.
func (c *Client) reacted(e *event) (bot.Received, bool) {
	emoji := emojiOf(e.Reaction)
	if base, _, _ := strings.Cut(e.Reaction, "::"); emoji == "" && txt.SafeName(base) != "" {
		emoji = ":" + txt.Clamp(txt.SafeName(base), 32) + ":"
	}
	if e.Item == nil || e.Item.Type != "message" || e.User == "" || e.User == c.selfID() || emoji == "" {
		return nil, false
	}
	ch := c.chatIn(e.Item.Channel, "", c.threadOf(e.Item.Channel, e.Item.TS), e.Item.TS, e.User)
	if ch == (feature.Chat{}) {
		return nil, false
	}
	ok, pass := c.dmGate(ch, e.User)
	if !ok {
		return nil, false
	}
	byBot := e.ItemUser != "" && e.ItemUser == c.selfID()
	author := ""
	if e.ItemUser != "" {
		author = prefix + e.ItemUser
	}
	return bot.Happened{Event: feature.Event{Chat: ch, By: c.person(e.User), Pass: pass, Reaction: &feature.Reaction{
		Emoji: emoji, Removed: e.Type == "reaction_removed", Author: author, Bot: byBot, Sent: tsInt(e.Item.TS)}}}, true
}

// membership is someone joining or leaving a channel: the bot itself, so it
// posts in a channel only while it is in it, or, for the event hooks,
// someone else.
func (c *Client) membership(e *event) []bot.Received {
	if e.Channel == "" || e.User == "" {
		return nil
	}
	ch := feature.Chat{GroupID: prefix + e.Channel}
	joined := e.Type == "member_joined_channel"
	c.mu.Lock()
	if e.User == c.selfID() {
		if joined {
			delete(c.left, e.Channel)
		} else {
			if len(c.left) < 2000 {
				c.left[e.Channel] = true
			}
			delete(c.chans, e.Channel)
		}
	} else if !joined {
		delete(c.chans[e.Channel], e.User)
	}
	c.mu.Unlock()
	c.roster.forget(e.Channel)
	out := []bot.Received{bot.GroupChanged{Chat: ch}}
	if !c.watch.Load() {
		return out
	}
	ev := feature.Event{Chat: ch, Members: &feature.Members{}}
	switch {
	case e.User == c.selfID():
		if !joined {
			return out
		}
		ev.Members.BotAdded = true
		if e.Inviter != "" {
			ev.By = c.person(e.Inviter)
		}
	case joined:
		ev.Members.Joined = []feature.Person{c.person(e.User)}
		if e.Inviter != "" && e.Inviter != e.User {
			ev.By = c.person(e.Inviter)
		}
	default:
		ev.Members.Left = []feature.Person{c.person(e.User)}
	}
	return append(out, bot.Happened{Event: ev})
}

// pressed is a press as the core gets it. Slack wants it acknowledged
// within 3 seconds, which the envelope's acknowledgement did; Answer's
// text, if any, is shown to the presser alone.
func (c *Client) pressed(a *action) []bot.Received {
	if a.User.ID == "" || a.User.ID == c.selfID() || len(a.Actions) == 0 || a.Actions[0].Value == "" {
		return nil
	}
	msgTS, thread := a.Container.MessageTS, a.Container.ThreadTS
	if a.Message != nil {
		msgTS, thread = cmp.Or(a.Message.TS, msgTS), cmp.Or(a.Message.ThreadTS, thread)
	}
	ch := c.chatIn(a.Channel.ID, "", thread, msgTS, a.User.ID)
	if ch == (feature.Chat{}) || msgTS == "" {
		return nil
	}
	ok, pass := c.dmGate(ch, a.User.ID)
	if !ok {
		return nil
	}
	c.learnHandle(a.User.ID, a.User.Name, false)
	by := c.person(a.User.ID)
	if by.Name == "" { // their username, this once: their name is known by the next
		by.Name = txt.SafeName(a.User.Name)
		c.namesLater([]string{a.User.ID})
	}
	if thread == msgTS {
		thread = ""
	}
	channel, user := a.Channel.ID, a.User.ID
	answer := func(text string) {
		if text = strings.TrimSpace(text); text != "" {
			go c.ephemeral(channel, thread, user, text)
		}
	}
	return []bot.Received{bot.Pressed{Press: feature.Press{Chat: ch, By: by, Sent: tsInt(msgTS), Data: a.Actions[0].Value, Pass: pass}, Answer: answer}}
}

// command is a slash command as the core gets it: a message "/name args"
// addressed to the bot, in the channel it was used in. In a DM it is the
// user's DM with the bot, whichever DM it was typed in, gated as a DM
// message is; Slack has its acknowledgement, which the envelope's gave,
// either way.
func (c *Client) command(s *slash) []bot.Received {
	name := strings.TrimPrefix(s.Command, "/")
	if name == "" || s.UserID == "" || s.ChannelID == "" || s.UserID == c.selfID() {
		return nil
	}
	ch := feature.Chat{GroupID: prefix + s.ChannelID}
	dm := strings.HasPrefix(s.ChannelID, "D")
	if dm {
		if !c.dmReader(s.UserID) {
			return nil
		}
		ch = feature.Chat{User: prefix + s.UserID}
	} else {
		c.seen(s.ChannelID, s.UserID)
	}
	text, _ := c.plain(strings.TrimSpace("/" + strings.ToLower(name) + " " + s.Text))
	user := s.UserID
	return []bot.Received{bot.Incoming{Chat: ch, Load: func(ctx context.Context, learn func(name, id string)) (feature.Message, bool) {
		pass := false
		if dm {
			var ok bool
			if ok, pass = c.dmLoad(ctx, user); !ok {
				return feature.Message{}, false
			}
		}
		c.learnHandle(user, s.UserName, false)
		c.names(ctx, []string{user})
		n := c.nameOf(user)
		if ch.GroupID != "" && n != "" {
			learn(n, prefix+user)
		}
		return feature.Message{Chat: ch, Sender: prefix + user, Name: n, Handle: c.usernameOf(user), Text: text, Addressed: true, Pass: pass}, true
	}}}
}

func (c *Client) person(user string) feature.Person {
	if user == "" {
		return feature.Person{}
	}
	return feature.Person{ID: prefix + user, Name: c.nameOf(user), Handle: c.usernameOf(user)}
}

// nameOf is a user's display name, as last seen, or "".
func (c *Client) nameOf(user string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.people[user]
}

// usernameOf is a user's username, as last seen, or "".
func (c *Client) usernameOf(user string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.handles[user]
}

// learnHandle remembers a user's username, made safe. One that isn't
// (txt.SafeHandle) forgets the last, as the user has no safe one now; an
// empty one does too when sure, from users.info, which always says,
// and otherwise is taken for a source that left it out.
func (c *Client) learnHandle(user, handle string, sure bool) {
	if user == "" || handle == "" && !sure {
		return
	}
	handle = txt.SafeHandle(handle)
	c.mu.Lock()
	defer c.mu.Unlock()
	switch _, ok := c.handles[user]; {
	case handle == "":
		delete(c.handles, user)
	case ok || len(c.handles) < 10000:
		c.handles[user] = handle
	}
}

// learnName remembers a user's display name, made safe.
func (c *Client) learnName(user, name string) {
	name = txt.SafeName(name)
	if user == "" || name == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.people[user]; ok || len(c.people) < 10000 {
		c.people[user] = name
	}
}

// names fetches the display names of users not yet known, by users.info,
// at most 10 at a time.
func (c *Client) names(ctx context.Context, users []string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	slices.Sort(users)
	for i, u := range slices.Compact(users) {
		if i >= 10 || ctx.Err() != nil {
			return
		}
		if u == "" || u == c.selfID() || c.nameOf(u) != "" {
			continue
		}
		if in, err := c.userInfo(ctx, u); err != nil {
			log.Debugf("users.info failed: %v", err)
		} else {
			c.learnName(u, in.name)
			c.learnHandle(u, in.handle, true)
		}
	}
}

// namesLater fetches the names of users not yet known in the background,
// for a message the reader can't wait on, so later ones show them.
func (c *Client) namesLater(users []string) {
	var ask []string
	c.mu.Lock()
	for _, u := range users {
		if _, ok := c.people[u]; !ok && u != "" && !c.asking[u] && len(c.asking) < 100 {
			c.asking[u] = true
			ask = append(ask, u)
		}
	}
	c.mu.Unlock()
	if len(ask) == 0 {
		return
	}
	go func() {
		c.names(context.Background(), ask)
		c.mu.Lock()
		for _, u := range ask {
			delete(c.asking, u)
		}
		c.mu.Unlock()
	}()
}

// userInfo is a user as users.info says: their display name, and whether
// they are an owner or admin of the bot's workspace, which is kept as
// their verdict for verdictAge from when it was asked. Someone from
// another workspace, in a channel shared with it, is no admin of the
// bot's, and before auth.test has said which workspace that is, no one is.
func (c *Client) userInfo(ctx context.Context, user string) (info, error) {
	var r struct {
		User struct {
			Name           string `json:"name"`
			RealName       string `json:"real_name"`
			TeamID         string `json:"team_id"`
			IsAdmin        bool   `json:"is_admin"`
			IsOwner        bool   `json:"is_owner"`
			IsPrimaryOwner bool   `json:"is_primary_owner"`
			IsStranger     bool   `json:"is_stranger"`
			Enterprise     struct {
				ID string `json:"enterprise_id"`
			} `json:"enterprise_user"`
			Profile struct {
				DisplayName string `json:"display_name"`
				RealName    string `json:"real_name"`
				AppID       string `json:"api_app_id"` // a bot user's app
			} `json:"profile"`
		} `json:"user"`
	}
	asked := time.Now()
	if err := c.form(ctx, "users.info", c.token, url.Values{"user": {user}}, &r); err != nil {
		return info{}, err
	}
	u := r.User
	team, ent, known := c.teamOf()
	ours := known && !u.IsStranger && (u.TeamID == "" || team == "" || u.TeamID == team || ent != "" && u.Enterprise.ID == ent)
	in := info{name: txt.SafeName(cmp.Or(u.Profile.DisplayName, u.Profile.RealName, u.RealName, u.Name)), handle: u.Name,
		admin: ours && (u.IsAdmin || u.IsOwner || u.IsPrimaryOwner), app: u.Profile.AppID}
	if known { // until auth.test says whose workspace it is, no one is its admin, and nothing is kept
		c.verdicts.put(user, in.admin, asked)
	}
	return in, nil
}

// info is a user as users.info says.
type info struct {
	name   string
	handle string // their username, as Slack sent it
	admin  bool   // an owner or admin of the bot's workspace
	app    string // a bot user's app ID
}

// appID is the shape of a Slack app's ID.
var appID = regexp.MustCompile(`^A[A-Z0-9]{6,30}$`)

// seen notes that user posted in channel, for Groups, Delivered's members
// and Redact.
func (c *Client) seen(channel, user string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	people := c.chans[channel]
	if people == nil {
		if len(c.chans) >= 1000 {
			return
		}
		people = map[string]bool{}
		c.chans[channel] = people
	}
	if len(people) < 1000 {
		people[user] = true
	}
}

// Delivered readies a message a feature delivers as its sender, in its
// slot: its sender's name, the bot's @name taken out, and in a channel or
// a thread in one its members, as members lists them. In a DM it goes
// only if its user may DM the bot now, asking users.info afresh when
// that decides it.
func (c *Client) Delivered(ctx context.Context, msg feature.Message) (bot.Ready, bool) {
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if c.WaitID(wait) == "" {
		log.Warnf("delivered message dropped: not connected after 10s")
		return bot.Ready{}, false
	}
	sender := strings.TrimPrefix(msg.Sender, prefix)
	msg.Name = cmp.Or(msg.Name, c.nameOf(sender))
	msg.Handle = cmp.Or(msg.Handle, c.usernameOf(sender))
	var r bot.Ready
	if msg.Chat.GroupID == "" && !c.dmAllowed(wait, strings.TrimPrefix(msg.Chat.User, prefix), true) {
		log.Infof("delivered message dropped: its sender may no longer DM the bot (SLACK_DM_USERS)")
		return bot.Ready{}, false
	}
	if msg.Chat.GroupID != "" {
		channel, _ := c.channelOf(msg.Chat)
		if !c.stillIn(wait, sender, channel) {
			return bot.Ready{}, false
		}
		r.Members = c.members(ctx, channel)
	}
	rs := []rune(msg.Text)
	if sp := mdstyle.FindAt(rs, map[string]string{c.handleOf(): "", c.BotName(): ""}); len(sp) > 0 {
		var b strings.Builder
		pos := 0
		for _, s := range sp {
			b.WriteString(string(rs[pos:s.Start]))
			pos = s.End
		}
		b.WriteString(string(rs[pos:]))
		msg.Text, r.Mentioned = strings.Join(strings.Fields(b.String()), " "), true
	}
	r.Message = msg
	return r, true
}

// stillIn reports whether user is still in channel, as Slack says
// (users.conversations), so a delivered message goes out only while its
// sender could post there, as on Signal; if Slack can't say, it drops it.
// Slack doesn't tell a bot a channel's own posting limits, such as only
// admins posting in #general, so those aren't checked.
func (c *Client) stillIn(ctx context.Context, user, channel string) bool {
	if !userID.MatchString(user) || !channelID.MatchString(channel) {
		log.Infof("delivered message dropped: the channel or its sender is unknown")
		return false
	}
	theirs, err := c.conversations(ctx, user)
	switch {
	case code(err) == "missing_scope":
		c.channelsScope()
		log.Warnf("delivered message dropped: Slack won't say whether its sender is still in the channel")
		return false
	case err != nil:
		log.Warnf("delivered message dropped: checking its sender is still in the channel failed: %v", err)
		return false
	}
	if _, ok := theirs[channel]; !ok {
		log.Infof("delivered message dropped: its sender can no longer post in the channel")
		return false
	}
	return true
}

// Reachable reports whether the bot may still post in chat on its own: the
// DM of someone SLACK_DM_USERS still allows (listed or all without a call,
// else a workspace admin by the verdict kept, or users.info's once it is
// stale; a failed lookup refuses), or a channel it hasn't been removed
// from.
func (c *Client) Reachable(ctx context.Context, chat feature.Chat) bool {
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if c.WaitID(wait) == "" {
		log.Warnf("not connected after 10s")
		return false
	}
	if chat.GroupID == "" {
		return c.dmAllowed(wait, strings.TrimPrefix(chat.User, prefix), false)
	}
	channel, _ := c.channelOf(chat)
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.left[channel]
}

// Groups lists the channels both user and the bot are in, by
// users.conversations, named "#name" and sorted by name; threads are not
// listed. If Slack refuses, such as for an app installed without
// channels:read and groups:read, it lists the channels where user has been
// seen instead, named by their IDs. Each is Admin if user is an owner or
// admin of the workspace (users.info, kept for verdictAge; a failed lookup
// counts as no admin), and none Mod: Slack doesn't tell a bot who manages
// a channel.
func (c *Client) Groups(ctx context.Context, user string) ([]feature.Group, error) {
	user = strings.TrimPrefix(user, prefix)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	admin, err := c.isAdmin(ctx, user)
	if err != nil {
		log.Warnf("users.info failed, so a user is taken for no admin of their channels: %v", err)
	}
	mine, err := c.conversations(ctx, "")
	var theirs map[string]conv
	if err == nil {
		theirs, err = c.conversations(ctx, user)
	}
	if err != nil {
		if code(err) == "missing_scope" {
			c.channelsScope()
		} else {
			log.Warnf("users.conversations failed: %v; listing the channels seen instead", err)
		}
		return c.seenGroups(user, admin), nil
	}
	var out []feature.Group
	c.mu.Lock()
	for id, ch := range theirs {
		if _, ok := mine[id]; ok && !c.left[id] {
			out = append(out, feature.Group{ID: prefix + id, Name: "#" + cmp.Or(txt.SafeName(ch.name), id), Admin: admin})
		}
	}
	c.mu.Unlock()
	slices.SortFunc(out, func(a, b feature.Group) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	return out, nil
}

// channelsScope logs, once, that Slack won't list channels for want of
// the app's scopes, and how to give it them.
func (c *Client) channelsScope() {
	c.scopeWarn.Do(func() {
		log.Warnf("refused to list channels (missing_scope): the app needs the scopes channels:read and groups:read, so paste the app manifest again at api.slack.com/apps → your app → App Manifest and reinstall the app; until then channels are named by their IDs, scheduled posts in channels are dropped, and the channels shared with other organisations aren't listed at startup")
	})
}

// conv is a channel as users.conversations lists it.
type conv struct {
	name   string
	shared bool // shared with another organisation, or invited to be (Slack Connect)
}

// conversations are the channels user is in that the bot can see, or with
// no user the bot's own, by ID: users.conversations, page by page, at most
// 50 pages.
func (c *Client) conversations(ctx context.Context, user string) (map[string]conv, error) {
	out := map[string]conv{}
	vals := url.Values{"types": {"public_channel,private_channel"}, "exclude_archived": {"true"}, "limit": {"200"}}
	if user != "" {
		vals.Set("user", user)
	}
	err := paged(ctx, c, "users.conversations", vals, 50, func(r *struct {
		page
		Channels []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			// Slack Connect: shared with another organisation, or
			// invited to be. is_org_shared alone is the same
			// Enterprise Grid org's workspaces, so it isn't counted.
			ExtShared     bool `json:"is_ext_shared"`
			PendingShared bool `json:"is_pending_ext_shared"`
		} `json:"channels"`
	}) bool {
		for _, ch := range r.Channels {
			if ch.ID != "" {
				out[ch.ID] = conv{name: ch.Name, shared: ch.ExtShared || ch.PendingShared}
			}
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// seenGroups are the channels where user has been seen, named by their
// IDs, for when Slack won't list them, each Admin if user is a workspace
// admin.
func (c *Client) seenGroups(user string, admin bool) []feature.Group {
	c.mu.Lock()
	var out []feature.Group
	for ch, people := range c.chans {
		if people[user] && !c.left[ch] {
			out = append(out, feature.Group{ID: prefix + ch, Name: ch, Admin: admin})
		}
	}
	c.mu.Unlock()
	slices.SortFunc(out, func(a, b feature.Group) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// slackID is a Slack user, channel, team or file ID.
var slackID = regexp.MustCompile(`\b[UWCDGTBF][A-Z0-9]{8,}\b`)

// Redact replaces each name and username the bot has seen with "redacted", as a whole
// word ignoring capitals, longest first, and every Slack ID. It is for
// text the bot logs but doesn't control.
func (c *Client) Redact(s string) string {
	c.mu.Lock()
	var names []string
	for _, n := range c.people {
		names = append(names, strings.Fields(n)...)
	}
	for _, h := range c.handles {
		names = append(names, h)
	}
	c.mu.Unlock()
	slices.SortFunc(names, func(a, b string) int { return len(b) - len(a) })
	for _, n := range names {
		if len([]rune(n)) >= 2 {
			s = redactWord(s, n)
		}
	}
	return slackID.ReplaceAllString(s, "redacted")
}

// redactWord replaces each whole-word w in s, ignoring capitals.
func redactWord(s, w string) string {
	var b strings.Builder
	rs, ws := []rune(s), []rune(w)
	for i := 0; i < len(rs); {
		if i+len(ws) <= len(rs) && strings.EqualFold(string(rs[i:i+len(ws)]), w) &&
			(i == 0 || !mdstyle.WordRune(rs[i-1])) && (i+len(ws) == len(rs) || !mdstyle.WordRune(rs[i+len(ws)])) {
			b.WriteString("redacted")
			i += len(ws)
			continue
		}
		b.WriteRune(rs[i])
		i++
	}
	return b.String()
}

// Media fetches msg.Media[i] by its file ID: files.info, then a download
// with the bot token from Slack's own file host, refusing one over the
// bot's cap, waiting at most 30s.
func (c *Client) Media(ctx context.Context, msg feature.Message, i int) ([]byte, error) {
	if i < 0 || i >= len(msg.Media) || msg.Media[i].ID == "" {
		return nil, errors.New("no such media")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var r struct {
		File struct {
			URL      string `json:"url_private"`
			Download string `json:"url_private_download"`
			Size     int    `json:"size"`
		} `json:"file"`
	}
	if err := c.form(ctx, "files.info", c.token, url.Values{"file": {msg.Media[i].ID}}, &r); err != nil {
		return nil, err
	}
	if r.File.Size > img.MaxReceived {
		return nil, fmt.Errorf("file too big (%d bytes)", r.File.Size)
	}
	u, err := url.Parse(cmp.Or(r.File.Download, r.File.URL))
	base, _ := url.Parse(c.base)
	if err != nil || base == nil || u.Host != "files.slack.com" && u.Host != base.Host {
		return nil, errors.New("the file is not on Slack's file host") // never send the token elsewhere
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, c.scrub(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, errors.New("download failed") // the error quotes the URL
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download: status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, img.MaxReceived+1))
	if err != nil {
		return nil, errors.New("download failed")
	}
	if len(data) > img.MaxReceived {
		return nil, errors.New("file too big")
	}
	return data, nil
}

// sentByBot reports whether the bot sent the message, among those it sent
// lately.
func (c *Client) sentByBot(channel, ts string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sent[channel+"/"+ts]
}

// noteSent remembers a message the bot sent, at most the last 2000.
func (c *Client) noteSent(channel, ts string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := channel + "/" + ts
	c.sent[k] = true
	if c.sentQ = append(c.sentQ, k); len(c.sentQ) > 2000 {
		delete(c.sent, c.sentQ[0])
		c.sentQ = c.sentQ[1:]
	}
}

// noteThread remembers that the message ts in channel is in thread, at most
// the last 2000, for reactions, which name only the channel and ts.
func (c *Client) noteThread(channel, ts, thread string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := channel + "/" + ts
	if _, ok := c.thread[k]; ok {
		return
	}
	c.thread[k] = thread
	if c.threadQ = append(c.threadQ, k); len(c.threadQ) > 2000 {
		delete(c.thread, c.threadQ[0])
		c.threadQ = c.threadQ[1:]
	}
}

// threadOf is the thread the message ts in channel is in, if the bot
// remembers it in one, or "".
func (c *Client) threadOf(channel, ts string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.thread[channel+"/"+ts]
}

// auditChannels logs, at startup, the channels the bot is in that are
// shared with another organisation (Slack Connect), whose people can talk
// to it, each by name and ID, so whoever runs the bot sees one it was
// added to unawares; if none is, how many channels it is in. A name is
// shown as txt.LogName shows one.
func (c *Client) auditChannels(ctx context.Context) {
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	mine, err := c.conversations(wait, "")
	switch {
	case err != nil && ctx.Err() != nil: // shutting down
		return
	case code(err) == "missing_scope":
		c.channelsScope()
		return
	case err != nil:
		log.Warnf("users.conversations failed, so the channels shared with other organisations aren't listed: %v", err)
		return
	}
	type named struct{ id, name string }
	var shared []named
	for id, ch := range mine {
		if ch.shared {
			shared = append(shared, named{id, txt.LogName(ch.name)})
		}
	}
	if len(shared) == 0 {
		log.Noticef("the bot is in %d channel(s), none shared with other organisations", len(mine))
		return
	}
	slices.SortFunc(shared, func(a, b named) int { return cmp.Or(strings.Compare(a.name, b.name), strings.Compare(a.id, b.id)) })
	list := make([]string, len(shared))
	for i, ch := range shared {
		list[i] = "#" + ch.name + " (" + ch.id + ")"
	}
	log.Warnf("the bot is in %d channel(s) shared with other organisations, whose people can talk to it: %s", len(shared), strings.Join(list, ", "))
}
