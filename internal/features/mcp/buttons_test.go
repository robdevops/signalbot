package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/feature/featuretest"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// pressConn answers each tools/call with result, after wait, and records
// the calls.
type pressConn struct {
	mu     sync.Mutex
	calls  []map[string]any
	result string
	wait   time.Duration
	err    error
}

func (c *pressConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	b, _ := json.Marshal(params)
	var p map[string]any
	json.Unmarshal(b, &p)
	c.mu.Lock()
	c.calls = append(c.calls, p)
	res, wait, err := c.result, c.wait, c.err
	c.mu.Unlock()
	select {
	case <-time.After(wait):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return json.RawMessage(res), err
}

func (c *pressConn) notify(context.Context, string, any) error { return nil }

func (c *pressConn) last() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.calls) == 0 {
		return nil
	}
	return c.calls[len(c.calls)-1]
}

// buttonAddon is an addon in every chat whose tool "press" is for the bot
// alone and "both" for the model too, on a host whose network shows
// buttons if buttons.
func buttonAddon(c conn, buttons bool) (*addon, *featuretest.Host) {
	h := featuretest.New()
	h.Bot.Caps.Buttons = buttons
	a := newAddon("game", "Game", addonConfig{DMs: true, Chats: []string{"all"}, Names: true, Handles: true}, bytes.Repeat([]byte{7}, secretSize), c,
		map[string]bool{"cmd": true, "press": true, "both": true})
	a.only = map[string]bool{"cmd": true, "press": true, "both": false}
	a.host = h
	return a, h
}

// lobby is a direct result with one row of buttons calling onPress.
func lobby(onPress string, row ...ext.Button) string {
	r := ext.Text("GeoGuess starts in 60s: react to join.")
	r.Meta = &ext.ResultMeta{Buttons: [][]ext.Button{row}, OnPress: onPress}
	b, _ := json.Marshal(r)
	return string(b)
}

var startRow = []ext.Button{{Label: "▶️ Start", Data: "start:g1"}, {Label: "✖️ Cancel", Data: "cancel:g1"}, {Label: "⏱ +30s", Data: "wait:g1"}}

// A result's buttons are checked, and left off, with the answer still
// sent, if they break the rules or the chat's network shows none.
func TestAddonMarkup(t *testing.T) {
	ok := ext.Button{Label: "a", Data: "a"}
	rows := func(n, per int) [][]ext.Button {
		out := make([][]ext.Button, n)
		for i := range out {
			for j := range per {
				out[i] = append(out[i], ext.Button{Label: "a", Data: fmt.Sprint(i, j)})
			}
		}
		return out
	}
	// A network's own limits, which the context tells the addon.
	big, h := buttonAddon(nil, true)
	if c := big.context(in(inA, "/geo"), time.Now()); c.MaxButtons != 25 || c.ButtonRows != 5 {
		t.Errorf("a network with no limits of its own: context %+v", c)
	}
	h.Bot.Caps.MaxButtons, h.Bot.Caps.ButtonRows = 30, 20
	if c := big.context(in(inA, "/geo"), time.Now()); c.MaxButtons != 30 || c.ButtonRows != 20 {
		t.Errorf("a network with limits: context %+v", c)
	}
	for _, c := range []struct {
		n, per int
		why    string
	}{{15, 2, ""}, {20, 1, ""}, {6, 5, ""}, {16, 2, "more than 30 buttons"}, {21, 1, "more than 20 rows"}, {1, 6, "more than 20 rows of 5 buttons"}} {
		mk, why := big.addonRows(inA, rows(c.n, c.per))
		if c.why == "" && (why != "" || len(mk.Buttons) != c.n) || !strings.Contains(why, c.why) {
			t.Errorf("%d rows of %d: %d rows, %q", c.n, c.per, len(mk.Buttons), why)
		}
	}
	h.Bot.Caps.Buttons = false
	if c := big.context(in(inA, "/geo"), time.Now()); c.MaxButtons != 0 || c.ButtonRows != 0 {
		t.Errorf("a network without buttons: context %+v", c)
	}
	for _, c := range []struct {
		name    string
		buttons [][]ext.Button
		onPress string
		why     string
	}{
		{"fine", [][]ext.Button{startRow}, "press", ""},
		{"five of five", rows(5, 5), "press", ""},
		{"a 40-character label", [][]ext.Button{{{Label: strings.Repeat("é", 40), Data: strings.Repeat("x", 64)}}}, "press", ""},
		{"no onPress", [][]ext.Button{{ok}}, "", "buttons without onPress"},
		{"no buttons", nil, "press", "buttons without onPress"},
		{"onPress for the model too", [][]ext.Button{{ok}}, "both", "isn't one of its tools for the bot alone"},
		{"onPress unknown", [][]ext.Button{{ok}}, "nope", "isn't one of its tools for the bot alone"},
		{"six rows", rows(6, 1), "press", "more than 5 rows"},
		{"six in a row", rows(1, 6), "press", "more than 5 rows"},
		{"an empty row", [][]ext.Button{{ok}, {}}, "press", "more than 5 rows"},
		{"an empty label", [][]ext.Button{{{Label: "", Data: "a"}}}, "press", "label or data"},
		{"a long label", [][]ext.Button{{{Label: strings.Repeat("x", 41), Data: "a"}}}, "press", "label or data"},
		{"a label with space", [][]ext.Button{{{Label: " a", Data: "a"}}}, "press", "label or data"},
		{"empty data", [][]ext.Button{{{Label: "a", Data: ""}}}, "press", "label or data"},
		{"long data", [][]ext.Button{{{Label: "a", Data: strings.Repeat("é", 33)}}}, "press", "label or data"},
		{"the same data twice", [][]ext.Button{{{Label: "a", Data: "noop"}}, {{Label: "b", Data: "noop"}}}, "press", "two buttons with the same data"},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, _ := buttonAddon(nil, true)
			var r toolResult
			r.Meta.Buttons, r.Meta.OnPress = c.buttons, c.onPress
			var log logx.Buffer
			restore := logx.SetOutput(&log, &log, true)
			mk, tool := a.markup(logx.L{}, inA, r.Meta.Buttons, r.Meta.OnPress)
			restore()
			if c.why == "" {
				if tool != c.onPress || len(mk.Buttons) != len(c.buttons) || log.String() != "" {
					t.Errorf("markup %+v, %q; log %q", mk, tool, log.String())
				}
				return
			}
			if tool != "" || len(mk.Buttons) != 0 || !strings.Contains(log.String(), "MCP server game: buttons left off: ") || !strings.Contains(log.String(), c.why) {
				t.Errorf("markup %+v, %q; log %q", mk, tool, log.String())
			}
		})
	}
	a, _ := buttonAddon(nil, false)
	var r toolResult
	r.Meta.Buttons, r.Meta.OnPress = [][]ext.Button{startRow}, "press"
	if mk, tool := a.markup(logx.L{}, inA, r.Meta.Buttons, r.Meta.OnPress); len(mk.Buttons) != 0 || tool != "" {
		t.Errorf("buttons where the network has none: %+v", mk)
	}
}

// A direct answer gets its buttons where the network shows them, and is
// the same answer without them where it doesn't.
func TestDirectButtons(t *testing.T) {
	for _, buttons := range []bool{true, false} {
		c := &pressConn{result: lobby("press", startRow...)}
		a, _ := buttonAddon(c, buttons)
		act := a.direct(context.Background(), in(inA, "/geo"), "geo", chatCommand{Tool: "cmd", Direct: true}, "")
		if act.Answer != "GeoGuess starts in 60s: react to join." {
			t.Errorf("buttons %v: answer %q", buttons, act.Answer)
		}
		want := 0
		if buttons {
			want = 1
		}
		if len(act.Markup.Buttons) != want || want == 1 && (len(act.Markup.Buttons[0]) != 3 || act.Markup.Buttons[0][2] != (feature.Button{Label: "⏱ +30s", Data: "wait:g1"})) {
			t.Errorf("buttons %v: markup %+v", buttons, act.Markup)
		}
		act.OnSent([]int64{100, 101}, false)
		a.mu.Lock()
		kept := slices.Clone(a.presses)
		a.mu.Unlock()
		if buttons && (len(kept) != 1 || kept[0].Sent != 101 || kept[0].Tool != "press" || kept[0].Chat != inA) || !buttons && len(kept) != 0 {
			t.Errorf("buttons %v: kept %+v", buttons, kept)
		}
	}
}

