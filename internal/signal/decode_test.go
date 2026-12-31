package signal

import (
	"context"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/bot"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/allow"
)

func parse(t *testing.T, s string) *envelope {
	t.Helper()
	var e envelope
	if err := json.Unmarshal([]byte(s), &e); err != nil {
		t.Fatal(err)
	}
	return &e
}

const (
	inGroup = `"groupInfo":{"groupId":"` + groupID + `"}`
	fromBob = `"sourceUuid":"` + bobID + `","sourceNumber":"+1555","sourceName":"Bob"`
	atBot   = `"mentions":[{"uuid":"` + botID + `","start":0,"length":1}]`
)

func TestAddressed(t *testing.T) {
	allowed := only("+1555")
	commands := map[string]bool{"geo": true}
	for _, tc := range []struct {
		name, env string
		want      bool
	}{
		{"mention", `{` + fromBob + `,"dataMessage":{"message":"￼ hi",` + atBot + `,` + inGroup + `}}`, true},
		{"mention by number", `{` + fromBob + `,"dataMessage":{"message":"￼ hi","mentions":[{"number":"+15550000","start":0,"length":1}],` + inGroup + `}}`, false},
		{"reply to the bot", `{` + fromBob + `,"dataMessage":{"message":"and?","quote":{"authorUuid":"` + botID + `"},` + inGroup + `}}`, true},
		{"reply to someone else", `{` + fromBob + `,"dataMessage":{"message":"and?","quote":{"authorUuid":"` + aliceID + `"},` + inGroup + `}}`, false},
		{"plain group message", `{` + fromBob + `,"dataMessage":{"message":"hi",` + inGroup + `}}`, false},
		{"DM from an allowed number", `{` + fromBob + `,"dataMessage":{"message":"hi"}}`, true},
		{"DM from anyone else", `{"sourceUuid":"` + aliceID + `","dataMessage":{"message":"hi"}}`, false},
		{"photo only DM", `{` + fromBob + `,"dataMessage":{"attachments":[{"contentType":"image/png","id":"a","size":10}]}}`, true},
		{"sticker only DM", `{` + fromBob + `,"dataMessage":{"sticker":{"packId":"p","stickerId":1}}}`, true},
		{"PDF only DM", `{` + fromBob + `,"dataMessage":{"attachments":[{"contentType":"application/pdf","id":"a","size":10}]}}`, true},
		{"file without an ID", `{` + fromBob + `,"dataMessage":{"attachments":[{"contentType":"application/pdf","size":10}]}}`, false},
		{"file too big", `{` + fromBob + `,"dataMessage":{"attachments":[{"contentType":"application/pdf","id":"a","size":99999999}]}}`, false},
		{"empty DM", `{` + fromBob + `,"dataMessage":{"message":"  "}}`, false},
		{"no data message", `{` + fromBob + `}`, false},
		{"the bot's own", `{"sourceUuid":"` + botID + `","dataMessage":{"message":"hi"}}`, false},
		{"a command in a group", `{` + fromBob + `,"dataMessage":{"message":"/geo",` + inGroup + `}}`, true},
		{"a command with args", `{` + fromBob + `,"dataMessage":{"message":" /geo 90s",` + inGroup + `}}`, true},
		{"a command in capitals", `{` + fromBob + `,"dataMessage":{"message":"/GEO",` + inGroup + `}}`, true},
		{"another slash word", `{` + fromBob + `,"dataMessage":{"message":"/shrug",` + inGroup + `}}`, false},
		{"a command without its slash", `{` + fromBob + `,"dataMessage":{"message":"geo 90s",` + inGroup + `}}`, false},
		{"a command mid-message", `{` + fromBob + `,"dataMessage":{"message":"try /geo",` + inGroup + `}}`, false},
		{"a command glued to more", `{` + fromBob + `,"dataMessage":{"message":"/geography",` + inGroup + `}}`, false},
		{"the bot's own command", `{"sourceUuid":"` + botID + `","dataMessage":{"message":"/geo",` + inGroup + `}}`, false},
		{"a command in a DM from anyone else", `{"sourceUuid":"` + aliceID + `","dataMessage":{"message":"/geo"}}`, false},
		{"a command replying to someone else", `{` + fromBob + `,"dataMessage":{"message":"/geo","quote":{"authorUuid":"` + aliceID + `"},` + inGroup + `}}`, true},
		{"a command as a photo's caption", `{` + fromBob + `,"dataMessage":{"message":"/geo","attachments":[{"contentType":"image/png","id":"a","size":10}],` + inGroup + `}}`, true},
		{"a sticker with no text", `{` + fromBob + `,"dataMessage":{"sticker":{"packId":"p","stickerId":1},` + inGroup + `}}`, false},
	} {
		self := botID
		if got := isAddressed(parse(t, tc.env), self, allowed.Listed(parse(t, tc.env).ids()...), commands); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
		if isAddressed(parse(t, tc.env), "", allowed.Listed(parse(t, tc.env).ids()...), commands) {
			t.Errorf("%s: addressed before the bot's ID is known", tc.name)
		}
	}
	// With no commands registered, a slash word in a group is chatter.
	if isAddressed(parse(t, `{`+fromBob+`,"dataMessage":{"message":"/geo",`+inGroup+`}}`), botID, true, nil) {
		t.Error("a slash word is addressed with no commands registered")
	}
}

