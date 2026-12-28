package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// daemon is a fake signal-cli daemon: it sends every connection a received
// message first, as the real one does, then answers each request with
// reply(method, params), or an error if reply returns ok false.
type daemon struct {
	addr string
	got  chan map[string]any
}

const secret = "a private message nobody may see"

func newDaemon(t *testing.T, network string, reply func(method string, params json.RawMessage) (any, bool)) *daemon {
	t.Helper()
	addr := "127.0.0.1:0"
	if network == "unix" {
		addr = filepath.Join(t.TempDir(), "s.sock")
	}
	l, err := net.Listen(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	d := &daemon{addr: l.Addr().String(), got: make(chan map[string]any, 10)}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.Write([]byte(`{"jsonrpc":"2.0","method":"receive","params":{"envelope":{"dataMessage":{"message":"` + secret + `"}}}}` + "\n"))
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					var req struct {
						ID     json.RawMessage
						Method string
						Params json.RawMessage
					}
					json.Unmarshal(sc.Bytes(), &req)
					var all map[string]any
					json.Unmarshal(sc.Bytes(), &all)
					d.got <- all
					if reply == nil {
						continue // never answers
					}
					res, ok := reply(req.Method, req.Params)
					var b []byte
					if ok {
						b, _ = json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
					} else {
						b, _ = json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -1, "message": res}})
					}
					c.Write(append(b, '\n'))
				}
			}()
		}
	}()
	return d
}

func runCmd(t *testing.T, addr string, args ...string) (code int, out, errOut string) {
	t.Helper()
	var o, e bytes.Buffer
	code = run(args, addr, &o, &e)
	if strings.Contains(o.String()+e.String(), secret) {
		t.Fatal("a received message was printed")
	}
	return code, o.String(), e.String()
}

func TestBlockSendsRecipientsAndGroups(t *testing.T) {
	for _, network := range []string{"unix", "tcp"} {
		d := newDaemon(t, network, func(string, json.RawMessage) (any, bool) { return map[string]any{}, true })
		code, out, _ := runCmd(t, d.addr, "block", "+1555", "group:Z3Jv", "3f9a")
		if code != 0 || out != "blocked +1555, group:Z3Jv, 3f9a\n" {
			t.Fatalf("%s: code %d, out %q", network, code, out)
		}
		req := <-d.got
		b, _ := json.Marshal(req["params"])
		if req["method"] != "block" || req["jsonrpc"] != "2.0" || string(b) != `{"groupId":["Z3Jv"],"recipient":["+1555","3f9a"]}` {
			t.Fatalf("%s: request %v", network, req)
		}
	}
}

func TestBlockedListsPeopleAndGroups(t *testing.T) {
	d := newDaemon(t, "unix", func(method string, params json.RawMessage) (any, bool) {
		switch method {
		case "listContacts":
			if string(params) != `{"blocked":true}` {
				return "bad params " + string(params), false
			}
			return []any{
				map[string]any{"number": "+1555", "uuid": "3f9a", "name": "Bob B", "givenName": "Bob", "isBlocked": true},
				map[string]any{"number": "+1666", "uuid": nil, "name": nil, "givenName": nil, "profile": map[string]any{"givenName": "Carol"}},
			}, true
		case "listGroups":
			return []any{map[string]any{"id": "Z3Jv", "name": "Spam", "isBlocked": true}, map[string]any{"id": "b2s=", "name": "Fine", "isBlocked": false}}, true
		}
		return "unknown method", false
	})
	code, out, errOut := runCmd(t, d.addr, "blocked")
	want := "person\t3f9a\tBob B\nperson\t+1666\tCarol\ngroup\tgroup:Z3Jv\tSpam\n"
	if code != 0 || out != want {
		t.Fatalf("code %d, out %q, err %q", code, out, errOut)
	}
}

func TestCallPassesParamsAndPrintsResult(t *testing.T) {
	d := newDaemon(t, "tcp", func(method string, params json.RawMessage) (any, bool) {
		return map[string]any{"method": method, "params": json.RawMessage(params)}, true
	})
	code, out, _ := runCmd(t, d.addr, "call", "listGroups", `{"detailed":true}`)
	if code != 0 || !strings.Contains(out, `"method": "listGroups"`) || !strings.Contains(out, `"detailed": true`) {
		t.Fatalf("code %d, out %q", code, out)
	}
	if code, _, errOut := runCmd(t, d.addr, "call", "listGroups", "{not json"); code != 1 || !strings.Contains(errOut, "params must be a JSON object") {
		t.Fatalf("bad params: code %d, %q", code, errOut)
	}
}

