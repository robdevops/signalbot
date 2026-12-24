package signal

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

// groupSet is which groups the bot answers in (SIGNAL_GROUP_IDS): every
// group, or only those listed, by signal-cli's group ID.
type groupSet struct {
	all bool
	ids map[string]bool
}

// parseGroups reads SIGNAL_GROUP_IDS: group IDs separated by commas,
// semicolons or whitespace, up to any "#", which starts a comment, as in
// the suggested line, whose group names an env file keeps in the value.
// Unset, or "all" anywhere (any case), is every group; "none" adds none,
// so "none" alone is no group at all.
func parseGroups(value string) groupSet {
	value, _, _ = strings.Cut(value, "#") // a group ID is base64, never "#"
	words := strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	if len(words) == 0 {
		return groupSet{all: true}
	}
	s := groupSet{ids: map[string]bool{}}
	for _, w := range words {
		switch strings.ToLower(w) {
		case "all":
			return groupSet{all: true}
		case "none":
		default:
			s.ids[w] = true
		}
	}
	return s
}

// liveGroups is a groupSet that can be read again while the bot runs.
type liveGroups struct{ p atomic.Pointer[groupSet] }

func (l *liveGroups) get() groupSet      { return *l.p.Load() }
func (l *liveGroups) set(s groupSet)     { l.p.Store(&s) }
func (l *liveGroups) has(id string) bool { return l.get().has(id) }

// ReadSettings reads SIGNAL_DM_USERS and SIGNAL_GROUP_IDS again
// (bot.Reconfigurer). When the groups change, who is an admin of one is
// asked anew, their members are loaded again, so a group listed now isn't
// taken for one the bot was just added to, and the groups are logged as at
// startup.
func (c *Client) ReadSettings() {
	if c.dm.Read(config.Env("SIGNAL_DM_USERS", "")) {
		log.Noticef("who may DM the bot is now: %s", c.dm.Get())
	}
	was, now := c.groupIDs.get(), parseGroups(config.Env("SIGNAL_GROUP_IDS", "all"))
	if was.all == now.all && maps.Equal(was.ids, now.ids) {
		return
	}
	c.groupIDs.set(now)
	c.verdicts.forget()
	c.ignored.mu.Lock()
	clear(c.ignored.seen)
	c.ignored.mu.Unlock()
	switch {
	case now.all:
	case len(now.ids) == 0:
		log.Warnf("groups are off: SIGNAL_GROUP_IDS is none; the bot answers only in DMs")
	default:
		log.Noticef("groups: now answering in %d listed in SIGNAL_GROUP_IDS, and ignoring any other", len(now.ids))
	}
	if c.report.Load() { // not connected yet: it logs them, and loads the members, once it is
		return
	}
	end := c.test.Begin()
	go func() {
		defer end()
		c.members.relist()
		c.logGroups(context.Background())
	}()
}

// has reports whether the bot answers in group id.
func (s groupSet) has(id string) bool { return s.all || s.ids[id] }

// ignoredMax caps the groups an ignored message is logged for, once each.
const ignoredMax = 1000

// ignored notes the groups a message was ignored in, as not listed, so
// each is logged once a run.
type ignored struct {
	mu   sync.Mutex
	seen map[string]bool
}

// unlisted reports whether group is one the bot doesn't answer in, a DM
// ("") never; the first time each such group is met it is logged, by its
// ID only.
func (c *Client) unlisted(group string) bool {
	if group == "" || c.groupIDs.has(group) {
		return false
	}
	c.ignored.mu.Lock()
	first := !c.ignored.seen[group] && len(c.ignored.seen) < ignoredMax
	if first {
		if c.ignored.seen == nil {
			c.ignored.seen = map[string]bool{}
		}
		c.ignored.seen[group] = true
	}
	c.ignored.mu.Unlock()
	if first {
		log.Infof("a message in group %s ignored: not in SIGNAL_GROUP_IDS", txt.Clamp(txt.SafeName(group), 64))
	}
	return true
}

// groupsShown caps the groups the startup line names; the rest are counted.
const groupsShown = 100

// reportGroups lists, once a run (New sets report), the groups the bot is
// a member of, by name and ID, so whoever runs it sees a group it was added
// to by someone else: "Signal: groups (N): Name (id), ...", the one place
// the bot logs a group's name. With SIGNAL_GROUP_IDS a list (none
// included), a group it doesn't list is marked as ignored and makes the
// line a warning. With all, the bot warns that it answers in any group,
// and suggests the setting that lists the groups it is in now, with their
// names, a line that can be pasted into an env file whole.
func (c *Client) reportGroups(ctx context.Context) {
	if c.report.Swap(false) {
		c.logGroups(ctx)
	}
}

// logGroups lists the groups the bot is in, as reportGroups does once a
// run.
func (c *Client) logGroups(ctx context.Context) {
	if c.groupIDs.get().all {
		log.Warnf("the bot answers in any group anyone adds it to, as SIGNAL_GROUP_IDS is unset or all; list the groups it should answer in")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var gs []group
	if err := c.call(ctx, "listGroups", nil, &gs); err != nil {
		if c.groupIDs.get().all {
			log.Warnf("listGroups failed, so the groups the bot is in aren't listed, nor SIGNAL_GROUP_IDS suggested: %v", err)
		} else {
			log.Warnf("listGroups failed, so the groups the bot is in aren't listed: %v", err)
		}
		return
	}
	var ids, names, listed, unlisted []string
	for _, g := range gs {
		if !g.IsMember || g.ID == "" {
			continue
		}
		name := txt.LogName(g.Name)
		entry := name + " (" + txt.Clamp(txt.SafeName(g.ID), 64) + ")"
		if c.groupIDs.has(g.ID) {
			listed = append(listed, entry)
		} else {
			unlisted = append(unlisted, entry+" — not in SIGNAL_GROUP_IDS, ignored")
		}
		ids, names = append(ids, g.ID), append(names, name)
	}
	// The unlisted first, so a cut never hides one.
	shown := append(unlisted, listed...)
	line := fmt.Sprintf("groups (%d): ", len(shown))
	switch {
	case len(shown) == 0:
		line += "none"
	case len(shown) > groupsShown:
		line += strings.Join(shown[:groupsShown], ", ") + fmt.Sprintf(", and %d more", len(shown)-groupsShown)
	default:
		line += strings.Join(shown, ", ")
	}
	if len(unlisted) > 0 {
		log.Warnf("%s", line)
	} else {
		log.Noticef("%s", line)
	}
	if !c.groupIDs.get().all {
		return
	}
	if len(ids) == 0 {
		log.Warnf("the bot is in no group yet; once it is added to yours, list their IDs in SIGNAL_GROUP_IDS (restart the bot to have it suggest the line)")
		return
	}
	log.Warnf("to answer only in the groups the bot is in now, set: SIGNAL_GROUP_IDS=%s  # %s", strings.Join(ids, ","), strings.Join(names, ", "))
}
