package discord

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/img"
	"github.com/robdevops/signalbot/internal/kit/mdstyle"
	"github.com/robdevops/signalbot/internal/kit/mp3"
	"github.com/robdevops/signalbot/internal/kit/ogg"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

const (
	maxChars = 2000 // a message's limit
	// maxPart is where a reply is split into messages, leaving room for
	// the Markdown its styles turn back into.
	maxPart  = maxChars - 100
	maxFiles = 10 // a message's attachments
	// maxReply caps a whole reply, so one request can't fan out into many
	// messages.
	maxReply  = 8000
	truncated = " […truncated]"
	// A reply longer than one message's text goes on in embeds below it
	// (pack): an embed's description holds maxEmbed, and a message's
	// embeds embedBudget together (Discord's 6,000, less room to spare),
	// at most maxEmbeds of them; less room than minEmbed starts the next
	// message instead.
	maxEmbed    = 4096
	embedBudget = 5800
	maxEmbeds   = 10
	minEmbed    = 400
)

// packed is one Discord message of a reply: its text (which alone may
// notify those it mentions) and the text after it, in embeds below it.
type packed struct {
	part
	embeds []string
}

// pack cuts a reply into as few messages as hold it: each message's text
// the first maxPart of what is left, and the rest in its embeds, each cut
// to fit what the message has room for, a link never cut through. An
// embed's @Names stay as written: a mention there would show but notify no
// one (Discord's rule).
func pack(t mdstyle.Text, known map[string]string, angle bool) []packed {
	t = unlinkLong(t.Trim(), known, angle)
	var out []packed
	for len(t.Runes) > 0 {
		var m packed
		var ok bool
		if m.part, t, ok = take(t, known, maxPart, angle); !ok { // unlinkLong leaves none so long: never, but its text then
			t.Links = slices.DeleteFunc(slices.Clone(t.Links), func(l mdstyle.Link) bool { return l.Start == 0 })
			m.part, t, _ = take(t, known, maxPart, angle)
		}
		used := 0
		for len(t.Runes) > 0 && len(m.embeds) < maxEmbeds {
			room := min(maxEmbed, embedBudget-used)
			if room < minEmbed {
				break
			}
			p, rest, ok := take(t, nil, room, angle)
			if !ok { // a link the room left can't hold: the next message's
				break
			}
			t = rest
			m.embeds = append(m.embeds, p.text)
			used += size(p.text)
		}
		out = append(out, m)
	}
	return out
}

// size is text's length as Discord counts its limits, in UTF-16 units at
// most.
func size(text string) int { return len(utf16.Encode([]rune(text))) }

// unlinkLong is t without the links whose Markdown alone is longer than a
// message's text holds (maxPart, a URL of thousands of characters), their
// text kept: every link left fits any message's text whole.
func unlinkLong(t mdstyle.Text, known map[string]string, angle bool) mdstyle.Text {
	t.Links = slices.DeleteFunc(slices.Clone(t.Links), func(l mdstyle.Link) bool {
		return size(markdown(t.Slice(l.Start, l.End), known, angle).text) > maxPart
	})
	return t
}

// take cuts from t the most whose Discord Markdown fits room UTF-16 units
// (at a line break or space where it can: mdstyle.Cut): that part, and what
// is left. Escapes, mentions and links lengthen the text, so the cut is
// made shorter, in proportion to how much too long its Markdown is, until
// it fits, never under minCut, so each take has something in it. A cut
// never goes through a link: it ends before the link, or after it where
// the link starts the piece. ok is false, and nothing taken, where t starts
// with a link room can't hold whole.
func take(t mdstyle.Text, known map[string]string, room int, angle bool) (p part, rest mdstyle.Text, ok bool) {
	t = t.Trim()
	n := len(t.Runes)
	if i := slices.IndexFunc(t.Links, func(l mdstyle.Link) bool { return l.Start == 0 }); i >= 0 &&
		size(markdown(t.Slice(0, t.Links[i].End), known, angle).text) > room {
		return part{}, t, false
	}
	whole := bareRuns(t)
	if len(whole) > 0 && whole[0][0] == 0 && room < maxPart { // a bare URL that a message's text holds whole: there
		if s := size(markdown(t.Slice(0, whole[0][1]), known, angle).text); s > room && s <= maxPart {
			return part{}, t, false
		}
	}
	for limit := room; ; {
		head, rest := mdstyle.Cut(t, limit)
		end := len(head.Runes)
		for _, l := range slices.Concat(spans(t.Links), whole, mentionSpans(t.Runes, known)) {
			if l[0] < end && end < l[1] { // through a link: before it, or after it if it starts the piece and fits
				cut := l[0]
				if cut == 0 && size(markdown(t.Slice(0, l[1]), known, angle).text) <= room {
					cut = l[1]
				}
				if cut > 0 {
					head, rest = t.Slice(0, cut).Trim(), t.Slice(cut, n).Trim()
				}
				break // a bare URL longer than room is cut through: nothing else holds it
			}
		}
		p := markdown(head, known, angle)
		if size(p.text) <= room {
			return p, rest, true
		}
		if i := slices.IndexFunc(t.Links, func(l mdstyle.Link) bool { // a link too long for what is before it: the cut before it
			return l.Start > 0 && l.Start < len(head.Runes) && size(markdown(t.Slice(0, l.End), known, angle).text) > room
		}); i >= 0 && limit > minCut {
			if at := mdstyle.UTF16At(t.Runes)[t.Links[i].Start]; at < limit {
				limit = max(minCut, at)
				continue
			}
		}
		if limit <= minCut { // still too long, links side by side ([1](u)[2](u)): the first alone, or a character
			cut := 1
			for _, l := range slices.Concat(spans(t.Links), whole, mentionSpans(t.Runes, known)) {
				if l[0] == 0 && size(markdown(t.Slice(0, l[1]), known, angle).text) <= room {
					cut = max(cut, l[1])
				}
			}
			head, rest = t.Slice(0, cut), t.Slice(cut, n).Trim()
			return markdown(head, known, angle), rest, true
		}
		limit = max(minCut, min(limit-1, limit*room/size(p.text)))
	}
}

