package addon

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// client plays the bot: it writes requests to a Server's stdin and reads
// what the Server writes to stdout, which must be JSON-RPC lines alone.
type client struct {
	t      *testing.T
	in     *io.PipeWriter
	lines  chan json.RawMessage // every line the server wrote
	nextID int
	done   chan error // Run's result
}

func start(t *testing.T, s *Server) *client {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &client{t: t, in: inW, lines: make(chan json.RawMessage, 64), done: make(chan error, 1)}
	go func() { c.done <- s.Run(context.Background(), inR, outW); outW.Close() }()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(nil, 16<<20)
		for sc.Scan() {
			line := json.RawMessage(append([]byte(nil), sc.Bytes()...))
			if !json.Valid(line) {
				t.Errorf("stdout carried something not JSON: %q", line)
			}
			c.lines <- line
		}
		close(c.lines)
	}()
	t.Cleanup(func() {
		inW.Close()
		select {
		case err := <-c.done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Run didn't return when stdin closed")
		}
	})
	return c
}

func (c *client) send(v any) {
	c.t.Helper()
	data, _ := json.Marshal(v)
	if _, err := c.in.Write(append(data, '\n')); err != nil {
		c.t.Fatal(err)
	}
}

// request sends a request and returns its ID.
func (c *client) request(method string, params any) int {
	c.nextID++
	c.send(map[string]any{"jsonrpc": "2.0", "id": c.nextID, "method": method, "params": params})
	return c.nextID
}

// reply is the next message for id, skipping notifications, which it
// returns too.
func (c *client) reply(id int) (resp struct {
	Result json.RawMessage
	Error  *rpcError
}, notes []string) {
	c.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case line, ok := <-c.lines:
			if !ok {
				c.t.Fatal("stdout closed")
			}
			var m struct {
				ID     *int
				Method string
				Result json.RawMessage
				Error  *rpcError
			}
			json.Unmarshal(line, &m)
			if m.ID == nil {
				notes = append(notes, m.Method)
				continue
			}
			if *m.ID != id {
				c.t.Fatalf("reply to %d while waiting for %d", *m.ID, id)
			}
			resp.Result, resp.Error = m.Result, m.Error
			return resp, notes
		case <-timeout:
			c.t.Fatalf("no reply to %d", id)
		}
	}
}

// result asks and decodes the result into v.
func (c *client) result(method string, params, v any) {
	c.t.Helper()
	resp, _ := c.reply(c.request(method, params))
	if resp.Error != nil {
		c.t.Fatalf("%s: %v", method, resp.Error.Message)
	}
	if v != nil {
		if err := json.Unmarshal(resp.Result, v); err != nil {
			c.t.Fatalf("%s: %v", method, err)
		}
	}
}

// note waits for a notification.
func (c *client) note(method string) {
	c.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case line := <-c.lines:
			var m struct{ Method string }
			json.Unmarshal(line, &m)
			if m.Method == method {
				return
			}
		case <-timeout:
			c.t.Fatalf("no %s", method)
		}
	}
}

func initialize(c *client, network string) map[string]any {
	var r map[string]any
	c.result("initialize", map[string]any{
		"protocolVersion": Protocol,
		"capabilities":    map[string]any{"experimental": map[string]any{KeyAddon: Capability{Version: Version, Network: network}}},
	}, &r)
	return r
}

