package httpx

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Do says how far a request that failed got.
func TestDo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	bg := context.Background()
	refuse := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no route") }}}
	cut := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		a, b := net.Pipe()
		go func() { io.ReadFull(b, make([]byte, 8)); b.Close() }()
		return a, nil
	}}}
	for _, tc := range []struct {
		name           string
		c              *http.Client
		ctx            context.Context
		noConn, unsent bool
	}{
		{"no connection", refuse, bg, true, true},
		{"cut off partway", cut, bg, false, true},
		{"no answer", srv.Client(), bg, false, false},
		{"its time was up", srv.Client(), ended, false, true},
	} {
		req, _ := http.NewRequestWithContext(tc.ctx, "POST", srv.URL, strings.NewReader(strings.Repeat("a", 1<<20)))
		_, err := Do(tc.c, req, func(error) error { return errors.New("hidden") })
		if err == nil || err.Error() != "hidden" || NoConn(err) != tc.noConn || Unsent(err) != tc.unsent {
			t.Errorf("%s: %v, no connection %v, unsent %v", tc.name, err, NoConn(err), Unsent(err))
		}
	}
}

// swallow is a connection whose writes go nowhere once dead is set, as one
// whose other end is gone without a word.
type swallow struct {
	net.Conn
	dead *atomic.Bool
}

func (s swallow) Write(p []byte) (int, error) {
	if s.dead.Load() {
		return len(p), nil
	}
	return s.Conn.Write(p)
}

// An HTTP/2 connection that died without a word is given up for a new one.
func TestDeadConnection(t *testing.T) {
	defer func(a, b time.Duration) { quiet, pong = a, b }(quiet, pong)
	quiet, pong = 50*time.Millisecond, 50*time.Millisecond
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("HTTP/%d", r.ProtoMajor)
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	c := Client(2)
	tr := c.Transport.(*http.Transport)
	tr.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	first := &atomic.Bool{}
	var dials atomic.Int32
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := new(net.Dialer).DialContext(ctx, network, addr)
		if dials.Add(1) == 1 {
			conn = swallow{conn, first}
		}
		return conn, err
	}
	get := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
		resp, err := c.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	if err := get(); err != nil {
		t.Fatal(err)
	}
	first.Store(true)
	get() // may be the one that finds out
	if err := get(); err != nil || dials.Load() != 2 {
		t.Fatalf("%v, %d dials", err, dials.Load())
	}
}
