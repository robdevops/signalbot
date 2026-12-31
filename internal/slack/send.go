package slack

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/fileids"
	"github.com/robdevops/signalbot/internal/kit/httpx"
	"github.com/robdevops/signalbot/internal/kit/img"
	"github.com/robdevops/signalbot/internal/kit/mdstyle"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

const (
	maxSection = 3000 // a section block's text, in characters
	maxBlocks  = 50   // a message's blocks
	// maxButtonRows is a message's rows of buttons, a block each, and
	// maxButtons its buttons: half its blocks, so its text has the rest.
	maxButtonRows = 25
	maxButtons    = 100
	// repliesWithFirst is conversations.replies' messages for one reply:
	// the thread's first message, which Slack always gives, and the reply.
	repliesWithFirst = 2
	// historyOne is conversations.history's messages for the one asked.
	historyOne = 1
	// editWait bounds an edit's calls, and readWait reading the message
	// back first, which may wait out conversations.history's and
	// conversations.replies' limit of about a call a minute for an app not
	// in the Slack Marketplace.
	editWait = time.Minute
	readWait = 2 * time.Minute
	// maxReply caps a whole reply, so one request can't fan out into many
	// messages.
	maxReply  = 8000
	truncated = " […truncated]"
)

// channelOf is the Slack channel chat's messages go to, and in a thread
// its parent's ts; for a DM, the DM channel, if the client knows it.
func (c *Client) channelOf(chat feature.Chat) (channel, thread string) {
	if chat.GroupID != "" {
		channel, thread, _ = strings.Cut(strings.TrimPrefix(chat.GroupID, prefix), "/")
		return channel, thread
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ims[strings.TrimPrefix(chat.User, prefix)], ""
}

// dest is chat's channel and thread, opening a DM by conversations.open if
// the client doesn't know its channel yet.
func (c *Client) dest(ctx context.Context, chat feature.Chat) (channel, thread string, err error) {
	if channel, thread = c.channelOf(chat); channel != "" || chat.GroupID != "" {
		return channel, thread, nil
	}
	user := strings.TrimPrefix(chat.User, prefix)
	var r struct {
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	if err := c.call(ctx, "conversations.open", map[string]string{"users": user}, &r); err != nil {
		return "", "", err
	}
	if r.Channel.ID == "" {
		return "", "", fmt.Errorf("conversations.open: no channel: %w", errAnswered)
	}
	c.mu.Lock()
	c.noteIM(user, r.Channel.ID)
	c.mu.Unlock()
	return r.Channel.ID, "", nil
}

// Send posts a reply to chat: its Markdown as Slack's mrkdwn in section
// blocks, each @Name in known (lowercased name to ID) a mention, the
// pictures as image blocks above the text, or without buttons as a gallery
// of files under it (minGallery), mk's buttons under it, split
// into more messages past a message's blocks. In a thread it goes in the
// thread. Slack has no replies outside threads, each a chat of its own, so
// replyTo is not used, nor mk.Silent: a bot's message can't be silent. audio
// and a video are each shared as a file after the text. It returns the IDs
// of the messages sent. A failure is logged.
func (c *Client) Send(ch feature.Chat, text string, pics []feature.Picture, known map[string]string, replyTo int64, clips *feature.Clips, mk feature.Markup) []int64 {
	sent := c.send(ch, text, pics, known, replyTo, clips, mk)
	if mk.Pin && len(sent) > 0 && c.pin(ch, sent[0], "pins.add") {
		var unpinned []int64
		for _, m := range mk.Unpin {
			if c.pin(ch, m, "pins.remove") {
				unpinned = append(unpinned, m)
			}
		}
		if mk.Pinned != nil {
			mk.Pinned(sent[0], unpinned)
		}
	}
	return sent
}

// pin pins the bot's message msg in ch (method pins.add), or unpins it
// (pins.remove), and reports whether it did; a failure, such as the app
// lacking the pins:write scope, is only logged: the message is there
// anyway.
func (c *Client) pin(ch feature.Chat, msg int64, method string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	channel, _, err := c.dest(ctx, ch)
	if err == nil {
		err = c.call(ctx, method, map[string]string{"channel": channel, "timestamp": tsString(msg)}, nil)
	}
	switch {
	case err == nil, code(err) == "already_pinned", method == "pins.remove" && (code(err) == "no_pin" || code(err) == "message_not_found"):
		return true
	case code(err) == "missing_scope":
		log.Warnf("couldn't pin a post: the app needs the scope pins:write, so paste the app manifest again at api.slack.com/apps → your app → App Manifest and reinstall the app")
	case method == "pins.remove":
		log.Warnf("couldn't unpin an earlier post, so it is tried again next time: %v", err)
	default:
		log.Warnf("couldn't pin a post: %v", err)
	}
	return false
}

// send is Send without the pin.
func (c *Client) send(ch feature.Chat, text string, pics []feature.Picture, known map[string]string, replyTo int64, clips *feature.Clips, mk feature.Markup) (sent []int64) {
	audio, video := clips.Both()
	if n := utf8.RuneCountInString(text); n > maxReply {
		log.Warnf("reply truncated from %d chars", n)
	}
	t := c.trim(mdstyle.Parse(text, true))
	if len(t.Runes) > maxReply {
		t = t.Slice(0, maxReply-utf8.RuneCountInString(truncated))
		t.Add([]rune(truncated), 0)
	}
	// later is a send that failed as Slack can't be reached or says to wait,
	// or a text it didn't answer: the whole post is one to send again,
	// whatever went before it (Clips.Later).
	later := func(err error, upload bool) bool {
		return err != nil && clips.Later(kind(err), upload, c.Up)
	}
	ctx, cancel := context.WithTimeout(context.Background(), callWait)
	defer cancel()
	channel, thread, err := c.dest(ctx, ch)
	if err != nil {
		log.Errorf("send failed: %v", err)
		later(err, false)
		return nil
	}
	sections := sections(t, known)
	if len(pics) >= minGallery && len(mk.Buttons) == 0 && len(sections) <= 1 {
		ts, err := c.shareGallery(channel, thread, pics, sections, clips)
		switch {
		case err == nil:
			sent, pics, sections = append(sent, tsInt(ts)), nil, nil
		case errors.Is(err, errWaits):
			return nil
		case code(err) == "" && !errors.Is(err, errNoPictures):
			log.Errorf("send failed: pictures: %v", err) // it may have gone, so nothing follows
			return nil
		default:
			log.Warnf("a gallery goes as image blocks: %v", err)
		}
	}
	images, reused, _, waits := c.pictureBlocks(pics, clips)
	if waits {
		return nil
	}
	if len(sections) == 0 && len(images) == 0 && len(audio) == 0 && video == nil && len(sent) == 0 {
		log.Warnf("empty reply, nothing sent")
		return nil
	}
	buttons := actions(mk.Buttons)
	var msgs [][]any
	for _, b := range append(images, sections...) {
		if len(msgs) == 0 || len(msgs[len(msgs)-1]) >= maxBlocks {
			msgs = append(msgs, nil)
		}
		msgs[len(msgs)-1] = append(msgs[len(msgs)-1], b)
	}
	if len(buttons) > 0 && len(msgs) > 0 && len(msgs[len(msgs)-1])+len(buttons) <= maxBlocks {
		msgs[len(msgs)-1] = append(msgs[len(msgs)-1], buttons...)
	} else if len(buttons) > 0 {
		msgs = append(msgs, append([]any{section("·")}, buttons...))
	}
	for _, blocks := range msgs {
		ts, err := c.postBlocks(channel, thread, blocks, reused, clips)
		if err != nil {
			log.Errorf("send failed: %v", err)
			if later(err, false) {
				return nil
			}
			return sent
		}
		sent = append(sent, tsInt(ts))
	}
	if len(audio) > 0 {
		if err := c.shareAudio(channel, thread, audio); err != nil {
			log.Errorf("send failed: audio: %v", err)
			if later(err, true) {
				return nil
			}
		} else if len(sent) == 0 {
			sent = append(sent, time.Now().UnixMicro()) // as for a video
		}
	}
	if video != nil {
		if err := c.shareVideo(channel, thread, video); err != nil {
			if later(err, true) {
				return nil
			}
			log.Warnf("a post goes without its video: %v", err)
		} else if len(sent) == 0 {
			// Slack doesn't say which message a shared file is in: now
			// stands for it, so the post counts as sent, not sent again.
			sent = append(sent, time.Now().UnixMicro())
		}
	}
	return sent
}

// trim is t without a leading echo of how the bot was addressed, and
// without white space at either end.
func (c *Client) trim(t mdstyle.Text) mdstyle.Text {
	if sp := mdstyle.FindAt(t.Runes, map[string]string{c.handleOf(): "", c.BotName(): ""}); len(sp) > 0 && strings.TrimSpace(string(t.Runes[:sp[0].Start])) == "" {
		t = t.Slice(sp[0].End, len(t.Runes))
	}
	return t.Trim()
}

// postBlocks posts blocks to channel, in thread if not "", by chat.postMessage,
// and returns the message's ts. A picture Slack is still processing makes
// it refuse the blocks: it is tried again after a moment, twice, then sent
// without its pictures. reused and
// clips are as callSettled takes them.
func (c *Client) postBlocks(channel, thread string, blocks []any, reused map[string]feature.Picture, clips *feature.Clips) (string, error) {
	params := map[string]any{"channel": channel, "text": fallback(blocks), "blocks": blocks, "unfurl_links": c.previews, "unfurl_media": c.previews} // LINK_PREVIEWS
	if thread != "" {
		params["thread_ts"] = thread
	}
	var r struct {
		TS string `json:"ts"`
	}
	err := c.callSettled(callWait, "chat.postMessage", params, blocks, reused, clips, &r)
	if code(err) == "invalid_blocks" && slices.ContainsFunc(blocks, isImage) {
		log.Errorf("send failed: pictures: Slack refused them") // the text still goes
		blocks = slices.DeleteFunc(slices.Clone(blocks), isImage)
		if len(blocks) == 0 {
			return "", err
		}
		params["blocks"], params["text"] = blocks, fallback(blocks)
		err = c.callWithin(callWait, "chat.postMessage", params, &r)
	}
	if err != nil {
		return "", err
	}
	c.noteSent(channel, r.TS)
	if thread != "" {
		c.noteThread(channel, r.TS, thread)
	}
	c.keepBlocks(channel, r.TS, blocks)
	return r.TS, nil
}

// fallback is the text a message's notification shows: its sections'.
func fallback(blocks []any) string {
	var parts []string
	for _, b := range blocks {
		if m, ok := b.(map[string]any); ok && m["type"] == "section" {
			if t, ok := m["text"].(map[string]string); ok {
				parts = append(parts, t["text"])
			}
		}
	}
	if len(parts) == 0 {
		return "image"
	}
	return txt.Clamp(strings.Join(parts, "\n"), maxSection)
}

// callSettled calls method, and again after a moment, twice at most, while
// Slack refuses blocks with a picture it is still processing. First, if some
// show pictures uploaded earlier, reused by their file IDs, one may be gone:
// they are uploaded again, and blocks changed to show the new files; where that can't
// be done now, and clips ask, that is its error. Each call has wait for its
// own.
func (c *Client) callSettled(wait time.Duration, method string, params map[string]any, blocks []any, reused map[string]feature.Picture, clips *feature.Clips, out any) error {
	err := c.callWithin(wait, method, params, out)
	if code(err) == "invalid_blocks" {
		changed, failed := c.uploadAgain(blocks, reused, clips)
		if failed != nil {
			return failed
		}
		if changed {
			err = c.callWithin(wait, method, params, out)
		}
	}
	for i := 0; i < 2 && code(err) == "invalid_blocks" && slices.ContainsFunc(blocks, isImage); i++ {
		time.Sleep(c.settle)
		err = c.callWithin(wait, method, params, out)
	}
	return err
}

// callWithin is call with wait for its own, so what went before it takes
// none of its time.
func (c *Client) callWithin(wait time.Duration, method string, params, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return c.call(ctx, method, params, out)
}

// blockType is a block's "type", or nil if it is not a map.
func blockType(b any) any { m, _ := b.(map[string]any); return m["type"] }

func isImage(b any) bool { return blockType(b) == "image" }

func section(mrkdwn string) map[string]any {
	return map[string]any{"type": "section", "text": map[string]string{"type": "mrkdwn", "text": mrkdwn}}
}

// sections are t as section blocks of mrkdwn, each within a section's
// limit.
func sections(t mdstyle.Text, known map[string]string) []any {
	var out []any
	var add func(t mdstyle.Text, limit int)
	add = func(t mdstyle.Text, limit int) {
		for _, p := range mdstyle.Split(t, limit) {
			if s := mrkdwn(p, known); utf8.RuneCountInString(s) <= maxSection || limit < 200 {
				out = append(out, section(s))
			} else {
				add(p, limit/2) // its markup made it too long
			}
		}
	}
	add(t, maxSection*5/6)
	return out
}

// mrkdwn is t in Slack's mrkdwn: *bold*, _italic_, ~strike~, `code`, a
// block of code in ```, <url|text> for a link, <@U…> for a known name, and
// &, < and > escaped. A style's markers go inside the white space at its
// ends, as Slack wants them next to the text.
func mrkdwn(t mdstyle.Text, known map[string]string) string {
	links := map[int]mdstyle.Link{}
	for _, l := range t.Links {
		links[l.Start] = l
	}
	at := map[int]mdstyle.Span{}
	for _, s := range mdstyle.FindAt(t.Runes, known) {
		if id, ok := strings.CutPrefix(s.ID, prefix); ok && id != "" {
			s.ID = id
			at[s.Start] = s
		}
	}
	var b strings.Builder
	styled := func(rs []rune, st mdstyle.Style, inner string) {
		s := string(rs)
		core := strings.TrimFunc(s, unicode.IsSpace)
		if core == "" {
			b.WriteString(s)
			return
		}
		lead := s[:strings.Index(s, core)]
		trail := s[len(lead)+len(core):]
		if inner == "" {
			inner = escape(core)
		}
		open, close := markers(st, strings.Contains(core, "\n"))
		b.WriteString(lead + open + inner + close + trail)
	}
	for i := 0; i < len(t.Runes); {
		if l, ok := links[i]; ok && l.End > i {
			label := strings.NewReplacer("|", "¦").Replace(escape(string(t.Runes[i:l.End])))
			styled(t.Runes[i:l.End], t.Styles[i]&^mdstyle.Mono, "<"+escapeURL(l.URL)+"|"+label+">")
			i = l.End
			continue
		}
		if s, ok := at[i]; ok {
			b.WriteString("<@" + s.ID + ">")
			i = s.End
			continue
		}
		j := i + 1
		for j < len(t.Runes) && t.Styles[j] == t.Styles[i] {
			if _, ok := links[j]; ok {
				break
			}
			if _, ok := at[j]; ok {
				break
			}
			j++
		}
		styled(t.Runes[i:j], t.Styles[i], "")
		i = j
	}
	return b.String()
}

// markers are the mrkdwn markers that open and close st; code is shown
// alone, as Slack shows no style inside it, and a block of it if it spans
// lines.
func markers(st mdstyle.Style, lines bool) (open, close string) {
	if st&mdstyle.Mono != 0 {
		if lines {
			return "```\n", "\n```"
		}
		return "`", "`"
	}
	for _, m := range []struct {
		st mdstyle.Style
		m  string
	}{{mdstyle.Bold, "*"}, {mdstyle.Italic, "_"}, {mdstyle.Strike, "~"}} {
		if st&m.st != 0 {
			open, close = open+m.m, m.m+close
		}
	}
	return open, close
}

// escape is s with the three characters Slack's text escapes.
func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// escapeURL is u safe inside <…|…>.
func escapeURL(u string) string {
	return strings.NewReplacer("<", "%3C", ">", "%3E", "|", "%7C", "&", "&amp;").Replace(u)
}

// actions are buttons as Slack's actions blocks, a row each, at most
// maxButtonRows of 5 buttons; a highlighted one is in the "primary" style (green).
func actions(buttons [][]feature.Button) []any {
	var out []any
	for i, row := range buttons[:min(len(buttons), maxButtonRows)] {
		var els []any
		for j, b := range row[:min(len(row), 5)] {
			el := map[string]any{"type": "button", "text": map[string]any{"type": "plain_text", "text": txt.Clamp(cmp.Or(b.Label, "·"), 75), "emoji": true},
				"action_id": "b" + strconv.Itoa(i) + "_" + strconv.Itoa(j), "value": b.Data}
			switch {
			case b.Style == "danger":
				el["style"] = "danger"
			case b.Style == "success" || b.Highlight:
				el["style"] = "primary"
			}
			els = append(els, el)
		}
		if len(els) > 0 {
			out = append(out, map[string]any{"type": "actions", "block_id": "row" + strconv.Itoa(i), "elements": els})
		}
	}
	return out
}

// upload puts data, of type mime, on Slack as a file named name, titled
// title, shared in channel if not "", and returns its ID.
func (c *Client) upload(ctx context.Context, name, title, mime string, data []byte, channel, thread string) (string, error) {
	id, err := c.put(ctx, name, mime, data)
	if err != nil {
		return "", err
	}
	return id, c.complete(ctx, []map[string]string{{"id": id, "title": title}}, channel, thread, "")
}

// put sends data to Slack as a file, which complete then finishes, and
// returns its ID: files.getUploadURLExternal, then the bytes to the URL it
// gives.
func (c *Client) put(ctx context.Context, name, mime string, data []byte) (string, error) {
	var u struct {
		URL    string `json:"upload_url"`
		FileID string `json:"file_id"`
	}
	if err := c.form(ctx, "files.getUploadURLExternal", c.token, url.Values{"filename": {name}, "length": {strconv.Itoa(len(data))}}, &u); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.URL, bytes.NewReader(data))
	if err != nil {
		return "", errors.New("upload: bad URL")
	}
	req.Header.Set("Content-Type", mime)
	resp, err := httpx.Do(c.http, req, func(error) error { return errors.New("upload failed") }) // the error quotes the URL
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		ae := &apiError{Method: "upload", Code: "status " + strconv.Itoa(resp.StatusCode), Status: resp.StatusCode}
		if resp.StatusCode == http.StatusTooManyRequests {
			ae.Code = "ratelimited"
		}
		return "", ae
	}
	return u.FileID, nil
}

