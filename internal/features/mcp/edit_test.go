package mcp

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/feature/featuretest"
)

// editAddon is buttonAddon allowed to post, on a network with caps,
// leased in inA.
func editAddon(caps feature.Caps) (*addon, *featuretest.Host, string) {
	a, h := buttonAddon(&pressConn{}, false)
	h.Bot.Caps = caps
	a.cfg.Post = true
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	a.lease(inA)
	return a, h, a.chatID(inA)
}

var editCaps = feature.Caps{Edit: true, Styles: feature.AllStyles}

// An edit op replaces a post's text in place, as often as the addon
// likes: a draft, struck through, then its final words.
func TestEditOp(t *testing.T) {
	a, h, chat := editAddon(editCaps)
	if why := a.apply(ext.Op{ID: "d1", Op: "post", Chat: chat, Text: "**Draft:** I like tea"}); why != "" {
		t.Fatal(why)
	}
	h.Posts()[0].OnSent([]int64{100}, false)
	for i, text := range []string{"**Draft:** I like ~~tea~~ coffee", "**Alice:** I like coffee"} {
		id := []string{"e1", "e2"}[i]
		if why := a.apply(ext.Op{ID: id, Op: "edit", Chat: chat, Post: "d1", Text: " " + text + " "}); why != "" {
			t.Fatalf("%s: %s", id, why)
		}
		posts := h.Posts()
		last := posts[len(posts)-1]
		if len(posts) != i+2 || last.Edit != 100 || last.Text != text || last.Label != "" {
			t.Fatalf("%s: posts %+v", id, posts)
		}
		last.OnSent([]int64{100}, false)
	}
	a.mu.Lock()
	r := a.editables["d1"]
	a.mu.Unlock()
	if r.msg.edits != 2 || r.msg.texts[0] != "**Alice:** I like coffee" {
		t.Errorf("remembered %+v", *r.msg)
	}
	// Read again: done once.
	if a.apply(ext.Op{ID: "e2", Op: "edit", Chat: chat, Post: "d1", Text: "Again."}); len(h.Posts()) != 3 {
		t.Error("applied twice")
	}
	// A typing op, then the edit: the edit ends it, as a post would.
	a.apply(ext.Op{ID: "t1", Op: "typing", Chat: chat})
	a.apply(ext.Op{ID: "e3", Op: "edit", Chat: chat, Post: "d1", Text: "Later."})
	if _, on := h.Typings(); on != 0 {
		t.Errorf("typing still shown: %d", on)
	}
}

// An edit keeps its place among the addon's posts in the chat: one read
// while its post is being sent waits for it, and for the posts read
// before it.
func TestEditOpInLine(t *testing.T) {
	a, h, chat := editAddon(editCaps)
	for _, o := range []ext.Op{
		{ID: "d1", Op: "post", Chat: chat, Text: "Draft one"},
		{ID: "t1", Op: "typing", Chat: chat},
		{ID: "e1", Op: "edit", Chat: chat, Post: "d1", Text: "Draft ~~one~~ two"},
		{ID: "p2", Op: "post", Chat: chat, Text: "Next line"},
	} {
		if why := a.apply(o); why != "" {
			t.Fatalf("%s: %s", o.ID, why)
		}
	}
	if posts := h.Posts(); len(posts) != 1 {
		t.Fatalf("before the draft was sent: %+v", posts)
	}
	h.Posts()[0].OnSent([]int64{100}, false)
	posts := h.Posts()
	if len(posts) != 2 || posts[1].Edit != 100 || posts[1].Text != "Draft ~~one~~ two" {
		t.Fatalf("after the draft: %+v", posts)
	}
	posts[1].OnSent([]int64{100}, false)
	if posts = h.Posts(); len(posts) != 3 || posts[2].Edit != 0 || posts[2].Text != "Next line" {
		t.Fatalf("after the edit: %+v", posts)
	}
	posts[2].OnSent([]int64{101}, false)

	// Posts merged in one message: an edit of one keeps the others' text.
	a.apply(ext.Op{ID: "p3", Op: "post", Chat: chat, Text: "First"})
	a.apply(ext.Op{ID: "p4", Op: "post", Chat: chat, Text: "Second"})
	a.apply(ext.Op{ID: "p5", Op: "post", Chat: chat, Text: "Third"})
	posts = h.Posts()
	posts[3].OnSent([]int64{102}, false)
	posts = h.Posts()
	if len(posts) != 5 || posts[4].Text != "Second\n\nThird" {
		t.Fatalf("merged: %+v", posts)
	}
	posts[4].OnSent([]int64{103}, false)
	a.apply(ext.Op{ID: "e2", Op: "edit", Chat: chat, Post: "p5", Text: "~~Third~~ Fourth"})
	if posts = h.Posts(); len(posts) != 6 || posts[5].Edit != 103 || posts[5].Text != "Second\n\n~~Third~~ Fourth" {
		t.Fatalf("merged edit: %+v", posts[5])
	}
}

