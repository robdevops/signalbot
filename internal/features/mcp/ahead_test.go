package mcp

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
)

// boxConn is a connection to a real addon server run in the test, which can
// be restarted: its outbox is saved and restored, as an addon's is.
type boxConn struct {
	t    *testing.T
	keep time.Duration
	old  bool // it is an older addon, that can't be read ahead

	mu      sync.Mutex
	s       *ext.Server
	in      io.WriteCloser
	done    chan struct{}
	id      int
	pending map[int]chan rpcMsg
	reads   []string // the URIs read
	news    func()   // it said its outbox changed
}

func newBoxConn(t *testing.T, keep time.Duration) *boxConn {
	c := &boxConn{t: t, keep: keep, news: func() {}}
	c.start(nil)
	return c
}

func (c *boxConn) start(ops []ext.Held) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s, done, pending := ext.New(ext.Config{Name: "game", Keep: c.keep}), make(chan struct{}), map[int]chan rpcMsg{}
	s.Restore(ops)
	c.mu.Lock()
	c.s, c.in, c.done, c.pending = s, inW, done, pending
	c.mu.Unlock()
	go func() { s.Run(context.Background(), inR, outW); outW.Close() }()
	go func() {
		defer close(done)
		r := bufio.NewReader(outR)
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				return
			}
			var m rpcMsg
			json.Unmarshal(line, &m)
			c.mu.Lock()
			if id, err := strconv.Atoi(string(m.ID)); err == nil {
				pending[id] <- m
			} else {
				c.news()
			}
			c.mu.Unlock()
		}
	}()
}

func (c *boxConn) stop() {
	c.in.Close()
	<-c.done
}

func (c *boxConn) restart() {
	c.stop()
	c.start(c.s.Outbox())
}

