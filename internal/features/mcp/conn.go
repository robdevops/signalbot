package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/robdevops/signalbot/internal/kit/logx"
)

// conn is a connection to one MCP server.
type conn interface {
	call(ctx context.Context, method string, params any) (json.RawMessage, error)
	notify(ctx context.Context, method string, params any) error
}

// rpcError is a JSON-RPC error from an MCP server.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message) }

// A local server's call fails with errNotRunning while it is down, and
// errExited if it exits before answering.
var (
	errNotRunning = errors.New("not running")
	errExited     = errors.New("server exited")
)

// rpcMsg is a JSON-RPC message. Its ID is a number or a string: the bot's
// own requests use numbers, and a server's may use either.
type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// hasID reports whether m has an ID: a request or a response.
func (m rpcMsg) hasID() bool { return len(m.ID) > 0 && string(m.ID) != "null" }

// number is m's ID as one of the bot's own, if it is a number.
func (m rpcMsg) number() (int64, bool) {
	var id int64
	return id, json.Unmarshal(m.ID, &id) == nil
}

// idOf is the bot's own request ID n, as a message carries it.
func idOf(n int64) json.RawMessage { return json.RawMessage(strconv.FormatInt(n, 10)) }

// --- stdio --------------------------------------------------------------

// stdioConn runs a local MCP server and talks to it over stdin and stdout,
// one JSON message per line.
type stdioConn struct {
	name    string
	bot     botInfo // what initialize tells the server
	cfg     server
	redact  func(string) string              // scrubs names and IDs from its output before it is logged
	prefix  string                           // an addon's: it gets the bot's variables that start with this, and its stderr is only counted
	state   string                           // an addon's default <prefix>STATE_DIR; "" for none
	updated chan struct{}                    // an addon's: marked, without waiting, when it says a resource was updated
	ready   func(context.Context, handshake) // an addon's: called each time it has started again and initialized
	exited  func()                           // an addon's: called each time it has exited, before it is started again

	nextID  atomic.Int64
	mu      sync.Mutex // guards stdin, pending, done, stop, life, serve, serving and the stderr counts
	stdin   *stdin     // nil while no process runs
	pending map[int64]chan rpcMsg
	done    chan struct{}   // closed when the current process exits
	stop    func()          // stops the current process, as the end of life does
	life    context.Context // what start was given: the server's whole run

	serve   requestFunc // an addon's: answers its sampling requests; nil refuses them
	serving *served     // the server's request being answered, if any

	errLines, errBytes int       // an addon's stderr, since it was last logged
	errLogged          time.Time // when it was

	logMu      sync.Mutex
	logStart   time.Time // when the current minute of its notifications/message began
	logged     int       // its notifications/message logged in that minute
	logDropped int       // and left out, over maxLogLines
}

const (
	// maxLine caps a line from a server, beside a video an addon's may
	// hold (lineLimit); a longer one gets it restarted.
	maxLine = 4 << 20
	// maxStderrLine caps what is logged of a line on a server's stderr,
	// and of its notifications/message.
	maxStderrLine = 4 << 10
	// maxLogLines caps a server's notifications/message logged in
	// logWindow; the rest are counted, and the count logged once.
	maxLogLines = 20
	logWindow   = time.Minute
	// stopWait is how long a server has to exit after its stdin closes,
	// and again after SIGTERM, before SIGKILL.
	stopWait = 2 * time.Second
)

