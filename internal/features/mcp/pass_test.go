package mcp

import (
	"context"
	"encoding/json"
	"strconv"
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
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	clk := &clock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	a.now = clk.now
	return a, h, clk
}

var (
	aliceDM = feature.Chat{User: "alice-id"}
	bobDM   = feature.Chat{User: "bob-id"}
)

var storyCmd = chatCommand{Tool: "cmd", Direct: true}

// take has a, which offered a DM pass on dm (or holds one), post there,
// and the post sent, as an addon going on in someone's DM does.
func take(t *testing.T, a *addon, h *featuretest.Host, dm feature.Chat) {
	t.Helper()
	n := len(h.Posts())
	if why := a.apply(ext.Op{ID: "dm" + strconv.Itoa(n), Op: "post", Chat: a.chatID(dm), Text: "Chapter one."}); why != "" {
		t.Fatalf("a post to the DM: %s", why)
	}
	ps := h.Posts()
	if len(ps) != n+1 || ps[n].Chat != dm || !ps[n].Pass {
		t.Fatalf("posts %+v", ps)
	}
	ps[n].OnSent([]int64{int64(900 + n)}, false)
}

// stateJSON is the addon's state as mcp.json keeps it.
func stateJSON(a *addon) string {
	b, _ := json.Marshal(a.state())
	return string(b)
}