func echoTool() Tool {
	return Tool{
		Name: "echo", Description: "says it back", Visibility: []string{"bot"},
		Schema: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}}}`),
		Call: func(_ context.Context, c *Context, raw json.RawMessage) (Result, error) {
			var a struct{ Text string }
			if err := DecodeArgs(raw, &a); err != nil {
				return Result{}, err
			}
			who := "the model"
			if c != nil {
				who = c.Sender + " in " + c.Chat
			}
			return Result{Content: []Content{{Type: "text", Text: a.Text + " from " + who}}, Meta: &ResultMeta{React: "👍"}}, nil
		},
	}
}

func TestInitializeAndTools(t *testing.T) {
	s := New(Config{Name: "game", Title: "Game", Version: "1", Tools: []Tool{echoTool(), {Name: "both", Visibility: []string{"model", "bot"}}, {Name: "plain"}}})
	c := start(t, s)
	r := initialize(c, "signal")
	caps, _ := json.Marshal(r["capabilities"])
	if r["protocolVersion"] != Protocol || !strings.Contains(string(caps), `"`+KeyAddon+`":{"readAhead":true,"version":1}`) || !strings.Contains(string(caps), `"subscribe":true`) {
		t.Fatalf("initialize %v", r)
	}
	if info, _ := json.Marshal(r["serverInfo"]); string(info) != `{"name":"game","title":"Game","version":"1"}` {
		t.Errorf("serverInfo %s", info)
	}
	if s.Network() != "signal" {
		t.Errorf("network %q", s.Network())
	}
	var list struct {
		Tools []struct {
			Name        string
			InputSchema json.RawMessage
			Meta        map[string][]string `json:"_meta"`
		}
	}
	c.result("tools/list", struct{}{}, &list)
	if len(list.Tools) != 3 {
		t.Fatalf("tools %+v", list.Tools)
	}
	if got := list.Tools[0].Meta[KeyVisibility]; len(got) != 1 || got[0] != "bot" || !strings.Contains(string(list.Tools[0].InputSchema), `"text"`) {
		t.Errorf("echo %+v", list.Tools[0])
	}
	if list.Tools[2].Meta != nil || string(list.Tools[2].InputSchema) != `{"type":"object"}` {
		t.Errorf("plain %+v", list.Tools[2])
	}
	c.result("ping", struct{}{}, nil)
	resp, _ := c.reply(c.request("nope", struct{}{}))
	if resp.Error == nil || resp.Error.Code != codeNoMethod {
		t.Errorf("unknown method %+v", resp)
	}
}

// An addon with Reload offers it, runs it when the bot asks, and answers
// once it is done; one without neither offers nor takes it.
func TestReload(t *testing.T) {
	var fail error
	ran := 0
	c := start(t, New(Config{Name: "game", Version: "1", Reload: func(context.Context) error { ran++; return fail }}))
	r := initialize(c, "signal")
	if caps, _ := json.Marshal(r["capabilities"]); !strings.Contains(string(caps), `"`+KeyAddon+`":{"readAhead":true,"reload":true,"version":1}`) {
		t.Fatalf("capabilities %s", caps)
	}
	c.result(MethodReload, nil, nil)
	if ran != 1 {
		t.Fatalf("ran %d times", ran)
	}
	fail = errors.New("Alice's file broke")
	if resp, _ := c.reply(c.request(MethodReload, nil)); resp.Error == nil || resp.Error.Code != codeInternal || strings.Contains(resp.Error.Message, "Alice") {
		t.Errorf("failed reload %+v", resp)
	}
	none := start(t, New(Config{Name: "game", Version: "1"}))
	initialize(none, "signal")
	if resp, _ := none.reply(none.request(MethodReload, nil)); resp.Error == nil || resp.Error.Code != codeNoMethod {
		t.Errorf("reload not offered %+v", resp)
	}
}

// With no Version, an addon says the one go build stamped, never nothing.
func TestBuildVersion(t *testing.T) {
	if v := New(Config{Name: "game"}).cfg.Version; v == "" || v != buildVersion() {
		t.Errorf("version %q", v)
	}
	if v := New(Config{Name: "game", Version: "2"}).cfg.Version; v != "2" {
		t.Errorf("set version %q", v)
	}
}

func TestCall(t *testing.T) {
	c := start(t, New(Config{Name: "game", Tools: []Tool{echoTool()}}))
	initialize(c, "")
	var r Result
	c.result("tools/call", map[string]any{"name": "echo", "arguments": map[string]string{"text": "hi"},
		"_meta": map[string]any{KeyContext: Context{Chat: "c_one", Sender: "u_alice", Addressed: true, Group: true, Sent: 100}}}, &r)
	if len(r.Content) != 1 || r.Content[0].Text != "hi from u_alice in c_one" || r.Meta == nil || r.Meta.React != "👍" {
		t.Errorf("with context %+v", r)
	}
	c.result("tools/call", map[string]any{"name": "echo", "arguments": map[string]string{"text": "hi"}}, &r)
	if r.Content[0].Text != "hi from the model" {
		t.Errorf("without context %+v", r)
	}
	for name, params := range map[string]any{
		"unknown tool": map[string]any{"name": "nope"},
		"bad args":     map[string]any{"name": "echo", "arguments": "not an object"},
	} {
		resp, _ := c.reply(c.request("tools/call", params))
		if resp.Error == nil || resp.Error.Code != codeInvalidParams {
			t.Errorf("%s: %+v", name, resp)
		}
	}
}

// A call the bot gives up on is cancelled: its context ends.
func TestCancel(t *testing.T) {
	ended := make(chan error, 1)
	slow := Tool{Name: "slow", Call: func(ctx context.Context, _ *Context, _ json.RawMessage) (Result, error) {
		<-ctx.Done()
		ended <- ctx.Err()
		return Text("too late"), nil
	}}
	c := start(t, New(Config{Name: "game", Tools: []Tool{slow}}))
	id := c.request("tools/call", map[string]any{"name": "slow"})
	c.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": id}})
	select {
	case err := <-ended:
		if err != context.Canceled {
			t.Errorf("ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call wasn't cancelled")
	}
	c.reply(id)
}

// The outbox: a subscribed bot hears of new ops, a read gets them with a
// cursor, a read at that cursor lets go of them, and a cursor the server
// doesn't know gets everything still held. QueueIDs gives the IDs.
func TestOutbox(t *testing.T) {
	now := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	changes := 0
	s := New(Config{Name: "game", Now: func() time.Time { return now }, Changed: func() { mu.Lock(); changes++; mu.Unlock() }})
	c := start(t, s)
	initialize(c, "")
	c.result("resources/subscribe", uriParams{OutboxURI}, nil)
	s.Queue(Op{Op: "post", Chat: "c_one", Text: "{u_alice} wins"}, Op{Op: "unwatch", Chat: "c_one", Watch: "r1"})
	c.note("notifications/resources/updated")

	read := func(cursor string) Page {
		var r struct {
			Contents []resourceContent
		}
		c.result("resources/read", uriParams{OutboxURI + "/" + cursor}, &r)
		var p Page
		if len(r.Contents) != 1 || json.Unmarshal([]byte(r.Contents[0].Text), &p) != nil {
			t.Fatalf("read %+v", r)
		}
		return p
	}
	p := read("0")
	if len(p.Ops) != 2 || p.Ops[0].Text != "{u_alice} wins" || p.Ops[1].Watch != "r1" || p.More || !strings.HasSuffix(p.Ops[1].ID, ".2") {
		t.Fatalf("first page %+v", p)
	}
	if len(s.Outbox()) != 2 {
		t.Fatal("ops let go of before the bot read past them")
	}
	if p2 := read(p.Cursor); len(p2.Ops) != 0 || p2.Cursor != p.Cursor || len(s.Outbox()) != 0 {
		t.Fatalf("after the cursor %+v, outbox %v", p2, s.Outbox())
	}
	mu.Lock()
	if changes != 1 {
		t.Errorf("Changed called %d times", changes)
	}
	mu.Unlock()

	ids, err := s.QueueIDs(Op{Op: "post", Chat: "c_one", Text: "again"})
	if p := read("other.5"); err != nil || len(p.Ops) != 1 || p.Ops[0].Text != "again" || len(ids) != 1 || p.Ops[0].ID != ids[0] {
		t.Errorf("an unknown cursor %+v, IDs %v", p, ids)
	}
	resp, _ := c.reply(c.request("resources/read", uriParams{"signalbot://elsewhere"}))
	if resp.Error == nil || resp.Error.Code != codeNotFound {
		t.Errorf("another resource %+v", resp)
	}
}

// A bot that reads ahead gets the page after the second cursor, and only the
// ops up to the first are let go of. Each cursor counts only if it is this
// run's: after a restart all still held come back. One op expiring moves
// no other.
func TestReadAhead(t *testing.T) {
	now := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	s := New(Config{Name: "game", Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }})
	c := start(t, s)
	r := initialize(c, "")
	if caps, _ := json.Marshal(r["capabilities"]); !strings.Contains(string(caps), `"readAhead":true`) {
		t.Errorf("capabilities %s", caps)
	}
	read := func(c *client, uri, want string) string {
		t.Helper()
		var r struct{ Contents []resourceContent }
		c.result("resources/read", uriParams{OutboxURI + "/" + uri}, &r)
		var p Page
		json.Unmarshal([]byte(r.Contents[0].Text), &p)
		got := ""
		for _, o := range p.Ops {
			got += strings.TrimSpace(o.Text)
		}
		if got != want {
			t.Errorf("%s: %q, want %q", uri, got, want)
		}
		return p.Cursor
	}
	held := func(s *Server, want int) {
		t.Helper()
		if n := len(s.Outbox()); n != want {
			t.Errorf("%d ops held, want %d", n, want)
		}
	}
	post := func(text string) {
		s.Queue(Op{Op: "post", Chat: "c_one", Text: text + strings.Repeat(" ", pageSize*2/3)})
	}
	post("a")
	mu.Lock()
	now = now.Add(time.Minute)
	mu.Unlock()
	post("b")
	post("c")
	one := read(c, "0", "a")
	two := read(c, "0"+OutboxFrom+one, "b")
	three := read(c, "0"+OutboxFrom+two, "c")
	held(s, 3)
	if again := read(c, "0"+OutboxFrom+three, ""); again != three {
		t.Errorf("the end moved from %q to %q", three, again)
	}
	mu.Lock()
	now = now.Add(time.Hour - time.Second) // a is held too long
	mu.Unlock()
	post("d")
	four := read(c, "0"+OutboxFrom+three, "d")
	held(s, 3)
	read(c, two+OutboxFrom+four, "")
	held(s, 2)

	s2 := New(Config{Name: "game", Now: s.cfg.Now})
	s2.Restore(s.Outbox())
	c = start(t, s2)
	initialize(c, "")
	one = read(c, two+OutboxFrom+four, "c")
	read(c, two+OutboxFrom+one, "d")
	held(s2, 2)
	read(c, one, "d") // a bot that doesn't read ahead
	held(s2, 1)
}

// A held op's video can go once the bot has read on past it, not before, as
// its page may not have arrived, and afresh once the bot starts again.
func TestDropVideo(t *testing.T) {
	s := New(Config{Name: "game"})
	c := start(t, s)
	c.result("initialize", map[string]any{"protocolVersion": Protocol, "capabilities": map[string]any{
		"experimental": map[string]Capability{KeyAddon: {Version: Version, Video: 1 << 20}}}}, nil)
	read := func(uri string) Page {
		t.Helper()
		var r struct{ Contents []resourceContent }
		c.result("resources/read", uriParams{OutboxURI + "/" + uri}, &r)
		var p Page
		json.Unmarshal([]byte(r.Contents[0].Text), &p)
		return p
	}
	state := func(want string) {
		t.Helper()
		var got []string
		for _, h := range s.Outbox() {
			o := h.Op.Text
			if h.Op.Video != nil {
				o += "+video"
			}
			got = append(got, o)
		}
		if g := strings.Join(got, ", "); g != want {
			t.Errorf("held %q, want %q", g, want)
		}
	}
	drop := func(id string, want bool) {
		t.Helper()
		if got := s.DropVideo(id, "still", []Image{{Data: "BBBB", MimeType: "image/png"}}); got != want {
			t.Errorf("DropVideo(%q) = %t", id, got)
		}
	}
	ids, err := s.QueueIDs(Op{Op: "post", Chat: "c_one", Text: "a"},
		Op{Op: "post", Chat: "c_two", Text: "b", Video: &Video{Data: "AAAA", MimeType: "video/mp4"}})
	if err != nil {
		t.Fatal(err)
	}
	state("a, b+video")
	one := read("0").Cursor
	drop(ids[1], false)
	s.Queue(Op{Op: "post", Chat: "c_two", Text: "c"})
	read("0" + OutboxFrom + one)
	state("a, b+video, c")
	read("0") // the bot started again
	drop(ids[1], false)
	read("0" + OutboxFrom + one)
	drop(ids[0], false) // no video
	drop("other", false)
	drop(ids[1], true)
	drop(ids[1], false)
	state("a, still, c")
	if p := read("0"); len(p.Ops) != 3 || p.Ops[1].ID != ids[1] || p.Ops[1].Text != "still" || p.Ops[1].Video != nil || len(p.Ops[1].Images) != 1 {
		t.Errorf("read again: %+v", p.Ops)
	}
}

// Ops saved before a restart come back with their IDs, and a new run's
// first read, whatever its cursor, gets them; ones held past Keep, an hour
// unless set, go.
func TestRestore(t *testing.T) {
	for keep, want := range map[time.Duration]int{0: 1, 24 * time.Hour: 2} {
		testRestore(t, keep, want)
	}
}

func testRestore(t *testing.T, keep time.Duration, want int) {
	now := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	s := New(Config{Name: "game", Keep: keep, Now: func() time.Time { return now }})
	s.Restore([]Held{
		{Op: Op{ID: "old.7", Op: "post", Chat: "c_one", Text: "results"}, Queued: now.Add(-time.Minute)},
		{Op: Op{ID: "old.8", Op: "post", Chat: "c_one", Text: "stale"}, Queued: now.Add(-2 * time.Hour)},
	})
	c := start(t, s)
	initialize(c, "")
	var r struct{ Contents []resourceContent }
	c.result("resources/read", uriParams{OutboxURI + "/old.8"}, &r)
	var p Page
	json.Unmarshal([]byte(r.Contents[0].Text), &p)
	if len(p.Ops) != want || p.Ops[0].ID != "old.7" {
		t.Errorf("after a restart %+v", p)
	}
	if strings.HasPrefix(p.Cursor, "old.") {
		t.Errorf("cursor %q is the old run's", p.Cursor)
	}
}

// A long page is split, at least one op a page.
func TestOutboxPages(t *testing.T) {
	s := New(Config{Name: "game"})
	big := strings.Repeat("x", pageSize/2)
	for i := range 3 {
		s.Queue(Op{Op: "post", Chat: "c_one", Text: big + strconv.Itoa(i)})
	}
	c := start(t, s)
	initialize(c, "")
	var r struct{ Contents []resourceContent }
	c.result("resources/read", uriParams{OutboxURI + "/0"}, &r)
	var p Page
	json.Unmarshal([]byte(r.Contents[0].Text), &p)
	if len(p.Ops) != 1 || !p.More {
		t.Errorf("%d ops, more %v", len(p.Ops), p.More)
	}
}

// Garbage on stdin gets a parse error, and Run carries on.
func TestBadLine(t *testing.T) {
	c := start(t, New(Config{Name: "game"}))
	c.in.Write([]byte("not json\n"))
	line := <-c.lines
	if !strings.Contains(string(line), `"code":-32700`) {
		t.Errorf("got %s", line)
	}
	c.result("ping", struct{}{}, nil)
}

// Queue refuses an op that could never reach the bot, and queues none of
// the ops given with it.
func TestQueueLimits(t *testing.T) {
	s := New(Config{Name: "game"})
	img := Image{Data: "aGk=", MimeType: "image/png"}
	if err := s.Queue(Op{Op: "post", Chat: "c_one", Text: "ok"}, Op{Op: "post", Chat: "c_one", Images: []Image{img, img, img}}); err == nil {
		t.Error("3 images queued")
	}
	if err := s.Queue(Op{Op: "post", Chat: "c_one", Text: strings.Repeat(`"`, pageSize/2)}); err == nil {
		t.Error("an op too big once escaped was queued")
	}
	if n := len(s.Outbox()); n != 0 {
		t.Fatalf("%d ops queued", n)
	}
	if err := s.Queue(Op{Op: "post", Chat: "c_one", Images: []Image{img, img}}); err != nil {
		t.Errorf("2 images: %v", err)
	}
}

