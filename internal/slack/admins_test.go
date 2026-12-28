package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/bot"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/allow"
)

// adminAlice is users.info's answer for Alice as a workspace admin.
const adminAlice = `"user":{"name":"alice","is_admin":true,"profile":{"display_name":"Alice"}}`

// dmFrom is a DM event from user, numbered n, with their name, so only
// the gate asks users.info.
func dmFrom(user string, n int) envelope {
	name := map[string]string{alice: "Alice", bob: "Bob"}[user]
	return ev(fmt.Sprintf(`{"type":"message","channel":"D0%sDM","channel_type":"im","user":%q,"text":"hi","ts":"1700000000.%06d","user_profile":{"display_name":%q}}`, user[1:5], user, n, name))
}

// load is rs's one Incoming loaded, and whether Load kept it; "none" if
// the reader dropped it.
func load(t *testing.T, rs []bot.Received) string {
	t.Helper()
	if len(rs) == 0 {
		return "none"
	}
	in, ok := rs[0].(bot.Incoming)
	if !ok {
		t.Fatalf("got %T", rs[0])
	}
	if m, ok := in.Load(context.Background(), func(string, string) {}); ok {
		return m.Text
	}
	return "refused"
}

// By default a workspace admin's DM is answered, asking users.info once
// in its slot, and a stranger's isn't, logged by their ID alone; once
// known, the stranger is refused on the reader, without a slot.
func TestDMDefaultAdmins(t *testing.T) {
	logs := captureLogs(t)
	f := newFake(t)
	f.infos = map[string]string{alice: adminAlice}
	c := connected(f.client(t))
	c.dm = func() allow.Policy { return allow.Parse("") }
	if got := load(t, c.events(dmFrom(alice, 1))); got != "hi" {
		t.Fatalf("Alice: %s", got)
	}
	if got := load(t, c.events(dmFrom(alice, 2))); got != "hi" {
		t.Fatalf("Alice again: %s", got)
	}
	if n := len(f.callsTo("users.info")); n != 1 {
		t.Fatalf("users.info asked %d times", n)
	}
	if got := load(t, c.events(dmFrom(bob, 3))); got != "refused" {
		t.Fatalf("Bob: %s", got)
	}
	if got := load(t, c.events(dmFrom(bob, 4))); got != "none" {
		t.Fatalf("Bob again: %s", got)
	}
	want := "Slack: a DM from slack:" + bob + " ignored: SLACK_DM_USERS doesn't allow it; add the ID to SLACK_DM_USERS to allow DMs from them\n"
	if l := logs.String(); l != want { // once per sender
		t.Fatalf("log %q", l)
	}
	// In a channel anyone is answered, with no lookup.
	n := len(f.callsTo("users.info"))
	if got := load(t, c.events(ev(`{"type":"message","channel":"C0CHANNEL1","channel_type":"channel","user":"UBOB00001","text":"<@UBOT00001> hi","ts":"1700000000.000005"}`))); got != "hi" {
		t.Fatalf("Bob in a channel: %s", got)
	}
	if len(f.callsTo("users.info")) != n {
		t.Fatal("users.info asked for a channel message")
	}
}

// A listed ID, with "slack:" or without, is answered with no lookup; "none"
// refuses everyone on the reader, an admin too; "mods" alone lets no one
// by role, as Slack has none for a bot.
func TestDMListed(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		value      string
		alice, bob string
	}{
		{bob, "none", "hi"},
		{"slack:" + bob, "none", "hi"},
		{"none", "none", "none"},
		{"mods", "none", "none"},
		{"all", "hi", "hi"},
		{"admins, " + bob, "hi", "hi"},
	} {
		f := newFake(t)
		f.infos = map[string]string{alice: adminAlice}
		c := connected(f.client(t))
		c.dm = func() allow.Policy { return allow.Parse(tc.value) }
		a, b := load(t, c.events(dmFrom(alice, 1))), load(t, c.events(dmFrom(bob, 2)))
		if a != tc.alice || b != tc.bob {
			t.Errorf("%q: Alice %s, Bob %s", tc.value, a, b)
		}
		if n := len(f.callsTo("users.info")); n != 0 && !strings.Contains(tc.value, "admins") {
			t.Errorf("%q: users.info asked %d times", tc.value, n)
		}
	}
}

