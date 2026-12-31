// Package signal is the bot's chat network: a signal-cli client that turns
// what it receives into messages for the core, and sends replies, with the
// names it knows and mentions. Only the main package uses it.
package signal

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robdevops/signalbot/internal/bot"
	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/allow"
	"github.com/robdevops/signalbot/internal/kit/img"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/state"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

// log is the network's log: its every line starts with "Signal: ".
var log = logx.For("signal")

// maxLine caps one JSON-RPC frame from signal-cli, whose bodies, mentions
// and quotes the sender controls: room for a getAttachment result, the
// largest image the bot fetches in base64, and more. A longer frame is
// skipped, and the request it answers fails.
var maxLine = base64.StdEncoding.EncodedLen(img.MaxReceived) + 1<<20

// frameID finds a frame's ID at its end, where signal-cli writes it.
var frameID = regexp.MustCompile(`"id"\s*:\s*(\d+)\s*}\s*$`)

// writeTimeout bounds one request's write, so a stalled socket can't hold
// up every sender.
const writeTimeout = 10 * time.Second

type rpcMsg struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"` // of a send, {"response": results}
	} `json:"error"`
	Envelope *envelope `json:"envelope"` // in a receive's params
	Account  string    `json:"account"`  // in a receive's params: the account it came to
	tooLong  bool      // the response was skipped, being over maxLine
}

// results are how a send went for each recipient.
type results struct {
	Results []struct {
		Type string `json:"type"` // such as SUCCESS or NETWORK_FAILURE
	} `json:"results"`
}

// away reports whether a send that reached nobody was one Signal couldn't
// be reached for, or told to wait, for some.
func (r results) away() bool {
	away := false
	for _, res := range r.Results {
		switch res.Type {
		case "SUCCESS":
			return false
		case "NETWORK_FAILURE", "RATE_LIMIT_FAILURE":
			away = true
		}
	}
	return away
}

// Client is a JSON-RPC client for a signal-cli daemon socket.
type Client struct {
	addr         string
	account      string              // SIGNAL_ACCOUNT: the number or ACI every request names, or "" for signal-cli's only one
	dm           func() allow.Policy // who may DM the bot (SIGNAL_DM_USERS)
	groupIDs     func() groupSet     // the groups the bot answers in now (SIGNAL_GROUP_IDS)
	grouped      string              // the SIGNAL_GROUP_IDS regroup last saw
	ignored      ignored             // the unlisted groups a message was ignored in, logged once each
	refused      allow.Refused       // the senders a DM was refused from, logged once each
	report       atomic.Bool         // the groups the bot is in are yet to be logged this run
	verdicts     verdicts            // whether a DM's sender is a group admin, lately asked
	typingEvery  time.Duration
	writeTimeout time.Duration // writeTimeout; a test's shorter
	backoff      time.Duration // the first wait before reconnecting; a test's shorter
	nextID       atomic.Int64
	awayAt       atomic.Int64 // when a send last failed as Signal couldn't be reached, in Unix ns (Up)
	mu           sync.Mutex   // guards conn and pending, never held over a write
	wmu          sync.Mutex   // serialises writes
	conn         net.Conn
	pending      map[string]chan *rpcMsg
	id           atomic.Value  // string: the account's ACI, else its number
	known        chan struct{} // closed once id is set
	knownOnce    sync.Once
	closed       atomic.Bool // Run has returned
	names        names
	recent       recent                                  // attachments of recent messages, for replies to them
	members      members                                 // each group's members, to tell who joined and left
	commands     atomic.Pointer[map[string]bool]         // the commands features registered (Watch)
	pass         atomic.Pointer[func(feature.Chat) bool] // Watch.Passed: whether a DM holds a DM pass; nil: none
	stickers     stickers                                // the sticker packs the bot sends from
	test         *config.Test                            // nil in production
}

