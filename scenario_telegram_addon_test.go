//go:build !nosignal && !notelegram

package main

// This file needs both networks' builds: its addon is the Signal
// scenarios' (TestScenarioAddonProcess, scenario_fakes_test.go).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An addon with dm_from_groups, its chats listing the group by ID, gives
// Bob, whom TELEGRAM_DM_USERS refuses, a DM pass when he uses its command
// in the group: in his DM its command then reaches it, while anything
// else, plain chat for the model included, is dropped as any refused DM
// is, and the model is never asked.
func TestTelegramAddonDMPass(t *testing.T) {
	self, _ := json.Marshal(os.Args[0])
	cfg := `{"mcpServers":{"game":{"command":` + string(self) + `,"args":["-test.run=^TestScenarioAddonProcess$","addon"],` +
		`"chat_commands":{"game":{"tool":"game","direct":true}},` +
		`"addon":{"chats":["` + tgGroup + `"],"dms":true,"post":true,"dm_from_groups":true}}}}`
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startTelegram(t, map[string]string{"MCP_CONFIG": path})
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(h.logText())
		}
	})
	toBob := func() int {
		n := 0
		for _, m := range []string{"sendMessage", "sendPhoto"} {
			for _, c := range h.callsTo(m) {
				if c.Params["chat_id"] == tgBob {
					n++
				}
			}
		}
		return n
	}
	inBobDM := `"chat":{"id":2222222,"type":"private","first_name":"Bob"}`

	// Before he uses it in the group, his DM is refused.
	h.send("message", tgFromBob+","+inBobDM+`,"text":"/game"`)
	h.waitFor("Bob's DM refused", func() bool {
		return strings.Contains(h.logText(), "Telegram: a DM from "+tgBob+" ignored: TELEGRAM_DM_USERS doesn't allow it")
	})
	h.send("message", tgFromBob+","+tgInGroup+`,"text":"/game","entities":[{"type":"bot_command","offset":0,"length":5}]`)
	h.waitFor("the pass given", func() bool { return strings.Contains(h.logText(), "MCP server game: a DM pass given, for 24h") })
	h.send("message", tgFromBob+","+inBobDM+`,"text":"/game"`)
	h.waitFor("the addon's answer in Bob's DM", func() bool { return toBob() == 1 })
	h.send("message", tgFromBob+","+inBobDM+`,"text":"hello, what's the weather?"`)
	h.send("message", tgFromBob+","+inBobDM+`,"text":"/intro"`)
	// The DM's messages are handled in order in its slot, so once this one
	// is answered, the two before it were handled, and refused.
	h.send("message", tgFromBob+","+inBobDM+`,"text":"/game on"`)
	h.waitFor("the DMs handled", func() bool { return toBob() >= 2 })
	if n := toBob(); n != 2 {
		t.Fatalf("%d sends to Bob", n)
	}
	if n := len(h.requests()); n != 0 {
		t.Fatalf("the model was asked %d times", n)
	}
	out := h.logText()
	if !strings.Contains(out, "Telegram: received dm (DM pass)") || strings.Contains(out, "weather") || strings.Contains(out, "Bob") {
		t.Fatalf("logs:\n%s", out)
	}
}
