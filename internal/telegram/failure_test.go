package telegram

import (
	"bytes"
	"image"
	"image/png"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
)

// failing has f do as how says of each request, by its method: "drop" its
// connection, as after a "slow" one's time is up, or answer as usual.
func failing(f *fakeAPI, how func(method string) string) {
	inner := f.srv.Config.Handler
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch how(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]) {
		case "slow":
			io.Copy(io.Discard, r.Body) // or its end isn't noticed
			<-r.Context().Done()
			panic(http.ErrAbortHandler)
		case "drop":
			panic(http.ErrAbortHandler)
		}
		inner.ServeHTTP(w, r)
	})
}

// Uploads that fail while Telegram answers are tried only twice and take
// none of the text's time: it goes, though they used up their own.
func TestSendUploadsFail(t *testing.T) {
	captureLogs(t)
	defer func(b []time.Duration, d time.Duration) { blips, partTimeout = b, d }(blips, partTimeout)
	blips, partTimeout = slices.Repeat([]time.Duration{time.Millisecond}, 4), 200*time.Millisecond
	pic := feature.Picture{Data: []byte("\x89PNG\r\n\x1a\n")}
	for _, tc := range []struct {
		how  string
		pics []feature.Picture
	}{
		{"drop", []feature.Picture{pic}},
		{"slow", []feature.Picture{pic}},
		{"slow", []feature.Picture{pic, pic}},
	} {
		f, c := gated(t, "")
		var tries atomic.Int32
		failing(f, func(method string) string {
			if method == "sendPhoto" || method == "sendMediaGroup" || method == "sendVoice" || method == "sendAudio" {
				tries.Add(1)
				return tc.how
			}
			return ""
		})
		var why feature.Failure
		ids := c.Send(feature.Chat{User: "1111111"}, "The gate.", tc.pics, nil, 0, &feature.Clips{Audio: []byte("ID3clip"), Why: &why}, feature.Markup{})
		if n := tries.Load(); len(ids) != 1 || len(f.callsTo("sendMessage")) != 1 || why != feature.Refused || n > 6 {
			t.Errorf("%s, %d pictures: ids %v, why %v, %d uploads", tc.how, len(tc.pics), ids, why, n)
		}
	}
}

// A sticker told to wait keeps its post waiting, rather than go as a photo.
func TestSendStickerWaits(t *testing.T) {
	captureLogs(t)
	f, c := gated(t, "")
	for _, m := range []string{"sendSticker", "sendDocument"} {
		f.fail(m, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":9999}}`)
	}
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	pic := []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\nxx"), Sticker: b.Bytes()}}
	var why feature.Failure
	if ids := c.Send(feature.Chat{User: "1111111"}, "The gate.", pic, nil, 0, &feature.Clips{Why: &why}, feature.Markup{}); len(ids) != 0 || why != feature.Down {
		t.Fatalf("ids %v, why %v", ids, why)
	}
}

// A sticker that a gateway's error answered may have gone, so no photo of
// it follows.
func TestSendStickerUnanswered(t *testing.T) {
	captureLogs(t)
	f, c := gated(t, "")
	inner := f.srv.Config.Handler
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendSticker") {
			w.WriteHeader(http.StatusGatewayTimeout)
			w.Write([]byte("<html>"))
			return
		}
		inner.ServeHTTP(w, r)
	})
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	pic := []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\nxx"), Sticker: b.Bytes()}}
	c.Send(feature.Chat{User: "1111111"}, "", pic, nil, 0, nil, feature.Markup{})
	if n := len(f.callsTo("sendPhoto")) + len(f.callsTo("sendDocument")); n != 0 {
		t.Fatalf("%d photos", n)
	}
}

// A failed edit or delete says why: by its own error, though Telegram
// answers at once after it.
func TestEditFailure(t *testing.T) {
	captureLogs(t)
	defer func(b []time.Duration) { blips = b }(blips)
	blips = nil
	const wait = `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":9999}}`
	const no = `{"ok":false,"error_code":403,"description":"Forbidden"}`
	const broken = `{"ok":false,"error_code":500,"description":"Internal Server Error"}`
	chat := feature.Chat{User: "1111111"}
	for _, tc := range []struct {
		how string
		why feature.Failure
	}{
		{"drop", feature.Unsure}, {broken, feature.Unsure}, {wait, feature.Down}, {no, feature.Refused}, {"drop all", feature.Down},
	} {
		f, c := gated(t, "")
		f.fail("editMessageText", tc.how)
		f.fail("deleteMessage", tc.how)
		failing(f, func(method string) string {
			if tc.how == "drop all" || tc.how == "drop" && method != "getMe" {
				return "drop"
			}
			return ""
		})
		var why feature.Failure
		if ids := c.Edit(chat, 500, "Hi, Bob.", nil, nil, &feature.Clips{Why: &why}, feature.Markup{}); len(ids) != 0 || why != tc.why {
			t.Errorf("%s: an edit: ids %v, why %v", tc.how, ids, why)
		}
		why = feature.Refused
		f.fail("editMessageMedia", tc.how)
		if ids := c.EditVideo(chat, 500, "Hi, Bob.", &feature.Clips{Video: &feature.Video{Data: []byte("an mp4")}, Why: &why}, nil, feature.Markup{}); tc.why != feature.Refused && (len(ids) != 0 || why != tc.why) {
			t.Errorf("%s: a video's edit: ids %v, why %v", tc.how, ids, why)
		}
		if gone, why := c.Delete(t.Context(), chat, 500); gone || why != tc.why {
			t.Errorf("%s: a delete: gone %v, why %v", tc.how, gone, why)
		}
	}
}
