// Package telegram is a chat network for the bot: a native client for
// Telegram's Bot API that long-polls getUpdates, turns what it receives into
// messages for the core, and sends replies with Telegram's entities. Only
// the main package uses it.
package telegram

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robdevops/signalbot/internal/bot"
	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/allow"
	"github.com/robdevops/signalbot/internal/kit/fileids"
	"github.com/robdevops/signalbot/internal/kit/httpx"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/state"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

// log is the network's log: its every line starts with "Telegram: ".
var log = logx.For("telegram")

// pollWait is how long one getUpdates waits for something to arrive.
const pollWait = 50 * time.Second

// Client is a Telegram Bot API client, by long polling.
type Client struct {
	base    string              // the API's base URL, without the token
	token   string              // never logged: scrub every error
	dm      func() allow.Policy // who may DM the bot: TELEGRAM_DM_USERS
	preview bool                // links in its messages previewed: LINK_PREVIEWS
	refused allow.Refused       // the senders a DM was refused from, logged once each
	http    *http.Client
	backoff time.Duration // the first wait after a failed poll; a test's shorter
	typing  time.Duration // how often Typing is renewed; Telegram's lasts 5s

	self     atomic.Value // string: the bot's user ID
	username atomic.Value // string: its @username, without the @
	name     atomic.Value // string: its first name
	known    chan struct{}
	once     sync.Once
	watch    atomic.Bool                             // the core has an event hook
	commands atomic.Pointer[[]feature.Command]       // the commands features registered, for Telegram's "/" menu
	pass     atomic.Pointer[func(feature.Chat) bool] // Watch.Passed: whether a DM holds a DM pass; nil: none

	mu      sync.Mutex
	people  map[string]string            // user ID to name, as last seen
	handles map[string]string            // user ID to username, as last seen, for those who have one
	chats   map[string]map[string]string // group ID to the IDs and names seen there
	groups  map[string]string            // group ID to title, for the groups the bot is in
	timers  map[string]time.Duration     // chat ID to its auto-delete timer
	moved   map[string]string            // a group's old chat ID to its new one, after it became a supergroup
	topics  map[string]map[string]bool   // group ID to the topic chats seen in it
	left    map[string]bool              // groups the bot was removed from, so it no longer posts there
	sent    map[string]string            // "chat/message" to its topic chat ("group/topic", or "" outside one), for messages the bot sent lately
	sentQ   []string                     // sent's keys, oldest first
	admins  map[string]adminList         // group ID to its owner and administrators, kept 10 minutes
	dmOK    map[string]verdict           // user ID to whether they may DM the bot, kept 10 minutes
	forgot  uint64                       // counts forgetting admins or verdicts, so a lookup begun before isn't kept
	roster  map[string]knownGroup        // group ID to what is saved of it, for every group the bot knows it is in
	status  map[string]time.Time         // group ID to when the bot's own status there may be asked again; zero once asked

	statusSlots chan struct{}                   // the status checks under way, one each
	statusWG    sync.WaitGroup                  // the status checks under way
	runCtx      atomic.Pointer[context.Context] // Run's, which ends a status check at shutdown

	files fileids.IDs // the file IDs of the photos and videos uploaded lately, which send them again

	rosterDoc    *state.Doc     // telegram-groups.json, the roster
	rosterMu     sync.Mutex     // held while the roster is saved
	rosterQueued atomic.Bool    // a save of the roster is waiting to start
	rosterWG     sync.WaitGroup // the roster's saves under way

	test *config.Test // nil in production
}

// New makes the client its settings say: TELEGRAM_BOT_TOKEN, the bot's
// token from BotFather; TELEGRAM_DM_USERS, who may DM it, by default
// the owners and administrators of the groups it is in; and
// TELEGRAM_API_URL, a local Bot API server, by default Telegram's. In a
// group the bot answers anyone.
func New(test *config.Test) *Client {
	live := allow.Live(config.Env, "TELEGRAM_DM_USERS")
	dm := live()
	switch {
	case dm.None():
		log.Warnf("DMs are off: TELEGRAM_DM_USERS is none; the bot answers only in groups")
	case !dm.All && !dm.Admins && len(dm.IDs) == 0:
		log.Warnf("DMs are off: TELEGRAM_DM_USERS allows only mods, and Telegram has none; the bot answers only in groups")
	}
	c := newClient(config.Env("TELEGRAM_API_URL", "https://api.telegram.org"), config.Env("TELEGRAM_BOT_TOKEN", ""), config.StateDir(), dm, test)
	c.dm = live
	c.preview = config.LinkPreviews()
	return c
}

