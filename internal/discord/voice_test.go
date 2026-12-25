package discord

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
	"time"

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
	sent := c.Send(ch, "a picture", []feature.Picture{{Data: []byte("p1"), Name: "Rain"}}, nil, 1200000000000000005, &feature.Clips{Audio: clip}, feature.Markup{})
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
	sent = c.Send(ch, "", nil, nil, 0, &feature.Clips{Audio: voiceClip(1200)}, feature.Markup{Silent: true}) // 31.3 s
	calls = f.callsTo("POST /channels/" + chanID + "/messages")
	v = calls[len(calls)-1]
	a = v.Body["attachments"].([]any)[0].(map[string]any)
	wave, _ = base64.StdEncoding.DecodeString(a["waveform"].(string))
	if len(sent) != 1 || len(calls) != 3 || v.Body["flags"] != float64(4096|8192) || len(wave) != 256 {
		t.Fatalf("silent: sent %v, %+v, %d samples", sent, v.Body, len(wave))
	}
	// a short one has a sample at least
	c.Send(ch, "", nil, nil, 0, &feature.Clips{Audio: voiceClip(3)}, feature.Markup{})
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
	sent := c.Send(ch, "hi", nil, nil, 0, &feature.Clips{Audio: []byte("not an mp3")}, feature.Markup{})
	calls := f.callsTo(route)
	if len(sent) != 1 || len(calls) != 1 || calls[0].Body["content"] != "hi" || strings.Join(calls[0].Files, " ") != "files[0]=clip.mp3" || calls[0].Body["flags"] != nil {
		t.Fatalf("not an MP3: sent %v, calls %+v", sent, calls)
	}
	if !strings.Contains(logs.String(), "goes as a file") {
		t.Fatalf("logs:\n%s", logs)
	}

	f.errs[route] = []int{400}
	sent = c.Send(ch, "hi", []feature.Picture{{Data: []byte("p1")}}, nil, 1200000000000000005, &feature.Clips{Audio: voiceClip(40)}, feature.Markup{})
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
	sent = c.Send(ch, "", nil, nil, 0, &feature.Clips{Audio: voiceClip(40)}, feature.Markup{Buttons: buttons})
	calls = f.callsTo(route)[3:]
	if len(sent) != 1 || len(calls) != 1 || calls[0].Body["flags"] != nil || calls[0].Body["components"] == nil || strings.Join(calls[0].Files, " ") != "files[0]=clip.mp3" {
		t.Fatalf("buttons: sent %v, calls %+v", sent, calls)
	}
}

// A voice message that fails but isn't refused may have gone: the text
// and picture go on without the clip, never sending it twice.
func TestSendVoiceFails(t *testing.T) {
	f := newFake(t)
	logs := captureLogs(t)
	c := connected(f.client())
	ch := feature.Chat{GroupID: group}
	route := "POST /channels/" + chanID + "/messages"
	for _, fail := range []string{"500", "429", "hang up"} {
		before := len(f.callsTo(route))
		switch fail {
		case "500":
			f.errs[route] = []int{500}
		case "429":
			f.errs[route] = []int{429, 429, 429}
		default:
			f.mu.Lock()
			f.hangUp[route] = 1
			f.mu.Unlock()
		}
		sent := c.Send(ch, "hi", []feature.Picture{{Data: []byte("p1")}}, nil, 1200000000000000005, &feature.Clips{Audio: voiceClip(40)}, feature.Markup{})
		calls := f.callsTo(route)[before:]
		voices := 0
		for _, k := range calls {
			if k.Body["flags"] == float64(8192) {
				voices++
			}
		}
		p := calls[len(calls)-1]
		if len(sent) != 1 || voices != len(calls)-1 || p.Body["content"] != "hi" || strings.Join(p.Files, " ") != "files[0]=picture1.png" || p.Body["message_reference"] == nil {
			t.Fatalf("%s: sent %v, calls %+v", fail, sent, calls)
		}
	}
	if n := strings.Count(logs.String(), "the post goes on without it"); n != 3 {
		t.Fatalf("%d errors logged:\n%s", n, logs)
	}
}

// A channel that forbids voice messages is sent its clips as files for
// voiceRetry, warned of once, then a voice message is tried again.
func TestSendVoiceForbidden(t *testing.T) {
	f := newFake(t)
	logs := captureLogs(t)
	c := connected(f.client())
	ch := feature.Chat{GroupID: group}
	route := "POST /channels/" + chanID + "/messages"
	f.errs[route] = []int{403}
	c.Send(ch, "hi", nil, nil, 0, &feature.Clips{Audio: voiceClip(40)}, feature.Markup{})
	sent := c.Send(ch, "again", nil, nil, 0, &feature.Clips{Audio: voiceClip(40)}, feature.Markup{})
	calls := f.callsTo(route)
	if len(sent) != 1 || len(calls) != 3 || calls[0].Body["flags"] != float64(8192) || strings.Join(calls[1].Files, " ") != "files[0]=clip.mp3" ||
		calls[2].Body["content"] != "again" || strings.Join(calls[2].Files, " ") != "files[0]=clip.mp3" {
		t.Fatalf("sent %v, calls %+v", sent, calls)
	}
	if n := strings.Count(logs.String(), "Send Voice Messages"); n != 1 {
		t.Fatalf("warned %d times:\n%s", n, logs)
	}
	c.mu.Lock()
	c.noVoice[chanID] = time.Now().Add(-time.Second)
	c.mu.Unlock()
	sent = c.Send(ch, "later", nil, nil, 0, &feature.Clips{Audio: voiceClip(40)}, feature.Markup{})
	if calls = f.callsTo(route)[3:]; len(sent) != 2 || len(calls) != 2 || calls[0].Body["flags"] != float64(8192) || len(calls[1].Files) != 0 {
		t.Fatalf("later: sent %v, calls %+v", sent, calls)
	}
}

