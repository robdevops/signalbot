package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/feature/featuretest"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// clock is a test's settable time.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// passAddon is dmAddon, its chats listing group A by ID, on a network
// whose DM gate lets no one DM the bot, on a clock of its own.
func passAddon(c conn) (*addon, *featuretest.Host, *clock) {
	a, h := dmAddon(c, func(chat feature.Chat) bool { return chat.GroupID != "" })
	a.cfg.Chats = []string{groupA}
	clk := &clock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	a.now = clk.now
	return a, h, clk
}

var (
	aliceDM = feature.Chat{User: "alice-id"}
	bobDM   = feature.Chat{User: "bob-id"}
)

var storyCmd = chatCommand{Tool: "cmd", Direct: true}

// A direct command or press in a group the addon block's chats lists by
// ID (a topic of it too) gives a sender the DM gate refuses a DM pass for
// the addon: dm in the context, and the lease on their DM marked with the
// group. Someone the gate allows gets dm and no pass; a group "all" lets
// in, a sender who can't hold one, and a delivered message give neither.
func TestDMPassGiven(t *testing.T) {
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	ctx := context.Background()
	c := &pressConn{result: `{"content":[]}`}
	a, _, _ := passAddon(c)
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	if cc := lastContext(t, c); cc.DM != a.chatID(aliceDM) || cc.DMLink == "" {
		t.Fatalf("context %+v", cc)
	}
	if !a.passHeld(aliceDM) || a.leases[a.chatID(aliceDM)].Pass != a.chatID(inA) {
		t.Fatalf("lease %+v", a.leases[a.chatID(aliceDM)])
	}
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "") // renewed: not logged again
	if n := strings.Count(log.String(), "MCP server game: a DM pass given, for 24h\n"); n != 1 || strings.Contains(log.String(), "alice") {
		t.Fatalf("log %q", log.String())
	}

	topic := said(feature.Chat{GroupID: groupA + "/7"}, "bob-id", 5, "/story")
	topic.Addressed = true
	a.direct(ctx, topic, "story", storyCmd, "")
	if cc := lastContext(t, c); cc.DM != a.chatID(bobDM) || !a.passHeld(bobDM) {
		t.Fatalf("a topic's: %+v", cc)
	}

	// The gate allows them: dm, but no pass.
	b, bh, _ := passAddon(c)
	bh.Reach = nil
	b.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	if cc := lastContext(t, c); cc.DM != b.chatID(aliceDM) || b.passHeld(aliceDM) {
		t.Fatalf("an allowed sender: %+v, pass %v", cc, b.passHeld(aliceDM))
	}

	// "all": no pass, no dm.
	all, _, _ := passAddon(c)
	all.cfg.Chats = []string{"all"}
	all.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	if cc := lastContext(t, c); cc.DM != "" || all.passHeld(aliceDM) {
		t.Fatalf(`with "all": %+v`, cc)
	}

	// A sender who can't hold one: no dm.
	np, nh, _ := passAddon(c)
	nh.PassOK = func(feature.Chat) bool { return false }
	np.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	if cc := lastContext(t, c); cc.DM != "" || np.passHeld(aliceDM) {
		t.Fatalf("an unpassable sender: %+v", cc)
	}

	// Delivered: none.
	d, _, _ := passAddon(c)
	sched := in(inA, "/story")
	sched.Delivered = true
	d.direct(ctx, sched, "story", storyCmd, "")
	if cc := lastContext(t, c); cc.DM != "" || d.passHeld(aliceDM) {
		t.Fatalf("delivered: %+v", cc)
	}

	// A press in the listed group gives the presser one.
	pc := &pressConn{result: lobby("press", startRow...)}
	p, _, _ := passAddon(pc)
	act := p.direct(ctx, in(inA, "/geo"), "geo", storyCmd, "")
	act.OnSent([]int64{100}, false)
	pc.mu.Lock()
	pc.result = `{"content":[]}`
	pc.mu.Unlock()
	if _, ok := p.press(ctx, feature.Press{Chat: inA, By: feature.Person{ID: "bob-id", Name: "Bob"}, Sent: 100, Data: "start:g1"}); !ok {
		t.Fatal("press not taken")
	}
	if cc := lastContext(t, pc); cc.DM != p.chatID(bobDM) || !p.passHeld(bobDM) {
		t.Fatalf("a press's: %+v", cc)
	}
}

