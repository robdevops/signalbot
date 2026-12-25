// Package model asks the model through a chat completions API in OpenAI's
// format, OpenRouter's by default, and runs the tool loop.
package model

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robdevops/signalbot/internal/chats"
	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/httpx"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

const (
	// maxRounds caps the requests one reply may take while the model keeps
	// calling tools.
	maxRounds = 5
	// budget bounds one whole reply, tool rounds included.
	budget = 3 * time.Minute
	// pdfEngine is the OpenRouter engine that reads a PDF for a model that
	// can't read files itself: named, not left to OpenRouter's default, so
	// what is billed is predictable. mistral-ocr reads tables, columns and
	// scans, at OpenRouter's per-page price.
	pdfEngine = "mistral-ocr"
)

// retryDelay is the wait before trying a failed request again, unless the
// client's test hook sets its own.
var retryDelay = time.Second

// ErrImages, ErrFiles and ErrTools mean an API other than OpenRouter's
// rejected a request for carrying images, files (PDFs or audio), or tools:
// capabilities there are assumed, so the caller turns that one off and
// asks again.
var (
	ErrImages = errors.New("images rejected")
	ErrFiles  = errors.New("files rejected")
	ErrTools  = errors.New("tools rejected")
	// ErrTooManyRounds means the model was still calling tools when its
	// rounds ran out, with nothing to say yet.
	ErrTooManyRounds = errors.New("the model was still calling tools when its rounds ran out")
)

// Caps is what the model can take: images, audio and PDFs, and whether
// it can call tools.
type Caps struct {
	Images, Audio, PDFs, CallsTools bool
}

// statusError is an error response, reduced to its status and message.
type statusError struct {
	code int
	msg  string
}

func (e *statusError) Error() string { return fmt.Sprintf("status %d: %s", e.code, e.msg) }

// Client talks to the model's API.
type Client struct {
	key, model, reasoning, base string
	openRouter                  bool // the API is OpenRouter's
	nativeFiles                 bool // OpenRouter's list says the model reads files itself
	http                        *http.Client
	retry                       time.Duration // the wait before trying a failed request again
}

// New makes the client of cfg.APIURL, keeping one idle connection per reply
// that can run at once. Only OpenRouter's API (in any case, on any port)
// gets OpenRouter's extras, model list and server tools.
func New(cfg *config.Config) *Client {
	host := "openrouter.ai"
	if cfg.Test != nil && cfg.Test.OpenRouter != "" {
		host = cfg.Test.OpenRouter
	}
	retry := retryDelay
	if cfg.Test != nil && cfg.Test.RetryDelay > 0 {
		retry = cfg.Test.RetryDelay
	}
	u, err := url.Parse(cfg.APIURL)
	return &Client{key: cfg.APIKey, model: cfg.Model, reasoning: cfg.Reasoning, base: cfg.APIURL,
		openRouter: err == nil && strings.EqualFold(u.Hostname(), host), http: httpx.Client(cfg.MaxConcurrency), retry: retry}
}

// Usable is the tools the API can run: every function tool, and a server
// tool ("provider:name") only on the provider it names, of which only
// OpenRouter ("openrouter") is known. Each one left out is logged.
func (c *Client) Usable(tools []feature.Tool) []feature.Tool {
	var out []feature.Tool
	for _, t := range tools {
		if prefix, _, _ := strings.Cut(t.Server, ":"); t.Server != "" && !(c.openRouter && prefix == "openrouter") {
			logx.Warnf("tool %s left out: it runs only on %s's API", t.Server, prefix)
			continue
		}
		out = append(out, t)
	}
	return out
}

// Request is one question for the model.
type Request struct {
	System     string
	History    []chats.Entry
	Text       string
	Images     []string // data: URLs shown with Text
	Files      []feature.File
	Tools      []feature.Tool
	ToolChoice string // a function tool the model must call before it answers
}