// A page of ops full of characters JSON escapes still fits the bot's
// 4 MiB line.
func TestPageFitsALine(t *testing.T) {
	s := New(Config{Name: "game"})
	for range 1000 {
		if err := s.Queue(Op{Op: "post", Chat: "c_one", Text: strings.Repeat(`"\`, 1500)}); err != nil {
			t.Fatal(err)
		}
	}
	c := start(t, s)
	initialize(c, "")
	id := c.request("resources/read", uriParams{OutboxURI + "/0"})
	for line := range c.lines {
		if len(line) >= 4<<20 {
			t.Fatalf("a %d-byte line", len(line))
		}
		var m struct{ ID *int }
		if json.Unmarshal(line, &m) == nil && m.ID != nil && *m.ID == id {
			return
		}
	}
	t.Fatal("no reply")
}

// Run returns when its context ends, and cancels the calls in flight; when
// stdin ends it cancels them too before it returns.
func TestRunStops(t *testing.T) {
	for _, how := range []string{"ctx", "eof"} {
		ended := make(chan struct{})
		slow := Tool{Name: "slow", Call: func(ctx context.Context, _ *Context, _ json.RawMessage) (Result, error) {
			<-ctx.Done()
			close(ended)
			return Text("stopped"), nil
		}}
		s := New(Config{Name: "game", Tools: []Tool{slow}})
		inR, inW := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx, inR, io.Discard) }()
		inW.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}` + "\n"))
		time.Sleep(50 * time.Millisecond)
		if how == "ctx" {
			cancel()
		} else {
			inW.Close()
		}
		select {
		case err := <-done:
			if how == "ctx" && err != context.Canceled || how == "eof" && err != nil {
				t.Errorf("%s: Run returned %v", how, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: Run didn't return", how)
		}
		select {
		case <-ended:
		default:
			t.Errorf("%s: the call in flight wasn't cancelled before Run returned", how)
		}
		cancel()
		inW.Close()
	}
}

// A result with no content still sends an array, as MCP requires.
func TestEmptyResult(t *testing.T) {
	empty := Tool{Name: "empty", Call: func(context.Context, *Context, json.RawMessage) (Result, error) { return Result{}, nil }}
	c := start(t, New(Config{Name: "game", Tools: []Tool{empty}}))
	resp, _ := c.reply(c.request("tools/call", map[string]any{"name": "empty"}))
	if !strings.Contains(string(resp.Result), `"content":[]`) {
		t.Errorf("result %s", resp.Result)
	}
}

// asked waits for the server's request of method, skipping other lines,
// and returns its ID and params.
func (c *client) asked(method string) (id json.RawMessage, params json.RawMessage) {
	c.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case line := <-c.lines:
			var m message
			json.Unmarshal(line, &m)
			if m.Method == method && len(m.ID) > 0 {
				return m.ID, m.Params
			}
		case <-timeout:
			c.t.Fatalf("no %s", method)
		}
	}
}

// initializeSampling initializes as a bot offering sampling and reply
// watches.
func initializeSampling(c *client) {
	c.result("initialize", map[string]any{
		"protocolVersion": Protocol,
		"capabilities": map[string]any{"sampling": map[string]any{},
			"experimental": map[string]any{KeyAddon: Capability{Version: Version, Network: "signal", WatchReplies: true, Deletes: true, NoReasoning: true, Reports: true, DMFromGroups: true, Edits: true}}},
	}, nil)
}

// sampled is Sample's outcome, run on its own goroutine.
type sampled struct {
	r   SampleResult
	err error
}

func sampleAsync(ctx context.Context, s *Server, req SampleRequest) chan sampled {
	done := make(chan sampled, 1)
	go func() {
		r, err := s.Sample(ctx, chatID, req)
		done <- sampled{r, err}
	}()
	return done
}

func waitSampled(t *testing.T, done chan sampled) sampled {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("Sample didn't return")
	}
	return sampled{}
}

