package bot

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/robdevops/signalbot/internal/feature"
)

// passSpies is a DM pass for Bob, whom the DM gate refuses, and spies on
// every other hook, which must never see what the pass lets in.
type passSpies struct {
	mu      sync.Mutex
	others  []string // what the other hooks saw
	passed  []string // what the pass's hooks saw
	holding bool     // Bob holds a pass
	giving  bool     // a pass is being given Bob: Sends, not Passed
}

func (s *passSpies) saw(list *[]string, what string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	*list = append(*list, what)
}

func (s *passSpies) seen() (others, passed []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.others), slices.Clone(s.passed)
}

func (s *passSpies) hold(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holding = on
}

func (s *passSpies) give(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.giving = on
}

func (s *passSpies) register(b *Bot) {
	b.OnMessage(func(_ context.Context, m feature.Message) feature.Action {
		s.saw(&s.others, "message "+m.Text)
		return feature.Action{}
	})
	b.Fallback(func(_ context.Context, m feature.Message, word, _ string) feature.Action {
		s.saw(&s.others, "fallback "+word)
		return feature.Action{}
	})
	b.OnTurn(func(_ context.Context, m feature.Message) feature.Additions {
		s.saw(&s.others, "turn "+m.Text)
		return feature.Additions{}
	})
	b.OnEvent(func(_ context.Context, e feature.Event) string {
		s.saw(&s.others, "event "+e.Reaction.Emoji)
		return ""
	})
	b.OnPress(func(_ context.Context, p feature.Press) (string, bool) {
		s.saw(&s.others, "press "+p.Data)
		return "", false
	})
	err := b.OnPassed(feature.PassHooks{
		Passed: func(chat feature.Chat) bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.holding && chat.User == bobID
		},
		Sends: func(chat feature.Chat) bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return (s.holding || s.giving) && chat.User == bobID
		},
		Message: func(_ context.Context, m feature.Message) feature.Action {
			s.saw(&s.passed, "message "+m.Text)
			switch m.Text {
			case "/story":
				return feature.Action{Answer: "a story"}
			case "/quiet":
				return feature.Action{Done: true}
			case "/ask":
				return feature.Action{ToolChoice: "story"} // never the model
			}
			return feature.Action{}
		},
		Press: func(_ context.Context, p feature.Press) (string, bool) {
			s.saw(&s.passed, "press "+p.Data)
			return "pressed", p.Data == "go"
		},
		Event: func(_ context.Context, e feature.Event) bool {
			s.saw(&s.passed, "event "+e.Reaction.Emoji)
			return e.Reaction.Emoji == "👍"
		},
	})
	if err != nil {
		panic(err)
	}
}

// bobDM is a DM from Bob, let in by a pass.
func bobDM(text string) feature.Message {
	return feature.Message{Chat: feature.Chat{User: bobID}, Sender: bobID, Name: "Bob", Text: text, Addressed: true, Pass: true}
}

// startPass is a bot whose network's DM gate refuses Bob, with the spies.
func startPass(t *testing.T, o options) (*harness, *passSpies) {
	s := &passSpies{holding: true}
	o.features = s.register
	h := start(t, o)
	h.net.mu.Lock()
	h.net.gated = bobID
	h.net.mu.Unlock()
	return h, s
}

// A message a DM pass let in goes to the pass's Message hook alone: never
// another hook, the fallback, OnTurn or the model, and nothing of it is
// kept. Its answer is sent; one it doesn't take (zero, or only asking the
// model) is refused as the network refuses a DM, with nothing sent.
func TestPassMessage(t *testing.T) {
	h, s := startPass(t, options{tools: true})
	h.receive(bobDM("/story"))
	if got := h.nextSend(); got.text != "a story" || got.chat.User != bobID {
		t.Fatalf("sent %+v", got)
	}
	h.receive(bobDM("/quiet"))
	h.receive(bobDM("/ask"))
	h.receive(bobDM("/other"))
	h.receive(bobDM("hello"))
	h.settle()
	h.noSend()
	others, passed := s.seen()
	if len(others) != 0 {
		t.Errorf("other hooks saw %q", others)
	}
	if want := []string{"message /story", "message /quiet", "message /ask", "message /other", "message hello"}; !slices.Equal(passed, want) {
		t.Errorf("the pass saw %q, want %q", passed, want)
	}
	if n := len(h.requests()); n != 0 {
		t.Errorf("the model was asked %d times", n)
	}
	if hist := h.b.chats.History(feature.Chat{User: bobID}.Key()); len(hist) != 0 {
		t.Errorf("history kept %+v", hist)
	}
	if got := h.net.refusedDMs(); len(got) != 3 || got[0].User != bobID {
		t.Errorf("refused %+v, want 3 of Bob's", got)
	}
	if !strings.Contains(h.logs.String(), "received dm (DM pass)") {
		t.Errorf("logs:\n%s", h.logs)
	}
}

