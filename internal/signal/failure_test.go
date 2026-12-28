package signal

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/allow"
)

const away = `error {"code":-3,"message":"Failed"}`

// slowSends makes sends time out soon.
func slowSends(t *testing.T) {
	a, b := sendTimeout, videoTimeout
	sendTimeout, videoTimeout = 50*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { sendTimeout, videoTimeout = a, b })
}

// A picture or a sound clip that signal-cli is too slow with, or refuses,
// is left off, and never makes what went before it go again, though Signal
// was away a moment ago.
func TestSendSlowUpload(t *testing.T) {
	slowSends(t)
	captureLogs(t)
	pic := []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\n")}}
	for _, tc := range []struct{ slow, want string }{
		{"image/", "clip,text+picture,text"},
		{"audio/", "clip,text+picture"},
	} {
		f := newFake(t)
		c := newClient(f.sock, allow.Policy{}, nil)
		run(t, c, f)
		var got []string
		f.hook("send", func(p map[string]any) string {
			files := fmt.Sprint(p["attachments"])
			what := "text"
			if strings.Contains(files, "audio/") {
				what = "clip"
			} else if p["attachments"] != nil {
				what = "text+picture"
			}
			got = append(got, what)
			if strings.Contains(files, tc.slow) {
				return "silence"
			}
			return `{"timestamp":1000}`
		})
		var why feature.Failure
		sent := c.Send(feature.Chat{User: aliceID}, "The gate.", pic, nil, 0, &feature.Clips{Audio: []byte("ID3clip"), Why: &why}, feature.Markup{})
		if s := strings.Join(got, ","); s != tc.want || why != feature.Refused || len(sent) == 0 {
			t.Errorf("%s: went %s, sent %v, why %v", tc.slow, s, sent, why)
		}
	}
}

// An upload whose connection fails while texts go is left off; where the
// text's fails too, or there is none, the whole post waits.
func TestSendUploadHostDown(t *testing.T) {
	captureLogs(t)
	const drop = `error {"code":-32603,"message":"Failed to send message: timeout (SocketTimeoutException)"}`
	pic := []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\n")}}
	for _, tc := range []struct {
		name, body, text string
		clips            feature.Clips
		sent, sends      int
		why              feature.Failure
	}{
		{"a video and a picture", "The gate.", `{"timestamp":1000}`, feature.Clips{Video: &feature.Video{Data: []byte("mp4")}}, 1, 3, feature.Refused},
		{"a clip and a picture", "The gate.", `{"timestamp":1000}`, feature.Clips{Audio: []byte("ID3clip")}, 1, 3, feature.Refused},
		{"no network", "The gate.", drop, feature.Clips{Audio: []byte("ID3clip")}, 0, 3, feature.Down},
		{"no text", "", "", feature.Clips{Audio: []byte("ID3clip")}, 0, 2, feature.Down},
		{"no text, but the clip went", "", "clip", feature.Clips{Audio: []byte("ID3clip")}, 1, 2, feature.Refused},
		{"refused", "The gate.", `error {"code":-1,"message":"No such group"}`, feature.Clips{}, 0, 2, feature.Refused},
	} {
		f := newFake(t)
		c := newClient(f.sock, allow.Policy{}, nil)
		run(t, c, f)
		n := 0
		f.hook("send", func(p map[string]any) string {
			n++
			if tc.text == "clip" && p["voiceNote"] != nil {
				return `{"timestamp":1000}`
			}
			if p["attachments"] != nil {
				return drop
			}
			return tc.text
		})
		var why feature.Failure
		tc.clips.Why = &why
		if sent := c.Send(feature.Chat{User: aliceID}, tc.body, pic, nil, 0, &tc.clips, feature.Markup{}); len(sent) != tc.sent || n != tc.sends || why != tc.why {
			t.Errorf("%s: sent %v in %d sends, why %v", tc.name, sent, n, why)
		}
		if tc.name == "refused" && !c.Up(t.Context()) {
			t.Errorf("%s: Signal isn't up", tc.name)
		}
	}
}

// A text signal-cli doesn't answer is tried a few more times, or till
// signal-cli is back where it is gone; one after a clip that went isn't
// while it is up, so that doesn't come again. An answer that can't be read
// is no reason to send again at all.
func TestSendUnanswered(t *testing.T) {
	slowSends(t)
	captureLogs(t)
	clip := []byte("ID3clip")
	for _, tc := range []struct {
		name, answer, accounts string
		audio                  []byte
		sent                   int
		why                    feature.Failure
	}{
		{"up", "silence", `[]`, nil, 0, feature.Unsure},
		{"gone", "silence", away, nil, 0, feature.Down},
		{"up, after a clip", "silence", `[]`, clip, 1, feature.Refused},
		{"gone, after a clip", "silence", away, clip, 0, feature.Down},
		{"malformed", `"x"`, away, nil, 0, feature.Refused},
		{"too large", `{"x":"` + strings.Repeat("A", maxLine) + `"}`, away, nil, 0, feature.Refused},
	} {
		if tc.name == "too large" {
			sendTimeout = 5 * time.Second
		}
		f := newFake(t)
		c := newClient(f.sock, allow.Policy{}, nil)
		run(t, c, f)
		f.set("listAccounts", tc.accounts)
		f.hook("send", func(p map[string]any) string {
			if p["attachments"] != nil {
				return `{"timestamp":1000}`
			}
			return tc.answer
		})
		var why feature.Failure
		sent := c.Send(feature.Chat{User: aliceID}, "Hi, Alice.", nil, nil, 0, &feature.Clips{Audio: tc.audio, Why: &why}, feature.Markup{})
		if len(sent) != tc.sent || why != tc.why {
			t.Errorf("%s: sent %v, why %v", tc.name, sent, why)
		}
	}
}

// A failed edit says why, with pictures too.
func TestEditFailure(t *testing.T) {
	slowSends(t)
	captureLogs(t)
	f := newFake(t)
	c := newClient(f.sock, allow.Policy{}, nil)
	run(t, c, f)
	pic := []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\n")}}
	var got []feature.Failure
	for _, answer := range []string{away, "silence", `error {"code":-1,"message":"No such group"}`} {
		for _, pics := range [][]feature.Picture{nil, pic} {
			c.awayAt.Store(0)
			f.set("send", answer)
			var why feature.Failure
			if ids := c.Edit(feature.Chat{User: aliceID}, 1, "Hi, Bob.", pics, nil, &feature.Clips{Why: &why}, feature.Markup{}); len(ids) != 0 {
				t.Errorf("%s: %v", answer, ids)
			}
			got = append(got, why)
		}
	}
	if want := []feature.Failure{feature.Down, feature.Down, feature.Unsure, feature.Unsure, feature.Refused, feature.Refused}; !reflect.DeepEqual(got, want) {
		t.Fatalf("why %v, want %v", got, want)
	}
}
