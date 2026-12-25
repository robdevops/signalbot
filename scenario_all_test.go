//go:build !nosignal && !notelegram && !nodiscord && !noslack

package main

// The bot on all four networks at once: one process, each network's fakes.

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// startAll starts the bot on all four networks, with their fakes and more
// settings, and returns once it is up on each.
func startAll(t *testing.T, more map[string]string) (*harness, *tgHarness, *dcHarness, *slHarness) {
	tg := &tgHarness{t: t, updates: make(chan string, 64), nextID: 100}
	tgAPI := httptest.NewServer(http.HandlerFunc(tg.serveAPI))
	t.Cleanup(tgAPI.Close)
	dc := &dcHarness{t: t, events: make(chan string, 64), nextID: 1300000000000000000}
	dcAPI := httptest.NewServer(http.HandlerFunc(dc.serveAPI))
	t.Cleanup(dcAPI.Close)
	sl := &slHarness{t: t}
	slAPI := httptest.NewServer(http.HandlerFunc(sl.serveAPI))
	t.Cleanup(slAPI.Close)
	env := map[string]string{
		"TELEGRAM_BOT_TOKEN": tgToken, "TELEGRAM_DM_USERS": tgAlice, "TELEGRAM_API_URL": tgAPI.URL,
		"DISCORD_BOT_TOKEN": dcToken, "DISCORD_API_URL": dcAPI.URL, "DISCORD_DM_USERS": dcBob,
		"SLACK_BOT_TOKEN": slToken, "SLACK_APP_TOKEN": slAppToken, "SLACK_API_URL": slAPI.URL, "SLACK_DM_USERS": slAlice,
	}
	maps.Copy(env, more)
	h := startBot(t, world{Env: env})
	h.waitLog("networks: signal, telegram, discord, slack")
	h.waitLog("Telegram: connected as @botty_bot")
	h.waitLog("Discord: connected as botty")
	h.waitLog("Slack: connected as @botty")
	return h, tg, dc, sl
}

// With every network set, one bot answers on each, and each chat only on
// its own network: a DM on Signal, Telegram, Discord and Slack, each
// answered there and nowhere else, and each logged as its network's.
func TestScenarioAllNetworks(t *testing.T) {
	h, tg, dc, sl := startAll(t, nil)
	if s := h.ask(fromAlice("hello on Signal")); s.Recipient != idAlice || s.Message != "ok" {
		t.Fatalf("Signal: sent %+v", s)
	}
	tg.send("message", tgFromAlice+","+tgInDM+`,"text":"hello on Telegram"`)
	if c := tg.waitCalls("sendMessage", 1)[0].Params; c["chat_id"] != tgAlice || c["text"] != "ok" {
		t.Fatalf("Telegram: sent %+v", c)
	}
	dc.send("MESSAGE_CREATE", `{"id":"$ID","type":0,`+dcInDM+`,`+dcFromBob+`,"content":"hello on Discord"}`)
	if c := dc.waitCalls("POST /channels/"+dcDM+"/messages", 1)[0].Body; c["content"] != "ok" {
		t.Fatalf("Discord: sent %+v", c)
	}
	sl.message(slAlice, "D0ALICEDM1", "hello on Slack")
	if c := sl.waitCalls("chat.postMessage", 1)[0]; c.Params["channel"] != "D0ALICEDM1" || c.Params["text"] != "ok" {
		t.Fatalf("Slack: sent %+v", c.Params)
	}
	// Each answer went only where it was asked: one send on each network.
	h.noMoreSends()
	if n := len(tg.callsTo("sendMessage")); n != 1 {
		t.Errorf("%d Telegram sends", n)
	}
	if n := len(sl.callsTo("chat.postMessage")); n != 1 {
		t.Errorf("%d Slack sends", n)
	}
	posts := 0
	for _, r := range dc.routes() {
		if strings.HasPrefix(r, "POST /channels/") && strings.HasSuffix(r, "/messages") {
			posts++
		}
	}
	if posts != 1 {
		t.Errorf("%d Discord sends", posts)
	}
	// The core's lines about each chat say its network.
	for _, net := range []string{"Signal", "Telegram", "Discord", "Slack"} {
		h.waitLog(net + ": received dm")
		h.waitLog(net + ": reply ")
	}
	for _, l := range h.logLines() {
		for _, secret := range []string{"SECRET-test-token", slToken, slAppToken} {
			if strings.Contains(l.Text, secret) {
				t.Fatalf("a token was logged: %q", l.Text)
			}
		}
	}
}

// An addon's video over 4 MiB, larger than any line a plain MCP server may
// write, plays in the chat it is posted in, on each network: on Signal an
// attachment, on Telegram sendVideo with the text as its caption, on
// Discord a file beside the text, and on Slack a file shared after it.
func TestScenarioAddonVideo(t *testing.T) {
	self, _ := json.Marshal(os.Args[0])
	cfg := `{"mcpServers":{"game":{"command":` + string(self) + `,"args":["-test.run=^TestDMAddonProcess$","dmaddon"],` +
		`"chat_commands":{"video":{"tool":"video","direct":true}},"addon":{"dms":true,"post":true}}}}`
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	h, tg, dc, sl := startAll(t, map[string]string{"MCP_CONFIG": path})
	const text = "Watch the garden."

	s := h.ask(fromAlice("/video"))
	if s.Message != text || len(s.Attachments) != 1 || !strings.HasPrefix(s.Attachments[0], "data:video/mp4;filename=garden.mp4;base64,dnZ2") || len(s.Attachments[0]) < scenarioVideo*4/3 {
		t.Fatalf("Signal: %q with %d attachments", s.Message, len(s.Attachments))
	}
	tg.send("message", tgFromAlice+","+tgInDM+`,"text":"/video"`)
	if c := tg.waitCalls("sendVideo", 1)[0]; c.Params["caption"] != text || c.Params["supports_streaming"] != "true" || len(c.Files) != 1 {
		t.Fatalf("Telegram: %+v", c)
	}
	dc.send("MESSAGE_CREATE", `{"id":"$ID","type":0,`+dcInDM+`,`+dcFromBob+`,"content":"/video"}`)
	if c := dc.waitCalls("POST /channels/"+dcDM+"/messages", 1)[0]; c.Body["content"] != text || c.Files["garden.mp4"] != scenarioVideo {
		t.Fatalf("Discord: %+v", c)
	}
	sl.message(slAlice, "D0ALICEDM1", "/video")
	if c := sl.waitCalls("files.completeUploadExternal", 1)[0]; c.Params["channel_id"] != "D0ALICEDM1" {
		t.Fatalf("Slack: %+v", c.Params)
	}
	if c := sl.callsTo("chat.postMessage"); len(c) != 1 || c[0].Params["text"] != text {
		t.Fatalf("Slack: posted %+v", c)
	}
	if n := len(tg.callsTo("sendMessage")); n != 0 {
		t.Errorf("%d Telegram messages besides", n)
	}
	for _, l := range h.logLines() {
		if strings.Contains(l.Text, "without its video") || strings.Contains(l.Text, "garden") {
			t.Fatalf("logged %q", l.Text)
		}
	}
}