// A direct command or press in a group the addon block's chats lists by
// ID (a topic of it too) offers a sender the DM gate refuses a DM pass for
// the addon: dm in the context, and nothing kept, until the addon's post
// to that DM is sent: then the lease on their DM, marked with the group,
// is the pass. Someone the gate allows gets dm and no pass; a group "all"
// lets in, a sender who can't hold one, and a delivered message give
// neither.
func TestDMPassGiven(t *testing.T) {
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	ctx := context.Background()
	c := &pressConn{result: `{"content":[]}`}
	a, h, _ := passAddon(c)
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	if cc := lastContext(t, c); cc.DM != a.chatID(aliceDM) || cc.DMLink == "" {
		t.Fatalf("context %+v", cc)
	}
	if a.passHeld(aliceDM) || h.Passed(aliceDM) || strings.Contains(stateJSON(a), "alice") || strings.Contains(log.String(), "DM pass") {
		t.Fatalf("a pass before the DM was used: saved %s, log %q", stateJSON(a), log.String())
	}
	take(t, a, h, aliceDM)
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
	if cc := lastContext(t, c); cc.DM != a.chatID(bobDM) {
		t.Fatalf("a topic's: %+v", cc)
	}
	take(t, a, h, bobDM)
	if !a.passHeld(bobDM) {
		t.Fatal("no pass from a topic")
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
	if cc := lastContext(t, c); cc.DM != "" || all.offering(aliceDM) {
		t.Fatalf(`with "all": %+v`, cc)
	}

	// A sender who can't hold one: no dm.
	np, nh, _ := passAddon(c)
	nh.PassOK = func(feature.Chat) bool { return false }
	np.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	if cc := lastContext(t, c); cc.DM != "" || np.offering(aliceDM) {
		t.Fatalf("an unpassable sender: %+v", cc)
	}

	// Delivered: none.
	d, _, _ := passAddon(c)
	sched := in(inA, "/story")
	sched.Delivered = true
	d.direct(ctx, sched, "story", storyCmd, "")
	if cc := lastContext(t, c); cc.DM != "" || d.offering(aliceDM) {
		t.Fatalf("delivered: %+v", cc)
	}

	// A press in the listed group offers the presser one.
	pc := &pressConn{result: lobby("press", startRow...)}
	p, ph, _ := passAddon(pc)
	act := p.direct(ctx, in(inA, "/geo"), "geo", storyCmd, "")
	act.OnSent([]int64{100}, false)
	pc.mu.Lock()
	pc.result = `{"content":[]}`
	pc.mu.Unlock()
	if _, ok := p.press(ctx, feature.Press{Chat: inA, By: feature.Person{ID: "bob-id", Name: "Bob"}, Sent: 100, Data: "start:g1"}); !ok {
		t.Fatal("press not taken")
	}
	if cc := lastContext(t, pc); cc.DM != p.chatID(bobDM) || p.passHeld(bobDM) {
		t.Fatalf("a press's: %+v", cc)
	}
	take(t, p, ph, bobDM)
	if !p.passHeld(bobDM) {
		t.Fatal("no pass from a press")
	}
}

// A use that never touches the DM gives no pass and keeps nothing: once
// passGrace has passed after the call, the offer is gone, unlogged, and a
// post to that DM is refused. Nor does a post there that fails, with no
// report or a report whose answer doesn't say the link was offered, or a
// post refused before it was tried. A failed one whose report's answer
// says so gives it.
func TestDMPassNotTaken(t *testing.T) {
	defer func(g time.Duration) { passGrace = g }(passGrace)
	passGrace = 30 * time.Millisecond
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	ctx := context.Background()
	c := &pressConn{result: `{"content":[]}`}
	a, h, _ := passAddon(c)
	k := &keeper{addons: []*addon{a}}
	if err := h.OnPassed(feature.PassHooks{Passed: k.passed, Sends: k.sends}); err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { a.work(run); close(done) }()
	t.Cleanup(func() { stop(); <-done })

	// Unused: forgotten after the grace.
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	if !h.PassSends(aliceDM) || h.Passed(aliceDM) {
		t.Fatal("an offer should let a post through, and nothing in")
	}
	eventually(t, "the offer forgotten", func() bool { return !a.offering(aliceDM) })
	if why := a.apply(ext.Op{ID: "late", Op: "post", Chat: a.chatID(aliceDM), Text: "Too late."}); why != "for a chat without a lease" {
		t.Fatalf("a post after the grace: %q", why)
	}
	if h.PassSends(aliceDM) || a.passHeld(aliceDM) || strings.Contains(stateJSON(a), "alice") || strings.Contains(stateJSON(a), `"pass"`) {
		t.Fatalf("kept: %s", stateJSON(a))
	}

	// Failed, with no report: no pass.
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	if why := a.apply(ext.Op{ID: "f1", Op: "post", Chat: a.chatID(aliceDM), Text: "Chapter one."}); why != "" {
		t.Fatal(why)
	}
	a.mu.Lock()
	a.trouble[a.chatID(aliceDM)] = trouble{refused: maxPostTries} // its last try
	a.mu.Unlock()
	ps := h.Posts()
	ps[len(ps)-1].OnSent(nil, true)
	eventually(t, "the offer forgotten", func() bool { return !a.offering(aliceDM) })
	if a.passHeld(aliceDM) {
		t.Fatal("a failed post gave a pass")
	}

	// Failed, reported, the answer without linkOffered: no pass.
	report := func(id string, linkOffered bool) {
		t.Helper()
		res, _ := json.Marshal(ext.Result{Content: []ext.Content{}, Meta: &ext.ResultMeta{LinkOffered: linkOffered}})
		c.mu.Lock()
		c.result = `{"content":[]}`
		c.mu.Unlock()
		a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
		c.mu.Lock()
		c.result = string(res)
		c.mu.Unlock()
		if why := a.apply(ext.Op{ID: id, Op: "post", Chat: a.chatID(aliceDM), Text: "Chapter one.", Report: "press"}); why != "" {
			t.Fatal(why)
		}
		ps := h.Posts()
		ps[len(ps)-1].OnSent(nil, true)
		eventually(t, "the report answered and the offer done", func() bool { return !a.offering(aliceDM) || a.passHeld(aliceDM) })
	}
	report("f2", false)
	if a.passHeld(aliceDM) {
		t.Fatal("a report without linkOffered gave a pass")
	}

	// Refused before it was tried (over the rate): its report's
	// linkOffered gives nothing.
	a.posts = newLimiter(rateConfig{PerMinute: 1, Burst: 1})
	a.posts.allow(aliceDM.Key(), a.now())
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	res, _ := json.Marshal(ext.Result{Content: []ext.Content{}, Meta: &ext.ResultMeta{LinkOffered: true}})
	c.mu.Lock()
	c.result = string(res)
	c.mu.Unlock()
	if why := a.apply(ext.Op{ID: "r1", Op: "post", Chat: a.chatID(aliceDM), Text: "Chapter one.", Report: "press"}); why != "posts over the rate limit" {
		t.Fatalf("over the rate: %q", why)
	}
	eventually(t, "the offer forgotten", func() bool { return !a.offering(aliceDM) })
	if a.passHeld(aliceDM) || strings.Contains(stateJSON(a), `"pass"`) || strings.Contains(log.String(), "DM pass given") {
		t.Fatalf("a refused post gave a pass: %s", stateJSON(a))
	}
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})

	// Failed, and the report's answer says the link was offered: given.
	report("f3", true)
	if !a.passHeld(aliceDM) || !strings.Contains(stateJSON(a), `"pass":"`+a.chatID(inA)+`"`) || !strings.Contains(log.String(), "MCP server game: a DM pass given, for 24h") {
		t.Fatalf("no pass for a link offered: %s", stateJSON(a))
	}
	if strings.Contains(log.String(), "alice") {
		t.Errorf("logged %q", log.String())
	}
}