// start starts the server, in a process group of its own, stopped when ctx
// ends or c.stop is called: its stdin is closed, then the group gets
// SIGTERM, then SIGKILL. The group is killed when the server exits, so what
// it started stops too.
func (c *stdioConn) start(ctx context.Context) error {
	cmd := exec.Command(c.cfg.Command, c.cfg.Args...)
	// Its whole environment: PATH, HOME and its configured env, or an
	// addon's prefixed variables, never the bot's own, which hold the API
	// key.
	if c.prefix != "" {
		cmd.Env = addonEnv(c.prefix, c.state)
	} else {
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
		for k, v := range c.cfg.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	setGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	// Its own pipes, not exec's, so Wait never closes them under a read:
	// they end when every process writing to them has.
	outR, outW, err := os.Pipe()
	if err != nil {
		return err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		return err
	}
	cmd.Stdout, cmd.Stderr = outW, errW
	err = cmd.Start()
	outW.Close()
	errW.Close()
	if err != nil {
		outR.Close()
		errR.Close()
		return err
	}
	done, exited := make(chan struct{}), make(chan struct{})
	run, stop := context.WithCancel(ctx) // this process's
	c.mu.Lock()
	c.stdin, c.pending, c.done, c.stop, c.life = newStdin(run), map[int64]chan rpcMsg{}, done, stop, ctx
	go c.stdin.send(c.name, stdin, stop)
	c.mu.Unlock()

	go c.readStderr(errR)
	go func() {
		cmd.Wait()
		signalGroup(cmd.Process, syscall.SIGKILL) // anything it left running
		close(exited)
	}()
	go func() {
		defer stop()
		select {
		case <-exited:
			return
		case <-run.Done():
		}
		stdin.Close()
		for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
			select {
			case <-exited:
				return
			case <-time.After(stopWait):
				signalGroup(cmd.Process, sig)
			}
		}
	}()
	go func() {
		if limit := c.lineLimit(); readLines(outR, limit, c.dispatch) == bufio.ErrTooLong {
			logx.Warnf("MCP server %s wrote a line over %d MiB, so it is stopped and restarted", c.name, limit>>20)
			signalGroup(cmd.Process, syscall.SIGKILL)
		}
		outR.Close()
		c.flushLog()
		<-exited
		c.mu.Lock()
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		c.stdin = nil
		if c.serving != nil { // nobody is left to answer; it keeps its place till its work ends
			c.serving.cancel()
		}
		c.mu.Unlock()
		close(done)
	}()
	return nil
}

// halt stops the current process, if one was ever started.
func (c *stdioConn) halt() {
	c.mu.Lock()
	stop := c.stop
	c.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// stdin is one process's standard input. One goroutine writes to it (send),
// so lines are never mixed, and a caller that gives up on a full pipe leaves
// no part of a line behind, nor a goroutine.
type stdin struct {
	run   context.Context // ends when the process is stopped or exits
	lines chan []byte     // unbuffered: each is taken when the one before is written
	notes chan []byte     // cancels, which nobody waits for
	wait  time.Duration   // writeTimeout, as it was made
}

// maxNotes caps the cancels waiting for a server to read; past it they are
// left out, as MCP lets them be.
const maxNotes = 64

func newStdin(run context.Context) *stdin {
	return &stdin{run: run, lines: make(chan []byte), notes: make(chan []byte, maxNotes), wait: writeTimeout}
}

// writeTimeout is how long a server has to read a line before it is taken
// for hung; tests shorten it.
var writeTimeout = callTimeout

// send writes the lines to w, each whole, until the process ends. A server
// that doesn't read one within writeTimeout, or can't be written to, is stopped
// with stop, which closes w and so ends the write: part of a line may be
// written, so nothing could follow it.
func (in *stdin) send(name string, w io.Writer, stop func()) {
	for {
		var line []byte
		select {
		case <-in.run.Done():
			return
		case line = <-in.lines:
		case line = <-in.notes:
		}
		hung := time.AfterFunc(in.wait, func() {
			logx.Warnf("MCP server %s didn't read what it was sent for %s, so it is stopped", name, in.wait)
			stop()
		})
		_, err := w.Write(line)
		hung.Stop()
		if err != nil {
			stop()
			return
		}
	}
}

// lineLimit is the longest line the server may write: maxLine, and for an
// addon whose posts may have a video, one in base64 with it, and a gallery.
func (c *stdioConn) lineLimit() int {
	n := maxLine + base64.StdEncoding.EncodedLen(c.bot.video)
	if c.bot.pictures > 0 {
		n += base64.StdEncoding.EncodedLen(maxGalleryBytes)
	}
	return n
}

// readLines calls each with every line of r, valid until it returns, until
// r ends, or with bufio.ErrTooLong at one longer than limit. A long line's
// memory isn't kept for the next, as a bufio.Scanner's is.
func readLines(r io.Reader, limit int, each func(line []byte)) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var line []byte // a line longer than br holds, so far
	for {
		piece, err := br.ReadSlice('\n')
		if len(line)+len(piece) > limit {
			return bufio.ErrTooLong
		}
		switch {
		case err == bufio.ErrBufferFull:
			line = append(line, piece...)
			continue
		case line != nil:
			piece = append(line, piece...)
			line = nil
		}
		if len(piece) > 0 {
			each(bytes.TrimSuffix(piece, []byte("\n")))
		}
		if err != nil {
			return err
		}
	}
}