// complete finishes the upload of files, each an id and a title, by
// files.completeUploadExternal: shared in channel if not "", in one message
// with comment, in mrkdwn, as its text.
func (c *Client) complete(ctx context.Context, files []map[string]string, channel, thread, comment string) error {
	params := map[string]any{"files": files}
	if comment != "" {
		params["initial_comment"] = comment
	}
	if channel != "" {
		params["channel_id"] = channel
		if thread != "" {
			params["thread_ts"] = thread
		}
	}
	return c.call(ctx, "files.completeUploadExternal", params, nil)
}

var errNoPictures = errors.New("none of its pictures were uploaded")

// errWaits is a post that is to be sent again whole, as its clips now say.
var errWaits = errors.New("the post waits")

// callWait is how long a message has to go, and picturesWait the upload of a
// post's pictures, or its sound clip; each its own. Tests shorten them.
var (
	callWait     = time.Minute
	picturesWait = 2 * time.Minute
)

// again is do, done once more where Slack wasn't reached, didn't answer it, or failed itself.
func again(ctx context.Context, do func() error) error {
	err := do()
	if (kind(err) == feature.Unsure || httpx.NoConn(err)) && ctx.Err() == nil {
		err = do()
	}
	return err
}

// shareGallery shares pics, at most maxPictures, as the files of one
// message, which Slack shows as a grid, with text, at most one section, as
// its comment; it can have no buttons. It returns the message's ts, or now's
// if Slack doesn't say in time which message it is. One that can't be
// uploaded is logged and left out, unless the post waits for that
// (errWaits, Clips.Later).
func (c *Client) shareGallery(channel, thread string, pics []feature.Picture, text []any, clips *feature.Clips) (string, error) {
	uploads, cancel := context.WithTimeout(context.Background(), picturesWait)
	defer cancel()
	var files []map[string]string
	for _, p := range pics[:min(len(pics), maxPictures)] {
		name := cmp.Or(p.Name, "image")
		mime, ext := img.Type(p.Data)
		var id string
		err := again(uploads, func() (err error) {
			id, err = c.put(uploads, name+"."+ext, mime, p.Data)
			return err
		})
		if err != nil {
			log.Errorf("send failed: picture: %v", err)
			if clips.Later(kind(err), true, c.Up) {
				return "", errWaits
			}
			if uploads.Err() != nil {
				break
			}
			continue
		}
		files = append(files, map[string]string{"id": id, "title": name})
	}
	if len(files) == 0 {
		return "", errNoPictures
	}
	comment := ""
	if len(text) > 0 {
		comment = fallback(text)
	}
	ctx, cancel := context.WithTimeout(context.Background(), callWait)
	defer cancel()
	if err := c.complete(ctx, files, channel, thread, comment); err != nil {
		// Where Slack said it failed, it goes as image blocks instead; where
		// it said nothing, it may have gone.
		if clips.Later(kind(err), code(err) != "", c.Up) {
			log.Errorf("send failed: pictures: %v", err)
			return "", errWaits
		}
		return "", err
	}
	for range 5 { // it is shared a moment after
		var r struct {
			File struct {
				Shares map[string]map[string][]struct {
					TS string `json:"ts"`
				} `json:"shares"` // by "public" or "private", then channel
			} `json:"file"`
		}
		if err := c.form(ctx, "files.info", c.token, url.Values{"file": {files[0]["id"]}}, &r); err != nil {
			break
		}
		for _, in := range r.File.Shares {
			if s := in[channel]; len(s) > 0 && s[0].TS != "" {
				c.noteSent(channel, s[0].TS)
				if thread != "" {
					c.noteThread(channel, s[0].TS, thread)
				}
				return s[0].TS, nil
			}
		}
		if !httpx.Sleep(ctx, c.settle) {
			break
		}
	}
	log.Debugf("a gallery's message isn't known")
	return tsString(time.Now().UnixMicro()), nil
}

