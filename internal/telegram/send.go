package telegram

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/fileids"
	"github.com/robdevops/signalbot/internal/kit/img"
	"github.com/robdevops/signalbot/internal/kit/mdstyle"
)

const (
	maxChars   = 4096 // a message's limit, in UTF-16 units
	maxCaption = 1024 // a photo caption's
	maxAlbum   = 10   // the photos of an album: "must include 2-10 items"
	// maxReply caps a whole reply, so one request can't fan out into many
	// messages.
	maxReply  = 8000
	truncated = " […truncated]"
)

// previews is a text message's link_preview_options: none unless
// LINK_PREVIEWS is on.
func (c *Client) previews() map[string]any { return map[string]any{"is_disabled": !c.preview} }

// styleTypes are Telegram's entity types for the styles; code that spans
// lines is a "pre" block instead.
var styleTypes = map[mdstyle.Style]string{mdstyle.Bold: "bold", mdstyle.Italic: "italic", mdstyle.Strike: "strikethrough", mdstyle.Mono: "code", mdstyle.Spoiler: "spoiler"}

// outEntity is a MessageEntity the bot sends.
type outEntity struct {
	Type   string           `json:"type"`
	Offset int              `json:"offset"`
	Length int              `json:"length"`
	URL    string           `json:"url,omitempty"`
	User   map[string]int64 `json:"user,omitempty"`
}

// sentMsg is what a send returns: the message's ID, and the file it shows.
type sentMsg struct {
	MessageID int64     `json:"message_id"`
	Photo     []fileRef `json:"photo"` // its sizes, the largest last
	Video     *fileRef  `json:"video"`
	Animation *fileRef  `json:"animation"` // a video Telegram takes for a GIF, such as one without sound
}

// fileID is the ID of the photo, at its largest, or video m shows, or "".
func (m *sentMsg) fileID() string {
	if n := len(m.Photo); n > 0 {
		return m.Photo[n-1].FileID
	}
	return cmp.Or(m.Video, m.Animation, &fileRef{}).FileID
}

// fileRef is a file Telegram has: its file ID sends it again.
type fileRef struct {
	FileID string `json:"file_id"`
}

// Send posts a reply to chat: its Markdown as Telegram's entities, a link
// under its own text, each @Name in known (lowercased name to ID) a text
// mention, split at Telegram's limit, the pictures first with the reply as
// their caption when it fits, or a lone sticker first and the reply after
// it, as a sticker has no caption, with a video before them, captioned if
// there are none, the first message a reply to the bot's own message
// replyTo if it isn't 0 (sent anyway if that message is gone). mk's
// buttons, or in a DM its keyboard, go on the last message, which can't be
// an album, and with Silent every message is sent without a notification.
// It returns the IDs of the messages sent. A failure is logged.
func (c *Client) Send(ch feature.Chat, text string, pics []feature.Picture, known map[string]string, replyTo int64, clips *feature.Clips, mk feature.Markup) []int64 {
	sent := c.send(ch, text, pics, known, replyTo, clips, mk)
	if mk.Pin && len(sent) > 0 && c.pin(ch, sent[0]) {
		var unpinned []int64
		for _, m := range mk.Unpin {
			if c.unpin(ch, m) {
				unpinned = append(unpinned, m)
			}
		}
		if mk.Pinned != nil {
			mk.Pinned(sent[0], unpinned)
		}
	}
	return sent
}

// pin pins the bot's message msg in ch, without the "pinned a message"
// notice, and reports whether it did; a failure, such as the bot not being
// allowed to pin there, is only logged: the message is there anyway.
func (c *Client) pin(ch feature.Chat, msg int64) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := c.call(ctx, "pinChatMessage", map[string]any{"chat_id": c.dest(ch).chat, "message_id": msg, "disable_notification": true}, nil)
	if err != nil {
		log.Warnf("couldn't pin a post (the bot needs the right to pin messages there): %v", err)
	}
	return err == nil
}