// newClient is a client of the API at base, keeping the groups it is in in
// stateDir ("" for the working directory).
func newClient(base, token, stateDir string, dm allow.Policy, test *config.Test) *Client {
	c := &Client{base: strings.TrimRight(base, "/"), token: token, refused: allow.Refused{Setting: "TELEGRAM_DM_USERS", L: log}, http: httpx.Client(8),
		backoff: time.Second, typing: 4 * time.Second, known: make(chan struct{}),
		people: map[string]string{}, handles: map[string]string{}, chats: map[string]map[string]string{}, groups: map[string]string{},
		timers: map[string]time.Duration{}, moved: map[string]string{}, topics: map[string]map[string]bool{}, left: map[string]bool{}, sent: map[string]string{},
		admins: map[string]adminList{}, dmOK: map[string]verdict{}, roster: map[string]knownGroup{}, status: map[string]time.Time{}, statusSlots: make(chan struct{}, maxStatusChecks), rosterDoc: rosterDoc(stateDir), test: test}
	c.dm = func() allow.Policy { return dm }
	c.loadRoster()
	return c
}

// scrub is err with the token taken out of its text: Go's URL errors
// quote the whole URL, which holds it.
func (c *Client) scrub(err error) error {
	if err == nil || c.token == "" || !strings.Contains(err.Error(), c.token) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), c.token, "<token>"))
}

// apiError is a refusal from the Bot API.
type apiError struct {
	Code       int
	Desc       string
	RetryAfter int   // seconds, for a 429
	MigrateTo  int64 // the chat's new ID, when a group became a supergroup
}

func (e *apiError) Error() string { return fmt.Sprintf("%d %s", e.Code, e.Desc) }

// call posts params as JSON to method and decodes the result into out.
func (c *Client) call(ctx context.Context, method string, params, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.post(ctx, method, "application/json", bytes.NewReader(body), out)
}

