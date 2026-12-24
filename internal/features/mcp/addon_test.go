package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/png"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/feature/featuretest"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// Group IDs as Signal names them, a Telegram one, and a Discord and a
// Slack channel's.
var (
	groupA    = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	groupB    = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	telegram  = "-1001234567890"
	discordCh = "discord:123456789012345678"
	slackCh   = "slack:C0123ABCDE"
)

// addonTools is what the fake addon lists: who each tool is for, by its
// _meta.
var addonTools = map[string]string{
	"play":     `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"lobby":    `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"pressed":  `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"both":     `{"io.github.robdevops.signalbot/visibility":["model","bot"]}`,
	"plain":    ``,
	"app":      `{"ui":{"visibility":["app"]}}`,
	"app_too":  `{"ui":{"visibility":["model","app"]},"io.github.robdevops.signalbot/visibility":["model","bot"]}`,
	"context":  `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"pics":     `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"big":      `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"fail":     `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"rpcfail":  `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"hang":     `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"huge":     `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"env":      `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"empty":    `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"spawn":    `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"round":    `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"guess":    `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"dmplay":   `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"dmreport": `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"queue":    `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"epoch":    `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
	"crash":    `{"io.github.robdevops.signalbot/visibility":["bot"]}`,
}

// TestAddonProcess is not a real test: run as a subprocess with the
// argument "addon" (or "plain", which doesn't speak the extension, or
// "reload" or "badreload", an addon that takes a reload, or refuses the
// one it gets, or "sleep", a process it starts that only sleeps), it is a stdio MCP server
// with addonTools and an outbox (see fakeOutbox). It answers calls at
// once, each on its own, echoes every line it gets to stderr, and exits
// when its stdin closes.
func TestAddonProcess(t *testing.T) {
	mode := flag.Arg(0)
	switch mode {
	case "addon", "plain", "reload", "badreload":
	case "sleep":
		time.Sleep(time.Hour)
		os.Exit(0)
	default:
		return
	}
	var out sync.Mutex
	reply := func(id int64, result string) {
		out.Lock()
		defer out.Unlock()
		fmt.Printf(`{"jsonrpc":"2.0","id":%d,%s}`+"\n", id, result)
	}
	box := &fakeOutbox{nonce: "a", notify: func() {
		out.Lock()
		defer out.Unlock()
		fmt.Println(`{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"signalbot://outbox/x"}}`)
	}}
	text := func(s string) string {
		b, _ := json.Marshal(s)
		return `"result":{"content":[{"type":"text","text":` + string(b) + `}]}`
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(nil, 8<<20)
	for sc.Scan() {
		fmt.Fprintln(os.Stderr, sc.Text())
		var req struct {
			ID     *int64 `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string            `json:"name"`
				Arguments map[string]string `json:"arguments"`
				Meta      json.RawMessage   `json:"_meta"`
				URI       string            `json:"uri"`
				Caps      struct {
					Experimental map[string]struct{ Version int } `json:"experimental"`
				} `json:"capabilities"`
			} `json:"params"`
		}
		json.Unmarshal(sc.Bytes(), &req)
		if req.Method == "notifications/cancelled" {
			fakeLog("cancelled " + string(sc.Bytes()))
		}
		if req.ID == nil {
			continue
		}
		id, p := *req.ID, req.Params
		switch req.Method {
		case "initialize":
			caps := `{"tools":{}}`
			if mode != "plain" && p.Caps.Experimental[ext.KeyAddon].Version == 1 { // only if offered
				caps = `{"tools":{},"resources":{"subscribe":true},"experimental":{"io.github.robdevops.signalbot/addon":{"version":1}}}`
				if mode != "addon" {
					caps = strings.Replace(caps, `"version":1`, `"version":1,"reload":true`, 1)
				}
			}
			reply(id, `"result":{"protocolVersion":"`+protocol+`","capabilities":`+caps+`,"serverInfo":{"name":"game","title":"Game","version":"1"}}`)
		case "tools/list":
			var list []string
			for _, n := range slices.Sorted(maps.Keys(addonTools)) {
				t := `{"name":"` + n + `","inputSchema":{"type":"object"}`
				if m := addonTools[n]; m != "" {
					t += `,"_meta":` + m
				}
				list = append(list, t+"}")
			}
			reply(id, `"result":{"tools":[`+strings.Join(list, ",")+`]}`)
		case "tools/call":
			go func() {
				switch p.Name {
				case "play":
					var meta map[string]ext.Context
					json.Unmarshal(p.Meta, &meta)
					reply(id, text("you said "+p.Arguments["args"]+"\n{"+meta[ext.KeyContext].Sender+"} plays"))
				case "context":
					reply(id, text(string(p.Meta)))
				case "pics":
					pic := `{"type":"image","mimeType":"image/png","data":"` + tinyPNG() + `"}`
					reply(id, `"result":{"content":[`+pic+`,{"type":"image","data":"eA=="},`+pic+`,`+pic+`]}`)
				case "big":
					reply(id, `"result":{"content":[{"type":"image","data":"`+tinyPNG()+`"},{"type":"image","data":"`+noisePNG()+`"},{"type":"text","text":"two"}]}`)
				case "fail":
					reply(id, `"result":{"content":[{"type":"text","text":"Alice's secret broke"}],"isError":true}`)
				case "rpcfail":
					reply(id, `"error":{"code":-32000,"message":"Bob's secret broke"}`)
				case "hang":
				case "huge":
					out.Lock()
					fmt.Println(strings.Repeat("x", 5<<20))
					out.Unlock()
				case "env":
					var names []string
					for _, kv := range os.Environ() {
						k, _, _ := strings.Cut(kv, "=")
						names = append(names, k)
					}
					slices.Sort(names)
					reply(id, text(strings.Join(names, ",")))
				case "empty":
					reply(id, `"result":{"content":[]}`)
				case "lobby":
					reply(id, `"result":{"content":[{"type":"text","text":"Starts in 60s"}],"_meta":{"io.github.robdevops.signalbot/buttons":[[{"label":"▶️ Start","data":"start:g1"}]],"io.github.robdevops.signalbot/onPress":"pressed"}}`)
				case "pressed":
					var meta map[string]ext.Context
					json.Unmarshal(p.Meta, &meta)
					reply(id, text(p.Arguments["press"]+" by {"+meta[ext.KeyContext].Sender+"}"))
				case "round", "guess", "queue", "epoch", "crash", "dmplay", "dmreport":
					reply(id, box.call(p.Name, p.Arguments, p.Meta))
				case "spawn":
					cmd := exec.Command(os.Args[0], "-test.run=^TestAddonProcess$", "sleep")
					cmd.Start()
					reply(id, text(strconv.Itoa(cmd.Process.Pid)))
				default:
					reply(id, text("called "+p.Name))
				}
			}()
		case ext.MethodReload:
			fakeLog("reload in " + mode)
			if mode == "badreload" {
				reply(id, `"error":{"code":-32603,"message":"Bob's file broke"}`)
				continue
			}
			reply(id, `"result":{}`)
		case "resources/subscribe":
			fakeLog("subscribed")
			reply(id, `"result":{}`)
		case "resources/read":
			go func() { reply(id, box.read(p.URI)) }()
		default:
			reply(id, `"result":{}`)
		}
	}
	os.Exit(0)
}

