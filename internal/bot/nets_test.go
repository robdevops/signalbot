package bot

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// stubNet is a network that owns the chats whose IDs start with its
// prefix, and records what it is asked; what it doesn't override, it
// doesn't do.
type stubNet struct {
	Network
	name, prefix string
	caps         feature.Caps
	known        chan struct{} // closed once it knows its ID, idv
	idv          string

	mu    sync.Mutex
	calls []string
}

func (n *stubNet) Owns(chat feature.Chat) bool {
	return strings.HasPrefix(chat.GroupID+chat.User, n.prefix)
}
func (n *stubNet) log(s string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, s)
}
func (n *stubNet) got() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.calls)
}
func (n *stubNet) Name() string       { return n.name }
func (n *stubNet) BotName() string    { return n.name + "bot" }
func (n *stubNet) Caps() feature.Caps { return n.caps }
func (n *stubNet) Reload()            { n.log("reload") }
func (n *stubNet) Watch(Watch)        { n.log("watch") }
func (n *stubNet) Run(ctx context.Context, handle func(Received)) {
	n.log("run")
	<-ctx.Done()
}
func (n *stubNet) WaitID(ctx context.Context) string {
	select {
	case <-n.known:
		return n.idv
	case <-ctx.Done():
		return ""
	}
}
func (n *stubNet) Delivered(_ context.Context, msg feature.Message) (Ready, bool) {
	n.log("delivered " + msg.Text)
	return Ready{}, true
}
func (n *stubNet) Up(context.Context) bool                      { return true }
func (n *stubNet) Reachable(context.Context, feature.Chat) bool { return true }
func (n *stubNet) Send(chat feature.Chat, text string, _ []feature.Picture, _ map[string]string, _ int64, _ *feature.Clips, _ feature.Markup) []int64 {
	n.log("send " + text)
	return []int64{1}
}
func (n *stubNet) Groups(_ context.Context, user string, _ ...string) ([]feature.Group, error) {
	n.log("groups " + user)
	return []feature.Group{{ID: n.prefix + "g"}}, nil
}
func (n *stubNet) SetTimer(_ context.Context, chat feature.Chat, d time.Duration) bool {
	n.log("timer " + chat.User + " " + d.String())
	return true
}
func (n *stubNet) Delete(_ context.Context, chat feature.Chat, sent int64) (gone bool, why feature.Failure) {
	n.log(fmt.Sprint("delete ", chat.User, " ", sent))
	return true, feature.Refused
}
func (n *stubNet) Redact(text string) string { return strings.ReplaceAll(text, n.prefix, "x") }

// Several networks act as one: a chat's calls go to the network that owns
// it, the first if none does; Run, Watch and WaitID go to all; Caps is
// what any can do.
func TestJoin(t *testing.T) {
	a := &stubNet{name: "a", prefix: "a", caps: feature.Caps{Caption: 10, Edit: true, Styles: []string{feature.StyleBold, feature.StyleSpoiler}}, known: make(chan struct{})}
	z := &stubNet{name: "z", prefix: "z", caps: feature.Caps{Buttons: true, Caption: 1024, Video: 50, Styles: []string{feature.StyleBold, feature.StyleStrike}}, known: make(chan struct{}), idv: "zid"}
	if Join(a) != Network(a) {
		t.Fatal("one network isn't itself")
	}
	j := Join(a, z)
	j.Send(feature.Chat{User: "z1"}, "to z", nil, nil, 0, nil, feature.Markup{})
	j.Send(feature.Chat{GroupID: "a1"}, "to a", nil, nil, 0, nil, feature.Markup{})
	j.Send(feature.Chat{User: "q1"}, "unowned", nil, nil, 0, nil, feature.Markup{})
	if g, _ := j.Groups(context.Background(), "z1"); len(g) != 1 || g[0].ID != "zg" {
		t.Errorf("groups %+v", g)
	}
	if !slices.Equal(a.got(), []string{"send to a", "send unowned"}) || !slices.Equal(z.got(), []string{"send to z", "groups z1"}) {
		t.Fatalf("a %q, z %q", a.got(), z.got())
	}
	if c := j.Caps(); !c.Edit || strings.Join(c.Styles, ",") != "bold,strike,spoiler" {
		t.Errorf("styles and edits of either: %+v", c)
	}
	if c := j.Caps(); !c.Buttons || c.Caption != 1024 || c.Video != 50 || j.Name() != "a" || j.BotName() != "abot" {
		t.Errorf("caps %+v, name %q", c, j.Name())
	}
	if got := j.Redact("a-z"); got != "x-x" {
		t.Errorf("redact %q", got)
	}
	close(z.known)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if id := j.WaitID(ctx); id != "zid" {
		t.Errorf("WaitID %q", id)
	}
	j.Watch(Watch{})
	run, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { j.Run(run, nil); close(done) }()
	time.Sleep(20 * time.Millisecond)
	stop()
	<-done
	if !slices.Contains(a.got(), "run") || !slices.Contains(z.got(), "run") || !slices.Contains(z.got(), "watch") {
		t.Errorf("a %q, z %q", a.got(), z.got())
	}
	t.Setenv("INTRO", "I am {name}")
	b := &Bot{net: j, cfg: &config.Config{}}
	if n := b.Net(feature.Chat{User: "z9"}); n.Name != "z" || n.Bot != "zbot" || !n.Caps.Buttons || n.Intro != "I am zbot" {
		t.Errorf("Net %+v", n)
	}
}

