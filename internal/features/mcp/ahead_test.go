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
		uri := params.(map[string]string)["uri"]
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
				got := sent(o.run(0))
				if want := []string{"b0", "b1", "b2", "b3"}; !slices.Equal(got, want) {
					t.Fatalf("during the outage %q", got)
				}
				got = sent(o.run(tc.down))
				c.s.Queue(bulky(b, "b4"))
				if got = append(got, sent(o.run(0))...); !slices.Equal(got, []string{"b4"}) {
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
				if got := sent(o.run(0)); !slices.Equal(got, []string{"b5", "b6"}) {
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
				if got := o.run(0); !slices.Equal(got, []string{"a4"}) || len(c.s.Outbox()) != 1 || len(o.pages) != 0 || o.held != 0 || len(o.charged) != 0 {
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
		o.run(0)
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
			o.run(0)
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

// Past maxAheadBytes of posts waiting, or maxAheadOps IDs, the next page
// waits, unread, till there is room; then all goes, and only the last
// maxApplied IDs are kept.
func TestReadAheadCap(t *testing.T) {
	video := &ext.Video{MimeType: "video/mp4", Data: base64.StdEncoding.EncodeToString(make([]byte, maxAheadBytes/2))}
	for _, full := range []string{"bytes", "ops"} {
		synctest.Test(t, func(t *testing.T) {
			o := newOutboxTest(t, fast)
			o.h.Bot.Caps.Video = feature.MaxVideo
			c := newBoxConn(t, 0)
			defer c.stop()
			o.answer = func(feature.Post) string { return "down" }
			defer o.readBox(c)()
			if full == "bytes" {
				c.s.Queue(ext.Op{Op: "post", Chat: o.chat, Text: "a1", Video: video}, ext.Op{Op: "post", Chat: o.chat, Text: "a2", Video: video})
			} else {
				o.run(0) // to the end, so what is remembered isn't kept for what is still to be read
				o.mu.Lock()
				for i := range maxAheadOps - 2 {
					o.remember(fmt.Sprint("old", i))
				}
				o.sending["other"] = true // else they are forgotten at once
				o.mu.Unlock()
				c.s.Queue(bulky(o.chat, "a1"), bulky(o.chat, "a2"))
			}
			c.s.Queue(bulky(o.chatID(inB), "b1"), bulky(o.chatID(inB), "b2"))
			o.run(0)
			reads := len(c.reads)
			for _, s := range o.run(30 * time.Minute) {
				if s != "a1 down" {
					t.Fatalf("%s: %q", full, s)
				}
			}
			if len(c.reads) != reads {
				t.Fatalf("%s: read %d times more while full", full, len(c.reads)-reads)
			}
			o.mu.Lock()
			delete(o.sending, "other")
			o.mu.Unlock()
			o.answer = nil
			if got := o.run(2 * time.Minute); !slices.Equal(got, []string{"a1", "a2", "b1", "b2"}) {
				t.Fatalf("%s: with room %q", full, got)
			}
			if o.held != 0 || len(o.applied) > maxApplied+4 {
				t.Fatalf("%s: %d bytes, %d IDs", full, o.held, len(o.applied))
			}
		})
	}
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
			if got := o.run(0); len(got) != 1 || len(o.applied) != maxApplied+1 {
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
