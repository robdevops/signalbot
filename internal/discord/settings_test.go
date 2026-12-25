package discord

import "testing"

// A reload's DISCORD_DM_USERS decides who may DM the bot from then on.
func TestReloadedDMUsers(t *testing.T) {
	captureLogs(t)
	t.Setenv("DISCORD_DM_USERS", "none")
	c := New(nil)
	if !c.dm().None() {
		t.Error("before: not none")
	}
	t.Setenv("DISCORD_DM_USERS", "all")
	if !c.dm().All {
		t.Error("after: not all")
	}
}