// passKeeper is two addons on one host, as Register runs them, with the DM
// pass registered: game, which gives passes and has /story (alias /s, with
// help) and /plainer, a command for the model; and other, with /other and
// dms, which gives none.
func passKeeper(t *testing.T, c conn) (a, b *addon, h *featuretest.Host, clk *clock) {
	t.Helper()
	a, h, clk = passAddon(c)
	b = newAddon("other", "Other", addonConfig{DMs: true, Chats: []string{groupA}, Post: true}, make([]byte, secretSize), c, map[string]bool{"cmd": true})
	b.host, b.now = h, clk.now
	h.Bot.CallsTools = true
	has := map[string]bool{"cmd": true}
	command(h, "game", "story", chatCommand{Tool: "cmd", Direct: true, Aliases: []string{"s"}, Help: "Play a story."}, nil, a, nil, has, feature.Markup{})
	command(h, "game", "plainer", chatCommand{Tool: "cmd"}, map[string]string{"cmd": "game__cmd"}, a, nil, has, feature.Markup{})
	command(h, "other", "other", chatCommand{Tool: "cmd", Direct: true}, nil, b, nil, has, feature.Markup{})
	k := &keeper{addons: []*addon{a, b}}
	if err := h.OnPassed(feature.PassHooks{Passed: k.passed, Message: k.passMessage, Press: k.passPress, Event: k.passEvent}); err != nil {
		t.Fatal(err)
	}
	h.OnEvent(k.event)
	return a, b, h, clk
}

// While a DM holds a pass, what its person sends there reaches only the
// addons holding one: their direct commands, aliases and help, their
// watches, buttons and reaction watches. Plain chat, a command for the
// model, and another addon's command are left untaken.
func TestDMPassRouting(t *testing.T) {
	ctx := context.Background()
	until := time.Date(2026, 1, 2, 5, 0, 0, 0, time.UTC).Format(time.RFC3339)
	c := &pressConn{result: `{"content":[{"type":"text","text":"Chapter one."}]}`}
	a, b, h, _ := passKeeper(t, c)
	a.cfg.Watch, a.cfg.watchMax = true, time.Hour
	b.cfg.Watch, b.cfg.watchMax = true, time.Hour
	if h.Passed(aliceDM) {
		t.Fatal("passed before any pass")
	}
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	if !h.Passed(aliceDM) || h.Passed(bobDM) || h.Passed(inA) {
		t.Fatal("Passed wrong")
	}
	for text, want := range map[string]string{"/story": "Chapter one.", "/S 2": "Chapter one.", "/story help": "Play a story.\n\n/story is also /s."} {
		if got := h.PassMessage(ctx, in(aliceDM, text)); got.Answer != want {
			t.Errorf("%s: %+v", text, got)
		}
	}
	for _, text := range []string{"/other", "/plainer go", "hello", "/start"} {
		if got := h.PassMessage(ctx, in(aliceDM, text)); !got.IsZero() {
			t.Errorf("%s taken: %+v", text, got)
		}
	}

	// A reply watch in the DM takes their messages, and a reaction watch
	// their reactions to the addon's messages there.
	if a.watch(ctx, in(aliceDM, "/story"), ext.Watch{ID: "w", Until: until, Tool: "cmd", Replies: true, Reactions: true}) == nil {
		t.Fatal("watch refused")
	}
	a.replied(aliceDM, []int64{300})
	if got := h.PassMessage(ctx, in(aliceDM, "open the door")); !got.Done {
		t.Errorf("a watch's message: %+v", got)
	}
	if !h.PassEvent(ctx, feature.Event{Chat: aliceDM, By: feature.Person{ID: "alice-id"}, Reaction: &feature.Reaction{Emoji: "👍", Bot: true, Sent: 300}}) {
		t.Error("a watch's reaction untaken")
	}
	if h.PassEvent(ctx, feature.Event{Chat: aliceDM, By: feature.Person{ID: "alice-id"}, Reaction: &feature.Reaction{Emoji: "👍", Bot: true, Sent: 999}}) {
		t.Error("a reaction to another message taken")
	}

	// A press under the addon's post in the DM is taken.
	a.keepPress(pressPost{Chat: aliceDM, Sent: 400, Tool: "cmd", Single: true})
	if _, ok := h.PassPress(ctx, feature.Press{Chat: aliceDM, By: feature.Person{ID: "alice-id"}, Sent: 400, Data: "x"}); !ok {
		t.Error("a press under its post untaken")
	}
	if _, ok := h.PassPress(ctx, feature.Press{Chat: aliceDM, By: feature.Person{ID: "alice-id"}, Sent: 401, Data: "x"}); ok {
		t.Error("a press under no post of its taken")
	}

	// Another addon, holding no pass there, gets none of it, even under
	// its own post or watch in that DM (leased, as if from before).
	b.lease(aliceDM)
	b.keepPress(pressPost{Chat: aliceDM, Sent: 500, Tool: "cmd", Single: true})
	if _, ok := h.PassPress(ctx, feature.Press{Chat: aliceDM, By: feature.Person{ID: "alice-id"}, Sent: 500, Data: "x"}); ok {
		t.Error("a press under another addon's post taken")
	}
	if b.watch(ctx, in(aliceDM, "/other"), ext.Watch{ID: "w", Until: until, Tool: "cmd", Replies: true, Reactions: true}) == nil {
		t.Fatal("another addon's watch refused")
	}
	b.replied(aliceDM, []int64{600})
	if h.PassEvent(ctx, feature.Event{Chat: aliceDM, By: feature.Person{ID: "alice-id"}, Reaction: &feature.Reaction{Emoji: "👍", Bot: true, Sent: 600}}) {
		t.Error("a reaction to another addon's message taken")
	}
	if got := h.PassMessage(ctx, in(aliceDM, "a reply")); !got.Done {
		t.Errorf("the holder's reply watch lost the message: %+v", got)
	}
}