// Reply is the model's answer.
type Reply struct {
	Text      string
	Pictures  []feature.Picture
	ToolsUsed []string // the tools the model ran, as the tool loop reports them
	Cost      float64  // what the API reported the reply cost, every request summed, in US dollars; set on an error too
	Costed    bool     // the API reported a cost
}

// ReportsCost reports whether the API says what a reply costs: only
// OpenRouter's does.
func (c *Client) ReportsCost() bool { return c.openRouter }

// message is a chat message as the API takes it.
type message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// Annotations are OpenRouter's notes on a reply, such as a PDF it parsed,
	// sent back with the reply so that it isn't parsed, and paid for, again.
	Annotations json.RawMessage `json:"annotations,omitempty"`
	Images      []string        `json:"-"`
	Files       []feature.File  `json:"-"`
}

// MarshalJSON sends a message with images or files as content parts: the
// text, each image, then each file, a PDF as a file and audio as audio.
func (m message) MarshalJSON() ([]byte, error) {
	type plain message // without this method
	if len(m.Images) == 0 && len(m.Files) == 0 {
		return json.Marshal(plain(m))
	}
	parts := []any{map[string]string{"type": "text", "text": m.Content}}
	for _, u := range m.Images {
		parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": u}})
	}
	for _, f := range m.Files {
		if format := audioFormat(f.MIME); format != "" {
			parts = append(parts, map[string]any{"type": "input_audio", "input_audio": map[string]string{"data": encoded("", f.Data), "format": format}})
			continue
		}
		parts = append(parts, map[string]any{"type": "file", "file": map[string]string{
			"filename": f.Name, "file_data": encoded("data:"+f.MIME+";base64,", f.Data)}})
	}
	return json.Marshal(struct {
		plain
		Content []any `json:"content"`
	}{plain(m), parts})
}

// encoded is prefix and data in base64, built in one buffer.
func encoded(prefix string, data []byte) string {
	b := make([]byte, len(prefix)+base64.StdEncoding.EncodedLen(len(data)))
	base64.StdEncoding.Encode(b[copy(b, prefix):], data)
	return string(b)
}

// logRequest logs one request of a reply at debug level, so the journal
// shows what each tool round cost, and whether OpenRouter returned
// annotations (such as a parsed PDF) and they were sent back, which keeps
// a PDF from being parsed and paid for again, and whether a server tool
// ran, which the provider runs on its side and so gets no tool line. No
// content. l is the log of the chat it is for.
func logRequest(l logx.L, round int, a answer, sentBack bool) {
	cost := "no cost reported"
	if a.costed {
		cost = fmt.Sprintf("$%.4f", a.cost)
	}
	l.Debugf("request %d: tokens in/out %d/%d, %s, annotations returned: %s, sent back: %s, server tools used: %s",
		round, a.input, a.output, cost, yesNo(a.annotations != nil), yesNo(sentBack), yesNo(a.serverTools))
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// audioFormat is the input_audio format of an audio file's type, e.g. "aac"
// for "audio/aac"; "" if it isn't audio.
func audioFormat(mime string) string {
	sub, ok := strings.CutPrefix(strings.ToLower(mime), "audio/")
	if !ok {
		return ""
	}
	switch sub, _, _ = strings.Cut(sub, ";"); sub {
	case "mpeg", "mp3":
		return "mp3"
	case "wav", "wave", "x-wav", "vnd.wave":
		return "wav"
	case "mp4", "m4a", "x-m4a":
		return "m4a"
	case "ogg", "opus":
		return "ogg"
	case "x-flac":
		return "flac"
	}
	return sub
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"` // JSON, as the model wrote it
	} `json:"function"`
}

// answer is one completion and what it cost.
type answer struct {
	text                  string
	calls                 []toolCall
	annotations           json.RawMessage // OpenRouter's, sent back with the reply
	input, cached, output int
	cost                  float64
	costed                bool // the API reported the cost
	serverTools           bool // a server tool ran for it: a page it found cited (url_citation), or a use counted in its usage
}

