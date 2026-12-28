package mcp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/feature/featuretest"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// --- the fake addon's game and outbox -------------------------------------

// fakeOutbox is the fake addon's outbox, and its game's tools: round
// answers with a picture and the watch its args spell out in JSON; guess
// records what it was sent, in GAME_LOG, and asks for a 📍 unless the text
// says nopin; queue adds the ops in its args ({"ops": […], "notify": n}) and
// says so n times (once if unset); epoch makes every earlier cursor
// unknown, as a restart would; crash exits; dmplay, given a context with a
// DM, queues a post there with dmreport as its report, which answers that
// it offered the DM link. A read returns at most three
// ops a page, from the cursor if it knows it, else from the start, and logs
// how many reads were in flight, then how many ops it returned.
type fakeOutbox struct {
	notify func()

	mu      sync.Mutex
	nonce   string
	ops     []json.RawMessage
	reading int
}

func (b *fakeOutbox) call(name string, args map[string]string, meta json.RawMessage) string {
	text := func(s string) string { return `"result":{"content":[{"type":"text","text":"` + s + `"}]}` }
	switch name {
	case "round":
		return `"result":{"content":[{"type":"text","text":"Round on"},{"type":"image","mimeType":"image/png","data":"` + tinyPNG() + `"}],` +
			`"_meta":{"io.github.robdevops.signalbot/watch":` + args["args"] + `}}`
	case "guess":
		var m map[string]ext.Context
		json.Unmarshal(meta, &m)
		line, _ := json.Marshal(guessed{args["text"], m[ext.KeyContext]})
		fakeLog("guess " + string(line))
		if strings.Contains(args["text"], "nopin") {
			return text("Recorded")
		}
		return `"result":{"content":[{"type":"text","text":"Recorded"}],"_meta":{"io.github.robdevops.signalbot/react":"📍"}}`
	case "queue":
		var q struct {
			Ops    []json.RawMessage `json:"ops"`
			Notify *int              `json:"notify"`
		}
		json.Unmarshal([]byte(args["args"]), &q)
		b.mu.Lock()
		b.ops = append(b.ops, q.Ops...)
		b.mu.Unlock()
		n := 1
		if q.Notify != nil {
			n = *q.Notify
		}
		for range n {
			b.notify()
		}
		return text("queued")
	case "dmplay":
		var m map[string]ext.Context
		json.Unmarshal(meta, &m)
		if dm := m[ext.KeyContext].DM; dm != "" {
			b.mu.Lock()
			op, _ := json.Marshal(ext.Op{ID: "dm" + strconv.Itoa(len(b.ops)), Op: "post", Chat: dm, Text: "Chapter one.", Report: "dmreport"})
			b.ops = append(b.ops, op)
			b.mu.Unlock()
			b.notify()
		}
		return `"result":{"content":[]}`
	case "dmreport":
		return `"result":{"content":[],"_meta":{"io.github.robdevops.signalbot/linkOffered":true}}`
	case "epoch":
		b.mu.Lock()
		b.nonce += "a"
		b.mu.Unlock()
		return text("new epoch")
	case "crash":
		os.Exit(3)
	}
	return text("?")
}

func (b *fakeOutbox) read(uri string) string {
	b.mu.Lock()
	b.reading++
	fakeLog("reading " + strconv.Itoa(b.reading))
	b.mu.Unlock()
	time.Sleep(20 * time.Millisecond) // so a read that raced it would show
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reading--
	from := 0
	if n, ok := strings.CutPrefix(strings.TrimPrefix(uri, ext.OutboxURI+"/"), b.nonce+"."); ok {
		if i, err := strconv.Atoi(n); err == nil && i <= len(b.ops) {
			from = i
		}
	}
	to := min(from+3, len(b.ops))
	p, _ := json.Marshal(map[string]any{"cursor": fmt.Sprintf("%s.%d", b.nonce, to), "more": to < len(b.ops), "ops": b.ops[from:to]})
	res, _ := json.Marshal(map[string]any{"contents": []any{map[string]string{"uri": uri, "mimeType": "application/json", "text": string(p)}}})
	fakeLog("read " + strconv.Itoa(to-from))
	return `"result":` + string(res)
}

// guessed is what the fake addon's guess tool was sent.
type guessed struct {
	Text    string
	Context ext.Context
}

var fakeLogMu sync.Mutex

// fakeLog appends line to the file GAME_LOG names, if set: the fake addon
// gets it, as its name starts with GAME_.
func fakeLog(line string) {
	path := os.Getenv("GAME_LOG")
	if path == "" {
		return
	}
	fakeLogMu.Lock()
	defer fakeLogMu.Unlock()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

// gameLog is the lines the fake addon logged that start with prefix,
// without it.
func gameLog(t *testing.T, prefix string) []string {
	t.Helper()
	f, err := os.Open(os.Getenv("GAME_LOG"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), prefix); ok {
			out = append(out, rest)
		}
	}
	return out
}

// guesses is what the fake addon's guess tool was sent, in order.
func guesses(t *testing.T) []guessed {
	var out []guessed
	for _, l := range gameLog(t, "guess ") {
		var g guessed
		json.Unmarshal([]byte(l), &g)
		out = append(out, g)
	}
	return out
}

// eventually waits up to 10s for ok.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// --- helpers ------------------------------------------------------------------

// gameCommands are /round, /ctx, /queue, /epoch and /crash, each calling its
// tool directly.
const gameCommands = `,"chat_commands":{"round":{"tool":"round","direct":true},"ctx":{"tool":"context","direct":true},` +
	`"queue":{"tool":"queue","direct":true},"epoch":{"tool":"epoch","direct":true},"crash":{"tool":"crash","direct":true}}`

// gameConfig is MCP_CONFIG for the fake addon "game", allowed everything in
// group A and DMs, with more settings in its addon block.
func gameConfig(more string) string {
	return `{"mcpServers":{"game":` + addonServer("addon", `{"chats":["`+groupA+`"],"dms":true,"post":true,"react":true,"watch":true`+more+`}`, gameCommands) + `}}`
}

// startGame starts the fake addon "game" with config in the state
// directory dir, with GAME_LOG in a fresh file.
func startGame(t *testing.T, config, dir string) (*featuretest.Host, *logx.Buffer) {
	t.Helper()
	if os.Getenv("GAME_LOG") == "" {
		t.Setenv("GAME_LOG", filepath.Join(t.TempDir(), "game.log"))
	}
	h, log, err := register(t, config, func(h *featuretest.Host) { h.Settings["STATE_DIRECTORY"] = dir })
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the first read", func() bool { return len(gameLog(t, "read ")) > 0 })
	return h, log
}

// said is a message from who ("alice-id" or "bob-id") in chat, sent at ts.
func said(chat feature.Chat, who string, ts int64, text string) feature.Message {
	name := map[string]string{"alice-id": "Alice", "bob-id": "Bob"}[who]
	return feature.Message{Chat: chat, Sender: who, Name: name, Text: text, Timestamp: ts}
}

// to is m addressed to the bot.
func to(m feature.Message) feature.Message { m.Addressed = true; return m }

// replyTo is m addressed to the bot, quoting its message sent at sent.
func replyTo(m feature.Message, sent int64) feature.Message {
	m.Addressed, m.Quote = true, &feature.Quote{Bot: true, Sent: sent}
	return m
}

// edit is m edited at at to say text.
func edit(m feature.Message, at int64, text string) feature.Message {
	m.Edited, m.Text = at, text
	return m
}

// spec is a watch called id, for "guess <number>", lasting d, with guard.
func spec(id string, d time.Duration, guard string) string {
	b, _ := json.Marshal(ext.Watch{ID: id, Pattern: `\bguess \d+`, Until: time.Now().Add(d).Format(time.RFC3339), Tool: "guess", Guard: guard})
	return string(b)
}

// round starts a round, watch spec, by Alice in chat at ts, and says its
// picture went out at 5000. Its ctx carries Signal's log, as the core's
// would.
func round(t *testing.T, h *featuretest.Host, chat feature.Chat, ts int64, spec string) feature.Action {
	t.Helper()
	act := h.Message(logx.With(context.Background(), logx.For("signal")), to(said(chat, "alice-id", ts, "/round "+spec)))
	if act.Answer != "Round on" || len(act.Pictures) != 1 {
		t.Fatalf("round: %+v", act)
	}
	if act.OnSent != nil {
		act.OnSent([]int64{5000}, false)
	}
	return act
}

// chatID is the fake addon's pseudonym for chat, from /ctx there.
func chatID(t *testing.T, h *featuretest.Host, chat feature.Chat) ext.Context {
	t.Helper()
	var meta map[string]ext.Context
	if err := json.Unmarshal([]byte(h.Message(context.Background(), in(chat, "/ctx")).Answer), &meta); err != nil {
		t.Fatal(err)
	}
	return meta[ext.KeyContext]
}

// queue has the fake addon queue ops, telling the bot notify times.
func queue(t *testing.T, h *featuretest.Host, notify int, ops ...map[string]any) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"ops": ops, "notify": notify})
	if got := h.Message(context.Background(), in(inA, "/queue "+string(b))); got.Answer != "queued" {
		t.Fatalf("queue: %+v", got)
	}
}

// --- watches, through the fake addon --------------------------------------