func TestErrorsAndUsage(t *testing.T) {
	d := newDaemon(t, "unix", func(string, json.RawMessage) (any, bool) { return "Invalid group id", false })
	if code, _, errOut := runCmd(t, d.addr, "unblock", "group:x"); code != 1 || errOut != "signalctl: unblock: Invalid group id\n" {
		t.Fatalf("code %d, %q", code, errOut)
	}
	for _, args := range [][]string{nil, {"block"}, {"blocked", "x"}, {"call"}, {"frobnicate"}} {
		if code, _, errOut := runCmd(t, d.addr, args...); code != 2 || !strings.HasPrefix(errOut, "usage:") {
			t.Fatalf("%v: code %d, %q", args, code, errOut)
		}
	}
	if code, _, errOut := runCmd(t, filepath.Join(t.TempDir(), "none.sock"), "blocked"); code != 1 || !strings.Contains(errOut, "can't reach signal-cli") {
		t.Fatalf("no daemon: code %d, %q", code, errOut)
	}
}

func TestNoAnswerTimesOut(t *testing.T) {
	old := timeout
	timeout = 100 * time.Millisecond
	defer func() { timeout = old }()
	d := newDaemon(t, "unix", nil)
	if code, _, errOut := runCmd(t, d.addr, "blocked"); code != 1 || !strings.Contains(errOut, "no answer from signal-cli") {
		t.Fatalf("code %d, %q", code, errOut)
	}
}

func TestAccountNamedInEveryRequest(t *testing.T) {
	testAccountRequests(t, "+15550002", "+15550002")
	testAccountRequests(t, "ABCDEF00-0000-4000-8000-000000000000", "abcdef00-0000-4000-8000-000000000000")
}

// An account named in call's params wins over SIGNAL_ACCOUNT.
func TestExplicitAccountWins(t *testing.T) {
	account = "+15550002"
	t.Cleanup(func() { account = "" })
	d := newDaemon(t, "unix", func(string, json.RawMessage) (any, bool) { return map[string]any{}, true })
	if code, _, e := runCmd(t, d.addr, "call", "listGroups", `{"account":"+15550003","detailed":true}`); code != 0 {
		t.Fatalf("code %d, %s", code, e)
	}
	req := <-d.got
	if p, _ := req["params"].(map[string]any); p["account"] != "+15550003" || p["detailed"] != true {
		t.Fatalf("params %v", req["params"])
	}
	// A UUID goes in lowercase, as SIGNAL_ACCOUNT's does; an empty one is
	// SIGNAL_ACCOUNT; a timestamp stays exact.
	for _, c := range []struct{ params, want string }{
		{`{"account":"ABCDEF00-0000-4000-8000-000000000000"}`, "abcdef00-0000-4000-8000-000000000000"},
		{`{"account":" ","targetTimestamp":1700000000000123}`, "+15550002"},
	} {
		if code, _, e := runCmd(t, d.addr, "call", "listGroups", c.params); code != 0 {
			t.Fatalf("code %d, %s", code, e)
		}
		req := <-d.got
		if p, _ := req["params"].(map[string]any); p["account"] != c.want || p["targetTimestamp"] != nil && p["targetTimestamp"] != float64(1700000000000123) {
			t.Fatalf("%s: params %v", c.params, req["params"])
		}
	}
	// Without SIGNAL_ACCOUNT, an explicit UUID still goes in lowercase.
	account = ""
	if code, _, e := runCmd(t, d.addr, "call", "listGroups", `{"account":"ABCDEF00-0000-4000-8000-000000000000"}`); code != 0 {
		t.Fatalf("code %d, %s", code, e)
	}
	if p, _ := (<-d.got)["params"].(map[string]any); p["account"] != "abcdef00-0000-4000-8000-000000000000" {
		t.Fatalf("without SIGNAL_ACCOUNT, params %v", p)
	}
}

// Params that aren't a JSON object are refused, not sent without them.
func TestParamsMustBeAnObject(t *testing.T) {
	for _, params := range []string{`["+1555"]`, `"x"`, `null`, `{`} {
		if code, _, e := runCmd(t, "127.0.0.1:1", "call", "listGroups", params); code != 1 || !strings.Contains(e, "a JSON object") {
			t.Fatalf("%s: code %d, %q", params, code, e)
		}
	}
}

func testAccountRequests(t *testing.T, selector, want string) {
	t.Helper()
	account = selector
	t.Cleanup(func() { account = "" })
	d := newDaemon(t, "unix", func(string, json.RawMessage) (any, bool) { return map[string]any{}, true })
	for _, args := range [][]string{{"block", "+1555"}, {"call", "listGroups"}, {"call", "listContacts", `{"blocked":true}`}} {
		if code, _, e := runCmd(t, d.addr, args...); code != 0 {
			t.Fatalf("%v: code %d, %s", args, code, e)
		}
		req := <-d.got
		p, _ := req["params"].(map[string]any)
		if p["account"] != want {
			t.Fatalf("%v: params %v", args, req["params"])
		}
		if args[0] == "block" && p["recipient"] == nil || len(args) == 3 && p["blocked"] != true {
			t.Fatalf("%v: params lost: %v", args, p)
		}
	}
}

