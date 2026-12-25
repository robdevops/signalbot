package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/png"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	ext "github.com/robdevops/signalbot/addon"
)

// TestDMAddonProcess is not a scenario: run as a subprocess with the
// argument "dmaddon", it is the "game" addon of TestTelegramAddonDMPass and
// TestSlackAddonDMPass, a stdio MCP server with an outbox. Its tools are
// for the bot only. story, in a group, posts "Chapter one." to the
// context's DM with report as its report, and answers nothing; in a DM it
// answers "Chapter one.". lobby answers with a Join button, whose press
// calls pressed, which only says so. report, for a post not sent, posts
// the DM link with ?start=story in the group the story was asked for in,
// and says it offered it. video posts a video, if the bot takes one as
// large. clips posts a clip with a Next button, which swaps it for the
// other in place, if the chat's network can. It exits when its stdin closes.
func TestDMAddonProcess(t *testing.T) {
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
	picturePost, video, clipPost := "", 0, ""
	// clip is a post's or buttons op's text, video and button to the other clip.
	clip := func(o ext.Op, name, other string) ext.Op {
		o.Text, o.Video = "The "+name+".", &ext.Video{MimeType: "video/mp4", Data: base64.StdEncoding.EncodeToString([]byte(name))}
		var nums []ext.Button // 1 to 9, the one shown highlighted
		for i := range 9 {
			b := ext.Button{Label: strconv.Itoa(i + 1), Data: "clip" + strconv.Itoa(i+1)}
			if i < 2 {
				b.Data = []string{"gate", "pond"}[i]
				b.Highlight = b.Data == name
			}
			nums = append(nums, b)
		}
		o.Buttons = [][]ext.Button{nums[:5], nums[5:], {{Label: "Next", Data: "to " + other}, {Label: "Go on", Data: "on"}}}
		if name == "pond" { // Back too, but not on the first
			o.Buttons[2] = append([]ext.Button{{Label: "Back", Data: "back"}}, o.Buttons[2]...)
		}
		return o
	}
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
				URI  string `json:"uri"`
				Caps struct {
					Experimental map[string]ext.Capability `json:"experimental"`
				} `json:"capabilities"`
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
			video = p.Caps.Experimental[ext.KeyAddon].Video
			result = map[string]any{"protocolVersion": "2025-06-18", "serverInfo": map[string]string{"name": "game", "title": "Game", "version": "1"},
				"capabilities": map[string]any{"tools": map[string]any{}, "resources": map[string]bool{"subscribe": true},
					"experimental": map[string]any{ext.KeyAddon: map[string]int{"version": 1}}}}
		case "tools/list":
			var tools []any
			for _, name := range []string{"story", "lobby", "picture", "video", "clips", "pressed", "report"} {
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
			case "picture":
				picturePost = "op" + strconv.Itoa(len(ops))
				queue(ext.Op{Op: "post", Chat: c.Chat, Text: "A garden.", Images: []ext.Image{{MimeType: "image/png", Data: base64.StdEncoding.EncodeToString(scenarioPNG())}},
					OnPress: "pressed", Buttons: [][]ext.Button{{{Label: "Keep", Data: "keep"}}}})
			case "video": // over 4 MiB, and within what the bot says it takes
				if data := bytes.Repeat([]byte("v"), scenarioVideo); len(data) <= video {
					queue(ext.Op{Op: "post", Chat: c.Chat, Text: "Watch the garden.", Video: &ext.Video{MimeType: "video/mp4", Data: base64.StdEncoding.EncodeToString(data), Name: "garden"}})
				}
			case "clips":
				if c.EditVideo {
					clipPost = "op" + strconv.Itoa(len(ops))
					queue(clip(ext.Op{Op: "post", Chat: c.Chat, OnPress: "pressed"}, "gate", "pond"))
				}
			case "pressed":
				var press ext.Press
				json.Unmarshal(p.Arguments, &press)
				if other := map[string]string{"gate": "pond", "pond": "gate"}[press.Press]; other != "" {
					queue(clip(ext.Op{Op: "buttons", Chat: c.Chat, Post: clipPost}, press.Press, other))
				} else if press.Press == "keep" {
					queue(ext.Op{Op: "buttons", Chat: c.Chat, Post: picturePost, Text: "A garden.", Buttons: [][]ext.Button{{{Label: "✓ Keep", Data: "keep", Highlight: true}}}})
				} else {
					result = ext.Text("Joined")
				}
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

// scenarioVideo is how many bytes the dmaddon's video has.
const scenarioVideo = 5 << 20

// scenarioPNG is a 1×1 PNG. It is here, in a file every build tag
// compiles, as the add-on scenarios use it whichever networks are in.
func scenarioPNG() []byte {
	var buf bytes.Buffer
	png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1)))
	return buf.Bytes()
}