// An edit that can't be made is dropped, never sent as a new message,
// and its report says why; one made is reported as sent.
func TestEditOpRefused(t *testing.T) {
	c := &pressConn{result: `{"content":[]}`}
	a, calls := reportAddon(t, c)
	h := a.host.(*featuretest.Host)
	h.Bot.Caps = feature.Caps{Edit: true, EditLimit: 2, Text: 40}
	a.lease(inA)
	chat := a.chatID(inA)
	if why := a.apply(ext.Op{ID: "d1", Op: "post", Chat: chat, Text: "Draft"}); why != "" {
		t.Fatal(why)
	}
	h.Posts()[0].OnSent([]int64{100}, false)
	if why := a.apply(ext.Op{ID: "pic", Op: "post", Chat: chat, Text: "A picture", Images: []ext.Image{{Data: tinyPNG(), MimeType: "image/png"}}}); why != "" {
		t.Fatal(why)
	}
	h.Posts()[1].OnSent([]int64{101}, false)

	// Refused before it is queued: an unknown post, another chat's, one
	// with a picture, an empty edit; and a report tool not for the bot
	// alone drops it with no report.
	for _, o := range []ext.Op{
		{ID: "x1", Post: "nope", Chat: chat, Text: "hi", Report: "press"},
		{ID: "x5", Post: "pic", Chat: chat, Text: "hi"},
		{ID: "x2", Post: "d1", Chat: a.chatID(inB), Text: "hi"},
		{ID: "x3", Post: "d1", Chat: chat, Text: "  "},
		{ID: "x4", Post: "d1", Chat: chat, Text: "hi", Report: "both"},
	} {
		o.Op = "edit"
		if why := a.apply(o); why == "" || len(h.Posts()) != 2 {
			t.Errorf("%s: %q, %d posts", o.ID, why, len(h.Posts()))
		}
	}
	eventually(t, "the refusal's report", func() bool { return len(calls()) == 1 })
	if r, _ := reported(t, calls()[0]); r != (ext.Report{Op: "x1", Chat: chat, Reason: ext.ReportRefused}) {
		t.Errorf("report %+v", r)
	}

	// Refused in its turn: too long for one message, past the network's
	// limit of edits.
	for i, o := range []ext.Op{
		{ID: "y2", Post: "d1", Chat: chat, Text: strings.Repeat("x", 41), Report: "press"},
	} {
		o.Op = "edit"
		if why := a.apply(o); why != "" || len(h.Posts()) != 2 {
			t.Errorf("%s: %q, %d posts", o.ID, why, len(h.Posts()))
		}
		eventually(t, "its report", func() bool { return len(calls()) == 2+i })
		if r, _ := reported(t, calls()[1+i]); r != (ext.Report{Op: o.ID, Chat: chat, Reason: ext.ReportRefused}) {
			t.Errorf("%s: report %+v", o.ID, r)
		}
	}
	for i := range 2 {
		a.apply(ext.Op{ID: "ok" + string(rune('0'+i)), Op: "edit", Chat: chat, Post: "d1", Text: "Fine", Report: "press"})
		posts := h.Posts()
		posts[len(posts)-1].OnSent([]int64{100}, false)
	}
	eventually(t, "the edits' reports", func() bool { return len(calls()) == 4 })
	if r, _ := reported(t, calls()[3]); r != (ext.Report{Op: "ok1", Chat: chat, Sent: true}) {
		t.Errorf("report %+v", r)
	}
	a.apply(ext.Op{ID: "z1", Op: "edit", Chat: chat, Post: "d1", Text: "Third", Report: "press"})
	eventually(t, "the third's report", func() bool { return len(calls()) == 5 })
	if r, _ := reported(t, calls()[4]); r != (ext.Report{Op: "z1", Chat: chat, Reason: ext.ReportRefused}) || len(h.Posts()) != 4 {
		t.Errorf("report %+v, %d posts", r, len(h.Posts()))
	}

	// Past the network's window, or the bot's memory of the text.
	h.Bot.Caps = feature.Caps{Edit: true, EditWindow: time.Minute}
	if why := a.apply(ext.Op{ID: "d2", Op: "post", Chat: chat, Text: "Draft"}); why != "" {
		t.Fatal(why)
	}
	h.Posts()[4].OnSent([]int64{200}, false)
	start := time.Now()
	a.now = func() time.Time { return start.Add(2 * time.Minute) }
	a.lease(inA)
	a.apply(ext.Op{ID: "z2", Op: "edit", Chat: chat, Post: "d2", Text: "Late"})
	if len(h.Posts()) != 5 {
		t.Errorf("an edit past the window was made: %+v", h.Posts()[len(h.Posts())-1])
	}

	// The network refused it: reported failed.
	a.now = time.Now
	h.Bot.Caps = editCaps
	if why := a.apply(ext.Op{ID: "d3", Op: "post", Chat: chat, Text: "Draft"}); why != "" {
		t.Fatal(why)
	}
	h.Posts()[5].OnSent([]int64{300}, false)
	n := len(calls())
	a.apply(ext.Op{ID: "f1", Op: "edit", Chat: chat, Post: "d3", Text: "Lost", Report: "press"})
	h.Posts()[6].OnSent(nil, false)
	eventually(t, "the failure's report", func() bool { return len(calls()) == n+1 })
	if r, _ := reported(t, calls()[n]); r != (ext.Report{Op: "f1", Chat: chat, Reason: ext.ReportFailed}) {
		t.Errorf("report %+v", r)
	}

	// A network that can't edit.
	h.Bot.Caps = feature.Caps{}
	a.apply(ext.Op{ID: "f2", Op: "edit", Chat: chat, Post: "d3", Text: "No"})
	if len(h.Posts()) != 7 {
		t.Error("an edit made where the network can't")
	}
}