// readStderr reads the server's stderr in pieces, so no line is too long
// for it. A plain server's lines are logged at debug, scrubbed and cut; an
// addon's are only counted, since it may write what it was sent, and what
// was counted since the last count logged is logged once it exits.
func (c *stdioConn) readStderr(r io.ReadCloser) {
	defer r.Close()
	br := bufio.NewReaderSize(r, maxStderrLine)
	var line []byte
	for {
		piece, more, err := br.ReadLine()
		if err != nil {
			if c.prefix != "" {
				c.flushStderr()
			}
			return
		}
		if c.prefix != "" {
			c.countStderr(len(piece), !more)
			continue
		}
		line = append(line, piece[:min(len(piece), maxStderrLine-len(line))]...)
		if !more {
			logx.Debugf("MCP server %s: %s", c.name, c.redact(string(line)))
			line = line[:0]
		}
	}
}

// countStderr counts n bytes of an addon's stderr, and a line if end, and
// logs the counts at most once a minute.
func (c *stdioConn) countStderr(n int, end bool) {
	c.mu.Lock()
	c.errBytes += n
	if end {
		c.errLines++
	}
	lines, bytes := c.errLines, c.errBytes
	due := lines > 0 && time.Since(c.errLogged) >= time.Minute
	if due {
		c.errLines, c.errBytes, c.errLogged = 0, 0, time.Now()
	}
	c.mu.Unlock()
	if due {
		c.logStderr(lines, bytes)
	}
}

// flushStderr logs what was counted of an addon's stderr since the count
// was last logged, if anything.
func (c *stdioConn) flushStderr() {
	c.mu.Lock()
	lines, bytes := c.errLines, c.errBytes
	pending := lines > 0 || bytes > 0
	if pending {
		c.errLines, c.errBytes, c.errLogged = 0, 0, time.Now()
	}
	c.mu.Unlock()
	if pending {
		c.logStderr(max(lines, 1), bytes) // a last line without a line break is still a line
	}
}

// logStderr logs a count of an addon's stderr.
func (c *stdioConn) logStderr(lines, bytes int) {
	unit := "lines"
	if lines == 1 {
		unit = "line"
	}
	logx.Infof("addon %s wrote %d %s (%d bytes) to stderr", c.name, lines, unit, bytes)
}

// restartDelay is the first wait before restarting a local server that
// exited, doubling to 32s while it keeps failing; tests shorten it.
var restartDelay = time.Second

// initTimeout is how long a restarted server has to initialize; tests
// shorten it.
var initTimeout = callTimeout

// supervise restarts the server whenever it exits, until ctx ends, and
// calls ready, if set, each time one has initialized. One that doesn't
// initialize, such as one that hangs, is stopped, and so restarted too.
func (c *stdioConn) supervise(ctx context.Context) {
	backoff := restartDelay
	for {
		c.mu.Lock()
		done := c.done
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			<-done
			return
		case <-done:
		}
		if c.exited != nil {
			c.exited()
		}
		logx.Warnf("MCP server %s exited; restarting in %s", c.name, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 32*time.Second)
		if err := c.start(ctx); err != nil {
			logx.Warnf("MCP server %s failed to start: %s", c.name, describe(err, c.prefix != ""))
			continue // c.done is still the exited process's, so it retries
		}
		ictx, cancel := context.WithTimeout(ctx, initTimeout)
		hs, err := initialize(ictx, c, c.bot)
		cancel()
		if err != nil {
			logx.Warnf("MCP server %s failed to initialize, so it is stopped: %s", c.name, describe(err, c.prefix != ""))
			c.halt()
			continue // once it has exited
		}
		backoff = restartDelay
		if c.ready != nil {
			c.ready(ctx, hs)
		}
	}
}