// maxPictures is the most pictures a message shows: the most files one may
// have. From minGallery on they are files, a grid (shareGallery); fewer are
// image blocks, one under another.
const (
	maxPictures = 10
	minGallery  = 3
)

// pictureBlocks is pics, at most maxPictures, as image blocks: each by its
// file ID if it was uploaded lately, and in reused by it, else uploaded now;
// one that fails is logged and left out, missed the first one's error,
// unless the post waits for that (Clips.Later).
func (c *Client) pictureBlocks(pics []feature.Picture, clips *feature.Clips) (blocks []any, reused map[string]feature.Picture, missed error, waits bool) {
	ctx, cancel := context.WithTimeout(context.Background(), picturesWait)
	defer cancel()
	reused = map[string]feature.Picture{}
	for _, p := range pics[:min(len(pics), maxPictures)] {
		id := c.files.Get(fileids.KeyOf(p.Data))
		if id != "" {
			reused[id] = p
		} else {
			if ctx.Err() != nil {
				missed = cmp.Or(missed, ctx.Err())
				continue // one before it used up the time; a picture uploaded earlier still shows
			}
			var err error
			if id, err = c.uploadPicture(ctx, p); err != nil {
				if clips.Later(kind(err), true, c.Up) {
					return nil, nil, nil, true
				}
				missed = cmp.Or(missed, err)
				continue
			}
		}
		blocks = append(blocks, map[string]any{"type": "image", "slack_file": map[string]string{"id": id}, "alt_text": txt.Clamp(cmp.Or(p.Name, "image"), 2000)})
	}
	return blocks, reused, missed, false
}

