//go:build !notelegram

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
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
	cfg := `{"mcpServers":{"game":{"command":` + string(self) + `,"args":["-test.run=^TestDMAddonProcess$","dmaddon"],` +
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

func TestTelegramAddonHighlightsPictureChoice(t *testing.T) {
	self, _ := json.Marshal(os.Args[0])
	cfg := `{"mcpServers":{"game":{"command":` + string(self) + `,"args":["-test.run=^TestDMAddonProcess$","dmaddon"],` +
		`"chat_commands":{"picture":{"tool":"picture","direct":true}},"addon":{"dms":true,"post":true}}}}`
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

	h.send("message", tgFromAlice+","+tgInDM+`,"text":"/picture"`)
	photo := h.waitCalls("sendPhoto", 1)[0]
	if photo.Params["caption"] != "A garden." || !strings.Contains(fmt.Sprint(photo.Params["reply_markup"]), "keep") {
		t.Fatalf("sent picture %+v", photo)
	}
	h.mu.Lock()
	h.nextID++
	update := h.nextID
	h.mu.Unlock()
	h.updates <- fmt.Sprintf(`{"update_id":%d,"callback_query":{"id":"photo-choice",%s,"message":{"message_id":%d,"date":%d,%s},"data":"keep"}}`,
		update, tgFromAlice, photo.ID, time.Now().Unix(), tgInDM)

	edit := h.waitCalls("editMessageReplyMarkup", 1)[0].Params
	wantMarkup := map[string]any{"inline_keyboard": []any{[]any{map[string]any{
		"text": "✓ Keep", "callback_data": "keep", "style": "primary",
	}}}}
	if edit["message_id"] != float64(photo.ID) || !reflect.DeepEqual(edit["reply_markup"], wantMarkup) {
		t.Fatalf("button edit %+v", edit)
	}
}
