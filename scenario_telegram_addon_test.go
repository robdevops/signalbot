//go:build !notelegram

package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	ext "github.com/robdevops/signalbot/addon"
)

// An addon with dm_from_groups, its chats listing the group by ID, on a
// bot whose TELEGRAM_DM_USERS lets neither Alice nor Bob DM it. A DM pass
// is given only when the addon uses the person's DM:
//   - Bob presses a button of the addon's in the group, whose call never
//     touches his DM: no pass, his DM still refused, nothing of him saved;
//   - Alice's /story in the group: the addon posts to her DM, which is
//     sent: a pass, and her /story in the DM then reaches the addon, while
//     her plain chat there is dropped and never reaches the model;
//   - Bob's /story in the group: his first DM fails (he never started the
//     bot), the addon's report hears so and it offers him the deep link
//     in the group instead: a pass, so the link's /start story, once he
//     presses Start, runs /story in his DM.
func TestTelegramAddonDMPass(t *testing.T) {
	self, _ := json.Marshal(os.Args[0])
	cfg := `{"mcpServers":{"game":{"command":` + string(self) + `,"args":["-test.run=^TestTelegramDMAddonProcess$","dmaddon"],` +
		`"chat_commands":{"story":{"tool":"story","direct":true},"lobby":{"tool":"lobby","direct":true}},` +
		`"addon":{"chats":["` + tgGroup + `"],"dms":true,"post":true,"dm_from_groups":true}}}}`
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	h := startTelegram(t, map[string]string{"MCP_CONFIG": path, "TELEGRAM_DM_USERS": "3333333", "STATE_DIRECTORY": state})
	h.mu.Lock()
	h.noDM = map[string]bool{tgBob: true}
	h.mu.Unlock()
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(h.logText())
		}
	})
	to := func(chat string) []tgCall {
		var out []tgCall
		for _, c := range h.callsTo("sendMessage") {
			if fmt.Sprint(c.Params["chat_id"]) == chat {
				out = append(out, c)
			}
		}
		return out
	}
	saved := func() string {
		b, _ := os.ReadFile(filepath.Join(state, "mcp.json"))
		return string(b)
	}
	inAliceDM := `"chat":{"id":1111111,"type":"private","first_name":"Alice"}`
	inBobDM := `"chat":{"id":2222222,"type":"private","first_name":"Bob"}`
	command := func(from, text string) {
		h.send("message", from+","+tgInGroup+`,"text":`+jsonString(text)+`,"entities":[{"type":"bot_command","offset":0,"length":`+strconv.Itoa(len(text))+`}]`)
	}

	// Bob presses the lobby's button: no pass, and nothing of him kept.
	command(tgFromBob, "/lobby")
	h.waitFor("the lobby", func() bool { return len(to(tgGroup)) == 1 })
	lobby := to(tgGroup)[0]
	h.mu.Lock()
	h.nextID++
	n := h.nextID
	h.mu.Unlock()
	h.updates <- fmt.Sprintf(`{"update_id":%d,"callback_query":{"id":"cb1",%s,"message":{"message_id":%d,"date":%d,%s},"data":"join"}}`,
		n, tgFromBob, lobby.ID, time.Now().Unix(), tgInGroup)
	h.waitFor("the press answered", func() bool { return strings.Contains(h.logText(), "a press called pressed: ok") })
	h.send("message", tgFromBob+","+inBobDM+`,"text":"/story"`)
	h.waitFor("Bob's DM refused", func() bool {
		return strings.Contains(h.logText(), "Telegram: a DM from "+tgBob+" ignored: TELEGRAM_DM_USERS doesn't allow it")
	})
	h.waitFor("the state saved", func() bool { return strings.Contains(saved(), `"leases"`) })
	if s := saved(); strings.Contains(s, tgBob) || strings.Contains(s, `"pass"`) || strings.Contains(h.logText(), "DM pass given") {
		t.Fatalf("a press that never touched the DM kept something: %s", s)
	}

	// Alice's DM is sent: a pass.
	command(tgFromAlice, "/story")
	h.waitFor("the pass given", func() bool { return strings.Contains(h.logText(), "MCP server game: a DM pass given, for 24h") })
	if got := to(tgAlice); len(got) != 1 || got[0].Params["text"] != "Chapter one." {
		t.Fatalf("to Alice %+v", got)
	}
	h.send("message", tgFromAlice+","+inAliceDM+`,"text":"hello, what's the weather?"`)
	h.send("message", tgFromAlice+","+inAliceDM+`,"text":"/story"`)
	h.waitFor("the addon's answer in Alice's DM", func() bool { return len(to(tgAlice)) == 2 })
	if n := len(h.requests()); n != 0 {
		t.Fatalf("the model was asked %d times", n)
	}

	// Bob's DM fails; the addon offers him the link: a pass, and the link
	// works once he presses Start.
	command(tgFromBob, "/story")
	h.waitFor("the link offered in the group", func() bool { return len(to(tgGroup)) == 2 })
	if got := to(tgGroup)[1].Params["text"]; got != "Open https://t.me/botty_bot?start=story to play." {
		t.Fatalf("the group post %q", got)
	}
	h.waitFor("Bob's pass", func() bool {
		return strings.Count(h.logText(), "MCP server game: a DM pass given, for 24h") == 2 && strings.Contains(saved(), tgBob)
	})
	h.mu.Lock()
	delete(h.noDM, tgBob) // he pressed Start
	h.mu.Unlock()
	h.send("message", tgFromBob+","+inBobDM+`,"text":"/start story"`)
	h.waitFor("the story in Bob's DM", func() bool {
		got := to(tgBob)
		return len(got) == 2 && got[1].Params["text"] == "Chapter one."
	})

	out := h.logText()
	if strings.Count(out, "MCP server game: a report called report: ok") != 2 || !strings.Contains(out, "Telegram: received dm (DM pass)") || strings.Contains(out, "weather") || strings.Contains(out, "Bob") || strings.Contains(out, "Alice") {
		t.Fatalf("logs:\n%s", out)
	}
	if n := len(h.requests()); n != 0 {
		t.Fatalf("the model was asked %d times", n)
	}
}