// uploadPicture uploads p for an image block, with the extension and type
// its data has, twice if need be, and returns its file ID, which is
// remembered. A failure is logged.
func (c *Client) uploadPicture(ctx context.Context, p feature.Picture) (id string, err error) {
	name := cmp.Or(p.Name, "image")
	mime, ext := img.Type(p.Data)
	err = again(ctx, func() (err error) {
		id, err = c.upload(ctx, name+"."+ext, name, mime, p.Data, "", "")
		return err
	})
	if err != nil {
		log.Errorf("send failed: picture: %v", err)
		return "", err
	}
	c.files.Put(fileids.KeyOf(p.Data), id)
	return id, nil
}

// uploadAgain uploads the pictures of reused, by file ID, that blocks show,
// and has blocks show the new files. It reports whether it changed any,
// or the error of one that the post, or edit, of clips waits for
// (Clips.Later).
func (c *Client) uploadAgain(blocks []any, reused map[string]feature.Picture, clips *feature.Clips) (changed bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), picturesWait)
	defer cancel()
	for _, b := range blocks {
		m, _ := b.(map[string]any)
		file, _ := m["slack_file"].(map[string]string)
		p, ok := reused[file["id"]]
		if !ok {
			continue
		}
		id, err := c.uploadPicture(ctx, p)
		if err == nil {
			file["id"], changed = id, true
		} else if clips.Later(kind(err), true, c.Up) {
			return changed, err
		} else if ctx.Err() != nil {
			break
		}
	}
	return changed, nil
}