// A press under an answer's buttons calls its onPress tool with the
// button's data and the presser's context, and shows the result's text.
func TestAddonPress(t *testing.T) {
	c := &pressConn{result: lobby("press", startRow...)}
	a, h := buttonAddon(c, true)
	h.OnPress(a.press)
	act := a.direct(context.Background(), in(inA, "/geo"), "geo", chatCommand{Tool: "cmd", Direct: true}, "")
	act.OnSent([]int64{100, 101}, false)

	c.mu.Lock()
	c.result = `{"content":[{"type":"text","text":"Starting!"}]}`
	c.mu.Unlock()
	answer, ok := h.Press(context.Background(), feature.Press{Chat: inA, By: feature.Person{ID: "bob-id", Name: "Bob", Handle: "bob_b"}, Sent: 101, Data: "start:g1"})
	if !ok || answer != "Starting!" {
		t.Fatalf("press: %q, %v", answer, ok)
	}
	call := c.last()
	if call["name"] != "press" {
		t.Errorf("called %v", call["name"])
	}
	if args, _ := json.Marshal(call["arguments"]); string(args) != `{"press":"start:g1"}` {
		t.Errorf("arguments %s", args)
	}
	var cc ext.Context
	b, _ := json.Marshal(call["_meta"].(map[string]any)[ext.KeyContext])
	json.Unmarshal(b, &cc)
	if cc.Sender != a.userID(inA, "bob-id") || cc.Chat != a.chatID(inA) || !strings.HasPrefix(cc.Ref, "r_") || !cc.Group || !cc.Addressed ||
		cc.Name != "Bob" || cc.Handle != "bob_b" || cc.Deadline == 0 {
		t.Errorf("context %+v", cc)
	}
	if !a.leases[a.chatID(inA)].Expires.After(a.now()) {
		t.Error("a press leased no chat")
	}

	// Under the answer's first message, another chat's, or one never sent:
	// not the addon's.
	for _, p := range []feature.Press{{Chat: inA, By: feature.Person{ID: "bob-id"}, Sent: 100, Data: "start:g1"},
		{Chat: inB, By: feature.Person{ID: "bob-id"}, Sent: 101, Data: "start:g1"},
		{Chat: inA, By: feature.Person{ID: "bob-id"}, Sent: 999, Data: "start:g1"}} {
		if answer, ok := a.press(context.Background(), p); ok || answer != "" {
			t.Errorf("press %+v: %q, %v", p, answer, ok)
		}
	}

	// A long answer is cut to a toast; a failure is told in words.
	c.mu.Lock()
	c.result = `{"content":[{"type":"text","text":"` + strings.Repeat("x", 500) + `"}]}`
	c.mu.Unlock()
	if answer, _ := a.press(context.Background(), feature.Press{Chat: inA, By: feature.Person{ID: "bob-id"}, Sent: 101, Data: "wait:g1"}); len([]rune(answer)) > maxToast {
		t.Errorf("toast of %d characters", len([]rune(answer)))
	}
	c.mu.Lock()
	c.result, c.err = "", errors.New("down")
	c.mu.Unlock()
	if answer, ok := a.press(context.Background(), feature.Press{Chat: inA, By: feature.Person{ID: "bob-id"}, Sent: 101, Data: "wait:g1"}); !ok || answer != "Game couldn't do that just now." {
		t.Errorf("failure: %q, %v", answer, ok)
	}

	// A tool no longer for the bot alone, such as after a restart, is
	// refused.
	c.mu.Lock()
	c.err, c.calls = nil, nil
	c.mu.Unlock()
	a.only["press"] = false
	if answer, ok := a.press(context.Background(), feature.Press{Chat: inA, By: feature.Person{ID: "bob-id"}, Sent: 101, Data: "start:g1"}); !ok || answer != "" || c.last() != nil {
		t.Errorf("refused tool: %q, %v, calls %v", answer, ok, c.calls)
	}
}

// A press that takes too long is given up on.
func TestAddonPressTimeout(t *testing.T) {
	defer func(d time.Duration) { pressTimeout = d }(pressTimeout)
	pressTimeout = 50 * time.Millisecond
	c := &pressConn{result: `{"content":[]}`, wait: time.Second}
	a, _ := buttonAddon(c, true)
	a.keepPress(pressPost{Chat: inA, Sent: 7, Tool: "press"})
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	ctx := context.Background()
	if answer, ok := a.press(ctx, feature.Press{Chat: inA, By: feature.Person{ID: "bob-id"}, Sent: 7, Data: "start:g1"}); !ok || answer != "Game couldn't do that just now." {
		t.Errorf("press: %q, %v", answer, ok)
	}
	if l := log.String(); !strings.Contains(l, "MCP server game: a press called press: no answer in time") || strings.Contains(l, "bob") || strings.Contains(l, "start:g1") {
		t.Errorf("log %q", l)
	}
}

// Posts with buttons are kept for a day, the newest maxPressPosts.
func TestKeepPress(t *testing.T) {
	a, _ := buttonAddon(nil, true)
	now := time.Now()
	a.now = func() time.Time { return now }
	for i := range maxPressPosts + 5 {
		a.keepPress(pressPost{Chat: inA, Sent: int64(i + 1), Tool: "press"})
	}
	if len(a.presses) != maxPressPosts || a.presses[0].Sent != 6 {
		t.Errorf("%d kept, the oldest %d", len(a.presses), a.presses[0].Sent)
	}
	now = now.Add(pressLife)
	if _, ok := a.press(context.Background(), feature.Press{Chat: inA, By: feature.Person{ID: "bob-id"}, Sent: 10}); ok {
		t.Error("a press under a post a day old")
	}
}

// initialize offers buttons to an addon whose bot's network shows them,
// and to no plain server.
func TestInitializeButtons(t *testing.T) {
	for _, c := range []struct {
		self botInfo
		want bool
	}{
		{botInfo{version: "v", network: "telegram", addon: true, buttons: true}, true},
		{botInfo{version: "v", network: "telegram", buttons: true}, false},
		{botInfo{version: "v", network: "signal", addon: true}, false},
	} {
		ic := &initConn{}
		if _, err := initialize(context.Background(), ic, c.self); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(ic.params, `"buttons":true`); got != c.want {
			t.Errorf("%+v: %s", c.self, ic.params)
		}
	}
}

// End to end: an addon told it has buttons answers a command with them,
// and a press under the answer calls its onPress tool, whose text is the
// toast.
func TestAddonButtonsProcess(t *testing.T) {
	h, log := startAddon(t, `{"mcpServers":{"game":`+addonServer("addon", `{"chats":["all"],"names":true}`,
		`,"chat_commands":{"lobby":{"tool":"lobby","direct":true}}`)+`}}`,
		func(h *featuretest.Host) { h.Bot.Caps.Buttons = true; h.Bot.Network = "telegram" })
	act := h.Message(context.Background(), in(inA, "/lobby"))
	if act.Answer != "Starts in 60s" || len(act.Markup.Buttons) != 1 || act.Markup.Buttons[0][0] != (feature.Button{Label: "▶️ Start", Data: "start:g1"}) {
		t.Fatalf("lobby: %+v", act)
	}
	act.OnSent([]int64{42}, false)
	answer, ok := h.Press(context.Background(), feature.Press{Chat: inA, By: feature.Person{ID: "bob-id", Name: "Bob"}, Sent: 42, Data: "start:g1"})
	if !ok || answer != "start:g1 by @Bob" {
		t.Errorf("press: %q, %v; log %s", answer, ok, log.String())
	}
	if _, ok := h.Press(context.Background(), feature.Press{Chat: inA, By: feature.Person{ID: "bob-id"}, Sent: 41, Data: "start:g1"}); ok {
		t.Error("a press under another message taken")
	}
	if l := log.String(); !strings.Contains(l, "MCP server game: a press called pressed: ok in ") || strings.Contains(l, "Bob") {
		t.Errorf("log %q", l)
	}
}