// unpin unpins the bot's earlier message msg in ch, and reports whether it
// is unpinned now: also where it was already, or was deleted; another
// failure is logged.
func (c *Client) unpin(ch feature.Chat, msg int64) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := c.call(ctx, "unpinChatMessage", map[string]any{"chat_id": c.dest(ch).chat, "message_id": msg}, nil)
	switch {
	case err == nil, strings.Contains(strings.ToLower(err.Error()), "not found"), strings.Contains(strings.ToLower(err.Error()), "not pinned"):
		return true
	}
	log.Warnf("couldn't unpin an earlier post, so it is tried again next time: %v", err)
	return false
}

// partTimeout is how long the text of a post has to go, and each picture,
// sticker or clip before it, but a video, which has feature.VideoTimeout;
// each its own, so a slow one takes none of the text's. Tests shorten it.
var partTimeout = time.Minute

// send is Send without the pin.
func (c *Client) send(ch feature.Chat, text string, pics []feature.Picture, known map[string]string, replyTo int64, clips *feature.Clips, mk feature.Markup) (sent []int64) {
	audio, video := clips.Both()
	if n := utf8.RuneCountInString(text); n > maxReply {
		log.Warnf("reply truncated from %d chars", n)
	}
	t := mdstyle.Parse(text, true)
	if sp := mdstyle.FindAt(t.Runes, map[string]string{c.usernameOf(): "", c.botName(): ""}); len(sp) > 0 && strings.TrimSpace(string(t.Runes[:sp[0].Start])) == "" {
		t = t.Slice(sp[0].End, len(t.Runes)) // a leading echo of how the bot was addressed
	}
	t = t.Trim()
	if len(t.Runes) > maxReply {
		t = t.Slice(0, maxReply-utf8.RuneCountInString(truncated))
		t.Add([]rune(truncated), 0)
	}
	note := func(msgID int64) { // only the first message sent replies
		sent, replyTo = append(sent, msgID), 0
		c.noteSent(ch, c.dest(ch).chat, msgID) // at a group's new ID, if the send found it moved
	}
	// later is a send that failed as Telegram can't be reached or says to
	// wait, or a text it didn't answer: the whole post is one to send again,
	// whatever went before it (Clips.Later).
	later := func(err error, upload bool) bool {
		if err == nil || !clips.Later(kind(err), upload, c.Up) {
			return false
		}
		log.Warnf("a post waits: %v", err)
		return true
	}
	if video != nil {
		var caption *mdstyle.Text
		if u := mdstyle.UTF16At(t.Runes); len(pics) == 0 && u[len(t.Runes)] <= maxCaption && len(t.Runes) > 0 {
			c := t
			caption = &c
		}
		var last any // the markup, if nothing follows the video
		if len(pics) == 0 && len(audio) == 0 && (caption != nil || len(t.Runes) == 0) {
			last = markup(ch, mk)
		}
		id, err := c.sendVideo(ch, video.Data, caption, known, replyTo, mk.Silent, last)
		if later(err, true) {
			return nil
		}
		if err != nil {
			log.Warnf("a post goes without its video: %v", err)
		} else {
			note(id)
			if caption != nil {
				t = mdstyle.Text{}
			}
		}
	}
	asSticker := false
	if len(pics) == 1 && pics[0].Sticker != nil {
		var last any // the markup, if nothing follows the sticker
		if len(t.Runes) == 0 && len(audio) == 0 {
			last = markup(ch, mk)
		}
		var id int64
		var err error
		if id, asSticker, err = c.sendSticker(ch, pics[0].Sticker, replyTo, mk.Silent, last); later(err, true) {
			return nil
		}
		if id != 0 {
			note(id)
		}
	}
	if len(pics) > 0 && !asSticker {
		var caption *mdstyle.Text
		if len(pics) > 1 && markup(ch, mk) != nil && !mk.KeyboardIfStale {
			// An album takes no markup: it goes with the text, after it.
			if len(t.Runes) == 0 {
				t.Add([]rune("·"), 0)
			}
		} else if u := mdstyle.UTF16At(t.Runes); u[len(t.Runes)] <= maxCaption && len(t.Runes) > 0 {
			c := t
			caption = &c
		}
		var last any // the markup, if nothing follows the photo
		if (caption != nil || len(t.Runes) == 0) && len(audio) == 0 {
			last = markup(ch, mk)
		}
		ids, err := c.sendPhotos(ch, pics, caption, known, replyTo, mk.Silent, last)
		if later(err, true) {
			return nil
		}
		if err != nil {
			log.Errorf("send failed: pictures: %v", err) // the text still goes
			// The video before them left the markup to them: it goes alone.
			if last != nil && len(t.Runes) == 0 && !mk.KeyboardIfStale && len(sent) > 0 {
				t.Add([]rune("·"), 0)
			}
		} else if caption != nil {
			t = mdstyle.Text{}
		}
		for _, i := range ids {
			note(i)
		}
	}
	if len(audio) > 0 { // a voice message: it shows no title or performer
		var last any // the markup, if no text follows the clip
		if len(t.Runes) == 0 {
			last = markup(ch, mk)
		}
		ctx, cancel := context.WithTimeout(context.Background(), partTimeout)
		id, err := c.sendFile(ctx, ch, "voice", audio, nil, replyTo, mk.Silent, last)
		cancel()
		if later(err, true) {
			return nil
		}
		if err != nil {
			log.Errorf("send failed: audio: %v", err) // the text still goes
			// What went before left the markup to the clip: it goes alone.
			if last != nil && !mk.KeyboardIfStale && len(sent) > 0 {
				t.Add([]rune("·"), 0)
			}
		} else {
			note(id)
		}
	}
	parts := mdstyle.Split(t, maxChars)
	if len(parts) == 0 && len(pics) == 0 && len(audio) == 0 && video == nil {
		log.Warnf("empty reply, nothing sent")
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), partTimeout) // from now: what went before took its own
	defer cancel()
	for i, p := range parts {
		var m sentMsg
		d := c.dest(ch)
		params := d.params(map[string]any{"text": string(p.Runes), "entities": entities(p, known), "link_preview_options": c.previews()})
		if replyTo != 0 {
			params["reply_parameters"] = replyParams(replyTo)
		}
		if mk.Silent {
			params["disable_notification"] = true
		}
		if rm := markup(ch, mk); rm != nil && i == len(parts)-1 {
			params["reply_markup"] = rm
		}
		send := func() error { return c.call(ctx, "sendMessage", params, &m) }
		move := func(to string) { params["chat_id"] = to }
		err := c.sending(ctx, d.chat, move, send)
		if refusedEntities(err) {
			delete(params, "entities") // Telegram refused them: the text alone
			err = c.sending(ctx, d.chat, move, send)
		}
		if later(err, false) {
			log.Errorf("send failed: %v", err)
			return nil
		}
		if err != nil {
			log.Errorf("send failed: %v", err)
			return sent
		}
		note(m.MessageID)
	}
	return sent
}

