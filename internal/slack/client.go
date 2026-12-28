// Package slack is a chat network for the bot: a native client for Slack's
// Web API and Socket Mode, which pushes events over a WebSocket the bot
// opens, so it needs no public address. It turns what it receives into
// messages for the core, and sends replies as Slack's blocks. Only the main
// package uses it.
package slack

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
	"github.com/robdevops/signalbot/internal/kit/txt"
	"github.com/robdevops/signalbot/internal/kit/ws"
)

// prefix starts every chat and user ID the client hands the core, so a bot
// also on another network knows Slack's chats by their shape.
const prefix = "slack:"

// Client is a Slack client, by Socket Mode.
type Client struct {
	base     string // the Web API's base URL, such as https://slack.com/api
	token    string // the bot token, xoxb-…; never logged: scrub every error
	appToken string // the app-level token, xapp-…, for Socket Mode; never logged
	stateDir string // where the app manifest is written
	previews bool   // links in its messages unfurled: LINK_PREVIEWS
	http     *http.Client
	backoff  time.Duration // the first wait after a failed connection; a test's shorter
	slow     time.Duration // the wait after Slack refuses a token
	settle   time.Duration // the wait for Slack to process an uploaded picture

	self   atomic.Value // string: the bot's user ID, without the prefix
	handle atomic.Value // string: its @name
	name   atomic.Value // string: its display name
	named  atomic.Bool  // users.info gave the display name, not auth.test's @name
	naming atomic.Bool  // a users.info call for it is under way
	known  chan struct{}
	once   sync.Once
	hellos atomic.Int64 // Socket Mode connections made
	team   atomic.Value // [2]string: the bot's workspace and any Enterprise Grid org, as auth.test says
	app    atomic.Value // string: the bot's app ID, as users.info says for the bot

	dm       func() allow.Policy // SLACK_DM_USERS: who may DM the bot
	refused  allow.Refused       // DMs SLACK_DM_USERS refuses, warned of once per sender
	verdicts verdicts            // whether people are workspace admins, as users.info lately said

	watch    atomic.Bool                             // the core has an event hook
	commands atomic.Pointer[[]bot.Command]           // the commands features registered, for the app manifest
	pass     atomic.Pointer[func(feature.Chat) bool] // Watch.Passed: whether a DM holds a DM pass; nil: none

	files fileids.IDs // the file IDs of the pictures uploaded lately for image blocks

	mu      sync.Mutex
	people  map[string]string          // user ID to display name, as last seen
	handles map[string]string          // user ID to username, as last seen
	asking  map[string]bool            // user IDs whose names are being fetched
	ims     map[string]string          // user ID to the DM channel with the bot
	imUser  map[string]string          // a DM channel to its user
	chans   map[string]map[string]bool // channel ID to the user IDs seen there
	left    map[string]bool            // channels the bot was removed from, so it no longer posts there
	sent    map[string]bool            // "channel/ts" for messages the bot sent lately
	sentQ   []string                   // sent's keys, oldest first
	thread  map[string]string          // "channel/ts" to its thread's ts, for messages in threads the bot sent or read lately
	threadQ []string                   // thread's keys, oldest first
	blocks  map[string][]any           // "channel/ts" to the blocks the bot last put in it, but buttons
	blockQ  []string                   // blocks' keys, oldest first

	roster      roster    // channels' members, cached for Delivered
	wsNames     names     // the workspace's names, cached for Delivered
	scopeWarn   sync.Once // Groups' missing scopes are logged once
	membersWarn sync.Once // Delivered's missing scopes are logged once

	test *config.Test // nil in production
}

