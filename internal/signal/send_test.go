package signal

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
)

// A long reply is one message, as signal-cli sends what is past 2,000
// bytes as a long-text attachment; a huge one is capped with a warning; the
// attachments go with it; an empty reply or a failed send is logged.
func TestSendOneMessageAndCaps(t *testing.T) {
	logs := captureLogs(t)
	f := newFake(t)
	c := newClient(f.sock, only(), nil)
	run(t, c, f)
	dm := feature.Chat{User: aliceID}
	c.Send(dm, strings.Repeat("z ", 6000), []feature.Picture{{Data: []byte("PNG")}}, nil, 0, nil, feature.Markup{})
	eventually(t, "a send", func() bool { return len(f.calls("send")) == 1 })
	if s := f.calls("send")[0]; s["attachments"] == nil || len([]rune(s["message"].(string))) != maxReply || !strings.HasSuffix(s["message"].(string), "[…truncated]") {
		t.Errorf("send %d chars, attachments %v", len([]rune(fmt.Sprint(s["message"]))), s["attachments"] != nil)
	}
	if !strings.Contains(logs.String(), "reply truncated from 12000 chars") {
		t.Errorf("logs %q", logs)
	}
	c.Send(dm, " ", nil, nil, 0, nil, feature.Markup{})
	c.Send(dm, "", []feature.Picture{{Data: []byte("PNG")}}, nil, 0, nil, feature.Markup{})
	eventually(t, "the pictures alone", func() bool { return len(f.calls("send")) == 2 })
	if s := f.calls("send")[1]; s["message"] != "" || s["attachments"] == nil {
		t.Errorf("pictures sent as %v", s)
	}
	newClient("x", only(), nil).Send(dm, "secret words", nil, nil, 0, nil, feature.Markup{})
	if out := logs.String(); !strings.Contains(out, "empty reply, nothing sent") || !strings.Contains(out, "send failed: not connected") || strings.Contains(out, "secret") {
		t.Errorf("logs %q", out)
	}
}

func TestPrepare(t *testing.T) {
	text := func(reply string) string { m, _ := prepare(reply, "Bot", false); return string(m.Runes) }
	if got := text("@Bot hi @Alice"); got != "hi @Alice" {
		t.Errorf("got %q", got)
	}
	if got := text("I respond to @Bot and @Alice"); got != "I respond to @Bot and @Alice" {
		t.Errorf("a self-mention not at the start stays: %q", got)
	}
	if _, ok := prepare("  \n ", "Bot", false); ok {
		t.Error("blank is something")
	}
	long := strings.Repeat("word ", 300) + "\n" + strings.Repeat("x", 1500)
	if got := text(long); got != strings.TrimSpace(long) {
		t.Errorf("a long reply changed: %d runes", len([]rune(got)))
	}
	if got := text(strings.Repeat("z ", 6000)); len([]rune(got)) != maxReply || !strings.HasSuffix(got, "[…truncated]") {
		t.Errorf("capped: %d runes", len([]rune(got)))
	}
}

// With LinkTexts, a few links show their URLs after their text, a message
// with more only the texts; a bare URL stays whatever the count. Without
// it, every link shows its URL.
func TestPrepareLinks(t *testing.T) {
	text := func(reply string, linkTexts bool) string {
		m, _ := prepare(reply, "Bot", linkTexts)
		return string(m.Runes)
	}
	few := "[AAPL](https://a.example/1) up, [MSFT](https://a.example/2) **down**, [NVDA](https://a.example/3)"
	if got := text(few, true); got != "AAPL (https://a.example/1) up, MSFT (https://a.example/2) down, NVDA (https://a.example/3)" {
		t.Errorf("three links: %q", got)
	}
	many := few + "\n[TSLA](https://a.example/4) and https://bare.example/x"
	if got := text(many, true); got != "AAPL up, MSFT down, NVDA\nTSLA and https://bare.example/x" {
		t.Errorf("four links: %q", got)
	}
	if got := text(many, false); !strings.Contains(got, "TSLA (https://a.example/4)") || !strings.Contains(got, "AAPL (https://a.example/1)") {
		t.Errorf("four links without LinkTexts: %q", got)
	}
	m, _ := prepare(many, "Bot", true)
	if len(m.Links) != 0 || len(m.Styles) != len(m.Runes) {
		t.Errorf("links %v, %d styles for %d runes", m.Links, len(m.Styles), len(m.Runes))
	}
}

// A picture's name is made safe for a file name, or left to the fallback.
func TestFileName(t *testing.T) {
	for in, want := range map[string]string{
		"NVDA vs AMD, 1 month":           "NVDA vs AMD 1 month",
		"  a/b\\c:d*e?f\"g<h>i|j;k\n l ": "abcdefghijk l",
		"/;:":                            "",
		strings.Repeat("x", 90):          strings.Repeat("x", 80),
	} {
		if got := fileName(in); got != want {
			t.Errorf("fileName(%q) = %q, want %q", in, got, want)
		}
	}
}