// Leaving the group before the addon uses the DM: the offer is gone, and
// its post's sending gives nothing.
func TestDMPassOfferLeft(t *testing.T) {
	ctx := context.Background()
	c := &pressConn{result: `{"content":[]}`}
	a, _, h, _ := passKeeper(t, c)
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	if why := a.apply(ext.Op{ID: "p1", Op: "post", Chat: a.chatID(aliceDM), Text: "Chapter one."}); why != "" {
		t.Fatal(why)
	}
	h.Event(ctx, feature.Event{Chat: inA, Members: &feature.Members{Left: []feature.Person{{ID: "alice-id", Name: "Alice"}}}})
	ps := h.Posts()
	ps[len(ps)-1].OnSent([]int64{5}, false)
	if a.passHeld(aliceDM) || h.Passed(aliceDM) {
		t.Fatal("a pass given after its person left")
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
	command(h, "game", "", "story", chatCommand{Tool: "cmd", Direct: true, Aliases: []string{"s"}, Help: "Play a story."}, nil, a, nil, has, feature.Markup{}, nil)
	command(h, "game", "", "plainer", chatCommand{Tool: "cmd"}, map[string]string{"cmd": "game__cmd"}, a, nil, has, feature.Markup{}, nil)
	command(h, "other", "", "other", chatCommand{Tool: "cmd", Direct: true}, nil, b, nil, has, feature.Markup{}, nil)
	k := &keeper{addons: []*addon{a, b}}
	if err := h.OnPassed(feature.PassHooks{Passed: k.passed, Sends: k.sends, Message: k.passMessage, Press: k.passPress, Event: k.passEvent}); err != nil {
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
	take(t, a, h, aliceDM)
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
	take(t, a, h, aliceDM)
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
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	take(t, a, h, aliceDM)
	a.lease(bobDM) // as the gate allows Bob
	for i, dm := range []feature.Chat{aliceDM, bobDM} {
		if why := a.apply(ext.Op{ID: "p" + string(rune('1'+i)), Op: "post", Chat: a.chatID(dm), Text: "Chapter one."}); why != "" {
			t.Fatal(why)
		}
	}
	ps := h.Posts()[1:]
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
	a, h, clk := passAddon(c)
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	take(t, a, h, aliceDM)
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

// End to end: an addon whose block lists a group by ID offers a pass for
// its group command, given once its post to the DM is sent, or failed and
// its report's answer says it offered the DM link; in the DM only its
// direct commands run. One with chats "all" is warned of at startup.
func TestDMPassRegistered(t *testing.T) {
	block := `{"chats":["` + groupA + `"],"dms":true,"post":true,"dm_from_groups":true}`
	cmds := strings.TrimSuffix(direct, "}") + `,"story":{"tool":"dmplay","direct":true}}`
	h, _ := startAddon(t, `{"mcpServers":{"game":`+addonServer("addon", block, cmds)+`}}`, func(h *featuretest.Host) {
		h.Reach = func(chat feature.Chat) bool { return chat.GroupID != "" }
	})
	ctx := logx.With(context.Background(), logx.For("telegram"))
	toDM := func(dm feature.Chat, n int) feature.Post {
		t.Helper()
		var last feature.Post
		eventually(t, "the post to the DM", func() bool {
			m := 0
			for _, p := range h.Posts() {
				if p.Chat == dm {
					m, last = m+1, p
				}
			}
			return m == n
		})
		if !last.Pass || !h.PassSends(dm) {
			t.Fatalf("a post under an offer: %+v", last)
		}
		return last
	}

	h.Message(ctx, in(inA, "/play 3m"))
	if h.Passed(aliceDM) {
		t.Fatal("a pass for a use that never touched the DM")
	}
	h.Message(ctx, in(inA, "/story"))
	if h.Passed(aliceDM) {
		t.Fatal("a pass before the DM post went")
	}
	toDM(aliceDM, 1).OnSent([]int64{10}, false)
	if !h.Passed(aliceDM) {
		t.Fatal("no pass for a post sent")
	}
	if got := h.PassMessage(ctx, in(aliceDM, "/play 3m")); got.Answer != "you said 3m\n@Alice plays" {
		t.Errorf("a direct command: %+v", got)
	}
	for _, text := range []string{"/both", "hello"} {
		if got := h.PassMessage(ctx, in(aliceDM, text)); !got.IsZero() {
			t.Errorf("%s taken: %+v", text, got)
		}
	}

	// Bob's DM fails, and the addon offers him the link instead.
	bob := in(inA, "/story")
	bob.Sender, bob.Name = "bob-id", "Bob"
	h.Message(ctx, bob)
	toDM(bobDM, 1).OnSent(nil, true)
	eventually(t, "Bob's pass", func() bool { return h.Passed(bobDM) })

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
	take(t, a, h, aliceDM)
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
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "") // back in the group, a use offers it again
	if h.Passed(aliceDM) {
		t.Fatal("given again before the DM was used")
	}
	take(t, a, h, aliceDM)
	if !h.Passed(aliceDM) {
		t.Fatal("no pass given again")
	}
}

// A buttons op held for the first post to a DM a pass is offered in, while
// that post is being sent, is applied once it is sent, under the pass it
// gave: the edit is marked Pass, so the DM gate lets it through.
func TestDMPassHeldButtons(t *testing.T) {
	ctx := context.Background()
	c := &pressConn{result: `{"content":[]}`}
	a, h, _ := passAddon(c)
	a.direct(ctx, in(inA, "/story"), "story", storyCmd, "")
	dm := a.chatID(aliceDM)
	if why := a.apply(ext.Op{ID: "p1", Op: "post", Chat: dm, Text: "Chapter one.", Buttons: [][]ext.Button{startRow}, OnPress: "press"}); why != "" {
		t.Fatal(why)
	}
	done := [][]ext.Button{{{Label: "Read on", Data: "next"}}}
	if why := a.apply(ext.Op{ID: "b1", Op: "buttons", Chat: dm, Post: "p1", Buttons: done, Text: "Chapter one, edited."}); why != "" {
		t.Fatalf("buttons op: %s", why)
	}
	ps := h.Posts()
	if len(ps) != 1 {
		t.Fatalf("the buttons op wasn't held: posts %+v", ps)
	}
	ps[0].OnSent([]int64{900}, false)
	if !a.passHeld(aliceDM) {
		t.Fatal("no pass")
	}
	ps = h.Posts()
	if len(ps) != 2 || ps[1].Edit != 900 || ps[1].Text != "Chapter one, edited." || !ps[1].Pass {
		t.Fatalf("the held edit: %+v", ps[len(ps)-1])
	}
}

// An edit and a delete of the first post to a DM a pass is offered in, read
// while that post is being sent, are made once it is, under the pass it
// gave, though the offer closed meanwhile; if it never is, they are dropped.
func TestDMPassHeldEdits(t *testing.T) {
	for _, sent := range []bool{true, false} {
		c := &pressConn{result: `{"content":[]}`}
		a, h, _ := passAddon(c)
		h.Nets, h.Bot.Caps = nil, feature.Caps{Edit: true, Delete: true}
		done := a.offerPass(a.logFor(inA), aliceDM, a.chatID(inA))
		dm := a.chatID(aliceDM)
		op := func(o ext.Op) string { o.Chat = dm; return a.apply(o) }
		if why := op(ext.Op{ID: "p1", Op: "post", Text: "Draft", Report: "press"}); why != "" {
			t.Fatal(why)
		}
		done()
		a.mu.Lock()
		a.offers[dm].open = false // passGrace over
		a.mu.Unlock()
		for _, o := range []ext.Op{{ID: "e1", Op: "edit", Post: "p1", Text: "Final"}, {ID: "d1", Op: "delete", Post: "p1"}} {
			if why := op(o); why != "" {
				t.Fatalf("%s: %s", o.ID, why)
			}
		}
		if !sent {
			h.Posts()[0].OnSent(nil, true)
			if len(h.Posts()) != 1 || !a.done["e1"] || !a.done["d1"] {
				t.Fatalf("posts %+v, done %v", h.Posts(), a.done)
			}
			continue
		}
		h.Posts()[0].OnSent([]int64{900}, false)
		ps := h.Posts()
		if len(ps) != 2 || ps[1].Edit != 900 || ps[1].Text != "Final" || !ps[1].Pass {
			t.Fatalf("the held edit: %+v", ps[len(ps)-1])
		}
		ps[1].OnSent([]int64{900}, false)
		eventually(t, "the delete", func() bool { return len(h.Deleted()) == 1 })
	}
	// Without a post there being sent, an offer lets neither through.
	a, h, _ := passAddon(&pressConn{result: `{"content":[]}`})
	h.Nets, h.Bot.Caps = nil, feature.Caps{Edit: true, Delete: true}
	a.offerPass(a.logFor(inA), aliceDM, a.chatID(inA))
	for _, kind := range []string{"edit", "delete"} {
		if why := a.apply(ext.Op{ID: kind, Op: kind, Chat: a.chatID(aliceDM), Post: "p1", Text: "x"}); why != "for a chat without a lease" {
			t.Errorf("%s: %q", kind, why)
		}
	}
}

// A Discord or a Slack channel the addon block's chats lists by ID works
// as a listed group does: the addon is used there and in its threads (a
// Slack thread's GroupID is its channel's and more; a Discord thread's
// channel is what Host.Within says), a direct command there, or in such a
// thread, offers a DM pass that the listed channel gives, and the network
// reporting that someone left the channel takes it back. A thread whose
// channel isn't known, and another channel, give none and aren't the
// addon's.
func TestDMPassChannels(t *testing.T) {
	ctx := context.Background()
	const otherCh = "discord:223456789012345678"
	thread := feature.Chat{GroupID: "discord:323456789012345678"}
	stray := feature.Chat{GroupID: "discord:423456789012345678"}
	inDiscord, inSlack := feature.Chat{GroupID: discordCh}, feature.Chat{GroupID: slackCh}
	slackThread := feature.Chat{GroupID: slackCh + "/1700000000.000100"}
	c := &pressConn{result: `{"content":[]}`}
	a, b, h, _ := passKeeper(t, c)
	a.cfg.Chats, b.cfg.Chats = []string{discordCh, slackCh}, nil
	h.Nest = func(chat feature.Chat) string {
		if chat == thread {
			return discordCh
		}
		return ""
	}
	for chat, want := range map[feature.Chat]bool{inDiscord: true, thread: true, inSlack: true, slackThread: true,
		stray: false, {GroupID: otherCh}: false, {GroupID: "slack:C9999ABCDE"}: false} {
		if got := a.allows(chat); got != want {
			t.Errorf("allows(%s) = %v", chat.GroupID, got)
		}
		from, ok := a.listed(chat)
		switch {
		case ok != want:
			t.Errorf("listed(%s) = %v", chat.GroupID, ok)
		case ok && strings.HasPrefix(chat.GroupID, "discord:") && from != a.chatID(inDiscord), ok && strings.HasPrefix(chat.GroupID, "slack:") && from != a.chatID(inSlack):
			t.Errorf("listed(%s) names %s", chat.GroupID, from)
		}
	}

	// A command in a Discord thread of the listed channel: a pass, the
	// channel's.
	a.direct(ctx, in(thread, "/story"), "story", storyCmd, "")
	if cc := lastContext(t, c); cc.DM != a.chatID(aliceDM) {
		t.Fatalf("a thread's: %+v", cc)
	}
	take(t, a, h, aliceDM)
	if !h.Passed(aliceDM) || a.leases[a.chatID(aliceDM)].Pass != a.chatID(inDiscord) {
		t.Fatalf("lease %+v", a.leases[a.chatID(aliceDM)])
	}
	// A Slack thread's: Bob's, the Slack channel's.
	bob := in(slackThread, "/story")
	bob.Sender, bob.Name = "bob-id", "Bob"
	a.direct(ctx, bob, "story", storyCmd, "")
	take(t, a, h, bobDM)
	if !h.Passed(bobDM) || a.leases[a.chatID(bobDM)].Pass != a.chatID(inSlack) {
		t.Fatalf("lease %+v", a.leases[a.chatID(bobDM)])
	}
	if !a.keepPass(a.chatID(inSlack)) || !a.keepPass(a.chatID(inDiscord)) || a.keepPass(a.chatID(stray)) {
		t.Error("keepPass")
	}

	// A thread whose channel isn't known: neither the addon's nor a pass.
	a.direct(ctx, said(stray, "carol-id", 9, "/story"), "story", storyCmd, "")
	if a.offering(feature.Chat{User: "carol-id"}) {
		t.Error("an unknown thread offered a pass")
	}

	// Leaving: another channel, then each one that gave a pass.
	alice := feature.Person{ID: "alice-id"}
	bobP := feature.Person{ID: "bob-id"}
	h.Event(ctx, feature.Event{Chat: feature.Chat{GroupID: otherCh}, Members: &feature.Members{Left: []feature.Person{alice, bobP}}})
	h.Event(ctx, feature.Event{Chat: inSlack, Members: &feature.Members{Left: []feature.Person{alice}}})
	if !h.Passed(aliceDM) || !h.Passed(bobDM) {
		t.Fatal("a pass taken back for another channel, or another channel's")
	}
	h.Event(ctx, feature.Event{Chat: inSlack, Members: &feature.Members{Left: []feature.Person{bobP}}})
	h.Event(ctx, feature.Event{Chat: inDiscord, Members: &feature.Members{Left: []feature.Person{alice}}})
	if h.Passed(aliceDM) || h.Passed(bobDM) {
		t.Fatal("a pass held after leaving the channel that gave it")
	}
}

// A Discord thread listed by its own ID gives its passes as a listed
// channel does, and someone leaving the server, which Discord tells as
// leaving each of its channels but not their threads, takes back a pass
// the thread gave once the bot knows what channel the thread is in.
func TestDMPassThreadListedLeft(t *testing.T) {
	ctx := context.Background()
	thread := feature.Chat{GroupID: "discord:323456789012345678"}
	c := &pressConn{result: `{"content":[]}`}
	a, b, h, _ := passKeeper(t, c)
	a.cfg.Chats, b.cfg.Chats = []string{thread.GroupID}, nil
	h.Nest = func(chat feature.Chat) string {
		if chat == thread {
			return discordCh
		}
		return ""
	}
	a.direct(ctx, in(thread, "/story"), "story", storyCmd, "")
	take(t, a, h, aliceDM)
	if !h.Passed(aliceDM) || a.leases[a.chatID(aliceDM)].Pass != a.chatID(thread) {
		t.Fatalf("lease %+v", a.leases[a.chatID(aliceDM)])
	}
	alice := feature.Person{ID: "alice-id"}
	h.Event(ctx, feature.Event{Chat: feature.Chat{GroupID: "discord:223456789012345678"}, Members: &feature.Members{Left: []feature.Person{alice}}})
	if !h.Passed(aliceDM) {
		t.Fatal("a pass taken back for another channel")
	}
	h.Event(ctx, feature.Event{Chat: feature.Chat{GroupID: discordCh}, Members: &feature.Members{Left: []feature.Person{alice}}})
	if h.Passed(aliceDM) {
		t.Fatal("a pass held after leaving the server the thread is in")
	}
}

// At startup the saved state is restored before Discord has said what
// channel any thread is in: a watch and a button press in a thread of a
// listed channel are kept then, and work once it has; one in a thread that
// turns out not to be in a listed channel is kept but not used. A Discord
// chat with no Discord channel listed, or another network's unlisted
// group, is dropped as before.
func TestRestoreUnknownThread(t *testing.T) {
	thread := feature.Chat{GroupID: "discord:323456789012345678"}
	c := &pressConn{result: `{"content":[]}`}
	a, h, clk := passAddon(c)
	a.cfg.Chats = []string{discordCh}
	now := clk.now()
	id := a.chatID(thread)
	st := addonState{
		Leases:  map[string]lease{id: {Chat: thread, Expires: now.Add(time.Hour)}},
		Watches: []watch{{ID: "w", Chat: id, Pattern: `\bguess \d+`, Tool: "guess", Until: now.Add(time.Hour)}},
		Presses: []pressPost{{Chat: thread, Sent: 200, Tool: "press", Expires: now.Add(time.Hour), ChatID: id}},
	}
	a.restore(st) // Nest unset: Discord hasn't said yet
	if len(a.watches[thread.Key()]) != 1 || len(a.presses) != 1 {
		t.Fatalf("watches %+v presses %+v", a.watches, a.presses)
	}
	if a.allows(thread) {
		t.Fatal("an unknown thread allowed")
	}
	h.Nest = func(chat feature.Chat) string {
		if chat == thread {
			return discordCh
		}
		return ""
	}
	if !a.allows(thread) {
		t.Fatal("the thread, now known, not allowed")
	}

	for _, chats := range [][]string{{slackCh}, {groupA}} {
		b, _, _ := passAddon(c)
		b.cfg.Chats = chats
		b.restore(st)
		if len(b.watches) != 0 || len(b.presses) != 0 {
			t.Errorf("chats %v: restored %+v %+v", chats, b.watches, b.presses)
		}
	}
	other := feature.Chat{GroupID: groupB}
	oid := a.chatID(other)
	d, _, _ := passAddon(c)
	d.cfg.Chats = []string{discordCh}
	d.restore(addonState{
		Leases:  map[string]lease{oid: {Chat: other, Expires: now.Add(time.Hour)}},
		Watches: []watch{{ID: "w", Chat: oid, Pattern: `\bguess \d+`, Tool: "guess", Until: now.Add(time.Hour)}},
		Presses: []pressPost{{Chat: other, Sent: 200, Tool: "press", Expires: now.Add(time.Hour), ChatID: oid}},
	})
	if len(d.watches) != 0 || len(d.presses) != 0 {
		t.Errorf("an unlisted group's restored %+v %+v", d.watches, d.presses)
	}
}