// markup is mk as Telegram's reply_markup: its buttons as an inline
// keyboard, or in a DM its keyboard as a persistent reply keyboard, or that
// keyboard taken away; nil for none.
func markup(ch feature.Chat, mk feature.Markup) any {
	switch {
	case len(mk.Buttons) > 0:
		return inlineKeyboard(mk.Buttons)
	case ch.GroupID != "":
	case len(mk.Keyboard) > 0:
		rows := make([][]map[string]string, len(mk.Keyboard))
		for i, row := range mk.Keyboard {
			for _, k := range row {
				rows[i] = append(rows[i], map[string]string{"text": k.Label})
			}
		}
		return map[string]any{"keyboard": rows, "resize_keyboard": true, "is_persistent": true}
	case mk.NoKeyboard:
		return map[string]bool{"remove_keyboard": true}
	}
	return nil
}

// inlineKeyboard is buttons as Telegram's InlineKeyboardMarkup, each
// button's Data its callback_data, and a highlighted one in the "primary"
// style (blue).
func inlineKeyboard(buttons [][]feature.Button) map[string]any {
	rows := make([][]map[string]string, len(buttons))
	for i, row := range buttons {
		for _, b := range row {
			btn := map[string]string{"text": b.Label, "callback_data": b.Data}
			switch b.Style {
			case "success", "danger":
				btn["style"] = b.Style
			default:
				if b.Highlight {
					btn["style"] = "primary"
				}
			}
			rows[i] = append(rows[i], btn)
		}
	}
	return map[string]any{"inline_keyboard": rows}
}