var oggClip = []byte("OggS\x00 an invented clip, its header cut")

// An audio clip goes first, as a voice note of its own (voiceNote, with no
// text), an MP3 attachment named only clip.mp3, so its file gives nothing
// away; the text and any pictures follow as a message without the flag.
func TestSendAudio(t *testing.T) {
	f := newFake(t)
	c := newClient(f.sock, only(), nil)
	run(t, c, f)
	pic := feature.Picture{Data: []byte("\x89PNG\r\n\x1a\n"), Name: "cover"}
	sent := c.Send(feature.Chat{User: aliceID}, "🎵 Song 1", []feature.Picture{pic}, nil, 0, &feature.Clips{Audio: []byte("ID3 clip")}, feature.Markup{})
	eventually(t, "two sends", func() bool { return len(f.calls("send")) == 2 })
	voice, rest := f.calls("send")[0], f.calls("send")[1]
	att, _ := voice["attachments"].([]any)
	if len(att) != 1 || att[0] != "data:audio/mpeg;filename=clip.mp3;base64,SUQzIGNsaXA=" || voice["voiceNote"] != true || voice["message"] != "" {
		t.Errorf("voice note %v", voice)
	}
	att, _ = rest["attachments"].([]any)
	if len(att) != 1 || rest["voiceNote"] != nil || rest["message"] != "🎵 Song 1" {
		t.Errorf("text and picture %v", rest)
	}
	if len(sent) != 2 {
		t.Errorf("sent %v", sent)
	}
	// A clip alone is the voice note only.
	c.Send(feature.Chat{User: aliceID}, "", nil, nil, 0, &feature.Clips{Audio: []byte("ID3 clip")}, feature.Markup{})
	eventually(t, "a third send", func() bool { return len(f.calls("send")) == 3 })
	if n := len(f.calls("send")); n != 3 || f.calls("send")[2]["voiceNote"] != true {
		t.Errorf("%d sends, last %v", n, f.calls("send")[n-1])
	}
	// An Ogg clip is named as one.
	c.Send(feature.Chat{User: aliceID}, "", nil, nil, 0, &feature.Clips{Audio: oggClip}, feature.Markup{})
	eventually(t, "a fourth send", func() bool { return len(f.calls("send")) == 4 })
	att, _ = f.calls("send")[3]["attachments"].([]any)
	if s, _ := att[0].(string); !strings.HasPrefix(s, "data:audio/ogg;filename=clip.ogg;base64,") {
		t.Errorf("an Ogg clip: %v", att)
	}
}

// An edit without pictures replaces the text of the bot's message in place
// (editTimestamp), keeping its timestamp; with pictures, which an edit
// can't change, it is a new message. Signal shows no buttons.
func TestEdit(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	c := newClient(f.sock, only(), nil)
	run(t, c, f)
	group := feature.Chat{GroupID: groupID}
	mk := feature.Markup{Buttons: [][]feature.Button{{{Label: "7d", Data: "rain 7d"}}}}
	if c.Caps().Buttons {
		t.Error("Signal shows buttons")
	}
	if ts := c.Edit(group, 900, "**Rain**, 7 days", nil, nil, nil, mk); len(ts) != 1 || ts[0] != 900 {
		t.Fatalf("edit %v", ts)
	}
	eventually(t, "the edit", func() bool { return len(f.calls("send")) == 1 })
	if s := f.calls("send")[0]; s["editTimestamp"] != float64(900) || s["message"] != "Rain, 7 days" || s["groupId"] != groupID || s["textStyle"] == nil {
		t.Errorf("edit %v", s)
	}
	if ts := c.Edit(group, 900, "Rain", []feature.Picture{{Data: []byte("PNG")}}, nil, nil, mk); len(ts) != 1 || ts[0] == 900 {
		t.Fatalf("an edit with a picture %v", ts)
	}
	eventually(t, "the new message", func() bool { return len(f.calls("send")) == 2 })
	if s := f.calls("send")[1]; s["editTimestamp"] != nil || s["attachments"] == nil {
		t.Errorf("an edit with a picture %v", s)
	}
}

// An edit keeps a post's struck-through words struck through, as Signal's
// STRIKETHROUGH style, and Signal says it can edit and strike through.
func TestEditStrikethrough(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	c := newClient(f.sock, only(), nil)
	run(t, c, f)
	caps := c.Caps()
	if !caps.Edit || caps.EditLimit != 10 || caps.EditWindow != 24*time.Hour || !slices.Contains(caps.Styles, feature.StyleStrike) {
		t.Fatalf("caps %+v", caps)
	}
	if ts := c.Edit(feature.Chat{GroupID: groupID}, 900, "**Draft:** I like ~~tea~~ coffee", nil, nil, nil, feature.Markup{}); len(ts) != 1 || ts[0] != 900 {
		t.Fatalf("edit %v", ts)
	}
	eventually(t, "the edit", func() bool { return len(f.calls("send")) == 1 })
	s := f.calls("send")[0]
	if s["editTimestamp"] != float64(900) || s["message"] != "Draft: I like tea coffee" || fmt.Sprint(s["textStyle"]) != "[0:6:BOLD 14:3:STRIKETHROUGH]" {
		t.Errorf("edit %v", s)
	}
}