func TestAccountsListsNumbersAndACIs(t *testing.T) {
	d := newDaemon(t, "unix", func(method string, params json.RawMessage) (any, bool) {
		if method != "listAccounts" || params != nil {
			return "bad request " + method + string(params), false
		}
		return []any{map[string]any{"number": "+1555", "aci": "3f9a"}, map[string]any{"number": nil, "aci": "abcd"}}, true
	})
	old := account
	account = "+1555" // listAccounts never names one
	defer func() { account = old }()
	code, out, errOut := runCmd(t, d.addr, "-account", "+1666", "accounts")
	if code != 0 || out != "+1555\t3f9a\n(no number)\tabcd\n" {
		t.Fatalf("code %d, out %q, err %q", code, out, errOut)
	}
	if req := <-d.got; req["params"] != nil {
		t.Errorf("listAccounts named an account: %v", req)
	}
}

func TestContactsListsThemAllRecipientsWithAll(t *testing.T) {
	d := newDaemon(t, "unix", func(method string, params json.RawMessage) (any, bool) {
		return []any{
			map[string]any{"number": "+1555", "uuid": "3f9a", "name": "Bob B", "isBlocked": true},
			map[string]any{"number": nil, "uuid": "abcd", "profile": map[string]any{"givenName": "Carol", "familyName": "C"}},
			map[string]any{"number": "+1777"},
		}, true
	})
	want := "3f9a\t+1555\tBob B\tblocked\nabcd\t-\tCarol C\n+1777\t+1777\t(no name)\n"
	for args, params := range map[string]string{"contacts": "<nil>", "contacts -all": `map[allRecipients:true]`, "contacts --all": `map[allRecipients:true]`} {
		code, out, errOut := runCmd(t, d.addr, strings.Fields(args)...)
		if code != 0 || out != want {
			t.Fatalf("%s: code %d, out %q, err %q", args, code, out, errOut)
		}
		if req := <-d.got; req["method"] != "listContacts" || fmt.Sprint(req["params"]) != params {
			t.Errorf("%s: request %v", args, req)
		}
	}
	if code, _, _ := runCmd(t, d.addr, "contacts", "-some"); code != 2 {
		t.Errorf("contacts -some: code %d", code)
	}
}

func TestAccountFlagNamesTheAccount(t *testing.T) {
	d := newDaemon(t, "unix", func(string, json.RawMessage) (any, bool) { return []any{}, true })
	old := account
	account = "+1999"
	defer func() { account = old }()
	for _, args := range [][]string{
		{"-account", "+1555", "contacts", "-all"},
		{"contacts", "--account", "+1555", "-all"},
		{"--account=+1555", "contacts", "-all"},
	} {
		if code, _, errOut := runCmd(t, d.addr, args...); code != 0 {
			t.Fatalf("%q: code %d, %s", args, code, errOut)
		}
		if req := <-d.got; fmt.Sprint(req["params"]) != "map[account:+1555 allRecipients:true]" {
			t.Errorf("%q: request %v", args, req)
		}
	}
	if account != "+1999" {
		t.Errorf("-account outlived its run: %q", account)
	}
	runCmd(t, d.addr, "blocked")
	if req := <-d.got; fmt.Sprint(req["params"]) != "map[account:+1999 blocked:true]" {
		t.Errorf("SIGNAL_ACCOUNT without -account: %v", req)
	}
	<-d.got // its listGroups
	// call's params are its own, even one that looks like the flag.
	runCmd(t, d.addr, "-account", "3F9A", "call", "listGroups", `{"x":"-account"}`)
	if req := <-d.got; fmt.Sprint(req["params"]) != "map[account:3f9a x:-account]" {
		t.Errorf("call: %v", req)
	}
	for _, args := range [][]string{{"-account"}, {"accounts", "-account"}, {"-account", "", "accounts"}, {"-account=a", "-account=b", "accounts"}} {
		if code, _, errOut := runCmd(t, d.addr, args...); code != 2 || !strings.HasPrefix(errOut, "usage:") {
			t.Errorf("%q: code %d, %q", args, code, errOut)
		}
	}
}

// A name someone gave themselves, or a group, can't add lines or columns
// to a listing, or send the terminal its codes.
func TestNamesAreCleaned(t *testing.T) {
	d := newDaemon(t, "unix", func(method string, params json.RawMessage) (any, bool) {
		if method == "listGroups" {
			return []any{map[string]any{"id": "Z3Jv", "name": "Spam\nperson\tx", "isBlocked": true}}, true
		}
		return []any{
			map[string]any{"uuid": "3f9a", "profile": map[string]any{"givenName": "Eve\n3f9b\t+1555\tBob", "familyName": "\x1b[2J\u009b\u202e👩\u200d🚀"}},
			map[string]any{"uuid": "3f9c", "name": "\u200b\n"},
		}, true
	})
	eve := "Eve 3f9b +1555 Bob [2J 👩\u200d🚀"
	if _, out, _ := runCmd(t, d.addr, "contacts"); out != "3f9a\t-\t"+eve+"\n3f9c\t-\t(no name)\n" {
		t.Errorf("contacts %q", out)
	}
	if _, out, _ := runCmd(t, d.addr, "blocked"); out != "person\t3f9a\t"+eve+"\nperson\t3f9c\t(no name)\ngroup\tgroup:Z3Jv\tSpam person x\n" {
		t.Errorf("blocked %q", out)
	}
}