// A watch takes the matching messages in its chat sent after it, addressed
// or not, and their edits: each is Done, and goes to the watch's tool,
// which has the bot react. A reply to its picture that doesn't match gets
// the guard; nothing else is touched, and no text reaches the log.
func TestWatch(t *testing.T) {
	h, log := startGame(t, gameConfig(""), t.TempDir())
	ctx := logx.With(context.Background(), logx.For("signal")) // as the core's: the lines name the network
	act := round(t, h, inA, 1000, spec("r1", time.Hour, "No hints during a round"))
	if act.OnSent == nil {
		t.Fatal("no OnSent, so no guard")
	}
	bobs := said(inA, "bob-id", 1001, "guess 42")
	for _, m := range []feature.Message{
		bobs, // unaddressed: on the reader goroutine
		replyTo(said(inA, "alice-id", 1002, "my guess 7"), 5000),
		to(said(inA, "alice-id", 1003, "@bot guess 8")),
		edit(bobs, 1004, "guess 43"),       // a claimed message's edit
		edit(bobs, 1005, "oops, not that"), // still claimed, though it no longer matches
	} {
		if got := h.Message(ctx, m); !got.Done || got.Answer != "" || len(got.Pictures) != 0 {
			t.Fatalf("%q: %+v", m.Text, got)
		}
	}
	for _, m := range []feature.Message{
		edit(said(inA, "bob-id", 999, "hello"), 1006, "guess 2"), // an older message's edit
		said(inA, "bob-id", 1007, "lol"),
		to(said(inA, "bob-id", 1008, "where is it?")),
		said(inB, "bob-id", 1009, "guess 3"),  // another group
		said(inDM, "bob-id", 1010, "guess 4"), // a DM, with no round
	} {
		if got := h.Message(ctx, m); !got.IsZero() {
			t.Fatalf("%q: %+v", m.Text, got)
		}
	}
	for _, text := range []string{"@bot where is this?", ""} { // with no text, such as a bare mention
		if got := h.Message(ctx, replyTo(said(inA, "bob-id", 1011, text), 5000)); got.Answer != "No hints during a round" || got.Done {
			t.Fatalf("guard for %q: %+v", text, got)
		}
	}

	eventually(t, "the guesses", func() bool { return len(guesses(t)) == 5 })
	g := guesses(t)
	var texts []string
	for _, x := range g {
		texts = append(texts, x.Text)
	}
	if want := []string{"guess 42", "my guess 7", "@bot guess 8", "guess 43", "oops, not that"}; !slices.Equal(texts, want) {
		t.Fatalf("the addon got %q", texts)
	}
	first := g[0].Context
	if first.Edited != 0 || first.Addressed || !first.Group || g[1].Context.Sender == first.Sender || !g[1].Context.Addressed {
		t.Fatalf("contexts %+v", g)
	}
	for _, e := range g[3:] {
		if e.Context.Sent != first.Sent || e.Context.Edited == 0 || e.Context.Sender != first.Sender || e.Context.Chat != first.Chat {
			t.Fatalf("an edit's context %+v, the original's %+v", e.Context, first)
		}
	}
	eventually(t, "the pins", func() bool { return len(h.Reactions()) == 5 })
	for i, r := range h.Reactions() {
		if r.Emoji != "📍" || r.Chat != inA || r.Message.Text != "" || r.Message.Timestamp < 1001 || r.Message.Sender == "" {
			t.Fatalf("reaction %d: %+v", i, r)
		}
	}
	l := log.String()
	if !regexp.MustCompile(`<6>Signal: MCP server game: watching a chat for (59m59s|1h0m0s)\n`).MatchString(l) ||
		!regexp.MustCompile(`<6>Signal: MCP server game: a watch called guess: ok in \d+ms, \d+ bytes\n`).MatchString(l) {
		t.Fatalf("log %q", l)
	}
	for _, s := range []string{"guess 4", "guess 1", "oops", "hints", "lol"} {
		if strings.Contains(l, s) {
			t.Fatalf("%q reached the log: %q", s, l)
		}
	}
}

// A watch must be allowed, and its pattern specific; it lasts at most
// watch_max.
func TestWatchRefused(t *testing.T) {
	h, log := startGame(t, gameConfig(`,"watch_max":"2s"`), t.TempDir())
	ctx := context.Background()
	for _, s := range []string{
		`{"id":"a","pattern":".*","until":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `","tool":"guess"}`,
		`{"id":"b","pattern":"(?i)\\b(see|you)\\b","until":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `","tool":"guess"}`,
		`{"id":"c","pattern":"guess (?=\\d)","until":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `","tool":"guess"}`,
		`{"id":"d","pattern":"guess \\d+","until":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `","tool":"plain"}`,
		`{"id":"e","pattern":"guess \\d+","until":"yesterday","tool":"guess"}`,
		`{"id":"f","pattern":"guess \\d+` + strings.Repeat("x", 1024) + `","until":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `","tool":"guess"}`,
	} {
		round(t, h, inA, 1000, s)
	}
	if got := h.Message(ctx, said(inA, "bob-id", 1001, "see you at guess 5")); !got.IsZero() {
		t.Fatalf("a refused watch took a message: %+v", got)
	}
	for _, want := range []string{"its pattern matches ordinary chat", "its pattern isn't RE2", "its tool isn't one the bot may call",
		"its until isn't an RFC 3339 time", "its pattern is over 1,024 characters"} {
		if !strings.Contains(log.String(), "<4>Signal: MCP server game: a watch refused: "+want+"\n") {
			t.Errorf("log %q, want %q", log.String(), want)
		}
	}

	// Asked for an hour, it lasts watch_max.
	round(t, h, inA, 2000, spec("r1", time.Hour, ""))
	if got := h.Message(ctx, said(inA, "bob-id", 2001, "guess 5")); !got.Done {
		t.Fatalf("a live watch: %+v", got)
	}
	time.Sleep(2100 * time.Millisecond)
	if got := h.Message(ctx, said(inA, "bob-id", 2002, "guess 6")); !got.IsZero() {
		t.Fatalf("an ended watch: %+v", got)
	}

	// Without the watch permission, none.
	h2, log2 := startGame(t, `{"mcpServers":{"game":`+addonServer("addon", `{"dms":true}`, gameCommands)+`}}`, t.TempDir())
	round(t, h2, inDM, 1000, spec("r1", time.Hour, ""))
	if got := h2.Message(ctx, said(inDM, "alice-id", 1001, "guess 5")); !got.IsZero() || !strings.Contains(log2.String(), "a watch refused: the addon block doesn't allow watch") {
		t.Fatalf("%+v, log %q", got, log2.String())
	}
}

// gatedStore is a Store whose saves wait while hold is locked.
type gatedStore struct {
	feature.Store
	hold  sync.Mutex
	saves chan struct{}
}

func (s *gatedStore) Save(v any) error {
	s.hold.Lock()
	defer s.hold.Unlock()
	err := s.Store.Save(v)
	select {
	case s.saves <- struct{}{}:
	default:
	}
	return err
}

// gatedHost is a featuretest.Host whose "mcp" store is a gatedStore.
type gatedHost struct {
	*featuretest.Host
	store *gatedStore
}

func (g gatedHost) Store(name string) (feature.Store, error) {
	s, err := g.Host.Store(name)
	if err != nil {
		return nil, err
	}
	g.store.Store = s
	return g.store, nil
}

