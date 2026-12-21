package discord

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/robdevops/signalbot/internal/feature"
)

// voiceClip is n made-up MPEG-1 Layer III frames, 128 kbit/s at 44.1 kHz,
// mono, of no audio: n*1152/44100 seconds.
func voiceClip(n int) []byte {
	frame := append([]byte{0xFF, 0xFB, 0x90, 0xC0}, make([]byte, 417-4)...)
	return bytes.Repeat(frame, n)
}

// A post's clip goes first as a voice message of its own, replying where
// the post does; the text and picture follow without it.
func TestSendVoiceMessage(t *testing.T) {
	f := newFake(t)
	c := connected(f.client())
	ch := feature.Chat{GroupID: group}
	clip := voiceClip(134) // 3.5 s
	sent := c.Send(ch, "a picture", []feature.Picture{{Data: []byte("p1"), Name: "Rain"}}, nil, 1200000000000000005, clip, feature.Markup{})
	calls := f.callsTo("POST /channels/" + chanID + "/messages")
	if len(sent) != 2 || len(calls) != 2 {
		t.Fatalf("sent %v; calls %v", sent, f.routes())
	}
	v := calls[0]
	if _, ok := v.Body["content"]; ok || v.Body["flags"] != float64(8192) || v.Body["embeds"] != nil {
		t.Fatalf("voice message %+v", v.Body)
	}
	if ref, _ := v.Body["message_reference"].(map[string]any); ref["message_id"] != "1200000000000000005" {
		t.Fatalf("voice message's reply %+v", v.Body)
	}
	atts, _ := v.Body["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("attachments %+v", v.Body["attachments"])
	}
	a := atts[0].(map[string]any)
	wave, err := base64.StdEncoding.DecodeString(a["waveform"].(string))
	if a["id"] != "0" || a["filename"] != "voice.mp3" || a["duration_secs"] != 3.5 || err != nil || len(wave) != 35 {
		t.Fatalf("attachment %+v, %d samples", a, len(wave))
	}
	if strings.Join(v.Files, " ") != "files[0]=voice.mp3" || strings.Join(v.Types, " ") != "audio/mpeg" {
		t.Fatalf("files %v, types %v", v.Files, v.Types)
	}
	p := calls[1]
	if p.Body["content"] != "a picture" || strings.Join(p.Files, " ") != "files[0]=Rain.png" || p.Body["message_reference"] != nil || p.Body["flags"] != nil {
		t.Fatalf("the post after it %+v, files %v", p.Body, p.Files)
	}
	c.mu.Lock()
	mine := c.authors[sent[0]] == prefix+c.selfID()
	c.mu.Unlock()
	if !mine {
		t.Fatal("the voice message isn't noted as the bot's")
	}

	// silent, and long: 256 samples; a clip alone is one message
	sent = c.Send(ch, "", nil, nil, 0, voiceClip(1200), feature.Markup{Silent: true}) // 31.3 s
	calls = f.callsTo("POST /channels/" + chanID + "/messages")
	v = calls[len(calls)-1]
	a = v.Body["attachments"].([]any)[0].(map[string]any)
	wave, _ = base64.StdEncoding.DecodeString(a["waveform"].(string))
	if len(sent) != 1 || len(calls) != 3 || v.Body["flags"] != float64(4096|8192) || len(wave) != 256 {
		t.Fatalf("silent: sent %v, %+v, %d samples", sent, v.Body, len(wave))
	}
	// a short one has a sample at least
	c.Send(ch, "", nil, nil, 0, voiceClip(3), feature.Markup{})
	calls = f.callsTo("POST /channels/" + chanID + "/messages")
	a = calls[len(calls)-1].Body["attachments"].([]any)[0].(map[string]any)
	if wave, _ = base64.StdEncoding.DecodeString(a["waveform"].(string)); len(wave) != 1 {
		t.Fatalf("short: %d samples", len(wave))
	}
}

// A clip that isn't an MP3 Discord can play, one Discord refuses as a
// voice message, and one with only buttons go as a file, clip.mp3.
func TestSendVoiceFallsBack(t *testing.T) {
	f := newFake(t)
	logs := captureLogs(t)
	c := connected(f.client())
	ch := feature.Chat{GroupID: group}
	route := "POST /channels/" + chanID + "/messages"
	sent := c.Send(ch, "hi", nil, nil, 0, []byte("not an mp3"), feature.Markup{})
	calls := f.callsTo(route)
	if len(sent) != 1 || len(calls) != 1 || calls[0].Body["content"] != "hi" || strings.Join(calls[0].Files, " ") != "files[0]=clip.mp3" || calls[0].Body["flags"] != nil {
		t.Fatalf("not an MP3: sent %v, calls %+v", sent, calls)
	}
	if !strings.Contains(logs.String(), "goes as a file") {
		t.Fatalf("logs:\n%s", logs)
	}

	f.errs[route] = []int{400}
	sent = c.Send(ch, "hi", []feature.Picture{{Data: []byte("p1")}}, nil, 1200000000000000005, voiceClip(40), feature.Markup{})
	calls = f.callsTo(route)[1:]
	if len(sent) != 1 || len(calls) != 2 || calls[0].Body["flags"] != float64(8192) {
		t.Fatalf("refused: sent %v, calls %+v", sent, calls)
	}
	if p := calls[1]; p.Body["content"] != "hi" || strings.Join(p.Files, " ") != "files[0]=picture1.png files[1]=clip.mp3" || p.Body["message_reference"] == nil {
		t.Fatalf("refused: the post %+v, files %v", p.Body, p.Files)
	}
	if !strings.Contains(logs.String(), "voice message was refused") {
		t.Fatalf("logs:\n%s", logs)
	}

	buttons := [][]feature.Button{{{Label: "again", Data: "again"}}}
	sent = c.Send(ch, "", nil, nil, 0, voiceClip(40), feature.Markup{Buttons: buttons})
	calls = f.callsTo(route)[3:]
	if len(sent) != 1 || len(calls) != 1 || calls[0].Body["flags"] != nil || calls[0].Body["components"] == nil || strings.Join(calls[0].Files, " ") != "files[0]=clip.mp3" {
		t.Fatalf("buttons: sent %v, calls %+v", sent, calls)
	}
}

// Answering a slash command, the voice message goes to the channel, and
// the text answers the command.
func TestSendVoiceAnsweringACommand(t *testing.T) {
	f := newFake(t)
	c := connected(f.client())
	m := load(t, one(t, c.events("INTERACTION_CREATE", json.RawMessage(`{"id":"1250000000000000002","application_id":"app1","type":2,"token":"tok2",`+inDM+
		`,"user":{"id":"`+alice+`","username":"alice","global_name":"Alice"},"data":{"name":"hello","type":1}}`))))
	f.waitCalls("POST /interactions/1250000000000000002/tok2/callback", 1)
	c.Answering(m.Chat, m.Timestamp)
	sent := c.Send(m.Chat, "listen", nil, nil, 0, voiceClip(40), feature.Markup{})
	c.Answered(m.Chat)
	v := f.callsTo("POST /channels/" + dmChan + "/messages")
	o := f.callsTo("PATCH /webhooks/app1/tok2/messages/@original")
	if len(sent) != 2 || len(v) != 1 || v[0].Body["flags"] != float64(8192) || len(o) != 1 || o[0].Body["content"] != "listen" || len(o[0].Files) != 0 {
		t.Fatalf("sent %v; calls %v", sent, f.routes())
	}
}