// lobbyWatch is lobby whose result also starts the watch called id.
func lobbyWatch(id string, row ...ext.Button) string {
	r := ext.Text("GeoGuess starts in 60s: react to join.")
	r.Meta = &ext.ResultMeta{Buttons: [][]ext.Button{row}, OnPress: "press",
		Watch: &ext.Watch{ID: id, Pattern: `\bgeo \d+`, Until: time.Now().Add(time.Hour).Format(time.RFC3339), Tool: "cmd"}}
	b, _ := json.Marshal(r)
	return string(b)
}

// A buttons op replaces the buttons under the addon's direct answer whose
// result started its watch, by an edit with the answer's same text, and
// presses still call its onPress; an unknown watch, or an answer sent
// where the network shows no buttons, is done with nothing posted, and
// buttons that break the rules drop the op.
func TestButtonsOp(t *testing.T) {
	c := &pressConn{result: lobbyWatch("lobby1", startRow[1:]...)}
	a, h := buttonAddon(c, true)
	a.cfg.Watch = true
	act := a.direct(context.Background(), in(inA, "/geo"), "geo", chatCommand{Tool: "cmd", Direct: true}, "")
	act.OnSent([]int64{101}, false)
	chat := a.chatID(inA)

	start := [][]ext.Button{startRow}
	if why := a.apply(ext.Op{ID: "1", Op: "buttons", Chat: chat, Watch: "lobby1", Buttons: start}); why != "" {
		t.Fatalf("dropped: %s", why)
	}
	posts := h.Posts()
	if len(posts) != 1 || posts[0].Edit != 101 || posts[0].Chat != inA || posts[0].Text != act.Answer ||
		len(posts[0].Markup.Buttons) != 1 || len(posts[0].Markup.Buttons[0]) != 3 || posts[0].Markup.Buttons[0][0] != (feature.Button{Label: "▶️ Start", Data: "start:g1"}) {
		t.Fatalf("posts %+v", posts)
	}
	posts[0].OnSent([]int64{101}, false)
	a.mu.Lock()
	kept := slices.Clone(a.presses)
	a.mu.Unlock()
	if len(kept) != 1 || kept[0].Sent != 101 || kept[0].Tool != "press" || kept[0].Edits != 1 {
		t.Errorf("kept %+v", kept)
	}
	if again := a.apply(ext.Op{ID: "1", Op: "buttons", Chat: chat, Watch: "lobby1", Buttons: start}); again != "" || len(h.Posts()) != 1 {
		t.Errorf("an op done twice: %q, %d posts", again, len(h.Posts()))
	}

	// Unknown: another watch, another chat's, an empty watch.
	for i, o := range []ext.Op{{Watch: "lobby2", Chat: chat}, {Watch: "lobby1", Chat: a.chatID(inB)}, {Chat: chat}} {
		o.ID, o.Op, o.Buttons = "u"+string(rune('0'+i)), "buttons", start
		if why := a.apply(o); why != "" || len(h.Posts()) != 1 {
			t.Errorf("%+v: %q, %d posts", o, why, len(h.Posts()))
		}
	}
	// Bad buttons.
	for i, b := range [][][]ext.Button{nil, {{}}, slices.Repeat(start, 6), {{{Label: strings.Repeat("x", 41), Data: "a"}}}, {{{Label: "a", Data: strings.Repeat("x", 65)}}}, {{{Label: "a", Data: "noop"}, {Label: "b", Data: "noop"}}}} {
		if why := a.apply(ext.Op{ID: "b" + string(rune('0'+i)), Op: "buttons", Chat: chat, Watch: "lobby1", Buttons: b}); !strings.HasPrefix(why, "buttons ops with ") || len(h.Posts()) != 1 {
			t.Errorf("buttons %v: %q, %d posts", b, why, len(h.Posts()))
		}
	}

	// Past the network's edit limits: left as it is.
	h.Bot.Caps.EditLimit = 1
	if why := a.apply(ext.Op{ID: "l", Op: "buttons", Chat: chat, Watch: "lobby1", Buttons: start}); why != "" || len(h.Posts()) != 1 {
		t.Errorf("past the limit: %q, %d posts", why, len(h.Posts()))
	}
	h.Bot.Caps.EditLimit = 0

	// With text: the answer's text replaced, placeholders filled in, and
	// kept by a later buttons op without text; too long, clamped.
	if why := a.apply(ext.Op{ID: "t1", Op: "buttons", Chat: chat, Watch: "lobby1", Buttons: start, Text: " 5 rounds, by {" + a.userID(inA, "x") + "} "}); why != "" {
		t.Fatalf("with text: dropped: %s", why)
	}
	posts = h.Posts()
	if len(posts) != 2 || posts[1].Edit != 101 || posts[1].Text != "5 rounds, by someone" {
		t.Fatalf("with text: posts %+v", posts)
	}
	posts[1].OnSent([]int64{101}, false)
	if why := a.apply(ext.Op{ID: "t2", Op: "buttons", Chat: chat, Watch: "lobby1", Buttons: start}); why != "" {
		t.Fatalf("after text: dropped: %s", why)
	}
	posts = h.Posts()
	if len(posts) != 3 || posts[2].Text != "5 rounds, by someone" {
		t.Fatalf("after text: posts %+v", posts)
	}
	posts[2].OnSent([]int64{101}, false)
	if why := a.apply(ext.Op{ID: "t3", Op: "buttons", Chat: chat, Watch: "lobby1", Buttons: start, Text: strings.Repeat("x", maxAnswer+50)}); why != "" {
		t.Fatalf("long text: dropped: %s", why)
	}
	posts = h.Posts()
	if len(posts) != 4 || utf8.RuneCountInString(posts[3].Text) != maxAnswer+1 || !strings.HasSuffix(posts[3].Text, "x…") {
		t.Fatalf("long text: %d posts, %d runes", len(posts), utf8.RuneCountInString(posts[len(posts)-1].Text))
	}
	posts[3].OnSent([]int64{101}, false)

	// A picture's buttons can be edited where the network supports media edits.
	a.mu.Lock()
	a.presses[0].Pics = true
	a.mu.Unlock()
	if why := a.apply(ext.Op{ID: "p", Op: "buttons", Chat: chat, Watch: "lobby1", Buttons: start}); why != "buttons ops for an answer with pictures" || len(h.Posts()) != 4 {
		t.Errorf("pictures: %q, %d posts", why, len(h.Posts()))
	}

	h.Bot.Caps.EditMedia = true
	if why := a.apply(ext.Op{ID: "p2", Op: "buttons", Chat: chat, Watch: "lobby1", Text: "Leave the caption alone.", Buttons: start}); why != "" {
		t.Fatalf("picture buttons dropped: %s", why)
	}
	posts = h.Posts()
	if len(posts) != 5 || posts[4].Edit != 101 || posts[4].Text != "" || len(posts[4].Pictures) != 0 ||
		len(posts[4].Markup.Buttons) == 0 {
		t.Fatalf("picture edit must carry only buttons: %+v", posts)
	}

	// Where the network shows no buttons (Signal), the answer was never
	// remembered: nothing to do.
	c2 := &pressConn{result: lobbyWatch("lobby1", startRow[1:]...)}
	s, sh := buttonAddon(c2, false)
	s.cfg.Watch = true
	sact := s.direct(context.Background(), in(inA, "/geo"), "geo", chatCommand{Tool: "cmd", Direct: true}, "")
	sact.OnSent([]int64{101}, false)
	if why := s.apply(ext.Op{ID: "1", Op: "buttons", Chat: s.chatID(inA), Watch: "lobby1", Buttons: start}); why != "" || len(sh.Posts()) != 0 {
		t.Errorf("signal: %q, posts %+v", why, sh.Posts())
	}
}

