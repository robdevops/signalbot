// Command signalctl sends one request to signal-cli's daemon, over the
// socket the bot uses, for one-off chores while the daemon owns the
// account: listing its accounts and contacts, blocking someone, listing
// who is blocked, or any other JSON-RPC method. It is not part of the bot.
//
//	signalctl accounts
//	signalctl contacts -all
//	signalctl -account +15551234567 block +15557654321 group:Z3JvdXA=
//	signalctl unblock 3f9a…
//	signalctl blocked
//	signalctl call listGroups '{"detailed":true}'
//
// SIGNALCLI_SOCKET says where the daemon listens, as for the bot (default
// 127.0.0.1:7583), and -account or SIGNAL_ACCOUNT which number or ACI to
// act as when it serves several, unless call's params name an "account". The daemon sends every connection the messages it
// receives; signalctl skips them unread, so it never prints anyone's text.
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"
	"unicode"
)

const usage = `usage: signalctl [-account <number or ACI>] <command>
  signalctl accounts                 list the daemon's accounts: number, then ACI
  signalctl contacts [-all]          list the account's contacts; -all adds everyone
                                     it knows of, such as fellow group members
  signalctl block <recipient>...     block people (number or ACI) or groups (group:<ID>)
  signalctl unblock <recipient>...   unblock them
  signalctl blocked                  list blocked people and groups
  signalctl call <method> [params]   send any JSON-RPC request; params is a JSON object
SIGNALCLI_SOCKET is the daemon's host:port or socket path (default 127.0.0.1:7583).
-account, or else SIGNAL_ACCOUNT, is the number or ACI (UUID) to act as, when the
daemon serves several (accounts lists them); an "account" in call's params wins,
unless it is empty. -account may also come after the command.`

// timeout bounds the whole request, from dialling to the reply.
var timeout = 15 * time.Second

// account is SIGNAL_ACCOUNT, which every request names when set, unless
// it names an account of its own.
var account string

func main() {
	account = strings.TrimSpace(os.Getenv("SIGNAL_ACCOUNT"))
	os.Exit(run(os.Args[1:], os.Getenv("SIGNALCLI_SOCKET"), os.Stdout, os.Stderr))
}

func run(args []string, addr string, out, errOut io.Writer) int {
	addr = cmp.Or(strings.TrimSpace(addr), "127.0.0.1:7583")
	args, acct, ok := accountFlag(args)
	if !ok {
		fmt.Fprintln(errOut, usage)
		return 2
	}
	if acct != "" {
		old := account
		account = acct
		defer func() { account = old }()
	}
	if len(args) == 0 {
		fmt.Fprintln(errOut, usage)
		return 2
	}
	var err error
	switch cmd, rest := args[0], args[1:]; {
	case cmd == "accounts" && len(rest) == 0:
		err = accounts(addr, out)
	case cmd == "contacts" && (len(rest) == 0 || len(rest) == 1 && (rest[0] == "-all" || rest[0] == "--all")):
		err = contacts(addr, len(rest) == 1, out)
	case (cmd == "block" || cmd == "unblock") && len(rest) > 0:
		err = block(addr, cmd, rest, out)
	case cmd == "blocked" && len(rest) == 0:
		err = blocked(addr, out)
	case cmd == "call" && (len(rest) == 1 || len(rest) == 2):
		err = callRaw(addr, rest, out)
	default:
		fmt.Fprintln(errOut, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(errOut, "signalctl:", err)
		return 1
	}
	return 0
}

// accountFlag takes -account <a> (or --account, or -account=<a>) out of
// args, wherever it is, before call's params. It reports false if the flag
// has no value or comes twice.
func accountFlag(args []string) (rest []string, acct string, ok bool) {
	seen := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if len(rest) > 0 && rest[0] == "call" && len(rest) >= 2 {
			rest = append(rest, args[i:]...) // call's method and params are its own
			break
		}
		name, value, eq := strings.Cut(a, "=")
		if name != "-account" && name != "--account" {
			rest = append(rest, a)
			continue
		}
		if !eq {
			if i+1 >= len(args) {
				return nil, "", false
			}
			i++
			value = args[i]
		}
		if seen || strings.TrimSpace(value) == "" {
			return nil, "", false
		}
		seen, acct = true, strings.TrimSpace(value)
	}
	return rest, acct, true
}

// accounts lists the daemon's accounts, one per line: the number, or
// "(no number)" for one that has none, then the ACI.
func accounts(addr string, out io.Writer) error {
	raw, err := call(addr, "listAccounts", nil)
	if err != nil {
		return err
	}
	var list []struct{ Number, ACI, UUID string }
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("listAccounts: %w", err)
	}
	for _, a := range list {
		fmt.Fprintf(out, "%s\t%s\n", cmp.Or(a.Number, "(no number)"), cmp.Or(a.ACI, a.UUID, "(no ACI)"))
	}
	return nil
}

// person is a contact as listContacts gives it.
type person struct {
	Number, UUID, Name, GivenName, Username string
	IsBlocked                               bool
	Profile                                 struct{ GivenName, FamilyName string }
}

// name is the contact's name, or its profile's, or "(no name)".
func (p person) name() string {
	return cmp.Or(clean(p.Name), clean(p.GivenName), clean(p.Profile.GivenName+" "+p.Profile.FamilyName), "(no name)")
}

// clean is a name, which anyone can set, safe to print on one line: control
// and other invisible characters, but the one that joins emoji, are spaces.
func clean(name string) string {
	return strings.Join(strings.FieldsFunc(name, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) && r != '\u200d'
	}), " ")
}