// upload posts fields and files, each as name to file name and bytes, as a
// multipart form to method.
func (c *Client) upload(ctx context.Context, method string, fields map[string]string, files map[string][]byte, out any) error {
	var b bytes.Buffer
	size := 4 << 10 // so a video isn't copied as the form grows
	for _, data := range files {
		size += len(data) + 512
	}
	b.Grow(size)
	w := multipart.NewWriter(&b)
	for k, v := range fields {
		w.WriteField(k, v)
	}
	for name, data := range files {
		ext := ".png" // pictures are sent as PNG; a voice message is MP3 or Ogg, a video MP4, a sticker WebP
		switch name {
		case "voice":
			e, _ := feature.AudioType(data)
			ext = "." + e
		case "video":
			ext = ".mp4"
		case "sticker":
			ext = ".webp"
		}
		fw, err := w.CreateFormFile(name, name+ext)
		if err != nil {
			return err
		}
		fw.Write(data)
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.post(ctx, method, w.FormDataContentType(), &b, out)
}

// errGarbled is an answer that can't be read, to a request that may have
// been done.
var errGarbled = errors.New("bad response")

func (c *Client) post(ctx context.Context, method, ctype string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/bot"+c.token+"/"+method, body)
	if err != nil {
		return c.scrub(err)
	}
	req.Header.Set("Content-Type", ctype)
	resp, err := httpx.Do(c.http, req, c.scrub)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var r struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int   `json:"retry_after"`
			MigrateTo  int64 `json:"migrate_to_chat_id"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&r); err != nil {
		if resp.StatusCode >= 500 {
			return &apiError{Code: resp.StatusCode, Desc: "bad response"}
		}
		return fmt.Errorf("%s: %w (status %d)", method, errGarbled, resp.StatusCode)
	}
	if !r.OK {
		return &apiError{Code: r.ErrorCode, Desc: r.Description, RetryAfter: r.Parameters.RetryAfter, MigrateTo: r.Parameters.MigrateTo}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(r.Result, out); err != nil {
		return fmt.Errorf("%s: %w: malformed result", method, errGarbled)
	}
	return nil
}

// self is the bot's user ID, or "" until getMe answers.
func (c *Client) selfID() string { s, _ := c.self.Load().(string); return s }

// WaitID returns the bot's user ID, waiting for getMe, or "" if ctx ends
// first.
func (c *Client) WaitID(ctx context.Context) string {
	select {
	case <-c.known:
	case <-ctx.Done():
	}
	return c.selfID()
}

// Name is the network's name.
func (c *Client) Name() string { return "telegram" }

// DMLink is the link that opens the bot's chat, https://t.me/<username>,
// where a person who has never started the bot can start it, so it may
// DM them; "" until getMe has said its username.
func (c *Client) DMLink() string {
	if u := c.usernameOf(); u != "" {
		return "https://t.me/" + u
	}
	return ""
}

// BotName is the bot's first name, or "telegrambot" until known.
func (c *Client) BotName() string {
	if n, _ := c.name.Load().(string); n != "" {
		return n
	}
	return "telegrambot"
}

// Prompt is Telegram's line in the system prompt.
func (c *Client) Prompt() string {
	return "This is a Telegram chat. A message holds at most 4096 characters, so keep replies short and put the answer first."
}

// Watch says whether the core has an event hook, so updates only events
// would use are skipped without one. Its commands go unused: Telegram marks
// a command at the start of a message itself (bot_command).
func (c *Client) Watch(w bot.Watch) {
	c.watch.Store(w.Events)
	c.commands.Store(&w.Commands)
	if w.Passed != nil {
		c.pass.Store(&w.Passed)
	}
}

// Run learns who the bot is, then long-polls getUpdates and hands each
// update the core may act on to handle, on this goroutine, until ctx ends.
// A failed poll is retried with backoff, a 429 after the wait it names.
func (c *Client) Run(ctx context.Context, handle func(bot.Received)) {
	defer c.rosterWG.Wait() // the roster's last change is on disk
	defer c.statusWG.Wait()
	c.runCtx.Store(&ctx)
	backoff := c.backoff
	for ctx.Err() == nil && c.selfID() == "" {
		if err := c.hello(ctx); err != nil {
			log.Warnf("getMe failed: %v; retrying in %s", err, backoff)
			if !sleep(ctx, backoff) {
				return
			}
			backoff = min(2*backoff, 32*time.Second)
		}
	}
	backoff = c.backoff
	var offset, asked int64 // the next update wanted, and the offset last sent, which confirmed those before it
	defer func() {
		if offset > asked { // handled but unconfirmed: confirm them, or a restart gets them again
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := c.call(cctx, "getUpdates", map[string]any{"offset": offset, "timeout": 0, "limit": 1}, nil); err != nil {
				log.Warnf("confirming the last updates failed: %v", err)
			}
		}
	}()
	for ctx.Err() == nil {
		ups, err := c.poll(ctx, offset)
		if err == nil {
			asked = offset // a poll that failed may not have reached Telegram
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			wait := backoff
			var ae *apiError
			if errors.As(err, &ae) && ae.RetryAfter > 0 {
				wait = time.Duration(ae.RetryAfter) * time.Second
			} else {
				backoff = min(2*backoff, 32*time.Second)
			}
			log.Warnf("getUpdates failed: %v; retrying in %s", err, wait)
			if !sleep(ctx, wait) {
				return
			}
			continue
		}
		backoff = c.backoff
		for _, u := range ups {
			offset = max(offset, u.UpdateID+1)
			func() {
				defer log.Recover("reading an update")
				for _, r := range c.events(u) {
					handle(r)
				}
			}()
			if c.test != nil && c.test.Handled != nil {
				c.test.Handled()
			}
		}
	}
}

// hello asks getMe who the bot is, and drops any webhook, which would make
// getUpdates fail. While anyone may add the bot to a group, it warns so.
func (c *Client) hello(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var me struct {
		ID        int64  `json:"id"`
		FirstName string `json:"first_name"`
		Username  string `json:"username"`
		CanJoin   bool   `json:"can_join_groups"`
	}
	if err := c.call(ctx, "getMe", struct{}{}, &me); err != nil {
		return err
	}
	if err := c.call(ctx, "deleteWebhook", map[string]bool{"drop_pending_updates": false}, nil); err != nil {
		return err
	}
	c.name.Store(me.FirstName)
	c.username.Store(me.Username)
	c.self.Store(strconv.FormatInt(me.ID, 10))
	c.once.Do(func() { close(c.known) })
	log.Noticef("connected as @%s", me.Username)
	c.logRoster()
	if me.CanJoin {
		log.Warnf("anyone can add the bot to a group, where they become an admin and so may DM it and schedule posts there; turn off Allow Groups with BotFather's /setjoingroups (switch it on briefly to add the bot to a group yourself)")
	}
	c.publishCommands(ctx)
	return nil
}

// menuCommand is a name Telegram's command menu takes: lowercase letters,
// digits and underscores, up to 32.
var menuCommand = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

// publishCommands lists the commands features registered in Telegram's "/"
// menu, each with what it is about, or its own name for a command with no
// label, but for a hidden one, another name of a listed command; a name Telegram doesn't take is left out, as are any past its 100.
// A failure is only logged: the commands still work when typed.
func (c *Client) publishCommands(ctx context.Context) {
	cmds := c.commands.Load()
	if cmds == nil {
		return
	}
	var menu []map[string]string
	for _, cmd := range *cmds {
		if !cmd.Hidden && menuCommand.MatchString(cmd.Name) && len(menu) < 100 {
			menu = append(menu, map[string]string{"command": cmd.Name, "description": txt.Clamp(cmp.Or(cmd.About, cmd.Name), 256)})
		}
	}
	if menu == nil {
		menu = []map[string]string{}
	}
	if err := c.call(ctx, "setMyCommands", map[string]any{"commands": menu}, nil); err != nil {
		log.Warnf("setMyCommands failed: %v", err)
	}
}

// poll is one getUpdates.
func (c *Client) poll(ctx context.Context, offset int64) ([]update, error) {
	ctx, cancel := context.WithTimeout(ctx, pollWait+20*time.Second)
	defer cancel()
	kinds := []string{"message", "edited_message", "my_chat_member", "callback_query"}
	if c.watch.Load() {
		kinds = append(kinds, "message_reaction", "chat_member")
	}
	var ups []update
	err := c.call(ctx, "getUpdates", map[string]any{"offset": offset, "timeout": int(pollWait.Seconds()), "allowed_updates": kinds}, &ups)
	return ups, err
}

// blips is how long after each try a send that never got to Telegram is made
// again, for a connection that dropped. One that got there and wasn't
// answered may have gone, so it isn't made again here: an addon's outbox
// tries that a few times. Tests shorten it.
var blips = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

// uploadBlips is how many of blips an upload is given: it may have taken
// long already, and be one the connection never lasts for.
const uploadBlips = 1

// Up reports whether Telegram answers the bot now.
func (c *Client) Up(ctx context.Context) bool {
	err := c.call(ctx, "getMe", struct{}{}, nil)
	return err == nil || !unanswered(err)
}

// kind is what err says of a request: Telegram refused it, or answered it in
// a way that can't be read; it wasn't reached, or said to wait; or it didn't
// answer, or failed itself (feature.Failure).
func kind(err error) feature.Failure {
	if ae, ok := errors.AsType[*apiError](err); ok && (ae.RetryAfter > 0 || ae.Code == http.StatusTooManyRequests) {
		return feature.Down
	}
	if httpx.NoConn(err) {
		return feature.Down
	}
	if unanswered(err) {
		return feature.Unsure
	}
	return feature.Refused
}

// unanswered reports whether err is Telegram not answering, or failing
// itself, rather than refusing what was asked.
func unanswered(err error) bool {
	ae, ok := errors.AsType[*apiError](err)
	return err != nil && !errors.Is(err, errGarbled) && (!ok || ae.Code >= 500)
}

// sending is retrying for what the bot sends, made again after blips'
// waits too while it doesn't get to Telegram, if they end before ctx does.
func (c *Client) sending(ctx context.Context, from string, move func(chatID string), send func() error) error {
	return c.sendingAgain(ctx, blips, from, move, send)
}

// uploading is sending for an upload, made again fewer times (uploadBlips).
func (c *Client) uploading(ctx context.Context, from string, move func(chatID string), send func() error) error {
	return c.sendingAgain(ctx, blips[:min(len(blips), uploadBlips)], from, move, send)
}

func (c *Client) sendingAgain(ctx context.Context, waits []time.Duration, from string, move func(chatID string), send func() error) error {
	return c.retrying(ctx, from, move, func() error {
		err := send()
		for _, wait := range waits {
			if !httpx.Unsent(err) || !fits(ctx, wait) || !sleep(ctx, wait) {
				break
			}
			err = send()
		}
		return err
	})
}

// retrying runs a send, again after a 429's wait if it ends before ctx
// does, and again at a group's new ID if it became a supergroup, at most
// three times in all. move is given the new chat ID. A group that refuses
// it because the bot is no longer in it is dropped from the roster.
func (c *Client) retrying(ctx context.Context, from string, move func(chatID string), send func() error) error {
	var err error
	cur := from // the chat sent to, at its new ID once it moved
	for range 3 {
		var ae *apiError
		if err = send(); !errors.As(err, &ae) {
			return err
		}
		switch {
		case ae.MigrateTo != 0:
			to := strconv.FormatInt(ae.MigrateTo, 10)
			c.mu.Lock()
			c.moved[from] = to
			changed := c.moveRoster(cur, to)
			c.mu.Unlock()
			if changed {
				c.saveRoster()
			}
			move(to)
			cur = to
		case ae.RetryAfter > 0:
			wait := time.Duration(ae.RetryAfter) * time.Second
			if !fits(ctx, wait) {
				return err
			}
			if !sleep(ctx, wait) {
				return err
			}
		default:
			if notIn(ae) {
				c.dropGroup(cur)
			}
			return err
		}
	}
	return err
}

// notIn reports whether a refusal says the bot is no longer in the chat.
func notIn(ae *apiError) bool {
	return ae.Code == 403 && (strings.Contains(ae.Desc, "bot was kicked") || strings.Contains(ae.Desc, "bot is not a member"))
}

// fits reports whether a wait of d ends before ctx does.
func fits(ctx context.Context, d time.Duration) bool {
	end, ok := ctx.Deadline()
	return !ok || time.Until(end) >= d
}

// sleep waits d, and reports false if ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
