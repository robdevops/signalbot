package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/feature/featuretest"
)

// dmAddon is buttonAddon with dm_from_groups, allowed to post, on a
// network with a DM link where the bot may DM those reach allows.
func dmAddon(c conn, reach func(feature.Chat) bool) (*addon, *featuretest.Host) {
	a, h := buttonAddon(c, true)
	a.cfg.Post, a.cfg.DMFromGroups = true, true
	h.Bot.Network = "telegram"
	h.Nets = func(feature.Chat) feature.Net {
		return feature.Net{Name: "telegram", Caps: feature.Caps{Buttons: true}, DMLink: "https://t.me/botty_bot"}
	}
	h.Reach = reach
	return a, h
}

// lastContext is the context of c's last call.
func lastContext(t *testing.T, c *pressConn) ext.Context {
	t.Helper()
	var cc ext.Context
	b, _ := json.Marshal(c.last()["_meta"].(map[string]any)[ext.KeyContext])
	if err := json.Unmarshal(b, &cc); err != nil {
		t.Fatal(err)
	}
	return cc
}

// A group command's context carries the sender's DM, leased, where the bot
// may DM them, and the network's DM link either way; a DM's, a delivered
// message's, and one without the permission carry neither.
func TestDirectDM(t *testing.T) {
	ctx := context.Background()
	cmd := chatCommand{Tool: "cmd", Direct: true}
	c := &pressConn{result: `{"content":[]}`}
	aliceDM := feature.Chat{User: "alice-id"}

	a, h := dmAddon(c, func(chat feature.Chat) bool { return chat == aliceDM })
	a.direct(ctx, in(inA, "/story"), "story", cmd, "")
	cc := lastContext(t, c)
	if cc.DM != a.chatID(aliceDM) || cc.DMLink != "https://t.me/botty_bot" || cc.Chat != a.chatID(inA) {
		t.Fatalf("context %+v", cc)
	}
	// The handle is the DM's chat, as the addon sees it when Alice writes there.
	if got := a.context(in(aliceDM, "hi"), a.now()).Chat; got != cc.DM {
		t.Errorf("the DM's chat %s, the handle %s", got, cc.DM)
	}
	if why := a.apply(ext.Op{ID: "p1", Op: "post", Chat: cc.DM, Text: "Chapter one."}); why != "" {
		t.Fatalf("a post to the DM: %s", why)
	}
	if p := h.Posts(); len(p) != 1 || p[0].Chat != aliceDM {
		t.Fatalf("posts %+v", p)
	}

	// Bob may not DM the bot: no handle, the link still there, and no lease.
	bob := in(inA, "/story")
	bob.Sender = "bob-id"
	a.direct(ctx, bob, "story", cmd, "")
	if cc := lastContext(t, c); cc.DM != "" || cc.DMLink == "" {
		t.Fatalf("context %+v", cc)
	}
	if why := a.apply(ext.Op{ID: "p2", Op: "post", Chat: a.chatID(feature.Chat{User: "bob-id"}), Text: "Hi."}); why != "for a chat without a lease" {
		t.Fatalf("a post to Bob's DM: %q", why)
	}

	// In a DM, or for a message a schedule delivered: neither.
	a.direct(ctx, in(aliceDM, "/story"), "story", cmd, "")
	if cc := lastContext(t, c); cc.DM != "" || cc.DMLink != "" {
		t.Errorf("in a DM: %+v", cc)
	}
	sched := in(inA, "/story")
	sched.Delivered = true
	a.direct(ctx, sched, "story", cmd, "")
	if cc := lastContext(t, c); cc.DM != "" || cc.DMLink != "" {
		t.Errorf("delivered: %+v", cc)
	}

	// Without the permission: neither, and the network isn't asked.
	b, bh := dmAddon(c, nil)
	b.cfg.DMFromGroups = false
	b.direct(ctx, in(inA, "/story"), "story", cmd, "")
	if cc := lastContext(t, c); cc.DM != "" || cc.DMLink != "" || bh.Reached() != 0 {
		t.Errorf("without the permission: %+v, asked %d", cc, bh.Reached())
	}
	if strings.Contains(c.last()["_meta"].(map[string]any)[ext.KeyContext].(map[string]any)["chat"].(string), "alice") {
		t.Error("a raw ID in the context")
	}
}

// A press in a group carries the presser's DM.
func TestPressDM(t *testing.T) {
	c := &pressConn{result: lobby("press", startRow...)}
	a, h := dmAddon(c, nil)
	h.OnPress(a.press)
	act := a.direct(context.Background(), in(inA, "/geo"), "geo", chatCommand{Tool: "cmd", Direct: true}, "")
	act.OnSent([]int64{100}, false)
	c.mu.Lock()
	c.result = `{"content":[]}`
	c.mu.Unlock()
	if _, ok := h.Press(context.Background(), feature.Press{Chat: inA, By: feature.Person{ID: "bob-id", Name: "Bob"}, Sent: 100, Data: "start:g1"}); !ok {
		t.Fatal("press not taken")
	}
	if cc := lastContext(t, c); cc.DM != a.chatID(feature.Chat{User: "bob-id"}) || cc.DMLink == "" {
		t.Fatalf("context %+v", cc)
	}
}

// initialize offers dmFromGroups only to an addon with the permission.
func TestInitializeDMFromGroups(t *testing.T) {
	for _, c := range []struct {
		self botInfo
		want bool
	}{
		{botInfo{version: "v", network: "telegram", addon: true, dmFromGroups: true}, true},
		{botInfo{version: "v", network: "telegram", addon: true}, false},
	} {
		ic := &initConn{}
		if _, err := initialize(context.Background(), ic, c.self); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(ic.params, `"dmFromGroups":true`); got != c.want {
			t.Errorf("%+v: %s", c.self, ic.params)
		}
	}
}