// Ask asks the model and returns its reply. When the model calls function
// tools it runs them and asks again, up to maxRounds requests in budget,
// keeping up to MaxPictures pictures from them; if a later request fails,
// the pictures are the reply. The tokens of every request
// are summed and logged, with the cost when the API reports it, on ctx's
// log (logx.Ctx), the chat's; the tools run with ctx too.
func (c *Client) Ask(ctx context.Context, r Request) (Reply, error) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	tools := &spend{}
	ctx = context.WithValue(ctx, spendKey{}, tools) // what tools spend through the API, such as on images
	start := time.Now()
	l := logx.Ctx(ctx) // the log of the chat it is for
	msgs := []message{{Role: "system", Content: r.System}}
	for _, e := range r.History {
		msgs = append(msgs, message{Role: e.Role, Content: e.Content})
	}
	msgs = append(msgs, message{Role: "user", Content: r.Text, Images: r.Images, Files: r.Files})
	pdf := slices.ContainsFunc(r.Files, func(f feature.File) bool { return audioFormat(f.MIME) == "" })
	offered, defs := map[string]feature.Tool{}, []any{}
	for _, t := range r.Tools {
		if t.Server != "" {
			defs = append(defs, map[string]string{"type": t.Server})
			continue
		}
		schema := t.Schema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		defs = append(defs, map[string]any{"type": "function", "function": map[string]any{
			"name": t.Name, "description": t.Description, "parameters": schema}})
		offered[t.Name] = t
	}
	choice := ""
	if _, ok := offered[r.ToolChoice]; ok {
		choice = r.ToolChoice
	}

	var reply Reply
	var total answer
	for round := 1; ; round++ {
		a, err := c.request(ctx, msgs, defs, choice, pdf)
		if round == 1 {
			err = c.rejected(err, len(r.Images) > 0, len(r.Files) > 0, len(defs) > 0)
		}
		spent, costed := tools.take()
		total.input, total.cached, total.output, total.cost = total.input+a.input, total.cached+a.cached, total.output+a.output, total.cost+a.cost+spent
		total.costed = total.costed || a.costed || costed
		reply.Cost, reply.Costed = total.cost, total.costed // what was spent, even on the way to an error
		if err == nil {
			logRequest(l, round, a, slices.ContainsFunc(msgs, func(m message) bool { return m.Annotations != nil }))
		}
		if err != nil && len(reply.Pictures) > 0 && round > 1 {
			// Pictures a tool made, perhaps at a cost, go out without the
			// model's words rather than not at all.
			l.Warnf("model request %d failed after a tool made pictures; sending them alone: %v", round, err)
			reply.Text = ""
			return reply, nil
		}
		if err != nil {
			return reply, err
		}
		if len(a.calls) == 0 || round == maxRounds {
			if len(a.calls) > 0 {
				l.Warnf("model still calling tools after %d requests; stopping", round)
			}
			if reply.Text = a.text; reply.Text == "" && len(reply.Pictures) == 0 {
				if len(a.calls) > 0 {
					return reply, ErrTooManyRounds
				}
				return reply, errors.New("empty response") // not the body: it can hold the conversation
			}
			cached := 100 * min(total.cached, total.input) / max(total.input, 1)
			cost := ""
			if total.costed {
				cost = fmt.Sprintf(", $%.3f", total.cost)
			}
			l.Infof("reply %.1fs, tokens in/out: %d/%d (%d%% cached)%s",
				time.Since(start).Seconds(), total.input, total.output, cached, cost)
			return reply, nil
		}
		msgs = append(msgs, message{Role: "assistant", Content: a.text, ToolCalls: a.calls, Annotations: a.annotations})
		for _, tc := range a.calls {
			name := tc.Function.Name
			out, pics, err := run(ctx, offered[name], tc.Function.Arguments)
			if err != nil {
				out = cmp.Or(out, "error: "+err.Error())
			} else {
				reply.ToolsUsed = append(reply.ToolsUsed, name)
			}
			if name == choice {
				choice = "" // its result is in
			}
			reply.Pictures = append(reply.Pictures, pics[:min(len(pics), feature.MaxPictures-len(reply.Pictures))]...)
			msgs = append(msgs, message{Role: "tool", ToolCallID: tc.ID, Content: out})
		}
	}
}