// minCut is the shortest cut take makes, in UTF-16 units: one character
// of any kind, a surrogate pair too.
const minCut = 2

// fits reports whether text, sent with known, goes out as one message,
// cut as Send cuts it (without a leading echo of the bot's name) and as
// Edit does (with it): Caps.Fits.
func (c *Client) fits(text string, known map[string]string) bool {
	return len(c.reply(text, known, false)) <= 1 && len(c.reply(text, known, true)) <= 1 // an edit's, and a post's
}

// embedsOf is a message's embeds as Discord takes them.
func embedsOf(texts []string) []map[string]any {
	out := []map[string]any{}
	for _, t := range texts {
		out = append(out, map[string]any{"description": t})
	}
	return out
}

// part is one message's text in Discord's Markdown, and the users it
// mentions, whom it may notify.
type part struct {
	text  string
	users []string
}

// Send posts a reply to chat: its Markdown as Discord's, each @Name in
// known (name to ID) a mention, split at Discord's limit. The audio clip,
// MP3 or Ogg, goes first as a voice message of its own (postVoice); where it
// isn't one Discord can play, the voice message is refused (4xx), or the
// clip and buttons are all there is, it goes instead as a file, clip.mp3
// or clip.ogg,
// after the pictures; a channel that refuses it as forbidden (403) is sent
// files for an hour (voiceRetry). A voice message that fails otherwise (a
// 5xx, a 429 still waiting, a dropped connection) may have gone, so the
// text and pictures go on without the clip. The pictures go next, and
// the video, with the reply when it fits in one message; one that fails
// while Discord answers goes again without the video, then without any
// files. The first message replies to the
// bot's own message replyTo if it isn't 0 (sent anyway if that message is
// gone). mk's buttons go on the
// last message, and with Silent every message is sent without a
// notification. While the core is answering a slash command (Answering),
// the first message after the voice message replaces that command's
// "thinking…"; any other send in the chat is posted as usual. It returns
// the IDs of the messages sent. A failure is logged.
func (c *Client) Send(ch feature.Chat, text string, pics []feature.Picture, known map[string]string, replyTo int64, clips *feature.Clips, mk feature.Markup) (sent []int64) {
	sent = c.post(ch, text, pics, known, replyTo, clips, mk, c.take(ch))
	if mk.Pin && len(sent) > 0 && c.pin(ch, sent[0], http.MethodPut) {
		var unpinned []int64
		for _, m := range mk.Unpin {
			if c.pin(ch, m, http.MethodDelete) {
				unpinned = append(unpinned, m)
			}
		}
		if mk.Pinned != nil {
			mk.Pinned(sent[0], unpinned)
		}
	}
	return sent
}

// pin pins the bot's message msg in ch (method PUT), or unpins it
// (DELETE), by Discord's pins endpoint, or its older one where that is
// unknown, and reports whether it did; a failure, such as the bot lacking
// Pin Messages there, is only logged: the message is there anyway.
func (c *Client) pin(ch feature.Chat, msg int64, method string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	chID, err := c.channel(ctx, ch)
	if err == nil {
		err = c.call(ctx, method, "/channels/"+chID+"/messages/pins/"+id(msg), nil, nil)
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound && ae.Code == 0 { // the route, not the message
			err = c.call(ctx, method, "/channels/"+chID+"/pins/"+id(msg), nil, nil)
		}
	}
	var ae *apiError
	switch {
	case err != nil && method == http.MethodDelete && errors.As(err, &ae) && ae.Code == 10008: // deleted: unpinned too
		return true
	case err != nil && method == http.MethodDelete:
		log.Warnf("couldn't unpin an earlier post, so it is tried again next time: %v", err)
	case err != nil:
		log.Warnf("couldn't pin a post (the bot needs Pin Messages there): %v", err)
	}
	return err == nil
}