func TestWatchCommands(t *testing.T) {
	captureLogs(t)
	c := newClient("x", allow.Policy{}, nil)
	env := parse(t, `{`+fromBob+`,"dataMessage":{"message":"/geo 90s",`+inGroup+`}}`)
	if c.message(env, botID, false).Addressed {
		t.Fatal("addressed before Watch named the commands")
	}
	connected(c)
	if r, ok := c.event(env); !ok {
		t.Fatal("dropped before Watch")
	} else if _, isChatter := r.(bot.Chatter); !isChatter {
		t.Errorf("before Watch the reader made %T, want chatter", r)
	}
	c.Watch(bot.Watch{Commands: []feature.Command{{Name: "geo"}}})
	if m := c.message(env, botID, false); !m.Addressed || m.Text != "/geo 90s" {
		t.Errorf("after Watch: addressed %v, text %q", m.Addressed, m.Text)
	}
	if r, ok := c.event(env); !ok {
		t.Fatal("dropped after Watch")
	} else if _, isIncoming := r.(bot.Incoming); !isIncoming {
		t.Errorf("after Watch the reader made %T, want an addressed message", r)
	}
	if c.members.on.Load() {
		t.Error("commands alone turned member loading on")
	}
	c.Watch(bot.Watch{Events: true})
	if !c.members.on.Load() {
		t.Error("Events didn't turn member loading on")
	}
}

func TestMessageInGroup(t *testing.T) {
	captureLogs(t)
	c := newClient("x", allow.Policy{}, nil)
	k := contact{UUID: aliceID}
	k.Profile.GivenName = "Alice"
	c.names.replace([]contact{k})
	// "@bot ask @Alice and @someone 🎉", replying to the bot with a photo.
	e := parse(t, `{`+fromBob+`,"dataMessage":{"message":"￼ ask ￼ and ￼ 🎉","expiresInSeconds":3600,`+
		`"mentions":[{"uuid":"`+botID+`","start":0,"length":1},{"uuid":"unknown","name":"unknown","start":12,"length":1},{"uuid":"`+aliceID+`","name":"`+aliceID+`","start":6,"length":1}],`+
		`"attachments":[{"contentType":"image/jpeg","id":"a1","size":10},{"contentType":"image/png","id":"big","size":`+"99999999"+`,"thumbnail":{"contentType":"image/png","id":"t1","size":5}},{"contentType":"text/plain","id":"x","size":1}],`+
		`"quote":{"authorUuid":"`+botID+`","text":"earlier","attachments":[{"contentType":"image/png","id":"q1","size":5},{"contentType":"image/png","id":"q2","size":5},{"contentType":"image/png","id":"q3","size":5}]},`+
		`"sticker":{"packId":"p","stickerId":2},`+inGroup+`}}`)
	m := c.message(e, botID, true)
	want := feature.Message{
		Chat: feature.Chat{GroupID: groupID}, Sender: bobID, Name: "Bob",
		Text:    "ask @Alice and [unnamed user] 🎉",
		Quote:   &feature.Quote{Text: "earlier", Bot: true, Sender: botID},
		Expires: time.Hour, Addressed: true,
		Media: []feature.Media{{ID: "a1"}, {ID: "t1"},
			{ID: "q1", Quoted: true}, {ID: "q2", Quoted: true}, {ID: "x", File: true, MIME: "text/plain", Size: 1}, {ID: "p:2", Sticker: true}},
	}
	if !reflect.DeepEqual(m, want) {
		t.Fatalf("got  %+v\nwant %+v", m, want)
	}
	if people := people(c, e); !reflect.DeepEqual(people, []string{"Bob " + bobID, "Alice " + aliceID}) {
		t.Fatalf("people %+v", people)
	}
}

func TestMessageInDM(t *testing.T) {
	c := newClient("x", only(aliceID), nil)
	e := parse(t, `{"sourceUuid":"`+aliceID+`","sourceName":"Alice\nSmith","dataMessage":{"message":"hi","quote":{"authorUuid":"`+bobID+`","text":"x"}}}`)
	m := c.message(e, botID, true)
	if m.Chat != (feature.Chat{User: aliceID}) || m.Name != "Alice Smith" || !m.Addressed || m.Quote.Author != "" || m.Quote.Bot {
		t.Fatalf("got %+v %+v", m, m.Quote)
	}
	if p := people(c, e); p != nil {
		t.Fatalf("a DM showed people: %v", p)
	}
	c.names.replace([]contact{{UUID: bobID, GivenName: "Bob"}})
	if m := c.message(e, botID, false); m.Quote.Author != "Bob" || m.Addressed {
		t.Fatalf("got %+v %+v", m, m.Quote)
	}
}

