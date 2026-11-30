package mcp

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/img"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

// maxArg caps the text a direct command passes as its argument, in runes.
const maxArg = 200

// maxQueueWait is the longest a scheduled direct call waits for a place
// before it is turned away as busy, its owner told by DM.
const maxQueueWait = 10 * time.Second

// plainDirect runs a plain server's direct commands: the bot calls a tool,
// or reads a resource, itself, and sends what comes back without the
// model. Unlike an addon's, the call carries no chat context: a plain
// server learns nothing of who asked or where.
type plainDirect struct {
	server, title string
	conn          conn
	busy          chan struct{} // a place for each call in flight
	again         *reruns       // its posts with buttons to make the call again; nil without buttons
	h             feature.Host  // to tell a schedule's owner its run failed
	silent        bool          // its answers, and its buttons' posts, notify no one
}

func newPlainDirect(h feature.Host, server, title string, c conn, again *reruns) *plainDirect {
	return &plainDirect{h: h, server: server, title: title, conn: c, busy: make(chan struct{}, maxDirect), again: again}
}

// run answers m, /name with text, the rest of the message, as call does;
// where the network has buttons, under its post, to make the call again.
// A run a schedule made (m.Delivered) tells the server so, posts nothing
// when the answer is empty, and, when it fails, posts nothing in the chat
// and tells the schedule's owner by DM instead.
func (d *plainDirect) run(ctx context.Context, m feature.Message, name string, c chatCommand, text string) feature.Action {
	chat, scheduled := m.Chat, m.Delivered
	act, done := d.call(ctx, name, c, text, scheduled)
	switch {
	case !done:
		return undelivered(d.h, m, name, act.Answer)
	case scheduled && act.Answer == "" && len(act.Pictures) == 0:
		return feature.Action{Done: true}
	}
	d.nothing(&act)
	if done && d.again != nil {
		value := "" // the arg's default, for a bare command: refresh makes it bare again
		if args, _ := c.arguments(text); c.Arg != "" && strings.TrimSpace(text) != "" {
			value, _ = args[c.Arg].(string) // one of Values, or the text, clamped
		}
		d.again.offer(&act, chat, d, name, value)
	}
	return act
}

