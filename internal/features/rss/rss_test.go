package rss

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/feature/featuretest"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/webguard"
)

const (
	alice = "u-alice"
	bob   = "u-bob"
)

// server is a feed whose items a test sets, counting its requests and
// answering 304 to a request that names its current ETag.
type server struct {
	*httptest.Server
	mu       sync.Mutex
	items    []string // RSS <item>s, newest first
	status   int      // if set, every answer's status
	body     string   // if set, the answer in place of the feed
	requests atomic.Int32
	notMod   atomic.Int32
}

func newServer(t *testing.T) *server {
	t.Helper()
	s := &server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.status != 0 {
			w.WriteHeader(s.status)
			return
		}
		if s.body != "" {
			fmt.Fprint(w, s.body)
			return
		}
		etag := fmt.Sprintf(`"%d"`, len(s.items))
		if r.Header.Get("If-None-Match") == etag {
			s.notMod.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		fmt.Fprint(w, `<?xml version="1.0"?><rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel>`+
			`<title>Money Cafe</title><link>https://show.example/</link>`+strings.Join(s.items, "")+`</channel></rss>`)
	}))
	t.Cleanup(s.Close)
	return s
}

// add puts an episode at the top of the feed.
func (s *server) add(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append([]string{fmt.Sprintf(`<item><title>Money Cafe: episode %d</title><guid>ep-%d</guid>`+
		`<link>https://show.example/%d</link><itunes:duration>3725</itunes:duration></item>`, n, n, n)}, s.items...)
}

func (s *server) set(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.body = status, body
}

// world is the feature on a fake host, in a state directory of its own, at
// a time the test sets.
type world struct {
	t    *testing.T
	h    *featuretest.Host
	dir  string
	now  time.Time
	n    *notifier
	logs *logx.Buffer
}

func newWorld(t *testing.T) *world {
	t.Helper()
	webguard.AllowLoopback.Store(true)
	t.Cleanup(func() { webguard.AllowLoopback.Store(false) })
	w := &world{t: t, dir: t.TempDir(), now: time.Date(2030, 1, 15, 12, 0, 0, 0, time.UTC), logs: &logx.Buffer{}}
	t.Cleanup(logx.SetOutput(w.logs, w.logs, true))
	return w.start()
}

// start registers the feature on a new host on the world's state
// directory, as a restart does.
func (w *world) start() *world {
	w.t.Helper()
	w.h = featuretest.New()
	w.h.Bot = feature.Info{Name: "Botty", Network: "telegram", Caps: feature.Caps{Silent: true}}
	w.h.Settings["STATE_DIRECTORY"] = w.dir
	w.h.Shared = []feature.Group{{ID: "g-family", Name: "Family", Admin: true}}
	n, err := register(w.h, 15*time.Minute, webguard.Client(5*time.Second, maxRedirects, nil), func() time.Time { return w.now })
	if err != nil {
		w.t.Fatal(err)
	}
	w.n = n
	return w
}

// say is what the bot answers sender's text in chat.
func (w *world) say(chat feature.Chat, sender, text string) string {
	w.t.Helper()
	ctx := logx.With(context.Background(), logx.For("telegram"))
	return w.h.Message(ctx, feature.Message{Chat: chat, Sender: sender, Text: text, Addressed: true}).Answer
}

func (w *world) round() { w.n.round(context.Background()) }

var (
	dm     = feature.Chat{User: alice}
	family = feature.Chat{GroupID: "g-family"}
)

func TestFollowPostsOnlyNewItems(t *testing.T) {
	w := newWorld(t)
	s := newServer(t)
	s.add(1)
	got := w.say(dm, alice, "/rss add "+s.URL)
	if want := "Following [Money Cafe](" + s.URL + ") here."; !strings.HasPrefix(got, want) {
		t.Fatalf("add: %q, want it to start %q", got, want)
	}
	w.round()
	if p := w.h.Posts(); len(p) != 0 {
		t.Fatalf("an item already in the feed was posted: %+v", p)
	}
	s.add(2)
	w.round()
	p := w.h.Posts()
	if len(p) != 1 {
		t.Fatalf("posts: %+v", p)
	}
	want := "📣 **Money Cafe**: [episode 2](https://show.example/2) (1:02:05)"
	if p[0].Text != want || p[0].Chat != dm || !p[0].Markup.Silent || p[0].Label != "" {
		t.Errorf("post %+v, want text %q, silent, to the DM", p[0], want)
	}
	w.round()
	if len(w.h.Posts()) != 1 {
		t.Error("an item was posted twice")
	}
	if s.notMod.Load() == 0 {
		t.Error("an unchanged feed wasn't asked for by its ETag")
	}
}

