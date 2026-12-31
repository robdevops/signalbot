// Package discord is a chat network for the bot: a native client for
// Discord's gateway, over a WebSocket, and its REST API, that turns what it
// receives into messages for the core and sends replies in Discord's own
// Markdown. Only the main package uses it.
package discord

import (
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/allow"
	"github.com/robdevops/signalbot/internal/kit/httpx"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// prefix starts every chat and user ID the client hands the core, so a bot
// on several networks knows a Discord chat by its ID alone.
const prefix = "discord:"

// Client is a Discord bot: its gateway session and its REST API.
type Client struct {
	base     string // the REST API's base URL
	stickers string // the CDN's base URL for stickers
	token    string // never logged: scrub every error
	previews bool   // links in its messages previewed: LINK_PREVIEWS
	http     *http.Client
	backoff  time.Duration       // the first wait after a dropped session; a test's shorter
	fatal    time.Duration       // the wait after Discord refuses the token or the intents
	typing   time.Duration       // how often Typing is renewed; Discord's lasts 10s
	pending  time.Duration       // how long a slash command's "thinking…" waits for a reply
	settle   time.Duration       // how long the startup line of servers waits for READY's guilds
	dm       func() allow.Policy // who may DM the bot: DISCORD_DM_USERS
	refused  allow.Refused       // DMs DISCORD_DM_USERS refuses, warned of once per sender

	self       atomic.Value // string: the bot's user ID
	username   atomic.Value // string: its username
	name       atomic.Value // string: its display name
	app        atomic.Value // string: its application's ID
	known      chan struct{}
	once       sync.Once
	watch      atomic.Bool                             // the core has an event hook
	commands   atomic.Pointer[[]feature.Command]       // the commands features registered, for Discord's slash commands
	pass       atomic.Pointer[func(feature.Chat) bool] // Watch.Passed: whether a DM holds a DM pass; nil: none
	checked    atomic.Bool                             // the application's settings were checked
	listed     atomic.Bool                             // the slash commands were sent
	membersOff atomic.Bool                             // Discord refused the Server Members intent: not asked for again
	listWarned atomic.Bool                             // a member list's read failed, which is warned of once

	session   string // the gateway session to resume, and where; the reader goroutine's
	resumeURL string
	seq       atomic.Int64 // the last event's sequence number; 0 for none

	mu         sync.Mutex
	people     map[string]string                 // user ID to name, as last seen
	handles    map[string]string                 // user ID to username, as last seen, for those in people
	chats      map[string]map[string]string      // channel ID to the IDs and names seen there
	seenIn     map[string]map[string]bool        // user ID to the channels they were seen in
	channels   map[string]channel                // the guild channels the bot is in
	guilds     map[string]*guildInfo             // the guilds the bot is in, by ID: their owner and roles
	members    map[string]memberInfo             // a guild member's roles, by guild and user ID, for Groups
	lists      map[string]*memberList            // a guild's member list, by its ID, for Delivered
	left       map[string]bool                   // channels the bot can no longer post in
	dms        map[string]string                 // user ID to their DM channel's ID
	dmUsers    map[string]string                 // a DM channel's ID to its user's ID
	authors    map[int64]string                  // a recent message's ID to its sender, the bot's own too
	authorQ    []int64                           // authors' keys, oldest first
	asked      map[string]map[int64]*interaction // slash commands waiting for their reply, by chat key and ID
	answering  map[string]int64                  // the message the core is answering, by chat key
	unanswered map[string]*interaction           // a slash command answered with nothing, by unansweredKey, while its token works
	botRoles   map[string]string                 // a guild's ID to the bot's own role there
	hooks      map[int64]*interaction            // a slash command's reply, by its message ID, for an edit
	verdicts   map[string]verdict                // whether a user is an admin or a mod, by user ID, for DMs
	forgets    uint64                            // how many times the verdicts were forgotten
	joined     map[string]bool                   // the guilds the bot is in, from the first READY on; nil before
	startup    []string                          // the first READY's guilds, in its order, until the startup line; nil after
	arrived    map[string]string                 // the line's label of each of startup's guilds whose GUILD_CREATE came
	noVoice    map[string]time.Time              // channels where the bot may not send voice messages, until when that is believed

	test *config.Test // nil in production
}

// channel is a guild channel or thread the bot can see, with what decides
// who else can see it.
type channel struct {
	guild, name, guildName string
	kind                   int    // Discord's channel type, or unknown for one only seen in a message
	parent                 string // a thread's channel, or a channel's category
	overwrites             []overwrite
}

// groupID is the core's ID of channel, a guild's, after its channel's and
// "/" for a thread, once the gateway has said whose it is. c.mu is held.
func (c *Client) groupID(channel string) string {
	if ch := c.channels[channel]; isThread(ch.kind) && ch.parent != "" {
		return prefix + ch.parent + "/" + channel
	}
	return prefix + channel
}

// channelID is the channel or thread that group, as groupID made it, names.
func channelID(group string) (id string, ok bool) {
	group, ok = strings.CutPrefix(group, prefix)
	return group[strings.LastIndex(group, "/")+1:], ok
}

// unknown is the kind of a channel known only from a message in it.
const unknown = -1

// overwrite is a channel's permission overwrite for a role, or with member
// for one member.
type overwrite struct {
	id          string
	member      bool
	allow, deny uint64
}

// guildInfo is what Groups needs of a guild: its name, its owner, and each
// role's permissions, by role ID; the @everyone role's ID is the guild's.
type guildInfo struct {
	name, owner string
	roles       map[string]uint64
}

// New makes the client its settings say: DISCORD_BOT_TOKEN, the bot's token
// from Discord's developer portal, DISCORD_API_URL, by default Discord's,
// and DISCORD_DM_USERS, who may DM the bot, by default the admins and
// mods of its servers. The bot answers anyone in every channel it is in:
// Discord's own settings decide who can reach it there.
func New(test *config.Test) *Client {
	c := newClient(config.Env("DISCORD_API_URL", "https://discord.com/api/v10"), config.Env("DISCORD_BOT_TOKEN", ""), test)
	c.dm = allow.Live(config.Env, "DISCORD_DM_USERS")
	c.previews = config.LinkPreviews()
	if c.dm().None() {
		log.Warnf("DMs are off: DISCORD_DM_USERS is none; the bot answers only in channels")
	}
	return c
}

func newClient(base, token string, test *config.Test) *Client {
	c := &Client{base: strings.TrimRight(base, "/"), stickers: "https://media.discordapp.net/stickers", token: token, http: httpx.Client(8),
		backoff: time.Second, fatal: 10 * time.Minute, typing: 8 * time.Second, pending: time.Minute, settle: 10 * time.Second, known: make(chan struct{}),
		people: map[string]string{}, handles: map[string]string{}, chats: map[string]map[string]string{}, seenIn: map[string]map[string]bool{},
		channels: map[string]channel{}, guilds: map[string]*guildInfo{}, members: map[string]memberInfo{}, lists: map[string]*memberList{}, left: map[string]bool{}, dms: map[string]string{}, dmUsers: map[string]string{},
		authors: map[int64]string{}, asked: map[string]map[int64]*interaction{},
		answering: map[string]int64{}, unanswered: map[string]*interaction{}, botRoles: map[string]string{}, hooks: map[int64]*interaction{}, noVoice: map[string]time.Time{},
		verdicts: map[string]verdict{}, test: test,
		refused: allow.Refused{Setting: "DISCORD_DM_USERS", L: log}}
	c.dm = func() allow.Policy { return allow.Parse("") }
	return c
}

// log is Discord's log: its every line starts "Discord: ".
var log = logx.For("discord")

// recoverEvent is deferred where an event is read, as logx.Recover is, but
// logs in the network's log: that reading one failed, never what it held.
func recoverEvent() {
	if recover() != nil {
		log.Errorf("internal error while reading an event; dropped")
	}
}
