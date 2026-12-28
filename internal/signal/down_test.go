package signal

import (
	"context"
	"errors"
	"testing"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/allow"
)

// Of what signal-cli answers a send that reached nobody with, only that
// Signal couldn't be reached, or said to wait, makes the post one to send
// again; then Up, which signal-cli alone would answer, says no too.
func TestSendUnreached(t *testing.T) {
	results := func(types ...string) string {
		s := ""
		for i, r := range types {
			if i > 0 {
				s += ","
			}
			s += `{"type":"` + r + `"}`
		}
		return `error {"code":-1,"message":"Failed to send message","data":{"response":{"timestamp":1,"results":[` + s + `]}}}`
	}
	for _, tc := range []struct {
		name, answer string
		down         bool
	}{
		{"no network", results("NETWORK_FAILURE"), true},
		{"told to wait", results("UNREGISTERED_FAILURE", "RATE_LIMIT_FAILURE"), true},
		{"unregistered", results("UNREGISTERED_FAILURE"), false},
		{"data of another shape", `error {"code":-1,"message":"No such group","data":"x"}`, false},
		{"an IO error", `error {"code":-3,"message":"Failed"}`, true},
		{"no host", `error {"code":-32603,"message":"Failed to send message: chat.example: unknown (UnknownHostException)"}`, true},
		{"a timeout", `error {"code":-32603,"message":"Failed to send message: timeout (SocketTimeoutException)"}`, true},
		{"a bad attachment", `error {"code":-32603,"message":"Failed to send message: a.png: connection (AttachmentInvalidException)"}`, false},
		{"another failure", `error {"code":-32603,"message":"Failed to send message: null (NullPointerException)"}`, false},
	} {
		captureLogs(t)
		f := newFake(t)
		c := newClient(f.sock, allow.Policy{}, nil)
		run(t, c, f)
		f.set("send", tc.answer)
		f.set("listAccounts", `[]`)
		var why feature.Failure
		if sent := c.Send(feature.Chat{User: aliceID}, "Hi, Alice.", nil, nil, 0, &feature.Clips{Why: &why}, feature.Markup{}); len(sent) != 0 || (why == feature.Down) != tc.down {
			t.Errorf("%s: sent %v, why %v", tc.name, sent, why)
		}
		c.awayAt.Store(0)
		if got := c.Edit(feature.Chat{User: aliceID}, 1, "Hi, Bob.", nil, nil, nil, feature.Markup{}); len(got) != 0 || c.Up(context.Background()) == tc.down {
			t.Errorf("%s: an edit %v, up %v", tc.name, got, !tc.down)
		}
	}
	if kind(errors.New("connection closed")) != feature.Unsure {
		t.Error("signal-cli gone")
	}
}

// A post in two messages whose second can't reach Signal is one to send
// again whole.
func TestSendPartDown(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	c := newClient(f.sock, allow.Policy{}, nil)
	run(t, c, f)
	n := 0
	f.hook("send", func(map[string]any) string {
		if n++; n == 2 {
			return `error {"code":-1,"message":"Failed to send message","data":{"response":{"results":[{"type":"NETWORK_FAILURE"}]}}}`
		}
		return `{"timestamp":1000}`
	})
	var why feature.Failure
	clips := &feature.Clips{Audio: []byte("ID3clip"), Why: &why}
	if sent := c.Send(feature.Chat{User: aliceID}, "Listen.", nil, nil, 0, clips, feature.Markup{}); len(sent) != 0 || why != feature.Down || n != 2 {
		t.Fatalf("sent %v, why %v, %d sends", sent, why, n)
	}
}
