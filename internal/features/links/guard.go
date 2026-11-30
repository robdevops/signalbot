package links

import (
	"errors"
	"net/http"
	"net/url"

	"github.com/robdevops/signalbot/internal/kit/webguard"
)

// errBlocked is a connection refused because its address isn't public;
// errPrivateRedirect a redirect to a link that looks private or one-time.
var (
	errBlocked         = webguard.ErrBlocked
	errPrivateRedirect = errors.New("redirected to a private or one-time link")
	errPortRedirect    = webguard.ErrPortRedirect
)

// allowLoopback lets this package's own tests reach their local server.
var allowLoopback = &webguard.AllowLoopback

// public, webPort and guard are webguard's, which links share with other
// features that fetch a URL a person gave.
var (
	public  = webguard.Public
	webPort = webguard.WebPort
	guard   = webguard.Guard
)

// newClient is the HTTP client links are fetched with: webguard's, with no
// redirect to a link that looks private or one-time.
func newClient() *http.Client {
	return webguard.Client(timeout, maxRedirects, func(u *url.URL) error {
		if private(u) { // a short link to someone's reset link, say
			return errPrivateRedirect
		}
		return nil
	})
}