// A match changes only memory: it never waits for a save, which happens on
// the saver goroutine, even while the disk is stuck.
func TestWatchNeverSavesOnTheReader(t *testing.T) {
	t.Setenv("GAME_LOG", filepath.Join(t.TempDir(), "game.log"))
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	dir := t.TempDir()
	host := featuretest.New()
	host.Bot.Model, host.Bot.CallsTools = "x/test-model", true
	host.Settings["MCP_CONFIG"], host.Settings["STATE_DIRECTORY"] = writeConfig(t, gameConfig("")), dir
	t.Cleanup(host.Stop)
	g := gatedHost{host, &gatedStore{saves: make(chan struct{}, 1)}}
	if err := Register(g); err != nil {
		t.Fatal(err)
	}
	round(t, host, inA, 1000, spec("r1", time.Hour, ""))
	eventually(t, "a save", func() bool {
		select {
		case <-g.store.saves:
			return true
		default:
			return false
		}
	})

	g.store.hold.Lock() // the disk is stuck
	done := make(chan feature.Action)
	go func() { done <- host.Message(context.Background(), said(inA, "bob-id", 1001, "guess 42")) }()
	select {
	case got := <-done:
		if !got.Done {
			t.Fatalf("%+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a match waited for a save")
	}
	g.store.hold.Unlock()
	eventually(t, "the claim saved", func() bool {
		data, _ := os.ReadFile(filepath.Join(dir, "mcp.json"))
		var s saved
		json.Unmarshal(data, &s)
		return len(s.Addons["game"].Claims) == 1
	})
}

// Watches, claims and leases outlive a restart of the bot, and of the
// addon, which the bot subscribes to again.
func TestWatchRestarts(t *testing.T) {
	defer func(d time.Duration) { restartDelay = d }(restartDelay)
	restartDelay = 10 * time.Millisecond
	dir := t.TempDir()
	h, _ := startGame(t, gameConfig(""), dir)
	ctx := context.Background()
	round(t, h, inA, 1000, spec("r1", time.Hour, "No hints"))
	bobs := said(inA, "bob-id", 1001, "guess 42")
	if !h.Message(ctx, bobs).Done {
		t.Fatal("not taken")
	}
	chat := chatID(t, h, inA).Chat
	h.Stop()

	h, log := startGame(t, gameConfig(""), dir)
	for _, m := range []feature.Message{said(inA, "alice-id", 1002, "guess 5"), edit(bobs, 1003, "never mind")} {
		if got := h.Message(ctx, m); !got.Done {
			t.Fatalf("after a restart, %q: %+v", m.Text, got)
		}
	}
	if got := h.Message(ctx, replyTo(said(inA, "bob-id", 1004, "@bot where?"), 5000)); got.Answer != "No hints" {
		t.Fatalf("after a restart, the guard: %+v", got)
	}
	queue(t, h, 1, map[string]any{"id": "1", "op": "post", "chat": chat, "text": "after a restart"})
	eventually(t, "the post", func() bool { return len(h.Posts()) == 1 })

	// The addon restarts: the bot subscribes again, and its watches stand.
	h.Message(ctx, in(inA, "/crash"))
	eventually(t, "a second subscription", func() bool { return len(gameLog(t, "subscribed")) == 3 })
	if got := h.Message(ctx, said(inA, "alice-id", 1005, "guess 6")); !got.Done {
		t.Fatalf("after the addon's restart: %+v", got)
	}
	eventually(t, "the guesses", func() bool { return len(guesses(t)) >= 3 })
	if !strings.Contains(log.String(), "<4>MCP server game exited; restarting in") {
		t.Fatalf("log %q", log.String())
	}
}

// --- the outbox, through the fake addon ------------------------------------

// Posts go to a chat the addon has a lease in, one waiting at a time, the
// rest held and merged; one dropped before it was sent is posted again; an
// op read again is applied once, even from the start of an unknown cursor;
// reactions go to known messages; a reply goes as one.
func TestOutbox(t *testing.T) {
	d := retryDelay
	t.Cleanup(func() { retryDelay = d }) // after the addon stops
	retryDelay = 50 * time.Millisecond
	h, log := startGame(t, gameConfig(`,"rate":{"per_minute":600,"burst":50}`), t.TempDir())
	ctx := context.Background()
	c := chatID(t, h, inA) // a lease, and a ref
	post := func(id, text string) map[string]any {
		return map[string]any{"id": id, "op": "post", "chat": c.Chat, "text": text}
	}
	queue(t, h, 1, post("1", "hello {"+c.Sender+"}"))
	eventually(t, "the post", func() bool { return len(h.Posts()) == 1 })
	if p := h.Posts()[0]; p.Chat != inA || p.Label != "Game" || p.Text != "hello @Alice" || p.OnSent == nil {
		t.Fatalf("post %+v", p)
	}

	// Held while the first waits, and merged. A page with both is read (one
	// of 2 or more ops in the addon's log) before the first is said sent, so
	// that neither goes out alone, however slow the machine.
	before := len(gameLog(t, "read "))
	queue(t, h, 1, post("2", "two"), post("3", "three"))
	eventually(t, "the page of two", func() bool {
		return slices.ContainsFunc(gameLog(t, "read ")[before:], func(n string) bool { k, _ := strconv.Atoi(n); return k >= 2 })
	})
	time.Sleep(100 * time.Millisecond) // and applied, which follows its reading at once
	if n := len(h.Posts()); n != 1 {
		t.Fatalf("%d posts while one waits", n)
	}
	h.Posts()[0].OnSent([]int64{1}, false)
	eventually(t, "the held posts", func() bool { return len(h.Posts()) == 2 })
	if p := h.Posts()[1]; p.Text != "two\n\nthree" {
		t.Fatalf("held %q", p.Text)
	}

	// Dropped before it was sent: posted again, as it was, with one read
	// meanwhile after it.
	h.Posts()[1].OnSent(nil, true)
	queue(t, h, 1, post("3b", "three and a half"))
	eventually(t, "the post again", func() bool { return len(h.Posts()) == 3 })
	h.Posts()[2].OnSent([]int64{2}, false)
	eventually(t, "the next post", func() bool { return len(h.Posts()) == 4 })
	h.Posts()[3].OnSent([]int64{3}, false)
	if p := h.Posts(); p[2].Text != "two\n\nthree" || p[3].Text != "three and a half" {
		t.Fatalf("again %q, %q", p[2].Text, p[3].Text)
	}

	// Read again, from the start, after the addon's cursor is unknown: only
	// the new op is applied.
	h.Message(ctx, in(inA, "/epoch"))
	queue(t, h, 1, post("3", "three again"), post("4", "four"))
	eventually(t, "the new post", func() bool { return len(h.Posts()) == 5 })
	time.Sleep(100 * time.Millisecond)
	if p := h.Posts(); len(p) != 5 || p[4].Text != "four" {
		t.Fatalf("posts %+v", p)
	}
	h.Posts()[4].OnSent(nil, false)

	// A reaction, to a message the addon has a ref for; ops it may not do,
	// or for a chat it has no lease in, are dropped and counted.
	queue(t, h, 1, map[string]any{"id": "5", "op": "react", "ref": c.Ref, "emoji": "👀"},
		map[string]any{"id": "6", "op": "react", "ref": "r_unknown", "emoji": "👀"},
		post("", "no id"), map[string]any{"id": "7", "op": "post", "chat": "c_elsewhere", "text": "x"},
		map[string]any{"id": "8", "op": "dance"})
	eventually(t, "the reaction", func() bool { return len(h.Reactions()) == 1 })
	if r := h.Reactions()[0]; r.Emoji != "👀" || r.Chat != inA || r.Message.Sender != "alice-id" || r.Message.Timestamp != 1700000000000 {
		t.Fatalf("reaction %+v", r)
	}
	eventually(t, "the drops", func() bool {
		return strings.Contains(log.String(), "<4>addon game: dropped 4 ops: 1 for a chat without a lease, 1 of an unknown kind, 1 reactions to an unknown message, 1 without an id\n")
	})
	if len(h.Posts()) != 5 || strings.Contains(log.String(), "hello") {
		t.Fatalf("posts %d, log %q", len(h.Posts()), log.String())
	}

	// A reply to the first post, which went out at 1.
	reply := post("9", "a reply")
	reply["replyTo"] = "1"
	queue(t, h, 1, reply)
	eventually(t, "the reply", func() bool { return len(h.Posts()) == 6 })
	if p := h.Posts()[5]; p.Text != "a reply" || p.ReplyTo != 1 {
		t.Fatalf("reply %+v", p)
	}
}

// A post goes as a merged post only while their pictures fit in one; the
// cursor moves past a post only once it is sent.
func TestOutboxDelivery(t *testing.T) {
	cfg := everything
	cfg.Rate = rateConfig{600, 100}
	a, _ := unitAddon(cfg)
	h := featuretest.New()
	h.Bot.Network = "slack"
	a.host = h
	a.lease(inA)
	id := a.chatID(inA)
	pic := []ext.Image{{Data: tinyPNG(), MimeType: "image/png"}}
	postOp := func(n string, images []ext.Image) ext.Op {
		return ext.Op{ID: n, Op: "post", Chat: id, Text: "post " + n, Images: images}
	}
	for _, o := range []ext.Op{postOp("1", nil), postOp("2", pic), postOp("3", pic), postOp("4", pic), postOp("5", nil)} {
		if why := a.apply(o); why != "" {
			t.Fatalf("%s: %s", o.ID, why)
		}
	}
	a.next = "c.5"
	a.settle()
	if a.cursor != "" {
		t.Fatalf("the cursor moved to %q before the posts were sent", a.cursor)
	}
	var texts []string
	for i := 0; i < len(h.Posts()); i++ {
		texts = append(texts, h.Posts()[i].Text)
		h.Posts()[i].OnSent([]int64{int64(i)}, false)
	}
	if want := []string{"post 1", "post 2\n\npost 3", "post 4\n\npost 5"}; !slices.Equal(texts, want) {
		t.Fatalf("posts %q", texts)
	}
	if a.cursor != "c.5" || len(a.applied) != 5 {
		t.Fatalf("cursor %q, applied %q", a.cursor, a.applied)
	}
}

// Posts held behind one are merged only while their texts fit in one post
// whole: two long ones go one after the other, neither cut.
func TestOutboxMergeKeepsTexts(t *testing.T) {
	a, _ := unitAddon(everything)
	h := featuretest.New()
	a.host = h
	a.lease(inA)
	id := a.chatID(inA)
	long := strings.Repeat("é", maxAnswer/2+1000)
	for i, text := range []string{"first", long, long} {
		if why := a.apply(ext.Op{ID: strconv.Itoa(i), Op: "post", Chat: id, Text: text}); why != "" {
			t.Fatal(why)
		}
	}
	var texts []string
	for i := 0; i < len(h.Posts()); i++ {
		texts = append(texts, h.Posts()[i].Text)
		h.Posts()[i].OnSent([]int64{int64(i)}, false)
	}
	if !slices.Equal(texts, []string{"first", long, long}) {
		t.Fatalf("%d posts, of %v runes", len(texts), func() (n []int) {
			for _, s := range texts {
				n = append(n, utf8.RuneCountInString(s))
			}
			return
		}())
	}
}

// A post with replyTo is sent as a reply to the post op it names, if that
// was sent in the same chat in the last 24 hours, else plainly; it is never
// merged with another post, either way. What was sent is kept over a
// restart, the last maxPosted of it.
func TestOutboxReplies(t *testing.T) {
	cfg := everything
	cfg.Rate = rateConfig{6000, 1000}
	a, now := unitAddon(cfg)
	h := featuretest.New()
	a.host = h
	a.lease(inA)
	a.lease(inB)
	idA, idB := a.chatID(inA), a.chatID(inB)
	n := 0
	post := func(chat, text, replyTo string) ext.Op {
		n++
		return ext.Op{ID: strconv.Itoa(n), Op: "post", Chat: chat, Text: text, ReplyTo: replyTo}
	}
	apply := func(ops ...ext.Op) {
		t.Helper()
		for _, o := range ops {
			if why := a.apply(o); why != "" {
				t.Fatalf("%s: %s", o.ID, why)
			}
		}
	}
	sent := 0
	// next is the next post mailed, said to be sent at ts and ts+1.
	next := func(ts int64) feature.Post {
		t.Helper()
		if len(h.Posts()) <= sent {
			t.Fatalf("no post %d", sent+1)
		}
		p := h.Posts()[sent]
		sent++
		p.OnSent([]int64{ts, ts + 1}, false)
		return p
	}
	expect := func(ts int64, text string, replyTo int64) {
		t.Helper()
		if p := next(ts); p.Text != text || p.ReplyTo != replyTo {
			t.Fatalf("post %q replying to %d; want %q replying to %d", p.Text, p.ReplyTo, text, replyTo)
		}
	}

	question := post(idA, "What is the capital of France?", "")
	apply(question)
	expect(100, question.Text, 0)
	// Held behind a waiting post: a reply isn't merged into the post held
	// before it, nor a later post into the reply.
	apply(post(idA, "Waiting", ""), post(idA, "Held", ""), post(idA, "It was Paris.", question.ID), post(idA, "Next question", ""))
	expect(200, "Waiting", 0)
	expect(300, "Held", 0)
	expect(400, "It was Paris.", 100)
	expect(500, "Next question", 0)
	if len(h.Posts()) != sent {
		t.Fatalf("%d posts", len(h.Posts()))
	}
	// An op the bot doesn't know, or one sent in another chat: plainly.
	apply(post(idA, "unknown", "nope"))
	expect(600, "unknown", 0)
	apply(post(idB, "elsewhere", question.ID))
	expect(700, "elsewhere", 0)

	// After a restart, as saved.
	data, err := json.Marshal(a.state())
	if err != nil {
		t.Fatal(err)
	}
	var st addonState
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	if p := st.Posted[question.ID]; p.Chat != idA || p.Sent != 100 {
		t.Fatalf("saved %+v", st.Posted)
	}
	a, _ = unitAddon(cfg)
	a.now = func() time.Time { return *now }
	a.host = h
	a.restore(st)
	apply(post(idA, "Paris, again.", question.ID))
	expect(800, "Paris, again.", 100)

	// 24 hours on, forgotten.
	*now = now.Add(postedLife)
	a.lease(inA)
	apply(post(idA, "Too late", question.ID))
	if len(a.state().Posted) != 0 {
		t.Fatalf("kept %+v", a.state().Posted)
	}
	expect(900, "Too late", 0)

	// Only the last maxPosted are kept, and restored.
	first := ""
	for i := range maxPosted + 3 {
		o := post(idA, "post", "")
		first = cmp.Or(first, o.ID)
		apply(o)
		next(int64(1000 + i))
		*now = now.Add(time.Second)
	}
	st = a.state()
	if len(st.Posted) != maxPosted || st.Posted[first].Sent != 0 || st.Posted[strconv.Itoa(n)].Sent != int64(1000+maxPosted+2) {
		t.Fatalf("%d kept", len(st.Posted))
	}
	for i := range 10 {
		st.Posted["extra"+strconv.Itoa(i)] = posted{Chat: idA, Sent: 1, Expires: now.Add(postedLife + time.Duration(i)*time.Second)}
	}
	a.restore(st)
	if len(a.posted) != maxPosted || a.posted["extra0"].Sent != 1 || a.posted[strconv.Itoa(n-maxPosted+10)].Sent != 0 || a.posted[strconv.Itoa(n-maxPosted+11)].Sent == 0 {
		t.Fatalf("%d restored", len(a.posted))
	}
}

// A reaction can go on the addon's own post, named by its op's ID, as a
// reaction to the bot's own message at the post's first timestamp: only one
// sent in that chat and remembered, with one of ref or post, with the react
// permission, a lease, and within the rate.
func TestOutboxReactToPost(t *testing.T) {
	cfg := everything
	cfg.Rate = rateConfig{1, 3}
	a, now := unitAddon(cfg)
	h := featuretest.New()
	a.host = h
	a.lease(inA)
	a.lease(inB)
	idA, idB := a.chatID(inA), a.chatID(inB)
	if why := a.apply(ext.Op{ID: "q", Op: "post", Chat: idA, Text: "Question"}); why != "" {
		t.Fatal(why)
	}
	h.Posts()[0].OnSent([]int64{100, 101}, false)
	react := func(id, chat, post, ref string) string {
		return a.apply(ext.Op{ID: id, Op: "react", Chat: chat, Post: post, Ref: ref, Emoji: "⏰"})
	}
	if why := react("1", idA, "q", ""); why != "" {
		t.Fatal(why)
	}
	if r := h.Reactions(); len(r) != 1 || r[0].Chat != inA || r[0].Emoji != "⏰" || !r[0].Message.Bot || r[0].Message.Timestamp != 100 || r[0].Message.Sender != "" {
		t.Fatalf("reactions %+v", r)
	}
	for _, c := range []struct{ id, chat, post, ref, why string }{
		{"2", idA, "nope", "", "reactions to an unknown post"},
		{"3", idB, "q", "", "reactions to an unknown post"}, // sent in another chat
		{"4", idA, "", "", "malformed reactions"},
		{"5", idA, "q", "r_" + strings.Repeat("a", 26), "malformed reactions"},
	} {
		if why := react(c.id, c.chat, c.post, c.ref); why != c.why {
			t.Errorf("%s: %q, want %q", c.id, why, c.why)
		}
	}
	// Two more within the rate (reactions have a rate of their own, which
	// the post didn't take), then none; and the posts' rate is untouched.
	for _, id := range []string{"6", "6b"} {
		if why := react(id, idA, "q", ""); why != "" {
			t.Fatal(why)
		}
	}
	if why := react("7", idA, "q", ""); why != "reactions over the rate limit" {
		t.Fatalf("past the rate: %q", why)
	}
	if why := a.apply(ext.Op{ID: "q2", Op: "post", Chat: idA, Text: "Another"}); why != "" {
		t.Fatalf("a post after the reactions: %q", why)
	}
	// Without a lease.
	delete(a.leases, idA)
	if why := react("8", idA, "q", ""); why != "for a chat without a lease" {
		t.Fatalf("without a lease: %q", why)
	}
	if n := len(h.Reactions()); n != 3 {
		t.Fatalf("%d reactions", n)
	}
	// Once the post is too old to be remembered.
	*now = now.Add(postedLife)
	a.lease(inA)
	if why := react("9", idA, "q", ""); why != "reactions to an unknown post" {
		t.Fatalf("an old post: %q", why)
	}
	// Without the react permission.
	cfg.React = false
	a, _ = unitAddon(cfg)
	a.host = h
	a.lease(inA)
	a.rememberPosted(idA, []string{"q"}, []int64{100})
	if why := react("10", idA, "q", ""); why != "reactions not allowed" {
		t.Fatalf("without react: %q", why)
	}
}

// outboxTest is an addon that may post in inA and inB, for an outbox test
// in fake time (testing/synctest): drops says how the next tries of a post
// go, by its text: "" sent, "no" refused, "unsure" not answered, "down" the
// network unreachable.
type outboxTest struct {
	*addon
	h      *featuretest.Host
	chat   string
	n      int
	log    *logx.Buffer
	answer func(p feature.Post) string
}

func newOutboxTest(t *testing.T, cfg addonConfig) *outboxTest {
	o := &outboxTest{h: featuretest.New(), log: &logx.Buffer{}}
	t.Cleanup(logx.SetOutput(o.log, o.log, true))
	cfg.watchMax = 72 * time.Hour
	o.addon, _ = unitAddon(cfg)
	o.now = time.Now
	o.host = o.h
	o.lease(inA)
	o.lease(inB)
	o.chat = o.chatID(inA)
	return o
}

// run answers posts as they are made for d, by o.answer.
func (o *outboxTest) run(d time.Duration) (texts []string) {
	for end := time.Now().Add(d); ; {
		synctest.Wait()
		for ; o.n < len(o.h.Posts()); o.n++ {
			p := o.h.Posts()[o.n]
			how := ""
			if o.answer != nil {
				how = o.answer(p)
			}
			texts = append(texts, strings.TrimSpace(p.Text+" "+how))
			switch how {
			case "":
				p.OnSent([]int64{int64(100 + o.n)}, false)
			case "down":
				p.Failed(feature.Down)
				p.OnSent(nil, true)
			case "unsure":
				p.Failed(feature.Unsure)
				p.OnSent(nil, true)
			default:
				p.OnSent(nil, true)
			}
		}
		if !time.Now().Before(end) {
			return texts
		}
		time.Sleep(max(time.Second, d/1000))
	}
}

// keyed is a post that is never merged, as it sets the reply keyboard.
func (o *outboxTest) keyed(id string) ext.Op {
	return ext.Op{ID: id, Op: "post", Chat: o.chat, Text: id, Keyboard: []string{"key"}}
}

func (o *outboxTest) read(t *testing.T, ops ...ext.Op) {
	t.Helper()
	for _, op := range ops {
		if why := o.apply(op); why != "" {
			t.Fatalf("%s: %s", op.ID, why)
		}
	}
}

// A post dropped before it was sent keeps its place: all that is read
// after it in its chat, a reply to it and a delete of an earlier one too,
// goes once it has gone, in order, and past the rate's burst; another
// chat's go on. Read again meanwhile, none is made twice.
func TestOutboxKeepsOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := everything
		cfg.Rate = rateConfig{20, 5}
		o := newOutboxTest(t, cfg)
		o.h.Bot.Caps = feature.Caps{Keyboard: true, Delete: true}
		o.read(t, o.keyed("0"))
		o.run(0)
		down := true
		o.answer = func(p feature.Post) string {
			if down && p.Chat == inA {
				return "down"
			}
			return ""
		}
		ops := []ext.Op{o.keyed("1"), o.keyed("2"), {ID: "x", Op: "post", Chat: o.chatID(inB), Text: "x"},
			{ID: "d", Op: "delete", Chat: o.chat, Post: "0"},
			{ID: "3", Op: "post", Chat: o.chat, Text: "3", ReplyTo: "1"}, o.keyed("4")}
		o.read(t, ops...)
		if got := o.run(0); !slices.Equal(got, []string{"1 down", "x"}) {
			t.Fatalf("first %q", got)
		}
		o.read(t, ops...)
		for _, s := range o.run(3 * time.Hour) {
			if s != "1 down" {
				t.Fatalf("while down %q", s)
			}
		}
		if len(o.h.Deleted()) != 0 {
			t.Fatal("deleted before the posts read before it were sent")
		}
		o.lease(inA) // renewed, as a message there does
		down = false
		if got := o.run(2 * time.Minute); !slices.Equal(got, []string{"1", "2", "3", "4"}) {
			t.Fatalf("after %q", got)
		}
		posts := o.h.Posts()
		if len(o.h.Deleted()) != 1 || posts[len(posts)-2].ReplyTo == 0 {
			t.Fatalf("deleted %v, reply to %d", o.h.Deleted(), posts[len(posts)-2].ReplyTo)
		}
		if len(o.sending) != 0 || len(o.waiting) != 0 || len(o.trouble) != 0 {
			t.Fatalf("sending %v, waiting %v, trouble %v", o.sending, o.waiting, o.trouble)
		}
	})
}