// noisePNG is a PNG of noise, over 2 MB.
func noisePNG() string {
	im := image.NewRGBA(image.Rect(0, 0, 800, 800))
	r := rand.New(rand.NewPCG(1, 2))
	for i := range im.Pix {
		im.Pix[i] = uint8(r.Uint32())
	}
	var buf bytes.Buffer
	png.Encode(&buf, im)
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// addonServer is a config entry for the fake addon, in mode, with addon
// as its addon block and more settings after it.
func addonServer(mode, addon, more string) string {
	self, _ := json.Marshal(os.Args[0])
	return `{"command":` + string(self) + `,"args":["-test.run=^TestAddonProcess$","` + mode + `"],"addon":` + addon + more + `}`
}

// direct is the chat_commands setting for /play, and /ctx, /pics and the
// rest, each calling the tool of its name directly.
const direct = `,"chat_commands":{"play":{"tool":"play","direct":true,"example":"/play 3m"},"ctx":{"tool":"context","direct":true},` +
	`"pics":{"tool":"pics","direct":true},"big":{"tool":"big","direct":true},"fail":{"tool":"fail","direct":true},` +
	`"rpcfail":{"tool":"rpcfail","direct":true},"hang":{"tool":"hang","direct":true,"timeout":"3s"},"huge":{"tool":"huge","direct":true},` +
	`"env":{"tool":"env","direct":true},"empty":{"tool":"empty","direct":true},"spawn":{"tool":"spawn","direct":true},` +
	`"app":{"tool":"app","direct":true},"plain":{"tool":"plain","direct":true},"both":{"tool":"both"}}`

// startAddon registers config on a host with a model that calls tools and
// a state directory of its own, waits until the servers are up, and stops
// them when the test ends.
func startAddon(t *testing.T, config string, before ...func(*featuretest.Host)) (*featuretest.Host, *logx.Buffer) {
	t.Helper()
	dir := t.TempDir()
	h, log, err := register(t, config, append([]func(*featuretest.Host){func(h *featuretest.Host) { h.Settings["STATE_DIRECTORY"] = dir }}, before...)...)
	if err != nil {
		t.Fatal(err)
	}
	return h, log
}

// in is an addressed message from Alice, in chat.
func in(chat feature.Chat, text string) feature.Message {
	return feature.Message{Chat: chat, Sender: "alice-id", Name: "Alice", Text: text, Timestamp: 1700000000000, Addressed: true}
}

var (
	inA  = feature.Chat{GroupID: groupA}
	inB  = feature.Chat{GroupID: groupB}
	inDM = feature.Chat{User: "alice-id"}
)

func TestEnvPrefix(t *testing.T) {
	for name, want := range map[string]string{"geo": "GEO_", "my-addon.v2": "MY_ADDON_V2_", "Ünï": "_N__"} {
		if got := envPrefix(name); got != want {
			t.Errorf("envPrefix(%q) = %q, want %q", name, got, want)
		}
	}
}

// coreSettings is docs/CONFIGURATION.md's table, so no addon's prefix
// starts one of the bot's own settings.
func TestCoreSettingsAreTheDocs(t *testing.T) {
	doc, err := os.ReadFile("../../../docs/CONFIGURATION.md")
	if err != nil {
		t.Fatal(err)
	}
	var documented []string
	for _, m := range regexp.MustCompile("(?m)^\\| `([A-Z0-9_]+)` \\|").FindAllStringSubmatch(string(doc), -1) {
		documented = append(documented, m[1])
	}
	want := slices.Sorted(slices.Values(append(documented, "STATE_DIRECTORY")))
	if got := slices.Sorted(slices.Values(coreSettings)); !slices.Equal(slices.Compact(want), got) {
		t.Fatalf("coreSettings %v,\ndocs %v", got, slices.Compact(want))
	}
}

func TestAddonLoad(t *testing.T) {
	s, err := load(writeConfig(t, `{"mcpServers":{"game":`+addonServer("addon", `{"chats":["`+groupA+`","`+telegram+`","`+discordCh+`","`+slackCh+`","slack:G0PRIVATE1"],"dms":true}`, direct)+`,`+
		`"all":`+addonServer("addon", `{"chats":["all"],"watch_max":"48h","handles":true,"rate":{"per_minute":6},"model":{"per_hour":5}}`, "")+`,`+
		`"ask":`+addonServer("addon", `{"model":{}}`, "")+`}}`))
	if err != nil {
		t.Fatal(err)
	}
	if a := s["game"].Addon; a == nil || !a.DMs || len(a.Chats) != 5 || a.watchMax != time.Hour || a.Rate != (rateConfig{40, 10}) || a.Model != nil ||
		!s["game"].ChatCommands["play"].Direct {
		t.Fatalf("game: %+v", s["game"])
	}
	if a := s["game"].Addon; a.Names || a.Handles {
		t.Fatalf("game's names %v, handles %v: both off unless set", a.Names, a.Handles)
	}
	if a := s["all"].Addon; !a.Handles || a.Names || a.watchMax != 48*time.Hour || a.Rate != (rateConfig{6, 10}) || a.Model == nil || *a.Model != (modelConfig{5, 4000}) {
		t.Fatalf("all: %+v", a)
	}
	if a := s["ask"].Addon; a.Model == nil || *a.Model != (modelConfig{30, 4000}) {
		t.Fatalf("ask: %+v", a)
	}
	for bad, want := range map[string]string{
		`{"mcpServers":{"geo":{"url":"https://x","addon":{}}}}`:                                              `: MCP server "geo": an addon needs a command: addons run only as local servers`,
		`{"mcpServers":{"geo":{"command":"x","env":{"A":"b"},"addon":{}}}}`:                                  `: MCP server "geo": an addon server takes no env block: put its settings in the bot's environment, starting with GEO_, and it gets them`,
		`{"mcpServers":{"model":{"command":"x","addon":{}}}}`:                                                `: MCP server "model": an addon's settings start with MODEL_, as the bot's own MODEL_API_KEY does; rename the server`,
		`{"mcpServers":{"Daily":{"command":"x","addon":{}}}}`:                                                `: MCP server "Daily": an addon's settings start with DAILY_, as the bot's own DAILY_BUDGET does; rename the server`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"chat":["all"]}}}}`:                                    `: MCP server "geo": addon: unknown setting "chat" (settings are chats, dms, post, react, watch, watch_max, names, handles, global_ids, dm_from_groups, rate, model)`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"chats":["all"],"post":true,"dm_from_groups":true}}}}`: `: MCP server "geo": addon dm_from_groups: it needs "dms": true, as what it starts goes on in the person's DM`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"chats":["all"],"dms":true,"dm_from_groups":true}}}}`:  `: MCP server "geo": addon dm_from_groups: it needs "post": true, as it reaches the person's DM by posting there`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"rate":{"perMinute":1}}}}}`:                            `: MCP server "geo": addon rate: unknown setting "perMinute" (settings are per_minute, burst)`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"chats":["Family"]}}}}`:                                `: MCP server "geo": addon chats: "Family" isn't a group ID; copy the group's ID as Signal or Telegram shows it, or a channel's as discord:<channel ID> or slack:<channel ID>, or use "all"`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"chats":["123456789012345678"]}}}}`:                    `: MCP server "geo": addon chats: "123456789012345678" isn't a group ID; for a Discord channel, write discord:123456789012345678`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"chats":["C0123ABCDE"]}}}}`:                            `: MCP server "geo": addon chats: "C0123ABCDE" isn't a group ID; for a Slack channel, write slack:C0123ABCDE`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"chats":["discord:12345"]}}}}`:                         `: MCP server "geo": addon chats: "discord:12345" isn't a group ID; copy the group's ID as Signal or Telegram shows it, or a channel's as discord:<channel ID> or slack:<channel ID>, or use "all"`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"chats":["slack:D0123ABCDE"]}}}}`:                      `: MCP server "geo": addon chats: "slack:D0123ABCDE" isn't a group ID; copy the group's ID as Signal or Telegram shows it, or a channel's as discord:<channel ID> or slack:<channel ID>, or use "all"`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"chats":["slack:C0123ABCDE/1700000000.000100"]}}}}`:    `: MCP server "geo": addon chats: "slack:C0123ABCDE/1700000000.000100" isn't a group ID; copy the group's ID as Signal or Telegram shows it, or a channel's as discord:<channel ID> or slack:<channel ID>, or use "all"`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"chats":["slack:c0123abcde"]}}}}`:                      `: MCP server "geo": addon chats: "slack:c0123abcde" isn't a group ID; copy the group's ID as Signal or Telegram shows it, or a channel's as discord:<channel ID> or slack:<channel ID>, or use "all"`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"chats":["all","` + groupA + `"]}}}}`:                  `: MCP server "geo": addon chats: "all" goes alone`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"watch_max":"49h"}}}}`:                                 `: MCP server "geo": addon watch_max: "49h" isn't a time from 1s to 48h, such as 1h or 30m`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"rate":{"burst":-1}}}}}`:                               `: MCP server "geo": addon rate: per_minute and burst can't be below 0`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"model":{"perHour":1}}}}}`:                             `: MCP server "geo": addon model: unknown setting "perHour" (settings are per_hour, max_tokens)`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"model":{"per_hour":-1}}}}}`:                           `: MCP server "geo": addon model: per_hour and max_tokens can't be below 0`,
		`{"mcpServers":{"geo":{"command":"x","addon":{"model":{"max_tokens":40000}}}}}`:                      `: MCP server "geo": addon model: max_tokens can't be over 32000`,
		`{"mcpServers":{"geo":{"command":"x","chat_commands":{"g":{"tool":"g","drect":true}},"addon":{}}}}`:  `: MCP server "geo": chat command "g": unknown setting "drect" (settings are tool, require_arg, example, direct, timeout, args, arg, values, resource, help, aliases, allowed, fallback)`,
	} {
		p := writeConfig(t, bad)
		if _, err := load(p); err == nil || err.Error() != p+want {
			t.Errorf("%s:\n got %v\nwant %s", bad, err, want)
		}
	}
}