func (c *boxConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	if method == "resources/read" {
		uri := params.(map[string]any)["uri"].(string)
		c.reads = append(c.reads, uri)
		if c.old && strings.Contains(uri, ext.OutboxFrom) {
			c.t.Errorf("an older addon was read at %q", uri)
		}
	}
	c.id++
	id, got, in := c.id, make(chan rpcMsg, 1), c.in
	c.pending[id] = got
	c.mu.Unlock()
	line, _ := json.Marshal(rpcMsg{JSONRPC: "2.0", ID: idOf(int64(id)), Method: method, Params: params})
	in.Write(append(line, '\n'))
	select {
	case m := <-got:
		if m.Error != nil {
			return nil, m.Error
		}
		return m.Result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *boxConn) notify(context.Context, string, any) error { return nil }

// readBox has o read c's outbox, as after c's start, until the returned stop.
func (o *outboxTest) readBox(c *boxConn) (stop func()) {
	c.mu.Lock()
	c.news = o.poke
	c.mu.Unlock()
	o.conn = c
	ctx, cancel := context.WithCancel(context.Background())
	o.greet(c)
	go o.readOutbox(ctx)
	return cancel
}

// greet is the handshake with c, started (again).
func (o *outboxTest) greet(c *boxConn) {
	c.t.Helper()
	hs, err := initialize(context.Background(), c, botInfo{addon: true, edit: true, deletes: true, video: feature.MaxVideo})
	if err != nil || !hs.ahead {
		c.t.Fatalf("handshake %+v: %v", hs, err)
	}
	hs.ahead = !c.old
	o.ready(context.Background(), hs)
}

// restarted is o's bot after a restart.
func (o *outboxTest) restarted(t *testing.T, cfg addonConfig) *outboxTest {
	saved, err := json.Marshal(o.state())
	if err != nil {
		t.Fatal(err)
	}
	var s addonState
	json.Unmarshal(saved, &s)
	n := newOutboxTest(t, cfg)
	n.h.Bot, n.answer = o.h.Bot, o.answer
	n.restore(s)
	return n
}

var fast = func() addonConfig {
	cfg := everything
	cfg.Rate = rateConfig{600, 100}
	return cfg
}()

// filler makes an op so large that two fill a page; the test's network takes
// no videos, so the bot leaves it off.
var filler = &ext.Video{MimeType: "video/mp4", Data: strings.Repeat("A", 1<<20)}

// bulky is a post alone in its message, two to a page.
func bulky(chat, text string) ext.Op {
	return ext.Op{Op: "post", Chat: chat, Text: text, Video: filler, Keyboard: []string{"key"}}
}

// While one chat's network is down, the pages after its post are read and
// another chat's posts go, those that come later too. A restart of the bot,
// the addon or both meanwhile loses nothing and does nothing twice, nor
// does the addon forgetting what it held too long.
func TestReadAhead(t *testing.T) {
	for _, tc := range []struct {
		name       string
		bot, addon bool
		keep, down time.Duration
	}{
		{"no restart", false, false, 48 * time.Hour, time.Hour},
		{"the bot", true, false, 48 * time.Hour, time.Hour},
		{"the addon", false, true, 48 * time.Hour, time.Hour},
		{"both", true, true, 48 * time.Hour, time.Hour},
		{"expired", false, false, time.Hour, 3 * time.Hour},
		{"expired, the addon", false, true, time.Hour, 3 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := newOutboxTest(t, fast)
				c := newBoxConn(t, tc.keep)
				defer c.stop()
				a, b := o.chat, o.chatID(inB)
				up := false
				o.answer = func(p feature.Post) string {
					if p.Chat == inA && !up {
						return "down"
					}
					return ""
				}
				sent := func(texts []string) []string {
					return slices.DeleteFunc(texts, func(s string) bool { return strings.HasSuffix(s, " down") })
				}
				stop := o.readBox(c)
				c.s.Queue(bulky(b, "b0"), bulky(a, "a1"), bulky(a, "a2"), bulky(b, "b1"),
					ext.Op{Op: "timer", Chat: b, Timer: 3600, Video: filler}, bulky(b, "b2"), bulky(b, "b3"))
				got := sent(o.run(10 * time.Second))
				if want := []string{"b0", "b1", "b2", "b3"}; !slices.Equal(got, want) {
					t.Fatalf("during the outage %q", got)
				}
				got = sent(o.run(tc.down))
				c.s.Queue(bulky(b, "b4"))
				if got = append(got, sent(o.run(10*time.Second))...); !slices.Equal(got, []string{"b4"}) {
					t.Fatalf("then %q", got)
				}
				if n := len(c.s.Outbox()); tc.down < tc.keep && n != 8 {
					t.Fatalf("the addon holds %d ops", n)
				}
				if n := len(c.reads); n > 12 {
					t.Fatalf("%d reads: %q", n, c.reads)
				}
				if tc.bot {
					stop()
					synctest.Wait()
					vanishes := len(o.h.Vanishes())
					if o = o.restarted(t, fast); vanishes != 1 {
						t.Fatalf("%d timers", vanishes)
					}
				}
				if tc.addon {
					c.restart()
				}
				if tc.bot {
					stop = o.readBox(c)
				} else if tc.addon {
					o.greet(c)
				}
				defer func() { stop() }()
				if got := sent(o.run(10 * time.Minute)); len(got) != 0 {
					t.Fatalf("after the restart %q", got)
				}
				c.s.Queue(bulky(b, "b5"), bulky(a, "a3"), bulky(b, "b6"))
				if got := sent(o.run(10 * time.Second)); !slices.Equal(got, []string{"b5", "b6"}) {
					t.Fatalf("after the restart, new %q", got)
				}
				up = true
				if got := o.run(2 * time.Minute); !slices.Equal(got, []string{"a1", "a2", "a3"}) {
					t.Fatalf("back %q", got)
				}
				if n, want := len(o.h.Vanishes()), 1; !tc.bot && n != want || tc.bot && n != 0 {
					t.Fatalf("%d timers", n)
				}
				c.s.Queue(bulky(a, "a4"))
				if got := o.run(10 * time.Second); !slices.Equal(got, []string{"a4"}) || len(c.s.Outbox()) != 0 || len(o.pages) != 0 || o.held != 0 || len(o.charged) != 0 {
					t.Fatalf("last %q, %d held by the addon, pages %v, %d bytes, charged %v", got, len(c.s.Outbox()), o.pages, o.held, o.charged)
				}
			})
		})
	}
}

// The cursor follows the oldest page whose posts still wait, so the addon
// may forget those before it.
func TestReadAheadCursorSteps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, fast)
		c := newBoxConn(t, 0)
		defer c.stop()
		b := o.chatID(inB)
		o.answer = func(p feature.Post) string {
			if p.Text == "b2" || p.Chat == inA && time.Since(o.trouble[o.chat].since) < time.Minute {
				return "down"
			}
			return ""
		}
		defer o.readBox(c)()
		c.s.Queue(bulky(o.chat, "a1"), bulky(b, "b1"), bulky(b, "b2"), bulky(b, "b3"), bulky(o.chat, "a2"), bulky(o.chat, "a3"))
		o.run(2 * time.Minute)
		c.s.Queue(ext.Op{Op: "timer", Chat: b, Timer: 3600})
		o.run(10 * time.Second)
		if held := c.s.Outbox(); len(held) != 5 || held[0].Op.Text != "b2" {
			t.Fatalf("the addon holds %d ops", len(held))
		}
	})
}