// spend is what tools spent through the API during one Ask, which counts
// toward the reply's cost, or what Calls with a ctx from Meter spent.
type spend struct {
	mu     sync.Mutex
	cost   float64
	costed bool
}

type spendKey struct{}

// addSpend counts cost, if the API reported one, to the Ask or meter ctx
// belongs to.
func addSpend(ctx context.Context, cost float64, costed bool) {
	if s, ok := ctx.Value(spendKey{}).(*spend); ok {
		s.mu.Lock()
		s.cost, s.costed = s.cost+cost, s.costed || costed
		s.mu.Unlock()
	}
}

// Metered reports whether what a Call with ctx costs is counted: toward
// the reply, for a tool's ctx during an Ask, or by a meter from Meter.
func Metered(ctx context.Context) bool {
	_, ok := ctx.Value(spendKey{}).(*spend)
	return ok
}

// Meter is ctx with a meter for what Calls made with it cost, outside an
// Ask, and a func that returns what they cost since it was last called,
// and whether the API reported a cost, for a caller that counts it itself.
func Meter(ctx context.Context) (context.Context, func() (float64, bool)) {
	s := &spend{}
	return context.WithValue(ctx, spendKey{}, s), s.take
}

// take returns what was spent since it was last taken.
func (s *spend) take() (float64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.cost, s.costed
	s.cost, s.costed = 0, false
	return c, ok
}

// maxCall caps a Call's response, and callWait how long it may take.
const (
	maxCall  = 32 << 20
	callWait = 150 * time.Second
)

// apiPath is a path a Call may post to: an endpoint of the API, no query.
var apiPath = regexp.MustCompile(`^(/[a-z0-9_-]+)+$`)