// A video goes as an attachment beside the pictures, in the message with
// the text; one signal-cli refuses is left off, with a warning, and the
// text and pictures go.
func TestSendVideo(t *testing.T) {
	f := newFake(t)
	logs := captureLogs(t)
	c := newClient(f.sock, only(), nil)
	run(t, c, f)
	alice := feature.Chat{User: aliceID}
	clips := &feature.Clips{Video: &feature.Video{Data: []byte("an mp4"), Name: "the/garden"}}
	const uri = "data:video/mp4;filename=thegarden.mp4;base64,YW4gbXA0"
	pic := []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\n"), Name: "cover"}}
	if sent := c.Send(alice, "Look", pic, nil, 0, clips, feature.Markup{}); len(sent) != 1 {
		t.Fatalf("sent %v", sent)
	}
	s := f.calls("send")
	if att := s[0]["attachments"].([]any); len(s) != 1 || len(att) != 2 || att[1] != uri || s[0]["message"] != "Look" || s[0]["voiceNote"] != nil {
		t.Fatalf("sends %v", s)
	}
	// Alone, unnamed.
	if sent := c.Send(alice, "", nil, nil, 0, &feature.Clips{Video: &feature.Video{Data: []byte("an mp4")}}, feature.Markup{}); len(sent) != 1 {
		t.Fatalf("alone: sent %v", sent)
	}
	if att := f.calls("send")[1]["attachments"].([]any); len(att) != 1 || att[0] != "data:video/mp4;filename=video.mp4;base64,YW4gbXA0" {
		t.Fatalf("alone: %v", att)
	}
	if strings.Contains(logs.String(), "without its video") {
		t.Fatalf("logs:\n%s", logs)
	}

	f.hook("send", func(p map[string]any) string {
		if a, _ := json.Marshal(p["attachments"]); strings.Contains(string(a), "video/mp4") {
			return `error {"code":-1,"message":"too large"}`
		}
		return `{"timestamp":77}`
	})
	if sent := c.Send(alice, "Look", pic, nil, 0, clips, feature.Markup{}); len(sent) != 1 || sent[0] != 77 {
		t.Fatalf("refused: sent %v", sent)
	}
	s = f.calls("send")
	if last := s[len(s)-1]; len(s) != 4 || last["message"] != "Look" || len(last["attachments"].([]any)) != 1 {
		t.Fatalf("refused: %v", s)
	}
	if !strings.Contains(logs.String(), "a post goes without its video") || strings.Contains(logs.String(), "send failed") {
		t.Fatalf("logs:\n%s", logs)
	}
	if sent := c.Send(alice, "", nil, nil, 0, clips, feature.Markup{}); len(sent) != 0 || len(f.calls("send")) != 5 {
		t.Fatalf("alone, refused: sent %v", sent)
	}
}

// A send with a video waits longer for signal-cli than one without.
func TestSendVideoWaits(t *testing.T) {
	defer func(a, b time.Duration) { sendTimeout, videoTimeout = a, b }(sendTimeout, videoTimeout)
	sendTimeout, videoTimeout = 50*time.Millisecond, 10*time.Second
	f := newFake(t)
	c := newClient(f.sock, only(), nil)
	run(t, c, f)
	f.hook("send", func(map[string]any) string { time.Sleep(200 * time.Millisecond); return `{"timestamp":78}` })
	if sent := c.Send(feature.Chat{User: aliceID}, "Look", nil, nil, 0, &feature.Clips{Video: &feature.Video{Data: []byte("an mp4")}}, feature.Markup{}); len(sent) != 1 || sent[0] != 78 {
		t.Fatalf("sent %v", sent)
	}
	if n := len(f.calls("send")); n != 1 {
		t.Fatalf("%d sends", n)
	}
}

// A DM's timer is turned on with updateContact, but not over one already
// on, nor when signal-cli can't say.
func TestSetTimer(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	f.set("updateContact", `{}`)
	c := newClient(f.sock, allowAll(), nil)
	run(t, c, f)
	set := func(chat feature.Chat) bool { return c.SetTimer(context.Background(), chat, 7*24*time.Hour) }
	f.set("listContacts", `[{"uuid":"`+aliceID+`","messageExpirationTime":3600}]`)
	if set(feature.Chat{User: aliceID}) || len(f.calls("updateContact")) != 0 {
		t.Error("set over a timer already on")
	}
	f.set("listContacts", `[{"uuid":"`+aliceID+`","messageExpirationTime":0}]`)
	if !set(feature.Chat{User: aliceID}) {
		t.Fatal("not set")
	}
	if got := f.calls("updateContact"); len(got) != 1 || len(got[0]) != 2 || got[0]["recipient"] != aliceID || got[0]["expiration"] != 604800.0 {
		t.Errorf("updateContact %v", got)
	}
}