// post is Send with the first message replacing ix's "thinking…" if ix
// isn't nil; if nothing is sent, the "thinking…" is taken away.
func (c *Client) post(ch feature.Chat, text string, pics []feature.Picture, known map[string]string, replyTo int64, clips *feature.Clips, mk feature.Markup, ix *interaction) (sent []int64) {
	audio, video := clips.Both()
	defer func() {
		if ix != nil { // not used: set to nil once it is
			go c.unthink(ix)
		}
	}()
	if n := utf8.RuneCountInString(text); n > maxReply {
		log.Warnf("reply truncated from %d chars", n)
	}
	msgsOf := c.reply(text, known, true)
	files := pictures(pics)
	if video != nil && len(files) < maxFiles {
		files = append(files, upload{name: fileName(cmp.Or(video.Name, "video")) + ".mp4", mime: videoMime, data: video.Data})
	} else if video != nil {
		log.Warnf("a post goes without its video: it has %d other files", len(files))
	}
	clip := soundFile("clip", audio)
	var voice time.Duration // its length, if // the clip goes as a voice message: not where it would leave the buttons no message
	if len(audio) > 0 && (len(msgsOf) > 0 || len(files) > 0 || len(mk.Buttons) == 0) {
		if d, err := clipLength(audio); err == nil && d > 0 {
			voice = d
		} else {
			log.Warnf("the audio clip isn't one Discord can play as a voice message, so it goes as a file: %v", err)
		}
	}
	if len(audio) > 0 && voice == 0 && len(files) < maxFiles {
		files = append(files, clip)
	}
	if len(msgsOf) == 0 && len(files) == 0 && voice == 0 {
		log.Warnf("empty reply, nothing sent")
		return nil
	}
	// later is a send that failed as Discord can't be reached or says to
	// wait, or a text it didn't answer: the whole post is one to send again,
	// whatever went before it (Clips.Later).
	later := func(err error, upload bool) bool {
		return err != nil && clips.Later(kind(err), upload, c.Up)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // for the channel and the voice message; each message after has its own
	defer cancel()
	chID, err := c.channel(ctx, ch)
	if err != nil {
		log.Errorf("send failed: %v", err)
		later(err, false)
		return nil
	}
	if voice > 0 && !c.mayVoice(chID) {
		voice = 0
		if len(files) < maxFiles {
			files = append(files, clip)
		}
	}
	if voice > 0 { // first, in the channel, never as a slash command's answer: that is the text's
		n, err := c.postVoice(ctx, chID, audio, voice, replyTo, mk.Silent)
		var ae *apiError
		switch {
		case errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 && ae.Status != http.StatusTooManyRequests: // refused: it isn't there
			if ae.Status == http.StatusForbidden {
				c.mu.Lock()
				c.noVoice[chID] = time.Now().Add(voiceRetry)
				c.mu.Unlock()
				log.Warnf("a voice message was refused (the bot needs Send Voice Messages there), so for the next %v the channel's audio clips go as files: %v", voiceRetry, err)
			} else {
				log.Warnf("a voice message was refused, so the audio clip goes as a file: %v", err)
			}
			if len(files) < maxFiles {
				files = append(files, clip)
			}
		case later(err, true):
			return nil
		case err != nil: // it may have been sent: the rest goes without it
			log.Errorf("the audio clip's voice message failed, so the post goes on without it: %v", err)
		default:
			sent, replyTo = append(sent, n), 0
			c.mu.Lock()
			c.noteAuthor(n, prefix+c.selfID())
			c.mu.Unlock()
		}
		if len(msgsOf) == 0 && len(files) == 0 {
			return sent
		}
	}
	type msg struct {
		packed
		files []upload
	}
	var msgs []msg
	if len(files) > 0 {
		m := msg{files: files}
		if len(msgsOf) == 1 {
			m.packed, msgsOf = msgsOf[0], nil
		}
		msgs = append(msgs, m)
	}
	for _, p := range msgsOf {
		msgs = append(msgs, msg{packed: p})
	}
	for i, m := range msgs {
		payload := map[string]any{"content": m.text, "allowed_mentions": allowed(m.users)}
		if len(m.embeds) > 0 {
			payload["embeds"] = embedsOf(m.embeds)
		}
		if i == len(msgs)-1 && len(mk.Buttons) > 0 {
			payload["components"] = components(mk.Buttons)
		}
		if len(m.files) > 0 {
			payload["attachments"] = attachments(m.files)
		}
		var out struct {
			ID string `json:"id"`
		}
		if ix != nil {
			ix.acknowledged()
			err = c.sendMessage(http.MethodPatch, "/webhooks/"+ix.app+"/"+ix.token+"/messages/@original", payload, m.files, &out)
			if err == nil {
				c.noteHook(snowflake(out.ID), ix)
			} else {
				log.Warnf("answering a slash command failed: %v", err)
				go c.unthink(ix)
			}
			ix = nil
		}
		if out.ID == "" {
			if replyTo != 0 {
				payload["message_reference"] = map[string]any{"message_id": id(replyTo), "fail_if_not_exists": false}
			}
			if mk.Silent {
				payload["flags"] = suppressNotifications
			}
			alone := m.text == "" && len(m.embeds) == 0 && payload["components"] == nil // nothing but its files
			for files := m.files; ; {
				err = c.sendMessage(http.MethodPost, "/channels/"+chID+"/messages", payload, files, &out)
				if err == nil || len(files) == 0 {
					break
				}
				if later(err, true) {
					return nil
				}
				rest := slices.DeleteFunc(slices.Clone(files), isVideo)
				if len(rest) == len(files) {
					rest = nil
				}
				if alone && len(rest) == 0 {
					break
				}
				what := "files"
				if slices.ContainsFunc(files, isVideo) {
					what = "video"
				}
				log.Warnf("a post goes without its %s: %v", what, err)
				files, payload["attachments"] = rest, attachments(rest)
			}
			if err != nil {
				log.Errorf("send failed: %v", err)
				if alone && len(m.files) > 0 {
					continue // the text after it still goes
				}
				if later(err, false) {
					return nil
				}
				return sent
			}
		}
		n := snowflake(out.ID)
		sent, replyTo = append(sent, n), 0 // only the first message replies
		c.mu.Lock()
		c.noteAuthor(n, prefix+c.selfID())
		c.mu.Unlock()
	}
	return sent
}

// messageTimeout is how long one message has to go, but one with a video,
// which has feature.VideoTimeout. Tests shorten it.
var messageTimeout = time.Minute

// sendMessage is send with a time of its own, so an upload that used up its
// own takes none of what goes after it.
func (c *Client) sendMessage(method, path string, payload map[string]any, files []upload, out any) error {
	timeout := messageTimeout
	if slices.ContainsFunc(files, isVideo) {
		timeout = feature.VideoTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return c.send(ctx, method, path, payload, files, out)
}

// voiceRetry is how long a channel that refused a voice message as
// forbidden is sent its audio clips as files instead, rather than upload
// each twice, before a voice message is tried there again.
const voiceRetry = time.Hour

// mayVoice reports whether a voice message may be tried in the channel
// chID: it hasn't refused one as forbidden in the last voiceRetry.
func (c *Client) mayVoice(chID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.noVoice[chID]
	if ok && time.Now().After(until) {
		delete(c.noVoice, chID)
		return true
	}
	return !ok
}

// Discord's message flags.
const (
	suppressNotifications = 4096
	isVoiceMessage        = 8192
)

// soundFile is the sound clip audio as a file named name.
func soundFile(name string, audio []byte) upload {
	ext, mime := feature.AudioType(audio)
	return upload{name: name + "." + ext, mime: mime, data: audio}
}

// clipLength is how long the sound clip audio plays; an error for one
// Discord can't play.
func clipLength(audio []byte) (time.Duration, error) {
	if ogg.Is(audio) {
		return ogg.Duration(audio)
	}
	info, err := mp3.Scan(audio)
	return info.Duration, err
}

// waveform is the sound clip audio's loudness as n samples at most.
func waveform(audio []byte, n int) []byte {
	if ogg.Is(audio) {
		return ogg.Waveform(audio, n)
	}
	return mp3.Waveform(audio, n)
}

// postVoice posts audio, a clip of the length given, to the channel chID as a
// voice message, which Discord plays inline with its waveform: no text,
// no embeds, the clip its one attachment, replying to the bot's message
// replyTo if it isn't 0, and without a notification if silent. It returns
// the message's ID.
func (c *Client) postVoice(ctx context.Context, chID string, audio []byte, length time.Duration, replyTo int64, silent bool) (int64, error) {
	secs := length.Seconds()
	n := max(1, min(256, int(secs*10))) // a sample each 100 ms, at most 256 spread over a longer clip
	file := soundFile("voice", audio)
	flags := isVoiceMessage
	if silent {
		flags |= suppressNotifications
	}
	payload := map[string]any{
		"flags": flags,
		"attachments": []map[string]any{{
			"id":            "0",
			"filename":      file.name,
			"duration_secs": math.Round(secs*1000) / 1000,
			"waveform":      base64.StdEncoding.EncodeToString(waveform(audio, n)),
		}},
	}
	if replyTo != 0 {
		payload["message_reference"] = map[string]any{"message_id": id(replyTo), "fail_if_not_exists": false}
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := c.send(ctx, http.MethodPost, "/channels/"+chID+"/messages", payload, []upload{file}, &out); err != nil {
		return 0, err
	}
	return snowflake(out.ID), nil
}

// reply is text as messages in Discord's Markdown (pack): without a
// leading echo of how the bot was addressed if lead, and cut at maxReply.
func (c *Client) reply(text string, known map[string]string, lead bool) []packed {
	t := mdstyle.Parse(text, true)
	if sp := mdstyle.FindAt(t.Runes, map[string]string{c.usernameOf(): "", c.BotName(): ""}); lead && len(sp) > 0 && strings.TrimSpace(string(t.Runes[:sp[0].Start])) == "" {
		t = t.Slice(sp[0].End, len(t.Runes))
	}
	t = t.Trim()
	if len(t.Runes) > maxReply {
		t = t.Slice(0, maxReply-utf8.RuneCountInString(truncated))
		t.Add([]rune(truncated), 0)
	}
	return pack(t, known, !c.previews)
}

// split cuts t into messages of at most maxChars once written as Discord's
// Markdown, cutting a part again, smaller, where its markup made it too
// long.

// urlRuns are the spans of the bare URLs in rs, [start, end): from http://
// or https:// at the start of a word to white space or a <, or to the > of
// one written <url>; a cut never goes through one, nor a mention into one.
func urlRuns(rs []rune) [][2]int {
	var out [][2]int
	for i := 0; i < len(rs); i++ {
		if !urlAt(rs, i) || !urlBoundary(rs, i) {
			continue
		}
		j := i
		for j < len(rs) && !unicode.IsSpace(rs[j]) && rs[j] != '<' && rs[j] != '>' {
			j++
		}
		if start := i; i > 0 && rs[i-1] == '<' && j < len(rs) && rs[j] == '>' { // written <url>: its brackets with it
			out, i = append(out, [2]int{start - 1, j + 1}), j
			continue
		}
		out, i = append(out, [2]int{i, j}), j
	}
	return out
}

// bareRuns are t's bare URLs outside its links (urlRuns), each ending
// before the next link: a URL in a link's text is the link's.
func bareRuns(t mdstyle.Text) [][2]int {
	var out [][2]int
	for _, u := range urlRuns(t.Runes) {
		if slices.ContainsFunc(t.Links, func(l mdstyle.Link) bool { return l.Start <= u[0] && u[0] < l.End }) {
			continue
		}
		for _, l := range t.Links {
			if u[0] < l.Start && l.Start < u[1] {
				u[1] = l.Start
			}
		}
		out = append(out, u)
	}
	return out
}

// urlAt reports whether a URL's scheme, http:// or https://, starts rs[i:].
func urlAt(rs []rune, i int) bool {
	return hasPrefix(rs[i:], "https://") || hasPrefix(rs[i:], "http://")
}

// urlBoundary reports whether a URL at rs[i] starts a link, as Discord's
// autolinker takes one: not straight after an ASCII letter, digit or _
// (after CJK text, which puts no space before a URL, it does).
func urlBoundary(rs []rune, i int) bool {
	if i == 0 {
		return true
	}
	r := rs[i-1]
	return !(r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'))
}

// mentionSpans are the spans of the @names in rs that known makes
// mentions, which a cut never goes through: one cut at a space in a name
// would notify no one.
func mentionSpans(rs []rune, known map[string]string) [][2]int {
	var out [][2]int
	urls := urlRuns(rs)
	for _, s := range mdstyle.FindAt(rs, known) {
		if !slices.ContainsFunc(urls, func(u [2]int) bool { return u[0] <= s.Start && s.Start < u[1] }) { // in a URL: the URL's
			out = append(out, [2]int{s.Start, s.End})
		}
	}
	return out
}

// spans are links' spans, [start, end).
func spans(links []mdstyle.Link) [][2]int {
	out := make([][2]int, 0, len(links))
	for _, l := range links {
		out = append(out, [2]int{l.Start, l.End})
	}
	return out
}

// bareEnd is where the bare URL at i in t ends, as Discord's own
// autolinker ends one: at white space, a <, a change of style, or a link
// or mention (stop), less trailing punctuation, quotes and closing
// brackets, but a ) or ] that closes a ( or [ in it.
func bareEnd(t mdstyle.Text, i int, stop func(int) bool) int {
	rs, j := t.Runes, i+1
	for j < len(rs) && !unicode.IsSpace(rs[j]) && rs[j] != '<' && t.Styles[j] == t.Styles[i] && !stop(j) {
		j++
	}
	for j > i+len("https://") {
		unbalanced := func(open, shut string) bool {
			return strings.Count(string(rs[i:j]), open) < strings.Count(string(rs[i:j]), shut)
		}
		switch r := rs[j-1]; {
		case strings.ContainsRune(`.,:;!?"'*_~|>`, r), r == ')' && unbalanced("(", ")"), r == ']' && unbalanced("[", "]"):
			j--
			continue
		}
		break
	}
	return j
}

// markers are Discord's Markdown for each style but code, in Styles' order.
var markers = map[mdstyle.Style]string{mdstyle.Bold: "**", mdstyle.Italic: "*", mdstyle.Strike: "~~", mdstyle.Spoiler: "||"}

// markdown is t in Discord's Markdown: its styles, code and links, each
// @Name in known a mention, and the rest escaped, but bare links, which
// Discord shows as they are. With angle (LINK_PREVIEWS off) every link's
// URL is in <>, so Discord shows no preview of it (its flag for that would
// hide a long reply's embeds).
func markdown(t mdstyle.Text, known map[string]string, angle bool) part {
	var p part
	rs := t.Runes
	at := map[int]mdstyle.Span{}
	urls := urlRuns(rs)
	for _, s := range mdstyle.FindAt(rs, known) {
		if slices.ContainsFunc(urls, func(u [2]int) bool { return u[0] <= s.Start && s.Start < u[1] }) {
			continue // an @name in a URL, such as a channel's: the URL's, not a mention
		}
		if uid, ok := strings.CutPrefix(s.ID, prefix); ok && snowflake(uid) != 0 {
			at[s.Start] = s
		}
	}
	starts, ends := map[int]string{}, map[int]string{}
	for _, l := range t.Links {
		starts[l.Start], ends[l.End] = l.URL, l.URL
	}
	var b strings.Builder
	var open []mdstyle.Style
	set := func(want mdstyle.Style) { // close what is off, then open what is on
		k := 0
		for k < len(open) && want&open[k] != 0 {
			k++
		}
		for j := len(open) - 1; j >= k; j-- {
			b.WriteString(markers[open[j]])
		}
		open = open[:k]
		for _, st := range mdstyle.Styles {
			if st != mdstyle.Mono && want&st != 0 && !slices.Contains(open, st) {
				b.WriteString(markers[st])
				open = append(open, st)
			}
		}
	}
	inURL := false   // in a bare URL, which isn't escaped
	inLink := false  // in a masked link's text
	urlEnd := -1     // where a bare URL wrapped in <> ends: its > goes there
	lt, gt := "", "" // around a URL: <> with angle
	if angle {
		lt, gt = "<", ">"
	}
	wrapped := false   // the URL ending at urlEnd was given its <
	endURL := func() { // a bare URL's end: its >, if it was given its <
		if urlEnd >= 0 && wrapped {
			b.WriteString(gt)
		}
		urlEnd = -1
	}
	for i := 0; i < len(rs); {
		if i == urlEnd {
			endURL()
			inURL = false
		}
		if u, ok := ends[i]; ok {
			endURL()
			set(0)
			b.WriteString("](" + lt + u + gt + ")")
			inLink, inURL = false, false // a URL in its text ends with it
		}
		if _, ok := starts[i]; ok {
			endURL()
			set(0)
			b.WriteString("[")
			inLink, inURL = true, false
		}
		st := t.Styles[i]
		if st&mdstyle.Mono != 0 {
			j := i + 1
			for j < len(rs) && t.Styles[j]&mdstyle.Mono != 0 && starts[j] == "" && ends[j] == "" {
				j++
			}
			endURL()
			code := string(rs[i:j])
			if strings.Contains(code, "\n") {
				set(0)
				b.WriteString("```\n" + strings.ReplaceAll(code, "```", "`​``") + "\n```")
			} else {
				set(st &^ mdstyle.Mono)
				if strings.Contains(code, "`") {
					b.WriteString("`` " + code + " ``")
				} else {
					b.WriteString("`" + code + "`")
				}
			}
			i = j
			continue
		}
		set(st)
		if s, ok := at[i]; ok {
			endURL()
			uid := strings.TrimPrefix(s.ID, prefix)
			b.WriteString("<@" + uid + ">")
			p.users = append(p.users, uid)
			i = s.End
			continue
		}
		r := rs[i]
		if unicode.IsSpace(r) {
			endURL()
			inURL = false
		} else if _, after := ends[i]; !inURL && !inLink && urlAt(rs, i) && (after || i > 0 && t.Styles[i-1]&mdstyle.Mono != 0 || urlBoundary(rs, i)) {
			// a URL as Discord's autolinker finds one: not in a link's text, which it never links
			inURL = true
			closed := i // a URL written <url> already ends at its > (none past white space: not one)
			for closed < len(rs) && rs[closed] != '>' && !unicode.IsSpace(rs[closed]) {
				closed++
			}
			switch {
			case i > 0 && rs[i-1] == '<' && closed < len(rs) && rs[closed] == '>': // as it is, to its >
				urlEnd, wrapped = closed, false
			case lt != "":
				urlEnd, wrapped = bareEnd(t, i, func(j int) bool { _, l := starts[j]; _, e := ends[j]; _, m := at[j]; return l || e || m }), true
				b.WriteString(lt)
			}
		}
		if !inURL && strings.ContainsRune(`\*_~`+"`"+`|`, r) {
			b.WriteRune('\\')
		}
		b.WriteRune(r)
		i++
	}
	endURL()
	if u, ok := ends[len(rs)]; ok {
		set(0)
		b.WriteString("](" + lt + u + gt + ")")
	}
	set(0)
	p.text = b.String()
	return p
}

func hasPrefix(rs []rune, s string) bool {
	return len(rs) >= len(s) && strings.EqualFold(string(rs[:len(s)]), s)
}

// pictures is pics as files, at most maxFiles, each named after its Name or
// else pictureN, with the extension and type its data has.
func pictures(pics []feature.Picture) []upload {
	var files []upload
	for i, p := range pics[:min(len(pics), maxFiles)] {
		mime, ext := img.Type(p.Data)
		files = append(files, upload{name: fileName(cmp.Or(p.Name, "picture"+strconv.Itoa(i+1))) + "." + ext, mime: mime, data: p.Data})
	}
	return files
}

// videoMime is a post's video's type.
const videoMime = "video/mp4"

func isVideo(f upload) bool { return f.mime == videoMime }

// fileName is name made safe as a file's: letters, digits, - and _ kept,
// the rest _.
func fileName(name string) string {
	return txt.Clamp(strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, name), 60)
}

// allowed is a message's allowed_mentions: only the users its text
// mentions are notified, never @everyone or a role.
func allowed(users []string) map[string]any {
	return map[string]any{"parse": []string{}, "users": append([]string{}, users...)}
}

// attachments lists files for a message's payload_json, by their index.
func attachments(files []upload) []map[string]any {
	out := make([]map[string]any, len(files))
	for i, f := range files {
		out[i] = map[string]any{"id": i, "filename": f.name}
	}
	return out
}

// components is buttons as Discord's action rows, at most 5 of 5, each
// button's Data its custom_id, and a highlighted one primary (blurple)
// where the rest are secondary (grey). More than 5 rows are packed again,
// in order, 5 buttons to a row; buttons past 25 are dropped, with a
// warning.
func components(buttons [][]feature.Button) []map[string]any {
	if len(buttons) > 5 {
		var all []feature.Button
		for _, row := range buttons {
			all = append(all, row...)
		}
		if len(all) > 25 {
			log.Warnf("%d buttons, only the first 25 shown", len(all))
			all = all[:25]
		}
		buttons = nil
		for len(all) > 0 {
			n := min(len(all), 5)
			buttons, all = append(buttons, all[:n]), all[n:]
		}
	}
	rows := []map[string]any{}
	for _, row := range buttons[:min(len(buttons), 5)] {
		var bs []map[string]any
		for _, b := range row[:min(len(row), 5)] {
			style := 2
			switch b.Style {
			case "success":
				style = 3
			case "danger":
				style = 4
			default:
				if b.Highlight {
					style = 1
				}
			}
			bs = append(bs, map[string]any{"type": 2, "style": style, "label": txt.Clamp(b.Label, 79), "custom_id": b.Data})
		}
		if len(bs) > 0 {
			rows = append(rows, map[string]any{"type": 1, "components": bs})
		}
	}
	return rows
}

// channel is the Discord channel chat's messages go to: a DM's is opened,
// once, if the bot hasn't seen it yet.
func (c *Client) channel(ctx context.Context, ch feature.Chat) (string, error) {
	if g, ok := strings.CutPrefix(ch.GroupID, prefix); ok {
		return g, nil
	}
	uid, ok := strings.CutPrefix(ch.User, prefix)
	if !ok || ch.GroupID != "" {
		return "", errors.New("not a Discord chat")
	}
	c.mu.Lock()
	dm := c.dms[uid]
	c.mu.Unlock()
	if dm != "" {
		return dm, nil
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := c.call(ctx, http.MethodPost, "/users/@me/channels", map[string]string{"recipient_id": uid}, &out); err != nil {
		return "", fmt.Errorf("opening a DM: %w", err)
	}
	c.mu.Lock()
	if len(c.dms) < 10000 {
		c.dms[uid], c.dmUsers[out.ID] = out.ID, uid
	}
	c.mu.Unlock()
	return out.ID, nil
}

// Edit replaces the bot's own message sent with text, its first part if
// longer, and with pics, its attachments; mk's buttons go under it, and an
// edit without them takes them away. Text left empty with no pictures
// keeps the message's text. A slash command's reply is edited with its
// interaction's token while that works. It returns sent, or none if the
// edit failed, which is logged, and clips say why (Why).
func (c *Client) Edit(ch feature.Chat, sent int64, text string, pics []feature.Picture, known map[string]string, clips *feature.Clips, mk feature.Markup) []int64 {
	failed := func(err error) []int64 {
		log.Errorf("edit failed: %v", err)
		clips.Failed(kind(err).Settled(c.Up))
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	chID, err := c.channel(ctx, ch)
	if err != nil {
		return failed(err)
	}
	payload := map[string]any{"components": components(mk.Buttons)}
	if packs := c.reply(text, known, false); len(packs) > 0 || len(pics) > 0 {
		m := packed{}
		if len(packs) > 0 {
			m = packs[0] // as much as one message holds (Caps.Fits); the rest is dropped
		}
		if len(packs) > 1 {
			log.Warnf("edit: the text is more than one message holds, its end left out")
		}
		payload["content"], payload["allowed_mentions"] = m.text, allowed(m.users)
		payload["embeds"] = embedsOf(m.embeds) // none takes away those it had
	}
	files := pictures(pics)
	if len(files) > 0 {
		payload["attachments"] = attachments(files) // only these: the old ones go
	}
	path := "/channels/" + chID + "/messages/" + id(sent)
	if ix := c.hook(sent); ix != nil {
		path = "/webhooks/" + ix.app + "/" + ix.token + "/messages/" + id(sent)
	}
	if err := c.send(ctx, http.MethodPatch, path, payload, files, nil); err != nil {
		return failed(err)
	}
	return []int64{sent}
}

// React puts emoji on msg, as a reaction from the bot, and says whether it
// went on, or Discord refused the emoji (10014). A slash command, which is
// no message, gets it as its reply instead (which counts as on), or, once
// the core answered it with nothing, as a small follow-up while its token
// works; a refused emoji sends nothing, and any other failure is logged.
func (c *Client) React(ch feature.Chat, msg feature.Message, emoji string) (on, refused bool) {
	if ix, found := c.takeID(ch, msg.Timestamp); found {
		return len(c.post(ch, emoji, nil, nil, 0, nil, feature.Markup{}, ix)) > 0, false
	}
	if ix := c.takeUnanswered(ch, msg.Timestamp); ix != nil {
		return c.reactLate(ix, emoji), false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	chID, err := c.channel(ctx, ch)
	if err == nil {
		err = c.call(ctx, http.MethodPut, "/channels/"+chID+"/messages/"+id(msg.Timestamp)+"/reactions/"+url.PathEscape(emoji)+"/@me", nil, nil)
	}
	var ae *apiError
	switch {
	case err == nil:
		return true, false
	case errors.As(err, &ae) && ae.Code == 10014: // unknown emoji
		log.Debugf("reaction refused: Discord doesn't know that emoji")
		return false, true
	default:
		log.Errorf("reaction failed: %v", err)
	}
	return false, false
}

// Typing shows the bot typing in chat until stop is called; Discord's
// lasts 10s, so it is renewed.
func (c *Client) Typing(ch feature.Chat) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	send := func() {
		tctx, tcancel := context.WithTimeout(ctx, 10*time.Second)
		defer tcancel()
		chID, err := c.channel(tctx, ch)
		if err == nil {
			err = c.call(tctx, http.MethodPost, "/channels/"+chID+"/typing", nil, nil)
		}
		if err != nil && ctx.Err() == nil {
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

// Media fetches msg.Media[i] from Discord's CDN, refusing one over the
// bot's cap, waiting at most 30s. The CDN's links are signed, so the bot's
// token isn't sent.
func (c *Client) Media(ctx context.Context, msg feature.Message, i int) ([]byte, error) {
	if i < 0 || i >= len(msg.Media) || msg.Media[i].ID == "" {
		return nil, errors.New("no such media")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, msg.Media[i].ID, nil)
	if err != nil {
		return nil, errors.New("download: bad link")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the link
		}
		return nil, fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download: status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, img.MaxReceived+1))
	if err != nil {
		return nil, fmt.Errorf("download: %w", err)
	}
	if len(data) > img.MaxReceived {
		return nil, errors.New("file too big")
	}
	return data, nil
}
