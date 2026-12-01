// Package webguard is the HTTP client for URLs a person gave the bot, such
// as a link in a message or a feed to follow: it reaches only public
// addresses on the standard web ports, so no one can point the bot at a
// service on its own host or network.
package webguard

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sync/atomic"
	"syscall"
	"time"
)

// ErrBlocked is a connection refused because its address isn't public;
// ErrPortRedirect a redirect to a non-standard port.
var (
	ErrBlocked      = errors.New("not a public address")
	ErrPortRedirect = errors.New("redirected to a non-standard port")
)

// AllowLoopback lets tests reach their local servers; atomic, as a dial an
// earlier test left may still read it.
var AllowLoopback atomic.Bool

// blocked are the addresses no link may reach, beyond those that aren't
// global unicast: private, shared, loopback, link-local (GCP's metadata
// server among them), documentation, benchmarking and reserved ranges, and
// IPv6 ranges that can carry an IPv4 address (IPv4-compatible and
// -translated, NAT64, 6to4, Teredo).
var blocked = func() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
		"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4", "::/96", "::ffff:0:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48",
		"100::/64", "2001::/32", "2001:db8::/32", "2002::/16", "fc00::/7", "fe80::/10", "fec0::/10", "ff00::/8"} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

// Public reports whether ip is an address on the public internet.
func Public(ip netip.Addr) bool {
	ip = ip.Unmap() // ::ffff:127.0.0.1 is 127.0.0.1
	if !ip.IsGlobalUnicast() {
		return false
	}
	for _, p := range blocked {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// WebPort reports whether u is on a standard web port, the only ones a URL
// may reach, so the bot can't be pointed at another service on a host;
// with AllowLoopback, a test's loopback server is reached on any port.
func WebPort(u *url.URL) bool {
	if ip, err := netip.ParseAddr(u.Hostname()); AllowLoopback.Load() && (err == nil && ip.IsLoopback() || u.Hostname() == "localhost") {
		return true
	}
	p := u.Port()
	return p == "" || p == "80" || p == "443"
}

// Guard refuses a connection to an address that isn't public. It runs on
// the address actually dialled, after DNS and for every attempt and
// redirect, so a name pointing at a private address, or DNS that changes
// its answer, can't get past it.
func Guard(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return ErrBlocked
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return ErrBlocked
	}
	if AllowLoopback.Load() && ip.Unmap().IsLoopback() {
		return nil
	}
	if !Public(ip) {
		return ErrBlocked
	}
	return nil
}

// Client is the HTTP client for such URLs: no proxy, so the address guarded
// is the one reached; TLS 1.2 or later, since many sites have no 1.3; the
// whole request within timeout; at most maxRedirects redirects, each to
// http or https on a standard web port, and each passing check, if set.
func Client(timeout time.Duration, maxRedirects int, check func(*url.URL) error) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: Guard}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          4,
			IdleConnTimeout:       30 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("redirected away from the web")
			}
			if !WebPort(req.URL) {
				return ErrPortRedirect
			}
			if check != nil {
				return check(req.URL)
			}
			return nil
		},
	}
}