// An edit of a post dropped, and waiting to be posted again, waits for it,
// whether read before or after it was dropped; one the network couldn't be
// reached for is made later, and one it refused isn't.
func TestEditOpHeld(t *testing.T) {
	for _, early := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			a, h, chat := editAddon(editCaps)
			a.apply(ext.Op{ID: "d1", Op: "post", Chat: chat, Text: "Draft"})
			edit := func() {
				if why := a.apply(ext.Op{ID: "e1", Op: "edit", Chat: chat, Post: "d1", Text: "Final"}); why != "" {
					t.Fatal(why)
				}
			}
			if early {
				edit()
			}
			h.Posts()[0].OnSent(nil, true)
			if !early {
				edit()
			}
			if n := len(h.Posts()); n != 1 {
				t.Fatalf("early %v: %d posts", early, n)
			}
			time.Sleep(postRetry)
			synctest.Wait()
			h.Posts()[1].OnSent([]int64{100}, false)
			if posts := h.Posts(); len(posts) != 3 || posts[2].Edit != 100 || posts[2].Text != "Final" {
				t.Fatalf("early %v: posts %+v", early, posts)
			}
			p := h.Posts()[2]
			p.Failed(feature.Down)
			p.OnSent(nil, false)
			time.Sleep(postRetry)
			synctest.Wait()
			if posts := h.Posts(); len(posts) != 4 || posts[3].Edit != 100 || posts[3].Text != "Final" || a.done["e1"] {
				t.Fatalf("early %v: not edited again: %d posts", early, len(posts))
			}
			h.Posts()[3].OnSent(nil, false)
			time.Sleep(time.Minute)
			synctest.Wait()
			if len(h.Posts()) != 4 || !a.done["e1"] || len(a.waiting) != 0 {
				t.Fatalf("early %v: a refused edit made again: %d posts", early, len(h.Posts()))
			}
		})
	}
}

// An edit whose chat's lease ends while it waits to be made again is
// reported as failed.
func TestEditReportGivenUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, h, chat := editAddon(editCaps)
		a.only = map[string]bool{"tell": true}
		a.apply(ext.Op{ID: "d1", Op: "post", Chat: chat, Text: "Draft"})
		h.Posts()[0].OnSent([]int64{100}, false)
		a.apply(ext.Op{ID: "e1", Op: "edit", Chat: chat, Post: "d1", Text: "Final", Report: "tell"})
		p := h.Posts()[1]
		p.Failed(feature.Down)
		p.OnSent(nil, false)
		if n := len(a.matches); n != 0 {
			t.Fatalf("%d reports while it waits", n)
		}
		a.mu.Lock()
		delete(a.leases, chat)
		a.mu.Unlock()
		time.Sleep(postRetry)
		synctest.Wait()
		if len(a.matches) != 1 || !a.done["e1"] {
			t.Fatalf("%d reports", len(a.matches))
		}
		if r := (<-a.matches).report; r == nil || r.Op != "e1" || r.Sent || r.Reason != ext.ReportFailed {
			t.Fatalf("report %+v", r)
		}
	})
}

// The bot offers edits in initialize, and each context says what its
// chat's network can edit and show.
func TestEditCapabilities(t *testing.T) {
	for _, c := range []struct {
		self botInfo
		want bool
	}{
		{botInfo{version: "v", network: "signal", addon: true, edit: true}, true},
		{botInfo{version: "v", network: "signal", edit: true}, false},
		{botInfo{version: "v", network: "signal", addon: true}, false},
	} {
		ic := &initConn{}
		if _, err := initialize(context.Background(), ic, c.self); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(ic.params, `"edits":true`); got != c.want {
			t.Errorf("%+v: %s", c.self, ic.params)
		}
	}

	a, h, _ := editAddon(feature.Caps{Edit: true, EditLimit: 10, EditWindow: 48 * time.Hour, Styles: []string{feature.StyleBold, feature.StyleStrike}})
	got := a.context(said(inA, "alice-id", 1, "hi"), time.Unix(1, 0))
	if !got.Edit || got.EditLimit != 10 || got.EditWindow != int64(editLife.Seconds()) || strings.Join(got.Styles, ",") != "bold,strike" {
		t.Errorf("context %+v", got)
	}
	h.Bot.Caps = feature.Caps{EditLimit: 10}
	if got := a.context(said(inA, "alice-id", 1, "hi"), time.Unix(1, 0)); got.Edit || got.EditLimit != 0 || got.EditWindow != 0 || got.Styles != nil {
		t.Errorf("no edits: context %+v", got)
	}
}