// An addon gets PATH, HOME, the time zone and proxy settings, the bot's
// variables with its prefix, never the bot's own, and its state directory;
// it is offered signalbot's extension in the handshake.
func TestAddonEnv(t *testing.T) {
	t.Setenv("MODEL_API_KEY", "secret-key")
	t.Setenv("GAME_TOKEN", "t")
	t.Setenv("GAMES_X", "x")
	for _, name := range shared {
		t.Setenv(name, "x")
	}
	h, _ := startAddon(t, `{"mcpServers":{"game":`+addonServer("addon", `{"dms":true}`, direct)+`}}`)
	want := strings.Join(slices.Sorted(slices.Values(append([]string{"GAME_STATE_DIR", "GAME_TOKEN", "HOME", "PATH"}, shared...))), ",")
	if got := h.Message(context.Background(), in(inDM, "/env")); got.Answer != want {
		t.Fatalf("env %+v", got)
	}
}

// An addon's default state directory is addons/<name> in the bot's first
// state directory, made absolute; none without STATE_DIRECTORY, or for a
// name that isn't safe as a directory's name.
func TestAddonStateDir(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ stateDirectory, name, want string }{
		{"/var/lib/signalbot", "quiz", "/var/lib/signalbot/addons/quiz"},
		{"/var/lib/signalbot:/other", "geo.v2", "/var/lib/signalbot/addons/geo.v2"},
		{"/data/", "my-quiz_1", "/data/addons/my-quiz_1"},
		{"state", "quiz", filepath.Join(wd, "state", "addons", "quiz")},
		{"", "quiz", ""},
		{":/other", "quiz", ""},
		{"/data", "", ""},
		{"/data", ".", ""},
		{"/data", "..", ""},
		{"/data", ".hidden", ""},
		{"/data", "a/b", ""},
		{"/data", "../x", ""},
		{"/data", `a\b`, ""},
		{"/data", "a b", ""},
		{"/data", "quiz\x00", ""},
		{"/data", "jeu-é", ""},
		{"/data", strings.Repeat("a", 64), "/data/addons/" + strings.Repeat("a", 64)},
		{"/data", strings.Repeat("a", 65), ""},
	} {
		if got := addonStateDir(c.stateDirectory, c.name); got != c.want {
			t.Errorf("%q, %q: got %q, want %q", c.stateDirectory, c.name, got, c.want)
		}
	}
}