var question = SampleRequest{Messages: []SampleMessage{{Role: "user", Content: Content{Type: "text", Text: "a question"}}}, SystemPrompt: "Be brief.", MaxTokens: 100}

// The bot's initialize says whether Sample and reply watches may work.
func TestCanSample(t *testing.T) {
	s := New(Config{Name: "game"})
	c := start(t, s)
	initialize(c, "signal")
	if s.CanSample() || s.WatchReplies() || s.NoReasoning() || s.Reports() || s.DMFromGroups() || s.Edits() || s.Deletes() {
		t.Errorf("without them: sample %v, replies %v, no reasoning %v, reports %v", s.CanSample(), s.WatchReplies(), s.NoReasoning(), s.Reports())
	}
	if _, err := s.Sample(context.Background(), "c_one", question); err == nil {
		t.Error("Sample worked with no sampling offered")
	}
	initializeSampling(c)
	if !s.CanSample() || !s.WatchReplies() || !s.NoReasoning() || !s.Reports() || !s.DMFromGroups() || !s.Edits() || !s.Deletes() || s.Network() != "signal" {
		t.Errorf("with them: sample %v, replies %v, no reasoning %v, reports %v, network %q", s.CanSample(), s.WatchReplies(), s.NoReasoning(), s.Reports(), s.Network())
	}
}