// An edit, a delete and a reaction on later pages than the post they wait
// behind are made after it, in order, once each, over a restart too.
func TestReadAheadEdits(t *testing.T) {
	for _, restart := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			o := newOutboxTest(t, fast)
			o.h.Bot.Caps = feature.Caps{Edit: true, Delete: true}
			c := newBoxConn(t, 0)
			defer c.stop()
			stop := o.readBox(c)
			ids, _ := c.s.QueueIDs(ext.Op{Op: "post", Chat: o.chat, Text: "a0"})
			first := ids[0]
			o.run(10 * time.Second)
			down := func(feature.Post) string { return "down" }
			o.answer = down
			o.h.SetFailing(feature.Down)
			ids, _ = c.s.QueueIDs(ext.Op{Op: "post", Chat: o.chat, Text: "a1", Video: filler})
			c.s.Queue(bulky(o.chat, "a2"),
				ext.Op{Op: "edit", Chat: o.chat, Post: ids[0], Text: "a1 edited", Video: filler}, ext.Op{Op: "delete", Chat: o.chat, Post: first, Video: filler},
				ext.Op{Op: "react", Chat: o.chat, Post: ids[0], Emoji: "👍", Video: filler}, bulky(o.chat, "a3"))
			if got := o.run(5 * time.Minute); slices.ContainsFunc(got, func(s string) bool { return s != "a1 down" }) || len(o.sending) != 6 {
				t.Fatalf("down: %q, sending %v", got, o.sending)
			}
			if restart {
				stop()
				o = o.restarted(t, fast)
				o.h.SetFailing(feature.Down)
				stop = o.readBox(c)
				o.run(5 * time.Minute)
			}
			defer func() { stop() }()
			o.answer = nil
			o.h.SetFailing(feature.Refused)
			if got := o.run(3 * time.Minute); !slices.Equal(got, []string{"a1", "a2", "a1 edited", "a3"}) {
				t.Fatalf("restart %v: %q", restart, got)
			}
			if len(o.h.Deleted()) != 1 || len(o.h.Reactions()) != 1 || len(o.sending) != 0 {
				t.Fatalf("restart %v: deleted %v, reactions %v", restart, o.h.Deleted(), o.h.Reactions())
			}
		})
	}
}

// clip is a video of n bytes, which counts towards maxAheadBytes on a
// network that takes videos.
func clip(n int) *ext.Video {
	return &ext.Video{MimeType: "video/mp4", Data: base64.StdEncoding.EncodeToString(make([]byte, n))}
}

// aDown answers posts in inA with "down" until up is set.
func aDown(up *bool) func(feature.Post) string {
	return func(p feature.Post) string {
		if p.Chat == inA && !*up {
			return "down"
		}
		return ""
	}
}

func notDown(texts []string) []string {
	return slices.DeleteFunc(texts, func(s string) bool { return strings.HasSuffix(s, " down") })
}

// Past maxAheadBytes of posts waiting, the next page waits, unread, till
// the network has been down for maxFull: then a post is given up, one held
// behind another or, with none, one being tried, and all goes on.
func TestReadAheadFull(t *testing.T) {
	inC := feature.Chat{GroupID: "C"}
	for _, second := range []feature.Chat{inA, inC} { // the chat of the second large post
		synctest.Test(t, func(t *testing.T) {
			o := newOutboxTest(t, fast)
			o.h.Bot.Caps.Video = feature.MaxVideo
			o.lease(inC)
			c := newBoxConn(t, 0)
			defer c.stop()
			up := false
			o.answer = func(p feature.Post) string {
				if p.Chat != inB && !up {
					return "down"
				}
				return ""
			}
			defer o.readBox(c)()
			b := o.chatID(inB)
			c.s.Queue(ext.Op{Op: "post", Chat: o.chat, Text: "1", Video: clip(maxAheadBytes / 2)},
				ext.Op{Op: "post", Chat: o.chatID(second), Text: "2", Video: clip(maxAheadBytes / 2)}, bulky(b, "b1"), bulky(b, "b2"))
			o.run(10 * time.Second)
			reads := len(c.reads)
			if got := notDown(o.run(maxFull - time.Minute)); len(got) != 0 || len(c.reads) != reads {
				t.Fatalf("while full %q, read %d times more", got, len(c.reads)-reads)
			}
			if got := notDown(o.run(5 * time.Minute)); !slices.Equal(got, []string{"b1", "b2"}) || strings.Count(o.log.String(), "1 posts dropped") != 1 {
				t.Fatalf("then %q\n%s", got, o.log)
			}
			up = true
			c.s.Queue(ext.Op{Op: "post", Chat: o.chat, Text: "3"})
			if got := o.run(2 * time.Minute); len(got) != 2 || !slices.Contains(got, "3") || o.held != 0 || len(o.trouble) != 0 {
				t.Fatalf("back %q; %d bytes, trouble %v", got, o.held, o.trouble)
			}
		})
	}
}

