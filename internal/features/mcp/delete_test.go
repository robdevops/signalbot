package mcp

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
)

var deleteCaps = feature.Caps{Delete: true, Keyboard: true}

// A delete op deletes a post's message, once the posts read before it have
// gone, and lets those read after it go.
func TestDeleteOp(t *testing.T) {
	a, h, chat := editAddon(deleteCaps)
	for _, o := range []ext.Op{
		{ID: "k1", Op: "post", Chat: chat, Text: "Tea or coffee?", Keyboard: []string{"Tea"}},
		{ID: "k2", Op: "post", Chat: chat, Text: "Bob waves.", Keyboard: []string{"Wave"}},
		{ID: "x1", Op: "delete", Chat: chat, Post: "k1"},
		{ID: "p3", Op: "post", Chat: chat, Text: "Bye."},
	} {
		if why := a.apply(o); why != "" {
			t.Fatalf("%s: %s", o.ID, why)
		}
	}
	h.Posts()[0].OnSent([]int64{100}, false)
	if got := h.Deleted(); len(got) != 0 {
		t.Fatalf("deleted %v before the next keyboard", got)
	}
	h.Posts()[1].OnSent([]int64{101}, false)
	eventually(t, "the post after the delete", func() bool { return len(h.Posts()) == 3 })
	if got := h.Deleted(); !slices.Equal(got, []int64{100}) {
		t.Fatalf("deleted %v", got)
	}
	// Gone: neither again, nor by another op.
	if a.apply(ext.Op{ID: "x1", Op: "delete", Chat: chat, Post: "k1"}); len(h.Deleted()) != 1 {
		t.Error("deleted twice")
	}
	if why := a.apply(ext.Op{ID: "x2", Op: "delete", Chat: chat, Post: "k1"}); why != "deletes of an unknown post" {
		t.Errorf("%q", why)
	}
}

// A delete is refused of what isn't the addon's own message alone, and
// where the network can't.
func TestDeleteOpRefused(t *testing.T) {
	a, h, chat := editAddon(deleteCaps)
	a.apply(ext.Op{ID: "p1", Op: "post", Chat: chat, Text: "One."})
	a.apply(ext.Op{ID: "p2", Op: "post", Chat: chat, Text: "Two."})
	a.apply(ext.Op{ID: "p3", Op: "post", Chat: chat, Text: "Three."}) // merged with Two.
	h.Posts()[0].OnSent([]int64{100, 101}, false)                     // split
	h.Posts()[1].OnSent([]int64{102}, false)
	for _, id := range []string{"p1", "p2", "p3"} {
		a.apply(ext.Op{ID: "x" + id, Op: "delete", Chat: chat, Post: id})
	}
	if got := h.Deleted(); len(h.Posts()) != 2 || len(got) != 0 {
		t.Errorf("%d posts, deleted %v", len(h.Posts()), got)
	}
	for why, o := range map[string]ext.Op{
		"for a chat without a lease": {ID: "y1", Op: "delete", Chat: "c_other", Post: "p1"},
		"malformed deletes":          {ID: "y2", Op: "delete", Chat: chat},
		"deletes of an unknown post": {ID: "y3", Op: "delete", Chat: chat, Post: "p9"},
	} {
		if got := a.apply(o); got != why {
			t.Errorf("%s: %q, want %q", o.ID, got, why)
		}
	}
	h.Bot.Caps = feature.Caps{}
	if got := a.apply(ext.Op{ID: "y4", Op: "delete", Chat: chat, Post: "p1"}); got != "deletes where the network can't" {
		t.Errorf("%q", got)
	}
	a.cfg.Post = false
	if got := a.apply(ext.Op{ID: "y5", Op: "delete", Chat: chat, Post: "p1"}); got != "deletes not allowed: they need post" {
		t.Errorf("%q", got)
	}
}

// A delete of a post dropped, and waiting to be posted again, waits for it,
// whether read before or after it was dropped.
func TestDeleteOpHeld(t *testing.T) {
	for _, early := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			a, h, chat := editAddon(deleteCaps)
			a.apply(ext.Op{ID: "p1", Op: "post", Chat: chat, Text: "One."})
			del := func() { a.apply(ext.Op{ID: "x1", Op: "delete", Chat: chat, Post: "p1"}) }
			if early {
				del()
			}
			h.Posts()[0].OnSent(nil, true)
			if !early {
				del()
			}
			if len(h.Deleted()) != 0 || a.done["x1"] {
				t.Fatalf("early %v: deleted %v", early, h.Deleted())
			}
			time.Sleep(postRetry)
			synctest.Wait()
			h.Posts()[1].OnSent([]int64{100}, false)
			synctest.Wait()
			if !slices.Equal(h.Deleted(), []int64{100}) || !a.done["x1"] {
				t.Fatalf("early %v: deleted %v", early, h.Deleted())
			}
		})
	}
}

// The bot offers deletes to an addon where a network of its can.
func TestDeleteCapability(t *testing.T) {
	for _, self := range []botInfo{{addon: true, deletes: true}, {deletes: true}, {addon: true}} {
		ic := &initConn{}
		if _, err := initialize(context.Background(), ic, self); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(ic.params, `"deletes":true`); got != (self.addon && self.deletes) {
			t.Errorf("%+v: %s", self, ic.params)
		}
	}
}
