package slack

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
)

// failing has f do as how says of each request, by its method: "drop" its
// connection, keep it "slow" past its time, answer 503 with an error of
// Slack's own ("503"), another error with 200, or "" as usual.
func failing(f *fakeSlack, how func(method string) string) {
	inner := f.srv.Config.Handler
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch h := how(strings.TrimPrefix(r.URL.Path, "/")); h {
		case "":
			inner.ServeHTTP(w, r)
		case "slow":
			io.Copy(io.Discard, r.Body) // or its end isn't noticed
			<-r.Context().Done()
			panic(http.ErrAbortHandler)
		case "drop":
			panic(http.ErrAbortHandler)
		case "503":
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"ok":false,"error":"service_unavailable"}`))
		default:
			w.Write([]byte(`{"ok":false,"error":"` + h + `"}`))
		}
	})
}

// A picture that is told to wait, or can't reach Slack, keeps the whole post
// waiting; one that fails while Slack answers, even by using up its time,
// is left off, and the text goes. So for one picture as a block, and a
// gallery of them.
func TestSendPictureFails(t *testing.T) {
	captureLogs(t)
	defer func(d time.Duration) { picturesWait = d }(picturesWait)
	picturesWait = 100 * time.Millisecond
	for _, tc := range []struct {
		how  string
		why  feature.Failure
		text bool
	}{
		{"ratelimited", feature.Down, false},
		{"drop all", feature.Down, false},
		{"drop", feature.Refused, true},
		{"slow", feature.Refused, true},
		{"file_uploads_disabled", feature.Refused, true},
	} {
		for _, n := range []int{1, minGallery} {
			f := newFake(t)
			failing(f, func(method string) string {
				switch {
				case tc.how == "drop all":
					return "drop"
				case strings.HasPrefix(method, "files.getUpload"):
					return tc.how
				}
				return ""
			})
			c := connected(f.client(t))
			var pics []feature.Picture
			for i := range n {
				pics = append(pics, feature.Picture{Data: []byte{'p', byte('0' + i)}})
			}
			var why feature.Failure
			ids := c.Send(feature.Chat{GroupID: "slack:" + channel}, "The gate.", pics, nil, 0, &feature.Clips{Why: &why}, feature.Markup{})
			if posted := len(f.callsTo("chat.postMessage")) == 1; (len(ids) == 1) != tc.text || posted != tc.text || why != tc.why {
				t.Errorf("%s, %d pictures: ids %v, why %v, posted %v", tc.how, n, ids, why, posted)
			}
		}
	}
}

// A gallery Slack doesn't say it took, or says to share later, is one to
// send again; one it fails itself goes as image blocks.
func TestSendGalleryFails(t *testing.T) {
	captureLogs(t)
	pics := []feature.Picture{{Data: []byte("p0")}, {Data: []byte("p1")}, {Data: []byte("p2")}}
	for _, tc := range []struct {
		how  string
		why  feature.Failure
		sent int
	}{
		{"drop", feature.Unsure, 0},
		{"ratelimited", feature.Down, 0},
		{"internal_error", feature.Refused, 1},
	} {
		f := newFake(t)
		failing(f, func(method string) string {
			if method == "files.completeUploadExternal" {
				return tc.how
			}
			return ""
		})
		c := connected(f.client(t))
		var why feature.Failure
		ids := c.Send(feature.Chat{GroupID: "slack:" + channel}, "The gate.", pics, nil, 0, &feature.Clips{Why: &why}, feature.Markup{})
		if len(ids) != tc.sent || why != tc.why {
			t.Errorf("%s: ids %v, why %v", tc.how, ids, why)
		}
	}
}

// A post of a sound clip alone counts as sent once it is shared.
func TestSendClipAlone(t *testing.T) {
	f := newFake(t)
	c := connected(f.client(t))
	if ids := c.Send(feature.Chat{GroupID: "slack:" + channel}, "", nil, nil, 0, &feature.Clips{Audio: []byte("ID3clip")}, feature.Markup{}); len(ids) != 1 {
		t.Fatalf("ids %v", ids)
	}
}

// Slack failing itself, by a code of its own or a 5xx, isn't answering:
// Up says no, and a text waits; one it refuses doesn't.
func TestSlackFails(t *testing.T) {
	captureLogs(t)
	for how, away := range map[string]bool{
		"503": true, "internal_error": true, "fatal_error": true, "service_unavailable": true, "request_timeout": true, "team_added_to_org": true,
		"invalid_auth": false, "ratelimited": false,
	} {
		f := newFake(t)
		failing(f, func(method string) string { return how })
		c := connected(f.client(t))
		if up := c.Up(t.Context()); up == away {
			t.Errorf("%s: up %v", how, up)
		}
		var why feature.Failure
		ids := c.Send(feature.Chat{GroupID: "slack:" + channel}, "Hi, Alice.", nil, nil, 0, &feature.Clips{Why: &why}, feature.Markup{})
		if want := away || how == "ratelimited"; len(ids) != 0 || (why == feature.Down) != want {
			t.Errorf("%s: ids %v, why %v", how, ids, why)
		}
	}
}

// A failed edit says why, by its own error, though Slack answers at once
// after it; one whose picture is told to wait does too, rather than go
// without it.
func TestEditFailure(t *testing.T) {
	captureLogs(t)
	pic := []feature.Picture{{Data: []byte("p0")}}
	for _, tc := range []struct {
		method, how string
		pics        []feature.Picture
		why         feature.Failure
	}{
		{"chat.update", "drop", nil, feature.Unsure},
		{"chat.update", "503", nil, feature.Unsure},
		{"chat.update", "ratelimited", nil, feature.Down},
		{"chat.update", "message_not_found", nil, feature.Refused},
		{"files.getUploadURLExternal", "ratelimited", pic, feature.Down},
	} {
		f := newFake(t)
		failing(f, func(method string) string {
			if method == tc.method {
				return tc.how
			}
			return ""
		})
		c := connected(f.client(t))
		var why feature.Failure
		if ids := c.Edit(feature.Chat{GroupID: "slack:" + channel}, 1700000000000001, "Hi, Bob.", tc.pics, nil, &feature.Clips{Why: &why}, feature.Markup{}); len(ids) != 0 || why != tc.why {
			t.Errorf("%s %s: ids %v, why %v", tc.method, tc.how, ids, why)
		}
	}
}

// An edit whose new picture is refused, one of several too, fails and
// leaves the message as it was, rather than take the old picture away.
func TestEditPictureRefused(t *testing.T) {
	captureLogs(t)
	pics := []feature.Picture{{Data: []byte("p0")}, {Data: []byte("p1")}}
	for _, text := range []string{"", "Hi, Bob."} {
		for n := 1; n <= 2; n++ {
			f := newFake(t)
			f.fail("files.getUploadURLExternal", "file_uploads_disabled")
			c := connected(f.client(t))
			why := feature.Down
			ids := c.Edit(feature.Chat{GroupID: "slack:" + channel}, 1700000000000001, text, pics[:n], nil, &feature.Clips{Why: &why}, feature.Markup{Buttons: [][]feature.Button{{{Label: "Next", Data: "next"}}}})
			if len(ids) != 0 || why != feature.Refused || len(f.callsTo("chat.update")) != 0 {
				t.Errorf("%q, %d pictures: ids %v, why %v, updates %v", text, n, ids, why, f.callsTo("chat.update"))
			}
		}
	}
}