// A pass lasts leaseLife from its person's last use of the addon: a group
// command, or a command, answer, press or reaction it takes in the DM.
// Once it lapses, renewing the lease doesn't bring it back.
func TestDMPassRenewed(t *testing.T) {
	ctx := context.Background()
	c := &pressConn{result: `{"content":[]}`}
	a, _, h, clk := passKeeper(t, c)
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	clk.add(23 * time.Hour)
	h.PassMessage(ctx, in(aliceDM, "/story")) // renews
	clk.add(23 * time.Hour)
	if !h.Passed(aliceDM) {
		t.Fatal("lapsed 46h after the grant, 23h after its last use")
	}
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "") // a group command renews too
	clk.add(24*time.Hour - time.Second)
	if !h.Passed(aliceDM) {
		t.Fatal("lapsed before 24h")
	}
	clk.add(2 * time.Second)
	if h.Passed(aliceDM) {
		t.Fatal("held past 24h with no use")
	}
	a.lease(aliceDM)
	if h.Passed(aliceDM) {
		t.Fatal("a lapsed pass came back")
	}
	if got := h.PassMessage(ctx, in(aliceDM, "/story")); !got.IsZero() {
		t.Fatalf("a lapsed pass's command taken: %+v", got)
	}
}

// The addon's posts and button edits to a DM holding its pass are marked
// Pass, so they reach someone the DM gate refuses; to anyone else's DM,
// not.
func TestDMPassPosts(t *testing.T) {
	ctx := context.Background()
	c := &pressConn{result: `{"content":[]}`}
	a, h, _ := passAddon(c)
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	a.lease(bobDM) // as the gate allows Bob
	for i, dm := range []feature.Chat{aliceDM, bobDM} {
		if why := a.apply(ext.Op{ID: "p" + string(rune('1'+i)), Op: "post", Chat: a.chatID(dm), Text: "Chapter one."}); why != "" {
			t.Fatal(why)
		}
	}
	ps := h.Posts()
	if len(ps) != 2 || !ps[0].Pass || ps[0].Chat != aliceDM || ps[1].Pass {
		t.Fatalf("posts %+v", ps)
	}
}