// With no Message hook, a passed message is refused.
func TestPassNoHook(t *testing.T) {
	h := start(t, options{features: func(b *Bot) {
		b.OnPassed(feature.PassHooks{Passed: func(feature.Chat) bool { return true }})
	}})
	h.receive(bobDM("/story"))
	h.settle()
	h.noSend()
	if got := h.net.refusedDMs(); len(got) != 1 {
		t.Fatalf("refused %+v", got)
	}
}

// A network waiting for an answer, as a Discord slash command does, is
// told when a passed message is done, taken or not.
func TestPassAnswered(t *testing.T) {
	var an *answerNet
	s := &passSpies{holding: true}
	h := start(t, options{features: s.register, wrap: func(n *fakeNet) Network { an = &answerNet{fakeNet: n}; return an }})
	m := bobDM("/other")
	m.Timestamp = 42
	h.receive(m)
	h.settle()
	an.mu.Lock()
	defer an.mu.Unlock()
	if len(an.calls) != 2 || an.calls[1] != "answered" {
		t.Fatalf("calls %q", an.calls)
	}
}

// A press or a reaction a DM pass let in goes to the pass's hooks alone;
// one they don't take is refused, a press answered with nothing.
func TestPassPressAndEvent(t *testing.T) {
	h, s := startPass(t, options{})
	bob := feature.Person{ID: bobID, Name: "Bob"}
	answer, got := answered()
	h.net.handle(Pressed{Press: feature.Press{Chat: feature.Chat{User: bobID}, By: bob, Sent: 5001, Data: "go", Pass: true}, Answer: answer})
	if a := next(t, got); a != "pressed" {
		t.Fatalf("answered %q", a)
	}
	h.net.handle(Pressed{Press: feature.Press{Chat: feature.Chat{User: bobID}, By: bob, Sent: 5001, Data: "other", Pass: true}, Answer: answer})
	if a := next(t, got); a != "" {
		t.Fatalf("answered %q", a)
	}
	for _, emoji := range []string{"👍", "👎"} {
		h.net.handle(Happened{Event: feature.Event{Chat: feature.Chat{User: bobID}, By: bob, Pass: true,
			Reaction: &feature.Reaction{Emoji: emoji, Bot: true, Sent: 5001}}})
	}
	h.settle()
	h.noSend()
	others, passed := s.seen()
	if len(others) != 0 {
		t.Errorf("other hooks saw %q", others)
	}
	if want := []string{"press go", "press other", "event 👍", "event 👎"}; !slices.Equal(passed, want) {
		t.Errorf("the pass saw %q, want %q", passed, want)
	}
	if got := h.net.refusedDMs(); len(got) != 2 {
		t.Errorf("refused %+v, want 2", got)
	}
}

