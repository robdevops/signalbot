// Package httpx makes the HTTP client for outside services.
package httpx

import (
	"crypto/tls"
	"net/http"
	"time"
)

// An HTTP/2 connection that says nothing for quiet is asked whether it is
// still there, and closed if it doesn't answer within pong: Go would go on
// using one that died without a word, every request on it timing out. The
// question waits behind what is being sent, so pong is long: a big upload on
// a slow line can have half a minute of it queued.
var quiet, pong = 20 * time.Second, 60 * time.Second

// Client is Go's default transport (proxy settings, timeouts, HTTP/2), but
// refusing anything older than TLS 1.3 and keeping up to idle connections to
// each host, where Go's default keeps 2.
func Client(idle int) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS13}
	t.MaxIdleConnsPerHost = max(idle, 2)
	t.MaxIdleConns = max(t.MaxIdleConns, t.MaxIdleConnsPerHost)
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: quiet, PingTimeout: pong}
	return &http.Client{Transport: t}
}