// The addon is told what waits in each chat, with no news of its own: a large
// post still on its way, then that the network is down, for each chat on it,
// and once it is back, nothing, though another network's is still down.
func TestWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, fast)
		o.h.Bot.Caps.Video = feature.MaxVideo
		inC := feature.Chat{GroupID: "C"}
		o.lease(inC)
		o.h.Nets = func(c feature.Chat) feature.Net {
			name := "signal"
			if c == inB {
				name = "telegram"
			}
			return feature.Net{Name: name, Caps: o.h.Bot.Caps}
		}
		c := newBoxConn(t, 0)
		defer c.stop()
		down := map[feature.Chat]bool{inA: true}
		o.answer = func(p feature.Post) string {
			if down[p.Chat] {
				return "down"
			}
			return ""
		}
		defer o.readBox(c)()
		is := func(when string, want map[string]ext.Waiting) {
			t.Helper()
			got := c.s.Waits()
			for id, w := range got {
				w.Bytes = w.Bytes >> 20 << 20
				got[id] = w
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("%s: %v, want %v", when, got, want)
			}
		}
		b, other := o.chatID(inB), o.chatID(inC)
		c.s.Queue(ext.Op{Op: "post", Chat: o.chat, Text: "a", Video: clip(2 << 20)})
		o.run(5 * time.Second)
		is("down", map[string]ext.Waiting{o.chat: {Bytes: 2 << 20, Down: true}, other: {Down: true}})
		c.s.Queue(ext.Op{Op: "post", Chat: b, Text: "b", Video: clip(2 << 20)})
		o.run(5 * time.Second)
		is("another sent", map[string]ext.Waiting{o.chat: {Bytes: 2 << 20, Down: true}, other: {Down: true}})
		down[inB] = true
		c.s.Queue(ext.Op{Op: "post", Chat: b, Text: "b"})
		o.run(5 * time.Second)
		is("both down", map[string]ext.Waiting{o.chat: {Bytes: 2 << 20, Down: true}, other: {Down: true}, b: {Down: true}})
		c.s.Queue(ext.Op{Op: "post", Chat: other, Text: "c"})
		o.run(5 * time.Second)
		is("one there reached", map[string]ext.Waiting{o.chat: {Bytes: 2 << 20, Down: true}, b: {Down: true}})
		down[inA] = false
		o.run(2 * time.Minute)
		is("one back", map[string]ext.Waiting{b: {Down: true}})
		down[inB] = false
		o.run(2 * time.Minute)
		is("back", nil)
	})
}

// A small video read while an outage goes on can be dropped at once, with no
// news: the bot reads on past it. What each chat holds comes out even, for ops
// without a lease too.
func TestVideoReadPast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, fast)
		o.h.Bot.Caps.Video = feature.MaxVideo
		c := newBoxConn(t, 0)
		defer c.stop()
		up := false
		o.answer = aDown(&up)
		defer o.readBox(c)()
		c.s.Queue(ext.Op{Op: "post", Chat: o.chat, Text: "a"})
		o.run(5 * time.Second)
		for _, chat := range []string{o.chat, o.chatID(inB)} {
			ids, err := c.s.QueueIDs(ext.Op{Op: "post", Chat: chat, Text: "v", Video: clip(1000)})
			if err != nil {
				t.Fatal(err)
			}
			o.run(time.Second)
			if !c.s.DropVideo(ids[0], "still", nil) {
				t.Errorf("the video in %s can't go yet", chat)
			}
		}
		o.send("c_gone", &outgoing{buttons: true, ops: []string{"b"}, editOp: ext.Op{Op: "buttons", Chat: "c_gone", Post: "none", Text: "t"}})
		up = true
		o.run(2 * time.Minute)
		if o.held != 0 || len(o.heldIn) != 0 {
			t.Errorf("%d held, by chat %v", o.held, o.heldIn)
		}
	})
}