// replyParams are Telegram's reply_parameters for a reply to the message
// id in the same chat, sent without the reply if that message is gone.
func replyParams(id int64) map[string]any {
	return map[string]any{"message_id": id, "allow_sending_without_reply": true}
}

// refusedEntities reports whether err is Telegram refusing a message's
// entities, so it can go without them.
func refusedEntities(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Code == 400 && strings.Contains(strings.ToLower(ae.Desc), "entit")
}

// dest is where a chat's messages go: its chat_id, and in a forum
// supergroup the topic, message_thread_id.
type dest struct {
	chat   string
	thread int64
}

// dest is ch's destination: a DM's user, or a group's ID, with its topic
// after a slash if it has one, at its new ID if it became a supergroup.
func (c *Client) dest(ch feature.Chat) dest {
	if ch.GroupID == "" {
		return dest{chat: ch.User}
	}
	base, topic, _ := strings.Cut(ch.GroupID, "/")
	n, _ := strconv.ParseInt(topic, 10, 64)
	c.mu.Lock()
	if to, ok := c.moved[base]; ok {
		base = to
	}
	c.mu.Unlock()
	return dest{chat: base, thread: n}
}

// params is p with the destination's chat_id and topic.
func (d dest) params(p map[string]any) map[string]any {
	p["chat_id"] = d.chat
	if d.thread != 0 {
		p["message_thread_id"] = d.thread
	}
	return p
}

// fields is f, a multipart form's, with the destination's chat_id and topic.
func (d dest) fields(f map[string]string) map[string]string {
	f["chat_id"] = d.chat
	if d.thread != 0 {
		f["message_thread_id"] = strconv.FormatInt(d.thread, 10)
	}
	return f
}

// chatID is ch's Telegram chat, without a topic: message IDs are unique
// within it.
func chatID(ch feature.Chat) string {
	if ch.GroupID != "" {
		base, _, _ := strings.Cut(ch.GroupID, "/")
		return base
	}
	return ch.User
}

// entities are t's styles, links and mentions of known names as Telegram's
// entities, in UTF-16 units.
func entities(t mdstyle.Text, known map[string]string) []outEntity {
	u := mdstyle.UTF16At(t.Runes)
	var out []outEntity
	for _, r := range t.Runs() {
		typ := styleTypes[r.Style]
		if r.Style == mdstyle.Mono && strings.ContainsRune(string(utf16Slice(t.Runes, u, r.Start, r.Len)), '\n') {
			typ = "pre"
		}
		out = append(out, outEntity{Type: typ, Offset: r.Start, Length: r.Len})
	}
	for _, l := range t.Links {
		out = append(out, outEntity{Type: "text_link", Offset: u[l.Start], Length: u[l.End] - u[l.Start], URL: l.URL})
	}
	for _, s := range mdstyle.FindAt(t.Runes, known) {
		if n, err := strconv.ParseInt(s.ID, 10, 64); err == nil && n > 0 {
			out = append(out, outEntity{Type: "text_mention", Offset: u[s.Start], Length: u[s.End] - u[s.Start], User: map[string]int64{"id": n}})
		}
	}
	return out
}

// utf16Slice is the runes of rs covering UTF-16 units [start, start+n).
func utf16Slice(rs []rune, u []int, start, n int) []rune {
	i, j := 0, 0
	for i < len(rs) && u[i] < start {
		i++
	}
	for j = i; j < len(rs) && u[j] < start+n; j++ {
	}
	return rs[i:j]
}