// A post the network refuses is given up after about a minute, and the
// chat's next goes; where it refuses them all, those after the first are
// tried once each. The cursor moves past them.
func TestOutboxRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, everything)
		o.answer = func(p feature.Post) string {
			if p.Text == "1" {
				return "no"
			}
			return ""
		}
		o.read(t, o.keyed("1"), o.keyed("2"))
		o.next = "c.2"
		got := o.run(61 * time.Second)
		if len(got) != maxPostTries-1 {
			t.Fatalf("within a minute %q", got)
		}
		if got = o.run(5 * time.Second); !slices.Equal(got, []string{"1 no", "2"}) || o.cursor != "c.2" {
			t.Fatalf("then %q, cursor %q", got, o.cursor)
		}
		if !strings.Contains(o.log.String(), "addon game: 1 posts dropped: not sent after 6 tries\n") {
			t.Fatalf("log %q", o.log.String())
		}

		o.answer = func(feature.Post) string { return "no" }
		o.read(t, o.keyed("3"), o.keyed("4"), o.keyed("5"))
		if got := o.run(63 * time.Second); len(got) != maxPostTries+2 || got[len(got)-1] != "5 no" {
			t.Fatalf("a dead chat %q", got)
		}
		if len(o.sending) != 0 {
			t.Fatalf("sending %v", o.sending)
		}
	})
}

// While the network can't be reached a post is tried for a day, then given
// up, those after it tried once each until it is back.
func TestOutboxDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, everything)
		o.leases[o.chat] = lease{Chat: inA, Expires: time.Now().Add(72 * time.Hour)}
		o.answer = func(feature.Post) string { return "down" }
		o.read(t, o.keyed("1"), o.keyed("2"))
		for _, s := range o.run(maxDown - time.Minute) {
			if s != "1 down" {
				t.Fatalf("within a day %q", s)
			}
		}
		got := o.run(3 * time.Minute)
		if got[len(got)-1] != "2 down" || len(o.sending) != 0 {
			t.Fatalf("after a day %q, sending %v", got, o.sending)
		}
		o.answer = nil
		o.read(t, o.keyed("3"))
		if got := o.run(0); !slices.Equal(got, []string{"3"}) || len(o.trouble) != 0 {
			t.Fatalf("back %q", got)
		}
	})
}

