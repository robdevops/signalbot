//go:build !noslack

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An addon with dm_from_groups, its chats listing a Slack channel by ID,
// on a bot whose SLACK_DM_USERS lets neither Alice nor Bob DM it. A DM pass is given
// only when the addon uses the person's DM, and the channel takes it back:
//   - Bob presses a button of the addon's in the channel, whose call never
//     touches his DM: no pass, and his DM is still refused;
//   - Alice's /story in the channel: the addon posts to her DM, which is
//     sent: a pass, and her /story in the DM then reaches the addon, while
//     her plain chat there is dropped and never reaches the model;
//   - Alice leaves the channel: the pass is taken back, and her DM is
//     refused again.
func TestSlackAddonDMPass(t *testing.T) {
	self, _ := json.Marshal(os.Args[0])
	cfg := `{"mcpServers":{"game":{"command":` + string(self) + `,"args":["-test.run=^TestDMAddonProcess$","dmaddon"],` +
		`"chat_commands":{"story":{"tool":"story","direct":true},"lobby":{"tool":"lobby","direct":true}},` +
		`"addon":{"chats":["slack:` + slChannel + `"],"dms":true,"post":true,"dm_from_groups":true}}}}`
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	h := startSlackWith(t, map[string]string{"MCP_CONFIG": path, "SLACK_DM_USERS": "U0NOBODY1", "STATE_DIRECTORY": state})
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(h.logText())
		}
	})
	to := func(channel string) []slCall {
		var out []slCall
		for _, c := range h.callsTo("chat.postMessage") {
			if c.Params["channel"] == channel {
				out = append(out, c)
			}
		}
		return out
	}
	saved := func() string {
		b, _ := os.ReadFile(filepath.Join(state, "mcp.json"))
		return string(b)
	}
	slash := func(user, channel, command string) {
		h.envelope("slash_commands", `{"command":"`+command+`","text":"","channel_id":"`+channel+`","user_id":"`+user+`"}`)
	}
	h.waitLog("MCP server game: version 1")

	// Bob presses the lobby's button: no pass.
	slash(slBob, slChannel, "/lobby")
	h.waitFor("the lobby", func() bool { return len(to(slChannel)) == 1 })
	lobby := to(slChannel)[0]
	value := ""
	blocks, _ := lobby.Params["blocks"].([]any)
	for _, b := range blocks {
		if m, _ := b.(map[string]any); m["type"] == "actions" {
			els, _ := m["elements"].([]any)
			if len(els) > 0 {
				value, _ = els[0].(map[string]any)["value"].(string)
			}
		}
	}
	if value == "" {
		t.Fatalf("no button in %v", lobby.Params)
	}
	h.envelope("interactive", `{"type":"block_actions","user":{"id":"`+slBob+`","name":"bob"},"channel":{"id":"`+slChannel+`"},`+
		`"container":{"type":"message","message_ts":"1700000100.000001"},"message":{"ts":"1700000100.000001"},"actions":[{"action_id":"b0_0","value":`+jsonStr(value)+`}]}`)
	h.waitLog("a press called pressed: ok")
	h.message(slBob, "D0BOBDM001", "/story")
	h.waitLog("Slack: a DM from slack:" + slBob + " ignored: SLACK_DM_USERS doesn't allow it")
	if s := saved(); strings.Contains(s, `"pass"`) || strings.Contains(h.logText(), "DM pass given") {
		t.Fatalf("a press that never touched the DM gave a pass: %s", s)
	}

	// Alice's DM is sent: a pass.
	slash(slAlice, slChannel, "/story")
	h.waitLog("MCP server game: a DM pass given, for 24h")
	if got := to("D0ALICEDM1"); len(got) != 1 || got[0].Params["text"] != "Chapter one." {
		t.Fatalf("to Alice %+v", got)
	}
	h.waitFor("the pass saved", func() bool { return strings.Contains(saved(), `"pass"`) })
	h.message(slAlice, "D0ALICEDM1", "hello, what's the weather?")
	slash(slAlice, "D0ALICEDM1", "/story")
	h.waitFor("the addon's answer in Alice's DM", func() bool { return len(to("D0ALICEDM1")) == 2 })
	if got := to("D0ALICEDM1")[1].Params["text"]; got != "Chapter one." {
		t.Fatalf("the answer %q", got)
	}

	// Alice leaves the channel: the pass is taken back.
	h.envelope("events_api", `{"event":{"type":"member_left_channel","channel":"`+slChannel+`","user":"`+slAlice+`"}}`)
	h.waitLog("MCP server game: 1 DM pass(es) taken back: left the group")
	h.waitFor("the pass gone from the state", func() bool { return !strings.Contains(saved(), `"pass"`) })
	h.message(slAlice, "D0ALICEDM1", "/story")
	h.waitLog("Slack: a DM from slack:" + slAlice + " ignored: SLACK_DM_USERS doesn't allow it")

	out := h.logText()
	if !strings.Contains(out, "Slack: received dm (DM pass)") || strings.Contains(out, "weather") || strings.Contains(out, "Bob") || strings.Contains(out, "Alice") {
		t.Fatalf("logs:\n%s", out)
	}
	if n := len(to("D0ALICEDM1")); n != 2 {
		t.Fatalf("%d posts to Alice's DM", n)
	}
	if n := len(h.requests()); n != 0 {
		t.Fatalf("the model was asked %d times", n)
	}
}