// A pass is saved with its lease, and taken up again after a restart
// while the addon block still has dm_from_groups and lists the group that
// gave it; otherwise the lease is, without the pass.
func TestDMPassSaved(t *testing.T) {
	ctx := context.Background()
	c := &pressConn{result: `{"content":[]}`}
	a, _, clk := passAddon(c)
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	s := a.state()
	b, _ := json.Marshal(s)
	if !strings.Contains(string(b), `"pass":"`+a.chatID(inA)+`"`) || strings.Contains(string(b), "alice-id\",\"pass") {
		t.Fatalf("saved %s", b)
	}
	var back addonState
	json.Unmarshal(b, &back)
	for _, tc := range []struct {
		name string
		edit func(*addonConfig)
		want bool
	}{
		{"unchanged", func(*addonConfig) {}, true},
		{"the group gone from chats", func(c *addonConfig) { c.Chats = []string{groupB} }, false},
		{`chats "all"`, func(c *addonConfig) { c.Chats = []string{"all"} }, false},
		{"dm_from_groups off", func(c *addonConfig) { c.DMFromGroups = false }, false},
	} {
		r, _, _ := passAddon(c)
		r.now = clk.now
		tc.edit(&r.cfg)
		r.restore(back)
		r.cfg.DMFromGroups = true // so passHeld reads the lease alone
		if got := r.passHeld(aliceDM); got != tc.want {
			t.Errorf("%s: held %v", tc.name, got)
		}
		if _, leased := r.leases[r.chatID(aliceDM)]; !leased {
			t.Errorf("%s: the lease was dropped", tc.name)
		}
	}
}

// End to end: an addon whose block lists a group by ID gives a pass for
// its group command, and in the DM only its direct commands run; one with
// chats "all" is warned of at startup.
func TestDMPassRegistered(t *testing.T) {
	block := `{"chats":["` + groupA + `"],"dms":true,"post":true,"dm_from_groups":true}`
	h, _ := startAddon(t, `{"mcpServers":{"game":`+addonServer("addon", block, direct)+`}}`, func(h *featuretest.Host) {
		h.Reach = func(chat feature.Chat) bool { return chat.GroupID != "" }
	})
	ctx := logx.With(context.Background(), logx.For("telegram"))
	h.Message(ctx, in(inA, "/play 3m"))
	if !h.Passed(aliceDM) {
		t.Fatal("no pass")
	}
	if got := h.PassMessage(ctx, in(aliceDM, "/play 3m")); got.Answer != "you said 3m\n@Alice plays" {
		t.Errorf("a direct command: %+v", got)
	}
	for _, text := range []string{"/both", "hello"} {
		if got := h.PassMessage(ctx, in(aliceDM, text)); !got.IsZero() {
			t.Errorf("%s taken: %+v", text, got)
		}
	}

	_, log := startAddon(t, `{"mcpServers":{"game":`+addonServer("addon", `{"chats":["all"],"dms":true,"post":true,"dm_from_groups":true}`, direct)+`}}`)
	if !strings.Contains(log.String(), `MCP server game: dm_from_groups with chats "all" gives no DM pass`) {
		t.Errorf("log %q", log.String())
	}
}

// Leaving the group that gave a pass (left, removed, kicked or banned, as
// the network reports it) takes the pass back, though the lease stays;
// leaving another group, or someone else leaving, doesn't.
func TestDMPassLeft(t *testing.T) {
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	ctx := context.Background()
	c := &pressConn{result: `{"content":[]}`}
	a, _, h, _ := passKeeper(t, c)
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	alice := feature.Person{ID: "alice-id", Name: "Alice"}
	bob := feature.Person{ID: "bob-id", Name: "Bob"}
	h.Event(ctx, feature.Event{Chat: inB, Members: &feature.Members{Left: []feature.Person{alice}}})
	h.Event(ctx, feature.Event{Chat: inA, Members: &feature.Members{Left: []feature.Person{bob}, Joined: []feature.Person{alice}}})
	if !h.Passed(aliceDM) {
		t.Fatal("a pass taken back for another group, or another person")
	}
	h.Event(ctx, feature.Event{Chat: inA, Members: &feature.Members{Left: []feature.Person{bob, alice}}})
	if h.Passed(aliceDM) {
		t.Fatal("a pass held after leaving the group that gave it")
	}
	if got := h.PassMessage(ctx, in(aliceDM, "/story")); !got.IsZero() {
		t.Fatalf("a taken-back pass's command taken: %+v", got)
	}
	a.mu.Lock()
	_, leased := a.leases[a.chatID(aliceDM)]
	a.mu.Unlock()
	if !leased {
		t.Error("the lease went with the pass")
	}
	if out := log.String(); !strings.Contains(out, "1 DM pass(es) taken back: left the group") || strings.Contains(out, "alice") {
		t.Errorf("logged %q", out)
	}
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "") // back in the group, a use gives it again
	if !h.Passed(aliceDM) {
		t.Fatal("no pass given again")
	}
}
