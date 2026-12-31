package mcp

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

// addonConfig is a server's "addon" block: what an addon may do, and where.
type addonConfig struct {
	Chats     []string `json:"chats"` // group and channel IDs, or "all"
	DMs       bool     `json:"dms"`
	Post      bool     `json:"post"`
	React     bool     `json:"react"`
	Watch     bool     `json:"watch"`
	WatchMax  string   `json:"watch_max"` // how long a watch may last: 1h by default, 48h at most
	Names     bool     `json:"names"`     // the context carries the sender's display name
	Handles   bool     `json:"handles"`   // the context carries the sender's username, where the network has one
	GlobalIDs bool     `json:"global_ids"`
	// DMFromGroups: a group command's or press's context carries the
	// sender's DM, leased, so the addon may go on there
	DMFromGroups bool         `json:"dm_from_groups"`
	Rate         rateConfig   `json:"rate"`
	Model        *modelConfig `json:"model"` // nil: it may not ask the bot's model

	watchMax time.Duration // WatchMax, read
}

// modelConfig lets an addon ask the bot's model, through MCP sampling: at
// most PerHour requests an hour, of at most MaxTokens each.
type modelConfig struct {
	PerHour   int `json:"per_hour"`
	MaxTokens int `json:"max_tokens"`
}

// The model permission's defaults, and the most max_tokens may be.
const (
	defaultPerHour   = 30
	defaultMaxTokens = 4000
	maxMaxTokens     = 32000
)

// rateConfig caps an addon's posts and reactions in each chat.
type rateConfig struct {
	PerMinute int `json:"per_minute"`
	Burst     int `json:"burst"`
}

// addonSettings are the keys an addon block may have, rateSettings its
// rate's and modelSettings its model's.
var (
	addonSettings = []string{"chats", "dms", "post", "react", "watch", "watch_max", "names", "handles", "global_ids", "dm_from_groups", "rate", "model"}
	rateSettings  = []string{"per_minute", "burst"}
	modelSettings = []string{"per_hour", "max_tokens"}
)

// coreSettings are signalbot's own settings, docs/CONFIGURATION.md's table
// (a test keeps them in step): an addon is given the variables that start
// with its prefix, so no prefix may start one of these.
var coreSettings = []string{
	"SIGNALCLI_SOCKET", "SIGNAL_ACCOUNT", "SIGNAL_DM_USERS", "SIGNAL_GROUP_IDS", "TELEGRAM_BOT_TOKEN", "TELEGRAM_API_URL", "TELEGRAM_DM_USERS",
	"DISCORD_BOT_TOKEN", "DISCORD_API_URL", "DISCORD_DM_USERS", "SLACK_BOT_TOKEN", "SLACK_APP_TOKEN", "SLACK_API_URL", "SLACK_DM_USERS",
	"MODEL", "MODEL_API_KEY", "MODEL_API_URL", "MODEL_REASONING", "MODEL_SEARCH", "MODEL_SYSTEM_PROMPT",
	"CHARTS", "IMAGE_MODEL", "IMAGE_QUALITY", "DAILY_BUDGET", "DARKMODE", "FILES", "GROUP_ADMINS", "GROUP_CONTEXT", "HISTORY_MAX",
	"INTRO", "LINK_PREVIEWS", "MAX_CONCURRENCY", "MCP_CONFIG", "RSS_INTERVAL", "SCHEDULE_ALLOWED_USERS", "STATE_DIRECTORY", "TOOL_LINGER_ROUNDS", "TZ",
}

// envPrefix is what an addon server's settings start with: its name in
// capitals, anything but letters and digits as _, then _.
func envPrefix(server string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		}
		return '_'
	}, server) + "_"
}