// sendPhotos sends pics, one as a photo or several as an album, with
// caption on the first, without its entities if Telegram refuses them, as
// a reply to replyTo if it isn't 0, without a notification if silent, and
// with rm as one photo's reply_markup if not nil (an album takes none), and
// returns the IDs of the messages sent.
func (c *Client) sendPhotos(ch feature.Chat, pics []feature.Picture, caption *mdstyle.Text, known map[string]string, replyTo int64, silent bool, rm any) ([]int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), partTimeout)
	defer cancel()
	pics = pics[:min(len(pics), maxAlbum)]
	ents := []outEntity{}
	if caption != nil {
		ents = append(ents, entities(*caption, known)...)
	}
	extra := map[string]string{}
	if silent {
		extra["disable_notification"] = "true"
	}
	if rm != nil && len(pics) == 1 {
		j, _ := json.Marshal(rm)
		extra["reply_markup"] = string(j)
	}
	send := func() ([]int64, error) {
		ids, byID, err := c.sendPhotosOnce(ctx, ch, pics, true, caption, ents, replyTo, extra)
		if byID && refusedID(err) {
			log.Debugf("photos are uploaded again: a file ID was refused: %v", err)
			ids, _, err = c.sendPhotosOnce(ctx, ch, pics, false, caption, ents, replyTo, extra)
		}
		return ids, err
	}
	ids, err := send()
	if caption != nil && len(ents) > 0 && refusedEntities(err) {
		ents = []outEntity{}
		ids, err = send()
	}
	return ids, err
}

// sendPhotosOnce is one try of sendPhotos. With known, the photos whose
// file IDs are remembered go by them, and byID says whether any did; the
// others are uploaded, and their IDs remembered.
func (c *Client) sendPhotosOnce(ctx context.Context, ch feature.Chat, pics []feature.Picture, known bool, caption *mdstyle.Text, ents []outEntity, replyTo int64, extra map[string]string) (ids []int64, byID bool, err error) {
	keys, refs, files := make([]fileids.Key, len(pics)), make([]string, len(pics)), map[string][]byte{}
	for i, p := range pics {
		if keys[i] = fileids.KeyOf(p.Data); known {
			refs[i] = c.files.Get(keys[i])
		}
		if refs[i] != "" {
			byID = true
			continue
		}
		name := "p" + strconv.Itoa(i)
		refs[i], files[name] = "attach://"+name, p.Data
	}
	text := ""
	if caption != nil {
		text = string(caption.Runes)
	}
	ej, _ := json.Marshal(ents)
	d := c.dest(ch)
	var fields map[string]string
	var out any
	album := make([]sentMsg, 1)
	method := "sendPhoto"
	if len(pics) == 1 {
		fields, out = d.fields(map[string]string{"photo": refs[0], "caption": text, "caption_entities": string(ej)}), &album[0]
	} else {
		media := make([]map[string]any, len(pics))
		for i := range pics {
			media[i] = map[string]any{"type": "photo", "media": refs[i]}
		}
		if caption != nil {
			media[0]["caption"], media[0]["caption_entities"] = text, json.RawMessage(ej)
		}
		mj, _ := json.Marshal(media)
		method, fields, out = "sendMediaGroup", d.fields(map[string]string{"media": string(mj)}), &album
	}
	if replyTo != 0 {
		rj, _ := json.Marshal(replyParams(replyTo))
		fields["reply_parameters"] = string(rj)
	}
	maps.Copy(fields, extra)
	err = c.uploading(ctx, d.chat, func(to string) { fields["chat_id"] = to }, func() error { return c.upload(ctx, method, fields, files, out) })
	if err != nil {
		return nil, byID, err
	}
	for i, m := range album {
		ids = append(ids, m.MessageID)
		if len(album) == len(pics) {
			c.files.Put(keys[i], m.fileID())
		}
	}
	return ids, byID, nil
}