// Answering a slash command, the voice message goes to the channel, and
// the text answers the command.
func TestSendVoiceAnsweringACommand(t *testing.T) {
	f := newFake(t)
	captureLogs(t)
	c := connected(f.client())
	m := load(t, one(t, c.events("INTERACTION_CREATE", json.RawMessage(`{"id":"1250000000000000002","application_id":"app1","type":2,"token":"tok2",`+inDM+
		`,"user":{"id":"`+alice+`","username":"alice","global_name":"Alice"},"data":{"name":"hello","type":1}}`))))
	f.waitCalls("POST /interactions/1250000000000000002/tok2/callback", 1)
	c.Answering(m.Chat, m.Timestamp)
	sent := c.Send(m.Chat, "listen", nil, nil, 0, &feature.Clips{Audio: voiceClip(40)}, feature.Markup{})
	c.Answered(m.Chat)
	voice := "POST /channels/" + dmChan + "/messages"
	patch := "PATCH /webhooks/app1/tok2/messages/@original"
	v := f.callsTo(voice)
	o := f.callsTo(patch)
	if len(sent) != 2 || len(v) != 1 || v[0].Body["flags"] != float64(8192) || v[0].Body["message_reference"] != nil || len(o) != 1 || o[0].Body["content"] != "listen" || len(o[0].Files) != 0 {
		t.Fatalf("sent %v; calls %v", sent, f.routes())
	}
	if r := strings.Join(f.routes(), "\n"); strings.Index(r, voice) > strings.Index(r, patch) {
		t.Fatalf("the voice message after the answer:\n%s", r)
	}

	// refused: the clip goes with the answer
	m = load(t, one(t, c.events("INTERACTION_CREATE", json.RawMessage(`{"id":"1250000000000000003","application_id":"app1","type":2,"token":"tok3",`+inDM+
		`,"user":{"id":"`+alice+`","username":"alice","global_name":"Alice"},"data":{"name":"hello","type":1}}`))))
	f.waitCalls("POST /interactions/1250000000000000003/tok3/callback", 1)
	f.errs[voice] = []int{403}
	c.Answering(m.Chat, m.Timestamp)
	sent = c.Send(m.Chat, "listen", nil, nil, 0, &feature.Clips{Audio: voiceClip(40)}, feature.Markup{})
	c.Answered(m.Chat)
	o = f.callsTo("PATCH /webhooks/app1/tok3/messages/@original")
	if len(sent) != 1 || len(f.callsTo(voice)) != 2 || len(o) != 1 || o[0].Body["content"] != "listen" || strings.Join(o[0].Files, " ") != "files[0]=clip.mp3" {
		t.Fatalf("refused: sent %v; calls %v", sent, f.routes())
	}
}

// An Ogg Vorbis clip is a voice message too, with its length and a
// waveform from its pages.
func TestSendOggVoice(t *testing.T) {
	page := func(samples uint64, body []byte) []byte {
		b := binary.LittleEndian.AppendUint64([]byte("OggS\x00\x00"), samples)
		return append(append(append(b, make([]byte, 12)...), 1, byte(len(body))), body...)
	}
	id := binary.LittleEndian.AppendUint32([]byte("\x01vorbis\x00\x00\x00\x00\x01"), 1000)
	clip := append(page(0, append(id, make([]byte, 14)...)), page(1500, make([]byte, 90))...)
	f := newFake(t)
	c := connected(f.client())
	c.Send(feature.Chat{GroupID: group}, "", nil, nil, 0, &feature.Clips{Audio: clip}, feature.Markup{})
	calls := f.callsTo("POST /channels/" + chanID + "/messages")
	if len(calls) != 1 || calls[0].Body["flags"] != float64(8192) || strings.Join(calls[0].Files, " ") != "files[0]=voice.ogg" || strings.Join(calls[0].Types, " ") != "audio/ogg" {
		t.Fatalf("calls %+v", calls)
	}
	a := calls[0].Body["attachments"].([]any)[0].(map[string]any)
	wave, _ := base64.StdEncoding.DecodeString(a["waveform"].(string))
	if a["duration_secs"] != 1.5 || len(wave) != 15 {
		t.Errorf("attachment %+v", a)
	}
}