// A request asking for no reasoning says so in its _meta, under the
// extension's key, and one that doesn't leaves the key out.
func TestSampleNoReasoning(t *testing.T) {
	s := New(Config{Name: "game"})
	c := start(t, s)
	initializeSampling(c)
	for _, reasoning := range []string{ReasoningNone, ""} {
		req := question
		req.Meta.Reasoning = reasoning
		done := sampleAsync(context.Background(), s, req)
		id, params := c.asked("sampling/createMessage")
		var p struct {
			Meta map[string]any `json:"_meta"`
		}
		json.Unmarshal(params, &p)
		if v, ok := p.Meta[KeyReasoning]; reasoning == "" && ok || reasoning != "" && v != reasoning || p.Meta[KeyChat] != chatID {
			t.Errorf("reasoning %q: _meta %v", reasoning, p.Meta)
		}
		var back SampleRequest
		if json.Unmarshal(params, &back) != nil || back.Meta.Reasoning != reasoning || back.Meta.Chat != chatID {
			t.Errorf("reasoning %q: read back %+v", reasoning, back.Meta)
		}
		c.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": SampleResult{Role: "assistant", Content: Content{Type: "text", Text: "yes"}, Model: "m"}})
		if got := waitSampled(t, done); got.err != nil {
			t.Errorf("reasoning %q: %v", reasoning, got.err)
		}
	}
}

// The bot's initialize says whether its network shows buttons, and a press
// is a call of the onPress tool with Press as its arguments and the
// presser's context.
func TestButtons(t *testing.T) {
	got := make(chan Press, 1)
	s := New(Config{Name: "geo", Tools: []Tool{{Name: "geo_press", Visibility: []string{"bot"},
		Call: func(_ context.Context, c *Context, args json.RawMessage) (Result, error) {
			var p Press
			if err := DecodeArgs(args, &p); err != nil || c == nil || c.Sender != "u_one" {
				return Result{}, errors.New("no press")
			}
			got <- p
			return Text("Starting!"), nil
		}}}})
	c := start(t, s)
	initialize(c, "signal")
	if s.Buttons() {
		t.Error("buttons on Signal")
	}
	c.result("initialize", map[string]any{"protocolVersion": Protocol, "capabilities": map[string]any{
		"experimental": map[string]any{KeyAddon: Capability{Version: Version, Network: "telegram", Buttons: true}}}}, nil)
	if !s.Buttons() {
		t.Error("no buttons on Telegram")
	}
	var r Result
	c.result("tools/call", map[string]any{"name": "geo_press", "arguments": Press{Press: "start:g1"},
		"_meta": map[string]any{KeyContext: Context{Chat: "c_one", Sender: "u_one", Ref: "r_one", Addressed: true, Group: true}}}, &r)
	if p := <-got; p != (Press{Press: "start:g1"}) || len(r.Content) != 1 || r.Content[0].Text != "Starting!" {
		t.Errorf("press %+v, result %+v", p, r)
	}
}

