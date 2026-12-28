package bot

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

const (
	botID   = "00000000-0000-4000-8000-000000000000"
	aliceID = "11111111-1111-4111-8111-111111111111"
	bobID   = "22222222-2222-4222-8222-222222222222"
	groupID = "Z3JvdXA="
)

// harness is a bot on a fake network and a fake model API.
type harness struct {
	t    *testing.T
	b    *Bot
	net  *fakeNet
	logs *logx.Buffer

	mu      sync.Mutex
	asks    []map[string]any       // every model request body
	answers []func() (int, string) // queued model answers; then "ok"
	hold    chan struct{}          // while set, the model waits on it
	tools   bool                   // the model can call tools
	lists   int                    // model list requests
}

// fakeNet is the chat network, in memory. Its rules stand in for Signal's,
// which the signal package tests: a group's members are Alice and Bob,
// "@Botty " starts a mention of the bot in a delivered message, and an
// unaddressed DM is nothing to the core.
type fakeNet struct {
	id      chan struct{} // closed once the bot is connected
	running chan struct{} // closed once Run is receiving
	handle  func(Received)
	sent    chan sent // what the bot sends, in order
	mu      sync.Mutex
	typing  int                                             // Typing calls
	stopped int                                             // their stops called
	fetched []string                                        // the media IDs fetched
	sends   atomic.Int64                                    // Send calls, for their timestamps
	down    atomic.Bool                                     // Up says no
	fail    atomic.Bool                                     // while set, Send fails: nothing is sent
	watch   Watch                                           // what Watch was told
	buttons bool                                            // it shows markup
	fits    func(text string, known map[string]string) bool // its Caps.Fits, if set
	refuses string                                          // an emoji React refuses: nothing is sent
	fails   string                                          // an emoji whose reaction fails otherwise: nothing is sent
	gated   string                                          // a user whose DM the DM gate refuses: Reachable says no
	refused []feature.Chat                                  // RefuseDM's chats, in order
}

// RefuseDM records a DM the core refused, as a network logs it.
func (n *fakeNet) RefuseDM(chat feature.Chat) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.refused = append(n.refused, chat)
}

// refusedDMs is what RefuseDM was told.
func (n *fakeNet) refusedDMs() []feature.Chat {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.refused)
}

type sent struct {
	chat   feature.Chat
	text   string
	images []feature.Picture
	known  map[string]string
	reply  int64
	clips  *feature.Clips
	markup feature.Markup
	edit   int64 // the message an Edit replaced
}

func (n *fakeNet) Watch(w Watch) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.watch = w
}

func (n *fakeNet) Run(ctx context.Context, handle func(Received)) {
	n.handle = handle
	close(n.running)
	<-ctx.Done()
}

func (n *fakeNet) WaitID(ctx context.Context) string {
	select {
	case <-n.id:
		return botID
	case <-ctx.Done():
		return ""
	}
}

// Send returns one timestamp per call, counting up from 5000, or none
// while fail is set.
func (n *fakeNet) Send(chat feature.Chat, text string, images []feature.Picture, known map[string]string, replyTo int64, clips *feature.Clips, mk feature.Markup) []int64 {
	if n.fail.Load() {
		return nil
	}
	n.sent <- sent{chat: chat, text: text, images: images, known: known, reply: replyTo, clips: clips, markup: mk}
	return []int64{5000 + n.sends.Add(1)}
}

// Edit replaces the message in place, or fails while fail is set.
func (n *fakeNet) Edit(chat feature.Chat, ts int64, text string, images []feature.Picture, known map[string]string, clips *feature.Clips, mk feature.Markup) []int64 {
	if n.fail.Load() {
		return nil
	}
	n.sent <- sent{chat: chat, text: text, images: images, known: known, markup: mk, edit: ts}
	return []int64{ts}
}