// TestTelegramDMAddonProcess is not a scenario: run as a subprocess with
// the argument "dmaddon", it is the "game" addon of TestTelegramAddonDMPass,
// a stdio MCP server with an outbox. Its tools are for the bot only. story,
// in a group, posts "Chapter one." to the context's DM with report as its
// report, and answers nothing; in a DM it answers "Chapter one.". lobby
// answers with a Join button, whose press calls pressed, which only says
// so. report, for a post not sent, posts the DM link with ?start=story in
// the group the story was asked for in, and says it offered it. It exits
// when its stdin closes.
func TestTelegramDMAddonProcess(t *testing.T) {
	if flag.Arg(0) != "dmaddon" {
		return
	}
	bot := map[string]any{ext.KeyVisibility: []string{"bot"}}
	var out sync.Mutex
	write := func(v any) {
		b, _ := json.Marshal(v)
		out.Lock()
		defer out.Unlock()
		fmt.Println(string(b))
	}
	var ops []ext.Op
	group, link := "", ""
	queue := func(o ext.Op) {
		o.ID = "op" + strconv.Itoa(len(ops))
		ops = append(ops, o)
		write(map[string]any{"jsonrpc": "2.0", "method": "notifications/resources/updated", "params": map[string]string{"uri": ext.OutboxURI}})
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(nil, 8<<20)
	for sc.Scan() {
		var req struct {
			ID     *int64 `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
				Meta      struct {
					Context ext.Context `json:"io.github.robdevops.signalbot/context"`
				} `json:"_meta"`
				URI string `json:"uri"`
			} `json:"params"`
		}
		json.Unmarshal(sc.Bytes(), &req)
		if req.ID == nil {
			continue
		}
		var result any = map[string]any{}
		p := req.Params
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18", "serverInfo": map[string]string{"name": "game", "title": "Game", "version": "1"},
				"capabilities": map[string]any{"tools": map[string]any{}, "resources": map[string]bool{"subscribe": true},
					"experimental": map[string]any{ext.KeyAddon: map[string]int{"version": 1}}}}
		case "tools/list":
			var tools []any
			for _, name := range []string{"story", "lobby", "pressed", "report"} {
				tools = append(tools, map[string]any{"name": name, "inputSchema": map[string]string{"type": "object"}, "_meta": bot})
			}
			result = map[string]any{"tools": tools}
		case "tools/call":
			result = ext.Result{Content: []ext.Content{}}
			switch c := p.Meta.Context; p.Name {
			case "story":
				if !c.Group {
					result = ext.Text("Chapter one.")
				} else if c.DM != "" {
					group, link = c.Chat, c.DMLink
					queue(ext.Op{Op: "post", Chat: c.DM, Text: "Chapter one.", Report: "report"})
				}
			case "lobby":
				result = ext.Result{Content: []ext.Content{{Type: "text", Text: "Lobby"}},
					Meta: &ext.ResultMeta{Buttons: [][]ext.Button{{{Label: "Join", Data: "join"}}}, OnPress: "pressed"}}
			case "pressed":
				result = ext.Text("Joined")
			case "report":
				var r ext.Report
				json.Unmarshal(p.Arguments, &r)
				if !r.Sent && r.Reason == ext.ReportFailed && group != "" {
					queue(ext.Op{Op: "post", Chat: group, Text: "Open " + link + "?start=story to play."})
					result = ext.Result{Content: []ext.Content{}, Meta: &ext.ResultMeta{LinkOffered: true}}
				}
			}
		case "resources/subscribe":
		case "resources/read":
			from, _ := strconv.Atoi(strings.TrimPrefix(p.URI, ext.OutboxURI+"/"))
			from = min(max(from, 0), len(ops))
			page, _ := json.Marshal(ext.Page{Cursor: strconv.Itoa(len(ops)), Ops: ops[from:]})
			result = map[string]any{"contents": []any{map[string]string{"uri": p.URI, "mimeType": "application/json", "text": string(page)}}}
		}
		write(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	}
	os.Exit(0)
}