// The IDs the addon block's chats may list besides Signal's: a Telegram
// group's, a negative number; a Discord channel's, its snowflake after
// discord:; and a Slack channel's, a public (C…) or private (G…) one,
// after slack:. Each is as the bot writes the chat's GroupID.
var (
	telegramGroup  = regexp.MustCompile(`^-[0-9]{1,20}$`)
	discordChannel = regexp.MustCompile(`^discord:[0-9]{17,20}$`)
	slackChannel   = regexp.MustCompile(`^slack:[CG][A-Z0-9]{8,20}$`)

	// A Discord or Slack channel's ID without its prefix, for a hint.
	bareSnowflake = regexp.MustCompile(`^[0-9]{17,20}$`)
	bareSlack     = regexp.MustCompile(`^[CG][A-Z0-9]{8,20}$`)
)

// isGroupID reports whether id is a group's ID: Signal's, 32 bytes in
// base64; Telegram's; or a Discord or Slack channel's, with its network's
// prefix.
func isGroupID(id string) bool {
	b, err := base64.StdEncoding.DecodeString(id)
	return err == nil && len(b) == 32 || telegramGroup.MatchString(id) || discordChannel.MatchString(id) || slackChannel.MatchString(id)
}

// notGroupID says why id, in the addon block's chats, isn't a group's ID,
// with a hint for a Discord or Slack channel's ID written without its
// prefix.
func notGroupID(id string) error {
	shown := txt.Clamp(id, 60)
	switch {
	case bareSnowflake.MatchString(id):
		return fmt.Errorf(`addon chats: %q isn't a group ID; for a Discord channel, write discord:%s`, shown, shown)
	case bareSlack.MatchString(id):
		return fmt.Errorf(`addon chats: %q isn't a group ID; for a Slack channel, write slack:%s`, shown, shown)
	}
	return fmt.Errorf(`addon chats: %q isn't a group ID; copy the group's ID as Signal or Telegram shows it, or a channel's as discord:<channel ID> or slack:<channel ID>, or use "all"`, shown)
}

// check checks an addon block, whose raw keys are entry, and fills in its
// defaults.
func (a *addonConfig) check(entry map[string]json.RawMessage) error {
	if err := unknown(entry, addonSettings); err != nil {
		return fmt.Errorf("addon: %v", err)
	}
	var rate map[string]json.RawMessage
	json.Unmarshal(entry["rate"], &rate)
	if err := unknown(rate, rateSettings); err != nil {
		return fmt.Errorf("addon rate: %v", err)
	}
	var model map[string]json.RawMessage
	json.Unmarshal(entry["model"], &model)
	if err := unknown(model, modelSettings); err != nil {
		return fmt.Errorf("addon model: %v", err)
	}
	for _, c := range a.Chats {
		switch {
		case c == "all" && len(a.Chats) > 1:
			return errors.New(`addon chats: "all" goes alone`)
		case c != "all" && !isGroupID(c):
			return notGroupID(c)
		}
	}
	switch {
	case a.DMFromGroups && !a.DMs:
		return errors.New(`addon dm_from_groups: it needs "dms": true, as what it starts goes on in the person's DM`)
	case a.DMFromGroups && !a.Post:
		return errors.New(`addon dm_from_groups: it needs "post": true, as it reaches the person's DM by posting there`)
	}
	a.watchMax = time.Hour
	if a.WatchMax != "" {
		d, err := time.ParseDuration(a.WatchMax)
		if err != nil || d <= 0 || d > maxWatchMax {
			return fmt.Errorf("addon watch_max: %q isn't a time from 1s to 48h, such as 1h or 30m", txt.Clamp(a.WatchMax, 40))
		}
		a.watchMax = d
	}
	if a.Rate.PerMinute < 0 || a.Rate.Burst < 0 {
		return errors.New("addon rate: per_minute and burst can't be below 0")
	}
	a.Rate.PerMinute, a.Rate.Burst = cmp.Or(a.Rate.PerMinute, 40), cmp.Or(a.Rate.Burst, 10)
	if m := a.Model; m != nil {
		switch {
		case m.PerHour < 0 || m.MaxTokens < 0:
			return errors.New("addon model: per_hour and max_tokens can't be below 0")
		case m.MaxTokens > maxMaxTokens:
			return fmt.Errorf("addon model: max_tokens can't be over %d", maxMaxTokens)
		}
		m.PerHour, m.MaxTokens = cmp.Or(m.PerHour, defaultPerHour), cmp.Or(m.MaxTokens, defaultMaxTokens)
	}
	return nil
}