// SetTimer reaches the DM's own network, never one that can't, a group's,
// or any once the bot is stopping; what any can is offered.
func TestSetTimer(t *testing.T) {
	up := make(chan struct{})
	close(up)
	a := &stubNet{name: "a", prefix: "a", known: up, idv: "aid"}
	z := &stubNet{name: "z", prefix: "z", known: up, idv: "zid", caps: feature.Caps{SetTimer: true}}
	plain := struct{ Network }{&stubNet{name: "p", prefix: "p", known: up, idv: "pid"}}
	b := &Bot{net: Join(plain, a, z), cfg: &config.Config{}, ctx: context.Background()}
	if c := b.net.Caps(); !c.SetTimer {
		t.Errorf("caps %+v", c)
	}
	set := func(chat feature.Chat) bool { return b.SetTimer(context.Background(), chat, time.Hour) }
	if !set(feature.Chat{User: "z1"}) || set(feature.Chat{User: "z1", GroupID: "zg"}) || set(feature.Chat{User: "p1"}) {
		t.Error("a DM not set, or a group or a network without timers")
	}
	b.closing.Store(true)
	if set(feature.Chat{User: "z2"}) {
		t.Error("set while stopping")
	}
	if got := z.got(); !slices.Equal(got, []string{"timer z1 1h0m0s"}) || len(a.got()) != 0 {
		t.Errorf("z %q, a %q", got, a.got())
	}
}

// awayNet is a network that can't be reached.
type awayNet struct{ *stubNet }

func (awayNet) Up(context.Context) bool { return false }
func (awayNet) Delete(context.Context, feature.Chat, int64) (bool, feature.Failure) {
	return false, feature.Down
}

// Delete reaches the chat's own network, never one that can't, or any once
// the bot is stopping, and says where that couldn't be reached; what any can
// is offered.
func TestDelete(t *testing.T) {
	up := make(chan struct{})
	close(up)
	z := &stubNet{name: "z", prefix: "z", known: up, idv: "zid", caps: feature.Caps{Delete: true}}
	plain := struct{ Network }{&stubNet{name: "p", prefix: "p", known: up, idv: "pid"}}
	b := &Bot{net: Join(plain, z), cfg: &config.Config{}, ctx: context.Background()}
	if c := b.net.Caps(); !c.Delete {
		t.Errorf("caps %+v", c)
	}
	del := func(user string) bool {
		gone, _ := b.Delete(context.Background(), feature.Chat{User: user}, 7)
		return gone
	}
	if !del("z1") || del("p1") {
		t.Error("not deleted, or by a network that can't")
	}
	b.net = awayNet{z}
	if gone, why := b.Delete(context.Background(), feature.Chat{User: "z3"}, 7); gone || why != feature.Down {
		t.Errorf("a network that can't be reached: gone %v, why %v", gone, why)
	}
	b.net = Join(plain, z)
	b.closing.Store(true)
	if del("z2") {
		t.Error("deleted while stopping")
	}
	if got := z.got(); !slices.Equal(got, []string{"delete z1 7"}) {
		t.Errorf("z %q", got)
	}
}