// A buttons op's video replaces its post's, with its text as the caption,
// where the chat's network can, for an addon that may post; elsewhere the
// whole op is dropped. Later ops still find the post, also sent anew.
func TestSwapVideo(t *testing.T) {
	clip := func(s string) *ext.Video {
		return &ext.Video{Data: base64.StdEncoding.EncodeToString([]byte(s)), MimeType: "video/mp4"}
	}
	next := [][]ext.Button{{{Label: "Last", Data: "1"}, {Label: "Next", Data: "3"}}}
	a, h := buttonAddon(&pressConn{result: `{"content":[]}`}, true)
	h.Bot.Caps = feature.Caps{Buttons: true, EditMedia: true, EditVideo: true, Video: 16}
	a.cfg.Post = true
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	a.lease(inA)
	chat := a.chatID(inA)
	if c := a.context(said(inA, "alice-id", 1, "hi"), time.Unix(1, 0)); !c.EditVideo {
		t.Error("the context doesn't offer it")
	}
	a.apply(ext.Op{ID: "1", Op: "post", Chat: chat, Text: "The gate", Video: clip("gate"), Buttons: next, OnPress: "press"})
	h.Posts()[0].OnSent([]int64{501}, false)

	if _, ok := a.press(context.Background(), feature.Press{Chat: inA, By: feature.Person{ID: "alice-id"}, Sent: 501, Data: "3"}); !ok {
		t.Fatal("the press wasn't the addon's")
	}
	if why := a.apply(ext.Op{ID: "2", Op: "buttons", Chat: chat, Post: "1", Text: " The pond ", Video: clip("pond"), Buttons: next}); why != "" {
		t.Fatal(why)
	}
	p := h.Posts()[1]
	if p.Edit != 501 || p.Text != "The pond" || p.Video == nil || string(p.Video.Data) != "pond" || len(p.Markup.Buttons) != 1 {
		t.Fatalf("the swap %+v", p)
	}
	p.OnSent([]int64{502}, false) // sent anew
	a.apply(ext.Op{ID: "3", Op: "buttons", Chat: chat, Post: "1", Video: clip("gate"), Buttons: next})
	if p = h.Posts()[2]; p.Edit != 502 || p.Text != "" || string(p.Video.Data) != "gate" {
		t.Fatalf("the swap back %+v", p)
	}
	p.OnSent([]int64{502}, false)

	// Once the chat's lease has ended, what it shows can't be replaced, but
	// its buttons can.
	now := a.now()
	a.now = func() time.Time { return now.Add(leaseLife) }
	for id, o := range map[string]ext.Op{"v": {Video: clip("pond")}, "i": {Images: []ext.Image{{Data: tinyPNG(), MimeType: "image/png"}}}} {
		o.ID, o.Op, o.Chat, o.Post, o.Buttons = id, "buttons", chat, "1", next
		if why := a.apply(o); why != "for a chat without a lease" || len(h.Posts()) != 3 {
			t.Errorf("%s without a lease: %q, %d posts", id, why, len(h.Posts()))
		}
	}
	if why := a.apply(ext.Op{ID: "b", Op: "buttons", Chat: chat, Post: "1", Buttons: next}); why != "" || len(h.Posts()) != 4 {
		t.Errorf("buttons alone: %q, %d posts", why, len(h.Posts()))
	}
	h.Posts()[3].OnSent([]int64{502}, false)
	a.now = func() time.Time { return now }

	refused := func(id string, v *ext.Video) {
		t.Helper()
		if why := a.apply(ext.Op{ID: id, Op: "buttons", Chat: chat, Post: "1", Video: v, Buttons: next}); !strings.HasPrefix(why, "buttons ops with a video") || len(h.Posts()) != 4 {
			t.Errorf("%s: %q, %d posts", id, why, len(h.Posts()))
		}
	}
	refused("too large", clip(strings.Repeat("v", 17)))
	a.cfg.Post = false
	refused("no post", clip("pond"))
	a.cfg.Post = true
	h.Bot.Caps.EditVideo = false
	refused("a network without it", clip("pond"))
	if c := a.context(said(inA, "alice-id", 1, "hi"), time.Unix(1, 0)); c.EditVideo {
		t.Error("the context offers it")
	}
}

// After a buttons op's picture went in a new message, the post is that one
// to later replies and deletes, too, unless the post's first message, such
// as an album before its text, still stands.
func TestSwapSentAnew(t *testing.T) {
	next := [][]ext.Button{{{Label: "Next", Data: "3"}}}
	for _, tc := range []struct {
		alone   bool
		anew    []int64
		sent    int64
		deletes bool
	}{
		{true, []int64{502}, 502, true},
		{true, []int64{502, 503}, 502, false},
		{false, []int64{502}, 500, false},
	} {
		a, h := buttonAddon(&pressConn{result: `{"content":[]}`}, true)
		h.Bot.Caps = feature.Caps{Buttons: true, EditMedia: true, Delete: true}
		a.cfg.Post = true
		a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
		a.lease(inA)
		chat := a.chatID(inA)
		a.apply(ext.Op{ID: "1", Op: "post", Chat: chat, Text: "The map", Buttons: next, OnPress: "press"})
		h.Posts()[0].OnSent([]int64{501}, false)
		if !tc.alone {
			a.rememberPosted(chat, []string{"1"}, []int64{500, 501})
		}
		a.apply(ext.Op{ID: "2", Op: "buttons", Chat: chat, Post: "1", Images: []ext.Image{{Data: tinyPNG(), MimeType: "image/png"}}, Buttons: next})
		h.Posts()[1].OnSent(tc.anew, false)
		a.apply(ext.Op{ID: "3", Op: "post", Chat: chat, Text: "Here", ReplyTo: "1"})
		if p := h.Posts()[2]; p.ReplyTo != tc.sent {
			t.Errorf("%+v: reply to %d", tc, p.ReplyTo)
		}
		h.Posts()[2].OnSent([]int64{510}, false)
		a.apply(ext.Op{ID: "4", Op: "delete", Chat: chat, Post: "1"})
		eventually(t, "the delete", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.done["4"] })
		if got := h.Deleted(); (len(got) == 1 && got[0] == tc.sent) != tc.deletes {
			t.Errorf("%+v: deleted %v", tc, got)
		}
	}
}

// A buttons op's picture or video, or its text, sent in a new message is
// known to the chat's watches as a post is, for replies and reactions, and
// a picture for the guard; an edit in place adds nothing.
func TestSwapSentAnewWatched(t *testing.T) {
	next := [][]ext.Button{{{Label: "Next", Data: "3"}}}
	for name, tc := range map[string]struct {
		op         ext.Op
		sent, pics []int64
		anew       []int64
	}{
		"a picture":  {ext.Op{Images: []ext.Image{{Data: tinyPNG(), MimeType: "image/png"}}}, []int64{501, 502}, []int64{502}, []int64{502}},
		"a video":    {ext.Op{Video: &ext.Video{Data: base64.StdEncoding.EncodeToString([]byte("pond")), MimeType: "video/mp4"}}, []int64{501, 502}, nil, []int64{502}},
		"text alone": {ext.Op{Text: "The pond"}, []int64{501, 502}, nil, []int64{502}},
		"in place":   {ext.Op{Images: []ext.Image{{Data: tinyPNG(), MimeType: "image/png"}}}, []int64{501}, nil, []int64{501}},
	} {
		a, h := buttonAddon(&pressConn{result: `{"content":[]}`}, true)
		h.Bot.Caps = feature.Caps{Buttons: true, EditMedia: true, EditVideo: true, Video: 16}
		a.cfg.Post, a.cfg.Watch, a.cfg.watchMax = true, true, 24*time.Hour
		a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
		a.lease(inA)
		w := a.watch(t.Context(), said(inA, "alice-id", 1, "/map"), ext.Watch{ID: "map", Until: time.Now().Add(time.Hour).Format(time.RFC3339), Tool: "cmd", Replies: true, Reactions: true, Guard: "No hints"})
		if w == nil {
			t.Fatal("watch refused")
		}
		chat := a.chatID(inA)
		a.apply(ext.Op{ID: "1", Op: "post", Chat: chat, Text: "The map", Buttons: next, OnPress: "press"})
		h.Posts()[0].OnSent([]int64{501}, false)
		tc.op.ID, tc.op.Op, tc.op.Chat, tc.op.Post, tc.op.Buttons = "2", "buttons", chat, "1", next
		if why := a.apply(tc.op); why != "" {
			t.Fatal(why)
		}
		h.Posts()[1].OnSent(tc.anew, false)
		if !slices.Equal(w.Sent, tc.sent) || !slices.Equal(w.Pictures, tc.pics) {
			t.Errorf("%s: sent %v, pictures %v", name, w.Sent, w.Pictures)
		}
	}
}