// A failed lookup refuses, with a warning naming no one, and is not kept,
// so the next DM asks again.
func TestDMLookupFails(t *testing.T) {
	logs := captureLogs(t)
	f := newFake(t)
	f.infos = map[string]string{alice: adminAlice}
	c := connected(f.client(t))
	c.dm = func() allow.Policy { return allow.Parse("") }
	f.fail("users.info", "internal_error")
	if got := load(t, c.events(dmFrom(alice, 1))); got != "refused" {
		t.Fatalf("got %s", got)
	}
	if l := logs.String(); !strings.Contains(l, "Slack: users.info failed, so a DM's user is taken for no admin: users.info: internal_error\n") || strings.Count(l, alice) != 1 {
		t.Fatalf("log %q", l)
	}
	if got := load(t, c.events(dmFrom(alice, 2))); got != "hi" {
		t.Fatalf("again: %s", got)
	}
}

// An admin of another workspace, in a channel shared with the bot's, is no
// admin of the bot's; one of the same Enterprise Grid org is.
func TestDMOtherWorkspace(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	f.infos = map[string]string{
		alice: `"user":{"name":"alice","team_id":"T2","is_owner":true,"enterprise_user":{"enterprise_id":"E1"}}`,
		bob:   `"user":{"name":"bob","team_id":"T3","is_admin":true}`,
	}
	c := connected(f.client(t))
	c.team.Store([2]string{"T1", "E1"})
	c.dm = func() allow.Policy { return allow.Parse("") }
	if a, b := load(t, c.events(dmFrom(alice, 1))), load(t, c.events(dmFrom(bob, 2))); a != "hi" || b != "refused" {
		t.Fatalf("Alice %s, Bob %s", a, b)
	}
	f.infos[bob] = `"user":{"name":"bob","team_id":"T1","is_stranger":true,"is_primary_owner":true}`
	c.verdicts = verdicts{}
	if b := load(t, c.events(dmFrom(bob, 3))); b != "refused" {
		t.Fatalf("a stranger: %s", b)
	}
}

// A slash command in a DM is gated as a DM message is; in a channel it
// isn't. The envelope was acknowledged either way.
func TestDMSlashCommand(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	c := connected(f.client(t))
	c.dm = func() allow.Policy { return allow.Parse("") }
	dm := envelope{Type: "slash_commands", EnvelopeID: "e1", Payload: json.RawMessage(`{"command":"/hello","channel_id":"D0BOBDM01","user_id":"UBOB00001"}`)}
	if got := load(t, c.events(dm)); got != "refused" {
		t.Fatalf("first: %s", got)
	}
	if got := load(t, c.events(dm)); got != "none" {
		t.Fatalf("again: %s", got)
	}
	in := envelope{Type: "slash_commands", EnvelopeID: "e2", Payload: json.RawMessage(`{"command":"/hello","channel_id":"C0CHANNEL1","user_id":"UBOB00001"}`)}
	if got := load(t, c.events(in)); got != "/hello" {
		t.Fatalf("channel: %s", got)
	}
}

// A reaction or a press in a DM, decided on the reader, counts only a
// listed user or one with a fresh admin verdict; in a channel, anyone's.
func TestDMReactionsAndPresses(t *testing.T) {
	logs := captureLogs(t)
	f := newFake(t)
	f.infos = map[string]string{alice: adminAlice}
	c := connected(f.client(t))
	c.dm = func() allow.Policy { return allow.Parse("") }
	c.watch.Store(true)
	c.mu.Lock()
	c.noteIM(alice, "D0ALICEDM1")
	c.mu.Unlock()
	react := func(ch string) []bot.Received {
		return c.events(ev(`{"type":"reaction_added","user":"UALICE001","reaction":"thumbsup","item_user":"UBOT00001","item":{"type":"message","channel":"` + ch + `","ts":"1700000100.000001"}}`))
	}
	press := func(ch string) []bot.Received {
		return c.events(envelope{Type: "interactive", Payload: json.RawMessage(`{"type":"block_actions","user":{"id":"UALICE001","name":"alice"},"channel":{"id":"` + ch + `"},
			"container":{"message_ts":"1700000100.000001"},"actions":[{"value":"x"}]}`)})
	}
	if len(react("D0ALICEDM1")) != 0 || len(press("D0ALICEDM1")) != 0 {
		t.Fatal("handed on without a verdict")
	}
	if len(react(channel)) != 1 {
		t.Fatal("a channel's reaction dropped")
	}
	if len(f.callsTo("users.info")) != 0 {
		t.Fatal("asked users.info on the reader")
	}
	if len(press(channel)) != 1 { // looks her name up, in the background
		t.Fatal("a channel's press dropped")
	}
	if got := load(t, c.events(dmFrom(alice, 1))); got != "hi" {
		t.Fatalf("DM: %s", got)
	}
	if len(react("D0ALICEDM1")) != 1 || len(press("D0ALICEDM1")) != 1 {
		t.Fatal("dropped with a fresh verdict")
	}
	if strings.Contains(logs.String(), "Alice") {
		t.Fatalf("a name logged: %q", logs.String())
	}
}

