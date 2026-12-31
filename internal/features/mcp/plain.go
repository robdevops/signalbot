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
	busy          chan struct{}   // a place for each call in flight
	again         *reruns         // its posts with buttons to make the call again; nil without buttons
	h             feature.Host    // to tell a schedule's owner its run failed
	silent        bool            // its answers, and its buttons' posts, notify no one
	linkTexts     bool            // its answers, and its buttons' posts, show only their links' texts where many would show as "text (url)"
	hidden        map[string]bool // its tools for the bot alone, never the model: the onPress a result may name
	// unknown answers a /word no command takes; nil without a fallback command.
	unknown func(context.Context, feature.Message) feature.Action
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
	act, onPress, done := d.call(ctx, name, c, text, scheduled, false)
	switch {
	case !done:
		return undelivered(d.h, m, name, act.Answer)
	case scheduled && act.Answer == "" && len(act.Pictures) == 0:
		return feature.Action{Done: true}
	}
	d.nothing(&act)
	return d.finish(act, chat, name, c, text, onPress)
}

// fallback answers m, a /word no command takes, as /name with text (the
// word first): the call's _meta says it is the catch-all, and nothing from
// it, an empty result, an error or no place for the call, is a zero Action,
// which leaves the message to the bot as if the word were unknown: the
// model, or a scheduled reminder posted as written.
func (d *plainDirect) fallback(ctx context.Context, m feature.Message, name string, c chatCommand, text string) feature.Action {
	act, onPress, done := d.call(ctx, name, c, text, m.Delivered, true)
	if !done || act.Answer == "" && len(act.Pictures) == 0 {
		return feature.Action{}
	}
	return d.finish(act, m.Chat, name, c, text, onPress)
}

// finish is an answer to /name text in chat with its buttons: the result's
// own, with onPress, else the command's values to run it again with.
func (d *plainDirect) finish(act feature.Action, chat feature.Chat, name string, c chatCommand, text, onPress string) feature.Action {
	switch {
	case d.again == nil: // no store to remember a post by: no buttons
		act.Markup.Buttons = nil
	case onPress != "": // the result's own buttons, in place of the command's values
		d.again.offerPress(&act, chat, d, name, onPress)
	default:
		value := "" // the arg's default, for a bare command: refresh makes it bare again
		if args, _ := c.arguments(text); c.Arg != "" && strings.TrimSpace(text) != "" {
			value, _ = args[c.Arg].(string) // one of Values, or the text, clamped
		}
		d.again.offer(&act, chat, d, name, value)
	}
	return act
}