// The context says how the chat's disappearing-messages timer is, where its
// network has them, but not for a press, which doesn't tell.
func TestContextTimer(t *testing.T) {
	a, h := buttonAddon(&pressConn{result: `{"content":[]}`}, true)
	m := said(inA, "alice-id", 1, "hi")
	if c := a.context(m, time.Unix(1, 0)); c.Timer != nil || c.SetTimer {
		t.Error("a network without timers says one")
	}
	h.Bot.Caps = feature.Caps{SetTimer: true}
	if c := a.context(m, time.Unix(1, 0)); c.Timer == nil || *c.Timer != 0 || !c.SetTimer {
		t.Error("off isn't 0")
	}
	m.Expires = time.Hour
	if c := a.context(m, time.Unix(1, 0)); c.Timer == nil || *c.Timer != 3600 {
		t.Error("an hour isn't 3600")
	}
	m.Bot = true
	if c := a.context(m, time.Unix(1, 0)); c.Timer != nil {
		t.Error("a press says one")
	}
}

// A post has as many pictures as its chat's network shows together, and the
// context says how many; where they are messages of their own, a buttons op
// changes the text's message after them.
func TestPostGallery(t *testing.T) {
	var b bytes.Buffer
	png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 4, 4)))
	images := slices.Repeat([]ext.Image{{Data: base64.StdEncoding.EncodeToString(b.Bytes()), MimeType: "image/png"}}, 12)
	next := [][]ext.Button{{{Label: "Go on", Data: "on"}}}
	for _, tc := range []struct {
		caps feature.Caps
		want int
	}{{feature.Caps{Pictures: 32}, 12}, {feature.Caps{Pictures: 10, Album: true, Buttons: true}, 10}, {feature.Caps{}, 2}} {
		a, h := buttonAddon(&pressConn{result: `{"content":[]}`}, true)
		h.Bot.Caps = tc.caps
		a.cfg.Post = true
		a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
		a.lease(inA)
		chat := a.chatID(inA)
		if c := a.context(said(inA, "alice-id", 1, "hi"), time.Unix(1, 0)); c.MaxImages != tc.caps.Pictures {
			t.Errorf("the context says %d", c.MaxImages)
		}
		a.apply(ext.Op{ID: "1", Op: "post", Chat: chat, Text: "The garden", Images: images, Buttons: next, OnPress: "press"})
		p := h.Posts()[0]
		if len(p.Pictures) != tc.want {
			t.Errorf("%+v: %d pictures", tc.caps, len(p.Pictures))
		}
		var res toolResult
		content := strings.TrimSuffix(strings.Repeat(`{"type":"image","data":"`+images[0].Data+`"},`, 12), ",")
		if err := json.Unmarshal([]byte(`{"content":[`+content+`]}`), &res); err != nil {
			t.Fatal(err)
		}
		if act := a.action(logx.L{}, inA, res); len(act.Pictures) != tc.want {
			t.Errorf("%+v: an answer has %d pictures", tc.caps, len(act.Pictures))
		}
		if !tc.caps.Album {
			continue
		}
		p.OnSent([]int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}, false)
		if why := a.apply(ext.Op{ID: "2", Op: "buttons", Chat: chat, Post: "1", Buttons: next}); why != "" {
			t.Fatal(why)
		}
		if posts := h.Posts(); len(posts) != 2 || posts[1].Edit != 11 || posts[1].Text != "The garden" {
			t.Fatalf("the buttons' change %+v", posts[1:])
		}
	}
}

// A picture marked as a sticker goes as one where the chat's network has
// them, on its own, and its buttons are those of the text after it, which a
// buttons op can change; elsewhere it is laid on dark grey, a picture like
// any other. One not marked is sent as it is.
func TestPostSticker(t *testing.T) {
	var b bytes.Buffer
	png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 4, 4)))
	seal := ext.Image{Data: base64.StdEncoding.EncodeToString(b.Bytes()), MimeType: "image/png", Sticker: true}
	choices := [][]ext.Button{{{Label: "Go left", Data: "p1.1"}}}
	setup := func(caps feature.Caps) (*addon, *featuretest.Host, string) {
		a, h := buttonAddon(&pressConn{result: `{"content":[]}`}, true)
		h.Bot.Caps = caps
		a.cfg.Post = true
		a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
		a.lease(inA)
		return a, h, a.chatID(inA)
	}
	onGrey := func(data []byte) bool {
		m, err := png.Decode(bytes.NewReader(data))
		return err == nil && color.NRGBAModel.Convert(m.At(1, 1)) == color.NRGBA{0x33, 0x33, 0x33, 0xff}
	}

	a, h, chat := setup(feature.Caps{Buttons: true, EditMedia: true, Stickers: true})
	a.apply(ext.Op{ID: "s1", Op: "post", Chat: chat, Text: "Which way?", Images: []ext.Image{seal}, Buttons: choices, OnPress: "press"})
	a.apply(ext.Op{ID: "s2", Op: "post", Chat: chat, Images: []ext.Image{seal}})
	a.apply(ext.Op{ID: "s3", Op: "post", Chat: chat, Text: "Later."})
	p := h.Posts()[0]
	if len(p.Pictures) != 1 || !bytes.Equal(p.Pictures[0].Sticker, b.Bytes()) || !onGrey(p.Pictures[0].Data) || p.Text != "Which way?" {
		t.Fatalf("posted %+v", p)
	}
	p.OnSent([]int64{701, 702}, false)
	if posts := h.Posts(); len(posts) != 2 || posts[1].Text != "" { // no text joins it
		t.Fatalf("after it %+v", posts)
	}
	h.Posts()[1].OnSent([]int64{703}, false)
	if posts := h.Posts(); len(posts) != 3 || posts[2].Text != "Later." {
		t.Fatalf("then %+v", posts)
	}
	h.Posts()[2].OnSent([]int64{704}, false)
	if why := a.apply(ext.Op{ID: "b1", Op: "buttons", Chat: chat, Post: "s1", Text: "Which way?", Buttons: choices}); why != "" {
		t.Fatal(why)
	}
	if posts := h.Posts(); len(posts) != 4 || posts[3].Edit != 702 || posts[3].Text != "Which way?" {
		t.Fatalf("the buttons' change %+v", posts[len(posts)-1])
	}

	a, h, chat = setup(feature.Caps{Buttons: true, EditMedia: true})
	plain := seal
	plain.Sticker = false
	a.apply(ext.Op{ID: "s1", Op: "post", Chat: chat, Images: []ext.Image{seal, plain}})
	if p := h.Posts()[0]; len(p.Pictures) != 2 || p.Pictures[0].Sticker != nil || !onGrey(p.Pictures[0].Data) || !bytes.Equal(p.Pictures[1].Data, b.Bytes()) {
		t.Fatalf("with no stickers %+v", p)
	}
}

// A sticker's pack is kept where a network sends packs' stickers, if it is
// a sound one; without it the picture goes as any other there.
func TestStickerPack(t *testing.T) {
	var b bytes.Buffer
	png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 4, 4)))
	known := ext.StickerPack{ID: strings.Repeat("ab", 16), Key: strings.Repeat("cd", 32), Number: 2}
	below := known
	below.Number = -1
	for _, tc := range []struct {
		name    string
		caps    feature.Caps
		pack    *ext.StickerPack
		sticker bool
	}{
		{"a pack", feature.Caps{StickerPacks: true}, &known, true},
		{"no pack", feature.Caps{StickerPacks: true}, nil, false},
		{"a wrong ID", feature.Caps{StickerPacks: true}, &ext.StickerPack{ID: "x", Key: known.Key}, false},
		{"a wrong number", feature.Caps{StickerPacks: true}, &below, false},
		{"no packs there", feature.Caps{}, &known, false},
	} {
		a, h := buttonAddon(&pressConn{result: `{"content":[]}`}, true)
		h.Bot.Caps = tc.caps
		a.cfg.Post = true
		a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
		a.lease(inA)
		a.apply(ext.Op{ID: "s1", Op: "post", Chat: a.chatID(inA), Images: []ext.Image{{Data: base64.StdEncoding.EncodeToString(b.Bytes()), MimeType: "image/png", Sticker: true, Pack: tc.pack}}})
		p := h.Posts()[0].Pictures[0]
		if (p.Sticker != nil) != tc.sticker || (p.Pack != nil) != tc.sticker || tc.sticker && *p.Pack != (feature.StickerPack{ID: known.ID, Key: known.Key, Number: 2}) {
			t.Errorf("%s: a sticker %v, of the pack %+v", tc.name, p.Sticker != nil, p.Pack)
		}
	}
}

