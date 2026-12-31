package httpx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

// Failed is a request Do got no answer to.
type Failed struct {
	Err    error
	NoConn bool // no connection was made, so the service couldn't be reached
	Unsent bool // it never got out whole, so the service can't have done it
}

func (e *Failed) Error() string { return e.Err.Error() }
func (e *Failed) Unwrap() error { return e.Err }

// NoConn reports whether err is a request that couldn't reach the service.
func NoConn(err error) bool {
	f, ok := errors.AsType[*Failed](err)
	return ok && f.NoConn
}

// Unsent reports whether err is a request that never got out whole.
func Unsent(err error) bool {
	f, ok := errors.AsType[*Failed](err)
	return ok && f.Unsent
}

// Do is c.Do, whose error, a *Failed, says how far the request got. Its Err
// is as readable makes it, which may take a secret out of it.
func Do(c *http.Client, req *http.Request, readable func(error) error) (*http.Response, error) {
	var dialing, sent atomic.Bool
	resp, err := c.Do(req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GetConn: func(string) { dialing.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { dialing.Store(false) },
		WroteRequest: func(i httptrace.WroteRequestInfo) {
			if i.Err == nil {
				sent.Store(true)
			}
		},
	})))
	if err != nil {
		return nil, &Failed{Err: readable(err), NoConn: dialing.Load() && !sent.Load(), Unsent: !sent.Load()}
	}
	return resp, nil
}

// Sleep waits d, and reports false if ctx ended first.
func Sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