// refusingNet is a network whose DM gate refuses every DM.
type refusingNet struct{ *stubNet }

func (refusingNet) Reachable(context.Context, feature.Chat) bool { return false }

// A DM pass is enough for a timer and a delete, as for a post, until it ends
// or the bot is stopping.
func TestPassTimerAndDelete(t *testing.T) {
	n := refusingNet{&stubNet{name: "z", caps: feature.Caps{SetTimer: true, Delete: true}}}
	b := &Bot{net: n, cfg: &config.Config{}, ctx: context.Background()}
	holding := true
	b.pass.Passed = func(feature.Chat) bool { return holding }
	try := func() (set, gone bool) {
		chat := feature.Chat{User: "bob"}
		gone, _ = b.Delete(context.Background(), chat, 7)
		return b.SetTimer(context.Background(), chat, time.Hour), gone
	}
	if set, gone := try(); !set || !gone {
		t.Errorf("under a pass: set %v, gone %v", set, gone)
	}
	holding = false
	if set, gone := try(); set || gone {
		t.Errorf("without a pass: set %v, gone %v", set, gone)
	}
	holding = true
	b.closing.Store(true)
	if set, gone := try(); set || gone {
		t.Errorf("while stopping: set %v, gone %v", set, gone)
	}
	if got := n.got(); !slices.Equal(got, []string{"delete bob 7", "timer bob 1h0m0s"}) {
		t.Errorf("calls %q", got)
	}
}

// A reload reaches every network that takes one, then each feature's hook;
// none does once the bot is stopping.
func TestBotReload(t *testing.T) {
	a, z := &stubNet{name: "a"}, &stubNet{name: "z"}
	b := &Bot{net: Join(a, z), ctx: context.Background()}
	ran := 0
	b.OnReload(func(context.Context) { ran++ })
	b.OnReload(func(context.Context) { ran++ })
	b.Reload()
	b.closing.Store(true)
	b.Reload()
	if !slices.Equal(a.got(), []string{"reload"}) || !slices.Equal(z.got(), []string{"reload"}) || ran != 2 {
		t.Fatalf("a %q, z %q, hooks %d", a.got(), z.got(), ran)
	}
}

// A post due before its chat's network is up waits for it, up to upWait,
// rather than being dropped: the timers start once the first network is.
func TestJoinWaitsForTheChatsNetwork(t *testing.T) {
	a := &stubNet{name: "a", prefix: "a", known: make(chan struct{}), idv: "aid"}
	z := &stubNet{name: "z", prefix: "z", known: make(chan struct{}), idv: "zid"}
	close(z.known)
	j := Join(a, z)
	done := make(chan bool, 1)
	go func() {
		_, ok := j.Delivered(context.Background(), feature.Message{Chat: feature.Chat{User: "a1"}, Text: "due"})
		done <- ok && j.Reachable(context.Background(), feature.Chat{User: "a1"})
	}()
	select {
	case <-done:
		t.Fatal("delivered before its network was up")
	case <-time.After(50 * time.Millisecond):
	}
	close(a.known)
	if ok := <-done; !ok || !slices.Equal(a.got(), []string{"delivered due"}) {
		t.Fatalf("ok %v, a %q", ok, a.got())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := &stubNet{name: "b", prefix: "b", known: make(chan struct{})}
	if _, ok := Join(b, z).Delivered(ctx, feature.Message{Chat: feature.Chat{User: "b1"}}); ok {
		t.Error("delivered while stopping")
	}
}

// answerNet is a network that records which message the bot answers.
type answerNet struct {
	*fakeNet
	mu    sync.Mutex
	calls []string
}

func (n *answerNet) Answering(chat feature.Chat, msg int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, fmt.Sprintf("answering %d", msg))
}

func (n *answerNet) Answered(feature.Chat) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, "answered")
}

