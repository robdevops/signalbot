package signal

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/mdstyle"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

const (
	// maxReply caps a reply. Past 2,000 bytes, signal-cli sends the rest as
	// a long-text attachment, as Signal's apps do, shown behind "Read more",
	// so a reply is always one message.
	maxReply  = 8000
	truncated = " […truncated]"
)

// Prompt is Signal's line in the system prompt.
func (c *Client) Prompt() string {
	return "This is a Signal chat. Past about 2000 characters, a message shows only its start until the reader taps Read more, so put the answer first."
}

// Send posts text to chat as one message, as prepare makes it, with each
// @Name in known (lowercased name to ID), and in a group the bot's own
// @name, made a real mention, and with the images, each named after its
// Name or else image_<local time>, quoting the bot's own message sent at
// replyTo if it isn't 0. A failure is logged, as is a message signal-cli
// says it could not deliver. A lone picture whose sticker pack is known
// goes as its sticker, the text a message of its own after
// it (see stickers). A video goes in the message with the text and the
// images; if that fails, they go again without it, and then the text without them. Signal shows none of mk: no buttons, no
// keyboard, and no silent send.
func (c *Client) Send(chat feature.Chat, text string, pics []feature.Picture, known map[string]string, replyTo int64, clips *feature.Clips, mk feature.Markup) (sent []int64) {
	audio, video := clips.Both()
	if n := utf8.RuneCountInString(text); n > maxReply {
		log.Warnf("reply truncated from %d chars", n)
	}
	// later is a send that failed as Signal couldn't be reached, or a text
	// signal-cli didn't answer: the whole post is one to send again
	// (Clips.Later). Something bigger that signal-cli was too slow with may
	// have gone, and may always be too slow, so it is left off, and so is a
	// text once something went before it, unless signal-cli is gone. An upload
	// whose connection failed may be all that fails, as Signal takes those
	// at another host: what is left of the post (more) goes without it, and
	// says whether Signal is reached, as what already went did. With neither
	// the post waits, as there is no telling.
	later := func(err error, upload, more bool) bool {
		if err == nil || upload && errors.Is(err, context.DeadlineExceeded) {
			return false
		}
		if r, ok := errors.AsType[*refusal](err); ok && r.conn && upload && (more || len(sent) > 0) {
			return false
		}
		return clips.Later(kind(err), upload || len(sent) > 0, c.Up)
	}
	var attachments []string
	var kept []attachment // for a reply that quotes them: signal-cli would give it thumbnails
	stamp := time.Now().Format("20060102-150405")
	for i, p := range pics { // with the extension their type gives
		name := fileName(p.Name)
		if name == "" {
			name = "image_" + stamp
		}
		if i > 0 {
			name += fmt.Sprintf("_%d", i+1)
		}
		mime := http.DetectContentType(p.Data)
		attachments = append(attachments, fmt.Sprintf("data:%s;filename=%s.%s;base64,%s",
			mime, name, strings.TrimPrefix(mime, "image/"), base64.StdEncoding.EncodeToString(p.Data)))
		kept = append(kept, attachment{ContentType: mime, Filename: name + "." + strings.TrimPrefix(mime, "image/"), Size: len(p.Data), data: p.Data})
	}
	msg, ok := prepare(text, c.BotName(), mk.LinkTexts)
	known = c.withSelf(chat, known)
	if len(pics) == 1 && pics[0].Sticker != nil && pics[0].Pack != nil && len(audio) == 0 {
		ts, went, err := c.sendSticker(chat, *pics[0].Pack, replyTo)
		if later(err, true, true) { // (it goes as a picture then)
			return nil
		}
		if went { // a sticker has no caption: the text follows
			if ts != 0 {
				sent = append(sent, ts)
				c.keepSent(chat, ts, kept)
			}
			if !ok && video == nil {
				return sent
			}
			attachments, kept, replyTo = nil, nil, 0
		}
	}
	if !ok && len(attachments) == 0 && len(audio) == 0 && video == nil {
		log.Warnf("empty reply, nothing sent")
		return nil
	}
	if len(audio) > 0 { // a voice note of its own, first, as Signal's apps send one; named plainly, so the file gives nothing away
		ext, mime := feature.AudioType(audio)
		clip := []string{"data:" + mime + ";filename=clip." + ext + ";base64," + base64.StdEncoding.EncodeToString(audio)}
		ts, err := c.postVoice(chat, clip, replyTo)
		if err != nil {
			log.Errorf("send failed: a sound clip: %v", err)
			if later(err, true, ok || len(attachments) > 0 || video != nil) {
				return nil
			}
		} else {
			if ts != 0 {
				sent = append(sent, ts)
			}
			replyTo = 0
		}
		if !ok && len(attachments) == 0 && video == nil {
			return sent
		}
	}
	body := string(msg.Runes)
	post := func(attachments []string) (int64, error) {
		return c.send(chat, body, mentions(body, known), textStyles(msg), attachments, replyTo)
	}
	// What fails goes again without its video, then without its pictures.
	var with [][]string
	if video != nil {
		with = append(with, append(slices.Clip(attachments), videoURI(video)))
	}
	if len(attachments) > 0 {
		with = append(with, attachments)
	}
	if ok {
		with = append(with, nil)
	}
	var ts int64
	var err error
	for i, files := range with {
		if ts, err = post(files); err == nil {
			if len(files) < len(attachments) {
				kept = nil
			}
			break
		}
		if i == len(with)-1 {
			log.Errorf("send failed: %v", err)
		}
		if later(err, len(files) > 0, i < len(with)-1) {
			return nil
		}
		if i == len(with)-1 {
			return sent
		}
		what := "pictures"
		if i == 0 && video != nil {
			what = "video"
		}
		log.Warnf("a post goes without its %s: %v", what, err)
	}
	if ts != 0 {
		sent = append(sent, ts)
		c.keepSent(chat, ts, kept)
	}
	return sent
}