// A post given up as soon as it fails, its chat's outage being that of one
// given up before (outage) and too old, leaves nothing to be tried again while
// the next is on its way: making room waits for that one.
func TestOldOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, fast)
		first := &outgoing{Post: feature.Post{Chat: inA, Text: "a"}, ops: []string{"1"}}
		o.mu.Lock()
		o.ahead, o.held, o.heldIn = true, maxAheadBytes, map[string]int{o.chat: maxAheadBytes}
		o.waiting[o.chat] = nil
		o.outages[o.chat] = outage{since: o.now().Add(-maxDown), shed: o.now()}
		o.mu.Unlock()
		if o.again(o.chat, first, true) {
			t.Fatal("tried again after so long")
		}
		if o.shed() {
			t.Error("gave up a post on its way")
		}
		if w := o.waitingAt()[o.chat]; w != (ext.Waiting{Bytes: maxAheadBytes, Down: true}) {
			t.Errorf("the addon is told %+v", w)
		}
	})
}

// A chat down for hours, with far more for it than there is room for,
// doesn't stop another at the default rate; it gets its last posts, in order.
func TestReadAheadLongOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := everything
		cfg.Rate = rateConfig{40, 10}
		o := newOutboxTest(t, cfg)
		o.h.Bot.Caps.Video = feature.MaxVideo
		c := newBoxConn(t, 0)
		defer c.stop()
		up := false
		o.answer = aDown(&up)
		defer o.readBox(c)()
		media, n := clip(2<<20), 0
		for m := range 50 {
			for range 2 {
				c.s.Queue(ext.Op{Op: "post", Chat: o.chat, Text: fmt.Sprintf("a%04d", n), Video: media})
				n++
			}
			b := fmt.Sprint("b", m)
			c.s.Queue(ext.Op{Op: "post", Chat: o.chatID(inB), Text: b})
			if got := notDown(o.run(time.Minute)); m > 20 && !slices.Equal(got, []string{b}) {
				t.Fatalf("minute %d: %q", m, got)
			}
			if o.held > maxAheadBytes+3<<20 {
				t.Fatalf("minute %d: %d bytes held", m, o.held)
			}
		}
		up = true
		got := o.run(5 * time.Minute)
		if len(got) < 8 || !slices.IsSorted(got) || len(slices.Compact(slices.Clone(got))) != len(got) || got[len(got)-1] != fmt.Sprintf("a%04d", n-1) {
			t.Fatalf("back %q", got)
		}
	})
}

// Large posts for several chats of a network that is down, none held behind
// another, stop the others once, not again after each round given up. An
// outage that starts later, once a post went or a while after, is a new one.
func TestReadAheadManyDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := everything
		cfg.Rate = rateConfig{40, 10}
		o := newOutboxTest(t, cfg)
		o.h.Bot.Caps.Video = feature.MaxVideo
		c := newBoxConn(t, 0)
		defer c.stop()
		var chats []string
		for i := range 2 {
			chat := feature.Chat{GroupID: fmt.Sprint("down", i)}
			o.lease(chat)
			chats = append(chats, o.chatID(chat))
		}
		up := false
		o.answer = func(p feature.Post) string {
			if p.Chat != inB && !up {
				return "down"
			}
			return ""
		}
		defer o.readBox(c)()
		media := clip(maxAheadBytes / 2)
		queue := func() {
			for _, chat := range chats {
				c.s.Queue(ext.Op{Op: "typing", Chat: chat}, ext.Op{Op: "post", Chat: chat, Text: "a", Video: media})
			}
			c.s.Queue(ext.Op{Op: "post", Chat: o.chatID(inB), Text: "b"})
		}
		for m := 0; m < 40; m += 10 {
			queue()
			if got := notDown(o.run(10 * time.Minute)); m > 10 && !slices.Equal(got, []string{"b"}) {
				t.Fatalf("minute %d: %q", m, got)
			}
		}
		for _, sends := range []bool{true, false} { // whether each chat's network takes a post between the two
			up = true
			if sends {
				o.run(2 * time.Minute)
				for _, chat := range chats {
					c.s.Queue(ext.Op{Op: "post", Chat: chat, Text: "a"})
				}
				o.run(2 * time.Minute)
			} else {
				o.run(maxFull)
			}
			up = false
			queue()
			if got := notDown(o.run(maxFull - time.Minute)); len(got) != 0 {
				t.Fatalf("sends %v: a new outage: %q", sends, got)
			}
			if got := notDown(o.run(2 * time.Minute)); !slices.Equal(got, []string{"b"}) {
				t.Fatalf("sends %v: then %q", sends, got)
			}
		}
	})
}