// An edit, a delete and a buttons op the network can't be reached for are
// made once it is back, in order: a buttons op never overtakes a post read
// before it, nor a reaction the post it is for.
func TestOutboxDownOps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, everything)
		o.only = map[string]bool{"press": true}
		o.h.Bot.Caps = feature.Caps{Keyboard: true, Delete: true, Edit: true, Buttons: true}
		row := func(s string) [][]ext.Button { return [][]ext.Button{{{Label: s, Data: "1"}}} }
		o.read(t, ext.Op{ID: "q", Op: "post", Chat: o.chat, Text: "q", Buttons: row("Go"), OnPress: "press"}, o.keyed("1"))
		o.run(0)
		down := true
		o.answer = func(feature.Post) string {
			if down {
				return "down"
			}
			return ""
		}
		o.h.SetFailing(feature.Down)
		o.read(t, o.keyed("2"),
			ext.Op{ID: "r", Op: "react", Chat: o.chat, Post: "2", Emoji: "👍"},
			ext.Op{ID: "b", Op: "buttons", Chat: o.chat, Post: "q", Buttons: row("Gone")},
			ext.Op{ID: "d", Op: "delete", Chat: o.chat, Post: "1"},
			o.keyed("3"))
		for _, s := range o.run(time.Hour) {
			if s != "2 down" {
				t.Fatalf("while down %q", s)
			}
		}
		if n := len(o.h.Reactions()); n != 0 || o.done["b"] || o.done["r"] {
			t.Fatalf("%d reactions, done %v", n, o.done)
		}
		n := len(o.h.Posts())
		o.answer = func(p feature.Post) string { // only the post goes at first
			if p.Edit != 0 && down {
				return "down"
			}
			return ""
		}
		o.run(2 * time.Minute)
		if n := len(o.h.Reactions()); n != 1 || o.done["b"] || o.done["d"] {
			t.Fatalf("after the post: %d reactions, done %v", n, o.done)
		}
		down = false
		o.run(2 * time.Minute)
		if len(o.h.Deleted()) != 0 || !o.done["b"] || o.done["d"] || o.done["3"] {
			t.Fatalf("after the buttons: deleted %v, done %v", o.h.Deleted(), o.done)
		}
		o.h.SetFailing(feature.Refused)
		o.run(2 * time.Minute)
		posts := o.h.Posts()[n:]
		if len(o.h.Deleted()) != 1 || posts[len(posts)-1].Text != "3" || len(o.sending) != 0 || len(o.waiting) != 0 || len(o.trouble) != 0 {
			t.Fatalf("back: deleted %v, last %q, sending %v, waiting %v, trouble %v", o.h.Deleted(), posts[len(posts)-1].Text, o.sending, o.waiting, o.trouble)
		}
	})
}

// An edit, a delete and a buttons op the network didn't answer are made a
// few times more, as a post is, and one it refused only once.
func TestOutboxUnsureOps(t *testing.T) {
	for how, tries := range map[string]int{"unsure": maxPostTries, "no": 1} {
		synctest.Test(t, func(t *testing.T) {
			o := newOutboxTest(t, everything)
			o.only = map[string]bool{"press": true}
			o.h.Bot.Caps = feature.Caps{Keyboard: true, Delete: true, Edit: true, Buttons: true}
			row := func(s string) [][]ext.Button { return [][]ext.Button{{{Label: s, Data: "1"}}} }
			o.read(t, ext.Op{ID: "q", Op: "post", Chat: o.chat, Text: "q", Buttons: row("Go"), OnPress: "press"}, o.keyed("1"),
				ext.Op{ID: "p", Op: "post", Chat: o.chat, Text: "p"})
			o.run(0)
			o.answer = func(feature.Post) string { return how }
			for _, op := range []ext.Op{{ID: "e", Op: "edit", Chat: o.chat, Post: "p", Text: "new"}, {ID: "b", Op: "buttons", Chat: o.chat, Post: "q", Buttons: row("Gone")}} {
				o.read(t, op)
				if got := o.run(2 * time.Minute); len(got) != tries || !o.done[op.ID] {
					t.Fatalf("%s, %s: tried %q, done %v", how, op.ID, got, o.done)
				}
			}
			if how == "unsure" {
				o.h.SetFailing(feature.Unsure)
				o.read(t, ext.Op{ID: "d", Op: "delete", Chat: o.chat, Post: "1"})
				o.run(5 * time.Second)
				o.h.SetFailing(feature.Refused)
				o.run(time.Minute)
				if len(o.h.Deleted()) != 1 || !o.done["d"] {
					t.Fatalf("deleted %v, done %v", o.h.Deleted(), o.done)
				}
			}
			if len(o.waiting) != 0 || len(o.trouble) != 0 {
				t.Fatalf("waiting %v, trouble %v", o.waiting, o.trouble)
			}
		})
	}
}

// Once a post is given up with none behind it, the chat's trouble is over:
// a later post gets all its own tries, whether the last was refused or the
// network was down.
func TestOutboxTroubleForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, everything)
		o.leases[o.chat] = lease{Chat: inA, Expires: time.Now().Add(72 * time.Hour)}
		how := "no"
		o.answer = func(feature.Post) string { return how }
		for _, id := range []string{"1", "2"} {
			o.read(t, o.keyed(id))
			if got := o.run(2 * time.Minute); len(got) != maxPostTries || len(o.trouble) != 0 {
				t.Fatalf("%s: tried %q, trouble %v", id, got, o.trouble)
			}
		}
		how = "down"
		o.read(t, o.keyed("3"))
		o.run(maxDown + 2*time.Minute)
		if !o.done["3"] || len(o.trouble) != 0 {
			t.Fatalf("done %v, trouble %v", o.done, o.trouble)
		}
		o.read(t, o.keyed("4"))
		if got := o.run(time.Hour); len(got) < 50 || o.done["4"] {
			t.Fatalf("a later outage: %d tries, done %v", len(got), o.done["4"])
		}
	})
}

// A post under a DM pass offered is tried again as any is, its offer kept
// meanwhile, and gives the pass once it goes; when the offer ends, it is
// given up. One with a report is tried once.
func TestOutboxOffered(t *testing.T) {
	for _, tc := range []struct {
		name, report string
		how          string
		back         bool
	}{
		{"back in time", "", "down", true},
		{"unsure, back in time", "", "unsure", true},
		{"down too long", "", "down", false},
		{"reported", "press", "down", false},
	} {
		synctest.Test(t, func(t *testing.T) {
			cfg := everything
			cfg.DMs, cfg.DMFromGroups = true, true
			o := newOutboxTest(t, cfg)
			o.only = map[string]bool{"press": true}
			o.h.Bot.Caps = feature.Caps{Keyboard: true}
			o.offerPass(o.logFor(inA), aliceDM, o.chatID(inA))()
			how := tc.how
			o.answer = func(feature.Post) string { return how }
			dm := o.chatID(aliceDM)
			o.read(t, ext.Op{ID: "1", Op: "post", Chat: dm, Text: "1", Report: tc.report})
			got := o.run(45 * time.Second)
			if tc.report != "" {
				if len(got) != 1 || !o.done["1"] {
					t.Fatalf("%s: tried %q, done %v", tc.name, got, o.done)
				}
				return
			}
			if len(got) < 4 || !o.offering(aliceDM) || o.passHeld(aliceDM) {
				t.Fatalf("%s: tried %q, offered %v", tc.name, got, o.offering(aliceDM))
			}
			if tc.back {
				how = ""
			}
			o.run(offerLife + 2*maxDownRetry)
			if !o.done["1"] || o.passHeld(aliceDM) != tc.back || o.offering(aliceDM) || len(o.waiting) != 0 || len(o.trouble) != 0 {
				t.Fatalf("%s: done %v, pass %v, offered %v, waiting %v, trouble %v", tc.name, o.done, o.passHeld(aliceDM), o.offering(aliceDM), o.waiting, o.trouble)
			}
		})
	}
}

// An outage that ended with an edit, or with a post given up for want of a
// lease, is over: a later one is waited out from its own start.
func TestOutboxTroubleEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, everything)
		o.h.Bot.Caps = editCaps
		o.leases[o.chat] = lease{Chat: inA, Expires: time.Now().Add(72 * time.Hour)}
		o.read(t, ext.Op{ID: "1", Op: "post", Chat: o.chat, Text: "1"})
		o.run(0)
		how := "down"
		o.answer = func(feature.Post) string { return how }
		o.read(t, ext.Op{ID: "e", Op: "edit", Chat: o.chat, Post: "1", Text: "new"})
		o.run(0)
		how = ""
		o.run(time.Minute)
		if !o.done["e"] || len(o.trouble) != 0 {
			t.Fatalf("after the edit: done %v, trouble %v", o.done, o.trouble)
		}

		how = "down"
		o.read(t, ext.Op{ID: "2", Op: "post", Chat: o.chat, Text: "2"})
		o.run(0)
		o.mu.Lock()
		delete(o.leases, o.chat)
		o.mu.Unlock()
		o.run(time.Minute)
		if !o.done["2"] || len(o.trouble) != 0 {
			t.Fatalf("without a lease: done %v, trouble %v", o.done, o.trouble)
		}
	})
}

// Once the addon's lease ends while a post waits, those behind it are given
// up with it, unsent; a change of buttons alone, which needs none, is made.
func TestOutboxLeaseEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, everything)
		o.only = map[string]bool{"press": true}
		o.h.Bot.Caps = feature.Caps{Keyboard: true, Buttons: true}
		row := [][]ext.Button{{{Label: "Go", Data: "1"}}}
		o.read(t, ext.Op{ID: "q", Op: "post", Chat: o.chat, Text: "q", Buttons: row, OnPress: "press"})
		o.run(0)
		o.answer = func(feature.Post) string { return "down" }
		o.read(t, o.keyed("1"), o.keyed("2"),
			ext.Op{ID: "t", Op: "typing", Chat: o.chat},
			ext.Op{ID: "b", Op: "buttons", Chat: o.chat, Post: "q", Buttons: row},
			o.keyed("3"))
		o.run(0)
		o.answer = nil // the network is back
		o.mu.Lock()
		delete(o.leases, o.chat)
		o.mu.Unlock()
		if got := o.run(time.Minute); !slices.Equal(got, []string{"q"}) {
			t.Fatalf("without a lease %q", got)
		}
		if chats, _ := o.h.Typings(); len(chats) != 0 || len(o.sending) != 0 || len(o.waiting) != 0 {
			t.Fatalf("typing in %v, sending %v, waiting %v", chats, o.sending, o.waiting)
		}
		if s := o.log.String(); strings.Count(s, "posts dropped") != 3 || strings.Contains(s, " 0 posts") {
			t.Fatalf("log %q", s)
		}
	})
}

// A reaction waiting for its post, which goes as the bot stops, isn't
// counted as made: it is read again after the restart.
func TestOutboxReactStopping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, everything)
		o.read(t, o.keyed("1"), ext.Op{ID: "r", Op: "react", Chat: o.chat, Post: "1", Emoji: "👍"})
		o.h.Closing = true
		o.run(0)
		if !o.done["1"] || o.done["r"] || len(o.h.Reactions()) != 0 {
			t.Fatalf("done %v, %d reactions", o.done, len(o.h.Reactions()))
		}
		o.h.Closing = false // it isn't stopping after all
		o.run(2 * maxDownRetry)
		if !o.done["r"] || len(o.h.Reactions()) != 1 || len(o.waiting) != 0 {
			t.Fatalf("done %v, %d reactions", o.done, len(o.h.Reactions()))
		}
	})
}