// An addon's STATE_DIR is the default given, unless the bot's environment
// sets its own, which wins; with no default, it gets none.
func TestAddonEnvStateDir(t *testing.T) {
	stateDirs := func(env []string) []string {
		var out []string
		for _, kv := range env {
			if strings.HasPrefix(kv, "QUIZ_STATE_DIR=") {
				out = append(out, kv)
			}
		}
		return out
	}
	if got := stateDirs(addonEnv("QUIZ_", "/data/addons/quiz")); !slices.Equal(got, []string{"QUIZ_STATE_DIR=/data/addons/quiz"}) {
		t.Errorf("default: %q", got)
	}
	if got := stateDirs(addonEnv("QUIZ_", "")); len(got) != 0 {
		t.Errorf("no state directory: %q", got)
	}
	for _, blank := range []string{"", "  "} {
		t.Setenv("QUIZ_STATE_DIR", blank)
		if got := stateDirs(addonEnv("QUIZ_", "/data/addons/quiz")); !slices.Equal(got, []string{"QUIZ_STATE_DIR=/data/addons/quiz"}) {
			t.Errorf("blank %q: %q", blank, got)
		}
	}
	t.Setenv("QUIZ_STATE_DIR", "/home/alice/quiz")
	for _, def := range []string{"/data/addons/quiz", ""} {
		if got := stateDirs(addonEnv("QUIZ_", def)); !slices.Equal(got, []string{"QUIZ_STATE_DIR=/home/alice/quiz"}) {
			t.Errorf("own value, default %q: %q", def, got)
		}
	}
}

// What an addon writes to stderr is counted, and what was counted since the
// last count logged is logged when it exits.
func TestAddonStderr(t *testing.T) {
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	c := &stdioConn{name: "game", prefix: "GAME_"}
	c.readStderr(io.NopCloser(strings.NewReader("started\npanic: Alice\ngoroutine 1\n")))
	if got, want := log.String(), "<6>addon game wrote 1 line (7 bytes) to stderr\n<6>addon game wrote 2 lines (23 bytes) to stderr\n"; got != want {
		t.Fatalf("log %q", got)
	}
}

// An addon's notifications/message is logged at its level, on one line.
func TestAddonLog(t *testing.T) {
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	c := &stdioConn{name: "game", prefix: "GAME_", redact: func(s string) string { return s }}
	c.logMessage([]byte(`{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"notice","data":"loaded 2\nstories"}}`))
	c.logMessage([]byte(`{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"warning","data":"slow"}}`))
	if got, want := log.String(), "<5>MCP server game: loaded 2 stories\n<4>MCP server game: slow\n"; got != want {
		t.Fatalf("log %q", got)
	}
}

// A server's notifications/message are logged at most maxLogLines a
// minute; the rest are counted, and the count logged with the next minute's
// first, or when the server exits. A long one is cut whole characters
// after the names in it are hidden.
func TestAddonLogFlood(t *testing.T) {
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	c := &stdioConn{name: "game", prefix: "GAME_", redact: func(s string) string { return strings.ReplaceAll(s, "Alice", "someone") }}
	msg := func(text string) []byte {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/message", "params": map[string]any{"level": "error", "data": text}})
		return b
	}
	const over = 5
	for i := range maxLogLines + over {
		c.logMessage(msg("tick " + strconv.Itoa(i)))
	}
	if n := strings.Count(log.String(), "MCP server game: tick"); n != maxLogLines || strings.Contains(log.String(), "not logged") {
		t.Fatalf("%d logged: %q", n, log.String())
	}
	c.logStart = c.logStart.Add(-logWindow)                             // a minute later
	c.logMessage(msg(strings.Repeat("é", maxStderrLine/2-2) + "Alice")) // the name across the cut
	c.logMessage(msg("Alice" + strings.Repeat("é", maxStderrLine/2)))   // the cut inside a character
	lines := strings.Split(strings.TrimSuffix(log.String(), "\n"), "\n")
	if want := "<4>MCP server game: " + strconv.Itoa(over) + " log messages not logged, over " + strconv.Itoa(maxLogLines) + " a minute"; lines[maxLogLines] != want {
		t.Fatalf("count %q", lines[maxLogLines])
	}
	for _, l := range lines[len(lines)-2:] {
		if !utf8.ValidString(l) || strings.Contains(l, "Ali") || !strings.HasSuffix(l, "…") {
			t.Fatalf("long line %q", l)
		}
	}
	before := len(log.String())
	for range maxLogLines - 1 { // two of the minute's are the long lines'
		c.logMessage(msg("tock"))
	}
	c.flushLog()
	if got := log.String()[before:]; strings.Count(got, "tock") != maxLogLines-2 || !strings.HasSuffix(got, "<4>MCP server game: 1 log message not logged, over 20 a minute\n") {
		t.Fatalf("at exit %q", got)
	}
}

