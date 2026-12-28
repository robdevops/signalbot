package telegram

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
)

// flaky makes the connection of c's next drops requests fail.
func flaky(t *testing.T, c *Client) (drops *atomic.Int32) {
	drops = &atomic.Int32{}
	c.http = &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if drops.Add(-1) >= 0 {
			return nil, errors.New("no route")
		}
		return new(net.Dialer).DialContext(ctx, network, addr)
	}}}
	old := blips
	blips = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { blips = old })
	return drops
}

// A send whose connection dropped is made again. While Telegram can't be
// reached, a post with a picture isn't sent without it: the whole is said
// to wait, as one a 429 asks to wait longer than a send does.
func TestSendDown(t *testing.T) {
	f, c := gated(t, "")
	drops := flaky(t, c)
	alice := feature.Chat{User: "1111111"}
	pic := []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\n")}}
	f.results["sendPhoto"] = `{"message_id":501}`

	drops.Store(2)
	var why feature.Failure
	if ids := c.Send(alice, "Hi, Bob.", nil, nil, 0, &feature.Clips{Why: &why}, feature.Markup{}); !reflect.DeepEqual(ids, []int64{500}) || why == feature.Down || len(f.callsTo("sendMessage")) != 1 {
		t.Fatalf("a dropped connection: ids %v, why %v", ids, why)
	}
	for _, pics := range [][]feature.Picture{nil, pic} {
		why = feature.Refused
		drops.Store(1000)
		if ids := c.Send(alice, "The gate.", pics, nil, 0, &feature.Clips{Why: &why}, feature.Markup{}); len(ids) != 0 || why != feature.Down {
			t.Fatalf("down: ids %v, why %v", ids, why)
		}
	}
	drops.Store(2) // both of the upload's tries, and Telegram is back before it is asked
	why = feature.Refused
	if ids := c.Send(alice, "The gate.", pic, nil, 0, &feature.Clips{Why: &why}, feature.Markup{}); len(ids) != 0 || why != feature.Down {
		t.Fatalf("back at once: ids %v, why %v", ids, why)
	}
	drops.Store(0)
	if n := len(f.callsTo("sendMessage")); n != 1 {
		t.Fatalf("%d texts", n)
	}

	why = feature.Refused
	f.set("sendMessage", `{"message_id":502}`)
	f.fail("sendMessage", `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":9999}}`)
	if ids := c.Send(alice, "Hi.", nil, nil, 0, &feature.Clips{Why: &why}, feature.Markup{}); len(ids) != 0 || why != feature.Down {
		t.Fatalf("told to wait: ids %v, why %v", ids, why)
	}
	why = feature.Refused
	f.fail("sendMessage", `{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`)
	if ids := c.Send(alice, "Hi.", nil, nil, 0, &feature.Clips{Why: &why}, feature.Markup{}); len(ids) != 0 || why == feature.Down {
		t.Fatalf("refused: ids %v, why %v", ids, why)
	}
}

// A text that got to Telegram and wasn't answered, or by a gateway's error,
// may have gone: it isn't made again in place, for a reply or an addon's
// post.
func TestSendUnanswered(t *testing.T) {
	captureLogs(t)
	for _, code := range []int{0, http.StatusGatewayTimeout} {
		for _, asks := range []bool{false, true} {
			f, c := gated(t, "")
			flaky(t, c) // for its short waits
			inner := f.srv.Config.Handler
			var sends atomic.Int32
			f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/sendMessage") {
					inner.ServeHTTP(w, r)
					return
				}
				sends.Add(1)
				if code == 0 {
					io.Copy(io.Discard, r.Body)
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(code)
			})
			why := feature.Refused
			var clips *feature.Clips
			if asks {
				clips = &feature.Clips{Why: &why}
			}
			if ids := c.Send(feature.Chat{User: "1111111"}, "Hi, Bob.", nil, nil, 0, clips, feature.Markup{}); len(ids) != 0 || sends.Load() != 1 || asks != (why == feature.Unsure) {
				t.Errorf("%d, %v: ids %v, %d sends, why %v", code, asks, ids, sends.Load(), why)
			}
		}
	}
}

// A long post whose second message can't reach Telegram is one to send
// again whole; one Telegram refuses there keeps what went.
func TestSendPartDown(t *testing.T) {
	f, c := gated(t, "")
	flaky(t, c) // for its short waits
	inner := f.srv.Config.Handler
	var sends atomic.Int32
	var fail atomic.Value
	fail.Store("")
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			sends.Add(1)
		}
		switch {
		case sends.Load() < 2:
			inner.ServeHTTP(w, r)
		case fail.Load() == "":
			panic(http.ErrAbortHandler)
		default:
			w.Write([]byte(fail.Load().(string)))
		}
	})
	for _, tc := range []struct {
		fail string
		down bool
		sent int
	}{
		{"", true, 0},
		{`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":9999}}`, true, 0},
		{`{"ok":false,"error_code":403,"description":"Forbidden"}`, false, 1},
	} {
		fail.Store(tc.fail)
		sends.Store(0)
		var why feature.Failure
		ids := c.Send(feature.Chat{User: "1111111"}, strings.Repeat("The lantern swings. ", 300), nil, nil, 0, &feature.Clips{Why: &why}, feature.Markup{})
		if len(ids) != tc.sent || (why == feature.Down) != tc.down {
			t.Fatalf("%q: ids %v, why %v", tc.fail, ids, why)
		}
	}
}