// shareAudio shares audio, a sound clip, in channel as a file: Ogg Vorbis as
// WAV, or as it is if it can't be made one.
func (c *Client) shareAudio(channel, thread string, audio []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), picturesWait)
	defer cancel()
	ext, mime := feature.AudioType(audio)
	if ext == "ogg" {
		if w, err := wav(audio); err != nil {
			log.Errorf("audio left as Ogg: %v", err)
		} else {
			ext, mime, audio = "wav", "audio/wav", w
		}
	}
	_, err := c.upload(ctx, "audio."+ext, "audio", mime, audio, channel, thread)
	return err
}

// shareVideo shares v in channel as a file, which Slack plays.
func (c *Client) shareVideo(channel, thread string, v *feature.Video) error {
	ctx, cancel := context.WithTimeout(context.Background(), feature.VideoTimeout)
	defer cancel()
	name := cmp.Or(v.Name, "video")
	_, err := c.upload(ctx, name+".mp4", name, "video/mp4", v.Data, channel, thread)
	return err
}

// keepBlocks remembers what the bot put in a message, but its buttons, so
// an edit that changes only the buttons can keep the rest; the last 500.
func (c *Client) keepBlocks(channel, ts string, blocks []any) {
	kept := slices.DeleteFunc(slices.Clone(blocks), func(b any) bool { return blockType(b) == "actions" })
	c.mu.Lock()
	defer c.mu.Unlock()
	k := channel + "/" + ts
	if _, ok := c.blocks[k]; !ok {
		if c.blockQ = append(c.blockQ, k); len(c.blockQ) > 500 {
			delete(c.blocks, c.blockQ[0])
			c.blockQ = c.blockQ[1:]
		}
	}
	c.blocks[k] = kept
}