// Check reports a setting the Slack client can't start without:
// SLACK_APP_TOKEN, with SLACK_BOT_TOKEN set.
func Check() error {
	bt, app := config.Env("SLACK_BOT_TOKEN", ""), config.Env("SLACK_APP_TOKEN", "")
	switch {
	case !strings.HasPrefix(bt, "xoxb-"):
		return errors.New("SLACK_BOT_TOKEN is not a bot token: copy the Bot User OAuth Token, xoxb-…, from api.slack.com/apps → your app → OAuth & Permissions")
	case app == "":
		return errors.New("SLACK_APP_TOKEN is not set: the bot reaches Slack by Socket Mode, which needs an app-level token, xapp-…, with connections:write, from api.slack.com/apps → your app → Basic Information → App-Level Tokens")
	case !strings.HasPrefix(app, "xapp-"):
		return errors.New("SLACK_APP_TOKEN is not an app-level token: it starts xapp-; make one with connections:write at api.slack.com/apps → your app → Basic Information → App-Level Tokens")
	}
	return nil
}

// New makes the client its settings say: SLACK_BOT_TOKEN, the bot's token;
// SLACK_APP_TOKEN, the app-level token Socket Mode needs; SLACK_API_URL,
// by default Slack's; and SLACK_DM_USERS, who may DM the bot, by
// default the workspace's owners and admins. The bot answers anyone in
// any channel it is in: the workspace's settings decide who can reach it.
func New(test *config.Test) *Client {
	dm := allow.Live(config.Env, "SLACK_DM_USERS")
	if dm().None() {
		log.Warnf("DMs are off: SLACK_DM_USERS is none; the bot answers only in channels")
	}
	c := newClient(config.Env("SLACK_API_URL", "https://slack.com/api"), config.Env("SLACK_BOT_TOKEN", ""), config.Env("SLACK_APP_TOKEN", ""), config.StateDir(), dm(), test)
	c.dm = dm
	c.previews = config.LinkPreviews()
	return c
}

func newClient(base, token, appToken, stateDir string, dm allow.Policy, test *config.Test) *Client {
	c := &Client{base: strings.TrimRight(base, "/"), token: token, appToken: appToken, stateDir: stateDir, http: httpx.Client(8),
		backoff: time.Second, slow: 10 * time.Minute, settle: 2 * time.Second, known: make(chan struct{}),
		people: map[string]string{}, handles: map[string]string{}, asking: map[string]bool{}, ims: map[string]string{}, imUser: map[string]string{},
		chans: map[string]map[string]bool{}, left: map[string]bool{}, sent: map[string]bool{}, thread: map[string]string{}, blocks: map[string][]any{}, test: test,
		refused: allow.Refused{Setting: "SLACK_DM_USERS", L: log}}
	c.dm = func() allow.Policy { return dm }
	return c
}

// scrub is err with the tokens taken out of its text.
func (c *Client) scrub(err error) error {
	if err == nil {
		return nil
	}
	s := err.Error()
	for _, t := range []string{c.token, c.appToken} {
		if t != "" {
			s = strings.ReplaceAll(s, t, "<token>")
		}
	}
	if s == err.Error() {
		return err
	}
	return errors.New(s)
}

// apiError is a refusal from the Web API.
type apiError struct {
	Method     string
	Code       string // Slack's error, such as "invalid_auth"
	RetryAfter int    // seconds, for a 429
	Status     int    // the HTTP status, if known
}

func (e *apiError) Error() string { return fmt.Sprintf("%s: %s", e.Method, e.Code) }