// videoURI is v as signal-cli takes an attachment, a data URI, built in one
// piece, as v may be large.
func videoURI(v *feature.Video) string {
	head := videoType + ";filename=" + cmp.Or(fileName(v.Name), "video") + ".mp4;base64,"
	var b strings.Builder
	b.Grow(len(head) + base64.StdEncoding.EncodedLen(len(v.Data)))
	b.WriteString(head)
	enc := base64.NewEncoder(base64.StdEncoding, &b)
	enc.Write(v.Data)
	enc.Close()
	return b.String()
}

// videoType starts a video's data URI.
const videoType = "data:video/mp4"

// keepSent holds on to the pictures of the bot's own message sent at ts,
// for a reply that quotes it.
func (c *Client) keepSent(chat feature.Chat, ts int64, kept []attachment) {
	self := c.self()
	if self == "" || len(kept) == 0 {
		return
	}
	for i := range kept {
		kept[i].ID = fmt.Sprintf("%s%d:%d", sentPrefix, ts, i)
	}
	c.recent.add(chat.Key(), self, ts, kept)
}

// Buttons reports that Signal shows no Markup.
func (c *Client) Caps() feature.Caps {
	return feature.Caps{Edit: true, EditLimit: maxEdits, EditWindow: editWindow, Styles: feature.AllStyles,
		StickerPacks: true, Video: feature.MaxVideo, Pictures: maxPictures, SetTimer: true}
}

// maxPictures is the most attachments Signal's apps put in a message
// (Desktop's composer, iOS's maxAllowedVisualMedia).
const maxPictures = 32

// Signal's apps show at most maxEdits edits of a message, and only within
// editWindow of its sending.
const (
	maxEdits   = 10
	editWindow = 24 * time.Hour
)