// Tools that aren't for the model are never offered to it; a direct
// command calls a tool for the bot, with the message's context, and its
// placeholders filled in; only in the chats the addon is allowed.
func TestDirect(t *testing.T) {
	h, log := startAddon(t, `{"mcpServers":{"game":`+addonServer("addon", `{"chats":["`+groupA+`"]}`, direct)+`}}`)
	if gs := h.ToolGroups(); len(gs) != 1 || gs[0].Listing != "game: app_too, both, plain, /big, /both, /ctx, /empty, /env, /fail, /hang, /huge, /pics, /play, /rpcfail, /spawn" {
		t.Fatalf("groups %+v", gs)
	}
	if got := strings.Join(slices.Sorted(maps.Keys(tools(h))), ","); got != "game__app_too,game__both,game__plain" {
		t.Fatalf("offered %s", got)
	}
	for _, want := range []string{
		"<5>game MCP: app_too, both, plain\n",
		"<5>game MCP: an addon, with tools for the bot: app_too, big, both, context, crash, dmplay, dmreport, empty, env, epoch, fail, guess, hang, huge, lobby, pics, play, pressed, queue, round, rpcfail, spawn\n",
		`<4>MCP server game: chat command /app names tool "app", which the bot may not call; skipped`,
		`<4>MCP server game: chat command /plain names tool "plain", which the bot may not call; skipped`,
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log %q, want %q", log.String(), want)
		}
	}
	ctx := logx.With(context.Background(), logx.For("signal")) // as the core's, naming the chat's network
	if got := h.Message(ctx, in(inA, "/play 3m")); got.Answer != "you said 3m\n@Alice plays" || got.Done || len(got.Pictures) != 0 {
		t.Fatalf("play: %+v", got)
	}
	if got := h.Message(ctx, in(inA, "/both")); got.ToolChoice != "game__both" {
		t.Fatalf("a command for the model: %+v", got)
	}
	for _, chat := range []feature.Chat{inB, inDM} {
		if got := h.Message(ctx, in(chat, "/play")); got.Answer != "/play isn't available in this chat." {
			t.Errorf("%v: %+v", chat, got)
		}
	}
	got := h.Message(ctx, in(inA, "/ctx"))
	var meta map[string]ext.Context
	if err := json.Unmarshal([]byte(got.Answer), &meta); err != nil {
		t.Fatalf("ctx %q: %v", got.Answer, err)
	}
	c := meta[ext.KeyContext]
	id := regexp.MustCompile(`^[cur]_[a-z2-7]{26}$`)
	if !id.MatchString(c.Chat) || !id.MatchString(c.Sender) || !id.MatchString(c.Ref) || c.Chat[0] != 'c' || c.Sender[0] != 'u' || c.Ref[0] != 'r' ||
		!c.Addressed || !c.Group || c.Edited != 0 || c.Name != "" || time.Since(time.Unix(c.Sent, 0)) > time.Minute ||
		time.Until(time.Unix(c.Deadline, 0)) > directTimeout || time.Until(time.Unix(c.Deadline, 0)) < directTimeout-5*time.Second {
		t.Fatalf("context %+v", c)
	}
	if strings.Contains(got.Answer, "alice-id") || strings.Contains(got.Answer, groupA) || strings.Contains(got.Answer, "Alice") {
		t.Fatalf("a real name or ID reached the addon: %s", got.Answer)
	}
	// Each call is logged by tool, outcome and size only, with the chat's
	// network.
	if !regexp.MustCompile(`<6>Signal: MCP server game: /play called play: ok in \d+ms, \d+ bytes\n`).MatchString(log.String()) {
		t.Errorf("log %q", log.String())
	}
}

// With no model, only addons start: no tools are offered, and direct
// commands, listed by themselves, still work.
func TestDirectNoModel(t *testing.T) {
	gone := writeConfig(t, "")
	h, log := startAddon(t, `{"mcpServers":{"game":`+addonServer("addon", `{"dms":true}`,
		`,"chat_commands":{"play":{"tool":"play","direct":true},"both":{"tool":"both"}}`)+`,"other":{"command":"`+gone+`"}}}`,
		func(h *featuretest.Host) { h.Bot = feature.Info{} })
	if gs := h.ToolGroups(); len(gs) != 1 || len(gs[0].Tools) != 0 || !slices.Equal(gs[0].Names, []string{"**game MCP**: /play"}) {
		t.Fatalf("groups %+v", gs)
	}
	if got := h.Message(context.Background(), in(inDM, "/play")); got.Answer != "you said \n@Alice plays" {
		t.Fatalf("play: %+v", got)
	}
	// (An earlier test's addon may count its stderr into this log first.)
	if l := log.String(); !strings.Contains(l, "<4>MCP_CONFIG is set but no model is configured, so only addon servers and those with direct commands were started\n") || strings.Contains(l, "other") {
		t.Fatalf("log %q", l)
	}
}