// Edit replaces the bot's own message sent, by chat.update: its pictures
// with pics, if any, its text with text, cut to one message's, and its
// buttons with mk's; an edit with no text and no pictures changes only the
// buttons, keeping what the bot last put in it. If it doesn't remember
// that, as after a restart, it reads the message back from Slack first
// (if that fails, so does the edit). It returns sent, or none if the edit
// failed, which is logged, and clips say why (Why); one whose picture
// can't be uploaded now waits, and one whose picture is refused fails, so
// the message keeps the one it had.
func (c *Client) Edit(ch feature.Chat, sent int64, text string, pics []feature.Picture, known map[string]string, clips *feature.Clips, mk feature.Markup) []int64 {
	failed := func(err error) []int64 {
		log.Errorf("edit failed: %v", err)
		clips.Failed(kind(err).Settled(c.Up))
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), editWait)
	defer cancel()
	channel, thread, err := c.dest(ctx, ch)
	if err != nil {
		return failed(err)
	}
	ts := tsString(sent)
	t := c.trim(mdstyle.Parse(text, true))
	var blocks []any
	var reused map[string]feature.Picture
	if len(pics) == 0 && len(t.Runes) == 0 {
		c.mu.Lock()
		kept, ok := c.blocks[channel+"/"+ts]
		c.mu.Unlock()
		if !ok {
			rctx, rcancel := context.WithTimeout(context.Background(), readWait)
			kept, err = c.readBlocks(rctx, channel, cmp.Or(thread, c.threadOf(channel, ts)), ts)
			rcancel()
			if err != nil {
				return failed(fmt.Errorf("the message's content is not known: %w", err))
			}
		}
		blocks = append(blocks, kept...)
	} else {
		var waits bool
		var missed error
		if blocks, reused, missed, waits = c.pictureBlocks(pics, clips); waits {
			return nil
		}
		if missed != nil { // going on without it would take the old picture away
			return failed(missed)
		}
		secs := sections(t, known)
		blocks = append(blocks, secs[:min(len(secs), maxBlocks-len(blocks)-len(mk.Buttons))]...)
	}
	blocks = append(blocks, actions(mk.Buttons)...)
	params := map[string]any{"channel": channel, "ts": ts, "text": fallback(blocks), "blocks": blocks}
	if err = c.callSettled(editWait, "chat.update", params, blocks, reused, clips, nil); err != nil {
		return failed(err)
	}
	c.keepBlocks(channel, ts, blocks)
	return []int64{sent}
}