// A post may carry buttons, as a direct answer does: presses call its
// onPress, a buttons op naming the post replaces them, and where the
// network shows none it goes without them.
func TestPostButtons(t *testing.T) {
	c := &pressConn{result: `{"content":[{"type":"text","text":"Chosen."}]}`}
	a, h := buttonAddon(c, true)
	a.cfg.Post = true
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	h.OnPress(a.press)
	a.lease(inA)
	chat := a.chatID(inA)
	choices := [][]ext.Button{{{Label: "Go left", Data: "p1.1"}, {Label: "Go right", Data: "p1.2"}}}

	if why := a.apply(ext.Op{ID: "q1", Op: "post", Chat: chat, Text: "Which way?", Buttons: choices, OnPress: "press"}); why != "" {
		t.Fatalf("dropped: %s", why)
	}
	// Never merged: a later post waits for it and goes as one of its own.
	if why := a.apply(ext.Op{ID: "q2", Op: "post", Chat: chat, Text: "Later."}); why != "" {
		t.Fatalf("dropped: %s", why)
	}
	posts := h.Posts()
	if len(posts) != 1 || posts[0].Text != "Which way?" || len(posts[0].Markup.Buttons) != 1 || posts[0].Markup.Buttons[0][1] != (feature.Button{Label: "Go right", Data: "p1.2"}) {
		t.Fatalf("posts %+v", posts)
	}
	posts[0].OnSent([]int64{200}, false)
	if posts = h.Posts(); len(posts) != 2 || posts[1].Text != "Later." || len(posts[1].Markup.Buttons) != 0 {
		t.Fatalf("after: posts %+v", posts)
	}
	posts[1].OnSent([]int64{201}, false)

	answer, ok := h.Press(context.Background(), feature.Press{Chat: inA, By: feature.Person{ID: "bob-id", Name: "Bob"}, Sent: 200, Data: "p1.2"})
	if !ok || answer != "Chosen." {
		t.Fatalf("press: %q, %v", answer, ok)
	}
	if call := c.last(); call["name"] != "press" {
		t.Errorf("called %v", call["name"])
	}
	if args, _ := json.Marshal(c.last()["arguments"]); string(args) != `{"press":"p1.2"}` {
		t.Errorf("arguments %s", args)
	}

	// A buttons op by post: an edit keeping the text.
	done := [][]ext.Button{{{Label: "✓ Go right", Data: "done", Highlight: true}}}
	if why := a.apply(ext.Op{ID: "b1", Op: "buttons", Chat: chat, Post: "q1", Buttons: done}); why != "" {
		t.Fatalf("buttons op: %s", why)
	}
	posts = h.Posts()
	if len(posts) != 3 || posts[2].Edit != 200 || posts[2].Text != "Which way?" || posts[2].Markup.Buttons[0][0] != (feature.Button{Label: "✓ Go right", Data: "done", Highlight: true}) {
		t.Fatalf("buttons op: posts %+v", posts)
	}
	posts[2].OnSent([]int64{200}, false)
	// Unknown: a post without buttons, an unknown one, another chat's.
	for i, o := range []ext.Op{{Post: "q2", Chat: chat}, {Post: "nope", Chat: chat}, {Post: "q1", Chat: a.chatID(inB)}} {
		o.ID, o.Op, o.Buttons = "u"+fmt.Sprint(i), "buttons", done
		if why := a.apply(o); why != "" || len(h.Posts()) != 3 {
			t.Errorf("%+v: %q, %d posts", o, why, len(h.Posts()))
		}
	}

	// Bad buttons, or an onPress not for the bot alone: the post goes
	// without them, and a press under it calls nothing.
	for i, o := range []ext.Op{{Buttons: choices, OnPress: "both"}, {Buttons: choices}, {OnPress: "press"}, {Buttons: [][]ext.Button{{{Label: "a", Data: "x"}, {Label: "b", Data: "x"}}}, OnPress: "press"}} {
		o.ID, o.Op, o.Chat, o.Text = "bad"+fmt.Sprint(i), "post", chat, "Bad."
		if why := a.apply(o); why != "" {
			t.Fatalf("%+v: dropped: %s", o, why)
		}
		posts = h.Posts()
		last := posts[len(posts)-1]
		if last.Text != "Bad." || len(last.Markup.Buttons) != 0 {
			t.Errorf("%+v: post %+v", o, last)
		}
		last.OnSent([]int64{int64(300 + i)}, false)
		if _, ok := a.press(context.Background(), feature.Press{Chat: inA, By: feature.Person{ID: "bob-id"}, Sent: int64(300 + i), Data: "x"}); ok {
			t.Errorf("%+v: a press under it was the addon's", o)
		}
	}

	// Where the network shows no buttons (Signal): the post without them.
	s, sh := buttonAddon(c, false)
	s.cfg.Post = true
	s.lease(inA)
	if why := s.apply(ext.Op{ID: "q1", Op: "post", Chat: s.chatID(inA), Text: "Which way?", Buttons: choices, OnPress: "press"}); why != "" {
		t.Fatalf("signal: dropped: %s", why)
	}
	if posts := sh.Posts(); len(posts) != 1 || len(posts[0].Markup.Buttons) != 0 {
		t.Fatalf("signal: posts %+v", posts)
	}
	sh.Posts()[0].OnSent([]int64{200}, false)
	if why := s.apply(ext.Op{ID: "b1", Op: "buttons", Chat: s.chatID(inA), Post: "q1", Buttons: done}); why != "" || len(sh.Posts()) != 1 {
		t.Errorf("signal: buttons op: %q, %d posts", why, len(sh.Posts()))
	}
}

// A press's result, or a watch call's, may start or renew a watch; one
// renewed keeps the addon's messages it knew, so replies to them are
// still taken.
func TestWatchRenewed(t *testing.T) {
	until := func(d time.Duration) string { return time.Now().Add(d).Format(time.RFC3339) }
	spec := ext.Watch{ID: "story", Until: until(time.Hour), Tool: "cmd", Replies: true}
	withWatch := func(text string, w ext.Watch) string {
		r := ext.Text(text)
		r.Meta = &ext.ResultMeta{Watch: &w}
		b, _ := json.Marshal(r)
		return string(b)
	}
	c := &pressConn{result: withWatch("", spec)}
	a, _ := buttonAddon(c, true)
	a.cfg.Watch, a.cfg.watchMax = true, 24*time.Hour
	live := func() []*watch {
		a.mu.Lock()
		defer a.mu.Unlock()
		return slices.Clone(a.watches[inA.Key()])
	}

	// A press starts it.
	a.keepPress(pressPost{Chat: inA, Sent: 500, Tool: "press"})
	if _, ok := a.press(context.Background(), feature.Press{Chat: inA, By: feature.Person{ID: "bob-id"}, Sent: 500, Data: "p1.1"}); !ok {
		t.Fatal("press not the addon's")
	}
	if w := live(); len(w) != 1 || w[0].ID != "story" || !w[0].Replies {
		t.Fatalf("after the press: %+v", w)
	}
	a.replied(inA, []int64{600})
	first := live()[0].Until

	// A watch call renews it, for longer, keeping the message it knew.
	c.mu.Lock()
	spec.Until = until(2 * time.Hour)
	c.result = withWatch("", spec)
	c.mu.Unlock()
	reply := to(said(inA, "bob-id", 1001, "go left"))
	reply.Quote = &feature.Quote{Bot: true, Sent: 600}
	a.forward(context.Background(), match{msg: reply, at: a.now(), tool: "cmd", log: logx.L{}})
	w := live()
	if len(w) != 1 || !w[0].Until.After(first) || !slices.Contains(w[0].Sent, 600) {
		t.Fatalf("renewed: %+v", w)
	}
	if !a.takes(w[0], reply) {
		t.Error("a reply to a message the watch knew before it was renewed wasn't taken")
	}
}