// A network that asks is told which message the bot answers, before its
// reply goes out, and when it is done.
func TestAnswering(t *testing.T) {
	var an *answerNet
	h := start(t, options{wrap: func(n *fakeNet) Network { an = &answerNet{fakeNet: n}; return an }})
	m := dm("hello")
	m.Timestamp = 42
	h.receive(m)
	h.nextSend()
	h.b.Shutdown(5 * time.Second)
	an.mu.Lock()
	defer an.mu.Unlock()
	if len(an.calls) != 2 || an.calls[0] != fmt.Sprintf("answering %d", m.Timestamp) || an.calls[1] != "answered" {
		t.Fatalf("calls %q", an.calls)
	}
}

// The work for a chat logs as its network's: the core's lines and what the
// hooks and tools it runs log through their ctx, each chat on its own
// network's log.
func TestChatLog(t *testing.T) {
	ran := func(what string) func(context.Context) {
		return func(ctx context.Context) { logx.Ctx(ctx).Infof("%s ran", what) }
	}
	h := start(t, options{tools: true, features: func(b *Bot) {
		b.OnMessage(func(ctx context.Context, m feature.Message) feature.Action {
			ran("message hook")(ctx)
			return feature.Action{}
		})
		b.OnTurn(func(ctx context.Context, m feature.Message) feature.Additions {
			ran("turn hook")(ctx)
			return feature.Additions{}
		})
		b.OfferTools(feature.ToolGroup{Names: []string{"t"}, Tools: []feature.Tool{{Name: "draw", Run: func(ctx context.Context, _ string) (string, []feature.Picture, error) {
			ran("tool")(ctx)
			return "drawn", nil, nil
		}}}})
	}})
	h.answer(toolCall("draw"), text("Done"))
	h.receive(dm("draw"))
	h.nextSend()
	for _, want := range []string{"<6>Fake: received dm\n", "<6>Fake: message hook ran\n", "<6>Fake: turn hook ran\n", "<6>Fake: tool ran\n", "<6>Fake: tool draw ", "<6>Fake: reply "} {
		if !strings.Contains(h.logs.String(), want) {
			t.Errorf("no %q in the log:\n%s", want, h.logs)
		}
	}

	a := &stubNet{name: "alpha", prefix: "a"}
	z := &stubNet{name: "zulu", prefix: "z"}
	b := &Bot{net: Join(a, z), ctx: context.Background()}
	logs := &logx.Buffer{}
	defer logx.SetOutput(logs, logs, true)()
	logx.Ctx(b.chatCtx(feature.Chat{User: "z1"})).Infof("one")
	logx.Ctx(b.chatCtx(feature.Chat{GroupID: "a1"})).Infof("two")
	if got := logs.String(); got != "<6>Zulu: one\n<6>Alpha: two\n" {
		t.Fatalf("log %q", got)
	}
}

// A post for a chat whose network never comes up waits at most upWait,
// then is dropped with a warning, so it doesn't hold its chat's slot for
// good while the other networks need slots.
func TestJoinGivesUpOnADownNetwork(t *testing.T) {
	defer func(d time.Duration) { upWait = d }(upWait)
	upWait = 20 * time.Millisecond
	buf := &logx.Buffer{}
	t.Cleanup(logx.SetOutput(buf, buf, true))
	a := &stubNet{name: "a", prefix: "a", known: make(chan struct{})} // never up
	z := &stubNet{name: "z", prefix: "z", known: make(chan struct{}), idv: "zid"}
	close(z.known)
	j := Join(a, z)
	done := make(chan bool, 1)
	go func() {
		_, ok := j.Delivered(context.Background(), feature.Message{Chat: feature.Chat{User: "a1"}, Text: "due"})
		done <- ok || j.Reachable(context.Background(), feature.Chat{GroupID: "a2"})
	}()
	select {
	case ok := <-done:
		if ok || len(a.got()) != 0 {
			t.Fatalf("ok %v, a %q", ok, a.got())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for a network that never came up")
	}
	if n := strings.Count(buf.String(), "a post didn't go: its network isn't connected after"); n != 2 {
		t.Fatalf("%d warnings: %q", n, buf.String())
	}
}

// Once one post has waited in vain for a network, the next don't, each
// holding a slot, but go as soon as it is up.
func TestJoinWaitsOnceForADownNetwork(t *testing.T) {
	defer func(d time.Duration) { upWait = d }(upWait)
	upWait = 20 * time.Millisecond
	a := &stubNet{name: "a", prefix: "a", known: make(chan struct{}), idv: "aid"}
	z := &stubNet{name: "z", prefix: "z", known: make(chan struct{})}
	j, ctx := Join(a, z), context.Background()
	if j.Reachable(ctx, feature.Chat{User: "a1"}) {
		t.Fatal("reachable while down")
	}
	upWait = time.Minute
	done := make(chan bool, 1)
	go func() {
		_, ok := j.Delivered(ctx, feature.Message{Chat: feature.Chat{User: "a1"}})
		done <- ok || j.Reachable(ctx, feature.Chat{GroupID: "a2"})
	}()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("reachable while down")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waited again for a network that is down")
	}
	close(a.known)
	if !j.Reachable(ctx, feature.Chat{User: "a1"}) {
		t.Fatal("not reachable once up")
	}
	go func() { done <- j.Reachable(ctx, feature.Chat{User: "z1"}) }()
	select {
	case <-done:
		t.Fatal("didn't wait for another network")
	case <-time.After(50 * time.Millisecond):
	}
	close(z.known)
	<-done
}