// Past maxAheadOps ops read ahead, the cursor moves on past a post that
// waits, which goes in the end all the same, and once, over a restart of the
// addon too; the IDs remembered are bounded.
func TestReadAheadManyOps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, fast)
		c := newBoxConn(t, 0)
		defer c.stop()
		up := false
		o.answer = aDown(&up)
		defer o.readBox(c)()
		b := o.chatID(inB)
		c.s.Queue(bulky(o.chat, "a1"), bulky(o.chat, "a2"))
		timers := 0
		for i := range 8 {
			c.s.Queue(slices.Repeat([]ext.Op{{Op: "timer", Chat: b, Timer: 3600}}, maxAheadOps/4)...)
			timers += maxAheadOps / 4
			text := fmt.Sprint("b", i)
			c.s.Queue(bulky(b, text))
			if got := notDown(o.run(10 * time.Second)); !slices.Equal(got, []string{text}) {
				t.Fatalf("%s: %q", text, got)
			}
			if n := len(o.applied); n > maxAheadOps*3/2+maxApplied {
				t.Fatalf("%s: %d IDs", text, n)
			}
		}
		c.restart()
		o.greet(c)
		if got := notDown(o.run(10 * time.Minute)); len(got) != 0 {
			t.Fatalf("after the restart %q", got)
		}
		up = true
		if got := o.run(2 * time.Minute); !slices.Equal(got, []string{"a1", "a2"}) || len(o.h.Vanishes()) != timers {
			t.Fatalf("back %q, %d timers", got, len(o.h.Vanishes()))
		}
		if len(o.applied) > maxApplied+maxAheadOps/4+1 || len(o.pages) != 0 {
			t.Fatalf("%d IDs, pages %v", len(o.applied), o.pages)
		}
	})
}

// After an outage, while a chat's backlog goes out slowly, another chat's
// news is still read at once.
func TestReadAheadBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, fast)
		o.h.Bot.Caps.Video = feature.MaxVideo
		c := newBoxConn(t, 0)
		defer c.stop()
		o.answer = func(feature.Post) string { return "down" }
		defer o.readBox(c)()
		for i := range 9 {
			c.s.Queue(ext.Op{Op: "post", Chat: o.chat, Text: fmt.Sprint("a", i), Video: clip(2 << 20)})
		}
		o.run(5 * time.Minute)
		o.answer = func(p feature.Post) string {
			if p.Text == "a1" {
				c.s.Queue(ext.Op{Op: "post", Chat: o.chatID(inB), Text: "b"})
			}
			time.Sleep(20 * time.Second)
			return ""
		}
		got := o.run(5 * time.Minute)
		if i := slices.Index(got, "b"); i < 0 || i > 3 || len(got) != 10 || len(o.trouble) != 0 {
			t.Fatalf("b at %d of %q, trouble %v", i, got, o.trouble)
		}
	})
}

// A restarted addon read before its handshake is over, which gives all it
// holds, has none of it done again.
func TestReadBeforeHandshake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, fast)
		c := newBoxConn(t, 0)
		defer c.stop()
		up := false
		o.answer = aDown(&up)
		defer o.readBox(c)()
		b := o.chatID(inB)
		c.s.Queue(bulky(o.chat, "a1"), bulky(b, "b1"), bulky(b, "b2"))
		c.s.Queue(slices.Repeat([]ext.Op{{Op: "timer", Chat: b, Timer: 3600}}, 2*maxApplied)...)
		if got := notDown(o.run(10 * time.Second)); len(got) != 2 {
			t.Fatalf("during the outage %q", got)
		}
		held := c.s.Outbox()
		c.stop()
		o.exited()
		up = true
		if got := notDown(o.run(2 * time.Minute)); !slices.Equal(got, []string{"a1"}) {
			t.Fatalf("back %q", got)
		}
		c.start(held)
		o.poke()
		got := o.run(time.Minute)
		o.greet(c)
		if got = append(got, o.run(time.Minute)...); len(got) != 0 || len(o.h.Vanishes()) != 2*maxApplied {
			t.Fatalf("done again: %q, %d timers", got, len(o.h.Vanishes()))
		}
	})
}