// draw calls tool with args for a chart's 🔄, in a place of its own, and
// is what comes back; nothing if it failed or no place was free.
func (d *plainDirect) draw(ctx context.Context, tool string, args map[string]any) feature.Action {
	act, _, done := d.invoke(ctx, "a chart's 🔄", "a chart's 🔄 called "+tool, chatCommand{}, "tools/call",
		map[string]any{"name": tool, "arguments": args}, false)
	if !done {
		return feature.Action{}
	}
	act.Markup = feature.Markup{}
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
// answer says so; an empty answer is the server's, which had nothing. The
// answer may carry buttons the result declared, and onPress is then the
// tool their presses call.
func (d *plainDirect) call(ctx context.Context, name string, c chatCommand, text string, scheduled, fallback bool) (act feature.Action, onPress string, done bool) {
	args, usage := c.arguments(text)
	if usage != "" {
		return feature.Action{Answer: strings.ReplaceAll(usage, "{name}", name)}, "", false
	}
	method, params, what := "tools/call", map[string]any{"name": c.Tool, "arguments": args}, c.Tool
	if c.Resource != "" {
		method, params, what = "resources/read", map[string]any{"uri": c.Resource}, "a resource"
	}
	meta := map[string]any{}
	if scheduled {
		meta[ext.KeyScheduled] = true
	}
	if fallback {
		meta[ext.KeyFallback] = true
	}
	if len(meta) > 0 {
		params["_meta"] = meta
	}
	return d.invoke(ctx, "/"+name, "/"+name+" read "+what, c, method, params, scheduled)
}

// invoke makes a call for c, which who and what name in the log (never its
// text or result: "/rain" and "/rain read summary", or "a press" and "a
// press called press"): it takes a place, waiting for one if wait, as call says,
// within c's timeout, and reads the result as an answer and the buttons it
// declares, if they may be offered.
func (d *plainDirect) invoke(ctx context.Context, who, what string, c chatCommand, method string, params map[string]any, wait bool) (feature.Action, string, bool) {
	act, onPress, _, done := d.invokeToast(ctx, who, what, c, method, params, wait)
	return act, onPress, done
}

// invokeToast is invoke, with the toast its result's _meta asks for: the
// text a press shows its presser where the result posts nothing.
func (d *plainDirect) invokeToast(ctx context.Context, who, what string, c chatCommand, method string, params map[string]any, wait bool) (act feature.Action, onPress, toast string, done bool) {
	limit := cmp.Or(c.timeout, directTimeout)
	// A scheduled call waits for a place, but briefly: it holds its chat's
	// mailbox meanwhile, where later runs queue. Its own time starts after.
	waiting, stop := context.WithTimeout(ctx, min(limit, maxQueueWait))
	took := d.take(waiting, wait)
	stop()
	if !took {
		logx.Ctx(ctx).Warnf("MCP server %s: %s refused: %d calls already in flight", d.server, who, maxDirect)
		return feature.Action{Answer: d.title + " is busy, try again in a moment."}, "", "", false
	}
	defer func() { <-d.busy }()
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	start := time.Now()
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
	logx.Ctx(ctx).Infof("MCP server %s: %s: %s in %dms, %d bytes", d.server, what, outcome, time.Since(start).Milliseconds(), len(res))
	if outcome != "ok" {
		return feature.Action{Answer: d.title + " couldn't do that just now."}, "", "", false
	}
	act = r.action(logx.Ctx(ctx), d.server)
	mk, onPress := d.declared(logx.Ctx(ctx), r)
	act.Markup.Buttons = mk.Buttons
	return act, onPress, txt.Clamp(strings.TrimSpace(r.Meta.Toast), maxToast-1), true
}

// reserved are the starts of button data the bot's own buttons use, which
// a server's may not.
var reserved = []string{pressRefresh, "feed="}

// declared is the buttons r's _meta asks for, and the tool their presses
// call, checked as an addon's are (buttonRows): onPress must be one of the
// server's tools for the bot alone, and no data may start as the bot's own
// buttons' does. Buttons that break a rule are left off with a warning.
func (d *plainDirect) declared(log logx.L, r directResult) (feature.Markup, string) {
	btns, tool := r.Meta.Buttons, r.Meta.OnPress
	if len(btns) == 0 && tool == "" {
		return feature.Markup{}, ""
	}
	why := ""
	switch {
	case len(btns) == 0 || tool == "":
		why = "buttons without onPress, or onPress without buttons"
	case !d.hidden[tool]:
		why = "an onPress that isn't one of its tools for the bot alone"
	case slices.ContainsFunc(btns, func(row []ext.Button) bool {
		return slices.ContainsFunc(row, func(b ext.Button) bool {
			return slices.ContainsFunc(reserved, func(p string) bool { return strings.HasPrefix(b.Data, p) })
		})
	}):
		why = "button data starting rerun or feed=, which the bot's own buttons use"
	}
	mk, bad := buttonRows(btns)
	if why == "" {
		why = bad
	}
	if why != "" {
		log.Warnf("MCP server %s: buttons left off: %s", d.server, why)
		return feature.Markup{}, ""
	}
	return mk, tool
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
	Meta    struct {
		Buttons [][]ext.Button `json:"io.github.robdevops.signalbot/buttons"` // buttons under the answer, as an addon's
		OnPress string         `json:"io.github.robdevops.signalbot/onPress"` // the tool a press calls
		Toast   string         `json:"io.github.robdevops.signalbot/toast"`   // a press's: shown to the presser where it posts nothing
	} `json:"_meta"`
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