// take takes a place for a call, at once for one typed, which a person is
// waiting on, or, for a scheduled one, as soon as one is free before ctx
// ends, so the reports due at the same time take turns.
func (d *plainDirect) take(ctx context.Context, wait bool) bool {
	select {
	case d.busy <- struct{}{}:
		return true
	default:
	}
	if !wait {
		return false
	}
	select {
	case d.busy <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// nothing says, in an empty answer, that the server had nothing to show.
func (d *plainDirect) nothing(act *feature.Action) {
	if act.Answer == "" && len(act.Pictures) == 0 {
		act.Answer = d.title + " had nothing to show."
	}
}

// call answers /name with text: c's tool called with c's args, the text
// as its arg if it has one, or c's resource read, its _meta saying so when
// a schedule made it. done is false if it wasn't made, or failed, and the
// answer says so; an empty answer is the server's, which had nothing.
func (d *plainDirect) call(ctx context.Context, name string, c chatCommand, text string, scheduled bool) (act feature.Action, done bool) {
	args, usage := c.arguments(text)
	if usage != "" {
		return feature.Action{Answer: strings.ReplaceAll(usage, "{name}", name)}, false
	}
	limit := cmp.Or(c.timeout, directTimeout)
	// A scheduled call waits for a place, but briefly: it holds its chat's
	// mailbox meanwhile, where later runs queue. Its own time starts after.
	wait, stop := context.WithTimeout(ctx, min(limit, maxQueueWait))
	took := d.take(wait, scheduled)
	stop()
	if !took {
		logx.Ctx(ctx).Warnf("MCP server %s: /%s refused: %d calls already in flight", d.server, name, maxDirect)
		return feature.Action{Answer: d.title + " is busy, try again in a moment."}, false
	}
	defer func() { <-d.busy }()
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	start := time.Now()
	method, params, what := "tools/call", map[string]any{"name": c.Tool, "arguments": args}, c.Tool
	if c.Resource != "" {
		method, params, what = "resources/read", map[string]any{"uri": c.Resource}, "a resource"
	}
	if scheduled {
		params["_meta"] = map[string]any{ext.KeyScheduled: true}
	}
	res, err := d.conn.call(ctx, method, params)
	var r directResult
	outcome := "ok"
	switch {
	case err != nil:
		outcome = errCode(err)
	case json.Unmarshal(res, &r) != nil:
		outcome = "a malformed result"
	case r.IsError:
		outcome = "an error result"
	}
	logx.Ctx(ctx).Infof("MCP server %s: /%s read %s: %s in %dms, %d bytes", d.server, name, what, outcome, time.Since(start).Milliseconds(), len(res))
	if outcome != "ok" {
		return feature.Action{Answer: d.title + " couldn't do that just now."}, false
	}
	return r.action(logx.Ctx(ctx), d.server), true
}

// arguments are the tool's arguments for text: c's args, with text as
// c.Arg when it has one (one of c.Values, in any case, when it has those).
// usage, if not "", is the answer instead, with "{name}" for the command.
func (c chatCommand) arguments(text string) (args map[string]any, usage string) {
	args = maps.Clone(c.Args)
	if args == nil {
		args = map[string]any{}
	}
	text = strings.TrimSpace(text)
	if c.Arg == "" || text == "" {
		return args, "" // a command without an argument ignores any text after it
	}
	if len(c.Values) == 0 {
		args[c.Arg] = txt.Clamp(text, maxArg)
		return args, ""
	}
	for _, v := range c.Values {
		if strings.EqualFold(v, text) {
			args[c.Arg] = v
			return args, ""
		}
	}
	return nil, "Use /{name} alone, or with one of: " + strings.Join(c.Values, ", ") + "."
}

// directResult is a tools/call or resources/read result: a tool's content,
// or a resource's contents, each text or an image.
type directResult struct {
	Content  []contentPart `json:"content"`
	Contents []struct {
		Text     string `json:"text"`
		Blob     string `json:"blob"`
		MimeType string `json:"mimeType"`
	} `json:"contents"`
	IsError bool `json:"isError"`
}

// contentPart is a part of a tool's result: text or an image.
type contentPart struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Data        string `json:"data"`
	MimeType    string `json:"mimeType"`
	Annotations struct {
		Audience []string `json:"audience"` // MCP's: who it is for, "user" or "assistant"; unset, both
	} `json:"annotations"`
}

// action is what the result says in chat: its text for people, and its
// images made safe, at most feature.MaxPictures. A tool's text marked for
// the user (MCP's audience) is all the text posted, if it has any, so a
// server can answer the model in JSON and people in words; a part marked
// for the assistant alone is never posted. A resource's text is posted if
// it is words (text/*, or no type), not data such as JSON.
func (r directResult) action(log logx.L, server string) feature.Action {
	var parts, images []string
	forUser := func(audience []string) bool { return len(audience) == 0 || slices.Contains(audience, "user") }
	marked := slices.ContainsFunc(r.Content, func(p contentPart) bool {
		return p.Type == "text" && slices.Contains(p.Annotations.Audience, "user")
	})
	for _, p := range r.Content {
		switch {
		case !forUser(p.Annotations.Audience):
		case p.Type == "text" && (!marked || slices.Contains(p.Annotations.Audience, "user")):
			parts = append(parts, p.Text)
		case p.Type == "image":
			images = append(images, p.Data)
		}
	}
	for _, p := range r.Contents {
		switch {
		case p.Blob != "" && strings.HasPrefix(p.MimeType, "image/"):
			images = append(images, p.Blob)
		case p.Text != "" && (p.MimeType == "" || strings.HasPrefix(p.MimeType, "text/")):
			parts = append(parts, p.Text)
		}
	}
	var pics []feature.Picture
	left := 0
	for _, b64 := range images {
		data, err := base64.StdEncoding.DecodeString(b64)
		if err == nil {
			data, err = img.Safe(data)
		}
		if err != nil || !img.Sendable(data) || len(pics) == feature.MaxPictures {
			left++
			continue
		}
		pics = append(pics, feature.Picture{Data: data})
	}
	if left > 0 {
		log.Warnf("MCP server %s: %d images left out: not images, too big, or past %d", server, left, feature.MaxPictures)
	}
	return feature.Action{Answer: txt.Clamp(strings.TrimSpace(strings.Join(parts, "\n")), maxAnswer), Pictures: pics}
}