// Delivered to a DM goes while its user may DM the bot, asked afresh, and
// is dropped, naming no one, once they may not or Slack can't say;
// Reachable says the same from the verdict kept.
func TestDeliveredToDM(t *testing.T) {
	logs := captureLogs(t)
	f := newFake(t)
	f.infos = map[string]string{alice: adminAlice}
	c := connected(f.client(t))
	c.dm = func() allow.Policy { return allow.Parse("") }
	ctx := context.Background()
	msg := feature.Message{Chat: feature.Chat{User: "slack:" + alice}, Sender: "slack:" + alice, Text: "hi"}
	if _, ok := c.Delivered(ctx, msg); !ok {
		t.Fatal("dropped for an admin")
	}
	if !c.Reachable(ctx, msg.Chat) || c.Reachable(ctx, feature.Chat{User: "slack:" + bob}) {
		t.Fatal("Reachable")
	}
	f.mu.Lock()
	f.infos[alice] = `"user":{"name":"alice"}`
	f.mu.Unlock()
	if _, ok := c.Delivered(ctx, msg); ok {
		t.Fatal("delivered once Alice is no admin")
	}
	f.fail("users.info", "internal_error")
	if _, ok := c.Delivered(ctx, msg); ok {
		t.Fatal("delivered when Slack couldn't say")
	}
	l := logs.String()
	if strings.Count(l, "delivered message dropped: its sender may no longer DM the bot (SLACK_DM_USERS)\n") != 2 || strings.Contains(l, alice) || strings.Contains(l, "Alice") {
		t.Fatalf("log %q", l)
	}
	c.dm = func() allow.Policy { return allow.Parse(alice) }
	if _, ok := c.Delivered(ctx, msg); !ok {
		t.Fatal("dropped for a listed user")
	}
}

// The bot may post on its own in a DM (a feed's alert) only while
// SLACK_DM_USERS allows its user: listed, or "all", with no lookup; else a
// workspace admin, by the verdict kept 10 minutes, asking users.info once
// it is stale. A failed lookup refuses, with a warning naming no one.
func TestReachableDM(t *testing.T) {
	logs := captureLogs(t)
	ctx := context.Background()
	aliceDM := feature.Chat{User: "slack:" + alice}
	for _, v := range []string{alice, "slack:" + alice, "all", "admins, " + alice} {
		f := newFake(t)
		c := connected(f.client(t))
		c.dm = func() allow.Policy { return allow.Parse(v) }
		if !c.Reachable(ctx, aliceDM) {
			t.Fatalf("%q: Alice's DM", v)
		}
		if n := len(f.callsTo("users.info")); n != 0 {
			t.Fatalf("%q: users.info asked %d times", v, n)
		}
	}
	f := newFake(t)
	f.infos = map[string]string{alice: adminAlice}
	c := connected(f.client(t))
	c.dm = func() allow.Policy { return allow.Parse("none") }
	if c.Reachable(ctx, aliceDM) {
		t.Fatal("none: Alice's DM")
	}

	c.dm = func() allow.Policy { return allow.Parse("") }
	if !c.Reachable(ctx, aliceDM) || !c.Reachable(ctx, aliceDM) || c.Reachable(ctx, feature.Chat{User: "slack:" + bob}) {
		t.Fatal("by default, an admin's DM only")
	}
	if n := len(f.callsTo("users.info")); n != 2 {
		t.Fatalf("users.info asked %d times", n)
	}
	f.mu.Lock()
	f.infos[alice] = `"user":{"name":"alice"}`
	f.mu.Unlock()
	stale(c, alice)
	if c.Reachable(ctx, aliceDM) {
		t.Fatal("Alice's DM once she is no admin and her verdict is stale")
	}

	stale(c, alice)
	f.fail("users.info", "internal_error")
	if c.Reachable(ctx, aliceDM) {
		t.Fatal("reachable when the lookup failed")
	}
	if l := logs.String(); !strings.Contains(l, "Slack: users.info failed, so a DM's user is taken for no admin") || strings.Contains(l, alice) || strings.Contains(l, "Alice") {
		t.Fatalf("logs %q", l)
	}
}