// Mentions out of order, overlapping or out of range never splice over the
// text.
func TestMentionsOddOffsets(t *testing.T) {
	captureLogs(t)
	c := newClient("x", allow.Policy{}, nil)
	for _, tc := range []struct {
		ms   []mention
		want string
	}{
		{[]mention{{UUID: botID, Start: 0, Length: 1}, {UUID: "u", Name: "Bob", Start: 4, Length: 1}}, "a @Bob"},
		{[]mention{{UUID: "u", Name: "Bob", Start: 4, Length: 1}, {UUID: botID, Start: 0, Length: 1}}, "a @Bob"},
		{[]mention{{UUID: "u", Name: "Bob", Start: 0, Length: 4}, {UUID: botID, Start: 2, Length: 2}}, "￼ ￼"},
		{[]mention{{UUID: "u", Start: 99, Length: 1}, {UUID: "u", Start: 1, Length: -1}}, "￼ a ￼"},
	} {
		if got := c.text("￼ a ￼", tc.ms, botID); got != tc.want {
			t.Errorf("%v: %q", tc.ms, got)
		}
	}
}

// An unresolved mention is shown as [unnamed user], and never logged,
// addressed or not.
func TestUnresolvedMentionNotLogged(t *testing.T) {
	logs := captureLogs(t)
	c := newClient("x", allow.Policy{}, nil)
	unknown := `"mentions":[{"uuid":"` + aliceID + `","start":0,"length":1}]`
	if m := c.message(parse(t, `{`+fromBob+`,"dataMessage":{"message":"￼ hi",`+unknown+`,`+inGroup+`}}`), botID, false); m.Text != "[unnamed user] hi" {
		t.Fatalf("text %q", m.Text)
	}
	both := `"mentions":[{"uuid":"` + botID + `","start":0,"length":1},{"uuid":"` + aliceID + `","start":2,"length":1}]`
	if m := c.message(parse(t, `{`+fromBob+`,"dataMessage":{"message":"￼ ￼",`+both+`,`+inGroup+`}}`), botID, false); m.Text != "[unnamed user]" {
		t.Fatalf("text %q", m.Text)
	}
	if logs.String() != "" {
		t.Fatalf("logged %q", logs.String())
	}
}

// people is what c.people passes learn, as "name id".
func people(c *Client, e *envelope) []string {
	var out []string
	c.people(e, botID, func(name, id string) { out = append(out, name+" "+id) })
	return out
}

// connected marks c as knowing its own ID, as listAccounts does.
func connected(c *Client) {
	c.id.Store(botID)
	c.knownOnce.Do(func() { close(c.known) })
}

// On the reader, an addressed message waits to be loaded in its slot, group
// chatter is decoded for the hooks, a group change is only that, and the
// bot's own messages and a stranger's DM reach the core not at all; the
// stranger is logged by ID only.
func TestEvents(t *testing.T) {
	logs := captureLogs(t)
	c := newClient("x", only(aliceID), nil)
	c.closed.Store(true) // so a group change schedules no contact load
	connected(c)
	event := func(env string) (bot.Received, bool) { return c.event(parse(t, env)) }

	if r, ok := event(`{` + fromBob + `,"dataMessage":{"message":"￼ hi",` + atBot + `,` + inGroup + `}}`); !ok {
		t.Errorf("mention dropped")
	} else if p, isP := r.(bot.Incoming); !isP || p.Chat != (feature.Chat{GroupID: groupID}) || p.Load == nil {
		t.Errorf("mention %+v", r)
	}
	if r, ok := event(`{` + fromBob + `,"dataMessage":{"message":"the moon",` + inGroup + `}}`); !ok {
		t.Errorf("chatter dropped")
	} else if c, isC := r.(bot.Chatter); !isC || c.Message.Text != "the moon" || c.Message.Name != "Bob" || c.Message.Addressed {
		t.Errorf("chatter %+v", r)
	}
	update := `{"sourceUuid":"` + botID + `","dataMessage":{"groupInfo":{"groupId":"` + groupID + `","type":"UPDATE"}}}`
	if r, ok := event(update); !ok {
		t.Errorf("group change dropped")
	} else if g, isG := r.(bot.GroupChanged); !isG || g.Chat.GroupID != groupID {
		t.Errorf("group change %+v", r)
	}
	for _, env := range []string{
		`{"sourceUuid":"` + botID + `","dataMessage":{"message":"hi",` + inGroup + `}}`,
		`{` + fromBob + `,"dataMessage":{"message":"let me in"}}`,
		`{"sourceUuid":"` + aliceID + `","dataMessage":{"attachments":[{"contentType":"application/pdf","size":10}]}}`, // no ID to fetch
		`{"sourceUuid":"` + aliceID + `"}`,
	} {
		if r, ok := event(env); ok {
			t.Errorf("%s reached the core: %+v", env, r)
		}
	}
	if out := logs.String(); out != "Signal: a DM from "+bobID+" ignored: SIGNAL_DM_USERS doesn't allow it; add the ID to SIGNAL_DM_USERS to allow DMs from them\n" {
		t.Errorf("logged %q", out)
	}
}

