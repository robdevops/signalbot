package mcp

import (
	"strings"
	"testing"
)

// The bot's reload reaches the addons that offered to take it, and no
// other; how each went is logged, without an error's own text.
func TestReload(t *testing.T) {
	h, log := startAddon(t, `{"mcpServers":{"good":`+addonServer("reload", `{"chats":["all"]}`, "")+
		`,"bad":`+addonServer("badreload", `{"chats":["all"]}`, "")+
		`,"old":`+addonServer("addon", `{"chats":["all"]}`, "")+`}}`)
	h.Reload(t.Context())
	got := log.String()
	for _, want := range []string{
		"<5>MCP server good reloaded\n",
		"<4>MCP server bad failed to reload: rpc error -32603\n",
		"<5>MCP server old doesn't take a reload, so it is left as it is\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
	if strings.Contains(got, "Bob") {
		t.Errorf("the error's text was logged: %q", got)
	}
}