// readBlocks reads the message ts in channel, in thread if not "", back
// from Slack, by conversations.history or conversations.replies, and
// returns its blocks but its buttons, in the form the bot sends them. Only
// the blocks are used, and they are kept in memory only, as keepBlocks
// keeps them.
func (c *Client) readBlocks(ctx context.Context, channel, thread, ts string) ([]any, error) {
	type message struct {
		TS     string           `json:"ts"`
		Blocks []map[string]any `json:"blocks"`
	}
	var r struct {
		Messages []message `json:"messages"`
	}
	vals := url.Values{"channel": {channel}, "latest": {ts}, "oldest": {ts}, "inclusive": {"true"}, "limit": {strconv.Itoa(historyOne)}}
	method := "conversations.history"
	if thread != "" && thread != ts {
		method, vals["ts"], vals["limit"] = "conversations.replies", []string{thread}, []string{strconv.Itoa(repliesWithFirst)}
	}
	if err := c.form(ctx, method, c.token, vals, &r); err != nil {
		return nil, err
	}
	i := slices.IndexFunc(r.Messages, func(m message) bool { return m.TS == ts })
	if i < 0 {
		return nil, fmt.Errorf("not found: %w", errAnswered)
	}
	var out []any
	for _, b := range r.Messages[i].Blocks {
		if b := resendable(b); b != nil {
			out = append(out, b)
		}
	}
	c.keepBlocks(channel, ts, out)
	return out, nil
}

