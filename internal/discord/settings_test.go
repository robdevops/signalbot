package discord

import (
	"strings"
	"testing"
)

// A reload's DISCORD_DM_USERS decides who may DM the bot from then on.
func TestReadSettings(t *testing.T) {
	logs := captureLogs(t)
	t.Setenv("DISCORD_DM_USERS", "none")
	c := New(nil)
	c.ReadSettings()
	if !c.dm.None() || strings.Contains(logs.String(), "is now: ") {
		t.Fatalf("before: %s, logs %s", c.dm.Get(), logs)
	}
	t.Setenv("DISCORD_DM_USERS", "all")
	c.ReadSettings()
	if !c.dm.Get().All || !strings.Contains(logs.String(), "who may DM the bot is now: ") {
		t.Errorf("after: %s, logs %s", c.dm.Get(), logs)
	}
}