// A post marked Pass reaches a DM the gate refuses while it holds a pass,
// or one is being given (Sends), and only then; one not marked never
// does, and a group's ignores it.
func TestPassPost(t *testing.T) {
	h, s := startPass(t, options{})
	bob := feature.Chat{User: bobID}
	h.b.Post(feature.Post{Chat: bob, Text: "chapter one", Pass: true})
	if got := h.nextSend(); got.text != "chapter one" {
		t.Fatalf("sent %+v", got)
	}
	h.b.Post(feature.Post{Chat: bob, Text: "unmarked"})
	h.settle()
	h.noSend()
	s.hold(false)
	h.b.Post(feature.Post{Chat: bob, Text: "lapsed", Pass: true})
	h.settle()
	h.noSend()
	h.b.Post(feature.Post{Chat: feature.Chat{GroupID: "elsewhere"}, Text: "group", Pass: true})
	h.settle()
	h.noSend()

	// While a pass is being given (Sends, not Passed), a post marked Pass
	// goes, but the network still refuses what Bob sends there.
	s.give(true)
	h.b.Post(feature.Post{Chat: bob, Text: "first post", Pass: true})
	if got := h.nextSend(); got.text != "first post" {
		t.Fatalf("sent %+v", got)
	}
	h.net.mu.Lock()
	w := h.net.watch
	h.net.mu.Unlock()
	if w.Passed(bob) {
		t.Error("the network told a DM holds a pass while one is only being given")
	}
}

// Watch.Passed is set only with a pass, and asks it; a second pass, or one
// without Passed, is refused; Events is on for a pass's Event hook alone.
func TestPassWatch(t *testing.T) {
	bare := start(t, options{})
	bare.net.mu.Lock()
	w := bare.net.watch
	bare.net.mu.Unlock()
	if w.Passed != nil || w.Events {
		t.Errorf("with no pass, watch %+v", w)
	}
	h, s := startPass(t, options{})
	h.net.mu.Lock()
	w = h.net.watch
	h.net.mu.Unlock()
	if w.Passed == nil || !w.Passed(feature.Chat{User: bobID}) || w.Passed(feature.Chat{User: aliceID}) || w.Passed(feature.Chat{GroupID: groupID, User: bobID}) {
		t.Errorf("Passed wrong")
	}
	s.hold(false)
	if w.Passed(feature.Chat{User: bobID}) {
		t.Errorf("Passed after the pass lapsed")
	}
	if err := h.b.OnPassed(feature.PassHooks{Passed: func(feature.Chat) bool { return true }}); err == nil {
		t.Error("a second pass taken")
	}
	ev := start(t, options{features: func(b *Bot) {
		if b.OnPassed(feature.PassHooks{}) == nil {
			t.Error("a pass without Passed taken")
		}
		b.OnPassed(feature.PassHooks{Passed: func(feature.Chat) bool { return false }, Event: func(context.Context, feature.Event) bool { return false }})
	}})
	ev.net.mu.Lock()
	w = ev.net.watch
	ev.net.mu.Unlock()
	if !w.Events {
		t.Error("Events off with a pass's Event hook")
	}
}

// noPassNet is a network some DMs of which can't hold a pass.
type noPassNet struct{ *fakeNet }

func (n noPassNet) Passable(chat feature.Chat) bool { return chat.User != bobID }

// Passable is false for a group, and where the network says so.
func TestPassable(t *testing.T) {
	h := start(t, options{})
	if !h.b.Passable(feature.Chat{User: bobID}) || h.b.Passable(feature.Chat{GroupID: groupID}) || h.b.Passable(feature.Chat{}) {
		t.Error("Passable wrong on a network that doesn't say")
	}
	n := start(t, options{wrap: func(f *fakeNet) Network { return noPassNet{f} }})
	if n.b.Passable(feature.Chat{User: bobID}) || !n.b.Passable(feature.Chat{User: aliceID}) {
		t.Error("Passable ignored the network")
	}
}

// nestNet is a network that shows a thread as a chat of its own.
type nestNet struct{ *fakeNet }

func (n nestNet) Within(chat feature.Chat) string {
	if chat.GroupID == "thread" {
		return groupID
	}
	return ""
}

// Within is what the network says, for a group; "" for a DM, and on a
// network that doesn't say.
func TestWithin(t *testing.T) {
	h := start(t, options{})
	if h.b.Within(feature.Chat{GroupID: "thread"}) != "" {
		t.Error("Within on a network that doesn't say")
	}
	n := start(t, options{wrap: func(f *fakeNet) Network { return nestNet{f} }})
	if n.b.Within(feature.Chat{GroupID: "thread"}) != groupID || n.b.Within(feature.Chat{GroupID: groupID}) != "" || n.b.Within(feature.Chat{User: bobID}) != "" {
		t.Error("Within ignored the network")
	}
}