// A result's buttons go on the wire under the extension's keys.
func TestResultButtonsWire(t *testing.T) {
	r := Text("hi")
	r.Meta = &ResultMeta{Buttons: [][]Button{{{Label: "▶️ Start", Data: "start:g1"}}}, OnPress: "geo_press"}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"content":[{"type":"text","text":"hi"}],"_meta":{"io.github.robdevops.signalbot/buttons":[[{"label":"▶️ Start","data":"start:g1"}]],"io.github.robdevops.signalbot/onPress":"geo_press"}}`
	if string(b) != want {
		t.Errorf("got %s\nwant %s", b, want)
	}
}

// Sample before Run fails at once.
func TestSampleBeforeRun(t *testing.T) {
	if _, err := New(Config{Name: "game"}).Sample(context.Background(), "c_one", question); err == nil {
		t.Error("Sample worked before Run")
	}
}

// Sample sends sampling/createMessage with the chat in _meta and an ID of
// the server's, and returns the bot's result.
func TestSample(t *testing.T) {
	s := New(Config{Name: "game"})
	c := start(t, s)
	initializeSampling(c)
	done := sampleAsync(context.Background(), s, question)
	id, params := c.asked("sampling/createMessage")
	var p SampleRequest
	if err := json.Unmarshal(params, &p); err != nil || p.Meta.Chat != chatID || p.MaxTokens != 100 || p.SystemPrompt != "Be brief." ||
		len(p.Messages) != 1 || p.Messages[0].Content.Text != "a question" {
		t.Errorf("params %s", params)
	}
	var raw any
	json.Unmarshal(params, &raw)
	if err := validate(schema(t), map[string]any{"$ref": "#/$defs/SampleRequest"}, raw, "SampleRequest"); err != nil {
		t.Error(err)
	}
	var sid string
	if json.Unmarshal(id, &sid) != nil || !strings.HasPrefix(sid, s.nonce+".") {
		t.Errorf("ID %s", id)
	}
	// Another ID is ignored, and the server still serves.
	c.send(map[string]any{"jsonrpc": "2.0", "id": "other.1", "result": map[string]any{}})
	c.result("ping", struct{}{}, nil)
	c.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": SampleResult{Role: "assistant", Content: Content{Type: "text", Text: "an answer"}, Model: "a-model", StopReason: "endTurn"}})
	got := waitSampled(t, done)
	if got.err != nil || got.r.Content.Text != "an answer" || got.r.Model != "a-model" || got.r.StopReason != "endTurn" {
		t.Errorf("got %+v", got)
	}
	// A second request has another ID.
	done = sampleAsync(context.Background(), s, question)
	id2, _ := c.asked("sampling/createMessage")
	if string(id2) == string(id) {
		t.Errorf("the same ID twice: %s", id)
	}
	c.send(map[string]any{"jsonrpc": "2.0", "id": id2, "result": SampleResult{Role: "assistant", Content: Content{Type: "text", Text: "again"}, Model: "m"}})
	if got := waitSampled(t, done); got.err != nil || got.r.Content.Text != "again" {
		t.Errorf("second %+v", got)
	}
}

// An error answer is a *BotError with its code and message.
func TestSampleRefused(t *testing.T) {
	s := New(Config{Name: "game"})
	c := start(t, s)
	initializeSampling(c)
	done := sampleAsync(context.Background(), s, question)
	id, _ := c.asked("sampling/createMessage")
	c.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32600, "message": "over budget"}})
	got := waitSampled(t, done)
	var be *BotError
	if !errors.As(got.err, &be) || be.Code != -32600 || be.Message != "over budget" {
		t.Errorf("got %+v", got)
	}
}

// When Sample's context ends, the bot is told, and a late answer is
// ignored.
func TestSampleCancel(t *testing.T) {
	s := New(Config{Name: "game"})
	c := start(t, s)
	initializeSampling(c)
	ctx, cancel := context.WithCancel(context.Background())
	done := sampleAsync(ctx, s, question)
	id, _ := c.asked("sampling/createMessage")
	cancel()
	timeout := time.After(5 * time.Second)
	for cancelled := false; !cancelled; {
		select {
		case line := <-c.lines:
			var m struct {
				Method string
				Params struct {
					RequestID json.RawMessage `json:"requestId"`
				}
			}
			json.Unmarshal(line, &m)
			cancelled = m.Method == "notifications/cancelled" && string(m.Params.RequestID) == string(id)
		case <-timeout:
			t.Fatal("no notifications/cancelled")
		}
	}
	if got := waitSampled(t, done); !errors.Is(got.err, context.Canceled) {
		t.Errorf("got %+v", got)
	}
	c.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": SampleResult{Role: "assistant", Content: Content{Type: "text", Text: "late"}, Model: "m"}})
	c.result("ping", struct{}{}, nil)
}

// A Sample awaiting its answer when Run returns fails, and one after fails
// at once.
func TestSampleRunEnds(t *testing.T) {
	s := New(Config{Name: "game"})
	c := start(t, s)
	initializeSampling(c)
	done := sampleAsync(context.Background(), s, question)
	c.asked("sampling/createMessage")
	c.in.Close()
	if got := waitSampled(t, done); !errors.Is(got.err, errStopped) {
		t.Errorf("got %+v", got)
	}
	select {
	case got := <-sampleAsync(context.Background(), s, question):
		if got.err == nil {
			t.Error("Sample worked after Run returned")
		}
	case <-time.After(time.Second):
		t.Error("Sample after Run waited")
	}
}

// A tool's call may sample; when Run stops mid-call, the call's Sample
// ends and nothing is written after Run returns.
func TestSampleInACall(t *testing.T) {
	ended := make(chan error, 1)
	var s *Server
	s = New(Config{Name: "game", Tools: []Tool{{Name: "quiz", Call: func(ctx context.Context, c *Context, _ json.RawMessage) (Result, error) {
		_, err := s.Sample(ctx, c.Chat, question)
		ended <- err
		return Text("stopped"), nil
	}}}})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, inR, outW) }()
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	send := func(v string) {
		if _, err := inW.Write([]byte(v + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"capabilities":{"sampling":{}}}}`)
	for line := range lines { // requests are answered at once, so wait
		if strings.Contains(line, `"id":1`) {
			break
		}
	}
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"quiz","_meta":{"` + KeyContext + `":{"chat":"c_one"}}}}`)
	for line := range lines {
		if strings.Contains(line, "sampling/createMessage") {
			break
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Errorf("Run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run didn't return")
	}
	select {
	case err := <-ended:
		if err == nil {
			t.Error("the call's Sample worked")
		}
	default:
		t.Error("the call's Sample hadn't returned when Run did")
	}
	outW.Close()
	for line := range lines {
		if !strings.Contains(line, "notifications/cancelled") && !strings.Contains(line, `"id":2`) {
			t.Errorf("after the cancel: %s", line)
		}
	}
	inW.Close()
}

// A bot on several networks names them all; Network is the first.
func TestInitializeNetworks(t *testing.T) {
	s := New(Config{Name: "game", Version: "1", Tools: []Tool{echoTool()}})
	c := start(t, s)
	var r map[string]any
	c.result("initialize", map[string]any{
		"protocolVersion": Protocol,
		"capabilities": map[string]any{"experimental": map[string]any{KeyAddon: Capability{Version: Version,
			Network: "signal", Networks: []string{"signal", "telegram"}}}},
	}, &r)
	if s.Network() != "signal" || !slices.Equal(s.Networks(), []string{"signal", "telegram"}) {
		t.Errorf("network %q, networks %q", s.Network(), s.Networks())
	}
}

// A buttons op, such as a lobby's Start once enough have joined, reaches
// the bot with its watch and rows.
func TestQueueButtons(t *testing.T) {
	s := New(Config{Name: "game"})
	c := start(t, s)
	initialize(c, "")
	rows := [][]Button{{{Label: "▶️ Start", Data: "start:g1"}, {Label: "✖️ Cancel", Data: "cancel:g1"}}}
	if err := s.Queue(Op{Op: "buttons", Chat: "c_one", Watch: "lobby1", Buttons: rows}); err != nil {
		t.Fatal(err)
	}
	var r struct {
		Contents []resourceContent
	}
	c.result("resources/read", uriParams{OutboxURI + "/0"}, &r)
	var p Page
	if len(r.Contents) != 1 || json.Unmarshal([]byte(r.Contents[0].Text), &p) != nil || len(p.Ops) != 1 {
		t.Fatalf("read %+v", r)
	}
	if o := p.Ops[0]; o.Op != "buttons" || o.Chat != "c_one" || o.Watch != "lobby1" || !reflect.DeepEqual(o.Buttons, rows) {
		t.Errorf("op %+v", o)
	}
}

// TestLog: a line logged before Run reaches the bot once it starts, and
// one logged while it runs at once, each as notifications/message.
func TestLog(t *testing.T) {
	s := New(Config{Name: "t"})
	s.Log("info", "loading 2 stories")
	c := start(t, s)
	s.Log("notice", "loaded")
	for _, want := range []string{`"level":"info","data":"loading 2 stories"`, `"level":"notice","data":"loaded"`} {
		select {
		case line := <-c.lines:
			if !strings.Contains(string(line), `"method":"notifications/message"`) || !strings.Contains(string(line), want) {
				t.Errorf("got %s, want %s", line, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no log line")
		}
	}
}

// A post's video goes to a bot that offered to take one, up to the size it
// said, on a page alone if it is larger than a page; Queue refuses a
// larger one, and one restored for a bot that takes less goes without it.
func TestVideo(t *testing.T) {
	video := func(n int) *Video {
		return &Video{Data: base64.StdEncoding.EncodeToString(make([]byte, n)), MimeType: "video/mp4"}
	}
	for n := range 5 {
		if got := video(n).size(); got != n {
			t.Errorf("a video of %d bytes is counted as %d", n, got)
		}
	}
	s := New(Config{Name: "game"})
	c := start(t, s)
	offer := func(n int) {
		c.result("initialize", map[string]any{"protocolVersion": Protocol, "capabilities": map[string]any{
			"experimental": map[string]any{KeyAddon: Capability{Version: Version, Network: "signal", Video: n}}}}, nil)
	}
	read := func(cursor string) (p Page) {
		var r struct{ Contents []resourceContent }
		c.result("resources/read", uriParams{OutboxURI + "/" + cursor}, &r)
		if err := json.Unmarshal([]byte(r.Contents[0].Text), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	initialize(c, "signal")
	if s.Video() != 0 || s.Queue(Op{Op: "post", Chat: "c_one", Text: "hi", Video: video(1)}) == nil {
		t.Errorf("an older bot takes %d bytes, or a video was queued for it", s.Video())
	}
	const most = 4 << 20
	offer(most)
	if s.Video() != most || s.Queue(Op{Op: "post", Chat: "c_one", Video: video(most + 1)}) == nil {
		t.Errorf("the bot takes %d bytes, or a video over it was queued", s.Video())
	}
	if err := s.Queue(Op{Op: "post", Chat: "c_one", Text: "before"}, Op{Op: "post", Chat: "c_one", Text: "the video", Video: video(most)},
		Op{Op: "post", Chat: "c_one", Text: "after"}); err != nil {
		t.Fatal(err)
	}
	held := s.Outbox()
	p := read("0")
	if len(p.Ops) != 1 || p.Ops[0].Text != "before" || !p.More {
		t.Fatalf("first page: %d ops, more %v", len(p.Ops), p.More)
	}
	if p = read(p.Cursor); len(p.Ops) != 1 || p.Ops[0].Video == nil || p.Ops[0].Video.size() != most || !p.More {
		t.Fatalf("the video's page: %d ops, more %v", len(p.Ops), p.More)
	}
	if p = read(p.Cursor); len(p.Ops) != 1 || p.Ops[0].Text != "after" || p.More {
		t.Fatalf("last page: %d ops, more %v", len(p.Ops), p.More)
	}

	s = New(Config{Name: "game"})
	s.Restore(held)
	c = start(t, s)
	initialize(c, "signal")
	if p = read("0"); len(p.Ops) != 3 || p.Ops[1].Video != nil || p.Ops[1].Text != "the video" {
		t.Errorf("restored for an older bot: %d ops, a video %v", len(p.Ops), len(p.Ops) > 1 && p.Ops[1].Video != nil)
	}
	if s.Outbox()[1].Op.Video == nil {
		t.Error("the outbox lost the video")
	}
}

// A buttons op's video goes only to a bot that said it can replace one.
func TestEditVideo(t *testing.T) {
	swap := Op{Op: "buttons", Chat: "c_one", Post: "1", Video: &Video{Data: "bXA0", MimeType: "video/mp4"}, Buttons: [][]Button{{{Label: "Next", Data: "next"}}}}
	s := New(Config{Name: "game"})
	c := start(t, s)
	for _, can := range []bool{false, true} {
		c.result("initialize", map[string]any{"protocolVersion": Protocol, "capabilities": map[string]any{
			"experimental": map[string]any{KeyAddon: Capability{Version: Version, Network: "telegram", Video: 1 << 20, EditVideo: can}}}}, nil)
		if err := s.Queue(swap); s.EditVideo() != can || (err == nil) != can {
			t.Errorf("offered %v: %v, queued: %v", can, s.EditVideo(), err)
		}
	}
}

// So do a buttons op's images.
func TestEditImages(t *testing.T) {
	swap := Op{Op: "buttons", Chat: "c_one", Post: "1", Images: []Image{{Data: "aGk=", MimeType: "image/png"}}, Buttons: [][]Button{{{Label: "Next", Data: "next"}}}}
	s := New(Config{Name: "game"})
	c := start(t, s)
	for _, can := range []bool{false, true} {
		c.result("initialize", map[string]any{"protocolVersion": Protocol, "capabilities": map[string]any{
			"experimental": map[string]any{KeyAddon: Capability{Version: Version, Network: "telegram", EditImages: can}}}}, nil)
		if err := s.Queue(swap); s.EditImages() != can || (err == nil) != can {
			t.Errorf("offered %v: %v, queued: %v", can, s.EditImages(), err)
		}
	}
}

// Galleries splits a post's images by the chat's number and the bot's
// bytes, in order, as few and as even as can be, with the text and the
// buttons once; Queue takes what it made, and refuses more.
func TestGalleries(t *testing.T) {
	s := New(Config{Name: "game"})
	c := start(t, s)
	offer := func(cap Capability) {
		c.result("initialize", map[string]any{"protocolVersion": Protocol, "capabilities": map[string]any{"experimental": map[string]any{KeyAddon: cap}}}, nil)
	}
	set := func(n, kb int) (images []Image) {
		for i := range n {
			b := make([]byte, kb<<10)
			b[0] = byte(i)
			images = append(images, Image{Data: base64.StdEncoding.EncodeToString(b), MimeType: "image/jpeg"})
		}
		return images
	}
	for _, tc := range []struct {
		n, kb, most int
		old         bool
		want        string
	}{
		{17, 300, 10, false, "[9 8]"},
		{17, 300, 32, false, "[17]"},
		{11, 100, 10, false, "[6 5]"},
		{21, 100, 10, false, "[7 7 7]"},
		{25, 100, 10, false, "[9 8 8]"},
		{12, 100, 10, false, "[6 6]"},
		{25, 300, 32, false, "[13 12]"},
		{3, 3000, 10, false, "[2 1]"}, // each two are nearly all it takes
		{5, 100, 0, true, "[2 2 1]"},
		{4, 1500, 0, true, "[1 1 1 1]"},
		{1, 100, 10, false, "[1]"},
		{0, 0, 10, false, "[0]"},
	} {
		offer(Capability{Version: Version, MaxImages: 32, ImageBytes: 6 << 20})
		if tc.old {
			offer(Capability{Version: Version})
		}
		post := Op{Op: "post", Chat: "c_one", Text: "The garden", ReplyTo: "1", Images: set(tc.n, tc.kb)}
		ops := s.Galleries(tc.most, post)
		var sizes []int
		var all []Image
		for _, o := range ops {
			sizes, all = append(sizes, len(o.Images)), append(all, o.Images...)
		}
		if got := fmt.Sprint(sizes); got != tc.want || !slices.Equal(all, post.Images) {
			t.Errorf("%+v: %s", tc, got)
		}
		if err := s.Queue(ops...); err != nil {
			t.Errorf("%+v: %v", tc, err)
		}
	}

	// Where the bytes don't allow even ones, they are as near as can be.
	uneven := slices.Concat(set(1, 5000), set(1, 1200), set(4, 50))
	if sets := split(uneven, 10, 6<<20); len(sets) != 2 || len(sets[0]) != 1 || len(sets[1]) != 5 {
		t.Errorf("uneven images in %d sets", len(sets))
	}

	offer(Capability{Version: Version, MaxImages: 10, ImageBytes: 6 << 20})
	post := Op{Op: "post", Chat: "c_one", Text: "The garden", ReplyTo: "1", Silent: true, Report: "sent", Images: set(17, 1)}
	ops := s.Galleries(10, post)
	if a, b := ops[0], ops[1]; a.Text != "The garden" || a.ReplyTo != "1" || a.Report != "" || b.Text != "" || b.ReplyTo != "" || b.Report != "sent" || !a.Silent || !b.Silent || b.Chat != "c_one" {
		t.Errorf("without buttons: %+v", ops)
	}
	post.Buttons, post.OnPress = [][]Button{{{Label: "Go on", Data: "on"}}}, "press"
	ops = s.Galleries(10, post)
	if a, b := ops[0], ops[1]; a.Text != "" || a.Buttons != nil || a.OnPress != "" || a.ReplyTo != "1" || b.Text != "The garden" || len(b.Buttons) != 1 || b.OnPress != "press" {
		t.Errorf("with buttons: %+v", ops)
	}
	if ops = s.Galleries(10, Op{Op: "post", Text: "The garden", NoKeyboard: true, Images: post.Images}); ops[0].Text != "" || ops[1].Text != "The garden" || !ops[1].NoKeyboard {
		t.Errorf("with a keyboard's end: %+v", ops)
	}
	if s.MaxImages() != 10 || s.Queue(post) == nil || s.Queue(Op{Op: "post", Chat: "c_one", Images: set(3, 2100)}) == nil {
		t.Error("too many images, or too large, were queued")
	}

	// A gallery is a page's only op if large; an older bot gets what it takes.
	big := New(Config{Name: "game"})
	c = start(t, big)
	offer(Capability{Version: Version, MaxImages: 10, ImageBytes: 6 << 20})
	if err := big.Queue(Op{Op: "post", Chat: "c_one", Images: set(10, 500)}, Op{Op: "post", Chat: "c_one", Text: "after"}); err != nil {
		t.Fatal(err)
	}
	if p := big.read("0", "0"); len(p.Ops) != 1 || len(p.Ops[0].Images) != 10 || !p.More {
		t.Errorf("%d ops, more %v", len(p.Ops), p.More)
	}
	offer(Capability{Version: Version})
	if p := big.read("0", "0"); len(p.Ops) != 2 || len(p.Ops[0].Images) != 2 || len(big.Outbox()[0].Op.Images) != 10 {
		t.Errorf("for an older bot: %d ops", len(p.Ops))
	}
}

// Ogg audio goes only to a bot that said it takes it: Queue refuses it for
// another, and a post restored for one goes without it.
func TestOgg(t *testing.T) {
	post := Op{Op: "post", Chat: "c_one", Text: "a clip", Audio: &Audio{Data: "T2dnUw==", MimeType: "audio/ogg"}}
	s := New(Config{Name: "game"})
	c := start(t, s)
	initialize(c, "signal")
	if s.Ogg() || s.Queue(post) == nil {
		t.Error("an older bot was queued Ogg")
	}
	c.result("initialize", map[string]any{"protocolVersion": Protocol, "capabilities": map[string]any{
		"experimental": map[string]any{KeyAddon: Capability{Version: Version, Network: "signal", Ogg: true}}}}, nil)
	if err := s.Queue(post); !s.Ogg() || err != nil {
		t.Errorf("a bot that takes Ogg: %v", err)
	}
	held := s.Outbox()
	s = New(Config{Name: "game"})
	s.Restore(held)
	c = start(t, s)
	initialize(c, "signal")
	var r struct{ Contents []resourceContent }
	c.result("resources/read", uriParams{OutboxURI + "/0"}, &r)
	var p Page
	if err := json.Unmarshal([]byte(r.Contents[0].Text), &p); err != nil || len(p.Ops) != 1 || p.Ops[0].Audio != nil || p.Ops[0].Text != "a clip" {
		t.Errorf("restored for an older bot: %+v, %v", p.Ops, err)
	}
}