// A direct command's images are made safe and capped; a result with
// nothing is done with, not sent to the model; a failure is told in a
// line for people, its text never shown or logged; a call that takes too
// long is given up; past two at once, the addon is busy.
// /hang has a timeout of its own, so the slow calls before it (/big encodes
// a large picture, slowly under -race) keep the usual directTimeout.
func TestDirectResults(t *testing.T) {
	h, log := startAddon(t, `{"mcpServers":{"game":`+addonServer("addon", `{"dms":true}`, direct)+`}}`)
	ctx := logx.With(context.Background(), logx.For("discord"))
	if got := h.Message(ctx, in(inDM, "/pics")); got.Answer != "" || len(got.Pictures) != 2 || got.Done {
		t.Fatalf("pics: %+v", got)
	}
	if got := h.Message(ctx, in(inDM, "/big")); got.Answer != "two" || len(got.Pictures) != 1 {
		t.Fatalf("big: %d pictures, %q", len(got.Pictures), got.Answer)
	}
	if !strings.Contains(log.String(), "<4>Discord: MCP server game: 1 images left out: not images, or past 2 images or 2 MB\n") ||
		!strings.Contains(log.String(), "<4>Discord: MCP server game: 2 images left out") {
		t.Errorf("log %q", log.String())
	}
	if got := h.Message(ctx, in(inDM, "/empty")); !got.Done || got.Answer != "" {
		t.Fatalf("empty: %+v", got)
	}
	for _, cmd := range []string{"/fail", "/rpcfail"} {
		if got := h.Message(ctx, in(inDM, cmd)); got.Answer != "Game couldn't do that just now." {
			t.Errorf("%s: %+v", cmd, got)
		}
	}
	answers := make(chan string, 3)
	for range 3 {
		go func() { answers <- h.Message(ctx, in(inDM, "/hang")).Answer }()
	}
	var got []string
	for range 3 {
		got = append(got, <-answers)
	}
	slices.Sort(got)
	if want := []string{"Game couldn't do that just now.", "Game couldn't do that just now.", "Game is busy, try again in a moment."}; !slices.Equal(got, want) {
		t.Errorf("hangs: %q", got)
	}
	l := log.String()
	for _, want := range []string{"/fail called fail: an error result", "/rpcfail called rpcfail: rpc error -32000", "/hang called hang: no answer in time",
		"<4>Discord: MCP server game: /hang refused: 2 calls already in flight\n"} {
		if !strings.Contains(l, want) {
			t.Errorf("log %q, want %q", l, want)
		}
	}
	if strings.Contains(l, "secret") {
		t.Fatalf("the server's error text was logged: %q", l)
	}
}

// A direct command's timeout replaces directTimeout for its calls, and a
// call past it is cancelled, so the addon can stop work nobody will see.
func TestDirectTimeout(t *testing.T) {
	t.Setenv("GAME_LOG", filepath.Join(t.TempDir(), "game.log"))
	h, log := startAddon(t, `{"mcpServers":{"game":`+addonServer("addon", `{"dms":true}`,
		`,"chat_commands":{"hang":{"tool":"hang","direct":true,"timeout":"1s"}}`)+`}}`)
	start := time.Now()
	if got := h.Message(context.Background(), in(inDM, "/hang")); got.Answer != "Game couldn't do that just now." {
		t.Fatalf("hang: %+v", got)
	}
	if took := time.Since(start); took < time.Second || took >= directTimeout {
		t.Errorf("took %v, want 1s", took)
	}
	if !strings.Contains(log.String(), "/hang called hang: no answer in time") {
		t.Errorf("log %q", log.String())
	}
	eventually(t, "a cancellation", func() bool { return len(gameLog(t, "cancelled ")) == 1 })
	if got := gameLog(t, "cancelled ")[0]; !regexp.MustCompile(`"params":\{"requestId":\d+\}`).MatchString(got) {
		t.Errorf("cancelled %s", got)
	}
}

// A require_arg direct command answers a bare one with its example, not
// pointing to the model.
func TestDirectRequireArg(t *testing.T) {
	h, _ := startAddon(t, `{"mcpServers":{"game":`+addonServer("addon", `{"dms":true}`,
		`,"chat_commands":{"play":{"tool":"play","direct":true,"require_arg":true,"example":"/play 3m"}}`)+`}}`)
	if got := h.Message(context.Background(), in(inDM, "/play")); got.Answer != "Put what you want after it, like /play <your request>. Try: /play 3m." {
		t.Fatalf("bare: %+v", got)
	}
}

// A server with an addon block that doesn't speak the extension runs as a
// plain server: its direct commands are skipped, and its tools for the
// model are offered.
func TestNotAnAddon(t *testing.T) {
	h, log := startAddon(t, `{"mcpServers":{"game":`+addonServer("plain", `{"dms":true}`, direct)+`}}`)
	for _, want := range []string{
		"<4>MCP server game has an addon block but doesn't speak signalbot's addon extension (version 1), so it runs as a plain server\n",
		"<4>MCP server game: chat command /play is direct, but the server's addon features are off; skipped\n",
		"<5>chat commands: /both\n",
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log %q, want %q", log.String(), want)
		}
	}
	if got := h.Message(context.Background(), in(inDM, "/play")); !got.IsZero() {
		t.Fatalf("play: %+v", got)
	}
}