func TestOneFetchForEveryChat(t *testing.T) {
	w := newWorld(t)
	s := newServer(t)
	s.add(1)
	w.say(dm, alice, "/rss add "+s.URL)
	w.say(family, alice, "/rss "+s.URL) // a bare URL adds too
	if n := s.requests.Load(); n != 1 {
		t.Fatalf("adding a feed another chat follows fetched it again: %d requests", n)
	}
	s.add(2)
	w.round()
	if n := s.requests.Load(); n != 2 {
		t.Errorf("a round fetched the feed %d times, want once", n-1)
	}
	p := w.h.Posts()
	if len(p) != 2 || p[0].Chat == p[1].Chat {
		t.Errorf("want one post to each chat, got %+v", p)
	}
}

func TestListAndDelete(t *testing.T) {
	w := newWorld(t)
	a, b := newServer(t), newServer(t)
	if got := w.say(dm, alice, "/rss"); !strings.HasPrefix(got, "No RSS feeds are followed here.") {
		t.Errorf("empty list: %q", got)
	}
	w.say(dm, alice, "/rss add "+a.URL)
	w.say(dm, alice, "/rss add <"+b.URL+">")
	want := "RSS feeds followed here:\n1. [Money Cafe](" + a.URL + ")\n2. [Money Cafe](" + b.URL + ")"
	if got := w.say(dm, alice, "/rss list"); !strings.HasPrefix(got, want) {
		t.Errorf("list: %q, want it to start %q", got, want)
	}
	if got := w.say(dm, alice, "/rss add "+a.URL); !strings.HasPrefix(got, "This chat already follows") {
		t.Errorf("added twice: %q", got)
	}
	if got := w.say(dm, alice, "/rss del 3"); got != "There's no feed 3 here. /rss list shows them." {
		t.Errorf("del 3: %q", got)
	}
	if got := w.say(dm, alice, "/rss del 1"); got != "Stopped following [Money Cafe]("+a.URL+") here." {
		t.Errorf("del 1: %q", got)
	}
	if _, ok := w.n.feeds[a.URL]; ok {
		t.Error("a feed no chat follows is still checked")
	}
	if got := w.say(dm, alice, "/rss list"); !strings.HasPrefix(got, "RSS feeds followed here:\n1. [Money Cafe]("+b.URL+")\n\n") {
		t.Errorf("list after del: %q", got)
	}
	if got := w.say(family, alice, "/rss list"); !strings.HasPrefix(got, "No RSS feeds") {
		t.Errorf("another chat's list: %q", got)
	}
}

func TestGroupAdminsOnly(t *testing.T) {
	w := newWorld(t)
	s := newServer(t)
	w.h.Shared = []feature.Group{{ID: "g-family", Name: "Family"}}
	if got := w.say(family, bob, "/rss add "+s.URL); got != "Only Family's admins and mods can change its RSS feeds." {
		t.Errorf("a member's add: %q", got)
	}
	if got := w.say(family, bob, "/rss list"); !strings.HasPrefix(got, "No RSS feeds") {
		t.Errorf("a member's list: %q", got)
	}
	w.h.Shared[0].Admin = true
	w.say(family, alice, "/rss add "+s.URL)
	w.h.Shared[0].Admin = false
	if got := w.say(family, bob, "/rss del 1"); !strings.HasPrefix(got, "Only Family's") {
		t.Errorf("a member's del: %q", got)
	}
	if len(w.n.follows) != 1 {
		t.Error("a member deleted a feed")
	}
}

func TestRefusals(t *testing.T) {
	w := newWorld(t)
	s := newServer(t)
	s.set(0, "<html><body>a page</body></html>")
	for text, want := range map[string]string{
		"/rss add":                       "Say which feed",
		"/rss add ftp://x.example/feed":  "I can't follow that: that isn't a web link",
		"/rss add https://x.example:22/": "I can't follow that: the link is on a port other than the web's",
		"/rss add https://u:p@x.example": "I can't follow that: the link has a user name",
		"/rss add " + s.URL:              "I couldn't read that as an RSS or Atom feed: not an RSS or Atom feed.",
		"/rss frobnicate":                "I don't know \"/rss frobnicate\"",
		"/rss del x":                     "Say which one: /rss del <number>",
	} {
		if got := w.say(dm, alice, text); !strings.HasPrefix(got, want) {
			t.Errorf("%s: %q, want it to start %q", text, got, want)
		}
	}
	webguard.AllowLoopback.Store(false)
	if got := w.say(dm, alice, "/rss add http://127.0.0.1/feed"); got != "I couldn't read that as an RSS or Atom feed: it isn't on a public address." {
		t.Errorf("a private address: %q", got)
	}
	if len(w.n.follows) != 0 {
		t.Error("a refused feed was followed")
	}
}

