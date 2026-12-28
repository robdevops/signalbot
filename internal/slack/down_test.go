package slack

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/robdevops/signalbot/internal/feature"
)

// A post whose text went but whose sound clip, sent after it, can't reach
// Slack or is told to wait is one to send again whole; one whose clip alone
// fails while Slack answers, or is refused, goes without it.
func TestSendPartDown(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	inner := f.srv.Config.Handler
	var posted atomic.Bool
	var how atomic.Value
	how.Store("")
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upload := strings.Contains(r.URL.Path, "/files.")
		switch {
		case !posted.Load(), how.Load() != "away" && !upload:
			inner.ServeHTTP(w, r)
			if strings.HasSuffix(r.URL.Path, "/chat.postMessage") {
				posted.Store(true)
			}
		case how.Load() == "away", how.Load() == "upload fails":
			panic(http.ErrAbortHandler)
		case how.Load() == "wait":
			w.Write([]byte(`{"ok":false,"error":"ratelimited"}`))
		default:
			w.Write([]byte(`{"ok":false,"error":"not_in_channel"}`))
		}
	})
	c := connected(f.client(t))
	for _, tc := range []struct {
		how  string
		down bool
		sent int
	}{
		{"away", true, 0},
		{"wait", true, 0},
		{"upload fails", false, 1},
		{"refused", false, 1},
	} {
		how.Store(tc.how)
		posted.Store(false)
		var why feature.Failure
		ids := c.Send(feature.Chat{GroupID: "slack:" + channel}, "Listen.", nil, nil, 0, &feature.Clips{Audio: []byte("ID3clip"), Why: &why}, feature.Markup{})
		if len(ids) != tc.sent || (why == feature.Down) != tc.down {
			t.Errorf("%s: ids %v, why %v", tc.how, ids, why)
		}
	}
}

// A picture whose upload couldn't connect waits with its post, though Slack
// answers a moment later.
func TestSendNoConnection(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	c := connected(f.client(t))
	var drops atomic.Int32
	c.http = &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if drops.Add(-1) >= 0 {
			return nil, errors.New("no route")
		}
		return new(net.Dialer).DialContext(ctx, network, addr)
	}}}
	drops.Store(2)
	why := feature.Refused
	pic := []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\n")}}
	if ids := c.Send(feature.Chat{GroupID: "slack:" + channel}, "The gate.", pic, nil, 0, &feature.Clips{Why: &why}, feature.Markup{}); len(ids) != 0 || why != feature.Down {
		t.Fatalf("ids %v, why %v", ids, why)
	}
	drops.Store(1)
	if c.Up(t.Context()) {
		t.Fatal("up with no connection")
	}
}