// An op that waits keeps nothing it doesn't use, and counts what it does.
func TestOutgoingBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, fast)
		o.h.Bot.Caps = feature.Caps{Edit: true, Delete: true}
		junk := &ext.Audio{Data: strings.Repeat("A", 1<<20)}
		o.read(t, o.keyed("1"),
			ext.Op{ID: "2", Op: "edit", Chat: o.chat, Post: "1", Text: "x", Audio: junk},
			ext.Op{ID: "3", Op: "react", Chat: o.chat, Post: "1", Emoji: "x", Audio: junk},
			ext.Op{ID: "4", Op: "buttons", Chat: o.chat, Post: "1", Audio: junk, Buttons: [][]ext.Button{{{Label: strings.Repeat("A", 1<<20)}}}})
		for _, out := range o.waiting[o.chat] {
			if out.editOp.Audio != nil {
				t.Errorf("%v keeps its audio", out.ops)
			}
		}
		if o.held < 1<<20 || o.held > 1<<20+8<<10 {
			t.Errorf("%d bytes held", o.held)
		}
	})
}

// More ops applied than are otherwise remembered, which the addon wasn't
// told to forget yet, aren't done again after a restart of both, or of the
// addon once all its posts are sent, and are forgotten in the end.
func TestReadAheadRemembers(t *testing.T) {
	for _, bot := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			o := newOutboxTest(t, fast)
			c := newBoxConn(t, 0)
			defer c.stop()
			o.answer = func(feature.Post) string { return "down" }
			stop := o.readBox(c)
			defer func() { stop() }()
			b := o.chatID(inB)
			c.s.Queue(bulky(o.chat, "a1"), bulky(o.chat, "a2"))
			for range 3 {
				c.s.Queue(ext.Op{Op: "timer", Chat: b, Timer: 3600, Video: &ext.Video{MimeType: "video/mp4", Data: filler.Data + filler.Data}})
				c.s.Queue(slices.Repeat([]ext.Op{{Op: "timer", Chat: b, Timer: 3600}}, maxApplied)...)
			}
			o.run(time.Minute)
			timers := 3 * (maxApplied + 1)
			if n := len(o.h.Vanishes()); n != timers {
				t.Fatalf("%d timers", n)
			}
			if bot {
				stop()
				o, timers = o.restarted(t, fast), 0
				c.restart()
				stop = o.readBox(c)
			}
			o.answer = nil
			if got := o.run(time.Minute); !slices.Equal(got, []string{"a1", "a2"}) {
				t.Fatalf("back %q", got)
			}
			if !bot {
				c.restart()
				o.greet(c)
			}
			if got := o.run(time.Minute); len(got) != 0 || len(o.h.Vanishes()) != timers {
				t.Fatalf("after the restart %q, %d timers, not %d", got, len(o.h.Vanishes()), timers)
			}
			c.s.Queue(bulky(b, "b1"))
			if got := o.run(10 * time.Second); len(got) != 1 || len(o.applied) != maxApplied {
				t.Fatalf("then %q, %d IDs", got, len(o.applied))
			}
		})
	}
}

// An older addon, which would answer a cursor it doesn't know with
// everything, is read from the cursor alone: a page with more waits for its
// posts, over a restart of the addon too, and nothing is sent twice.
func TestOldAddonNotReadAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, fast)
		c := newBoxConn(t, 0)
		c.old = true
		defer c.stop()
		b := o.chatID(inB)
		o.answer = func(p feature.Post) string {
			if p.Chat == inA {
				return "down"
			}
			return ""
		}
		defer o.readBox(c)()
		c.s.Queue(bulky(o.chat, "a1"), bulky(b, "b1"), bulky(b, "b2"), bulky(b, "b3"))
		got := o.run(5 * time.Minute)
		c.restart()
		o.greet(c)
		got = append(got, o.run(5*time.Minute)...)
		if got = slices.DeleteFunc(got, func(s string) bool { return s == "a1 down" }); !slices.Equal(got, []string{"b1"}) {
			t.Fatalf("while down %q", got)
		}
		o.answer = nil
		if got := o.run(2 * time.Minute); !slices.Equal(got, []string{"a1", "b2", "b3"}) {
			t.Fatalf("back %q", got)
		}
	})
}