func (n *fakeNet) Caps() feature.Caps {
	if n.buttons {
		return feature.Caps{Buttons: true, Keyboard: true, Silent: true, EditMedia: true, Pin: true, Fits: n.fits}
	}
	return feature.Caps{Fits: n.fits}
}

// React is sent as "react <emoji> to <sender>@<timestamp>", the sender
// "bot" for the bot's own message; one it refuses, or whose reaction
// fails, sends nothing.
func (n *fakeNet) React(chat feature.Chat, msg feature.Message, emoji string) (on, refused bool) {
	n.mu.Lock()
	refused, failed := emoji == n.refuses && emoji != "", emoji == n.fails && emoji != ""
	n.mu.Unlock()
	if refused || failed {
		return false, refused
	}
	sender := msg.Sender
	if msg.Bot {
		sender = "bot"
	}
	n.sent <- sent{chat: chat, text: fmt.Sprintf("react %s to %s@%d", emoji, sender, msg.Timestamp)}
	return true, false
}

func (n *fakeNet) Typing(feature.Chat) func() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.typing++
	return func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.stopped++
	}
}

func (n *fakeNet) Delivered(ctx context.Context, msg feature.Message) (Ready, bool) {
	if n.WaitID(ctx) == "" || msg.Chat.GroupID != "" && msg.Chat.GroupID != groupID {
		return Ready{}, false
	}
	var r Ready
	if msg.Chat.GroupID != "" {
		r.Members = []Member{{Name: "Alice", ID: aliceID}, {Name: "Bob", ID: bobID}}
	}
	msg.Name = cmp.Or(msg.Name, map[string]string{aliceID: "Alice", bobID: "Bob"}[msg.Sender])
	msg.Text, r.Mentioned = strings.CutPrefix(msg.Text, "@Botty ")
	r.Message = msg
	return r, true
}

// Reachable is the group, and the DMs of Alice and Bob, unless gated.
func (n *fakeNet) Reachable(_ context.Context, chat feature.Chat) bool {
	if chat.GroupID != "" {
		return chat.GroupID == groupID
	}
	n.mu.Lock()
	gated := n.gated
	n.mu.Unlock()
	return (chat.User == aliceID || chat.User == bobID) && chat.User != gated
}

func (n *fakeNet) Up(context.Context) bool { return !n.down.Load() }

func (n *fakeNet) Name() string    { return "fake" }
func (n *fakeNet) BotName() string { return "Botty" }

// Prompt is Signal's, so the golden prompt holds with no features.
func (n *fakeNet) Prompt() string {
	return "This is a Signal chat. Past about 2000 characters, a message shows only its start until the reader taps Read more, so put the answer first."
}

func (n *fakeNet) Media(_ context.Context, msg feature.Message, i int) ([]byte, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.fetched = append(n.fetched, msg.Media[i].ID)
	return png, nil
}

func (n *fakeNet) Groups(context.Context, string) ([]feature.Group, error) { return nil, nil }

func (n *fakeNet) Redact(text string) string { return text }

// options for start.
type options struct {
	tools    bool
	otherAPI bool // the fake model API is not taken for OpenRouter's
	waitID   bool // the bot isn't connected until the test closes h.net.id
	buttons  bool // the network shows markup
	features func(*Bot)
	cfg      func(*config.Config)
	wrap     func(*fakeNet) Network                          // if set, the bot's network is this, around the fake
	fits     func(text string, known map[string]string) bool // the network's Caps.Fits
}

