// Package rss is /rss: a chat follows RSS and Atom feeds, such as podcasts,
// blogs or a project's releases, and the bot posts each new item there
// once, silently. Every feed is checked every RSS_INTERVAL, once however
// many chats follow it, and only for whether it changed. The feeds and what
// each has shown are saved, so a restart posts nothing twice.
package rss

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/allow"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/txt"
	"github.com/robdevops/signalbot/internal/kit/webguard"
)

const (
	storeName       = "rss"
	defaultInterval = 15 * time.Minute
	minInterval     = time.Minute
	firstRound      = time.Minute // after the bot starts, so its networks are up
	maxPerChat      = 20          // feeds one chat follows
	maxFeeds        = 200         // feeds followed, every chat's together
	maxShown        = 5           // items of one feed posted at once; the rest are counted
	maxSeen         = 500         // item IDs remembered of a feed: every one it lists now (at most maxListed), then the newest others
	maxBody         = 5 << 20     // bytes read of a feed
	maxURL          = 500         // bytes of a feed's URL
	maxTitle        = 80          // characters of a feed's or an item's title shown
	maxRedirects    = 5
	fetchTimeout    = 20 * time.Second
	maxBackoff      = 6 * time.Hour  // the longest wait after failures in a row
	maxRetryAfter   = 24 * time.Hour // the longest Retry-After honoured
	parallel        = 4              // feeds fetched at once
	failing         = 3              // failures in a row after which /rss list says so
	userAgent       = "signalbot (+https://github.com/robdevops/signalbot)"
)

// follow is a chat following a feed.
type follow struct {
	URL   string    `json:"url"`
	Group string    `json:"group,omitempty"` // the group's ID; "" for a DM
	User  string    `json:"user,omitempty"`  // in a DM, its person
	By    string    `json:"by,omitempty"`    // who added it
	Added time.Time `json:"added"`
}

func (f *follow) chat() feature.Chat { return feature.Chat{GroupID: f.Group, User: f.User} }

func (f *follow) in(c feature.Chat) bool { return f.Group == c.GroupID && f.User == c.User }

// feedState is what the bot knows of a feed it checks.
type feedState struct {
	Title    string    `json:"title,omitempty"`
	Site     string    `json:"site,omitempty"`     // its site's page, as it gives it
	ETag     string    `json:"etag,omitempty"`     // for asking only whether it changed
	Modified string    `json:"modified,omitempty"` // likewise
	Seeded   bool      `json:"seeded"`             // its items have been read once; those read then are never posted
	Seen     []string  `json:"seen,omitempty"`     // the IDs of the items it has shown, newest first
	Failures int       `json:"failures,omitempty"` // failed checks in a row
	Next     time.Time `json:"next,omitzero"`      // after failures, the earliest next check
	Error    string    `json:"error,omitempty"`    // the last failure's reason
}

// savedFile is the store's document.
type savedFile struct {
	Feeds   map[string]*feedState `json:"feeds"`
	Follows []*follow             `json:"follows"`
}

// notifier is every chat's feeds.
type notifier struct {
	h        feature.Host
	db       feature.Store
	admins   allow.Live // who may change a group's feeds: GROUP_ADMINS
	interval time.Duration
	client   *http.Client
	now      func() time.Time

	mu      sync.Mutex
	feeds   map[string]*feedState // by URL
	follows []*follow             // in the order they were added
}

// Register adds /rss to h and starts checking the saved feeds. RSS_INTERVAL
// off leaves it out. It fails, stopping the bot, if the state directory
// can't be listed and written, or the saved feeds can't be read.
func Register(h feature.Host) error {
	interval, on := parseInterval(h.Env("RSS_INTERVAL", ""))
	if !on {
		logx.Infof("RSS: off (RSS_INTERVAL)")
		return nil
	}
	n, err := register(h, interval, webguard.Client(fetchTimeout, maxRedirects, nil), time.Now)
	if err != nil {
		return err
	}
	h.Go(n.run)
	return nil
}

// register is Register without the checking, which tests drive by round.
func register(h feature.Host, interval time.Duration, client *http.Client, now func() time.Time) (*notifier, error) {
	db, err := h.Store(storeName)
	if err != nil {
		return nil, fmt.Errorf("/rss: %w", err)
	}
	n := &notifier{h: h, db: db, interval: interval, client: client, now: now,
		feeds: map[string]*feedState{}}
	settings := func() error { n.admins.Read(h.Env("GROUP_ADMINS", "")); return nil }
	settings()
	h.OnSettings(settings)
	if err := n.load(); err != nil {
		return nil, err
	}
	if err := h.Command("rss", n.command); err != nil {
		return nil, err
	}
	h.ListCommands("RSS and Atom feeds", "rss")
	h.Describe("rss", "Follow RSS and Atom feeds here")
	return n, nil
}