func TestFailuresBackOff(t *testing.T) {
	w := newWorld(t)
	s := newServer(t)
	w.say(dm, alice, "/rss add "+s.URL)
	s.set(http.StatusInternalServerError, "")
	for i := range failing {
		w.round()
		st := w.n.feeds[s.URL]
		if want := w.now.Add(15 * time.Minute << i); !st.Next.Equal(want) {
			t.Fatalf("failure %d: next try %v, want %v", i+1, st.Next, want)
		}
		w.now = st.Next
	}
	if got := w.say(dm, alice, "/rss list"); !strings.Contains(got, "(I can't read it just now: HTTP 500)") {
		t.Errorf("list of a failing feed: %q", got)
	}
	before := s.requests.Load()
	w.now = w.now.Add(time.Minute)
	w.round()
	if s.requests.Load() != before+1 {
		t.Fatal("a feed whose wait was over wasn't tried")
	}
	w.round()
	if s.requests.Load() != before+1 {
		t.Error("a failing feed was tried before its wait was over")
	}
	s.set(0, "")
	w.now = w.now.Add(maxBackoff)
	s.add(1)
	w.round()
	if st := w.n.feeds[s.URL]; st.Failures != 0 || !st.Next.IsZero() || len(w.h.Posts()) != 1 {
		t.Errorf("recovery: %+v, posts %+v", st, w.h.Posts())
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"120": 2 * time.Minute, "": 0, "soon": 0, "-5": 0, "999999999": maxRetryAfter,
		now.Add(time.Hour).Format(http.TimeFormat): time.Hour,
	} {
		if got := retryAfter(v, now); got != want {
			t.Errorf("retryAfter(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestRestartKeepsFeedsAndSeen(t *testing.T) {
	w := newWorld(t)
	s := newServer(t)
	s.add(1)
	w.say(family, alice, "/rss add "+s.URL)
	w.start()
	if got := w.say(family, alice, "/rss list"); !strings.Contains(got, "1. [Money Cafe]") {
		t.Fatalf("after a restart: %q", got)
	}
	s.add(2)
	w.round()
	if p := w.h.Posts(); len(p) != 1 || !strings.Contains(p[0].Text, "episode 2") || p[0].Chat != family {
		t.Errorf("after a restart, posts %+v", p)
	}
}

func TestManyNewItems(t *testing.T) {
	w := newWorld(t)
	s := newServer(t)
	w.say(dm, alice, "/rss add "+s.URL)
	for i := 1; i <= 8; i++ {
		s.add(i)
	}
	w.round()
	p := w.h.Posts()
	if len(p) != 1 {
		t.Fatalf("posts %+v", p)
	}
	lines := strings.Split(p[0].Text, "\n")
	if len(lines) != maxShown+1 || !strings.Contains(lines[0], "episode 8") ||
		lines[maxShown] != "…and 3 more at [Money Cafe](https://show.example/)" {
		t.Errorf("post:\n%s", p[0].Text)
	}
}

func TestLinksStayLinks(t *testing.T) {
	if got := link("a [b](https://evil.example) *c* d_e @Alice", "https://x.example/a (1)"); got != "[a (b)(https://evil.example) ∗c∗ d e ＠Alice](https://x.example/a%20%281%29)" {
		t.Errorf("link = %q", got)
	}
	if got := link("t", "javascript:alert(1)"); got != "t" {
		t.Errorf("a link that isn't the web's: %q", got)
	}
}

func TestInterval(t *testing.T) {
	logs := &logx.Buffer{}
	t.Cleanup(logx.SetOutput(logs, logs, true))
	for v, want := range map[string]time.Duration{
		"": defaultInterval, "30m": 30 * time.Minute, "1h": time.Hour, "10": 10 * time.Minute,
		"10s": minInterval, "soon": defaultInterval,
	} {
		if got, on := parseInterval(v); got != want || !on {
			t.Errorf("parseInterval(%q) = %v %v, want %v", v, got, on, want)
		}
	}
	if out := logs.String(); !strings.Contains(out, `RSS_INTERVAL="10s" is under a minute`) || !strings.Contains(out, `RSS_INTERVAL="soon" is not a duration`) {
		t.Errorf("warnings: %q", out)
	}
	if _, on := parseInterval("off"); on {
		t.Error("off is on")
	}
	h := featuretest.New()
	h.Settings["RSS_INTERVAL"] = "off"
	h.Settings["STATE_DIRECTORY"] = t.TempDir()
	if err := Register(h); err != nil {
		t.Fatal(err)
	}
	if a := h.Message(context.Background(), feature.Message{Chat: dm, Text: "/rss", Addressed: true}); !a.IsZero() {
		t.Errorf("with RSS_INTERVAL=off, /rss answers %q", a.Answer)
	}
}

func TestHelp(t *testing.T) {
	w := newWorld(t)
	got := w.say(dm, alice, "/rss help")
	for _, want := range []string{"every 15 minutes", "/rss add <url>", "/rss list", "/rss del <number>", "In a group, its admins and mods"} {
		if !strings.Contains(got, want) {
			t.Errorf("help lacks %q:\n%s", want, got)
		}
	}
}

func TestReasonHidesTheAddress(t *testing.T) {
	for err, want := range map[error]string{
		&url.Error{Op: "Get", URL: "https://secret.example/?key=1", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}: "its site couldn't be reached",
		&url.Error{Op: "Get", URL: "https://secret.example/", Err: &net.DNSError{Name: "secret.example", Err: "no such host"}}:                        "its site wasn't found",
		httpError(404):                    "HTTP 404",
		errNotFeed:                        "not an RSS or Atom feed",
		errors.New("tls: secret.example"): "it couldn't be fetched",
	} {
		if got := reason(err); got != want {
			t.Errorf("reason(%v) = %q, want %q", err, got, want)
		}
	}
}

func TestWithoutName(t *testing.T) {
	for title, want := range map[string]string{
		"Money Cafe: episode 2": "episode 2", "Money Cafe - episode 2": "episode 2", "Money Cafe": "Money Cafe",
		"Money Cafeteria review": "Money Cafeteria review", ": a talk": ": a talk", "Money Cafe:": "Money Cafe:",
	} {
		if got := withoutName(title, "Money Cafe"); got != want {
			t.Errorf("withoutName(%q) = %q, want %q", title, got, want)
		}
	}
}

// failingStore is a Store whose saves fail, as on a full disk.
type failingStore struct{ feature.Store }

func (failingStore) Save(any) error { return errors.New("disk full") }

func TestAFailedSaveLosesNothing(t *testing.T) {
	w := newWorld(t)
	s := newServer(t)
	w.say(dm, alice, "/rss add "+s.URL)
	s.add(1)
	good := w.n.db
	w.n.db = failingStore{good}
	w.round()
	if p := w.h.Posts(); len(p) != 0 {
		t.Fatalf("posted though not saved: %+v", p)
	}
	w.n.db = good
	w.round()
	if p := w.h.Posts(); len(p) != 1 || !strings.Contains(p[0].Text, "episode 1") {
		t.Errorf("after the save works again, posts %+v", p)
	}
}

func TestSeenIsCapped(t *testing.T) {
	st := &feedState{}
	for round := range 5 {
		var r result
		for i := range maxListed {
			r.feed.items = append(r.feed.items, item{id: fmt.Sprintf("%d-%d", round, i)})
		}
		st.take(r, time.Now)
	}
	if len(st.Seen) != maxSeen || st.Seen[0] != "4-0" {
		t.Errorf("seen %d, the first %q", len(st.Seen), st.Seen[0])
	}
}

// A reload's GROUP_ADMINS decides at once who may change a group's feeds.
func TestReloadedGroupAdmins(t *testing.T) {
	w := newWorld(t)
	s := newServer(t)
	w.h.Shared[0].Admin = false
	if err := w.h.ReadSettings("GROUP_ADMINS", bob); err != nil {
		t.Fatal(err)
	}
	if w.say(family, bob, "/rss add "+s.URL); len(w.n.follows) != 1 {
		t.Error("someone listed now couldn't add a feed")
	}
	w.h.ReadSettings("GROUP_ADMINS", "none")
	if w.say(family, bob, "/rss del 1"); len(w.n.follows) != 1 {
		t.Error("someone no longer listed deleted a feed")
	}
}