// code is err's Slack error, or "".
func code(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

// refusedToken reports whether err is Slack refusing a token for good.
func refusedToken(err error) bool {
	switch code(err) {
	case "invalid_auth", "not_authed", "account_inactive", "token_revoked", "token_expired", "not_allowed_token_type":
		return true
	}
	return false
}

// errAnswered is an answer that can't be read, to a request that was done.
var errAnswered = errors.New("malformed result")

// kind is what err says of a request: Slack refused it, or answered it in a
// way that can't be read; it wasn't reached, or said to wait; or it didn't answer, or failed
// itself, which it says with an error of its own or a 5xx
// (feature.Failure).
func kind(err error) feature.Failure {
	ae, ok := errors.AsType[*apiError](err)
	if err == nil || !ok && errors.Is(err, errAnswered) {
		return feature.Refused
	}
	if httpx.NoConn(err) {
		return feature.Down
	}
	if !ok || ae.Status >= 500 {
		return feature.Unsure
	}
	switch ae.Code {
	case "ratelimited":
		return feature.Down
	case "internal_error", "fatal_error", "service_unavailable", "request_timeout", "team_added_to_org":
		return feature.Unsure
	}
	return feature.Refused
}

// Up reports whether Slack answers the bot now.
func (c *Client) Up(ctx context.Context) bool {
	err := c.form(ctx, "auth.test", c.token, nil, nil)
	return kind(err) != feature.Unsure && !httpx.NoConn(err)
}

// call posts params as JSON to method with the bot token, and decodes the
// response into out.
func (c *Client) call(ctx context.Context, method string, params, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.post(ctx, method, c.token, "application/json; charset=utf-8", body, out)
}

// form posts vals as a form to method, for the methods that take no JSON,
// with token.
func (c *Client) form(ctx context.Context, method, token string, vals url.Values, out any) error {
	return c.post(ctx, method, token, "application/x-www-form-urlencoded", []byte(vals.Encode()), out)
}

// post makes one Web API call, again after a 429's wait if it ends before
// ctx does, at most three times in all.
func (c *Client) post(ctx context.Context, method, token, ctype string, body []byte, out any) error {
	var err error
	for range 3 {
		var ae *apiError
		if err = c.postOnce(ctx, method, token, ctype, body, out); !errors.As(err, &ae) || ae.RetryAfter == 0 {
			return err
		}
		wait := time.Duration(ae.RetryAfter) * time.Second
		if d, ok := ctx.Deadline(); ok && time.Until(d) < wait || !sleep(ctx, wait) {
			return err
		}
	}
	return err
}

func (c *Client) postOnce(ctx context.Context, method, token, ctype string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/"+method, bytes.NewReader(body))
	if err != nil {
		return c.scrub(err)
	}
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpx.Do(c.http, req, c.scrub)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		n, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return &apiError{Method: method, Code: "ratelimited", RetryAfter: max(n, 1)}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return c.scrub(err)
	}
	var r struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return fmt.Errorf("%s: bad response (status %d)", method, resp.StatusCode)
	}
	if !r.OK {
		return &apiError{Method: method, Code: txt.Clamp(r.Error, 80), Status: resp.StatusCode}
	}
	if out != nil && json.Unmarshal(data, out) != nil {
		return fmt.Errorf("%s: %w", method, errAnswered)
	}
	return nil
}

// teamOf is the bot's workspace and Enterprise Grid org, as auth.test
// said, or "" for either it didn't; known is false until it has answered.
func (c *Client) teamOf() (team, enterprise string, known bool) {
	t, known := c.team.Load().([2]string)
	return t[0], t[1], known
}

// selfID is the bot's user ID, without the prefix, or "" until auth.test
// answers.
func (c *Client) selfID() string { s, _ := c.self.Load().(string); return s }

// WaitID returns the bot's user ID, waiting for auth.test, or "" if ctx
// ends first.
func (c *Client) WaitID(ctx context.Context) string {
	select {
	case <-c.known:
	case <-ctx.Done():
	}
	if s := c.selfID(); s != "" {
		return prefix + s
	}
	return ""
}

// Name is the network's name.
func (c *Client) Name() string { return "slack" }

// DMLink is the link that opens the bot's DM, its App Home's Messages
// tab, https://slack.com/app_redirect?app=<app ID>&team=<workspace ID>;
// "" until auth.test and users.info have said both.
func (c *Client) DMLink() string {
	team, _, _ := c.teamOf()
	app, _ := c.app.Load().(string)
	if team == "" || app == "" {
		return ""
	}
	return "https://slack.com/app_redirect?" + url.Values{"app": {app}, "team": {team}}.Encode()
}

// BotName is the bot's display name, or "signalbot" until known.
func (c *Client) BotName() string {
	n, _ := c.name.Load().(string)
	return cmp.Or(n, "signalbot")
}

func (c *Client) handleOf() string { h, _ := c.handle.Load().(string); return h }

// Prompt is Slack's line in the system prompt.
func (c *Client) Prompt() string {
	return "This is a Slack chat. Keep replies short and put the answer first; Slack shows bold, italic, code and links, but no headings or tables."
}