// parseInterval reads RSS_INTERVAL: a duration such as 15m or 1h, at least
// a minute; off (or false, no, 0) for no /rss. Anything else is warned of,
// and the default kept.
func parseInterval(v string) (time.Duration, bool) {
	s := strings.ToLower(strings.TrimSpace(v))
	switch s {
	case "":
		return defaultInterval, true
	case "off", "false", "no", "0":
		return 0, false
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		if m, err2 := strconv.Atoi(s); err2 == nil && m > 0 { // minutes, as a bare number
			d, err = time.Duration(m)*time.Minute, nil
		}
	}
	switch {
	case err != nil:
		logx.Warnf("RSS_INTERVAL=%q is not a duration such as 15m or 1h, or off; feeds are checked every %v", txt.Clamp(v, 20), defaultInterval)
		return defaultInterval, true
	case d < minInterval:
		logx.Warnf("RSS_INTERVAL=%q is under a minute; feeds are checked every minute", txt.Clamp(v, 20))
		return minInterval, true
	}
	return d, true
}

// load reads the saved feeds. A follow that can't be (no chat, a URL that
// isn't a feed's) is dropped with an error logged, and a feed no chat
// follows is forgotten; a followed feed with no state is read afresh,
// posting nothing it lists then.
func (n *notifier) load() error {
	var f savedFile
	if _, err := n.db.Load(&f); err != nil {
		return fmt.Errorf("rss: %v", err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for i, fl := range f.Follows {
		if fl == nil || (fl.Group == "") == (fl.User == "") || checkURL(fl.URL) != "" {
			logx.Errorf("%s.json: follow %d skipped: no chat, or not a feed's URL; it will be removed at the next save", storeName, i+1)
			continue
		}
		n.follows = append(n.follows, fl)
		st := f.Feeds[fl.URL]
		if st == nil {
			st = &feedState{}
		}
		n.feeds[fl.URL] = st
	}
	return nil
}

// save writes the feeds. Under mu.
func (n *notifier) save() error {
	return n.db.Save(savedFile{Feeds: n.feeds, Follows: n.follows})
}

// verbs are the subcommands, by every word that names one.
var verbs = map[string]string{
	"help": "help",
	"list": "list", "ls": "list",
	"add": "add", "follow": "add", "sub": "add", "subscribe": "add",
	"del": "del", "delete": "del", "remove": "del", "rm": "del", "unfollow": "del", "unsub": "del", "unsubscribe": "del",
}

// command answers /rss in m's chat.
func (n *notifier) command(ctx context.Context, m feature.Message, args string) feature.Action {
	word, rest := cutField(args)
	switch verbs[strings.ToLower(word)] {
	case "help":
		return answer(n.help())
	case "list":
		return answer(n.list(m.Chat))
	case "add":
		return answer(n.add(ctx, m, rest))
	case "del":
		return answer(n.del(ctx, m, rest))
	}
	switch {
	case word == "":
		return answer(n.list(m.Chat))
	case web(strings.Trim(word, "<>")):
		return answer(n.add(ctx, m, args))
	}
	return answer("I don't know \"/rss " + txt.Clamp(word, 30) + "\". Try /rss add <url>, /rss list, /rss del <number>, or /rss help.")
}

func answer(s string) feature.Action { return feature.Action{Answer: s} }

// help is /rss help.
func (n *notifier) help() string {
	who := "anyone there"
	if w := n.admins.Who(); w != "" {
		who = "its " + w
	} else if n.admins.None() {
		who = "no one"
	}
	return "/rss follows RSS and Atom feeds here, such as podcasts, blogs or a project's releases: I post each new item " +
		"once, silently, checking every feed every " + every(n.interval) + ".\n" +
		"- /rss add <url> follows a feed; nothing already in it is posted\n" +
		"- /rss list shows the feeds followed here, numbered\n" +
		"- /rss del <number> stops following one\n" +
		"In a group, " + who + " can add and delete its feeds."
}

// every is d in words: "15 minutes", "an hour", "90 seconds".
func every(d time.Duration) string {
	switch {
	case d == time.Hour:
		return "hour"
	case d%time.Hour == 0:
		return strconv.Itoa(int(d/time.Hour)) + " hours"
	case d == time.Minute:
		return "minute"
	case d%time.Minute == 0:
		return strconv.Itoa(int(d/time.Minute)) + " minutes"
	}
	return d.String()
}

// list is /rss list: the chat's feeds, numbered, each linked by its title.
func (n *notifier) list(chat feature.Chat) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	mine := n.mine(chat)
	if len(mine) == 0 {
		return "No RSS feeds are followed here. /rss add <url> follows one: a podcast, a blog, a project's releases…"
	}
	var b strings.Builder
	b.WriteString("RSS feeds followed here:")
	for i, fl := range mine {
		st := n.feeds[fl.URL]
		fmt.Fprintf(&b, "\n%d. %s", i+1, link(n.title(fl.URL), fl.URL))
		if st != nil && st.Failures >= failing {
			b.WriteString(" (I can't read it just now: " + st.Error + ")")
		}
	}
	b.WriteString("\n\n/rss add <url> follows another; /rss del <number> stops one.")
	return b.String()
}

// mine is the chat's follows, in the order added, numbered from 1 as /rss
// list shows them. Under mu.
func (n *notifier) mine(chat feature.Chat) []*follow {
	var out []*follow
	for _, fl := range n.follows {
		if fl.in(chat) {
			out = append(out, fl)
		}
	}
	return out
}

// title is a feed's title, or its host where it gives none. Under mu.
func (n *notifier) title(u string) string {
	if st := n.feeds[u]; st != nil && st.Title != "" {
		return txt.Clamp(st.Title, maxTitle)
	}
	if p, err := url.Parse(u); err == nil && p.Host != "" {
		return p.Host
	}
	return "a feed"
}

// add is /rss add <url> in m's chat: the feed is read now, so a URL that
// isn't a feed is refused at once, and what it lists now is never posted.
func (n *notifier) add(ctx context.Context, m feature.Message, arg string) string {
	if no := n.refusal(ctx, m.Chat, m.Sender); no != "" {
		return no
	}
	u := strings.Trim(strings.TrimSpace(arg), "<>")
	if u == "" {
		return "Say which feed: /rss add <url>, such as a podcast's RSS link."
	}
	if bad := checkURL(u); bad != "" {
		return "I can't follow that: " + bad + "."
	}
	n.mu.Lock()
	no, known := n.room(m.Chat, u)
	n.mu.Unlock()
	if no != "" {
		return no
	}
	var r result
	if !known {
		r = n.fetch(ctx, u, "", "")
		if r.err != nil {
			logx.Ctx(ctx).Infof("RSS: a feed not followed: %s", reason(r.err))
			return "I couldn't read that as an RSS or Atom feed: " + reason(r.err) + "."
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if no, _ := n.room(m.Chat, u); no != "" { // added meanwhile
		return no
	}
	created := false
	if n.feeds[u] == nil {
		if known { // its last follower left meanwhile: read it at the next round, posting nothing it lists then
			n.feeds[u] = &feedState{}
		} else {
			st := &feedState{}
			st.take(r, n.now)
			n.feeds[u] = st
		}
		created = true
	}
	fl := &follow{URL: u, Group: m.Chat.GroupID, User: m.Chat.User, By: m.Sender, Added: n.now()}
	n.follows = append(n.follows, fl)
	if err := n.save(); err != nil {
		logx.Ctx(ctx).Errorf("RSS: feeds not saved: %v", err)
		n.follows = n.follows[:len(n.follows)-1]
		if created {
			delete(n.feeds, u)
		}
		return "Sorry, I couldn't save that: I can't write to my storage. Please let my owner know."
	}
	logx.Ctx(ctx).Infof("RSS: a feed followed")
	return "Following " + link(n.title(u), u) + " here. I'll post its new items as they come out, silently; nothing already in it."
}

// room is why the chat can't follow u now ("" if it can), and whether some
// chat follows it already. Under mu.
func (n *notifier) room(chat feature.Chat, u string) (no string, known bool) {
	mine := n.mine(chat)
	if slices.ContainsFunc(mine, func(fl *follow) bool { return fl.URL == u }) {
		return "This chat already follows " + link(n.title(u), u) + ".", true
	}
	if len(mine) >= maxPerChat {
		return fmt.Sprintf("A chat can follow %d feeds at most. /rss del <number> stops one.", maxPerChat), false
	}
	_, known = n.feeds[u]
	if !known && len(n.feeds) >= maxFeeds {
		return "Sorry, I'm following as many feeds as I can.", false
	}
	return "", known
}

// del is /rss del <number> in m's chat.
func (n *notifier) del(ctx context.Context, m feature.Message, arg string) string {
	if no := n.refusal(ctx, m.Chat, m.Sender); no != "" {
		return no
	}
	i, err := strconv.Atoi(strings.TrimSpace(arg))
	if err != nil {
		return "Say which one: /rss del <number>, from /rss list."
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	mine := n.mine(m.Chat)
	if i < 1 || i > len(mine) {
		return fmt.Sprintf("There's no feed %d here. /rss list shows them.", i)
	}
	fl := mine[i-1]
	name := link(n.title(fl.URL), fl.URL)
	j := slices.Index(n.follows, fl)
	n.follows = slices.Delete(n.follows, j, j+1)
	st := n.feeds[fl.URL]
	if !slices.ContainsFunc(n.follows, func(o *follow) bool { return o.URL == fl.URL }) {
		delete(n.feeds, fl.URL)
	}
	if err := n.save(); err != nil {
		logx.Ctx(ctx).Errorf("RSS: feeds not saved: %v", err)
		n.follows = slices.Insert(n.follows, j, fl)
		n.feeds[fl.URL] = st
		return "Sorry, I couldn't delete that: I can't write to my storage. Please let my owner know."
	}
	logx.Ctx(ctx).Infof("RSS: a feed unfollowed")
	return "Stopped following " + name + " here."
}

// refusal is why user may not change chat's feeds; "" if they may. A DM's
// person manages their own; in a group, GROUP_ADMINS says who may: as
// listed, or as one of that group's admins or mods, asked of the network
// only then.
func (n *notifier) refusal(ctx context.Context, chat feature.Chat, user string) string {
	if chat.GroupID == "" {
		return ""
	}
	name := ""
	if n.admins.Allows(func() (bool, bool) {
		gs, err := n.h.Groups(ctx, user)
		if err != nil {
			logx.Ctx(ctx).Warnf("RSS: listing groups failed: %v", err)
			return false, false
		}
		// A forum topic's chat is its group's ID, "/" and the topic.
		i := slices.IndexFunc(gs, func(g feature.Group) bool {
			return g.ID == chat.GroupID || strings.HasPrefix(chat.GroupID, g.ID+"/")
		})
		if i < 0 {
			return false, false
		}
		name = gs[i].Name
		return gs[i].Admin, gs[i].Mod
	}, n.h.IDs(user)...) {
		return ""
	}
	who := n.admins.Who()
	if who == "" {
		return "Changing this group's RSS feeds isn't open to you."
	}
	return "Only " + cmp.Or(name, "this group") + "'s " + who + " can change its RSS feeds."
}

// checkURL is what is wrong with u as a feed's URL; "" if nothing.
func checkURL(u string) string {
	p, err := url.Parse(u)
	switch {
	case len(u) > maxURL:
		return "that link is too long"
	case err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "":
		return "that isn't a web link (http or https)"
	case p.User != nil:
		return "the link has a user name or password in it"
	case !webguard.WebPort(p):
		return "the link is on a port other than the web's"
	}
	return ""
}

// result is a feed fetched.
type result struct {
	feed        parsed
	notModified bool
	etag, mod   string
	retryAfter  time.Duration // the server asked to wait this long; 0 if it didn't
	err         error
}

// fetch gets u, asking only whether it changed where etag or mod says what
// was read last, and parses it.
func (n *notifier) fetch(ctx context.Context, u, etag, mod string) (r result) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return result{err: err}
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml;q=0.9, text/xml;q=0.9, */*;q=0.1")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if mod != "" {
		req.Header.Set("If-Modified-Since", mod)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return result{err: err}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotModified:
		return result{notModified: true}
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable:
		return result{err: httpError(resp.StatusCode), retryAfter: retryAfter(resp.Header.Get("Retry-After"), n.now())}
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return result{err: httpError(resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return result{err: err}
	}
	if len(body) > maxBody {
		return result{err: errTooBig}
	}
	p, err := parse(body, resp.Request.URL)
	if err != nil {
		return result{err: err}
	}
	return result{feed: p, etag: resp.Header.Get("ETag"), mod: resp.Header.Get("Last-Modified")}
}

// errTooBig is a feed over maxBody.
var errTooBig = fmt.Errorf("it is over %d MB", maxBody>>20)

// retryAfter reads a Retry-After header: seconds, or an HTTP date; 0 if
// none, or one it can't read.
func retryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if s, err := strconv.Atoi(v); err == nil && s > 0 {
		return min(time.Duration(s)*time.Second, maxRetryAfter)
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return min(t.Sub(now), maxRetryAfter)
	}
	return 0
}

// reason is err said briefly, without the URL or the address, which may
// hold a key or say whose feed it is: shown in the chat and logged.
func reason(err error) string {
	var (
		dns  *net.DNSError
		op   *net.OpError
		code httpError
	)
	switch {
	case errors.Is(err, webguard.ErrBlocked):
		return "it isn't on a public address"
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded):
		return "it took too long to answer"
	case errors.As(err, &code):
		return code.Error()
	case errors.Is(err, errNotFeed), errors.Is(err, errTooBig):
		return err.Error()
	case errors.As(err, &dns):
		return "its site wasn't found"
	case errors.As(err, &op):
		return "its site couldn't be reached"
	}
	return "it couldn't be fetched"
}

// httpError is an answer with a status other than success.
type httpError int

func (e httpError) Error() string { return "HTTP " + strconv.Itoa(int(e)) }

// take records what r read of the feed: its title and site, what to ask
// whether it changed by next time, and its items as seen. Its items are
// posted by new, so take alone is for a feed read the first time.
func (st *feedState) take(r result, now func() time.Time) {
	if r.feed.title != "" {
		st.Title = r.feed.title
	}
	if r.feed.site != "" {
		st.Site = r.feed.site
	}
	st.ETag, st.Modified = r.etag, r.mod
	ids := make([]string, 0, len(r.feed.items))
	for _, it := range r.feed.items {
		ids = append(ids, it.id)
	}
	listed := map[string]bool{}
	var seen []string
	for _, id := range append(ids, st.Seen...) {
		if !listed[id] {
			listed[id] = true
			seen = append(seen, id)
		}
	}
	// Every ID the feed lists now, so none comes back, and the newest others.
	st.Seen = seen[:min(len(seen), maxSeen)]
	st.Seeded = true
}

// fresh are the items of r the feed hasn't shown before, newest first;
// none for a feed read the first time.
func (st *feedState) fresh(r result) []item {
	if !st.Seeded {
		return nil
	}
	seen := map[string]bool{}
	for _, id := range st.Seen {
		seen[id] = true
	}
	var out []item
	for _, it := range r.feed.items {
		if !seen[it.id] {
			seen[it.id] = true
			out = append(out, it)
		}
	}
	slices.SortStableFunc(out, func(a, b item) int { return b.when.Compare(a.when) })
	return out
}

// run checks the feeds every interval, after a first wait for the networks
// to be up, until the bot stops.
func (n *notifier) run(ctx context.Context) {
	wait := min(firstRound, n.interval)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		n.round(ctx)
		wait = n.interval
	}
}

// round checks every followed feed that isn't waiting out failures, a few
// at a time, and posts what is new to the chats that follow each.
func (n *notifier) round(ctx context.Context) {
	type due struct{ url, etag, mod string }
	n.mu.Lock()
	now := n.now()
	var todo []due
	for u, st := range n.feeds {
		if !st.Next.After(now) {
			todo = append(todo, due{u, st.ETag, st.Modified})
		}
	}
	n.mu.Unlock()
	slices.SortFunc(todo, func(a, b due) int { return strings.Compare(a.url, b.url) })
	results := make([]result, len(todo))
	slots := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, d := range todo {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			results[i] = n.fetch(ctx, d.url, d.etag, d.mod)
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return // stopping: a failure now is the bot's, not the feeds'
	}
	n.mu.Lock()
	var posts []feature.Post
	changed := false
	before := map[string]feedState{} // as they were, for a save that fails
	for _, d := range todo {
		if st := n.feeds[d.url]; st != nil {
			before[d.url] = st.clone()
		}
	}
	for i, d := range todo {
		p, c := n.apply(d.url, results[i])
		posts, changed = append(posts, p...), changed || c
	}
	if changed {
		if err := n.save(); err != nil {
			logx.Errorf("RSS: feeds not saved, so their new items aren't posted yet: %v", err)
			posts = nil // posted next round rather than lost: the feeds are as they were before it
			for u, st := range before {
				if cur := n.feeds[u]; cur != nil {
					*cur = st
				}
			}
		}
	}
	n.mu.Unlock()
	for _, p := range posts {
		n.h.Post(p)
	}
}

// apply records what fetching u gave, and returns the posts of its new
// items to each chat that follows it, and whether anything changed to
// save. Under mu.
func (n *notifier) apply(u string, r result) (posts []feature.Post, changed bool) {
	st := n.feeds[u]
	if st == nil { // unfollowed meanwhile
		return nil, false
	}
	now := n.now()
	if r.err != nil {
		st.Failures++
		wait := n.interval << min(st.Failures-1, 10)
		if wait > maxBackoff || wait <= 0 {
			wait = maxBackoff
		}
		wait = max(wait, r.retryAfter)
		st.Next, st.Error = now.Add(wait), reason(r.err)
		logx.Warnf("RSS: a feed can't be read (%d in a row; next try in %v): %s", st.Failures, wait.Round(time.Second), st.Error)
		return nil, true
	}
	if st.Failures > 0 {
		logx.Infof("RSS: a feed can be read again")
		st.Failures, st.Next, st.Error, changed = 0, time.Time{}, "", true
	}
	if r.notModified {
		return nil, changed
	}
	items := st.fresh(r)
	st.take(r, n.now)
	if len(items) == 0 {
		return nil, true
	}
	text := n.text(u, items)
	for _, fl := range n.follows {
		if fl.URL == u {
			chat := fl.chat()
			posts = append(posts, feature.Post{Chat: chat, Text: text, Markup: feature.Markup{Silent: true}}) // no Label: the model never sees a feed's text
			logx.For(n.h.Net(chat).Name).Infof("RSS: %d new item(s) of a feed posted", len(items))
		}
	}
	return posts, true
}

// text is the post of a feed's new items, newest first: the first few,
// each linked, and how many more. Under mu.
func (n *notifier) text(u string, items []item) string {
	name := n.title(u)
	var b strings.Builder
	for i, it := range items[:min(len(items), maxShown)] {
		if i > 0 {
			b.WriteString("\n")
		}
		title := withoutName(it.title, name)
		fmt.Fprintf(&b, "📣 **%s**: %s", plainMarkdown(name), link(txt.Clamp(title, maxTitle), it.link))
		if it.duration != "" {
			b.WriteString(" (" + it.duration + ")")
		}
	}
	if more := len(items) - maxShown; more > 0 {
		site := n.feeds[u].Site
		fmt.Fprintf(&b, "\n…and %d more", more)
		if site != "" {
			b.WriteString(" at " + link(name, site))
		}
	}
	return b.String()
}

// link is text linked to u in Markdown, or text alone where u isn't a web
// URL; neither can break out of the link.
func link(text, u string) string {
	text = plainMarkdown(text)
	if !web(u) {
		return text
	}
	return "[" + text + "](" + linkEscaper.Replace(u) + ")"
}

// linkEscaper keeps a URL inside its Markdown link's parentheses.
var linkEscaper = strings.NewReplacer(" ", "%20", "(", "%28", ")", "%29", "<", "%3C", ">", "%3E")

// plainMarkdown is a feed's text with nothing in it read as Markdown,
// which a title such as "a_b_c", "**new**" or "[text](link)" would be, nor
// as an @mention of someone in the chat: each such character is swapped
// for one that looks like it.
func plainMarkdown(s string) string { return markdownless.Replace(s) }

var markdownless = strings.NewReplacer("*", "∗", "_", " ", "~", "∼", "`", "'", "|", "∣", "[", "(", "]", ")", "@", "＠")

// withoutName is an item's title without the feed's name where it starts
// with it and a separator ("Money Cafe: episode 2" in Money Cafe is
// "episode 2"); otherwise, or where nothing would be left, the title.
func withoutName(title, name string) string {
	rest, ok := strings.CutPrefix(title, name)
	if !ok {
		return title
	}
	for _, sep := range []string{":", " -", " –", " —", " |", " ·"} {
		if r, ok := strings.CutPrefix(rest, sep); ok {
			if r = strings.TrimSpace(r); r != "" {
				return r
			}
		}
	}
	return title
}

// clone is a copy of st that shares nothing with it.
func (st *feedState) clone() feedState {
	c := *st
	c.Seen = slices.Clone(st.Seen)
	return c
}

// cutField splits off s's first word.
func cutField(s string) (string, string) {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, " \t\n"); i >= 0 {
		return s[:i], strings.TrimSpace(s[i:])
	}
	return s, ""
}