// New makes the client its settings say: SIGNALCLI_SOCKET, host:port
// (signal-cli's daemon --tcp on this host by default) or a unix socket path,
// SIGNAL_DM_USERS, who may DM the bot: by default a group's admins, and
// SIGNAL_GROUP_IDS, the groups it answers in: by default any, and
// SIGNAL_ACCOUNT, the number or ACI the bot uses when signal-cli serves several.
func New(test *config.Test) *Client {
	addr := config.Env("SIGNALCLI_SOCKET", "127.0.0.1:7583")
	c := newClient(addr, allow.Policy{}, test)
	c.dm = allow.Live(config.Env, "SIGNAL_DM_USERS")
	if c.dm().None() {
		log.Warnf("DMs are off: SIGNAL_DM_USERS is none; the bot answers only in groups")
	}
	c.account = strings.TrimSpace(config.Env("SIGNAL_ACCOUNT", ""))
	c.groupIDs = func() groupSet { return parseGroups(config.Env("SIGNAL_GROUP_IDS", "")) }
	c.grouped = config.Env("SIGNAL_GROUP_IDS", "")
	c.stickers.open(state.Open(state.Dir(config.Env("STATE_DIRECTORY", "")), state.SignalStickers))
	c.report.Store(true) // once connected, the groups it is in
	switch {
	case c.groupIDs().all: // once connected, it warns, with the line to set
	case len(c.groupIDs().ids) == 0:
		log.Warnf("groups are off: SIGNAL_GROUP_IDS is none; the bot answers only in DMs")
	default:
		log.Noticef("groups: answering in %d listed in SIGNAL_GROUP_IDS, and ignoring any other", len(c.groupIDs().ids))
	}
	return c
}

// newClient is New with its settings given.
func newClient(addr string, dm allow.Policy, test *config.Test) *Client {
	c := &Client{addr: addr, typingEvery: 10 * time.Second, writeTimeout: writeTimeout, backoff: time.Second, pending: map[string]chan *rpcMsg{},
		known: make(chan struct{}), refused: allow.Refused{Setting: "SIGNAL_DM_USERS", L: log}, test: test}
	c.dm = func() allow.Policy { return dm }
	c.groupIDs = func() groupSet { return groupSet{all: true} }
	c.members.c = c
	c.names.byID, c.names.numbers, c.names.minRefresh = map[string]rankedName{}, map[string]string{}, 15*time.Second
	if test != nil && test.ReloadGap > 0 {
		c.names.minRefresh = test.ReloadGap
	}
	return c
}

// self is the bot's account ID, or "" until signal-cli says.
func (c *Client) self() string {
	id, _ := c.id.Load().(string)
	return id
}

// WaitID returns the bot's account ID, waiting for signal-cli to say, or ""
// if ctx ends first.
func (c *Client) WaitID(ctx context.Context) string {
	select {
	case <-c.known:
	case <-ctx.Done():
	}
	return c.self()
}

// network picks unix for anything that looks like a path ("/run/x",
// "run/x", "./x", or an abstract "@x") and tcp for host:port.
func (c *Client) network() string {
	if _, _, err := net.SplitHostPort(c.addr); err == nil && !strings.ContainsRune(c.addr, '/') && !strings.HasPrefix(c.addr, "@") {
		return "tcp"
	}
	return "unix"
}