// A typing op shows the bot typing once the addon's waiting posts have
// gone, until its next post or maxTyping; it needs post and a lease.
func TestTypingOp(t *testing.T) {
	defer func(d time.Duration) { maxTyping = d }(maxTyping)
	maxTyping = 50 * time.Millisecond
	a, h := buttonAddon(nil, true)
	a.cfg.Post = true
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	chat := a.chatID(inA)
	if why := a.apply(ext.Op{ID: "t0", Op: "typing", Chat: chat}); why != "for a chat without a lease" {
		t.Errorf("without a lease: %q", why)
	}
	a.lease(inA)

	// Held behind a waiting post, then on.
	a.apply(ext.Op{ID: "p1", Op: "post", Chat: chat, Text: "Line one."})
	if why := a.apply(ext.Op{ID: "t1", Op: "typing", Chat: chat}); why != "" {
		t.Fatalf("typing: %s", why)
	}
	if got, _ := h.Typings(); len(got) != 0 {
		t.Fatalf("typing before the waiting post went: %v", got)
	}
	h.Posts()[0].OnSent([]int64{100}, false)
	if got, on := h.Typings(); len(got) != 1 || got[0] != inA || on != 1 {
		t.Fatalf("after the post: %v, %d on", got, on)
	}
	// The next post stops it.
	a.apply(ext.Op{ID: "p2", Op: "post", Chat: chat, Text: "Line two."})
	if _, on := h.Typings(); on != 0 {
		t.Errorf("still typing after a post")
	}
	h.Posts()[1].OnSent([]int64{101}, false)
	// Or maxTyping does.
	a.apply(ext.Op{ID: "t2", Op: "typing", Chat: chat})
	if _, on := h.Typings(); on != 1 {
		t.Fatal("not typing")
	}
	eventually(t, "typing to stop", func() bool { _, on := h.Typings(); return on == 0 })

	a.cfg.Post = false
	if why := a.apply(ext.Op{ID: "t3", Op: "typing", Chat: chat}); why != "typing not allowed: it needs post" {
		t.Errorf("without post: %q", why)
	}
}

// A post's buttons are saved, without its text: after a restart a press
// under it still calls the addon, and a buttons op edits it only if it
// brings the text.
func TestPressesRestored(t *testing.T) {
	c := &pressConn{result: `{"content":[{"type":"text","text":"Chosen."}]}`}
	a, h := buttonAddon(c, true)
	a.cfg.Post = true
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	a.lease(inA)
	chat := a.chatID(inA)
	choices := [][]ext.Button{{{Label: "Go left", Data: "p1.1"}, {Label: "Go right", Data: "p1.2"}}}
	if why := a.apply(ext.Op{ID: "q1", Op: "post", Chat: chat, Text: "Which way, Alice?", Buttons: choices, OnPress: "press"}); why != "" {
		t.Fatalf("dropped: %s", why)
	}
	h.Posts()[0].OnSent([]int64{200}, false)

	data, err := json.Marshal(a.state())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("Which way")) {
		t.Fatalf("text saved: %s", data)
	}
	var st addonState
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}

	b, h2 := buttonAddon(c, true)
	b.cfg.Post = true
	b.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	b.restore(st)
	h2.OnPress(b.press)
	answer, ok := h2.Press(context.Background(), feature.Press{Chat: inA, By: feature.Person{ID: "bob-id", Name: "Bob"}, Sent: 200, Data: "p1.2"})
	if !ok || answer != "Chosen." || c.last()["name"] != "press" {
		t.Fatalf("press after a restart: %q, %v", answer, ok)
	}
	done := [][]ext.Button{{{Label: "✓ Go right", Data: "done", Highlight: true}}}
	if why := b.apply(ext.Op{ID: "b1", Op: "buttons", Chat: chat, Post: "q1", Buttons: done}); why != "" || len(h2.Posts()) != 0 {
		t.Fatalf("an edit without text: %q, %+v", why, h2.Posts())
	}
	if why := b.apply(ext.Op{ID: "b2", Op: "buttons", Chat: chat, Post: "q1", Text: "Which way, Alice?", Buttons: done}); why != "" {
		t.Fatal(why)
	}
	if p := h2.Posts(); len(p) != 1 || p[0].Edit != 200 || p[0].Text != "Which way, Alice?" || p[0].Markup.Buttons[0][0].Label != "✓ Go right" {
		t.Fatalf("edit %+v", p)
	}

	// Expired, or in a chat no longer allowed: not restored.
	st.Presses[0].Expires = time.Now().Add(-time.Second)
	d, _ := buttonAddon(c, true)
	d.restore(st)
	if len(d.presses) != 0 {
		t.Errorf("restored %+v", d.presses)
	}
}

// A silent post goes without a notification, and isn't merged with one
// that notifies, held behind the same waiting post.
func TestSilentPost(t *testing.T) {
	a, h := buttonAddon(&pressConn{}, true)
	a.cfg.Post = true
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	a.lease(inA)
	chat := a.chatID(inA)
	for i, o := range []ext.Op{{Text: "One.", Silent: true}, {Text: "Two.", Silent: true}, {Text: "Three.", Silent: true}, {Text: "Four."}} {
		o.ID, o.Op, o.Chat = fmt.Sprint("s", i), "post", chat
		if why := a.apply(o); why != "" {
			t.Fatalf("dropped: %s", why)
		}
	}
	posts := h.Posts()
	if len(posts) != 1 || posts[0].Text != "One." || !posts[0].Markup.Silent {
		t.Fatalf("first %+v", posts)
	}
	posts[0].OnSent([]int64{100}, false)
	posts = h.Posts()
	if len(posts) != 2 || posts[1].Text != "Two.\n\nThree." || !posts[1].Markup.Silent {
		t.Fatalf("silent ones merged %+v", posts)
	}
	posts[1].OnSent([]int64{101}, false)
	posts = h.Posts()
	if len(posts) != 3 || posts[2].Text != "Four." || posts[2].Markup.Silent {
		t.Fatalf("the loud one on its own %+v", posts)
	}
}

// A post's keyboard is the DM's reply keyboard, a key a row, on a message
// of its own; NoKeyboard takes it away; in a group, or on a post with
// buttons, it is left off, and a key that isn't a label is refused.
func TestPostKeyboard(t *testing.T) {
	a, h := buttonAddon(&pressConn{}, true)
	h.Bot.Caps.Keyboard = true
	a.cfg.Post = true
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	a.lease(inDM)
	a.lease(inA)
	dm, group := a.chatID(inDM), a.chatID(inA)
	sent := int64(100)
	post := func(o ext.Op) feature.Post {
		t.Helper()
		o.ID, o.Op = fmt.Sprint("k", sent), "post"
		if why := a.apply(o); why != "" {
			t.Fatalf("dropped: %s", why)
		}
		ps := h.Posts()
		p := ps[len(ps)-1]
		p.OnSent([]int64{sent}, false)
		sent++
		return p
	}
	if p := post(ext.Op{Chat: dm, Text: "Left or right?", Keyboard: []string{"Go left", "Go right"}}); len(p.Markup.Keyboard) != 2 || p.Markup.Keyboard[1][0] != (feature.Key{Label: "Go right"}) {
		t.Errorf("keyboard %+v", p.Markup)
	}
	if p := post(ext.Op{Chat: dm, Text: "Bob waits.", NoKeyboard: true}); !p.Markup.NoKeyboard || len(p.Markup.Keyboard) != 0 {
		t.Errorf("taken away %+v", p.Markup)
	}
	if p := post(ext.Op{Chat: group, Text: "Left or right?", Keyboard: []string{"Go left"}}); len(p.Markup.Keyboard) != 0 || p.Markup.NoKeyboard {
		t.Errorf("group %+v", p.Markup)
	}
	if p := post(ext.Op{Chat: dm, Text: "Pick.", Keyboard: []string{"Go left"}, Buttons: [][]ext.Button{{{Label: "Go left", Data: "l"}}}, OnPress: "press"}); len(p.Markup.Keyboard) != 0 || len(p.Markup.Buttons) != 1 {
		t.Errorf("with buttons %+v", p.Markup)
	}
	if why := a.apply(ext.Op{ID: "bad", Op: "post", Chat: dm, Text: "Pick.", Keyboard: []string{" padded "}}); why == "" {
		t.Error("a key that isn't a label was taken")
	}
}