// Pseudonyms are per chat unless global_ids, differ between servers, and
// are made from a secret kept in the "mcp" store, so they survive a
// restart. A secret that can't be kept turns addons off.
func TestPseudonyms(t *testing.T) {
	secret := bytes.Repeat([]byte{7}, secretSize)
	a := newAddon("game", "Game", addonConfig{}, secret, nil, nil)
	g := newAddon("game", "Game", addonConfig{GlobalIDs: true}, secret, nil, nil)
	other := newAddon("game2", "Game", addonConfig{}, secret, nil, nil)
	if a.userID(inA, "alice-id") == a.userID(inB, "alice-id") || a.userID(inA, "alice-id") == a.userID(inA, "bob-id") ||
		g.userID(inA, "alice-id") != g.userID(inB, "alice-id") || a.chatID(inA) == other.chatID(inA) || a.chatID(inA) == a.chatID(inB) ||
		a.chatID(inA) != newAddon("game", "", addonConfig{}, secret, nil, nil).chatID(inA) {
		t.Fatal("pseudonyms don't keep apart what they should")
	}

	dir := t.TempDir()
	cfg := `{"mcpServers":{"game":` + addonServer("addon", `{"dms":true}`, direct) + `}}`
	chatIDs := func() string {
		h, _, err := register(t, cfg, func(h *featuretest.Host) { h.Settings["STATE_DIRECTORY"] = dir })
		if err != nil {
			t.Fatal(err)
		}
		defer h.Stop()
		var meta map[string]ext.Context
		json.Unmarshal([]byte(h.Message(context.Background(), in(inDM, "/ctx")).Answer), &meta)
		return meta[ext.KeyContext].Chat
	}
	first := chatIDs()
	if first == "" || chatIDs() != first {
		t.Fatal("pseudonyms changed with a restart")
	}
	var s saved
	data, err := os.ReadFile(filepath.Join(dir, "mcp.json"))
	if err != nil || json.Unmarshal(data, &s) != nil || len(s.Secret) != secretSize {
		t.Fatalf("saved %s, %v", data, err)
	}

	// mcp.json can't be read: addons fail closed.
	broken := t.TempDir()
	os.Mkdir(filepath.Join(broken, "mcp.json"), 0o700)
	h, log, err := register(t, cfg, func(h *featuretest.Host) { h.Settings["STATE_DIRECTORY"] = broken })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "<3>addon features are off: the pseudonyms' secret can't be kept: ") ||
		!strings.Contains(log.String(), "/play is direct, but the server's addon features are off; skipped") {
		t.Fatalf("log %q", log.String())
	}
	if got := h.Message(context.Background(), in(inDM, "/play")); !got.IsZero() {
		t.Fatalf("play with addons off: %+v", got)
	}
	// So does a state directory the host can't open.
	_, log, err = register(t, cfg, func(h *featuretest.Host) { h.StoreErr = fmt.Errorf("no state directory") })
	if err != nil || !strings.Contains(log.String(), "<3>addon features are off: the pseudonyms' secret can't be kept: no state directory\n") {
		t.Fatalf("log %q, %v", log.String(), err)
	}
}

// A placeholder becomes the name its sender last had in that chat, as the
// addon saw them, else "someone"; names expire.
func TestFill(t *testing.T) {
	a := newAddon("game", "Game", addonConfig{}, bytes.Repeat([]byte{7}, secretSize), nil, nil)
	now := time.Now()
	a.now = func() time.Time { return now }
	alice, bob := a.userID(inA, "alice-id"), a.userID(inA, "bob-id")
	a.context(in(inA, "/play"), now)
	bobs := in(inA, "/play")
	bobs.Sender, bobs.Name = "bob-id", "Bob"
	a.context(bobs, now)
	if got := a.fill(inA, "{"+alice+"} beat {"+bob+"} and {"+a.userID(inA, "x")+"}; {u_x}"); got != "@Alice beat @Bob and someone; {u_x}" {
		t.Fatalf("filled %q", got)
	}
	if got := a.fill(inB, "{"+alice+"}"); got != "someone" {
		t.Fatalf("another chat: %q", got)
	}
	now = now.Add(nameLife + time.Second)
	if got := a.fill(inA, "{"+alice+"}"); got != "someone" {
		t.Fatalf("expired: %q", got)
	}
	n := a.context(feature.Message{Chat: inA, Sender: "alice-id", Name: "Alice", Edited: 5}, now)
	if n.Edited != n.Sent || n.Name != "" {
		t.Fatalf("edit %+v", n)
	}
	a.cfg.Names = true
	if n := a.context(in(inA, "/play"), now); n.Name != "Alice" || n.Edited != 0 {
		t.Fatalf("names %+v", n)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.refs) != 2 { // the first two expired
		t.Fatalf("%d refs", len(a.refs))
	}
}

// The sender's username goes in the context, as handle, only with the
// handles permission, and their display name only with names: each on
// its own, and with no username, no handle goes.
func TestContextHandle(t *testing.T) {
	a := newAddon("game", "Game", addonConfig{}, bytes.Repeat([]byte{7}, secretSize), nil, nil)
	now := time.Now()
	m := in(inA, "/play")
	m.Handle = "alice_a"
	sent := func() string { b, _ := json.Marshal(a.context(m, now)); return string(b) }
	if c := a.context(m, now); c.Name != "" || c.Handle != "" || strings.Contains(sent(), "handle") {
		t.Fatalf("with neither: %+v", c)
	}
	a.cfg.Names = true
	if c := a.context(m, now); c.Name != "Alice" || c.Handle != "" || strings.Contains(sent(), "handle") {
		t.Fatalf("names without handles: %+v", c)
	}
	a.cfg.Names, a.cfg.Handles = false, true
	if c := a.context(m, now); c.Name != "" || c.Handle != "alice_a" || strings.Contains(sent(), `"name"`) {
		t.Fatalf("handles without names: %+v", c)
	}
	a.cfg.Names = true
	if c := a.context(m, now); c.Name != "Alice" || c.Handle != "alice_a" {
		t.Fatalf("with both: %+v", c)
	}
	m.Handle = ""
	if c := a.context(m, now); c.Handle != "" || strings.Contains(sent(), "handle") {
		t.Fatalf("no username, sent %s", sent())
	}
}