// sendSticker sends pic as a sticker, as sendFile does, and returns its
// message ID, or 0 if the send failed, which is logged; ok is false if pic
// is to go as a photo instead: it can't be made a sticker, or Telegram
// refused it, as in a group that allows none. err is why a send failed
// that Telegram didn't answer, or told to wait.
func (c *Client) sendSticker(ch feature.Chat, pic []byte, replyTo int64, silent bool, rm any) (id int64, ok bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), partTimeout)
	defer cancel()
	data, err := img.Sticker(pic)
	if err == nil {
		id, err = c.sendFile(ctx, ch, "sticker", data, nil, replyTo, silent, rm)
		if _, refused := errors.AsType[*apiError](err); err != nil && (!refused || unanswered(err)) {
			log.Errorf("send failed: sticker: %v", err) // it may have gone, so no photo follows
			return 0, true, err
		}
	}
	if err != nil {
		log.Warnf("a sticker goes as a photo instead: %v", err)
		if kind(err) != feature.Down {
			err = nil
		}
		return 0, false, err
	}
	return id, true, nil
}

// sendVideo sends data, an MP4, as a video that plays while it loads, with
// caption, without its entities if Telegram refuses them, and the rest as
// sendFile takes it, and returns its message ID.
func (c *Client) sendVideo(ch feature.Chat, data []byte, caption *mdstyle.Text, known map[string]string, replyTo int64, silent bool, rm any) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), feature.VideoTimeout)
	defer cancel()
	more := map[string]string{"supports_streaming": "true"}
	if caption != nil {
		more["caption"] = string(caption.Runes)
		if ents := entities(*caption, known); len(ents) > 0 {
			j, _ := json.Marshal(ents)
			more["caption_entities"] = string(j)
		}
	}
	id, err := c.sendFile(ctx, ch, "video", data, more, replyTo, silent, rm)
	if more["caption_entities"] != "" && refusedEntities(err) {
		delete(more, "caption_entities")
		id, err = c.sendFile(ctx, ch, "video", data, more, replyTo, silent, rm)
	}
	return id, err
}

// putFile has put send the photo or video data: by the file ID Telegram gave
// it when it was last uploaded, if that is remembered, so its bytes don't go
// again; else, or if Telegram refuses that ID, by uploading it (id ""), and
// the new ID is remembered. put decodes Telegram's answer into m; putFile
// returns its message ID.
func (c *Client) putFile(data []byte, put func(id string, m *sentMsg) error) (int64, error) {
	key := fileids.KeyOf(data)
	var m sentMsg
	if id := c.files.Get(key); id != "" {
		err := put(id, &m)
		if !refusedID(err) {
			return m.MessageID, err
		}
		log.Debugf("a file is uploaded again: its file ID was refused: %v", err)
	}
	if err := put("", &m); err != nil {
		return 0, err
	}
	c.files.Put(key, m.fileID())
	return m.MessageID, nil
}

// refusedID reports whether err, of a send or an edit by file ID, may be
// Telegram refusing the ID.
func refusedID(err error) bool {
	return refused(err) && !notModified(err) && !refusedEntities(err)
}

// sendFile sends data as kind: "voice", an MP3 clip as a voice message,
// which plays in the chat and shows no title or performer, "video", an
// MP4, or "sticker", a WebP, with more as further fields; without a
// notification if silent and with rm as its reply_markup if not nil. It
// returns its message ID.
func (c *Client) sendFile(ctx context.Context, ch feature.Chat, kind string, data []byte, more map[string]string, replyTo int64, silent bool, rm any) (int64, error) {
	d := c.dest(ch)
	fields := d.fields(map[string]string{})
	maps.Copy(fields, more)
	if replyTo != 0 {
		rj, _ := json.Marshal(replyParams(replyTo))
		fields["reply_parameters"] = string(rj)
	}
	if silent {
		fields["disable_notification"] = "true"
	}
	if rm != nil {
		j, _ := json.Marshal(rm)
		fields["reply_markup"] = string(j)
	}
	method := map[string]string{"voice": "sendVoice", "video": "sendVideo", "sticker": "sendSticker"}[kind]
	put := func(files map[string][]byte, m *sentMsg) error {
		return c.uploading(ctx, d.chat, func(to string) { fields["chat_id"] = to }, func() error {
			return c.upload(ctx, method, fields, files, m)
		})
	}
	if kind == "video" {
		return c.putFile(data, func(id string, m *sentMsg) error {
			if id != "" {
				fields[kind] = id
				return put(nil, m)
			}
			delete(fields, kind) // one refused
			return put(map[string][]byte{kind: data}, m)
		})
	}
	var m sentMsg
	err := put(map[string][]byte{kind: data}, &m)
	return m.MessageID, err
}