// Run connects, learns the bot's own account ID, and calls handle on this
// goroutine for every message received that the core may act on. It
// reconnects with backoff until ctx ends. handle must not block.
func (c *Client) Run(ctx context.Context, handle func(bot.Received)) {
	defer c.closed.Store(true)
	backoff := c.backoff
	for ctx.Err() == nil {
		conn, err := net.DialTimeout(c.network(), c.addr, 10*time.Second)
		if err != nil {
			log.Warnf("signal-cli connect failed: %v; retrying in %s", err, backoff)
		} else {
			began := time.Now()
			c.serve(ctx, conn, handle)
			// Only a connection that held resets it, so one that dies at once can't spin.
			if time.Since(began) > time.Minute {
				backoff = c.backoff
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 32*time.Second)
	}
}

func (c *Client) serve(ctx context.Context, conn net.Conn, handle func(bot.Received)) {
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
	log.Noticef("connected to signal-cli at %s", c.addr)

	defer context.AfterFunc(ctx, func() { conn.Close() })()
	go func() {
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		id, err := c.listAccounts(rctx)
		if err != nil {
			log.Errorf("listAccounts failed: %v", err)
			conn.Close()
			return
		}
		c.id.Store(id)
		c.knownOnce.Do(func() { close(c.known) })
		log.Noticef("connected as %s", id)
		c.refreshSoon() // names, on every (re)connect
		mctx, mcancel := context.WithTimeout(ctx, 15*time.Second)
		defer mcancel()
		c.members.start(mctx, handle) // so the first group update can be told apart
		c.reportGroups(ctx)
	}()

	err := readFrames(conn, maxLine, func(line []byte) { c.dispatch(line, handle) }, c.skipped)
	if err != nil && !errors.Is(err, io.EOF) && ctx.Err() == nil {
		log.Warnf("signal-cli read failed: %v; reconnecting", err)
	}
	conn.Close()
	c.mu.Lock()
	for _, ch := range c.pending {
		close(ch)
	}
	c.conn, c.pending = nil, map[string]chan *rpcMsg{}
	c.mu.Unlock()
}

// readFrames calls frame with each line r holds, without its newline, and
// skipped with the last bytes of each line longer than max, which it
// skips, until r fails. frame's line is reused after it returns.
func readFrames(r io.Reader, max int, frame func([]byte), skipped func(tail []byte)) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var line, tail []byte
	skipping := false
	for {
		chunk, err := br.ReadSlice('\n')
		if err != nil && err != bufio.ErrBufferFull {
			return err
		}
		if !skipping && len(line)+len(chunk) > max+1 { // +1: the newline
			skipping, line = true, nil
		}
		if skipping {
			tail = last(append(tail, last(chunk, 256)...), 256)
		} else {
			line = append(line, chunk...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if skipping {
			skipped(tail)
			skipping, tail = false, tail[:0]
		} else {
			frame(bytes.TrimSuffix(line, []byte("\n")))
			line = line[:0]
			if cap(line) > 1<<20 {
				line = nil // don't hold on to a big image's frame
			}
		}
	}
}

// last is b's last n bytes, or b if shorter.
func last(b []byte, n int) []byte { return b[max(0, len(b)-n):] }

// skipped fails the request a frame over maxLine answers, if its ID is
// found in tail, the frame's end.
func (c *Client) skipped(tail []byte) {
	log.Warnf("signal-cli sent a frame over %d MiB, skipped", maxLine>>20)
	m := frameID.FindSubmatch(tail)
	if m == nil {
		return
	}
	c.mu.Lock()
	ch := c.pending[string(m[1])]
	delete(c.pending, string(m[1]))
	c.mu.Unlock()
	if ch != nil {
		ch <- &rpcMsg{tooLong: true}
	}
}

func (c *Client) dispatch(line []byte, handle func(bot.Received)) {
	defer log.Recover("reading a message")
	var m rpcMsg
	if err := json.Unmarshal(line, &m); err != nil {
		log.Warnf("bad JSON from signal-cli (%d bytes), ignored", len(line)) // not err: it can quote the frame
		return
	}
	switch {
	case m.Method == "" && len(m.ID) > 0 && string(m.ID) != "null":
		c.mu.Lock()
		ch := c.pending[string(m.ID)]
		delete(c.pending, string(m.ID))
		c.mu.Unlock()
		if ch != nil {
			ch <- &m
		} else {
			unmatched(&m)
		}
	case m.Method == "receive":
		var p rpcMsg
		if json.Unmarshal(m.Params, &p) != nil || p.Envelope == nil {
			return
		}
		if c.account != "" && p.Account != "" && !strings.EqualFold(p.Account, c.account) {
			return // another bot's: signal-cli serves several accounts
		}
		if r, ok := c.event(p.Envelope); ok {
			handle(r)
		}
		if c.test != nil && c.test.Handled != nil {
			c.test.Handled()
		}
	}
}

// unmatched logs the outcome of a fire-and-forget request: sendTyping or
// sendReaction.
func unmatched(m *rpcMsg) {
	if m.Error != nil {
		log.Errorf("signal-cli request %s failed: %s", m.ID, txt.Clamp(m.Error.Message, 200))
		return
	}
	var r results
	if json.Unmarshal(m.Result, &r) != nil {
		return
	}
	for _, res := range r.Results {
		if res.Type != "" && res.Type != "SUCCESS" {
			log.Warnf("signal-cli request %s not delivered: %s", m.ID, txt.SafeName(res.Type))
		}
	}
}

// write sends one JSON-RPC request. A write that fails or stalls closes the
// connection, so that Run reconnects.
func (c *Client) write(id int64, method string, params any) error {
	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if c.account != "" && method != "listAccounts" {
		params = WithAccount(params, c.account)
	}
	if params != nil {
		req["params"] = params
	}
	b, _ := json.Marshal(req) // plain values, which always encode
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return errNotConnected
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	conn.SetWriteDeadline(time.Now().Add(c.writeTimeout + time.Duration(len(b)>>20)*time.Second)) // a video is tens of MiB
	_, err := conn.Write(append(b, '\n'))
	if err != nil {
		conn.Close()
	}
	return err
}

// errNotConnected is a request never sent.
var errNotConnected = errors.New("not connected")

// refusal is signal-cli's error in answer to a request.
type refusal struct {
	code    int
	message string
	away    bool // Signal couldn't be reached, or said to wait
	conn    bool // away, as a connection failed: maybe only an upload's, which goes elsewhere
}

func (r *refusal) Error() string { return fmt.Sprintf("rpc error %d: %s", r.code, r.message) }

// signal-cli's codes for a request that failed on the way to Signal, for one
// Signal's rate limit refused, and for one that failed in a way of its own,
// which is what a send that couldn't reach Signal gives, the Java exception's
// name in its message (ioFailure). A send that reached Signal's server but
// no recipient is a user error, with each one's result (results).
const (
	ioError       = -3
	rateLimited   = -5
	internalError = -32603
)

// ioFailure is an internal error's message where the connection failed,
// rather than something in the request, such as an attachment it can't read.
var ioFailure = regexp.MustCompile(`(?i)\((IOException|\w*Timeout\w*|UnknownHost\w*|UnresolvedAddress\w*|Connect\w*|NoRouteToHost\w*|Socket\w*|SSL\w*|PushNetwork\w*|EOF\w*|InterruptedIO\w*)\)|timed? ?out|unable to resolve host|connection (reset|refused|closed)|network is unreachable`)

// refused is signal-cli's error in answer to a request.
func refused(m *rpcMsg) *refusal {
	e := m.Error
	var data struct {
		Response results `json:"response"`
	}
	_ = json.Unmarshal(e.Data, &data) // other errors' data may be anything
	conn := e.Code == ioError ||
		e.Code == internalError && !strings.Contains(e.Message, "AttachmentInvalid") && ioFailure.MatchString(e.Message)
	return &refusal{e.Code, txt.Clamp(e.Message, 200), conn || e.Code == rateLimited || data.Response.away(), conn}
}

// unreadable is an answer that can't be read, to a request that was
// probably done.
type unreadable string

func (e unreadable) Error() string { return string(e) }

// kind is what err says of a request: signal-cli refused it, or answered it
// in a way that can't be read; it never got it, or Signal wasn't reached or
// said to wait; or signal-cli didn't answer (feature.Failure).
func kind(err error) feature.Failure {
	r, ok := errors.AsType[*refusal](err)
	_, answered := errors.AsType[unreadable](err)
	switch {
	case err == nil, ok && !r.away, answered:
		return feature.Refused
	case ok, errors.Is(err, errNotConnected):
		return feature.Down
	}
	return feature.Unsure
}

// awayFor is how long after a send that couldn't reach Signal it counts as
// down: long enough for who made it to ask.
const awayFor = 5 * time.Second

// Up reports whether signal-cli answers now, and no send has just failed to
// reach Signal: signal-cli answers without it, so only a send tells.
func (c *Client) Up(ctx context.Context) bool {
	if time.Since(time.Unix(0, c.awayAt.Load())) < awayFor {
		return false
	}
	var out json.RawMessage
	return kind(c.call(ctx, "listAccounts", nil, &out)) == feature.Refused
}

// call sends a request and decodes its result into out.
func (c *Client) call(ctx context.Context, method string, params, out any) error {
	id := c.nextID.Add(1)
	key := strconv.FormatInt(id, 10)
	ch := make(chan *rpcMsg, 1)
	c.mu.Lock()
	c.pending[key] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, key); c.mu.Unlock() }()
	if err := c.write(id, method, params); err != nil {
		return err
	}
	select {
	case resp, ok := <-ch:
		if !ok {
			return errors.New("connection closed")
		}
		if resp.tooLong {
			return unreadable(method + " result too large")
		}
		if resp.Error != nil {
			return refused(resp)
		}
		if json.Unmarshal(resp.Result, out) != nil {
			return unreadable("malformed " + method + " result") // not the error: it can quote the result
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// listAccounts returns the account's ACI, else its number: SIGNAL_ACCOUNT's,
// or the first signal-cli lists.
func (c *Client) listAccounts(ctx context.Context) (string, error) {
	var accts []struct {
		Number string `json:"number"`
		ACI    string `json:"aci"`
	}
	if err := c.call(ctx, "listAccounts", nil, &accts); err != nil {
		return "", err
	}
	if c.account != "" {
		for _, a := range accts {
			if a.Number == c.account || strings.EqualFold(a.ACI, c.account) {
				return cmp.Or(a.ACI, a.Number), nil
			}
		}
		return "", errors.New("SIGNAL_ACCOUNT isn't an account signal-cli has registered")
	}
	if len(accts) == 0 || cmp.Or(accts[0].ACI, accts[0].Number) == "" {
		return "", errors.New("no account registered")
	}
	return cmp.Or(accts[0].ACI, accts[0].Number), nil
}

// WithAccount is params with "account" added, which signal-cli needs on every
// request when its daemon serves several accounts. params is nil, a map, or a
// struct that encodes as a JSON object; a map is copied, not changed.
func WithAccount(params any, account string) any {
	out := map[string]any{}
	switch p := params.(type) {
	case nil:
	case map[string]any:
		maps.Copy(out, p)
	default:
		b, _ := json.Marshal(p)
		_ = json.Unmarshal(b, &out)
	}
	out["account"] = strings.ToLower(account)
	return out
}

// Media fetches msg.Media[i] from signal-cli, waiting at most 15s: an image
// by its attachment ID and chat, or a sticker's image (WebP, or APNG if
// animated), which signal-cli downloads with the packs it receives. The
// bot never reads signal-cli's data directory itself.
func (c *Client) Media(ctx context.Context, msg feature.Message, i int) ([]byte, error) {
	if i < 0 || i >= len(msg.Media) {
		return nil, errors.New("no such media")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	m := msg.Media[i]
	if strings.HasPrefix(m.ID, sentPrefix) {
		if data, ok := c.recent.sent(msg.Chat.Key(), m.ID); ok {
			return data, nil
		}
		return nil, errors.New("the picture is no longer held")
	}
	var r struct {
		Data []byte `json:"data"` // base64, decoded as it is read: one copy fewer of a big image
	}
	var err error
	switch {
	case m.Sticker:
		err = c.call(ctx, "getSticker", stickerOf(m.ID), &r) // {"packId", "stickerId"}
	case msg.Chat.GroupID != "":
		err = c.call(ctx, "getAttachment", map[string]any{"id": m.ID, "groupId": msg.Chat.GroupID}, &r)
	default:
		err = c.call(ctx, "getAttachment", map[string]any{"id": m.ID, "recipient": msg.Chat.User}, &r)
	}
	if err != nil {
		return nil, err
	}
	return r.Data, nil
}

// stickerLabel describes a sticker by its emoji and its pack's title, e.g.
// `: 🙂 from "Pack"`, or "" if signal-cli doesn't know the pack, waiting at
// most 10s. The pack's maker chose both, so they are made safe.
func (c *Client) stickerLabel(ctx context.Context, s sticker) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var packs []struct {
		PackID   string `json:"packId"`
		Title    string `json:"title"`
		Stickers []struct {
			ID    int    `json:"id"`
			Emoji string `json:"emoji"`
		} `json:"stickers"`
	}
	if c.call(ctx, "listStickerPacks", nil, &packs) != nil {
		return ""
	}
	for _, p := range packs {
		if p.PackID != s.PackID {
			continue
		}
		label := ""
		for _, st := range p.Stickers {
			if e := txt.Clamp(txt.SafeName(st.Emoji), 8); st.ID == s.StickerID && e != "" {
				label = ": " + e
			}
		}
		if t := txt.SafeName(p.Title); t != "" {
			label += " from " + strconv.Quote(t)
		}
		return label
	}
	return ""
}

// group is a group the bot is in, with its members by ACI, number or both.
type group struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	IsMember bool     `json:"isMember"`
	Members  []member `json:"members"`
	Admins   []member `json:"admins"`
}

type member struct {
	UUID   string `json:"uuid"`
	Number string `json:"number"`
}

// groups lists the groups the bot shares with user (an ACI or a number),
// of those it answers in (SIGNAL_GROUP_IDS).
func (c *Client) groups(ctx context.Context, user string) ([]group, error) {
	var gs []group
	if err := c.call(ctx, "listGroups", nil, &gs); err != nil {
		return nil, err
	}
	ids := c.groupIDs()
	return slices.DeleteFunc(gs, func(g group) bool {
		return !g.IsMember || g.ID == "" || !ids.has(g.ID) || !slices.ContainsFunc(g.Members, func(m member) bool { return is(user, m.UUID, m.Number) })
	}), nil
}

// Groups lists the groups the bot shares with user (an ACI or a number),
// of those it answers in (SIGNAL_GROUP_IDS), with Admin if user is one
// of its admins; Signal groups have no mods.
func (c *Client) Groups(ctx context.Context, user string, _ ...string) ([]feature.Group, error) {
	gs, err := c.groups(ctx, user)
	var out []feature.Group
	for _, g := range gs {
		admin := slices.ContainsFunc(g.Admins, func(m member) bool { return is(user, m.UUID, m.Number) })
		out = append(out, feature.Group{ID: g.ID, Name: txt.SafeName(g.Name), Admin: admin})
	}
	return out, err
}
