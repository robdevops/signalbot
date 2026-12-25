package slack

import "testing"

// A reload's SLACK_DM_USERS decides who may DM the bot from then on.
func TestReloadedDMUsers(t *testing.T) {
	captureLogs(t)
	t.Setenv("SLACK_DM_USERS", "none")
	c := New(nil)
	if !c.dm().None() {
		t.Error("before: not none")
	}
	t.Setenv("SLACK_DM_USERS", "all")
	if !c.dm().All {
		t.Error("after: not all")
	}
}