// KeyUsage asks OpenRouter what the API key has spent, and its credit
// limit; nil, with no error, on another API, which has no such endpoint.
func (c *Client) KeyUsage(ctx context.Context) (*feature.KeyUsage, error) {
	if !c.openRouter {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/key", nil)
	c.authorize(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, &statusError{resp.StatusCode, errorText(data)}
	}
	var r struct {
		Data struct {
			Usage          *float64 `json:"usage"`
			UsageDaily     *float64 `json:"usage_daily"`
			UsageWeekly    *float64 `json:"usage_weekly"`
			UsageMonthly   *float64 `json:"usage_monthly"`
			Limit          *float64 `json:"limit"`
			LimitRemaining *float64 `json:"limit_remaining"`
			LimitReset     *string  `json:"limit_reset"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, errors.New("unreadable key usage")
	}
	d := r.Data
	k := &feature.KeyUsage{Today: d.UsageDaily, Week: d.UsageWeekly, Month: d.UsageMonthly, Total: d.Usage, Limit: d.Limit, Remaining: d.LimitRemaining}
	if d.LimitReset != nil {
		k.Reset = *d.LimitReset
	}
	return k, nil
}

// Provider is the API's provider as server tools name it: "openrouter",
// or "" for another API.
func (c *Client) Provider() string {
	if c.openRouter {
		return "openrouter"
	}
	return ""
}

// Call posts body to path at the API, for a tool or a ctx from Meter, and
// returns the response. On OpenRouter it asks for providers that don't
// collect the data, as every request does; the cost the response reports
// is added to the reply of the Ask whose tool called it, or to ctx's
// meter. Without either there is nothing to count it toward, so it
// refuses. For "/chat/completions" the model is the client's own, whatever
// body names, and on OpenRouter the cost is asked for. It is logged on
// ctx's log (logx.Ctx). The body's own reasoning settings are dropped for
// the bot's MODEL_REASONING. On OpenRouter a ctx from feature.NoReasoning
// sends "reasoning": {"enabled": false} instead, which turns off even a
// model that reasons by default; if OpenRouter refuses that (400: some
// models' reasoning can't be turned off) the request is made once more
// with the bot's setting. Elsewhere NoReasoning is ignored: leaving
// reasoning_effort out would give the model's own default, which may be
// more than the bot's, and not every API takes "none".
func (c *Client) Call(ctx context.Context, path string, body map[string]any) (json.RawMessage, error) {
	if !Metered(ctx) {
		return nil, errors.New("the model's API is called only from a tool, or metered")
	}
	if !apiPath.MatchString(path) {
		return nil, fmt.Errorf("not an endpoint a tool may call: %q", path)
	}
	body = maps.Clone(body)
	note := ""   // for the log
	off := false // reasoning is turned off, on ctx's asking
	var bots any // and the body's "reasoning" without that: the bot's own
	if body == nil {
		body = map[string]any{}
	}
	if path == "/chat/completions" {
		body["model"] = c.model // never a dearer one
		// and the bot's own reasoning effort: left unset, a model's default
		// can spend a small max_tokens on reasoning and answer nothing
		// (or, on OpenRouter, off if ctx asks: a caller may turn it off,
		// never up)
		delete(body, "reasoning")
		delete(body, "reasoning_effort")
		effort := c.reasoning != "" && c.reasoning != "none"
		switch {
		case c.openRouter:
			body["usage"] = map[string]bool{"include": true}
			if effort {
				body["reasoning"] = map[string]string{"effort": c.reasoning}
			}
			if feature.ReasoningOff(ctx) {
				bots = body["reasoning"] // nil for none
				body["reasoning"] = map[string]bool{"enabled": false}
				off, note = true, ", no reasoning"
			}
		case effort:
			body["reasoning_effort"] = c.reasoning
		}
	}
	if c.openRouter {
		p := map[string]any{} // the body's provider settings, of whatever Go type, as a JSON object
		if v, ok := body["provider"]; ok && v != nil {
			raw, err := json.Marshal(v)
			if err != nil || json.Unmarshal(raw, &p) != nil || p == nil {
				return nil, errors.New("provider must be a JSON object")
			}
		}
		p["data_collection"] = "deny"
		body["provider"] = p
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	data, err := c.postTo(ctx, path, payload, callWait, maxCall)
	if se, ok := errors.AsType[*statusError](err); off && ok && se.code == 400 && ctx.Err() == nil {
		// Some models' reasoning can't be turned off: ask as the bot would.
		logx.Ctx(ctx).Infof("api %s refused no reasoning (%v), asking with the bot's", path, err)
		if bots == nil {
			delete(body, "reasoning")
		} else {
			body["reasoning"] = bots
		}
		note = ""
		if payload, err = json.Marshal(body); err != nil {
			return nil, err
		}
		data, err = c.postTo(ctx, path, payload, callWait, maxCall)
	}
	if err != nil {
		return nil, err
	}
	var usage struct {
		Usage struct {
			Cost *float64 `json:"cost"`
		} `json:"usage"`
	}
	json.Unmarshal(data, &usage) // a response without usage costs nothing known
	cost := 0.0
	if usage.Usage.Cost != nil {
		cost = *usage.Usage.Cost
	}
	addSpend(ctx, cost, usage.Usage.Cost != nil)
	logx.Ctx(ctx).Infof("api %s %.1fs, %d KB, $%.3f%s", path, time.Since(start).Seconds(), len(data)>>10, cost, note)
	return data, nil
}

// rejected is err as ErrImages if the first request carried images and an
// API other than OpenRouter's refused it as malformed (400 or 422; other
// 4xx codes are about the key, the credit, the rate, the model id, a
// timeout or the size), else as ErrFiles if it carried files, else as
// ErrTools if it carried tools; any other error is left as it is.
func (c *Client) rejected(err error, images, files, tools bool) error {
	if se, ok := errors.AsType[*statusError](err); c.openRouter || !ok || se.code != 400 && se.code != 422 {
		return err
	}
	switch {
	case images:
		return fmt.Errorf("%w: %v", ErrImages, err)
	case files:
		return fmt.Errorf("%w: %v", ErrFiles, err)
	case tools:
		return fmt.Errorf("%w: %v", ErrTools, err)
	}
	return err
}

// run runs one function tool and logs how it went, never its arguments or
// result.
func run(ctx context.Context, t feature.Tool, args string) (out string, pics []feature.Picture, err error) {
	l := logx.Ctx(ctx)
	if t.Run == nil {
		l.Warnf("model called a tool it wasn't offered")
		return "error: there is no such tool", nil, errors.New("unknown tool")
	}
	start := time.Now()
	defer func() {
		if recover() != nil {
			out, pics, err = "", nil, errors.New("the tool failed")
		}
		if err != nil {
			l.Warnf("tool %s failed after %.1fs: %v", t.Name, time.Since(start).Seconds(), err)
			l.Debugf("tool %s arguments were %d bytes", t.Name, len(args))
		} else {
			l.Infof("tool %s %.1fs", t.Name, time.Since(start).Seconds())
		}
	}()
	return t.Run(ctx, args)
}

// request makes one chat completions request. On OpenRouter it routes only
// to providers that don't collect the data, asks for the cost to be
// reported, and has a PDF read by pdfEngine for a model that can't read
// files itself.
func (c *Client) request(ctx context.Context, msgs []message, tools []any, choice string, pdf bool) (answer, error) {
	body := map[string]any{"model": c.model, "messages": msgs}
	effort := c.reasoning != "" && c.reasoning != "none"
	switch {
	case c.openRouter:
		body["provider"] = map[string]string{"data_collection": "deny"}
		body["usage"] = map[string]bool{"include": true}
		if pdf && !c.nativeFiles {
			body["plugins"] = []any{map[string]any{"id": "file-parser", "pdf": map[string]string{"engine": pdfEngine}}}
		}
		if effort {
			body["reasoning"] = map[string]string{"effort": c.reasoning}
		}
	case effort:
		body["reasoning_effort"] = c.reasoning // the standard parameter
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if choice != "" {
		body["tool_choice"] = map[string]any{"type": "function", "function": map[string]string{"name": choice}}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return answer{}, err
	}
	data, err := c.post(ctx, payload)
	if err != nil {
		return answer{}, err
	}
	var r struct {
		Choices []struct {
			Message struct {
				Content     string          `json:"content"`
				ToolCalls   []toolCall      `json:"tool_calls"`
				Annotations json.RawMessage `json:"annotations"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens        int            `json:"prompt_tokens"`
			CompletionTokens    int            `json:"completion_tokens"`
			Cost                *float64       `json:"cost"`            // OpenRouter's
			ServerToolUse       map[string]int `json:"server_tool_use"` // uses of each server tool
			PromptTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(data, &r) != nil {
		return answer{}, errors.New("malformed response") // not the error: it can quote the body
	}
	a := answer{input: r.Usage.PromptTokens, cached: r.Usage.PromptTokensDetails.CachedTokens,
		output: r.Usage.CompletionTokens, costed: r.Usage.Cost != nil}
	for _, n := range r.Usage.ServerToolUse {
		a.serverTools = a.serverTools || n > 0
	}
	if a.costed {
		a.cost = *r.Usage.Cost
	}
	if len(r.Choices) > 0 {
		a.text = strings.TrimSpace(r.Choices[0].Message.Content)
		a.calls = r.Choices[0].Message.ToolCalls
		if an := r.Choices[0].Message.Annotations; len(an) > 0 && string(an) != "null" {
			a.annotations = an
			var notes []struct{ Type string }
			json.Unmarshal(an, &notes) // other shapes are just not citations
			for _, n := range notes {
				a.serverTools = a.serverTools || n.Type == "url_citation" // a page a server tool found, cited
			}
		}
	}
	return a, nil
}

// post sends payload to chat completions and returns the body of a 200
// response. A network error, 429 or 5xx gets one retry.
func (c *Client) post(ctx context.Context, payload []byte) ([]byte, error) {
	return c.postTo(ctx, "/chat/completions", payload, 90*time.Second, 4<<20)
}

// postTo sends payload to path, waiting at most wait, and returns the body
// of a 200 response, at most limit bytes. A network error, 429 or 5xx gets
// one retry.
func (c *Client) postTo(ctx context.Context, path string, payload []byte, wait time.Duration, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for attempt := 1; ; attempt++ {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(payload))
		c.authorize(req)
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.http.Do(req)
		if err == nil {
			data, _ := io.ReadAll(io.LimitReader(resp.Body, limit+1))
			resp.Body.Close()
			if int64(len(data)) > limit {
				return nil, fmt.Errorf("response over %d bytes", limit)
			}
			if resp.StatusCode == http.StatusOK {
				return data, nil
			}
			err = &statusError{resp.StatusCode, errorText(data)}
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
				return nil, err
			}
		}
		if attempt == 2 || ctx.Err() != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
		case <-time.After(c.retry):
		}
	}
}

