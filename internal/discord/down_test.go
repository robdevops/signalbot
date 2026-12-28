package discord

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

// A long post whose second message can't reach Discord is one to send
// again whole, as is one whose second is told to wait or fails while
// Discord answers, though that one as one refused; one refused there keeps
// what went.
func TestSendPartDown(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	inner := f.srv.Config.Handler
	var sends atomic.Int32
	var how atomic.Value
	how.Store("")
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		post := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages")
		if post {
			sends.Add(1)
		}
		switch {
		case sends.Load() < 2, how.Load() == "drop once" && !post:
			inner.ServeHTTP(w, r)
		case how.Load() == "away", how.Load() == "drop once":
			panic(http.ErrAbortHandler)
		case how.Load() == "wait":
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"message":"You are being rate limited.","retry_after":0.01}`))
		default:
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"message":"Missing Permissions","code":50013}`))
		}
	})
	c := connected(f.client())
	for _, tc := range []struct {
		how  string
		down bool
		none bool
	}{
		{"away", true, true},
		{"wait", true, true},
		{"drop once", false, true},
		{"refused", false, false},
	} {
		how.Store(tc.how)
		sends.Store(0)
		var why feature.Failure
		ids := c.Send(feature.Chat{GroupID: group}, strings.Repeat("The lantern swings.\n\n", 1000), nil, nil, 0, &feature.Clips{Why: &why}, feature.Markup{})
		if (len(ids) == 0) != tc.none || (why == feature.Down) != tc.down {
			t.Errorf("%s: ids %v, why %v", tc.how, ids, why)
		}
	}
}

// A picture whose upload couldn't connect waits with its post, though Discord
// answers a moment later.
func TestSendNoConnection(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	c := connected(f.client())
	var drops atomic.Int32
	c.http = &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if drops.Add(-1) >= 0 {
			return nil, errors.New("no route")
		}
		return new(net.Dialer).DialContext(ctx, network, addr)
	}}}
	drops.Store(1)
	why := feature.Refused
	pic := []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\n")}}
	if ids := c.Send(feature.Chat{GroupID: group}, "The gate.", pic, nil, 0, &feature.Clips{Why: &why}, feature.Markup{}); len(ids) != 0 || why != feature.Down {
		t.Fatalf("ids %v, why %v", ids, why)
	}
	drops.Store(1)
	if c.Up(t.Context()) {
		t.Fatal("up with no connection")
	}
}