// stale makes user's kept verdict an admin's, asked past verdictAge.
func stale(c *Client, user string) {
	c.verdicts.mu.Lock()
	defer c.verdicts.mu.Unlock()
	c.verdicts.m[user] = verdict{admin: true, at: time.Now().Add(-verdictAge - time.Second)}
}

// Groups marks every channel Admin for a workspace admin and none for
// anyone else, Mod never; a failed lookup marks none, naming no one.
func TestGroupsAdmin(t *testing.T) {
	logs := captureLogs(t)
	f := newFake(t)
	f.infos = map[string]string{alice: adminAlice}
	f.convs = map[string]string{" ": `"channels":[{"id":"C0CHANNEL1","name":"team"}]`, bob + " ": `"channels":[{"id":"C0CHANNEL1","name":"team"}]`}
	c := connected(f.client(t))
	for _, tc := range []struct {
		user  string
		admin bool
	}{{alice, true}, {bob, false}} {
		gs, err := c.Groups(context.Background(), "slack:"+tc.user)
		if err != nil || !reflect.DeepEqual(gs, []feature.Group{{ID: "slack:" + channel, Name: "#team", Admin: tc.admin}}) {
			t.Fatalf("%s: %+v %v", tc.user, gs, err)
		}
	}
	c.verdicts = verdicts{}
	f.fail("users.info", "internal_error")
	gs, _ := c.Groups(context.Background(), "slack:"+alice)
	if len(gs) != 1 || gs[0].Admin {
		t.Fatalf("groups %+v", gs)
	}
	if l := logs.String(); !strings.Contains(l, "taken for no admin of their channels") || strings.Contains(l, alice) {
		t.Fatalf("log %q", l)
	}
}

// The verdicts kept are bounded, stale ones dropped first, and go stale
// after verdictAge.
func TestVerdictsBounded(t *testing.T) {
	var v verdicts
	now := time.Now()
	for i := range verdictMax {
		v.put(fmt.Sprint(i), true, now)
	}
	v.m["0"] = verdict{true, time.Now().Add(-verdictAge - time.Second)}
	if _, ok := v.get("0"); ok {
		t.Fatal("a stale verdict believed")
	}
	v.put("new", false, now)
	if len(v.m) != verdictMax {
		t.Fatalf("%d kept", len(v.m))
	}
	v.put("newer", true, now)
	if admin, ok := v.get("newer"); !ok || !admin || len(v.m) != 1 {
		t.Fatalf("%d kept", len(v.m))
	}
}

// The startup log says only that no one may DM the bot.
func TestDMStartupLog(t *testing.T) {
	logs := captureLogs(t)
	for _, v := range []string{"", "all", "none", "admins " + alice} {
		t.Setenv("SLACK_DM_USERS", v)
		New(nil)
	}
	want := "Slack: DMs are off: SLACK_DM_USERS is none; the bot answers only in channels\n"
	if l := logs.String(); l != want {
		t.Fatalf("log %q", l)
	}
}

// A lookup asked before another, answering after it, doesn't replace the
// later one's verdict: a demoted admin's slow old answer can't let them
// back in for another verdictAge.
func TestVerdictOlderAnswerLoses(t *testing.T) {
	var v verdicts
	now := time.Now()
	v.put(alice, false, now)
	v.put(alice, true, now.Add(-time.Second))
	if admin, ok := v.get(alice); !ok || admin {
		t.Fatalf("admin %v, ok %v", admin, ok)
	}
	v.put(alice, true, now.Add(time.Second))
	if admin, _ := v.get(alice); !admin {
		t.Fatal("a newer answer not kept")
	}
}