// Before the bot's ID is known, every message waits in its slot, and Load
// decides it once the ID is known.
func TestEventsBeforeTheIDIsKnown(t *testing.T) {
	logs := captureLogs(t)
	c := newClient("x", only(aliceID), nil)
	c.names.refreshedAt = time.Now() // so loading names doesn't try the socket
	var rs []bot.Incoming
	for _, env := range []string{
		`{"sourceUuid":"` + aliceID + `","sourceName":"Alice","dataMessage":{"message":"hi"}}`,
		`{` + fromBob + `,"dataMessage":{"message":"the moon",` + inGroup + `}}`,
		`{` + fromBob + `,"dataMessage":{"message":"let me in"}}`,
	} {
		r, ok := c.event(parse(t, env))
		p, isP := r.(bot.Incoming)
		if !ok || !isP || p.Load == nil {
			t.Fatalf("%s: %+v", env, r)
		}
		rs = append(rs, p)
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := rs[0].Load(gone, nil); ok {
		t.Fatal("loaded without the ID")
	}
	connected(c)
	learn := func(name, id string) { t.Errorf("a DM showed %s", name) }
	ctx := context.Background()
	if m, ok := rs[0].Load(ctx, learn); !ok || !m.Addressed || m.Text != "hi" || m.Name != "Alice" {
		t.Errorf("DM loaded as %+v %v", m, ok)
	}
	if m, ok := rs[1].Load(ctx, learn); !ok || m.Addressed || m.Text != "the moon" {
		t.Errorf("chatter loaded as %+v %v", m, ok)
	}
	if _, ok := rs[2].Load(ctx, learn); ok || !strings.Contains(logs.String(), "Signal: a DM from "+bobID+" ignored: SIGNAL_DM_USERS doesn't allow it") {
		t.Errorf("a stranger's DM loaded; logs %q", logs)
	}
}

// Loading an addressed message loads the names it needs, shows its sticker's
// label, and passes learn the names the model sees.
func TestLoad(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	f.set("listContacts", `[{"uuid":"`+botID+`","givenName":"Botty"},{"uuid":"`+aliceID+`","givenName":"Alice"}]`)
	f.set("listStickerPacks", `[{"packId":"p","title":"Pack","stickers":[{"id":2,"emoji":"🙂"}]}]`)
	c := newClient(f.sock, allow.Policy{}, nil)
	got, conn := run(t, c, f)
	receive(conn, `{`+fromBob+`,"dataMessage":{"message":"￼ ask ￼","sticker":{"packId":"p","stickerId":2},`+
		`"mentions":[{"uuid":"`+botID+`","start":0,"length":1},{"uuid":"`+aliceID+`","start":6,"length":1}],`+inGroup+`}}`)
	r, ok := next(t, got).(bot.Incoming)
	if !ok {
		t.Fatalf("got %+v", r)
	}
	var learned []string
	m, ok := r.Load(context.Background(), func(name, id string) { learned = append(learned, name+" "+id) })
	if !ok || m.Text != "ask @Alice" || len(m.Media) != 1 || m.Media[0].Label != `: 🙂 from "Pack"` {
		t.Fatalf("loaded %+v %v", m, ok)
	}
	if !reflect.DeepEqual(learned, []string{"Bob " + bobID, "Alice " + aliceID}) {
		t.Fatalf("learned %q", learned)
	}
}

// The bot may post on its own in a group it is still a member of, and in
// the DM of someone still allowed, by ACI or number.
func TestReachable(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	f.set("listContacts", `[{"uuid":"`+aliceID+`","number":"+1555","givenName":"Alice"},{"uuid":"`+bobID+`","givenName":"Bob"}]`)
	f.set("listGroups", `[{"id":"`+groupID+`","isMember":true},{"id":"bGVmdA==","isMember":false}]`)
	c := newClient(f.sock, only("+1555"), nil)
	run(t, c, f)
	ctx := context.Background()
	for chat, want := range map[feature.Chat]bool{
		{User: aliceID}:       true,
		{User: bobID}:         false,
		{GroupID: groupID}:    true,
		{GroupID: "bGVmdA=="}: false,
		{GroupID: "b3RoZXI="}: false,
	} {
		if got := c.Reachable(ctx, chat); got != want {
			t.Errorf("%+v: %v", chat, got)
		}
	}
}

// A delivered message is checked as if its sender had just posted it: a
// DM's sender must still be allowed, by ACI or number, and a group's still
// a member. Its sender's name is filled in, the bot's @name is taken out,
// and a group's members come back with it. One delivered before the client
// connects waits, and loads the bot's name to take out. A drop is logged
// without content.
func TestDelivered(t *testing.T) {
	logs := captureLogs(t)
	f := newFake(t)
	f.set("listContacts", `[{"uuid":"`+botID+`","givenName":"Botty"},{"uuid":"`+aliceID+`","number":"+1555","givenName":"Alice"},{"uuid":"`+bobID+`","givenName":"Bob"}]`)
	f.set("listGroups", `[{"id":"`+groupID+`","name":"Family","isMember":true,"members":[{"uuid":"`+aliceID+`"},{"uuid":"`+bobID+`"}]}]`)
	allowed := only("+1555")
	c := newClient(f.sock, allowed, nil)
	ctx := context.Background()
	type result struct {
		r  bot.Ready
		ok bool
	}
	early := make(chan result, 1)
	go func() {
		r, ok := c.Delivered(ctx, feature.Message{Chat: feature.Chat{User: aliceID}, Sender: aliceID, Text: "@Botty up?"})
		early <- result{r, ok}
	}()
	run(t, c, f)
	select {
	case e := <-early:
		if !e.ok || !e.r.Mentioned || e.r.Message.Text != "up?" || e.r.Message.Name != "Alice" {
			t.Fatalf("delivered before connecting: %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the early delivery never returned")
	}

	r, ok := c.Delivered(ctx, feature.Message{Chat: feature.Chat{GroupID: groupID}, Sender: aliceID, Text: "@BOTTY what's new, @Bob?"})
	if want := []bot.Member{{Name: "Alice", ID: aliceID}, {Name: "Bob", ID: bobID}}; !ok || !r.Mentioned || r.Message.Text != "what's new, @Bob?" || r.Message.Name != "Alice" || !reflect.DeepEqual(r.Members, want) {
		t.Fatalf("group: %+v %v", r, ok)
	}
	if r, ok := c.Delivered(ctx, feature.Message{Chat: feature.Chat{User: aliceID}, Sender: aliceID, Name: "Alice S", Text: "water the plants"}); !ok || r.Mentioned || r.Message.Name != "Alice S" || r.Members != nil {
		t.Fatalf("DM allowed by number: %+v %v", r, ok)
	}
	if _, ok := c.Delivered(ctx, feature.Message{Chat: feature.Chat{GroupID: groupID}, Sender: bobID, Text: "hello all"}); !ok {
		t.Fatal("a group member not allowed to DM was dropped")
	}
	for _, m := range []feature.Message{
		{Chat: feature.Chat{GroupID: "other"}, Sender: aliceID, Text: "secret words"},
		{Chat: feature.Chat{User: bobID}, Sender: bobID, Text: "secret words"},
	} {
		if _, ok := c.Delivered(ctx, m); ok {
			t.Errorf("delivered %+v", m)
		}
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok := newClient("x", allow.Policy{}, nil).Delivered(gone, feature.Message{Text: "secret words"}); ok {
		t.Error("delivered while not connected")
	}
	out := logs.String()
	for _, want := range []string{"delivered message dropped: its sender is not in the group\n",
		"delivered message dropped: its sender may no longer DM the bot (SIGNAL_DM_USERS)\n",
		"delivered message dropped: not connected to signal-cli after 10s\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in logs %q", want, out)
		}
	}
	if strings.Contains(out, "secret") || strings.Contains(out, "plants") {
		t.Errorf("text logged: %q", out)
	}
}

// A reaction reaches the core as an event, with whether the message was the
// bot's; a removal says so. The bot's own reactions, a stranger's in a DM
// and one before the bot's ID is known don't reach it, and none is logged.
func TestReactions(t *testing.T) {
	logs := captureLogs(t)
	c := newClient("x", only(aliceID), nil)
	react := func(from, where, target string, remove bool) string {
		return `{` + from + `,"dataMessage":{` + where + `"reaction":{"emoji":"👍","targetAuthorUuid":"` + target + `","targetSentTimestamp":1700,"isRemove":` + map[bool]string{true: "true", false: "false"}[remove] + `}}}`
	}
	if _, ok := c.event(parse(t, react(fromBob, inGroup+",", botID, false))); ok {
		t.Error("a reaction reached the core before the bot's ID was known")
	}
	connected(c)
	r, ok := c.event(parse(t, react(fromBob, inGroup+",", botID, false)))
	want := feature.Event{Chat: feature.Chat{GroupID: groupID}, By: feature.Person{ID: bobID, Name: "Bob"},
		Reaction: &feature.Reaction{Emoji: "👍", Author: botID, Bot: true, Sent: 1700}}
	if h, isH := r.(bot.Happened); !ok || !isH || !reflect.DeepEqual(h.Event, want) {
		t.Fatalf("reaction %+v", r)
	}
	r, ok = c.event(parse(t, react(`"sourceUuid":"`+aliceID+`"`, "", bobID, true)))
	if h, isH := r.(bot.Happened); !ok || !isH || !h.Event.Reaction.Removed || h.Event.Reaction.Bot || h.Event.Reaction.Author != bobID || h.Event.Chat.User != aliceID {
		t.Fatalf("removal in a DM %+v", r)
	}
	for _, env := range []string{
		react(`"sourceUuid":"`+botID+`"`, inGroup+",", aliceID, false), // its own
		react(fromBob, "", botID, false),                               // a stranger's DM
	} {
		if r, ok := c.event(parse(t, env)); ok {
			t.Errorf("%s reached the core: %+v", env, r)
		}
	}
	if logs.String() != "" {
		t.Errorf("logged %q", logs.String())
	}
}

// Mentions in a quoted message are names, as in a message, never U+FFFC;
// the bot's own is dropped.
func TestQuoteMentions(t *testing.T) {
	c := newClient("x", allow.Policy{}, nil)
	e := parse(t, `{`+fromBob+`,"dataMessage":{"message":"and?",`+atBot+`,`+inGroup+`,"quote":{"authorUuid":"`+aliceID+`","text":"￼ ask ￼","mentions":[{"uuid":"`+botID+`","start":0,"length":1},{"uuid":"`+bobID+`","name":"Bob","start":6,"length":1}]}}}`)
	if q := c.message(e, botID, false).Quote; q == nil || q.Text != "ask @Bob" {
		t.Fatalf("quote %+v", q)
	}
}

// An edit is the message as it now reads, named by the original's
// timestamp, and adds nothing to recent; a delete for everyone forgets the
// original's attachments and tells the core.
func TestEditAndDelete(t *testing.T) {
	captureLogs(t)
	c := newClient("x", allow.Policy{}, nil)
	c.id.Store(botID)
	clock := time.Unix(1000, 0)
	c.recent.now = func() time.Time { return clock }
	png := `"attachments":[{"contentType":"image/png","id":"a1","size":5}]`
	orig := parse(t, `{`+fromBob+`,"timestamp":100,"dataMessage":{"message":"hi all",`+png+`,`+inGroup+`}}`)
	if r, ok := c.event(orig); !ok {
		t.Fatalf("original: %+v", r)
	}
	clock = clock.Add(time.Hour)
	edit := parse(t, `{`+fromBob+`,"timestamp":200,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":200,"message":"￼ hi all",`+atBot+`,`+png+`,`+inGroup+`}}}`)
	r, ok := c.event(edit)
	in, isIn := r.(bot.Incoming)
	if !ok || !isIn {
		t.Fatalf("edit: %+v %v", r, ok)
	}
	m, ok := in.Load(context.Background(), func(string, string) {})
	if !ok || m.Text != "hi all" || m.Timestamp != 100 || m.Edited != 200 || !m.Addressed || m.Chat.GroupID != groupID {
		t.Fatalf("edit message %+v", m)
	}
	if e := c.recent.byKey[recentKey("g:"+groupID, bobID, 100)]; len(c.recent.order) != 1 || !e.at.Equal(time.Unix(1000, 0)) {
		t.Fatalf("the edit touched recent: %v, at %v", c.recent.order, e.at)
	}
	del := parse(t, `{`+fromBob+`,"timestamp":300,"dataMessage":{"timestamp":300,"remoteDelete":{"targetTimestamp":100},`+inGroup+`}}`)
	r, ok = c.event(del)
	if d, isDel := r.(bot.Deleted); !ok || !isDel || d != (bot.Deleted{Chat: feature.Chat{GroupID: groupID}, Sender: bobID, Sent: 100, At: math.MaxInt64}) {
		t.Fatalf("delete: %+v %v", r, ok)
	}
	if _, ok := c.recent.get("g:"+groupID, bobID, 100); ok || len(c.recent.order) != 0 {
		t.Fatal("the deleted message's attachments are remembered")
	}
}

// Someone mentioned only in the quote is learned, so the model's @Name for
// them becomes a mention.
func TestQuoteMentionsLearned(t *testing.T) {
	c := newClient("x", allow.Policy{}, nil)
	c.names.replace([]contact{{UUID: aliceID, GivenName: "Carol"}})
	e := parse(t, `{`+fromBob+`,"dataMessage":{"message":"and?",`+atBot+`,`+inGroup+`,"quote":{"authorUuid":"`+bobID+`","text":"￼ check","mentions":[{"uuid":"`+aliceID+`","number":"`+aliceID+`","name":"`+aliceID+`","start":0,"length":1}]}}}`)
	if q := c.message(e, botID, false).Quote; q.Text != "@Carol check" {
		t.Fatalf("quote %q", q.Text)
	}
	var learned []string
	c.people(e, botID, func(name, id string) { learned = append(learned, name+" "+id) })
	if !reflect.DeepEqual(learned, []string{"Bob " + bobID, "Carol " + aliceID}) {
		t.Fatalf("learned %v", learned)
	}
}

// Deletes and edits count whoever the bot answers: a delete or edit from
// someone not (or no longer) in SIGNAL_DM_USERS forgets the original,
// and keeps nothing new. A group admin's delete forgets the target's.
func TestDeletesAndEditsFromAnyone(t *testing.T) {
	captureLogs(t)
	c := newClient("x", only(aliceID), nil)
	c.id.Store(botID)
	dm := feature.Chat{User: bobID}
	del := parse(t, `{`+fromBob+`,"timestamp":300,"dataMessage":{"timestamp":300,"remoteDelete":{"targetTimestamp":100}}}`)
	if r, ok := c.event(del); !ok || r != (bot.Deleted{Chat: dm, Sender: bobID, Sent: 100, At: math.MaxInt64}) {
		t.Fatalf("delete from someone not allowed: %+v %v", r, ok)
	}
	edit := parse(t, `{`+fromBob+`,"timestamp":200,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":200,"message":"new words"}}}`)
	if r, ok := c.event(edit); !ok || r != (bot.Deleted{Chat: dm, Sender: bobID, Sent: 100, At: 200}) {
		t.Fatalf("edit from someone not allowed: %+v %v", r, ok)
	}

	c.recent.add("g:"+groupID, bobID, 100, []attachment{{ID: "a1", ContentType: "image/png", Size: 5}})
	admin := parse(t, `{"sourceUuid":"`+aliceID+`","timestamp":400,"dataMessage":{"timestamp":400,`+inGroup+`,"adminDelete":{"targetAuthorUuid":"`+bobID+`","targetAuthor":"`+bobID+`","targetSentTimestamp":100,"targetTimestamp":100}}}`)
	if r, ok := c.event(admin); !ok || r != (bot.Deleted{Chat: feature.Chat{GroupID: groupID}, Sender: bobID, Sent: 100, At: math.MaxInt64}) {
		t.Fatalf("admin delete: %+v %v", r, ok)
	}
	if _, ok := c.recent.get("g:"+groupID, bobID, 100); ok {
		t.Fatal("the admin-deleted message's attachments are remembered")
	}
	adminDM := parse(t, `{"sourceUuid":"`+aliceID+`","timestamp":400,"dataMessage":{"timestamp":400,"adminDelete":{"targetAuthorUuid":"`+bobID+`","targetSentTimestamp":100,"targetTimestamp":100}}}`)
	if r, ok := c.event(adminDM); ok {
		t.Fatalf("an admin delete outside a group: %+v", r)
	}
}

// A delete or edit the account made on a linked device names one of the
// bot's messages: in a DM by its destination, in a group by its group.
// Other syncs, and a sync from anyone else, are nothing to the bot.
func TestSyncedDeletesAndEdits(t *testing.T) {
	c := newClient("x", allow.Policy{}, nil)
	c.id.Store(botID)
	self := `"sourceUuid":"` + botID + `","timestamp":900`
	for _, tc := range []struct {
		name, env string
		want      bot.Received
	}{
		{"delete in a DM", `{` + self + `,"syncMessage":{"sentMessage":{"timestamp":900,"destination":"+1555","destinationUuid":"` + aliceID + `","remoteDelete":{"targetTimestamp":800}}}}`,
			bot.Deleted{Chat: feature.Chat{User: aliceID}, Bot: true, Sent: 800, At: math.MaxInt64}},
		{"delete in a group", `{` + self + `,"syncMessage":{"sentMessage":{"timestamp":900,"groupInfo":{"groupId":"` + groupID + `","type":"DELIVER"},"remoteDelete":{"targetTimestamp":800}}}}`,
			bot.Deleted{Chat: feature.Chat{GroupID: groupID}, Bot: true, Sent: 800, At: math.MaxInt64}},
		{"edit", `{` + self + `,"syncMessage":{"sentMessage":{"timestamp":900,"destinationUuid":"` + aliceID + `","editMessage":{"targetSentTimestamp":800,"dataMessage":{"message":"new"}}}}}`,
			bot.Deleted{Chat: feature.Chat{User: aliceID}, Bot: true, Sent: 800, At: math.MaxInt64}},
		{"a message sent from the phone", `{` + self + `,"syncMessage":{"sentMessage":{"timestamp":900,"destinationUuid":"` + aliceID + `","message":"hi"}}}`, nil},
		{"read receipts", `{` + self + `,"syncMessage":{"readMessages":[{"sender":"` + aliceID + `","timestamp":1}]}}`, nil},
		{"from someone else", `{"sourceUuid":"` + bobID + `","syncMessage":{"sentMessage":{"destinationUuid":"` + aliceID + `","remoteDelete":{"targetTimestamp":800}}}}`, nil},
	} {
		r, ok := c.event(parse(t, tc.env))
		if ok != (tc.want != nil) || ok && r != tc.want {
			t.Errorf("%s: got %+v %v", tc.name, r, ok)
		}
	}
}

// A DM from someone SIGNAL_DM_USERS refuses, whose DM holds a DM pass
// (Watch.Passed), is handed on marked Pass, as an allowed DM is, and so
// are their edits and reactions there; without the pass it is refused as
// ever. Someone allowed is never marked, and the core's refusal of a
// passed DM is logged as the gate's.
func TestDMPass(t *testing.T) {
	logs := captureLogs(t)
	c := newClient("x", only(aliceID), nil)
	c.names.refreshedAt = time.Now() // so loading names doesn't try the socket
	connected(c)
	holding := true
	c.Watch(bot.Watch{Passed: func(ch feature.Chat) bool { return holding && ch == feature.Chat{User: bobID} }})
	load := func(env string) (feature.Message, bool) {
		t.Helper()
		r, ok := c.event(parse(t, env))
		in, isIn := r.(bot.Incoming)
		if !ok || !isIn {
			t.Fatalf("%s: %+v %v", env, r, ok)
		}
		return in.Load(context.Background(), func(string, string) {})
	}
	if m, ok := load(`{` + fromBob + `,"timestamp":100,"dataMessage":{"timestamp":100,"message":"/story"}}`); !ok || !m.Pass || !m.Addressed || m.Text != "/story" {
		t.Errorf("a passed DM loaded as %+v %v", m, ok)
	}
	if m, ok := load(`{` + fromBob + `,"timestamp":200,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":200,"message":"/story 2"}}}`); !ok || !m.Pass || m.Edited != 200 {
		t.Errorf("a passed edit loaded as %+v %v", m, ok)
	}
	if m, ok := load(`{"sourceUuid":"` + aliceID + `","dataMessage":{"message":"hi"}}`); !ok || m.Pass {
		t.Errorf("an allowed DM loaded as %+v %v", m, ok)
	}
	react := `{` + fromBob + `,"dataMessage":{"reaction":{"emoji":"👍","targetAuthorUuid":"` + botID + `","targetSentTimestamp":5}}}`
	if r, ok := c.event(parse(t, react)); !ok || !r.(bot.Happened).Event.Pass || !r.(bot.Happened).Event.Reaction.Bot {
		t.Errorf("a passed reaction: %+v %v", r, ok)
	}
	if out := logs.String(); out != "" {
		t.Errorf("logged %q", out)
	}
	c.RefuseDM(feature.Chat{User: bobID})
	if out := logs.String(); !strings.Contains(out, "a DM from "+bobID+" ignored: SIGNAL_DM_USERS doesn't allow it") {
		t.Errorf("RefuseDM logged %q", out)
	}

	holding = false
	if r, ok := c.event(parse(t, `{`+fromBob+`,"dataMessage":{"message":"/story"}}`)); ok {
		t.Errorf("a DM with no pass reached the core: %+v", r)
	}
	if r, ok := c.event(parse(t, react)); ok {
		t.Errorf("a reaction with no pass reached the core: %+v", r)
	}
	edit := `{` + fromBob + `,"timestamp":300,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":300,"message":"x"}}}`
	if r, ok := c.event(parse(t, edit)); !ok || r != (bot.Deleted{Chat: feature.Chat{User: bobID}, Sender: bobID, Sent: 100, At: 300}) {
		t.Errorf("an edit with no pass: %+v %v", r, ok)
	}
}

// A DM whose sender only a lookup can decide waits in its slot; refused
// there, a DM pass still lets it in, marked.
func TestDMPassInTheSlot(t *testing.T) {
	captureLogs(t)
	c := newClient("x", allow.Parse("admins"), nil) // the lookup fails: no admin
	c.names.refreshedAt = time.Now()
	connected(c)
	c.Watch(bot.Watch{Passed: func(ch feature.Chat) bool { return ch == feature.Chat{User: bobID} }})
	r, ok := c.event(parse(t, `{`+fromBob+`,"dataMessage":{"message":"/story"}}`))
	in, isIn := r.(bot.Incoming)
	if !ok || !isIn {
		t.Fatalf("%+v %v", r, ok)
	}
	if m, ok := in.Load(context.Background(), func(string, string) {}); !ok || !m.Pass || !m.Addressed {
		t.Errorf("loaded as %+v %v", m, ok)
	}
}

// With the default roles-based gate, a sender with no admin check cached
// is undecided on the reader; a reaction or an edit in a DM holding a DM
// pass still reaches the core, marked Pass, and with no pass is dropped
// as before.
func TestDMPassUndecided(t *testing.T) {
	captureLogs(t)
	c := newClient("x", allow.Parse("admins mods"), nil)
	c.names.refreshedAt = time.Now()
	connected(c)
	holding := true
	c.Watch(bot.Watch{Passed: func(ch feature.Chat) bool { return holding && ch == feature.Chat{User: bobID} }})
	if _, known := c.dmQuick(bobID); known {
		t.Fatal("bob's admin check is cached")
	}
	react := `{` + fromBob + `,"dataMessage":{"reaction":{"emoji":"👍","targetAuthorUuid":"` + botID + `","targetSentTimestamp":5}}}`
	if r, ok := c.event(parse(t, react)); !ok || !r.(bot.Happened).Event.Pass {
		t.Errorf("a passed reaction, undecided: %+v %v", r, ok)
	}
	edit := `{` + fromBob + `,"timestamp":300,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":300,"message":"/story 2"}}}`
	r, ok := c.event(parse(t, edit))
	in, isIn := r.(bot.Incoming)
	if !ok || !isIn {
		t.Fatalf("a passed edit, undecided: %+v %v", r, ok)
	}
	if m, ok := in.Load(context.Background(), func(string, string) {}); !ok || !m.Pass || m.Edited != 300 {
		t.Errorf("a passed edit loaded as %+v %v", m, ok)
	}

	holding = false
	if r, ok := c.event(parse(t, react)); ok {
		t.Errorf("a reaction with no pass, undecided: %+v", r)
	}
	if r, ok := c.event(parse(t, edit)); !ok || r != (bot.Deleted{Chat: feature.Chat{User: bobID}, Sender: bobID, Sent: 100, At: 300}) {
		t.Errorf("an edit with no pass, undecided: %+v %v", r, ok)
	}
}