// Outages that overlap, so a post always waits: only the ops past the cursor
// count towards maxAheadOps, and the IDs of those before it are forgotten,
// so a healthy chat's posts still go.
func TestReadAheadOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, fast)
		c := newBoxConn(t, 0)
		defer c.stop()
		b := o.chatID(inB)
		var down feature.Chat
		o.answer = func(p feature.Post) string {
			if p.Chat == down {
				return "down"
			}
			return ""
		}
		timers := func(n int) {
			c.s.Queue(slices.Repeat([]ext.Op{{Op: "timer", Chat: b, Timer: 3600}}, n)...)
			o.run(time.Minute)
		}
		defer o.readBox(c)()
		down = inA
		c.s.Queue(bulky(o.chat, "a1"), bulky(o.chat, "a2"))
		timers(maxAheadOps - 1000)
		down = inB
		c.s.Queue(bulky(b, "b1"))
		if got := o.run(2 * time.Minute); !slices.Contains(got, "a2") {
			t.Fatalf("back %q", got)
		}
		timers(999)
		c.s.Queue(bulky(o.chat, "a3"))
		if got := o.run(time.Hour); !slices.Contains(got, "a3") {
			t.Fatal("a3 waits for b1")
		}
		timers(1)
		if n := len(o.applied); n > maxApplied+1002 || n != len(o.done) {
			t.Fatalf("%d IDs remembered, %d as a set", n, len(o.done))
		}
	})
}

// At the default rate, a backlog of more pages than its burst has posts all
// goes, to a slow network and after an outage, and once sent the addon holds
// no more than the last page of it.
func TestReadAheadRate(t *testing.T) {
	for _, outage := range []time.Duration{0, 2 * time.Minute} {
		synctest.Test(t, func(t *testing.T) {
			cfg := everything
			cfg.Rate = rateConfig{40, 10}
			o := newOutboxTest(t, cfg)
			c := newBoxConn(t, 0)
			defer c.stop()
			defer o.readBox(c)()
			var want []string
			for i := range 20 {
				want = append(want, fmt.Sprint("p", i))
				c.s.Queue(bulky(o.chat, want[i]))
			}
			start := time.Now()
			o.answer = func(feature.Post) string {
				time.Sleep(3 * time.Second)
				if time.Since(start) < outage {
					return "down"
				}
				return ""
			}
			got := slices.DeleteFunc(o.run(10*time.Minute), func(s string) bool { return s == "p0 down" })
			if !slices.Equal(got, want) {
				t.Fatalf("outage %v: %q\n%s", outage, got, o.log)
			}
			if n := len(c.s.Outbox()); n > 2 {
				t.Fatalf("outage %v: the addon still holds %d ops", outage, n)
			}
		})
	}
}

// pageConn is an addon that answers a read of a URI with a page of its own.
type pageConn struct {
	page  func(uri string) ext.Page
	reads int
}

func (c *pageConn) call(_ context.Context, _ string, params any) (json.RawMessage, error) {
	c.reads++
	p, _ := json.Marshal(c.page(params.(map[string]any)["uri"].(string)))
	return json.Marshal(map[string]any{"contents": []map[string]string{{"text": string(p)}}})
}

func (c *pageConn) notify(context.Context, string, any) error { return nil }

// An addon that always has more has only the last IDs remembered.
func TestAlwaysMore(t *testing.T) {
	for _, ahead := range []bool{false, true} {
		o := newOutboxTest(t, fast)
		n := 0
		o.conn = &pageConn{page: func(string) ext.Page {
			p := ext.Page{More: true}
			for range 100 {
				n++
				p.Ops = append(p.Ops, ext.Op{ID: fmt.Sprint("x.", n), Op: "unwatch", Chat: "c", Watch: "w"})
			}
			p.Cursor = p.Ops[99].ID
			return p
		}}
		o.ready(context.Background(), handshake{ahead: ahead})
		if o.drain(context.Background()) || len(o.applied) > maxApplied+100 || len(o.done) != len(o.applied) {
			t.Fatalf("ahead %v: %d IDs, %d as a set", ahead, len(o.applied), len(o.done))
		}
	}
}

// An addon that says it can be read ahead but gives the first page again is
// read once a try, not page after page.
func TestReadAheadNoProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutboxTest(t, fast)
		o.answer = func(feature.Post) string { return "down" }
		c := &pageConn{page: func(string) ext.Page {
			return ext.Page{Cursor: "x.1", More: true, Ops: []ext.Op{{ID: "x.1", Op: "post", Chat: o.chat, Text: "a"}}}
		}}
		o.conn = c
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		o.ready(ctx, handshake{ahead: true})
		o.poke()
		go o.readOutbox(ctx)
		if o.run(time.Hour); c.reads > 20 || len(o.pages) != 1 {
			t.Fatalf("%d reads, %d pages", c.reads, len(o.pages))
		}
	})
}