// checkAddonServer checks what an addon server may not have: a url, an env
// block, or a prefix one of the bot's own settings starts with.
func checkAddonServer(name string, s server) error {
	prefix := envPrefix(name)
	switch {
	case s.Command == "":
		return errors.New("an addon needs a command: addons run only as local servers")
	case s.Env != nil:
		return fmt.Errorf("an addon server takes no env block: put its settings in the bot's environment, starting with %s, and it gets them", prefix)
	}
	if i := slices.IndexFunc(coreSettings, func(s string) bool { return strings.HasPrefix(s, prefix) }); i >= 0 {
		return fmt.Errorf("an addon's settings start with %s, as the bot's own %s does; rename the server", prefix, coreSettings[i])
	}
	return nil
}

// shared are the bot's variables every addon gets, if set: the time zone,
// and how to reach the internet (a proxy, and certificates to trust). None
// holds a key of the bot's.
var shared = []string{"TZ", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"}

// addonEnv is an addon's whole environment: PATH, HOME, the shared
// variables that are set, and the bot's variables that start with prefix.
// stateDir, if not "", is the addon's <prefix>STATE_DIR unless the bot's
// environment sets one that isn't blank; the addon makes the directory
// itself.
func addonEnv(prefix, stateDir string) []string {
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	for _, name := range shared {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	// A blank <prefix>STATE_DIR counts as unset, as the bot's own settings do.
	own := strings.TrimSpace(os.Getenv(prefix+"STATE_DIR")) != ""
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, prefix) {
			continue
		}
		if !own && stateDir != "" && strings.HasPrefix(kv, prefix+"STATE_DIR=") {
			continue
		}
		env = append(env, kv)
	}
	if !own && stateDir != "" {
		env = append(env, prefix+"STATE_DIR="+stateDir)
	}
	return env
}