// groupNet is a stubNet that looks up one group directly, and knows a
// user's other IDs.
type groupNet struct{ *stubNet }

func (n groupNet) Groups(_ context.Context, user string, ids ...string) ([]feature.Group, error) {
	n.log("groups " + user + " " + strings.Join(ids, ","))
	return []feature.Group{{ID: ids[0], Admin: true}}, nil
}
func (n groupNet) IDs(user string) []string { return []string{user, "+1555"} }

// Host.Groups with an ID keeps only that group of what the network lists;
// Host.IDs adds what the user's network knows.
func TestHostGroupAndIDs(t *testing.T) {
	a := &stubNet{name: "a", prefix: "a", known: make(chan struct{})}
	z := groupNet{&stubNet{name: "z", prefix: "z", known: make(chan struct{})}}
	b, ctx := &Bot{net: Join(a, z)}, context.Background()
	if gs, err := b.Groups(ctx, "z1", "zq"); err != nil || len(gs) != 1 || !gs[0].Admin || !slices.Equal(z.got(), []string{"groups z1 zq"}) {
		t.Fatalf("direct: %+v %v, z %q", gs, err, z.got())
	}
	if gs, err := b.Groups(ctx, "a1", "ag"); err != nil || len(gs) != 1 || !slices.Equal(a.got(), []string{"groups a1"}) {
		t.Fatalf("listed: %+v %v, a %q", gs, err, a.got())
	}
	if gs, _ := b.Groups(ctx, "a1", "a-other"); len(gs) != 0 {
		t.Fatal("found a group not listed")
	}
	if got := b.IDs("z1"); !slices.Equal(got, []string{"z1", "+1555"}) {
		t.Fatalf("IDs %q", got)
	}
	if got := b.IDs("a1"); !slices.Equal(got, []string{"a1"}) {
		t.Fatalf("IDs %q", got)
	}
}

// linkNet is a network with a DM link.
type linkNet struct{ *stubNet }

func (n linkNet) DMLink() string { return "https://example.com/" + n.prefix }

// Net names a chat's network's DM link, "" where it has none; Reachable
// asks the chat's network, and is false once the bot stops.
func TestHostDMLinkAndReachable(t *testing.T) {
	a := &stubNet{name: "a", prefix: "a", known: make(chan struct{}), idv: "a0"}
	z := linkNet{&stubNet{name: "z", prefix: "z", known: make(chan struct{}), idv: "z0"}}
	close(a.known)
	close(z.known)
	b := &Bot{net: Join(a, z), cfg: &config.Config{}}
	if got := b.Net(feature.Chat{User: "z1"}).DMLink; got != "https://example.com/z" {
		t.Errorf("z's link %q", got)
	}
	if got := b.Net(feature.Chat{User: "a1"}).DMLink; got != "" {
		t.Errorf("a's link %q", got)
	}
	if !b.Reachable(t.Context(), feature.Chat{User: "a1"}) || b.Stopping() {
		t.Fatal("not reachable while running")
	}
	b.closing.Store(true)
	if b.Reachable(t.Context(), feature.Chat{User: "a1"}) || !b.Stopping() {
		t.Fatal("reachable while stopping")
	}
}
