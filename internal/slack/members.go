package slack

import (
	"cmp"
	"context"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robdevops/signalbot/internal/bot"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

// The limits on what Delivered asks Slack for: how long a list is kept,
// how many members of a channel and names in the workspace are read, how
// many lists are kept at once, how long one Delivered waits for them, and
// how long one fetch of the workspace's names, in the background, may take.
const (
	rosterTTL   = 10 * time.Minute
	maxMembers  = 5000
	maxNames    = 10000
	maxRoster   = 1000
	rosterWait  = 30 * time.Second
	namesWait   = 10 * time.Minute
	rosterPage  = "200"
	maxRosterPg = 50
)

// userID is a Slack user ID, as a member list gives it; channelID a
// channel's, public or private, whose members can be listed.
var (
	userID    = regexp.MustCompile(`^[UW][A-Z0-9]{8,20}$`)
	channelID = regexp.MustCompile(`^[CG][A-Z0-9]{8,20}$`)
)

// roster keeps the channels' member lists Delivered asks Slack for, each
// for rosterTTL, by channel ID. Only one fetch of a key runs at a time; the
// others wait for it.
type roster struct {
	mu      sync.Mutex
	entries map[string]*rosterEntry
}

// rosterEntry is one list: a channel's members' IDs, each to "".
type rosterEntry struct {
	busy chan struct{}     // held while the list is fetched
	at   time.Time         // when it was fetched, zero before; under roster.mu
	val  map[string]string // under roster.mu
}

// get is key's list, fetched again by fetch when it is older than
// rosterTTL, waiting no longer than ctx for another fetch of it. A failed
// fetch isn't kept.
func (r *roster) get(ctx context.Context, key string, fetch func(context.Context) (map[string]string, error)) (map[string]string, error) {
	r.mu.Lock()
	if r.entries == nil {
		r.entries = map[string]*rosterEntry{}
	}
	e := r.entries[key]
	if e == nil {
		if len(r.entries) >= maxRoster {
			for k, old := range r.entries {
				// One being fetched (busy) stays, so that a second fetch
				// of its key can't start alongside it.
				if time.Since(old.at) >= rosterTTL && len(old.busy) == 0 {
					delete(r.entries, k)
				}
			}
		}
		if len(r.entries) >= maxRoster {
			r.mu.Unlock()
			return fetch(ctx)
		}
		e = &rosterEntry{busy: make(chan struct{}, 1)}
		r.entries[key] = e
	}
	r.mu.Unlock()
	select {
	case e.busy <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-e.busy }()
	r.mu.Lock()
	val, fresh := e.val, !e.at.IsZero() && time.Since(e.at) < rosterTTL
	r.mu.Unlock()
	if fresh {
		return val, nil
	}
	val, err := fetch(ctx)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	e.val, e.at = val, time.Now()
	r.mu.Unlock()
	return val, nil
}

// forget drops key's list, so the next get fetches it again.
func (r *roster) forget(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, key)
}

// members are a delivered message's members in channel, sorted by name:
// those Slack lists in it, named as the workspace's list names them, and
// the people seen posting there. If Slack won't list them, such as for an
// app installed without channels:read, groups:read and users:read, they
// are the people seen alone.
func (c *Client) members(ctx context.Context, channel string) []bot.Member {
	names := map[string]string{}
	c.mu.Lock()
	for u := range c.chans[channel] {
		if n := c.people[u]; n != "" {
			names[u] = n
		}
	}
	c.mu.Unlock()
	if !channelID.MatchString(channel) {
		// Nothing Slack could list: the people seen alone.
	} else if listed, err := c.listed(ctx, channel); err != nil {
		if code(err) == "missing_scope" {
			c.membersWarn.Do(func() {
				log.Warnf("refused to list a channel's members (missing_scope): the app needs the scopes channels:read, groups:read and users:read, so paste the app manifest again at api.slack.com/apps → your app → App Manifest and reinstall the app; until then a delivered message names only the people seen since the bot started")
			})
		} else {
			log.Warnf("listing a channel's members failed (%s); naming only the people seen", cmp.Or(code(err), "no answer"))
		}
	} else {
		for u, n := range listed {
			names[u] = cmp.Or(names[u], n)
		}
	}
	var out []bot.Member
	for u, n := range names {
		out = append(out, bot.Member{Name: n, ID: prefix + u})
	}
	slices.SortFunc(out, func(a, b bot.Member) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	return out
}

// listed are channel's members that the workspace's list names, by ID to
// name.
func (c *Client) listed(ctx context.Context, channel string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, rosterWait)
	defer cancel()
	ids, err := c.roster.get(ctx, channel, func(ctx context.Context) (map[string]string, error) { return c.channelMembers(ctx, channel) })
	if err != nil {
		return nil, err
	}
	names, err := c.wsNames.get(ctx, c)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for u := range ids {
		if n := names[u]; n != "" {
			out[u] = n
		}
	}
	return out, nil
}