func (c *stdioConn) dispatch(line []byte) {
	var m rpcMsg
	if json.Unmarshal(line, &m) != nil {
		logx.Warnf("bad JSON from MCP server %s (%d bytes), ignored", c.name, len(line))
		return
	}
	switch {
	case m.hasID() && m.Method != "":
		// A request from the server: answer pings and, for an addon that
		// may, sampling; refuse the rest.
		switch {
		case m.Method == "ping":
			c.write(context.Background(), rpcMsg{JSONRPC: "2.0", ID: m.ID, Result: json.RawMessage(`{}`)})
		case m.Method == "sampling/createMessage" && c.request(m.ID, line):
		default:
			c.write(context.Background(), rpcMsg{JSONRPC: "2.0", ID: m.ID, Error: &rpcError{Code: -32601, Message: "method not supported"}})
		}
	case m.hasID():
		id, ok := m.number()
		if !ok {
			return // not an answer to the bot's
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	case m.Method == "notifications/cancelled":
		var p struct {
			Params struct {
				RequestID json.RawMessage `json:"requestId"`
			} `json:"params"`
		}
		json.Unmarshal(line, &p)
		c.mu.Lock()
		if s := c.serving; s != nil && bytes.Equal(bytes.TrimSpace(p.Params.RequestID), s.id) {
			// The work it started may run on (a model call is finished and
			// charged), so the request keeps its place until that ends: the
			// addon's next waits, so it has one in flight at a time.
			s.cancel()
		}
		c.mu.Unlock()
	case m.Method == "notifications/message":
		c.logMessage(line)
	case m.Method == "notifications/resources/updated" && c.updated != nil:
		// Any resource: the spec lets it be one under the one subscribed.
		select {
		case c.updated <- struct{}{}:
		default:
		}
	}
}

// requestFunc answers a server's request, given its params: a result, or
// an error to send back. Its ctx ends when the server cancels the request,
// or exits.
type requestFunc func(ctx context.Context, params json.RawMessage) (any, *rpcError)

// served is a server's request being answered.
type served struct {
	id     json.RawMessage
	cancel context.CancelFunc
}

// serveRequests has fn answer the server's sampling requests from now on.
func (c *stdioConn) serveRequests(fn requestFunc) {
	c.mu.Lock()
	c.serve = fn
	c.mu.Unlock()
}

// request answers the server's request id, whose whole message is line,
// with c.serve, on a goroutine of its own, so the reader never waits on
// it, and reports whether it was taken. One is answered at a time: while
// one is, even one cancelled or whose process exited, until fn returns,
// another gets an error at once. The answer goes to the process
// that asked, and is dropped if it has exited.
func (c *stdioConn) request(id json.RawMessage, line []byte) bool {
	var m struct {
		Params json.RawMessage `json:"params"`
	}
	json.Unmarshal(line, &m)
	c.mu.Lock()
	fn, life, proc := c.serve, c.life, c.done
	if fn == nil || life == nil {
		c.mu.Unlock()
		return false
	}
	if c.serving != nil {
		c.mu.Unlock()
		c.write(life, rpcMsg{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32000, Message: "busy: one request at a time"}})
		return true
	}
	ctx, cancel := context.WithCancel(life)
	s := &served{id: bytes.TrimSpace(id), cancel: cancel}
	c.serving = s
	c.mu.Unlock()
	go func() {
		defer cancel()
		res, rerr := fn(ctx, m.Params)
		reply := rpcMsg{JSONRPC: "2.0", ID: id, Error: rerr}
		if rerr == nil {
			data, err := json.Marshal(res)
			if err != nil {
				reply.Error = &rpcError{Code: -32603, Message: "internal error"}
			} else {
				reply.Result = data
			}
		}
		c.mu.Lock()
		if c.serving == s {
			c.serving = nil
		}
		same := c.done == proc
		c.mu.Unlock()
		if same && ctx.Err() == nil { // a cancelled request gets no answer, as MCP says
			c.write(ctx, reply)
		}
	}()
	return true
}