// start runs a bot on the fakes. Everything it started has stopped by the
// time the test ends.
func start(t *testing.T, o options) *harness {
	t.Helper()
	h := &harness{t: t, logs: &logx.Buffer{}, tools: o.tools,
		net: &fakeNet{id: make(chan struct{}), running: make(chan struct{}), sent: make(chan sent, 64), buttons: o.buttons, fits: o.fits}}
	t.Cleanup(logx.SetOutput(h.logs, h.logs, true))
	if !o.waitID {
		close(h.net.id)
	}
	srv := httptest.NewServer(http.HandlerFunc(h.model))
	t.Cleanup(srv.Close)

	cfg := &config.Config{APIURL: srv.URL, APIKey: "k", Model: "test/test-model", Reasoning: "low", ToolLinger: 2,
		MaxConcurrency: 4, HistoryMax: 20, Test: &config.Test{}}
	if u, _ := url.Parse(srv.URL); !o.otherAPI {
		cfg.Test.OpenRouter = u.Hostname() // the fake is OpenRouter
	}
	t.Setenv("DAILY_BUDGET", "0")
	if o.cfg != nil {
		o.cfg(cfg)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var net Network = h.net
	if o.wrap != nil {
		net = o.wrap(h.net)
	}
	h.b = New(ctx, cfg, net)
	if o.features != nil {
		o.features(h.b)
	}
	done := make(chan struct{})
	go func() { defer close(done); h.b.Run() }()
	t.Cleanup(func() {
		h.release()
		if !h.b.closing.Load() {
			h.b.Shutdown(5 * time.Second)
		}
		cancel()
		<-done
	})
	<-h.net.running
	return h
}

// model is the fake model API, OpenRouter's unless otherAPI.
func (h *harness) model(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		h.mu.Lock()
		h.lists++
		h.mu.Unlock()
		params := `[]`
		if h.tools {
			params = `["tools"]`
		}
		fmt.Fprintf(w, `{"data":[{"id":"test/test-model","architecture":{"input_modalities":["text","image"]},"supported_parameters":%s},{"id":"test/other-model","architecture":{"input_modalities":["text"]},"supported_parameters":[]}]}`, params)
		return
	}
	var body map[string]any
	data, _ := io.ReadAll(r.Body)
	json.Unmarshal(data, &body)
	h.mu.Lock()
	h.asks = append(h.asks, body)
	hold := h.hold
	answer := func() (int, string) { return 200, reply("ok") }
	if len(h.answers) > 0 {
		answer, h.answers = h.answers[0], h.answers[1:]
	}
	h.mu.Unlock()
	if hold != nil {
		<-hold
	}
	status, resp := answer()
	w.WriteHeader(status)
	io.WriteString(w, resp)
}

// reply is a model answer with text.
func reply(text string) string {
	b, _ := json.Marshal(text)
	return `{"choices":[{"message":{"content":` + string(b) + `}}],"usage":{"prompt_tokens":10,"completion_tokens":2,"cost":0.001}}`
}

// answer queues the model's next answers.
func (h *harness) answer(as ...func() (int, string)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.answers = append(h.answers, as...)
}

func text(s string) func() (int, string) { return func() (int, string) { return 200, reply(s) } }

// holdModel makes the model wait until release.
func (h *harness) holdModel() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hold = make(chan struct{})
}

func (h *harness) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hold != nil {
		close(h.hold)
		h.hold = nil
	}
}

// receive hands m to the bot as the network would: an addressed message
// to be loaded in its slot, where the names it shows are learned; other
// group messages as they are; an unaddressed DM not at all; and before the
// bot is connected, any message to wait in its slot.
func (h *harness) receive(m feature.Message) {
	load := func(ctx context.Context, learn func(name, id string)) (feature.Message, bool) {
		if h.net.WaitID(ctx) == "" {
			return feature.Message{}, false
		}
		if m.Addressed && m.Chat.GroupID != "" && m.Name != "" {
			learn(m.Name, m.Sender)
		}
		return m, m.Addressed || m.Chat.GroupID != ""
	}
	var r Received = Chatter{Message: m}
	select {
	case <-h.net.id:
		switch {
		case m.Addressed:
			r = Incoming{Chat: m.Chat, Load: load}
		case m.Chat.GroupID == "":
			return
		}
	default:
		r = Incoming{Chat: m.Chat, Load: load}
	}
	h.net.handle(r)
}

func dm(text string) feature.Message {
	return feature.Message{Chat: feature.Chat{User: aliceID}, Sender: aliceID, Name: "Alice", Text: text, Addressed: true}
}