// An addon's stderr is only counted, never logged: it may echo chat text.
// A line over 4 MiB on stdout gets it restarted.
func TestAddonOutput(t *testing.T) {
	defer func(d time.Duration) { restartDelay = d }(restartDelay)
	restartDelay = 10 * time.Millisecond
	h, log := startAddon(t, `{"mcpServers":{"game":`+addonServer("addon", `{"dms":true}`, direct)+`}}`)
	ctx := context.Background()
	if got := h.Message(ctx, in(inDM, "/play my address is 1 Long Rd")); got.Answer != "you said my address is 1 Long Rd\n@Alice plays" {
		t.Fatalf("play: %+v", got)
	}
	if got := h.Message(ctx, in(inDM, "/huge")); got.Answer != "Game couldn't do that just now." {
		t.Fatalf("huge: %+v", got)
	}
	deadline := time.Now().Add(10 * time.Second)
	for h.Message(ctx, in(inDM, "/play")).Answer != "you said \n@Alice plays" {
		if time.Now().After(deadline) {
			t.Fatalf("not restarted: %s", log.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	l := log.String()
	if !strings.Contains(l, "<4>MCP server game wrote a line over 4 MiB, so it is stopped and restarted\n") || !strings.Contains(l, "<4>MCP server game exited; restarting in") ||
		!regexp.MustCompile(`<6>addon game wrote \d+ lines? \(\d+ bytes\) to stderr\n`).MatchString(l) {
		t.Fatalf("log %q", l)
	}
	if strings.Contains(l, "Long Rd") || strings.Contains(l, "initialize") {
		t.Fatalf("stderr was logged: %q", l)
	}
}

// When the bot stops, so does everything the addon started.
func TestAddonStops(t *testing.T) {
	h, _ := startAddon(t, `{"mcpServers":{"game":`+addonServer("addon", `{"dms":true}`, direct)+`}}`)
	pid, err := strconv.Atoi(h.Message(context.Background(), in(inDM, "/spawn")).Answer)
	if err != nil {
		t.Fatal(err)
	}
	if !alive(pid) {
		t.Fatal("not started")
	}
	h.Stop()
	for deadline := time.Now().Add(10 * time.Second); alive(pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("what the addon started outlived the bot")
		}
	}
}

// alive reports whether process pid runs: it exists and isn't a zombie.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true // no /proc: as signal 0 says
	}
	_, after, _ := strings.Cut(string(stat), ") ")
	return !strings.HasPrefix(after, "Z")
}

// The pseudonyms and refs the bot makes, and the context it sends, are as
// addon/schema.json, the extension's schema for addons in any language,
// says.
func TestPseudonymsMatchSchema(t *testing.T) {
	data, err := os.ReadFile("../../../addon/schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Defs struct {
			Context struct {
				Properties map[string]struct {
					Pattern string `json:"pattern"`
				} `json:"properties"`
			} `json:"Context"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	a := newAddon("game", "Game", addonConfig{}, bytes.Repeat([]byte{7}, secretSize), nil, nil)
	g := newAddon("game", "Game", addonConfig{GlobalIDs: true}, bytes.Repeat([]byte{7}, secretSize), nil, nil)
	c := a.context(in(inA, "/play"), time.Now())
	for key, ids := range map[string][]string{
		"chat":   {c.Chat, a.chatID(inB)},
		"sender": {c.Sender, g.userID(inA, "bob-id")},
		"ref":    {c.Ref},
	} {
		re, err := regexp.Compile(s.Defs.Context.Properties[key].Pattern)
		if err != nil || s.Defs.Context.Properties[key].Pattern == "" {
			t.Fatalf("the schema's %s pattern: %v", key, err)
		}
		for _, id := range ids {
			if !re.MatchString(id) {
				t.Errorf("%s %q doesn't match the schema's %s", key, id, re)
			}
		}
	}
	if !placeholder.MatchString("{" + c.Sender + "}") {
		t.Error("a sender's placeholder isn't filled in")
	}
}

// On several networks, an addon is told them all at initialize, and each
// call's context names its chat's, and whether that chat shows buttons;
// on one, no network.
func TestAddonNetworks(t *testing.T) {
	c := &initConn{}
	if _, err := initialize(context.Background(), c, botInfo{version: "v", network: "signal", networks: []string{"signal", "telegram"}, addon: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c.params, `"network":"signal","networks":["signal","telegram"]`) {
		t.Errorf("initialize %s", c.params)
	}
	a := newAddon("game", "Game", addonConfig{}, make([]byte, secretSize), nil, nil)
	a.host, a.networks = netHost{featuretest.New()}, true
	if got := a.context(feature.Message{Chat: feature.Chat{User: "123"}, Sender: "123"}, time.Now()); got.Network != "telegram" {
		t.Errorf("context %+v", got)
	}
	a.networks = false
	if got := a.context(feature.Message{Chat: feature.Chat{User: "123"}, Sender: "123"}, time.Now()); got.Network != "" {
		t.Errorf("one network named: %+v", got)
	}
	// Buttons is the chat's own network's: a Signal chat's call says none
	// even when the bot's Telegram shows them.
	h := featuretest.New()
	h.Nets = func(ch feature.Chat) feature.Net {
		if ch.GroupID == "tg" {
			return feature.Net{Name: "telegram", Caps: feature.Caps{Buttons: true}}
		}
		return feature.Net{Name: "signal"}
	}
	a.host, a.networks = h, true
	if got := a.context(feature.Message{Chat: feature.Chat{GroupID: "tg"}, Sender: "1"}, time.Now()); !got.Buttons {
		t.Errorf("telegram chat: %+v", got)
	}
	if got := a.context(feature.Message{Chat: feature.Chat{GroupID: "sig"}, Sender: "1"}, time.Now()); got.Buttons {
		t.Errorf("signal chat: %+v", got)
	}
}

// initConn records initialize's params and answers it.
type initConn struct{ params string }

func (c *initConn) call(_ context.Context, method string, params any) (json.RawMessage, error) {
	b, _ := json.Marshal(params)
	c.params = string(b)
	return json.RawMessage(`{"protocolVersion":"` + protocol + `","capabilities":{},"serverInfo":{"name":"x"}}`), nil
}
func (c *initConn) notify(context.Context, string, any) error { return nil }

type netHost struct{ *featuretest.Host }

func (netHost) Net(feature.Chat) feature.Net { return feature.Net{Name: "telegram"} }

// TestAddonEnvPrefix: an addon gets the variables with its own prefix, and
// no other's, however alike the start.
func TestAddonEnvPrefix(t *testing.T) {
	t.Setenv("STORY_KEYBOARD", "on")
	t.Setenv("STORYENGINE_KEYBOARD", "on")
	env := addonEnv("STORY_", "")
	if !slices.Contains(env, "STORY_KEYBOARD=on") || slices.Contains(env, "STORYENGINE_KEYBOARD=on") || slices.Contains(addonEnv("QUIZ_", ""), "STORY_KEYBOARD=on") {
		t.Fatalf("addon environment %q", env)
	}
}