// A buttons op read while its post is still being sent waits for it, and
// edits it once it is sent; one for a post that is given up is dropped
// with it.
func TestButtonsOpHeld(t *testing.T) {
	a, h := buttonAddon(&pressConn{}, true)
	a.cfg.Post = true
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	a.lease(inA)
	chat := a.chatID(inA)
	choices := [][]ext.Button{{{Label: "Go left", Data: "p1.1"}, {Label: "Go right", Data: "p1.2"}}}
	done := [][]ext.Button{{{Label: "✓ Go left", Data: "done"}}}
	for _, o := range []ext.Op{
		{ID: "q1", Op: "post", Chat: chat, Text: "Which way, Bob?", Buttons: choices, OnPress: "press"},
		{ID: "b1", Op: "buttons", Chat: chat, Post: "q1", Buttons: done},
		{ID: "b1", Op: "buttons", Chat: chat, Post: "q1", Buttons: done}, // read again
	} {
		if why := a.apply(o); why != "" {
			t.Fatalf("%s dropped: %s", o.ID, why)
		}
	}
	if posts := h.Posts(); len(posts) != 1 {
		t.Fatalf("before the post was sent: %+v", posts)
	}
	h.Posts()[0].OnSent([]int64{200}, false)
	posts := h.Posts()
	if len(posts) != 2 || posts[1].Edit != 200 || posts[1].Text != "Which way, Bob?" || posts[1].Markup.Buttons[0][0].Label != "✓ Go left" {
		t.Fatalf("after: posts %+v", posts)
	}
	if a.apply(ext.Op{ID: "b1", Op: "buttons", Chat: chat, Post: "q1", Buttons: done}); len(h.Posts()) != 2 {
		t.Error("applied twice")
	}
	posts[1].OnSent([]int64{200}, false)

	// A post given up drops the op held for it.
	if why := a.apply(ext.Op{ID: "q2", Op: "post", Chat: chat, Text: "Up or down, Alice?", Buttons: choices, OnPress: "press"}); why != "" {
		t.Fatal(why)
	}
	a.apply(ext.Op{ID: "b2", Op: "buttons", Chat: chat, Post: "q2", Buttons: done})
	a.mu.Lock()
	a.trouble[chat] = trouble{refused: maxPostTries}
	a.mu.Unlock()
	posts = h.Posts()
	posts[len(posts)-1].OnSent(nil, true)
	a.mu.Lock()
	held, applied := len(a.waiting), a.done["b2"]
	a.mu.Unlock()
	if held != 0 || !applied || len(h.Posts()) != 3 {
		t.Errorf("after its post was given up: %d held, done %v, %d posts", held, applied, len(h.Posts()))
	}

	// One dropped where the addon has no lease any more lets go of it too.
	a.apply(ext.Op{ID: "q3", Op: "post", Chat: chat, Text: "Stay or go, Bob?", Buttons: choices, OnPress: "press"})
	a.apply(ext.Op{ID: "b3", Op: "buttons", Chat: chat, Post: "q3", Buttons: done})
	a.mu.Lock()
	delete(a.leases, chat)
	a.mu.Unlock()
	posts = h.Posts()
	posts[len(posts)-1].OnSent(nil, true)
	a.mu.Lock()
	held, sending := len(a.waiting), len(a.sending)
	a.mu.Unlock()
	if held != 0 || sending != 0 {
		t.Errorf("%d held, %d sending after their post was dropped", held, sending)
	}
}

// A reply to a post with buttons finds it while its buttons work, after
// the bot has forgotten it among the posts it sent (postedLife,
// maxPosted), as when a story goes back to a question days old.
func TestReplyToButtonsPost(t *testing.T) {
	a, h := buttonAddon(&pressConn{}, true)
	a.cfg.Post = true
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	now := time.Now()
	a.now = func() time.Time { return now }
	a.lease(inA)
	chat := a.chatID(inA)
	choices := [][]ext.Button{{{Label: "Go left", Data: "p1.1"}, {Label: "Go right", Data: "p1.2"}}}
	if why := a.apply(ext.Op{ID: "q1", Op: "post", Chat: chat, Text: "Which way?", Buttons: choices, OnPress: "press"}); why != "" {
		t.Fatalf("dropped: %s", why)
	}
	h.Posts()[0].OnSent([]int64{200}, false)

	now = now.Add(postedLife + time.Hour)
	a.lease(inA)
	reply := func(id string, chat string) int64 {
		t.Helper()
		if why := a.apply(ext.Op{ID: id, Op: "post", Chat: chat, Text: "Back to here.", ReplyTo: "q1"}); why != "" {
			t.Fatalf("dropped: %s", why)
		}
		p := h.Posts()[len(h.Posts())-1]
		p.OnSent([]int64{300}, false)
		return p.ReplyTo
	}
	if got := reply("r1", chat); got != 200 {
		t.Errorf("replied to %d, want 200", got)
	}
	a.lease(inB)
	if got := reply("r2", a.chatID(inB)); got != 0 {
		t.Errorf("another chat's: replied to %d", got)
	}
	now = now.Add(pressLife)
	a.lease(inA)
	if got := reply("r3", chat); got != 0 {
		t.Errorf("after its buttons expired: replied to %d", got)
	}
}

// A buttons op's images replace its post's, as a video does, in a chat
// whose network can; elsewhere the whole op is dropped.
func TestSwapImages(t *testing.T) {
	pic := func(w int) []ext.Image {
		var buf bytes.Buffer
		png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, 1)))
		return []ext.Image{{Data: base64.StdEncoding.EncodeToString(buf.Bytes()), MimeType: "image/png", Sticker: true}}
	}
	next := [][]ext.Button{{{Label: "Map", Data: "1"}, {Label: "Pond", Data: "3", Highlight: true}}}
	a, h := buttonAddon(&pressConn{result: `{"content":[]}`}, true)
	h.Bot.Caps = feature.Caps{Buttons: true, EditMedia: true, Pictures: 10}
	a.cfg.Post = true
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	a.lease(inA)
	chat := a.chatID(inA)
	offers := func() bool { return a.context(said(inA, "alice-id", 1, "hi"), time.Unix(1, 0)).EditImages }
	if !offers() {
		t.Error("the context doesn't offer it")
	}
	a.apply(ext.Op{ID: "1", Op: "post", Chat: chat, Text: "The map", Buttons: next, OnPress: "press"})
	h.Posts()[0].OnSent([]int64{501}, false)

	if why := a.apply(ext.Op{ID: "2", Op: "buttons", Chat: chat, Post: "1", Text: " The pond ", Images: pic(2), Buttons: next}); why != "" {
		t.Fatal(why)
	}
	p := h.Posts()[1]
	if p.Edit != 501 || p.Text != "The pond" || len(p.Pictures) != 1 || p.Pictures[0].Sticker != nil || !p.Markup.Buttons[0][1].Highlight {
		t.Fatalf("the swap %+v", p)
	}
	p.OnSent([]int64{501}, false)
	a.apply(ext.Op{ID: "3", Op: "buttons", Chat: chat, Post: "1", Text: "left as it is", Buttons: next}) // it has a picture now
	if p = h.Posts()[2]; p.Edit != 501 || p.Text != "" || len(p.Pictures) != 0 {
		t.Fatalf("its buttons alone %+v", p)
	}
	p.OnSent([]int64{501}, false)

	refused := func(id string, im []ext.Image) {
		t.Helper()
		if why := a.apply(ext.Op{ID: id, Op: "buttons", Chat: chat, Post: "1", Images: im, Buttons: next}); !strings.HasPrefix(why, "buttons ops ") || len(h.Posts()) != 3 {
			t.Errorf("%s: %q, %d posts", id, why, len(h.Posts()))
		}
	}
	refused("not an image", []ext.Image{{Data: "aGk=", MimeType: "image/png"}})
	a.cfg.Post = false
	refused("no post", pic(3))
	a.cfg.Post = true
	h.Bot.Caps.EditMedia = false
	refused("a network without it", pic(3))
	if offers() {
		t.Error("the context offers it")
	}
}