// safeDirName is a server name that can be a directory's name as it is.
var safeDirName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}$`)

// addonStateDir is where an addon server called name keeps its own files by
// default: addons/<name> in the bot's state directory, the first in
// stateDirectory (STATE_DIRECTORY's value), made absolute. It is "" when
// STATE_DIRECTORY isn't set, or the name isn't letters, digits, ., _ and -
// (up to 64, not starting with .), so no name can reach outside addons.
func addonStateDir(stateDirectory, name string) string {
	dir, _, _ := strings.Cut(stateDirectory, ":")
	if dir == "" || !safeDirName.MatchString(name) {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return filepath.Join(dir, "addons", name)
}

// saved is the mcp store's document.
type saved struct {
	Secret []byte                `json:"secret"`           // the key every pseudonym is made from
	Addons map[string]addonState `json:"addons,omitempty"` // each addon's state, by server name
}

// secretSize is the pseudonym secret's size, in bytes.
const secretSize = 32

// loadSaved is the mcp store's document, with the pseudonym secret made and
// saved the first time. One that can't be read or saved is an error: never
// a new secret, which would change every pseudonym.
func loadSaved(store feature.Store) (saved, error) {
	var s saved
	found, err := store.Load(&s)
	switch {
	case err != nil:
		return saved{}, err
	case found && len(s.Secret) == secretSize:
		return s, nil
	case found:
		return saved{}, errors.New("the saved secret is damaged")
	}
	s.Secret = make([]byte, secretSize)
	rand.Read(s.Secret)
	if err := store.Save(s); err != nil {
		return saved{}, err
	}
	return s, nil
}

// encoding writes pseudonyms and refs: lowercase base32, no padding.
var encoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// placeholder is a {u_…} an addon writes for a person's name.
var placeholder = regexp.MustCompile(`\{u_[a-z2-7]{26}\}`)

// chatPseudonym is a chat pseudonym's shape, c_….
var chatPseudonym = regexp.MustCompile(`^c_[a-z2-7]{26}$`)

// Kept for: a ref, and a sender's last-seen name.
const (
	refLife  = 24 * time.Hour
	nameLife = 24 * time.Hour
)

// addon is a server that speaks signalbot's extension, and what the bot
// keeps for it. Its watches, claims, leases and outbox cursor are saved,
// by the keeper; the rest is in memory only.
type addon struct {
	server   string // its name in MCP_CONFIG
	title    string // its name for people, as it gave it
	cfg      addonConfig
	key      []byte          // HMAC(secret, server): its pseudonyms' key
	conn     conn            // where to call it
	bot      map[string]bool // the tools the bot may call itself
	only     map[string]bool // those for the bot alone, never the model: a press's
	networks bool            // the bot is on several networks: each context names its chat's
	busy     chan struct{}   // a place for each direct call in flight
	now      func() time.Time
	host     feature.Host          // where it posts and reacts; set before it runs
	changed  func()                // its saved state changed: save it soon, without waiting
	dirty    chan struct{}         // its outbox has news: read it
	up       chan struct{}         // it has started again
	reloads  atomic.Bool           // it takes ext.MethodReload
	settled  chan struct{}         // a post read from the outbox has been sent, failed or given up
	matches  chan match            // matched messages, for the watch worker
	posts    *limiter              // its posts, per chat
	reacts   *limiter              // its reactions, per chat, at the same rate as its posts
	calls    *limiter              // the watch worker's calls, per chat
	asks     *limiter              // its requests to the model, all chats as one; nil without the permission
	cmds     map[string]commandRun // its direct chat commands and their aliases, by name, for a DM pass; set before the bot runs

	mu      sync.Mutex
	refs    map[string]ref         // by ref
	names   map[string]seen        // by chat key, "\x00", sender's pseudonym
	watches map[string][]*watch    // live, by chat key
	claims  map[claimKey]claim     // messages its watches took
	leases  map[string]lease       // the chats it may post in, by pseudonym
	tombs   map[string]time.Time   // unwatches before their watch, by chat pseudonym, "\x00", watch ID: until when
	over    map[string][]ended     // finished watches' set answers, by chat key; in memory only
	cursor  string                 // where its outbox was read and delivered up to; "" for the start
	pages   []page                 // what was read past the cursor, oldest first: it moves past each once its posts are sent
	ahead   bool                   // it takes a read from past the cursor (ext.Capability.ReadAhead)
	past    []string               // the IDs of ops before the cursor that no read has let it forget yet
	behind  bool                   // the last read was ahead of the cursor, so it holds more than one page
	unseen  map[string]bool        // the IDs of ops from before it, or the bot, last started, until its outbox is read to its end: it may hold any
	runs    int                    // how often it has exited or started
	held    int                    // about the bytes of the posts in sending
	heldIn  map[string]int         // and of those in each chat, by its pseudonym
	told    map[string]ext.Waiting // what the last read told the addon waits (waitingAt)
	reached map[string]time.Time   // when an op last went out in each leased chat, by its pseudonym
	applied []string               // the IDs of its last ops applied, oldest first
	done    map[string]bool        // applied, as a set
	sending map[string]bool        // the IDs of ops held or in a mailbox: posts, and others made in their turn
	charged map[string]bool        // post ops counted against the rate before the bot restarted, by ID
	trouble map[string]trouble     // how sending goes in a chat where a post was dropped, until none waits there, by its pseudonym
	outages map[string]outage      // in a chat whose last post waiting was given up to make room, by its pseudonym
	typing  map[string]*typingOn   // by chat pseudonym: the typing a typing op started there
	waiting map[string][]*outgoing // by chat pseudonym, while a post of its waits in the chat's mailbox: those held to send after it, in turn
	posted  map[string]posted      // the post ops it sent, by ID, for a later post's replyTo
	presses []pressPost            // its direct answers with buttons, oldest first
	// editables are its text posts sent in one message, by post op ID,
	// for edit ops; in memory only
	editables map[string]editRef
	offers    map[string]*offer // DM passes offered, not given yet, by the DM's pseudonym; in memory only
}

// ref is the message a ref stands for: who sent it, where and when.
type ref struct {
	msg     feature.Message // without its text
	expires time.Time
}

// seen is the name a sender last had in a chat.
type seen struct {
	name    string
	expires time.Time
}

func newAddon(server, title string, cfg addonConfig, secret []byte, c conn, bot map[string]bool) *addon {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(server))
	return &addon{server: server, title: title, cfg: cfg, key: mac.Sum(nil), conn: c, bot: bot,
		busy: make(chan struct{}, maxDirect), now: time.Now, changed: func() {}, dirty: make(chan struct{}, 1),
		up: make(chan struct{}, 1), settled: make(chan struct{}, 1),
		matches: make(chan match, maxMatches), posts: newLimiter(cfg.Rate), reacts: newLimiter(cfg.Rate), calls: newLimiter(watchRate), asks: hourly(cfg.Model), cmds: map[string]commandRun{},
		refs: map[string]ref{}, names: map[string]seen{}, watches: map[string][]*watch{}, claims: map[claimKey]claim{},
		leases: map[string]lease{}, tombs: map[string]time.Time{}, done: map[string]bool{},
		sending: map[string]bool{}, charged: map[string]bool{}, trouble: map[string]trouble{}, outages: map[string]outage{}, waiting: map[string][]*outgoing{}, typing: map[string]*typingOn{}, posted: map[string]posted{},
		offers: map[string]*offer{}, editables: map[string]editRef{}}
}

// logFor is the log for a line about chat, outside the core's work for it
// (which carries its own, logx.Ctx): prefixed with chat's network.
func (a *addon) logFor(chat feature.Chat) logx.L {
	if a.host == nil {
		return logx.L{}
	}
	return logx.For(a.host.Net(chat).Name)
}

// allows reports whether the addon may be used in chat.
func (a *addon) allows(chat feature.Chat) bool {
	if chat.GroupID == "" {
		return a.cfg.DMs
	}
	return slices.Contains(a.cfg.Chats, "all") || slices.Contains(a.cfg.Chats, chat.GroupID) || slices.Contains(a.cfg.Chats, a.groupOf(chat))
}

// mayAllow reports whether the addon may be used in chat, or may be once
// its network says what chat is in: a Discord thread is known to be in a
// channel only once the gateway has said so, which at startup, when the
// saved state is restored, it hasn't yet. What is kept on that doubt is
// checked with allows again when used, so an unlisted thread's watch or
// button only waits out its time.
func (a *addon) mayAllow(chat feature.Chat) bool {
	if a.allows(chat) {
		return true
	}
	if !strings.HasPrefix(chat.GroupID, "discord:") || a.host == nil || a.host.Within(chat) != "" {
		return false
	}
	return slices.ContainsFunc(a.cfg.Chats, discordChannel.MatchString)
}

// groupOf is the group chat, a group chat, is part of, as the addon
// block's chats would list it: a Telegram topic's group, a Slack thread's
// channel, a Discord thread's channel (Host.Within, while Discord has
// said it); else chat's own.
func (a *addon) groupOf(chat feature.Chat) string {
	if a.host != nil {
		if g := a.host.Within(chat); g != "" {
			return g
		}
	}
	group, _, _ := strings.Cut(chat.GroupID, "/")
	return group
}

// pseudonym is prefix and HMAC(key, data), cut to 128 bits.
func (a *addon) pseudonym(prefix, data string) string {
	mac := hmac.New(sha256.New, a.key)
	mac.Write([]byte(data))
	return prefix + encoding.EncodeToString(mac.Sum(nil)[:16])
}

// chatID is the addon's name for chat.
func (a *addon) chatID(chat feature.Chat) string { return a.pseudonym("c_", "chat\x00"+chat.Key()) }

// userID is the addon's name for sender: in chat only, unless global_ids.
func (a *addon) userID(chat feature.Chat, sender string) string {
	if a.cfg.GlobalIDs {
		return a.pseudonym("u_", "user\x00"+sender)
	}
	return a.pseudonym("u_", "user\x00"+chat.Key()+"\x00"+sender)
}

// context is m's context for the addon, which the bot got at at. It keeps
// the sender's name, for placeholders, and a ref for m. sent and edited are
// when the bot got it, never the sender's clock.
func (a *addon) context(m feature.Message, at time.Time) ext.Context {
	now := a.now()
	user := a.userID(m.Chat, m.Sender)
	r := make([]byte, 16)
	rand.Read(r)
	id := "r_" + encoding.EncodeToString(r)
	a.mu.Lock()
	for k, v := range a.refs {
		if now.After(v.expires) {
			delete(a.refs, k)
		}
	}
	for k, v := range a.names {
		if now.After(v.expires) {
			delete(a.names, k)
		}
	}
	a.refs[id] = ref{feature.Message{Chat: m.Chat, Sender: m.Sender, Timestamp: m.Timestamp, Edited: m.Edited, Bot: m.Bot}, now.Add(refLife)}
	if m.Name != "" {
		a.names[m.Chat.Key()+"\x00"+user] = seen{m.Name, now.Add(nameLife)}
	}
	a.mu.Unlock()
	c := ext.Context{Chat: a.chatID(m.Chat), Sender: user, Ref: id, Addressed: m.Addressed, Group: m.Chat.GroupID != "", Sent: at.Unix()}
	if a.networks {
		c.Network = a.host.Net(m.Chat).Name
	}
	if a.host != nil {
		if c.Buttons = a.host.Net(m.Chat).Caps.Buttons; c.Buttons {
			c.MaxButtons, c.ButtonRows = buttonLimits(a.host.Net(m.Chat).Caps)
		}
		c.Keyboard = m.Chat.GroupID == "" && a.host.Net(m.Chat).Caps.Keyboard
		if c.Keyboard {
			c.KeyboardMax = maxAddonReplyKey
		}
		caps := a.host.Net(m.Chat).Caps
		c.Styles, c.EditVideo, c.EditImages, c.MaxImages = caps.Styles, caps.EditVideo, caps.EditMedia, caps.Pictures
		if caps.SetTimer && !m.Bot { // a press doesn't say
			t := int64(m.Expires.Seconds())
			c.Timer = &t
		}
		c.SetTimer = caps.SetTimer
		if c.Edit = caps.Edit; c.Edit {
			c.EditLimit, c.EditWindow = caps.EditLimit, int64(editWindow(caps).Seconds())
		}
	}
	if m.Edited != 0 {
		c.Edited = c.Sent
	}
	if a.cfg.Names {
		c.Name = m.Name
	}
	if a.cfg.Handles {
		c.Handle = m.Handle
	}
	return c
}

// fill replaces each {u_…} in text with @Name, the name the addon last saw
// that sender use in chat, or "someone".
func (a *addon) fill(chat feature.Chat, text string) string {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	return placeholder.ReplaceAllStringFunc(text, func(p string) string {
		if s, ok := a.names[chat.Key()+"\x00"+p[1:len(p)-1]]; ok && now.Before(s.expires) {
			return "@" + s.name
		}
		return "someone"
	})
}