// write hands m to the process's stdin, once the lines before it are
// written. It waits for that until ctx ends or the process does.
func (c *stdioConn) write(ctx context.Context, m rpcMsg) error {
	line, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.mu.Lock()
	in := c.stdin
	c.mu.Unlock()
	if in == nil {
		return errNotRunning
	}
	select {
	case in.lines <- append(line, '\n'):
		return nil
	case <-in.run.Done():
		return errNotRunning
	case <-ctx.Done():
		return ctx.Err()
	}
}

// cancel tells the server the bot no longer waits for its request id. It
// never blocks: one that can't be told now isn't.
func (c *stdioConn) cancel(id int64) {
	line, err := json.Marshal(rpcMsg{JSONRPC: "2.0", Method: "notifications/cancelled", Params: cancelled{RequestID: id}})
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil || c.stdin == nil {
		return
	}
	select {
	case c.stdin.notes <- append(line, '\n'):
	default:
	}
}

func (c *stdioConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan rpcMsg, 1)
	c.mu.Lock()
	if c.stdin == nil {
		c.mu.Unlock()
		return nil, errNotRunning
	}
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	if err := c.write(ctx, rpcMsg{JSONRPC: "2.0", ID: idOf(id), Method: method, Params: params}); err != nil {
		return nil, err
	}
	select {
	case m, ok := <-ch:
		if !ok {
			return nil, errExited
		}
		if m.Error != nil {
			return nil, m.Error
		}
		return m.Result, nil
	case <-ctx.Done():
		if method != "initialize" { // which MCP says is never cancelled
			c.cancel(id)
		}
		return nil, ctx.Err()
	}
}

// cancelled is notifications/cancelled's params: the server may stop work
// on a request whose answer the bot no longer waits for.
type cancelled struct {
	RequestID int64 `json:"requestId"`
}

func (c *stdioConn) notify(ctx context.Context, method string, params any) error {
	return c.write(ctx, rpcMsg{JSONRPC: "2.0", Method: method, Params: params})
}

// --- Streamable HTTP ------------------------------------------------------

// httpConn talks to a remote MCP server: each message is a POST, answered
// with JSON or a stream of server-sent events.
type httpConn struct {
	url     string
	bot     botInfo // what initialize tells the server
	headers map[string]string
	client  *http.Client

	nextID  atomic.Int64
	mu      sync.Mutex
	session string // Mcp-Session-Id, once initialized
	ready   bool   // initialized: send MCP-Protocol-Version
}

var errSessionExpired = errors.New("session expired")

func (c *httpConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	res, err := c.roundTrip(ctx, method, params)
	if errors.Is(err, errSessionExpired) && method != "initialize" {
		// The server forgot the session: start a new one, once.
		c.mu.Lock()
		c.session, c.ready = "", false
		c.mu.Unlock()
		if _, err := initialize(ctx, c, c.bot); err != nil {
			return nil, err
		}
		res, err = c.roundTrip(ctx, method, params)
	}
	return res, err
}

