package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/feature/featuretest"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// reportAddon is buttonAddon allowed to post and watch, with its watch
// worker running until the test ends.
func reportAddon(t *testing.T, c *pressConn) (*addon, func() []map[string]any) {
	a, _ := buttonAddon(c, false)
	a.cfg.Post, a.cfg.Watch, a.cfg.watchMax = true, true, time.Hour
	a.posts = newLimiter(rateConfig{PerMinute: 60, Burst: 20})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.work(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	calls := func() []map[string]any {
		c.mu.Lock()
		defer c.mu.Unlock()
		return append([]map[string]any(nil), c.calls...)
	}
	return a, calls
}

// reported is a report call's arguments, and whether it had a _meta.
func reported(t *testing.T, call map[string]any) (ext.Report, bool) {
	t.Helper()
	if call["name"] != "press" {
		t.Fatalf("called %v", call["name"])
	}
	b, _ := json.Marshal(call["arguments"])
	var r ext.Report
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	_, meta := call["_meta"]
	return r, meta
}

// A post with a report is reported once: sent, or not sent and never
// tried again; a sent one's report may start a watch in the post's chat,
// a failed one's may not.
func TestPostReport(t *testing.T) {
	watching := ext.Result{Content: []ext.Content{}, Meta: &ext.ResultMeta{Watch: &ext.Watch{ID: "story", Until: time.Now().Add(time.Hour).Format(time.RFC3339), Tool: "cmd", Replies: true}}}
	res, _ := json.Marshal(watching)
	c := &pressConn{result: string(res)}
	a, calls := reportAddon(t, c)
	h := a.host.(interface{ Posts() []feature.Post })
	a.lease(inDM)
	dm := a.chatID(inDM)

	if why := a.apply(ext.Op{ID: "p1", Op: "post", Chat: dm, Text: "Chapter one.", Report: "press"}); why != "" {
		t.Fatal(why)
	}
	h.Posts()[0].OnSent([]int64{100}, false)
	eventually(t, "the report", func() bool { return len(calls()) == 1 })
	r, meta := reported(t, calls()[0])
	if r != (ext.Report{Op: "p1", Chat: dm, Sent: true}) || meta {
		t.Fatalf("report %+v, meta %v", r, meta)
	}
	eventually(t, "the watch", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return len(a.watches[inDM.Key()]) == 1 })
	c.mu.Lock()
	c.result = `{"content":[]}`
	c.mu.Unlock()
	if !a.claim(t.Context(), said(inDM, "alice-id", 1001, "Open the door.")).Done {
		t.Fatal("a DM message not taken by the report's watch")
	}
	eventually(t, "the watch's call", func() bool { return len(calls()) == 2 && calls()[1]["name"] == "cmd" })

	// Failed: reported once, never posted again, and its result's watch
	// ignored.
	a.unwatch(dm, "story")
	c.mu.Lock()
	c.result = string(res)
	c.mu.Unlock()
	if why := a.apply(ext.Op{ID: "p2", Op: "post", Chat: dm, Text: "Chapter one.", Report: "press"}); why != "" {
		t.Fatal(why)
	}
	h.Posts()[1].OnSent(nil, true)
	eventually(t, "the failed report", func() bool { return len(calls()) == 3 })
	if r, _ := reported(t, calls()[2]); r != (ext.Report{Op: "p2", Chat: dm, Reason: ext.ReportFailed}) {
		t.Fatalf("report %+v", r)
	}
	a.mu.Lock()
	failed := a.sending["p2"]
	a.mu.Unlock()
	if failed || a.apply(ext.Op{ID: "p2", Op: "post", Chat: dm, Text: "Chapter one.", Report: "press"}) != "" || len(h.Posts()) != 2 {
		t.Fatalf("tried again: failed %v, %d posts", failed, len(h.Posts()))
	}
	time.Sleep(50 * time.Millisecond)
	a.mu.Lock()
	n := len(a.watches[inDM.Key()])
	a.mu.Unlock()
	if n != 0 {
		t.Errorf("a failed report's watch was made")
	}

	// Refused: no lease on the chat, or empty. Neither is posted.
	if why := a.apply(ext.Op{ID: "p3", Op: "post", Chat: a.chatID(inB), Text: "Hi.", Report: "press"}); why != "for a chat without a lease" {
		t.Fatalf("without a lease: %q", why)
	}
	eventually(t, "the refused report", func() bool { return len(calls()) == 4 })
	if r, _ := reported(t, calls()[3]); r != (ext.Report{Op: "p3", Chat: a.chatID(inB), Reason: ext.ReportRefused}) {
		t.Fatalf("report %+v", r)
	}
	// A chat that isn't a pseudonym at all is left out of the report, as
	// the schema has it.
	if why := a.apply(ext.Op{ID: "p3b", Op: "post", Chat: "c_typo", Text: "Hi.", Report: "press"}); why != "for a chat without a lease" {
		t.Fatalf("a typo: %q", why)
	}
	eventually(t, "the typo's report", func() bool { return len(calls()) == 5 })
	if r, _ := reported(t, calls()[4]); r != (ext.Report{Op: "p3b", Reason: ext.ReportRefused}) {
		t.Fatalf("report %+v", r)
	}
	if why := a.apply(ext.Op{ID: "p4", Op: "post", Chat: dm, Text: " ", Report: "press"}); why != "empty posts" {
		t.Fatalf("empty: %q", why)
	}
	eventually(t, "the empty post's report", func() bool { return len(calls()) == 6 })
	if r, _ := reported(t, calls()[5]); r.Sent || r.Reason != ext.ReportRefused {
		t.Fatalf("report %+v", r)
	}

	// A report tool the model may call too, or unknown: dropped, with no
	// report.
	for _, tool := range []string{"both", "nope"} {
		if why := a.apply(ext.Op{ID: "p5" + tool, Op: "post", Chat: dm, Text: "Hi.", Report: tool}); !strings.Contains(why, "a report that isn't one of its tools for the bot alone") {
			t.Fatalf("%s: %q", tool, why)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if len(calls()) != 6 || len(h.Posts()) != 2 {
		t.Fatalf("%d calls, %d posts", len(calls()), len(h.Posts()))
	}
}

// A post with a report is never merged with another, before or after it.
func TestPostReportNotMerged(t *testing.T) {
	a, calls := reportAddon(t, &pressConn{result: `{"content":[]}`})
	h := a.host.(interface{ Posts() []feature.Post })
	a.lease(inA)
	chat := a.chatID(inA)
	for _, o := range []ext.Op{{ID: "q1", Text: "One."}, {ID: "q2", Text: "Two."}, {ID: "q3", Text: "Three.", Report: "press"}, {ID: "q4", Text: "Four."}} {
		o.Op, o.Chat = "post", chat
		if why := a.apply(o); why != "" {
			t.Fatal(why)
		}
	}
	for i, want := range []string{"One.", "Two.", "Three.", "Four."} {
		p := h.Posts()
		if len(p) != i+1 || p[i].Text != want {
			t.Fatalf("post %d: %+v", i, p)
		}
		p[i].OnSent([]int64{int64(100 + i)}, false)
	}
	eventually(t, "the report", func() bool { return len(calls()) == 1 })
	if r, _ := reported(t, calls()[0]); r.Op != "q3" || !r.Sent {
		t.Fatalf("report %+v", r)
	}
}

// A post with a report dropped as the bot stops isn't reported: it is
// posted again later, as any post, and reported then.
func TestPostReportStopping(t *testing.T) {
	a, calls := reportAddon(t, &pressConn{result: `{"content":[]}`})
	fh := a.host.(*featuretest.Host)
	a.lease(inDM)
	dm := a.chatID(inDM)
	if why := a.apply(ext.Op{ID: "p1", Op: "post", Chat: dm, Text: "Chapter one.", Report: "press"}); why != "" {
		t.Fatal(why)
	}
	fh.Closing = true
	fh.Posts()[0].OnSent(nil, true)
	time.Sleep(20 * time.Millisecond)
	s := a.state()
	if len(calls()) != 0 || !slices.Equal(s.Charged, []string{"p1"}) || slices.Contains(s.Applied, "p1") {
		t.Fatalf("reported while stopping: %d calls, state %+v", len(calls()), s)
	}
	fh.Closing = false
	a.mu.Lock()
	clear(a.sending) // as after a restart
	clear(a.waiting)
	a.mu.Unlock()
	if why := a.apply(ext.Op{ID: "p1", Op: "post", Chat: dm, Text: "Chapter one.", Report: "press"}); why != "" || len(fh.Posts()) != 2 {
		t.Fatalf("posted again: %q, %d posts", why, len(fh.Posts()))
	}
	fh.Posts()[1].OnSent([]int64{100}, false)
	eventually(t, "the report", func() bool { return len(calls()) == 1 })
}

// A report call is logged as a report, never with its chat.
func TestPostReportLog(t *testing.T) {
	var log logx.Buffer
	t.Cleanup(logx.SetOutput(&log, &log, true))
	a, calls := reportAddon(t, &pressConn{result: `{"content":[]}`})
	h := a.host.(interface{ Posts() []feature.Post })
	a.lease(inDM)
	dm := a.chatID(inDM)
	a.apply(ext.Op{ID: "p1", Op: "post", Chat: dm, Text: "Chapter one.", Report: "press"})
	h.Posts()[0].OnSent([]int64{100}, false)
	eventually(t, "the report", func() bool { return len(calls()) == 1 })
	eventually(t, "the log line", func() bool { return strings.Contains(log.String(), "MCP server game: a report called press: ok") })
	if strings.Contains(log.String(), dm) || strings.Contains(log.String(), "alice") {
		t.Errorf("logged the chat: %s", log.String())
	}
}

// initialize offers reports to every addon, and to no plain server.
func TestInitializeReports(t *testing.T) {
	for _, c := range []struct {
		self botInfo
		want bool
	}{
		{botInfo{version: "v", network: "signal", addon: true}, true},
		{botInfo{version: "v", network: "signal"}, false},
	} {
		ic := &initConn{}
		if _, err := initialize(context.Background(), ic, c.self); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(ic.params, `"reports":true`); got != c.want {
			t.Errorf("%+v: %s", c.self, ic.params)
		}
	}
}