func (c *Client) authorize(req *http.Request) {
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
}

// errorText is the message in an API error body, for the log. Only the
// message is kept: other fields can quote the request (moderation errors
// include the flagged input).
func errorText(data []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &e) != nil {
		return "(unreadable error body)"
	}
	return cmp.Or(txt.Clamp(e.Error.Message, 200), "(no message)")
}

// Capabilities reads from OpenRouter's model list whether the model takes
// images and audio, reads files itself, and can call tools. PDFs are always
// taken there: one the model can't read is read for it (pdfEngine). If the
// list can't tell, images and audio are off (sending them would fail every
// such message) and tools stay on. Any other API has no list, so all are
// assumed until a request carrying them is rejected (ErrImages, ErrFiles,
// ErrTools). Either way it says so.
func (c *Client) Capabilities(ctx context.Context) Caps {
	caps, err := c.Check(ctx)
	if err != nil {
		logx.Warnf("%v; images and audio are off", err)
	}
	return caps
}

// Check is Capabilities, with an error, and images and audio off, if the
// model isn't on OpenRouter's list or the list can't be read.
func (c *Client) Check(ctx context.Context) (Caps, error) {
	if !c.openRouter {
		logx.Noticef("only OpenRouter's model list says what a model supports, so images, files and tools are on until the API rejects them")
		return Caps{Images: true, Audio: true, PDFs: true, CallsTools: true}, nil
	}
	unknown := Caps{PDFs: true, CallsTools: true}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/models", nil)
	c.authorize(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return unknown, fmt.Errorf("could not check what %s supports: %w", c.model, err)
	}
	defer resp.Body.Close()
	var r struct {
		Data []struct {
			ID           string `json:"id"`
			Architecture struct {
				InputModalities []string `json:"input_modalities"`
			} `json:"architecture"`
			SupportedParameters []string `json:"supported_parameters"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK {
		return unknown, fmt.Errorf("could not check what %s supports: status %d", c.model, resp.StatusCode)
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&r) != nil {
		return unknown, fmt.Errorf("could not check what %s supports: the model list couldn't be read", c.model)
	}
	for _, m := range r.Data {
		if m.ID == c.model {
			in := m.Architecture.InputModalities
			c.nativeFiles = slices.Contains(in, "file")
			return Caps{Images: slices.Contains(in, "image"), Audio: slices.Contains(in, "audio"), PDFs: true,
				CallsTools: slices.Contains(m.SupportedParameters, "tools")}, nil
		}
	}
	return unknown, fmt.Errorf("MODEL is %q, but OpenRouter has no model with that ID; if it's a typo, replies will fail", c.model)
}

// Model and Reasoning are the model's ID and reasoning effort.
func (c *Client) Model() string     { return c.model }
func (c *Client) Reasoning() string { return c.reasoning }

// With is a client of the same API for another model, or the same one, at
// reasoning. For another model, Check it before it is used; c isn't
// changed.
func (c *Client) With(model, reasoning string) *Client {
	n := *c
	n.nativeFiles = c.nativeFiles && model == c.model
	n.model, n.reasoning = model, reasoning
	return &n
}