// Before auth.test has said which workspace is the bot's, no one is its
// admin, and nothing is kept; Groups waits for it, and without it marks
// no channel Admin.
func TestAdminBeforeConnected(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	f.infos = map[string]string{alice: adminAlice}
	c := f.client(t)
	if u, err := c.userInfo(context.Background(), alice); err != nil || u.admin {
		t.Fatalf("%+v %v", u, err)
	}
	if _, ok := c.verdicts.get(alice); ok {
		t.Fatal("a verdict kept before auth.test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if admin, err := c.isAdmin(ctx, alice); err == nil || admin {
		t.Fatalf("admin %v, err %v", admin, err)
	}
	connected(c)
	if admin, err := c.isAdmin(context.Background(), alice); err != nil || !admin {
		t.Fatalf("connected: admin %v, err %v", admin, err)
	}
}

// An edit of a DM is gated as the DM is: a stranger's is dropped, an
// admin's goes on.
func TestDMEditGated(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	f.infos = map[string]string{alice: adminAlice}
	c := connected(f.client(t))
	c.dm = func() allow.Policy { return allow.Parse("") }
	edit := func(user string) envelope {
		return ev(fmt.Sprintf(`{"type":"message","subtype":"message_changed","channel":"D0%sDM","channel_type":"im","ts":"1700000001.000001",
			"message":{"user":%q,"text":"hi again","ts":"1700000000.000001"},"previous_message":{"user":%q,"text":"hi","ts":"1700000000.000001"}}`, user[1:5], user, user))
	}
	if got := load(t, c.events(edit(bob))); got != "refused" {
		t.Fatalf("Bob: %s", got)
	}
	if got := load(t, c.events(edit(bob))); got != "none" {
		t.Fatalf("Bob again: %s", got)
	}
	if got := load(t, c.events(edit(alice))); got != "hi again" {
		t.Fatalf("Alice: %s", got)
	}
}

// A DM, slash command, reaction or press from someone SLACK_DM_USERS
// refuses, whose DM holds a DM pass (Watch.Passed), is handed on marked
// Pass, decided on the reader or in the slot; without it, refused as ever.
func TestDMPass(t *testing.T) {
	logs := captureLogs(t)
	f := newFake(t)
	c := connected(f.client(t))
	c.dm = func() allow.Policy { return allow.Parse("") } // admins: Alice isn't one, and a lookup decides
	c.watch.Store(true)
	holding := true
	c.Watch(bot.Watch{Events: true, Passed: func(ch feature.Chat) bool { return holding && ch == feature.Chat{User: "slack:" + alice} }})
	c.mu.Lock()
	c.noteIM(alice, "D0ALICEDM1")
	c.mu.Unlock()
	loaded := func(rs []bot.Received) feature.Message {
		t.Helper()
		if len(rs) != 1 {
			t.Fatalf("got %+v", rs)
		}
		m, ok := rs[0].(bot.Incoming).Load(context.Background(), func(string, string) {})
		if !ok {
			t.Fatal("refused")
		}
		return m
	}
	if m := loaded(c.events(dmFrom(alice, 1))); !m.Pass || !m.Addressed { // in the slot
		t.Fatalf("a passed DM %+v", m)
	}
	if m := loaded(c.events(dmFrom(alice, 2))); !m.Pass { // on the reader, known refused
		t.Fatalf("a passed DM, decided on the reader %+v", m)
	}
	slash := envelope{Type: "slash_commands", EnvelopeID: "e1", Payload: json.RawMessage(`{"command":"/story","channel_id":"D0ALICEDM1","user_id":"` + alice + `"}`)}
	if m := loaded(c.events(slash)); !m.Pass || m.Text != "/story" {
		t.Fatalf("a passed slash command %+v", m)
	}
	react := func() []bot.Received {
		return c.events(ev(`{"type":"reaction_added","user":"` + alice + `","reaction":"thumbsup","item_user":"UBOT00001","item":{"type":"message","channel":"D0ALICEDM1","ts":"1700000100.000001"}}`))
	}
	press := func() []bot.Received {
		return c.events(envelope{Type: "interactive", Payload: json.RawMessage(`{"type":"block_actions","user":{"id":"` + alice + `","name":"alice"},"channel":{"id":"D0ALICEDM1"},
			"container":{"message_ts":"1700000100.000001"},"actions":[{"value":"x"}]}`)})
	}
	if rs := react(); len(rs) != 1 || !rs[0].(bot.Happened).Event.Pass {
		t.Fatalf("a passed reaction %+v", rs)
	}
	if rs := press(); len(rs) != 1 || !rs[0].(bot.Pressed).Press.Pass {
		t.Fatalf("a passed press %+v", rs)
	}
	if strings.Contains(logs.String(), "a DM from") {
		t.Fatalf("logged %q", logs)
	}
	c.RefuseDM(feature.Chat{User: "slack:" + alice})
	if !strings.Contains(logs.String(), "Slack: a DM from slack:"+alice+" ignored: SLACK_DM_USERS doesn't allow it") {
		t.Fatalf("RefuseDM logged %q", logs)
	}
	holding = false
	if got := load(t, c.events(dmFrom(alice, 3))); got != "none" {
		t.Fatalf("a DM with no pass: %s", got)
	}
	if len(react()) != 0 || len(press()) != 0 {
		t.Fatal("a reaction or press with no pass handed on")
	}
}