// styles are the text styles Slack's mrkdwn shows: no spoilers.
var styles = []string{feature.StyleBold, feature.StyleItalic, feature.StyleStrike, feature.StyleMono}

// Caps is what Slack shows: buttons, pictures an edit can replace, and
// text an edit replaces in place.
func (c *Client) Caps() feature.Caps {
	return feature.Caps{Buttons: true, MaxButtons: maxButtons, ButtonRows: maxButtonRows, EditMedia: true, Edit: true, Caption: maxSection, Pin: true, Styles: styles, Video: feature.MaxVideo, Pictures: maxPictures}
}

// Owns reports whether chat is a Slack chat, by its prefix.
func (c *Client) Owns(chat feature.Chat) bool {
	if chat.GroupID != "" {
		return strings.HasPrefix(chat.GroupID, prefix)
	}
	return strings.HasPrefix(chat.User, prefix)
}

// Watch says whether the core has an event hook, so reactions and member
// changes are skipped without one, and which commands features registered,
// for the app manifest's slash commands, written once the bot knows its
// name.
func (c *Client) Watch(w bot.Watch) {
	c.watch.Store(w.Events)
	c.commands.Store(&w.Commands)
	if w.Passed != nil {
		c.pass.Store(&w.Passed)
	}
}

// Run learns who the bot is, lists the channels it is in that are shared
// with other organisations (auditChannels, alongside), then holds a Socket
// Mode connection open and hands each event the core may act on to handle,
// on this goroutine, until ctx ends. A dropped connection is opened again
// with backoff, from 1s to 32s; one Slack asks to close is opened again at
// once. A token Slack
// refuses is logged naming its setting, and tried again only every 10
// minutes.
func (c *Client) Run(ctx context.Context, handle func(bot.Received)) {
	backoff := c.backoff
	for ctx.Err() == nil && c.selfID() == "" {
		err := c.hello(ctx)
		if err == nil {
			break
		}
		wait := backoff
		if refusedToken(err) {
			wait = c.slow
			log.Errorf("refused SLACK_BOT_TOKEN (%s): set it to the Bot User OAuth Token, xoxb-…, from api.slack.com/apps → your app → OAuth & Permissions; trying again in %s", code(err), wait)
		} else {
			backoff = min(2*backoff, 32*time.Second)
			log.Warnf("auth.test failed: %v; retrying in %s", err, wait)
		}
		if !sleep(ctx, wait) {
			return
		}
	}
	c.writeManifest()
	var audit sync.WaitGroup
	defer audit.Wait()
	end := c.test.Begin()
	audit.Go(func() { defer end(); c.auditChannels(ctx) })
	backoff = c.backoff
	for ctx.Err() == nil {
		hello, planned, err := c.connect(ctx, handle)
		if ctx.Err() != nil {
			return
		}
		if hello {
			backoff = c.backoff
		}
		if planned {
			log.Debugf("reconnecting, as asked")
			continue
		}
		wait := backoff
		if refusedToken(err) {
			wait = c.slow
			log.Errorf("refused SLACK_APP_TOKEN (%s): set it to an app-level token, xapp-…, with connections:write, from api.slack.com/apps → your app → Basic Information, and turn on Socket Mode; trying again in %s", code(err), wait)
		} else {
			backoff = min(2*backoff, 32*time.Second)
			log.Warnf("connection lost: %v; reconnecting in %s", err, wait)
		}
		if !sleep(ctx, wait) {
			return
		}
	}
}

// hello asks auth.test who the bot is, and users.info for its display
// name; if that fails, its @name stands in until a later Socket Mode hello
// asks again.
func (c *Client) hello(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var me struct {
		UserID       string `json:"user_id"`
		User         string `json:"user"`
		TeamID       string `json:"team_id"`
		EnterpriseID string `json:"enterprise_id"`
	}
	if err := c.form(ctx, "auth.test", c.token, nil, &me); err != nil {
		return err
	}
	if me.UserID == "" {
		return errors.New("auth.test: no user ID: is SLACK_BOT_TOKEN a bot token?")
	}
	name := me.User
	c.team.Store([2]string{me.TeamID, me.EnterpriseID})
	u, err := c.userInfo(ctx, me.UserID)
	if err != nil {
		log.Debugf("users.info for the bot failed: %v", err)
	} else {
		if u.name != "" {
			name = u.name
		}
		c.noteApp(u.app)
	}
	c.handle.Store(me.User)
	c.name.Store(name)
	c.named.Store(err == nil)
	c.self.Store(me.UserID)
	c.once.Do(func() { close(c.known) })
	return nil
}