// Posts read but not sent when the bot restarts are read and sent again,
// within the rate they were already counted against; where the addon's
// lease has ended meanwhile, one waiting is given up.
func TestOutboxRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := everything
		cfg.Rate = rateConfig{1, 3}
		o := newOutboxTest(t, cfg)
		o.answer = func(feature.Post) string { return "down" }
		ops := []ext.Op{o.keyed("1"), o.keyed("2"), o.keyed("3")}
		o.read(t, ops...)
		o.run(0)
		for i := range 4 {
			time.Sleep(time.Minute)
			ops = append(ops, o.keyed(fmt.Sprint("m", i)))
			o.read(t, ops[len(ops)-1])
		}
		o.h.Closing = true
		o.run(2 * time.Minute)
		s := o.state()

		n := newOutboxTest(t, cfg)
		n.restore(s)
		n.read(t, ops...)
		if got := n.run(0); len(got) != len(ops) {
			t.Fatalf("after the restart %q", got)
		}
		if why := n.apply(n.keyed("new")); why != "" {
			t.Fatal(why)
		}
		n.run(0)

		n.answer = func(feature.Post) string { return "no" }
		time.Sleep(time.Minute)
		n.read(t, n.keyed("last"))
		n.run(0)
		n.mu.Lock()
		delete(n.leases, n.chat)
		n.mu.Unlock()
		if got := n.run(time.Minute); len(got) != 0 || len(n.sending) != 0 {
			t.Fatalf("without a lease %q, sending %v", got, n.sending)
		}
	})
}

// Every op is remembered while the cursor waits for a post, as each is
// read again until it moves; then only the last maxApplied.
func TestAppliedKept(t *testing.T) {
	a, _ := unitAddon(everything)
	a.sending["p"], a.next = true, "c.1"
	for i := range maxApplied + 10 {
		a.remember(strconv.Itoa(i))
	}
	if a.settle(); !a.done["0"] {
		t.Fatal("forgotten while it may be read again")
	}
	delete(a.sending, "p")
	if a.settle(); a.done["0"] || !a.done["10"] || len(a.applied) != maxApplied || a.cursor != "c.1" {
		t.Fatalf("%d kept, cursor %q", len(a.applied), a.cursor)
	}
}

// One reader per addon: a burst of news never makes two reads at once, a
// read misses nothing that came during it, and news the addon never sent is
// read with the next.
func TestOutboxReader(t *testing.T) {
	h, _ := startGame(t, gameConfig(`,"rate":{"per_minute":600,"burst":50}`), t.TempDir())
	c := chatID(t, h, inA)
	react := func(id string) map[string]any {
		return map[string]any{"id": id, "op": "react", "ref": c.Ref, "emoji": "👍"}
	}
	queue(t, h, 0, react("1")) // its news lost
	time.Sleep(100 * time.Millisecond)
	if n := len(h.Reactions()); n != 0 {
		t.Fatalf("%d reactions without news", n)
	}
	queue(t, h, 1, react("2"))
	eventually(t, "both reactions", func() bool { return len(h.Reactions()) == 2 })

	var ops []map[string]any
	for i := range 7 {
		ops = append(ops, react(strconv.Itoa(10+i)))
	}
	queue(t, h, 20, ops...)
	eventually(t, "every reaction", func() bool { return len(h.Reactions()) == 9 })
	time.Sleep(100 * time.Millisecond)
	if n := len(h.Reactions()); n != 9 {
		t.Fatalf("%d reactions", n)
	}
	for _, l := range gameLog(t, "reading ") {
		if l != "1" {
			t.Fatalf("%s reads at once", l)
		}
	}
}

// Posts and reactions are rate limited per chat: past the burst, dropped
// and counted.
func TestOutboxRate(t *testing.T) {
	h, log := startGame(t, gameConfig(`,"rate":{"per_minute":1,"burst":2}`), t.TempDir())
	c := chatID(t, h, inA)
	var ops []map[string]any
	for i := range 3 {
		ops = append(ops, map[string]any{"id": strconv.Itoa(i), "op": "react", "ref": c.Ref, "emoji": "👍"})
	}
	queue(t, h, 1, ops...)
	eventually(t, "the drop", func() bool { return strings.Contains(log.String(), "dropped 1 op: 1 reactions over the rate limit") })
	if n := len(h.Reactions()); n != 2 {
		t.Fatalf("%d reactions", n)
	}
}

// An unwatch ends a watch; one that comes first ends it before it begins.
func TestOutboxUnwatch(t *testing.T) {
	h, log := startGame(t, gameConfig(""), t.TempDir())
	ctx := context.Background()
	c := chatID(t, h, inA)
	round(t, h, inA, 1000, spec("r1", time.Hour, ""))
	queue(t, h, 1, map[string]any{"id": "1", "op": "unwatch", "chat": c.Chat, "watch": "r1"},
		map[string]any{"id": "2", "op": "unwatch", "chat": c.Chat, "watch": "r2"})
	eventually(t, "the unwatch", func() bool { return h.Message(ctx, said(inA, "bob-id", 1001, "guess 5")).IsZero() })
	round(t, h, inA, 1002, spec("r2", time.Hour, ""))
	if got := h.Message(ctx, said(inA, "bob-id", 1003, "guess 5")); !got.IsZero() {
		t.Fatalf("a watch ended before it began: %+v", got)
	}
	if !strings.Contains(log.String(), "a watch refused: the addon ended it before it began") {
		t.Fatalf("log %q", log.String())
	}
}

// --- in memory ------------------------------------------------------------------

// unitAddon is an addon with no server, allowed everywhere, on a clock the
// test moves.
func unitAddon(cfg addonConfig) (*addon, *time.Time) {
	a := newAddon("game", "Game", cfg, bytes.Repeat([]byte{7}, secretSize), nil, map[string]bool{"guess": true})
	now := time.Unix(1800000000, 0)
	a.now = func() time.Time { return now }
	return a, &now
}

var everything = addonConfig{Chats: []string{"all"}, DMs: true, Watch: true, Post: true, React: true, watchMax: time.Hour, Rate: rateConfig{20, 5}}

// specAt is a watch spec ending at until.
func specAt(id string, until time.Time) ext.Watch {
	return ext.Watch{ID: id, Pattern: `\bguess \d+`, Until: until.Format(time.RFC3339), Tool: "guess"}
}

// A watch's ID and pattern are measured in characters, as addon/schema.json
// counts them, whatever their script.
func TestWatchSizesInCharacters(t *testing.T) {
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	a, now := unitAddon(everything)
	cmd := said(inA, "alice-id", 1000, "/round")
	w := func(id, pattern string) ext.Watch {
		s := specAt(id, now.Add(time.Minute))
		s.Pattern = pattern
		return s
	}
	pattern := `\bdevinette \d+ ` + strings.Repeat("é", maxPattern-len(`\bdevinette \d+ `))
	for _, s := range []ext.Watch{w(strings.Repeat("é", maxWatchID), `\bguess \d+`), w("p", pattern)} {
		if a.watch(t.Context(), cmd, s) == nil {
			t.Fatalf("refused at the limit, %d bytes: %s", len(s.ID)+len(s.Pattern), log.String())
		}
	}
	for _, s := range []ext.Watch{w(strings.Repeat("é", maxWatchID+1), `\bguess \d+`), w("q", pattern+"é")} {
		if a.watch(t.Context(), cmd, s) != nil {
			t.Fatalf("taken past the limit: %d characters of ID", utf8.RuneCountInString(s.ID))
		}
	}
}

// A chat has at most maxWatches; a claim lasts claimLife, a watch until its
// end, a tombstone tombLife.
func TestWatchLimits(t *testing.T) {
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	a, now := unitAddon(everything)
	cmd := said(inA, "alice-id", 1000, "/round")
	for i := range maxWatches {
		if a.watch(t.Context(), cmd, specAt(strconv.Itoa(i), now.Add(time.Minute))) == nil {
			t.Fatalf("watch %d refused", i)
		}
	}
	if a.watch(t.Context(), cmd, specAt("9", now.Add(time.Minute))) != nil || !strings.Contains(log.String(), "8 watches are already live in the chat") {
		t.Fatalf("a 9th: %q", log.String())
	}
	if a.watch(t.Context(), cmd, specAt("0", now.Add(time.Minute))) == nil {
		t.Fatal("one replacing another of its ID was refused")
	}
	if a.watch(t.Context(), said(inB, "alice-id", 1000, "/round"), specAt("0", now.Add(time.Minute))) == nil {
		t.Fatal("refused in another chat")
	}

	bobs := said(inA, "bob-id", 1001, "guess 1")
	if !a.claim(t.Context(), bobs).Done {
		t.Fatal("not claimed")
	}
	*now = now.Add(time.Minute)
	if !a.claim(t.Context(), said(inA, "bob-id", 1002, "guess 2")).IsZero() {
		t.Fatal("claimed after the watch ended")
	}
	if !a.claim(t.Context(), edit(bobs, 1003, "guess 3")).Done {
		t.Fatal("an edit not claimed after the watch ended")
	}
	*now = now.Add(claimLife)
	if !a.claim(t.Context(), edit(bobs, 1004, "guess 4")).IsZero() {
		t.Fatal("an edit claimed after its claim ended")
	}
	if s := a.state(); len(s.Watches) != 0 || len(s.Claims) != 0 || len(s.Leases) != 0 {
		t.Fatalf("kept %+v", s)
	}

	a.unwatch(a.chatID(inA), "late")
	*now = now.Add(tombLife + time.Second)
	if a.watch(t.Context(), cmd, specAt("late", now.Add(time.Minute))) == nil {
		t.Fatal("a tombstone outlived tombLife")
	}
}

// An original is taken whenever the bot gets it, even by a clock behind the
// command's; an edit only of an original from the command on.
func TestWatchClock(t *testing.T) {
	a, now := unitAddon(everything)
	a.watch(t.Context(), said(inA, "alice-id", 1000, "/round"), specAt("r", now.Add(time.Minute)))
	if !a.claim(t.Context(), said(inA, "bob-id", 900, "guess 1")).Done {
		t.Fatal("an original by a slow clock not taken")
	}
	if !a.claim(t.Context(), edit(said(inA, "bob-id", 999, "hello"), 1100, "guess 2")).IsZero() {
		t.Fatal("an older message's edit taken")
	}
}

// fakeConn is a server for the watch worker: it records the texts it is
// sent, or fails as down while down is set.
type fakeConn struct {
	mu    sync.Mutex
	down  bool
	texts []string
	fails int
}

func (c *fakeConn) call(_ context.Context, _ string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down {
		c.fails++
		return nil, errNotRunning
	}
	c.texts = append(c.texts, params.(map[string]any)["arguments"].(map[string]any)["text"].(string))
	return json.RawMessage(`{"content":[]}`), nil
}

func (c *fakeConn) notify(context.Context, string, any) error { return nil }

func (c *fakeConn) state() ([]string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.texts), c.fails
}

