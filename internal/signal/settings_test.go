package signal

import (
	"strings"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/bot"
	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/allow"
)

// After a reload, SIGNAL_DM_USERS and SIGNAL_GROUP_IDS decide at once who is
// answered, and a group listed only now isn't one the bot was just added to.
func TestReloadedSettings(t *testing.T) {
	logs := captureLogs(t)
	f := newFake(t)
	f.set("listGroups", twoGroups)
	c := newClient(f.sock, allow.Parse("none"), nil)
	c.dm = allow.Live(config.Env, "SIGNAL_DM_USERS")
	c.groupIDs = func() groupSet { return parseGroups(config.Env("SIGNAL_GROUP_IDS", "")) }
	t.Setenv("SIGNAL_DM_USERS", "none")
	t.Setenv("SIGNAL_GROUP_IDS", groupID)
	c.grouped = groupID
	c.names.minRefresh = time.Millisecond
	c.Watch(bot.Watch{Events: true})
	got, _ := run(t, c, f)
	loaded := func(id string) func() bool {
		return func() bool { c.members.mu.Lock(); defer c.members.mu.Unlock(); _, ok := c.members.known[id]; return ok }
	}
	eventually(t, "the first members", loaded(groupID))
	if c.dmAllowed(t.Context(), aliceID) || c.groupIDs().has(otherID) {
		t.Fatal("allowed before the reload")
	}
	t.Setenv("SIGNAL_DM_USERS", aliceID)
	t.Setenv("SIGNAL_GROUP_IDS", groupID+","+otherID)
	c.Reload()
	if !c.dmAllowed(t.Context(), aliceID) || c.dmAllowed(t.Context(), bobID) || !c.groupIDs().has(otherID) {
		t.Fatal("not allowed after the reload")
	}
	eventually(t, "the new group's members", loaded(otherID))
	c.members.changed(otherID, feature.Person{ID: bobID}, false)
	time.Sleep(50 * time.Millisecond)
	for len(got) > 0 {
		if e, ok := (<-got).(bot.Happened); ok {
			t.Errorf("reported %+v", e)
		}
	}
	if out := logs.String(); !strings.Contains(out, "groups (2): ") || strings.Contains(out, aliceID) {
		t.Errorf("logs %s", out)
	}
	n := len(logs.String())
	c.Reload()
	if more := logs.String()[n:]; strings.Contains(more, "groups (") {
		t.Errorf("nothing changed, but logged %s", more)
	}
}
