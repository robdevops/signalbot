package mcp

import (
	"cmp"
	"context"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// maxApplied is how many of an addon's last op IDs are kept, so an op read
// again is never applied twice, besides those of the ops it may still hold,
// which are read again after a restart (trimApplied).
const maxApplied = 1000

// addonState is what is saved of an addon: its live watches, the messages
// they took, the chats it may post in, how far its outbox was read, the
// posts it sent that a later post may reply to, and its answers and posts
// with buttons, without their text, so a press under one still works
// after a restart.
type addonState struct {
	Watches []watch           `json:"watches,omitempty"`
	Claims  []claim           `json:"claims,omitempty"`
	Leases  map[string]lease  `json:"leases,omitempty"` // by chat pseudonym
	Cursor  string            `json:"cursor,omitempty"`
	Applied []string          `json:"applied,omitempty"` // oldest first
	Charged []string          `json:"charged,omitempty"` // post ops not sent yet, but counted against the rate
	Posted  map[string]posted `json:"posted,omitempty"`  // by post op ID
	Presses []pressPost       `json:"presses,omitempty"` // oldest first
}

// keeper keeps the mcp store's document: the pseudonyms' secret and each
// addon's state. One goroutine saves it, whenever told something changed,
// so a message's hook never waits on the disk, and a burst of changes is
// one write.
type keeper struct {
	store  feature.Store
	doc    saved         // as loaded; an addon not running this time keeps its state here
	addons []*addon      // running, set before run starts
	dirty  chan struct{} // something changed
}

// newKeeper keeps doc, as loaded from store, for the addon servers named
// in servers; the state of any other is dropped at the first save.
func newKeeper(store feature.Store, doc saved, servers map[string]server) *keeper {
	maps.DeleteFunc(doc.Addons, func(name string, _ addonState) bool { return servers[name].Addon == nil })
	return &keeper{store: store, doc: doc, dirty: make(chan struct{}, 1)}
}

// changed marks the document changed, without waiting.
func (k *keeper) changed() {
	select {
	case k.dirty <- struct{}{}:
	default:
	}
}

// run saves the document each time it changes, and once more when ctx
// ends. A failed save is logged once, until one succeeds; the state stays
// in memory, and the next change tries again.
func (k *keeper) run(ctx context.Context) {
	failing := false
	for {
		var end bool
		select {
		case <-ctx.Done():
			end = true
		case <-k.dirty:
		}
		doc := saved{Secret: k.doc.Secret, Addons: maps.Clone(k.doc.Addons)}
		if doc.Addons == nil {
			doc.Addons = map[string]addonState{}
		}
		for _, a := range k.addons {
			doc.Addons[a.server] = a.state()
		}
		switch err := k.store.Save(doc); {
		case err != nil && !failing:
			logx.Warnf("addon state not saved, kept in memory until a save works: %v", err)
			failing = true
		case err == nil:
			failing = false
		}
		if end {
			return
		}
	}
}

// state is what is saved of the addon, without anything expired, which it
// forgets.
func (a *addon) state() addonState {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	s := addonState{Leases: map[string]lease{}, Cursor: a.cursor, Applied: slices.Clone(a.applied)}
	for _, ids := range []map[string]bool{a.sending, a.charged} {
		s.Charged = slices.AppendSeq(s.Charged, maps.Keys(ids))
	}
	slices.Sort(s.Charged)
	for key, ws := range a.watches {
		ws = slices.DeleteFunc(ws, func(w *watch) bool {
			gone := !now.Before(w.Until)
			if gone {
				a.endedLocked(w, now)
			}
			return gone
		})
		if len(ws) == 0 {
			delete(a.watches, key)
			continue
		}
		a.watches[key] = ws
		for _, w := range ws {
			c := *w
			c.Pictures, c.Sent = slices.Clone(w.Pictures), slices.Clone(w.Sent)
			s.Watches = append(s.Watches, c)
		}
	}
	for k, c := range a.claims {
		if !now.Before(c.Expires) {
			delete(a.claims, k)
			continue
		}
		s.Claims = append(s.Claims, c)
	}
	watched := map[string]bool{} // chats with a live watch, whose lease names the chat even once it has lapsed
	for _, w := range s.Watches {
		watched[w.Chat] = true
	}
	for id, l := range a.leases {
		if !now.Before(l.Expires) && !watched[id] {
			delete(a.leases, id)
			continue
		}
		s.Leases[id] = l
	}
	for id, t := range a.tombs {
		if !now.Before(t) {
			delete(a.tombs, id)
		}
	}
	for id, p := range a.posted {
		if !now.Before(p.Expires) {
			delete(a.posted, id)
			continue
		}
		if s.Posted == nil {
			s.Posted = map[string]posted{}
		}
		s.Posted[id] = p
	}
	a.presses = slices.DeleteFunc(a.presses, func(p pressPost) bool { return !now.Before(p.Expires) })
	s.Presses = slices.Clone(a.presses)
	// In a fixed order, so an unchanged state saves the same.
	slices.SortFunc(s.Watches, func(x, y watch) int {
		return cmp.Or(x.Until.Compare(y.Until), strings.Compare(x.Chat, y.Chat), strings.Compare(x.ID, y.ID))
	})
	slices.SortFunc(s.Claims, func(x, y claim) int { return x.Expires.Compare(y.Expires) })
	return s
}

// restore takes up s, as saved, leaving out what has expired, a button
// press in a chat the addon is no longer allowed in, and a watch in such a
// chat or whose pattern no longer passes: a reply watch's pattern isn't
// checked against ordinary chat. A Discord thread whose channel the
// gateway hasn't said yet, as at startup, is given the benefit of the
// doubt (mayAllow).
func (a *addon) restore(s addonState) {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	watched := map[string]bool{}
	for _, w := range s.Watches {
		watched[w.Chat] = now.Before(w.Until)
	}
	for id, l := range s.Leases { // a lapsed one only names a live watch's chat: posts need it unexpired
		if now.Before(l.Expires) || watched[id] {
			if !a.keepPass(l.Pass) { // the permission, or the group, gone: the lease stays, the pass doesn't
				l.Pass = ""
			}
			a.leases[id] = l
		}
	}
	for _, c := range s.Claims {
		if now.Before(c.Expires) {
			a.claims[c.claimKey] = c
		}
	}
	for _, w := range s.Watches {
		l, ok := a.leases[w.Chat]
		re, err := regexp.Compile(w.Pattern)
		if !ok || !now.Before(w.Until) || !a.mayAllow(l.Chat) || err != nil || utf8.RuneCountInString(w.Pattern) > maxPattern || !w.Replies && ordinary(re) ||
			len(a.watches[l.Chat.Key()]) >= maxWatches {
			continue
		}
		w.key, w.re, w.Sent = l.Chat.Key(), re, w.Sent[max(len(w.Sent)-maxSent, 0):]
		a.watches[w.key] = append(a.watches[w.key], &w)
	}
	for id, p := range s.Posted {
		if now.Before(p.Expires) {
			a.posted[id] = p
		}
	}
	a.trimPosted()
	for _, p := range s.Presses[max(len(s.Presses)-maxPressPosts, 0):] {
		if now.Before(p.Expires) && a.mayAllow(p.Chat) {
			p.Text = ""
			a.presses = append(a.presses, p)
		}
	}
	a.cursor = s.Cursor
	for _, id := range s.Applied {
		a.remember(id)
	}
	for _, id := range s.Charged {
		a.charged[id] = true
	}
}

// remember records that the op with id was applied. a.mu is held.
func (a *addon) remember(id string) {
	if a.done[id] {
		return
	}
	a.done[id] = true
	a.applied = append(a.applied, id)
}

// trimApplied forgets the oldest ops applied past maxApplied, of those the
// addon was let forget: not one read past the cursor it was last given, nor,
// until its outbox is read to its end, one from before it started. a.mu is
// held.
func (a *addon) trimApplied() {
	if len(a.applied) <= maxApplied {
		return
	}
	held := map[string]bool{}
	maps.Copy(held, a.unseen)
	for _, p := range append(slices.Clone(a.pages), page{ids: a.past}) {
		for _, id := range p.ids {
			held[id] = true
		}
	}
	n := -maxApplied
	for _, id := range a.applied {
		if !held[id] {
			n++
		}
	}
	a.applied = slices.DeleteFunc(a.applied, func(id string) bool {
		if n <= 0 || held[id] {
			return false
		}
		n--
		delete(a.done, id)
		return true
	})
}