// channelMembers are channel's members' IDs, each to "", by
// conversations.members, page by page, at most maxMembers.
func (c *Client) channelMembers(ctx context.Context, channel string) (map[string]string, error) {
	out := map[string]string{}
	err := paged(ctx, c, "conversations.members", url.Values{"channel": {channel}, "limit": {rosterPage}}, maxRosterPg, func(r *struct {
		page
		Members []string `json:"members"`
	}) bool {
		for _, u := range r.Members {
			if userID.MatchString(u) && len(out) < maxMembers {
				out[u] = ""
			}
		}
		return len(out) >= maxMembers
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// page is the cursor a paged Web API response carries.
type page struct {
	Meta struct {
		Next string `json:"next_cursor"`
	} `json:"response_metadata"`
}

func (p page) next() string { return p.Meta.Next }

// paged calls method with vals, then with each next cursor, at most n
// times, handing each response to each, until there is no next cursor or
// each returns true.
func paged[T interface{ next() string }](ctx context.Context, c *Client, method string, vals url.Values, n int, each func(*T) bool) error {
	for range n {
		var r T
		if err := c.form(ctx, method, c.token, vals, &r); err != nil {
			return err
		}
		cursor := r.next()
		if each(&r) || cursor == "" {
			return nil
		}
		vals.Set("cursor", cursor)
	}
	return nil
}

// names are the workspace's names, by user ID, kept for rosterTTL. They
// are fetched in the background, within namesWait rather than a
// Delivered's own deadline, as a large workspace takes many rate-limited
// users.list pages: a Delivered waits for the fetch as long as its context
// lets it, then goes on with the names read so far. A fetch that fails
// keeps the pages it read, and the next one carries on from its cursor.
type names struct {
	mu      sync.Mutex
	val     map[string]string // the last full list
	at      time.Time         // when val was read, zero before
	partial map[string]string // the pages the fetch under way, or one cut short, has read
	cursor  string            // where a fetch cut short carries on
	done    chan struct{}     // closed when the fetch under way ends; nil while none is
	err     error             // why the last fetch failed
}

// get is the workspace's names, by c, fetched again when they are older
// than rosterTTL: the last full list, with any newer pages over it, once
// the fetch under way ends or ctx does. It fails only with nothing to give.
func (n *names) get(ctx context.Context, c *Client) (map[string]string, error) {
	n.mu.Lock()
	if !n.at.IsZero() && time.Since(n.at) < rosterTTL {
		defer n.mu.Unlock()
		return n.val, nil
	}
	if n.done == nil {
		n.done = make(chan struct{})
		go n.fetch(c, n.done)
	}
	done := n.done
	n.mu.Unlock()
	var err error
	select {
	case <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.at.IsZero() && time.Since(n.at) < rosterTTL {
		return n.val, nil
	}
	out := maps.Clone(n.val)
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, n.partial)
	if len(out) > 0 {
		return out, nil
	}
	return nil, cmp.Or(err, n.err)
}

// fetch reads the workspace's names by users.list, from the cursor a fetch
// cut short left, and closes done when it ends.
func (n *names) fetch(c *Client, done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), namesWait)
	defer cancel()
	n.mu.Lock()
	vals := url.Values{"limit": {rosterPage}}
	if n.cursor != "" {
		vals.Set("cursor", n.cursor)
	}
	if n.partial == nil {
		n.partial = map[string]string{}
	}
	n.mu.Unlock()
	err := c.workspaceNames(ctx, vals, func(page map[string]string, next string) bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		for u, name := range page {
			if len(n.partial) < maxNames {
				n.partial[u] = name
			}
		}
		n.cursor = next
		return len(n.partial) >= maxNames
	})
	n.mu.Lock()
	defer n.mu.Unlock()
	if err == nil {
		n.val, n.at = n.partial, time.Now()
		n.partial, n.cursor = nil, ""
	} else if code(err) == "invalid_cursor" {
		n.partial, n.cursor = nil, ""
	}
	n.err = err
	close(done)
	n.done = nil
}

// workspaceNames reads the workspace's people by users.list, page by page
// from vals, at most maxRosterPg pages, handing each page's to each with
// the next cursor, until it returns true: by ID, a display name, else a
// real name, else the user name, made safe. Deleted users and bots,
// Slackbot among them, are left out.
func (c *Client) workspaceNames(ctx context.Context, vals url.Values, each func(page map[string]string, next string) bool) error {
	return paged(ctx, c, "users.list", vals, maxRosterPg, func(r *struct {
		page
		Members []struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			RealName string `json:"real_name"`
			Deleted  bool   `json:"deleted"`
			IsBot    bool   `json:"is_bot"`
			Profile  struct {
				DisplayName string `json:"display_name"`
				RealName    string `json:"real_name"`
			} `json:"profile"`
		} `json:"members"`
	}) bool {
		page := map[string]string{}
		for _, u := range r.Members {
			if u.Deleted || u.IsBot || u.ID == "USLACKBOT" || !userID.MatchString(u.ID) {
				continue
			}
			if n := txt.SafeName(cmp.Or(u.Profile.DisplayName, u.Profile.RealName, u.RealName, u.Name)); n != "" {
				page[u.ID] = n
			}
		}
		return each(page, r.next())
	})
}