// Edit replaces the text of the bot's own message sent at sent, as Signal's
// apps edit one, keeping its timestamp; one that fails says why
// (clips' Why); with pics, which an edit can't
// change, they and the text are sent as a new message instead. mk is left
// off, as Send leaves it.
func (c *Client) Edit(chat feature.Chat, sent int64, text string, pics []feature.Picture, known map[string]string, clips *feature.Clips, mk feature.Markup) []int64 {
	if len(pics) > 0 {
		return c.Send(chat, text, pics, known, 0, clips.Asking(), mk)
	}
	msg, ok := prepare(text, c.BotName(), mk.LinkTexts)
	if !ok {
		log.Warnf("empty edit, nothing sent")
		return nil
	}
	known = c.withSelf(chat, known)
	body := string(msg.Runes)
	if _, err := c.post(chat, body, mentions(body, known), textStyles(msg), nil, 0, sent); err != nil {
		log.Errorf("edit failed: %v", err)
		clips.Failed(kind(err).Settled(c.Up))
		return nil
	}
	return []int64{sent}
}

// withSelf is known with, in a group, the bot's own name for its account,
// so "@" and its name mentions it.
func (c *Client) withSelf(chat feature.Chat, known map[string]string) map[string]string {
	if id := c.self(); id != "" && chat.GroupID != "" {
		k := maps.Clone(known)
		if k == nil {
			k = map[string]string{}
		}
		k[txt.SafeName(c.BotName())] = id
		return k
	}
	return known
}

// fileName is name made safe as a file name in a data URI: characters that
// file systems or the URI reserve are dropped, spaces are collapsed, and it is
// cut to 80 characters.
func fileName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f || strings.ContainsRune(`/\:*?"<>|;,`, r) {
			return -1
		}
		return r
	}, name)
	r := []rune(strings.Join(strings.Fields(name), " "))
	return strings.TrimSpace(string(r[:min(len(r), 80)]))
}

// send posts one message and returns its timestamp, which names it on
// Signal (for a delete from a linked device), waiting up to a minute for
// signal-cli; a recipient it wasn't delivered to is logged. With quote, it
// replies to the bot's own message sent then: a quote names its message by
// author and timestamp alone, and signal-cli sends it whether or not it
// still has the message, so a recipient whose app doesn't shows the quote
// as not found, and the reply still goes.
func (c *Client) send(chat feature.Chat, text string, mentions, styles, attachments []string, quote int64) (int64, error) {
	return c.post(chat, text, mentions, styles, attachments, quote, 0)
}

// post is send, and with edit an edit of the bot's own message sent then
// (signal-cli's editTimestamp).
func (c *Client) post(chat feature.Chat, text string, mentions, styles, attachments []string, quote, edit int64) (int64, error) {
	return c.postWith(chat, text, mentions, styles, attachments, quote, edit, false)
}

// postVoice sends attachments, an audio clip, as a voice note
// (signal-cli's voiceNote), which Signal's apps play inline as one they
// recorded, with no text, quoting the bot's own message sent at quote if
// it isn't 0.
func (c *Client) postVoice(chat feature.Chat, attachments []string, quote int64) (int64, error) {
	return c.postWith(chat, "", nil, nil, attachments, quote, 0, true)
}

// postSticker sends the sticker called name, "packID:number", of a pack
// signal-cli knows, quoting the bot's own message sent at quote if it isn't 0.
func (c *Client) postSticker(chat feature.Chat, name string, quote int64) (int64, error) {
	p := target(chat)
	p["sticker"] = name
	return c.postParams(p, quote, sendTimeout)
}

func (c *Client) postWith(chat feature.Chat, text string, mentions, styles, attachments []string, quote, edit int64, voice bool) (int64, error) {
	p := target(chat)
	p["message"] = text
	if voice {
		p["voiceNote"] = true
	}
	if edit != 0 {
		p["editTimestamp"] = edit
	}
	if len(mentions) > 0 {
		p["mention"] = mentions
	}
	if len(styles) > 0 {
		p["textStyle"] = styles
	}
	if len(attachments) > 0 {
		p["attachments"] = attachments
	}
	wait := sendTimeout
	if len(attachments) > feature.MaxPictures || slices.ContainsFunc(attachments, func(a string) bool { return strings.HasPrefix(a, videoType) }) {
		wait = max(wait, videoTimeout)
	}
	return c.postParams(p, quote, wait)
}