func (c *httpConn) roundTrip(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	resp, err := c.post(ctx, rpcMsg{JSONRPC: "2.0", ID: idOf(id), Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if method == "initialize" && resp.StatusCode == http.StatusOK {
		c.mu.Lock()
		c.session, c.ready = resp.Header.Get("Mcp-Session-Id"), true
		c.mu.Unlock()
	}
	var m *rpcMsg
	body := io.LimitReader(resp.Body, 4<<20)
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		m, err = readSSE(body, id)
	} else {
		m = &rpcMsg{}
		err = json.NewDecoder(body).Decode(m)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: malformed reply", method)
	}
	if m.Error != nil {
		return nil, m.Error
	}
	return m.Result, nil
}

func (c *httpConn) notify(ctx context.Context, method string, params any) error {
	resp, err := c.post(ctx, rpcMsg{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// post sends one message and returns a successful response.
func (c *httpConn) post(ctx context.Context, m rpcMsg) (*http.Response, error) {
	data, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	c.mu.Lock()
	if c.session != "" {
		req.Header.Set("Mcp-Session-Id", c.session)
	}
	if c.ready {
		req.Header.Set("MCP-Protocol-Version", protocol)
	}
	session := c.session
	c.mu.Unlock()
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusNotFound && session != "":
		resp.Body.Close()
		return nil, errSessionExpired
	case resp.StatusCode/100 != 2:
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

// readSSE reads server-sent events until the response to request id.
func readSSE(r io.Reader, id int64) (*rpcMsg, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var data strings.Builder
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n') // lines of one event join with newlines
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		case line == "" && data.Len() > 0:
			var m rpcMsg
			if json.Unmarshal([]byte(data.String()), &m) == nil && answers(m, id) {
				return &m, nil
			}
			data.Reset()
		}
	}
	if data.Len() > 0 {
		var m rpcMsg
		if json.Unmarshal([]byte(data.String()), &m) == nil && answers(m, id) {
			return &m, nil
		}
	}
	return nil, errors.New("no response in event stream")
}

// answers reports whether m is the response to the bot's request id.
func answers(m rpcMsg, id int64) bool {
	n, ok := m.number()
	return m.Method == "" && ok && n == id
}

// logMessage logs a server's notifications/message, at its level: a line
// it chose to log, unlike its stderr, scrubbed, cut and on one line. At
// most maxLogLines a minute are logged; the rest are counted, and the
// count is logged with the next one logged, or when the server exits.
func (c *stdioConn) logMessage(line []byte) {
	if !c.mayLog(time.Now()) {
		return
	}
	var p struct {
		Params struct {
			Level string          `json:"level"`
			Data  json.RawMessage `json:"data"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &p) != nil {
		return
	}
	var text string
	if json.Unmarshal(p.Params.Data, &text) != nil {
		text = string(p.Params.Data)
	}
	text = c.redact(strings.Join(strings.Fields(text), " ")) // whole, so no cut splits a name it hides
	if len(text) > maxStderrLine {
		n := maxStderrLine
		for n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
		text = text[:n] + "…"
	}
	logf := logx.Infof
	switch p.Params.Level {
	case "debug":
		logf = logx.Debugf
	case "notice":
		logf = logx.Noticef
	case "warning":
		logf = logx.Warnf
	case "error", "critical", "alert", "emergency":
		logf = logx.Errorf
	}
	logf("MCP server %s: %s", c.name, text)
}

// mayLog says whether a notifications/message that came at now is logged:
// one of the first maxLogLines in its minute. It logs the count of those
// left out in the minute before, if any.
func (c *stdioConn) mayLog(now time.Time) bool {
	c.logMu.Lock()
	dropped := 0
	if now.Sub(c.logStart) >= logWindow {
		dropped, c.logStart, c.logged, c.logDropped = c.logDropped, now, 0, 0
	}
	ok := c.logged < maxLogLines
	if ok {
		c.logged++
	} else {
		c.logDropped++
	}
	c.logMu.Unlock()
	c.logLeftOut(dropped)
	return ok
}

// flushLog logs the count of notifications/message left out since the
// last count, if any, as the server exits.
func (c *stdioConn) flushLog() {
	c.logMu.Lock()
	dropped := c.logDropped
	c.logDropped = 0
	c.logMu.Unlock()
	c.logLeftOut(dropped)
}

// logLeftOut logs that n notifications/message were left out, if any.
func (c *stdioConn) logLeftOut(n int) {
	unit := "messages"
	if n == 1 {
		unit = "message"
	}
	if n > 0 {
		logx.Warnf("MCP server %s: %d log %s not logged, over %d a minute", c.name, n, unit, maxLogLines)
	}
}