// contacts lists the account's contacts, one per line: the ACI (or the
// number, without one), the number, the name, and "blocked" if they are.
// With all, signal-cli's allRecipients adds everyone it knows of, not
// only contacts, such as members of the account's groups.
func contacts(addr string, all bool, out io.Writer) error {
	var params any
	if all {
		params = map[string]any{"allRecipients": true}
	}
	raw, err := call(addr, "listContacts", params)
	if err != nil {
		return err
	}
	var people []person
	if err := json.Unmarshal(raw, &people); err != nil {
		return fmt.Errorf("listContacts: %w", err)
	}
	for _, p := range people {
		line := cmp.Or(p.UUID, p.Number) + "\t" + cmp.Or(p.Number, "-") + "\t" + p.name()
		if p.IsBlocked {
			line += "\tblocked"
		}
		fmt.Fprintln(out, line)
	}
	return nil
}

// block blocks or unblocks recipients: people by number or ACI, groups as
// group:<ID>.
func block(addr, method string, recipients []string, out io.Writer) error {
	params := map[string][]string{}
	for _, r := range recipients {
		if id, ok := strings.CutPrefix(r, "group:"); ok {
			params["groupId"] = append(params["groupId"], id)
		} else {
			params["recipient"] = append(params["recipient"], r)
		}
	}
	if _, err := call(addr, method, params); err != nil {
		return err
	}
	fmt.Fprintf(out, "%sed %s\n", method, strings.Join(recipients, ", "))
	return nil
}

// blocked lists blocked people, then blocked groups, one per line.
func blocked(addr string, out io.Writer) error {
	raw, err := call(addr, "listContacts", map[string]any{"blocked": true})
	if err != nil {
		return err
	}
	var people []person
	if err := json.Unmarshal(raw, &people); err != nil {
		return fmt.Errorf("listContacts: %w", err)
	}
	for _, p := range people {
		fmt.Fprintf(out, "person\t%s\t%s\n", cmp.Or(p.UUID, p.Number), p.name())
	}
	if raw, err = call(addr, "listGroups", nil); err != nil {
		return err
	}
	var groups []struct {
		ID, Name  string
		IsBlocked bool
	}
	if err := json.Unmarshal(raw, &groups); err != nil {
		return fmt.Errorf("listGroups: %w", err)
	}
	for _, g := range groups {
		if g.IsBlocked {
			fmt.Fprintf(out, "group\tgroup:%s\t%s\n", g.ID, cmp.Or(clean(g.Name), "(no name)"))
		}
	}
	return nil
}

// callRaw sends any method, with params as given, and prints the result
// indented.
func callRaw(addr string, args []string, out io.Writer) error {
	var params any
	if len(args) == 2 {
		var obj map[string]any
		if json.Unmarshal([]byte(args[1]), &obj) != nil || obj == nil {
			return errors.New("params must be a JSON object, such as '{\"detailed\":true}'")
		}
		params = json.RawMessage(args[1])
	}
	raw, err := call(addr, args[0], params)
	if err != nil {
		return err
	}
	var b bytes.Buffer
	if json.Indent(&b, raw, "", "  ") != nil {
		b.Write(raw)
	}
	fmt.Fprintln(out, b.String())
	return nil
}

// call sends one request on a fresh connection and returns its result,
// skipping the notifications the daemon sends every connection.
func call(addr, method string, params any) (json.RawMessage, error) {
	network := "unix" // the rule internal/signal's Client.network uses
	if _, _, err := net.SplitHostPort(addr); err == nil && !strings.ContainsRune(addr, '/') && !strings.HasPrefix(addr, "@") {
		network = "tcp"
	}
	conn, err := net.DialTimeout(network, addr, timeout)
	if err != nil {
		return nil, fmt.Errorf("can't reach signal-cli at %s: %w", addr, err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(timeout))
	req := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
	if method != "listAccounts" && (account != "" || params != nil) {
		params = withAccount(params)
	}
	if params != nil {
		req["params"] = params
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64<<10), 32<<20) // a listing, or a notification carrying a big attachment's metadata
	for sc.Scan() {
		var m struct {
			ID     json.RawMessage
			Result json.RawMessage
			Error  *struct{ Message string }
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil || string(m.ID) != "1" {
			continue // a notification, such as a received message: never read further, never printed
		}
		if m.Error != nil {
			return nil, fmt.Errorf("%s: %s", method, m.Error.Message)
		}
		return m.Result, nil
	}
	if err := sc.Err(); err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, fmt.Errorf("%s: no answer from signal-cli in %s", method, timeout)
		}
		return nil, err
	}
	return nil, fmt.Errorf("%s: signal-cli closed the connection without answering", method)
}

// withAccount is params, a JSON object or nil, naming an account: its
// own, if it names one, as an account given on the command line wins, or
// else SIGNAL_ACCOUNT, if set. A UUID is sent in lowercase either way, as
// the bot sends it; an empty account is no account.
func withAccount(params any) any {
	out := map[string]any{}
	if params != nil {
		b, _ := json.Marshal(params)
		d := json.NewDecoder(bytes.NewReader(b))
		d.UseNumber() // a timestamp in params stays exact
		_ = d.Decode(&out)
	}
	a, _ := out["account"].(string)
	switch a = strings.TrimSpace(a); {
	case a != "":
		out["account"] = strings.ToLower(a)
	case account != "":
		out["account"] = strings.ToLower(account)
	default:
		delete(out, "account")
	}
	return out
}