// postParams is a send request of p, quoting as post says, waiting up to
// wait for signal-cli's answer.
func (c *Client) postParams(p map[string]any, quote int64, wait time.Duration) (int64, error) {
	if self := c.self(); quote != 0 && self != "" {
		p["quoteTimestamp"], p["quoteAuthor"] = quote, self
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	var r struct {
		Timestamp int64 `json:"timestamp"`
		results
	}
	if err := c.call(ctx, "send", p, &r); err != nil {
		if kind(err) == feature.Down {
			c.awayAt.Store(time.Now().UnixNano())
		} else if kind(err) == feature.Refused { // whatever an upload before it said
			c.awayAt.Store(0)
		}
		return 0, err
	}
	c.awayAt.Store(0)
	for _, res := range r.Results {
		if res.Type != "" && res.Type != "SUCCESS" {
			log.Warnf("signal-cli send not delivered: %s", txt.SafeName(res.Type))
		}
	}
	return r.Timestamp, nil
}

// sendTimeout bounds one send: signal-cli answers once the message is out,
// which takes longer with attachments.
var sendTimeout = time.Minute

// videoTimeout is sendTimeout with a video, or a gallery's many pictures; tests shorten both.
var videoTimeout = feature.VideoTimeout

// React puts emoji on msg, as a reaction from the bot. The bot's own
// message is its account's, so not until signal-cli says which that is.
// It says whether the reaction was sent; Signal takes any emoji, so none
// is refused, and a failure is logged.
func (c *Client) React(chat feature.Chat, msg feature.Message, emoji string) (on, refused bool) {
	author := msg.Sender
	if msg.Bot {
		if author = c.self(); author == "" {
			log.Errorf("reaction failed: the bot's account isn't known yet")
			return false, false
		}
	}
	p := target(chat)
	p["emoji"], p["targetAuthor"], p["targetTimestamp"] = emoji, author, msg.Timestamp
	if err := c.write(c.nextID.Add(1), "sendReaction", p); err != nil {
		log.Errorf("reaction failed: %v", err)
		return false, false
	}
	return true, false
}

// SetTimer turns on a DM's disappearing-messages timer, unless one is on:
// signal-cli keeps it with the contact, tells the other side, and sends
// the bot's messages with it from then on.
func (c *Client) SetTimer(ctx context.Context, chat feature.Chat, d time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	var cs []struct {
		Timer int `json:"messageExpirationTime"`
	}
	if err := c.call(ctx, "listContacts", map[string]any{"recipient": []string{chat.User}, "allRecipients": true}, &cs); err != nil {
		log.Warnf("listContacts failed: %v", err)
		return false
	}
	for _, k := range cs {
		if k.Timer != 0 {
			return false
		}
	}
	if err := c.call(ctx, "updateContact", map[string]any{"recipient": chat.User, "expiration": int64(d.Seconds())}, &json.RawMessage{}); err != nil {
		log.Warnf("updateContact failed: %v", err)
		return false
	}
	return true
}

func target(chat feature.Chat) map[string]any {
	if chat.GroupID != "" {
		return map[string]any{"groupId": chat.GroupID}
	}
	return map[string]any{"recipient": []string{chat.User}}
}

// Typing shows the bot typing in chat until stop is called, which says it
// stopped.
func (c *Client) Typing(chat feature.Chat) (stop func()) {
	done := make(chan struct{})
	send := func() { _ = c.write(c.nextID.Add(1), "sendTyping", target(chat)) }
	send()
	go func() {
		tick := time.NewTicker(c.typingEvery)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				send()
			}
		}
	}()
	// Stopping tells Signal too, or "typing…" stays up after a reply that
	// isn't a message, such as a reaction, or after none at all.
	return sync.OnceFunc(func() {
		close(done)
		p := target(chat)
		p["stop"] = true
		_ = c.write(c.nextID.Add(1), "sendTyping", p)
	})
}