// resendable is a block Slack gave back as the bot sends it, or nil for
// buttons: a section is only its text, and a picture only its file or
// address and its alt text, as Slack adds fields it refuses when sent.
// Others are kept as Slack gave them.
func resendable(b map[string]any) any {
	switch b["type"] {
	case "actions":
		return nil
	case "section":
		if t, ok := b["text"].(map[string]any); ok {
			kind, _ := t["type"].(string)
			text, _ := t["text"].(string)
			return map[string]any{"type": "section", "text": map[string]string{"type": cmp.Or(kind, "mrkdwn"), "text": text}}
		}
	case "image":
		out := map[string]any{"type": "image"}
		if alt, ok := b["alt_text"].(string); ok {
			out["alt_text"] = alt
		}
		f, _ := b["slack_file"].(map[string]any)
		switch id, _ := f["id"].(string); {
		case id != "":
			out["slack_file"] = map[string]string{"id": id}
		case f["url"] != nil:
			out["slack_file"] = map[string]any{"url": f["url"]}
		case b["image_url"] != nil:
			out["image_url"] = b["image_url"]
		}
		return out
	}
	return b
}

// React puts emoji on msg, as a reaction from the bot, by Slack's name for
// it, and says whether it went on, or was refused: an emoji the table
// doesn't know sends nothing, and one Slack doesn't know (invalid_name,
// with and without a skin tone) is refused too. Any other failure is
// logged.
func (c *Client) React(ch feature.Chat, msg feature.Message, emoji string) (on, refused bool) {
	name := nameOfEmoji(emoji)
	if name == "" {
		return false, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	channel, _, err := c.dest(ctx, ch)
	if err == nil {
		err = c.call(ctx, "reactions.add", map[string]string{"channel": channel, "timestamp": tsString(msg.Timestamp), "name": name}, nil)
		if base, _, toned := strings.Cut(name, "::"); toned && code(err) == "invalid_name" {
			// an emoji that takes no skin tone: put it on without one
			err = c.call(ctx, "reactions.add", map[string]string{"channel": channel, "timestamp": tsString(msg.Timestamp), "name": base}, nil)
		}
	}
	if code(err) == "invalid_name" {
		return false, true
	}
	if err != nil && code(err) != "already_reacted" {
		log.Errorf("reaction failed: %v", err)
		return false, false
	}
	return true, false
}

// Typing does nothing: Slack shows no bot typing.
func (c *Client) Typing(feature.Chat) (stop func()) { return func() {} }

// ephemeral shows text to user alone in channel, in thread if not "": a
// press's answer.
func (c *Client) ephemeral(channel, thread, user, text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p := map[string]any{"channel": channel, "user": user, "text": escape(txt.Clamp(text, maxSection))}
	if thread != "" {
		p["thread_ts"] = thread
	}
	if err := c.call(ctx, "chat.postEphemeral", p, nil); err != nil {
		log.Warnf("answering a press failed: %v", err)
	}
}