// A chat past its rate doesn't hold up another's matches; a match the
// server was down for is called again once it has started.
func TestWatchWorker(t *testing.T) {
	defer func(r rateConfig) { watchRate = r }(watchRate)
	watchRate = rateConfig{PerMinute: 1, Burst: 1}
	a, now := unitAddon(everything)
	c := &fakeConn{}
	a.conn = c
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.work(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	for _, chat := range []feature.Chat{inA, inB, inDM} {
		a.watch(t.Context(), said(chat, "alice-id", 1000, "/round"), specAt("r", now.Add(time.Minute)))
	}
	a.claim(t.Context(), said(inA, "bob-id", 1001, "guess 1"))
	a.claim(t.Context(), said(inA, "bob-id", 1002, "guess 2")) // due in a minute
	a.claim(t.Context(), said(inB, "bob-id", 1003, "guess 3"))
	eventually(t, "the calls", func() bool { texts, _ := c.state(); return len(texts) == 2 })
	if texts, _ := c.state(); !slices.Equal(texts, []string{"guess 1", "guess 3"}) {
		t.Fatalf("called with %q", texts)
	}

	c.mu.Lock()
	c.down = true
	c.mu.Unlock()
	a.claim(t.Context(), said(inDM, "bob-id", 1004, "guess 4"))
	eventually(t, "the failed call", func() bool { _, fails := c.state(); return fails == 1 })
	c.mu.Lock()
	c.down = false
	c.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	if texts, _ := c.state(); len(texts) != 2 {
		t.Fatalf("called again before the server started: %q", texts)
	}
	a.up <- struct{}{}
	eventually(t, "the call again", func() bool { texts, _ := c.state(); return len(texts) == 3 })
	if texts, _ := c.state(); texts[2] != "guess 4" {
		t.Fatalf("called with %q", texts)
	}
}

// A match never waits for the watch worker: past maxMatches waiting, it is
// dropped with a warning, though still taken.
func TestWatchQueueFull(t *testing.T) {
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	a, now := unitAddon(everything)
	a.watch(t.Context(), said(inA, "alice-id", 1000, "/round"), specAt("r", now.Add(time.Minute)))
	ctx := logx.With(t.Context(), logx.For("telegram")) // as the core's: the line names the network
	for i := range maxMatches + 1 {
		if !a.claim(ctx, said(inA, "bob-id", int64(1001+i), "guess 1")).Done {
			t.Fatal("not claimed")
		}
	}
	if strings.Count(log.String(), "<4>Telegram: addon game: watch queue full, a matched message dropped\n") != 1 {
		t.Fatalf("log %q", log.String())
	}
	if s := a.state(); len(s.Claims) != maxMatches+1 {
		t.Fatalf("%d claims", len(s.Claims))
	}
}

// Past the watch rate, a call waits its turn rather than being dropped.
func TestWatchRate(t *testing.T) {
	defer func(r rateConfig) { watchRate = r }(watchRate)
	watchRate = rateConfig{PerMinute: 600, Burst: 1} // one each 100ms
	h, _ := startGame(t, gameConfig(""), t.TempDir())
	ctx := context.Background()
	round(t, h, inA, 1000, spec("r1", time.Hour, ""))
	start := time.Now()
	for i := range 4 {
		h.Message(ctx, said(inA, "bob-id", int64(1001+i), "guess "+strconv.Itoa(i)+" nopin"))
	}
	eventually(t, "every guess", func() bool { return len(guesses(t)) == 4 })
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("4 calls in %s", d)
	}
}

func TestLimiter(t *testing.T) {
	l := newLimiter(rateConfig{PerMinute: 60, Burst: 2})
	now := time.Unix(0, 0)
	if !l.allow("a", now) || !l.allow("a", now) || l.allow("a", now) || !l.allow("b", now) {
		t.Fatal("burst")
	}
	if !l.allow("a", now.Add(time.Second)) || l.allow("a", now.Add(time.Second)) {
		t.Fatal("refill")
	}
	if w := l.take("c", now); w != 0 {
		t.Fatalf("waits %s", w)
	}
	l.take("c", now)
	if w := l.take("c", now); w != time.Second {
		t.Fatalf("waits %s", w)
	}
}

// Catch-alls and patterns for ordinary chat are refused; a game's are not.
func TestOrdinary(t *testing.T) {
	for _, p := range []string{`.*`, `.`, `^`, `x*`, `(?i)lol`, `\d`, `\w+`, `(?i)the`, `https?://`, `\?$`, `[a-z]{3}`} {
		if !ordinary(regexp.MustCompile(p)) {
			t.Errorf("%s passed", p)
		}
	}
	geo := `(?i)(?:\bmaps\.google\.[a-z.]+/|\bgoogle\.[a-z.]+/maps|\bmaps\.apple\.com\b|\bgeo:[+-]?\d|\bopenstreetmap\.org/|(?:^|[^\w.])-?\d{1,3}\.\d+°?\s*,\s*-?\d{1,3}\.\d+)`
	for _, p := range []string{geo, `\bguess \d+`, `^/vote [a-d]$`} {
		if ordinary(regexp.MustCompile(p)) {
			t.Errorf("%s refused", p)
		}
	}
	if n := len(chatter); n < 200 {
		t.Errorf("%d lines of chatter", n)
	}
}

func TestNotFound(t *testing.T) {
	for code, want := range map[int]bool{-32002: true, -32602: true, -32601: false} {
		if got := errNotFound(fmt.Errorf("x: %w", &rpcError{Code: code})); got != want {
			t.Errorf("%d: %v", code, got)
		}
	}
	if errNotFound(context.DeadlineExceeded) {
		t.Error("a timeout")
	}
}

// A later picture the addon posts while a guarded watch lives gets the
// guard too; a post in another chat, or after the watch, doesn't.
func TestGuardPosted(t *testing.T) {
	a, now := unitAddon(everything)
	s := specAt("g", now.Add(time.Minute))
	s.Guard = "No hints"
	w := a.watch(t.Context(), said(inA, "alice-id", 1000, "/round"), s)
	if w == nil {
		t.Fatal("watch refused")
	}
	a.guardPosted(inA, []int64{777})
	a.guardPosted(inB, []int64{888})
	*now = now.Add(2 * time.Minute)
	a.guardPosted(inA, []int64{999})
	if !slices.Equal(w.Pictures, []int64{777}) {
		t.Errorf("pictures %v", w.Pictures)
	}
}

// A post's audio clip reaches the chat as its own message, never merged;
// one that isn't an MP3 or Ogg clip of at most 2 MB is dropped.
func TestOutboxAudio(t *testing.T) {
	cfg := everything
	cfg.Rate = rateConfig{6000, 1000}
	a, _ := unitAddon(cfg)
	h := featuretest.New()
	a.host = h
	a.lease(inA)
	id := a.chatID(inA)
	clip := base64.StdEncoding.EncodeToString([]byte("ID3 clip"))
	ogg := base64.StdEncoding.EncodeToString([]byte("OggS\x00 an invented clip, its header cut"))
	for _, o := range []ext.Op{
		{ID: "1", Op: "post", Chat: id, Text: "first"},
		{ID: "2", Op: "post", Chat: id, Text: "🎵 Song 1", Audio: &ext.Audio{Data: clip, MimeType: "audio/mpeg"}},
		{ID: "3", Op: "post", Chat: id, Text: "after"},
	} {
		if why := a.apply(o); why != "" {
			t.Fatalf("%s: %s", o.ID, why)
		}
	}
	for i := 0; i < len(h.Posts()); i++ {
		h.Posts()[i].OnSent([]int64{int64(i + 1)}, false)
	}
	posts := h.Posts()
	if why := a.apply(ext.Op{ID: "4", Op: "post", Chat: id, Audio: &ext.Audio{Data: ogg, MimeType: "audio/ogg"}}); why != "" {
		t.Errorf("an Ogg clip: %s", why)
	}
	if len(posts) != 3 || string(posts[1].Audio) != "ID3 clip" || posts[1].Text != "🎵 Song 1" || len(posts[2].Audio) != 0 {
		t.Fatalf("posts %+v", posts)
	}
	for _, bad := range []*ext.Audio{{Data: clip, MimeType: "audio/ogg"}, {Data: ogg, MimeType: "audio/mpeg"}, {Data: clip, MimeType: "audio/wav"}, {Data: "!!", MimeType: "audio/mpeg"},
		{Data: base64.StdEncoding.EncodeToString(make([]byte, maxPictureBytes+1)), MimeType: "audio/mpeg"}} {
		if why := a.apply(ext.Op{ID: "x" + bad.MimeType + bad.Data[:2], Op: "post", Chat: id, Audio: bad}); why == "" {
			t.Errorf("audio %s taken", bad.MimeType)
		}
	}
}

// A reaction to one of the addon's own messages that a watch with
// reactions knows goes to its tool, as {"reaction", "removed"}, from the
// reactor, with their name only with names and their username only with
// handles; one to another message, or by the bot, or with no such watch,
// doesn't.
func TestWatchReactions(t *testing.T) {
	a, now := unitAddon(everything)
	a.cfg.Names = true
	s := specAt("lobby", now.Add(time.Minute))
	s.Reactions = true
	if a.watch(t.Context(), said(inA, "alice-id", 1000, "/round"), s) == nil {
		t.Fatal("watch refused")
	}
	a.replied(inA, []int64{555})
	ev := func(sent int64, bot bool, removed bool) feature.Event {
		return feature.Event{Chat: inA, By: feature.Person{ID: "bob-id", Name: "Bob", Handle: "bob_b"}, Reaction: &feature.Reaction{Emoji: "👍", Bot: bot, Sent: sent, Removed: removed}}
	}
	if !a.reacted(t.Context(), ev(555, true, false)) {
		t.Fatal("a reaction to the addon's message wasn't taken")
	}
	m := <-a.matches
	if m.tool != "guess" || m.msg.Sender != "bob-id" || m.msg.Timestamp != 555 {
		t.Errorf("match %+v", m)
	}
	if c := a.context(m.msg, m.at); c.Name != "Bob" || c.Handle != "" {
		t.Errorf("names without handles: %+v", c)
	}
	a.cfg.Handles = true
	if c := a.context(m.msg, m.at); c.Name != "Bob" || c.Handle != "bob_b" {
		t.Errorf("with handles: %+v", c)
	}
	if got := args(m).(map[string]any); got["reaction"] != "👍" || got["removed"] != false {
		t.Errorf("args %v", got)
	}
	if !a.reacted(t.Context(), ev(555, true, true)) || args(<-a.matches).(map[string]any)["removed"] != true {
		t.Error("a reaction taken back")
	}
	for _, e := range []feature.Event{ev(556, true, false), ev(555, false, false), {Chat: inB, By: feature.Person{ID: "bob-id"}, Reaction: &feature.Reaction{Emoji: "👍", Bot: true, Sent: 555}}} {
		if a.reacted(t.Context(), e) {
			t.Errorf("taken: %+v", e.Reaction)
		}
	}
	*now = now.Add(2 * time.Minute)
	if a.reacted(t.Context(), ev(555, true, false)) {
		t.Error("taken after the watch ended")
	}
	if got := args(match{msg: feature.Message{Text: "hi"}}).(map[string]any); got["text"] != "hi" {
		t.Errorf("a message's args %v", got)
	}
}