// rename asks users.info again for the bot's display name, after it failed
// at the start, and writes the app manifest with it. One runs at a time.
func (c *Client) rename(ctx context.Context) {
	if c.named.Load() || !c.naming.CompareAndSwap(false, true) {
		return
	}
	defer c.naming.Store(false)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	u, err := c.userInfo(ctx, c.selfID())
	if err != nil {
		log.Debugf("users.info for the bot failed: %v", err)
		return
	}
	if u.name != "" {
		c.name.Store(u.name)
	}
	c.noteApp(u.app)
	c.named.Store(true)
	c.writeManifest()
}

// noteApp keeps app, the bot's app ID as users.info said, for DMLink, if
// it looks like one.
func (c *Client) noteApp(app string) {
	if appID.MatchString(app) {
		c.app.Store(app)
	}
}

// envelope is one Socket Mode message.
type envelope struct {
	Type       string          `json:"type"`
	EnvelopeID string          `json:"envelope_id"`
	Payload    json.RawMessage `json:"payload"`
	Reason     string          `json:"reason"` // a disconnect's
}

// connect opens a Socket Mode connection and reads it until it fails or
// Slack asks to close it (planned), acknowledging every envelope at once,
// before it is handled, as Slack wants within 3 seconds. hello says Slack
// greeted the connection.
func (c *Client) connect(ctx context.Context, handle func(bot.Received)) (hello, planned bool, err error) {
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	var open struct {
		URL string `json:"url"`
	}
	err = c.form(octx, "apps.connections.open", c.appToken, nil, &open)
	if err == nil {
		var conn *ws.Conn
		if conn, err = ws.Dial(octx, c.http, open.URL, nil, 4<<20); err == nil {
			cancel()
			defer conn.Close(1000, "")
			return c.read(ctx, conn, handle)
		}
		err = c.scrub(dialError(err))
	}
	cancel()
	return false, false, err
}

// dialError is a failed dial's err without the URL, which holds a ticket
// for the connection.
func dialError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("socket: %s: %w", ue.Op, ue.Err)
	}
	return err
}

// read reads conn until it fails or Slack asks to close it.
func (c *Client) read(ctx context.Context, conn *ws.Conn, handle func(bot.Received)) (hello, planned bool, err error) {
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return hello, false, c.scrub(err)
		}
		var env envelope
		if json.Unmarshal(data, &env) != nil {
			continue
		}
		if env.EnvelopeID != "" {
			ack, _ := json.Marshal(map[string]string{"envelope_id": env.EnvelopeID})
			if err := conn.Write(ctx, true, ack); err != nil {
				return hello, false, c.scrub(err)
			}
		}
		switch env.Type {
		case "hello":
			hello = true
			if c.hellos.Add(1) == 1 {
				log.Noticef("connected as @%s", c.handleOf())
			} else {
				log.Debugf("connected again")
			}
			if !c.named.Load() {
				go c.rename(ctx)
			}
		case "disconnect":
			return hello, true, nil
		default:
			func() {
				defer recoverEvent()
				for _, r := range c.events(env) {
					handle(r)
				}
			}()
		}
		if c.test != nil && c.test.Handled != nil {
			c.test.Handled()
		}
	}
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

// log is Slack's log: its every line starts "Slack: ".
var log = logx.For("slack")

// recoverEvent is deferred where an event is read, as logx.Recover is, but
// logs in the network's log: that reading one failed, never what it held.
func recoverEvent() {
	if recover() != nil {
		log.Errorf("internal error while reading an event; dropped")
	}
}