func atBot(text string) feature.Message {
	return feature.Message{Chat: feature.Chat{GroupID: groupID}, Sender: aliceID, Name: "Alice", Text: text, Addressed: true}
}

func chatter(text string) feature.Message {
	return feature.Message{Chat: feature.Chat{GroupID: groupID}, Sender: bobID, Name: "Bob", Text: text}
}

// with adds images to m.
func with(m feature.Message, ids ...string) feature.Message {
	for _, id := range ids {
		m.Media = append(m.Media, feature.Media{ID: id})
	}
	return m
}

// refuse has the network refuse emoji as a reaction.
func (h *harness) refuse(emoji string) {
	h.net.mu.Lock()
	defer h.net.mu.Unlock()
	h.net.refuses = emoji
}

// failReact has the network's reaction with emoji fail, other than by
// refusing the emoji.
func (h *harness) failReact(emoji string) {
	h.net.mu.Lock()
	defer h.net.mu.Unlock()
	h.net.fails = emoji
}

// nextSend is the next message the bot sends.

func (h *harness) nextSend() sent {
	h.t.Helper()
	select {
	case s := <-h.net.sent:
		return s
	case <-time.After(5 * time.Second):
		h.t.Fatalf("nothing sent; logs:\n%s", h.logs)
		return sent{}
	}
}

// noSend checks that the bot sends nothing more for a moment.
func (h *harness) noSend() {
	h.t.Helper()
	select {
	case s := <-h.net.sent:
		h.t.Fatalf("sent %+v", s)
	case <-time.After(100 * time.Millisecond):
	}
}

// stopped is how many of the Typing calls' stops were called.
func (h *harness) stopped() int {
	h.net.mu.Lock()
	defer h.net.mu.Unlock()
	return h.net.stopped
}

func (h *harness) typing() int {
	h.net.mu.Lock()
	defer h.net.mu.Unlock()
	return h.net.typing
}

// ask receives m and returns the model request and the reply sent.
func (h *harness) ask(m feature.Message) (map[string]any, sent) {
	h.t.Helper()
	n := len(h.requests())
	h.receive(m)
	s := h.nextSend()
	rs := h.requests()
	if len(rs) != n+1 {
		h.t.Fatalf("%d model requests, want %d", len(rs), n+1)
	}
	return rs[n], s
}

func (h *harness) requests() []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]map[string]any(nil), h.asks...)
}

func (h *harness) eventually(what string, ok func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s; logs:\n%s", what, h.logs)
		}
	}
}

// settle waits until no work is in flight.
func (h *harness) settle() {
	h.t.Helper()
	h.eventually("the bot to finish", func() bool { return len(h.b.slots) == 0 })
}

// system and history read a model request.
func system(r map[string]any) string { return messages(r)[0]["content"].(string) }

func messages(r map[string]any) []map[string]any {
	var out []map[string]any
	for _, m := range r["messages"].([]any) {
		out = append(out, m.(map[string]any))
	}
	return out
}

// contents is each message's text after the system prompt, as "role: text".
func contents(r map[string]any) []string {
	var out []string
	for _, m := range messages(r)[1:] {
		c, ok := m["content"].(string)
		if !ok { // content parts: the text first
			c = m["content"].([]any)[0].(map[string]any)["text"].(string)
		}
		out = append(out, m["role"].(string)+": "+c)
	}
	return out
}

func toolNames(r map[string]any) []string {
	var out []string
	ts, _ := r["tools"].([]any)
	for _, t := range ts {
		if f, ok := t.(map[string]any)["function"].(map[string]any); ok {
			out = append(out, fmt.Sprint(f["name"]))
		} else { // a server tool is its type, e.g. "openrouter:served"
			out = append(out, fmt.Sprint(t.(map[string]any)["type"]))
		}
	}
	return out
}

func equal(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s:\n got  %q\n want %q", what, got, want)
	}
}