// A reaction doesn't tell the chat's disappearing-messages timer, so its
// call's context says none, rather than off.
func TestReactionContextTimer(t *testing.T) {
	c := &pressConn{result: `{"content":[]}`}
	a, h := buttonAddon(c, false)
	h.Bot.Caps = feature.Caps{SetTimer: true}
	msg := said(inA, "alice-id", 1, "hi")
	for _, m := range []match{{msg: msg}, {msg: msg, reaction: &feature.Reaction{Emoji: "👍"}}} {
		a.forward(t.Context(), m)
		cc := c.last()["_meta"].(map[string]any)[ext.KeyContext].(map[string]any)
		if _, told := cc["timer"]; told != (m.reaction == nil) || cc["setTimer"] != true {
			t.Errorf("reaction %v: context %v", m.reaction, cc)
		}
	}
}

// In a DM a reply watch takes every message, not only replies; in a group,
// only replies to the addon's messages.
func TestReplyWatchInDM(t *testing.T) {
	a, now := unitAddon(everything)
	s := ext.Watch{ID: "q", Until: now.Add(time.Minute).Format(time.RFC3339), Tool: "guess", Replies: true}
	dm := feature.Chat{User: "alice-id"}
	w := a.watch(t.Context(), said(dm, "alice-id", 1000, "/quiz"), s)
	if w == nil {
		t.Fatal("watch refused")
	}
	if !a.takes(w, said(dm, "alice-id", 1001, "Brown eyes")) {
		t.Error("a plain message in a DM wasn't taken")
	}
	g := a.watch(t.Context(), said(inA, "alice-id", 1000, "/quiz"), s)
	if g == nil || a.takes(g, to(said(inA, "bob-id", 1001, "Brown eyes"))) {
		t.Error("a message that isn't a reply was taken in a group")
	}
}

// A finished watch with Over answers replies to the addon's messages it
// knew with Over, for an hour, whether it ended by an unwatch or by its
// time; other messages pass to the model as before.
func TestWatchOver(t *testing.T) {
	a, now := unitAddon(everything)
	reply := func(sent int64) feature.Message {
		m := to(said(inA, "bob-id", 2000, "losing my religion"))
		m.Quote = &feature.Quote{Bot: true, Sent: sent}
		return m
	}
	s := ext.Watch{ID: "g1", Until: now.Add(time.Minute).Format(time.RFC3339), Tool: "guess", Replies: true, Over: "That game is over."}
	if a.watch(t.Context(), said(inA, "alice-id", 1000, "/song"), s) == nil {
		t.Fatal("watch refused")
	}
	a.replied(inA, []int64{555})
	a.unwatch(a.chatID(inA), "g1")
	if got := a.claim(t.Context(), reply(555)); got.Answer != "That game is over." {
		t.Errorf("a reply after the unwatch: %+v", got)
	}
	if got := a.claim(t.Context(), reply(556)); !got.IsZero() {
		t.Errorf("a reply to another message: %+v", got)
	}
	if got := a.claim(t.Context(), to(said(inA, "bob-id", 2001, "hello"))); !got.IsZero() {
		t.Errorf("a message that isn't a reply: %+v", got)
	}
	*now = now.Add(overLife + time.Second)
	if got := a.claim(t.Context(), reply(555)); !got.IsZero() {
		t.Errorf("a reply after the hour: %+v", got)
	}

	// Ended by its time, not yet let go of.
	s.ID, s.Until = "g2", now.Add(time.Minute).Format(time.RFC3339)
	if a.watch(t.Context(), said(inA, "alice-id", 3000, "/song"), s) == nil {
		t.Fatal("watch refused")
	}
	a.replied(inA, []int64{777})
	*now = now.Add(2 * time.Minute)
	if got := a.claim(t.Context(), reply(777)); got.Answer != "That game is over." {
		t.Errorf("a reply after the watch's time: %+v", got)
	}
}

// A live watch renewed by its ID goes on: it isn't over, so a reply to
// the addon's messages it knew never gets its Over text.
func TestWatchRenewedNotOver(t *testing.T) {
	a, now := unitAddon(everything)
	s := ext.Watch{ID: "g1", Until: now.Add(time.Minute).Format(time.RFC3339), Tool: "guess", Replies: true, Over: "That game is over."}
	if a.watch(t.Context(), said(inA, "alice-id", 1000, "/play"), s) == nil {
		t.Fatal("watch refused")
	}
	a.replied(inA, []int64{555})
	s.Until = now.Add(time.Hour).Format(time.RFC3339)
	if a.watch(t.Context(), said(inA, "bob-id", 1001, "/play"), s) == nil {
		t.Fatal("renewal refused")
	}
	reply := to(said(inA, "bob-id", 2000, "go left"))
	reply.Quote = &feature.Quote{Bot: true, Sent: 555}
	if got := a.guard(reply, nil, *now); !got.IsZero() {
		t.Errorf("a reply while the renewed watch lives: %+v", got)
	}
	a.mu.Lock()
	over := len(a.over[inA.Key()])
	a.mu.Unlock()
	if over != 0 {
		t.Errorf("%d over entries for a renewed watch", over)
	}
	// Ended, it is over.
	a.unwatch(a.chatID(inA), "g1")
	if got := a.guard(reply, nil, *now); got.Answer != "That game is over." {
		t.Errorf("a reply after the unwatch: %+v", got)
	}
}

// A watch still live past its chat's lease (watch_max is up to 48h, a
// lease 24h) is saved and restored with that lease naming its chat, which
// lets no post through.
func TestWatchRestoredPastLease(t *testing.T) {
	a, now := unitAddon(everything)
	id := a.chatID(inA)
	st := addonState{
		Leases:  map[string]lease{id: {Chat: inA, Expires: now.Add(-time.Hour)}},
		Watches: []watch{{ID: "w", Chat: id, Pattern: `\bguess \d+`, Tool: "guess", Until: now.Add(10 * time.Hour)}},
	}
	a.restore(st)
	if len(a.watches[inA.Key()]) != 1 {
		t.Fatalf("watches %+v", a.watches)
	}
	if why := a.apply(ext.Op{ID: "p", Op: "post", Chat: id, Text: "Hello, Bob."}); why == "" {
		t.Fatal("posted without a lease")
	}
	if s := a.state(); len(s.Watches) != 1 || s.Leases[id].Chat != inA {
		t.Fatalf("saved %+v", s)
	}
	*now = now.Add(11 * time.Hour)
	if s := a.state(); len(s.Watches) != 0 || len(s.Leases) != 0 {
		t.Fatalf("kept after the watch: %+v", s)
	}
	b, then := unitAddon(everything)
	st.Watches[0].Until = then.Add(-time.Hour)
	b.restore(st)
	if len(b.leases) != 0 || len(b.watches) != 0 {
		t.Fatalf("restored %+v %+v", b.leases, b.watches)
	}
}

func TestRepeatExemptionRequiresMatchingLiveWatch(t *testing.T) {
	a, now := unitAddon(everything)
	h := &featuretest.Host{}
	h.OnRepeat(a.watchesReply)
	a.watch(t.Context(), said(inA, "alice-id", 1000, "/round"), specAt("r", now.Add(time.Minute)))
	if !h.AcceptsRepeat(said(inA, "bob-id", 1001, "guess 1")) {
		t.Fatal("matching reply should bypass text deduplication")
	}
	if h.AcceptsRepeat(said(inA, "bob-id", 1002, "hello")) || h.AcceptsRepeat(said(inB, "bob-id", 1003, "guess 1")) {
		t.Fatal("a nonmatching message received the exemption")
	}
	if len(a.matches) != 0 {
		t.Fatal("checking the exemption enqueued a reply")
	}
	*now = now.Add(time.Minute)
	if h.AcceptsRepeat(said(inA, "bob-id", 1004, "guess 1")) {
		t.Fatal("expired watch still exempted a message")
	}
}

// A post's video reaches the chat with its text, in a message never merged
// with another nor edited; one that isn't an MP4 in base64, or is larger
// than the chat's network takes, is left off with a warning, and the text
// goes.
func TestOutboxVideo(t *testing.T) {
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	cfg := everything
	cfg.Rate = rateConfig{6000, 1000}
	a, _ := unitAddon(cfg)
	h := featuretest.New()
	h.Bot.Caps.Video = 16
	a.host = h
	a.lease(inA)
	id := a.chatID(inA)
	video := func(n int) *ext.Video {
		return &ext.Video{Data: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("v"), n)), MimeType: "video/mp4", Name: "garden"}
	}
	for _, o := range []ext.Op{
		{ID: "1", Op: "post", Chat: id, Text: "first"},
		{ID: "2", Op: "post", Chat: id, Text: "Look", Video: video(16)},
		{ID: "3", Op: "post", Chat: id, Text: "too large", Video: video(17)},
		{ID: "4", Op: "post", Chat: id, Text: "far too large", Video: video(100), Silent: true},
		{ID: "5", Op: "post", Chat: id, Text: "malformed", Video: &ext.Video{Data: "!!", MimeType: "video/mp4"}},
		{ID: "6", Op: "post", Chat: id, Text: "another kind", Video: &ext.Video{Data: "dg==", MimeType: "video/webm"}, Silent: true},
		{ID: "7", Op: "post", Chat: id, Video: video(3)},
	} {
		if why := a.apply(o); why != "" {
			t.Fatalf("%s: %s", o.ID, why)
		}
	}
	if why := a.apply(ext.Op{ID: "8", Op: "post", Chat: id, Video: video(17)}); why != "empty posts" {
		t.Fatalf("a video too large alone: %q", why)
	}
	for i := 0; i < len(h.Posts()); i++ {
		h.Posts()[i].OnSent([]int64{int64(i + 1)}, false)
	}
	var got []string
	for _, p := range h.Posts() {
		s := p.Text
		if p.Video != nil {
			s += fmt.Sprintf(" +%s:%d", p.Video.Name, len(p.Video.Data))
		}
		got = append(got, s)
	}
	if want := []string{"first", "Look +garden:16", "too large", "far too large", "malformed", "another kind", " +garden:3"}; !slices.Equal(got, want) {
		t.Fatalf("posts %q", got)
	}
	if n := strings.Count(log.String(), "a post goes without its video: "); n != 5 || !strings.Contains(log.String(), "it is 17 bytes, and the chat's network takes 16") {
		t.Fatalf("log %s", &log)
	}
	if _, ok := a.editables["2"]; ok {
		t.Error("a video's post can be edited as text")
	}
}