// manyLinks is the most [text](url) links a message with Markup.LinkTexts
// shows with their URLs. Signal can't put a link under its text, so each
// shows as "text (url)"; in a message with more, such as a list of stocks
// each linked to its page, the URLs would bury the list, so only the texts
// are shown.
const manyLinks = 3

// prepare turns a reply into the message to send: its Markdown converted,
// links as "text (url)", or with linkTexts as their text alone in a
// message with more than manyLinks; without a leading @ and the bot's own
// name (an echo of how it was addressed; elsewhere it is a mention),
// trimmed and capped at maxReply; false if nothing is left. A bare URL is
// always kept.
func prepare(reply, self string, linkTexts bool) (mdstyle.Text, bool) {
	s := mdstyle.Parse(reply, true)
	if !linkTexts || len(s.Links) <= manyLinks {
		s = mdstyle.Parse(reply, false)
	}
	s.Links = nil
	if sp := mdstyle.FindAt(s.Runes, map[string]string{txt.SafeName(self): ""}); len(sp) > 0 && strings.TrimSpace(string(s.Runes[:sp[0].Start])) == "" {
		s.Runes, s.Styles = s.Runes[sp[0].End:], s.Styles[sp[0].End:]
	}
	start, end := 0, len(s.Runes)
	for start < end && unicode.IsSpace(s.Runes[start]) {
		start++
	}
	for end > start && unicode.IsSpace(s.Runes[end-1]) {
		end--
	}
	s.Runes, s.Styles = s.Runes[start:end:end], s.Styles[start:end:end]
	if len(s.Runes) > maxReply {
		n := maxReply - utf8.RuneCountInString(truncated)
		s.Runes, s.Styles = s.Runes[:n:n], s.Styles[:n:n]
		s.Add([]rune(truncated), 0)
	}
	return s, len(s.Runes) > 0
}

// mentions is the signal-cli mentions ("start:length:uuid", in UTF-16
// units) for each @Name in text whose name is in known (lower-cased name to
// ID). An ambiguous name, with no ID, stays plain text.
func mentions(text string, known map[string]string) []string {
	rs := []rune(text)
	u := mdstyle.UTF16At(rs)
	var out []string
	for _, s := range mdstyle.FindAt(rs, known) {
		if s.ID != "" {
			out = append(out, fmt.Sprintf("%d:%d:%s", u[s.Start], u[s.End]-u[s.Start], s.ID))
		}
	}
	return out
}

// strip removes "@name" for each of names, without leaving a double space,
// and reports whether it found one.
func strip(s mdstyle.Text, names ...string) (mdstyle.Text, bool) {
	known := map[string]string{} // findAt needs only the names
	for _, n := range names {
		known[txt.SafeName(n)] = ""
	}
	spans := mdstyle.FindAt(s.Runes, known)
	if len(spans) == 0 {
		return s, false
	}
	var out mdstyle.Text
	pos := 0
	for _, sp := range spans {
		out.Runes = append(out.Runes, s.Runes[pos:sp.Start]...)
		out.Styles = append(out.Styles, s.Styles[pos:sp.Start]...)
		pos = sp.End
		if pos < len(s.Runes) && s.Runes[pos] == ' ' && (len(out.Runes) == 0 || out.Runes[len(out.Runes)-1] == ' ') {
			pos++
		}
	}
	out.Runes, out.Styles = append(out.Runes, s.Runes[pos:]...), append(out.Styles, s.Styles[pos:]...)
	for len(out.Runes) > 0 && unicode.IsSpace(out.Runes[0]) {
		out.Runes, out.Styles = out.Runes[1:], out.Styles[1:]
	}
	for n := len(out.Runes); n > 0 && unicode.IsSpace(out.Runes[n-1]); n-- {
		out.Runes, out.Styles = out.Runes[:n-1], out.Styles[:n-1]
	}
	return out, true
}