// React puts emoji on msg, as a reaction from the bot: by its message ID,
// which the bot's own messages have too, and says whether it went on, or
// Telegram refused the emoji. Telegram allows only some emoji as
// reactions; one it refuses (REACTION_INVALID) sends nothing, and the
// caller decides what to do. Telegram names each one it allows without
// the emoji variation selector (❤, ✍, 🕊) and takes no other spelling, so
// U+FE0F is left out: ✍️ goes on as ✍. A 429 or a group that became a
// supergroup is retried as a send is; any other failure is logged.
func (c *Client) React(ch feature.Chat, msg feature.Message, emoji string) (on, refused bool) {
	emoji = strings.ReplaceAll(emoji, "\uFE0F", "")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d := c.dest(ch)
	fields := map[string]any{"chat_id": d.chat, "message_id": msg.Timestamp,
		"reaction": []map[string]string{{"type": "emoji", "emoji": emoji}}}
	err := c.sending(ctx, d.chat, func(to string) { fields["chat_id"] = to }, func() error {
		return c.call(ctx, "setMessageReaction", fields, nil)
	})
	var ae *apiError
	switch {
	case err == nil:
		return true, false
	case errors.As(err, &ae) && ae.Code == 400 && strings.Contains(ae.Desc, "REACTION_INVALID"):
		log.Debugf("reaction refused: Telegram doesn't allow that emoji as one")
		return false, true
	default:
		log.Errorf("reaction failed: %v", err)
	}
	return false, false
}

// Typing shows the bot typing in chat until stop is called; Telegram's
// lasts 5s, so it is renewed.
func (c *Client) Typing(ch feature.Chat) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	send := func() {
		tctx, tcancel := context.WithTimeout(ctx, 10*time.Second)
		defer tcancel()
		if err := c.call(tctx, "sendChatAction", c.dest(ch).params(map[string]any{"action": "typing"}), nil); err != nil && ctx.Err() == nil {
			log.Debugf("typing failed: %v", err)
		}
	}
	go func() {
		send()
		tick := time.NewTicker(c.typing)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				send()
			}
		}
	}()
	return cancel
}

// Media fetches msg.Media[i] by its file ID: getFile, then a download,
// refusing one over the bot's cap, waiting at most 30s.
func (c *Client) Media(ctx context.Context, msg feature.Message, i int) ([]byte, error) {
	if i < 0 || i >= len(msg.Media) || msg.Media[i].ID == "" {
		return nil, errors.New("no such media")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var f struct {
		FilePath string `json:"file_path"`
		FileSize int    `json:"file_size"`
	}
	if err := c.call(ctx, "getFile", map[string]string{"file_id": msg.Media[i].ID}, &f); err != nil {
		return nil, err
	}
	if f.FilePath == "" || f.FileSize > img.MaxReceived {
		return nil, fmt.Errorf("file too big or gone (%d bytes)", f.FileSize)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/file/bot"+c.token+"/"+f.FilePath, nil)
	if err != nil {
		return nil, c.scrub(err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.scrub(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download: status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, img.MaxReceived+1))
	if err != nil {
		return nil, c.scrub(err)
	}
	if len(data) > img.MaxReceived {
		return nil, errors.New("file too big")
	}
	return data, nil
}
