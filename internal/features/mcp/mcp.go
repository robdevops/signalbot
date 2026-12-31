// Package mcp offers the model the tools of the MCP servers in MCP_CONFIG,
// one tool group per server, and turns them into chat commands. A local
// server with an "addon" block that speaks signalbot's extension is an
// addon: the bot calls its tools itself, for direct commands, and it never
// learns who anyone is, only pseudonyms.
package mcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/allow"
	"github.com/robdevops/signalbot/internal/kit/httpx"
	"github.com/robdevops/signalbot/internal/kit/img"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

const (
	protocol    = "2025-06-18"
	callTimeout = 30 * time.Second
	// maxResult caps what one tool call adds to the conversation, in runes.
	maxResult = 16 << 10
)

// server is one entry of MCP_CONFIG's "mcpServers": a URL for a remote
// server, or a command for a local one. allowed_tools, when present, offers
// the model only those tools; blocked_tools, when present, offers all but
// those. Without either, every tool the server lists is offered.
type server struct {
	URL          string                 `json:"url"`
	Headers      map[string]string      `json:"headers"`
	Command      string                 `json:"command"`
	Args         []string               `json:"args"`
	Env          map[string]string      `json:"env"`
	AllowedTools []string               `json:"allowed_tools"` // nil: not in whitelist mode
	BlockedTools []string               `json:"blocked_tools"`
	Disabled     bool                   `json:"disabled"` // left out entirely
	ChatCommands map[string]chatCommand `json:"chat_commands"`
	Instructions *string                `json:"instructions"` // a system-prompt line while its tools are offered; unset: the server's own, "": none
	Keywords     []string               `json:"keywords"`     // if set, its tools are offered only when a message has one of these words
	Addon        *addonConfig           `json:"addon"`        // set for an addon
	Name         string                 `json:"name"`         // its name for people, in messages and lists; unset: the server's title, else its key
	Feed         *feedConfig            `json:"feed"`         // a resource of items it posts to the chats that subscribe
	Keyboard     [][]string             `json:"keyboard"`     // labels and the commands they send, on a DM's reply keyboard
	Silent       bool                   `json:"silent"`       // its direct commands' answers, and their buttons' posts, notify no one
	LinkTexts    bool                   `json:"link_texts"`   // its direct commands' answers, their buttons' posts and its feed's items show only the texts of their links where many would show as "text (url)" (Signal)
}

// chatCommand makes "/name ..." a turn in which the model must call tool,
// or, if direct, a tool the bot calls itself, without the model: an
// addon's, given the text and the chat's context, or a plain server's,
// given args, with the text after the command as arg (one of values, if
// set), or a resource the bot reads.
// With require_arg, a bare "/name" is answered by the bot, not the model,
// showing example if set. A direct command's timeout is how long its call
// may take, from 1s to 2m; unset, directTimeout.
type chatCommand struct {
	Tool       string         `json:"tool"`
	RequireArg bool           `json:"require_arg"`
	Example    string         `json:"example"`
	Direct     bool           `json:"direct"`
	Timeout    string         `json:"timeout"`
	Args       map[string]any `json:"args"`     // a plain server's direct tool's arguments
	Arg        string         `json:"arg"`      // the argument the text after the command fills
	Values     []string       `json:"values"`   // the values arg may take; unset: any text
	Resource   string         `json:"resource"` // a resource a plain server's direct command reads, in place of a tool
	Help       string         `json:"help"`     // "/name help" answers this, and its first line is the command's menu description
	Aliases    []string       `json:"aliases"`  // other names for it, which run it the same way but stay out of the menus
	Allowed    *string        `json:"allowed"`  // who may run it, as SCHEDULE_ALLOWED_USERS says (all, none, admins, mods, IDs); unset: anyone
	Fallback   bool           `json:"fallback"` // it also answers any /word no command takes, the word first in the text after it: /AAPL 1y as /name AAPL 1y

	timeout time.Duration // Timeout, read; 0 if unset
	allowed allow.Policy  // Allowed, read
}

// settings are the keys a server may have, and commandSettings a chat
// command's; others are a typo, refused at startup. ignored are keys other
// MCP clients write that the bot has no use for, so a pasted entry starts.
var (
	settings = []string{"url", "headers", "command", "args", "env", "allowed_tools", "blocked_tools",
		"instructions", "keywords", "chat_commands", "disabled", "addon", "name", "feed", "keyboard", "silent", "link_texts"}
	feedSettings    = []string{"resource", "command", "dms"}
	commandSettings = []string{"tool", "require_arg", "example", "direct", "timeout", "args", "arg", "values", "resource", "help", "aliases", "allowed", "fallback"}
	ignored         = []string{"type", "transport", "timeout", "alwaysAllow", "autoApprove", "description"}
)

var unsafeToolChars = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// envPattern finds ${NAME} in a server's settings, for the bot's environment
// variable NAME.
var envPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Register starts the servers in MCP_CONFIG, if set, and offers their tools
// on h. They run as long as the bot: when it stops, local servers have
// their stdin closed, then get SIGTERM, then SIGKILL, and the bot waits for
// them. With no model, only addons are started. With an addon, the
// pseudonyms' secret and each addon's watches, claims, leases and outbox
// cursor are kept in the "mcp" store; if it can't be opened, addons run as
// plain servers.
func Register(h feature.Host) error {
	path := h.Env("MCP_CONFIG", "")
	if path == "" {
		return nil
	}
	servers, err := load(path)
	if err != nil {
		return err
	}
	if h.Info().Model == "" {
		logx.Warnf("MCP_CONFIG is set but no model is configured, so only addon servers and those with direct commands were started")
		maps.DeleteFunc(servers, func(_ string, s server) bool { return s.Addon == nil && s.Feed == nil && !plainDirects(s) })
	}
	addons := false
	for _, s := range servers {
		addons = addons || s.Addon != nil
	}
	var k *keeper
	if addons { // so MCP without addons needs no state directory
		store, err := h.Store("mcp")
		var doc saved
		if err == nil {
			doc, err = loadSaved(store)
		}
		if err != nil {
			logx.Errorf("addon features are off: the pseudonyms' secret can't be kept: %v", err)
		} else {
			k = newKeeper(store, doc, servers)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.Go(func(life context.Context) { <-life.Done(); cancel() })
	var again *reruns // with buttons, direct commands' and charts' posts, to make again
	if h.Info().Caps.Buttons && slices.ContainsFunc(slices.Collect(maps.Values(servers)), func(s server) bool {
		return plainDirects(s) || s.Feed != nil || s.Addon == nil && h.Info().Model != "" // a plain server's charts in the model's answers
	}) {
		if store, err := h.Store("mcp-posts"); err != nil {
			logx.Errorf("direct commands and charts have no buttons: their posts can't be kept: %v", err)
		} else {
			again = newReruns(h, store)
			h.OnPress(again.press)
		}
	}
	var fd *feeds // the servers' feeds, and the chats subscribed
	if slices.ContainsFunc(slices.Collect(maps.Values(servers)), func(s server) bool { return s.Feed != nil }) {
		if store, err := h.Store("mcp-feeds"); err != nil {
			logx.Errorf("feeds are off: what they sent and who subscribed can't be kept: %v", err)
		} else {
			fd = newFeeds(h, store)
			fd.again = again
			h.OnPress(fd.press)
			h.OnMessage(fd.seen)
		}
	}
	fallback, err := start(ctx, h, path, servers, k, again, fd)
	if err != nil {
		return err
	}
	keyboard(h, servers)
	if k != nil && len(k.addons) > 0 {
		h.OnRepeat(func(m feature.Message) bool {
			addons := k.addons
			if m.Pass {
				addons = k.holders(m.Chat)
			}
			return slices.ContainsFunc(addons, func(a *addon) bool { return a.watchesReply(m) })
		})
		// After the chat commands, so a command is never a watch's.
		h.OnMessage(func(ctx context.Context, m feature.Message) feature.Action {
			for _, a := range k.addons {
				if act := a.claim(ctx, m); !act.IsZero() {
					return act
				}
			}
			return feature.Action{}
		})
		if h.Info().Caps.Buttons {
			h.OnPress(func(ctx context.Context, p feature.Press) (string, bool) {
				for _, a := range k.addons {
					if answer, ok := a.press(ctx, p); ok {
						return answer, true
					}
				}
				return "", false
			})
		}
		h.OnEvent(k.event)
		if slices.ContainsFunc(k.addons, func(a *addon) bool { return a.cfg.DMFromGroups }) {
			if err := h.OnPassed(feature.PassHooks{Passed: k.passed, Sends: k.sends, Message: k.passMessage, Press: k.passPress, Event: k.passEvent}); err != nil {
				logx.Errorf("addons' DM passes are off: %v", err)
			}
		}
		h.OnReload(k.reload)
		h.Go(k.run)
	}
	if fallback != nil { // last, for a /word nothing else here takes; what registered before has had its turn
		h.OnMessage(fallback)
	}
	return nil
}

// plainDirects reports whether s is a plain server with direct commands.
func plainDirects(s server) bool {
	return s.Addon == nil && slices.ContainsFunc(slices.Collect(maps.Values(s.ChatCommands)), func(c chatCommand) bool { return c.Direct })
}

// load reads MCP_CONFIG: one file, a directory, whose *.json files are
// read in name order, or a glob, such as systemd's credentials of a
// directory (%d/mcp.d_*.json). Every file has the same {"mcpServers": …}
// shape, and a server's name may be in only one of them.
func load(config string) (map[string]server, error) {
	files := []string{config}
	if fi, err := os.Stat(config); err == nil && fi.IsDir() {
		if files, err = globIn(config, "*.json"); err != nil {
			return nil, err
		}
	} else if err != nil && strings.ContainsAny(config, "*?[") {
		dir, pattern := filepath.Split(config)
		if files, err = globIn(filepath.Clean(dir), pattern); err != nil {
			return nil, err
		}
	}
	slices.Sort(files)
	if len(files) == 0 {
		logx.Warnf("MCP_CONFIG %s has no .json files, so no MCP servers were started", config)
	}
	servers := map[string]server{}
	from := map[string]string{} // each server's file
	for _, path := range files {
		s, err := loadFile(path)
		if err != nil {
			return nil, err
		}
		for name, srv := range s {
			if other, dup := from[name]; dup {
				return nil, fmt.Errorf("MCP server %q is in both %s and %s", txt.Clamp(name, 40), other, path)
			}
			servers[name], from[name] = srv, path
		}
	}
	var fallbacks []string // the chat commands with fallback, as "server /name"
	for name, s := range servers {
		for n, cc := range s.ChatCommands {
			if cc.Fallback {
				fallbacks = append(fallbacks, txt.Clamp(name, 40)+" /"+txt.Clamp(n, 40))
			}
		}
	}
	if len(fallbacks) > 1 {
		slices.Sort(fallbacks)
		return nil, fmt.Errorf("%s: only one chat command may have fallback, not %s", config, strings.Join(fallbacks, " and "))
	}
	return servers, nil
}

// globIn is the paths of the files in dir whose names match pattern. Unlike
// filepath.Glob, it fails when dir can't be read, such as a root-only
// mcp.d read by the bot's own user, rather than finding no files.
func globIn(dir, pattern string) ([]string, error) {
	if _, err := filepath.Match(pattern, ""); err != nil {
		return nil, fmt.Errorf("MCP_CONFIG %s: %v", filepath.Join(dir, pattern), err)
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) { // a glob's folder that isn't there (systemd's, with no credentials) has no files
		return nil, nil
	}
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return nil, fmt.Errorf("MCP_CONFIG: %v (the bot's user can't read it: under systemd, pass it with LoadCredential=; see docs/FILES_LINKS_TOOLS_MCP.md)", err)
		}
		return nil, fmt.Errorf("MCP_CONFIG: %v", err)
	}
	var files []string
	for _, e := range entries {
		if ok, _ := filepath.Match(pattern, e.Name()); ok && !e.IsDir() {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	return files, nil
}

// loadFile reads and checks the servers of one file of MCP_CONFIG,
// leaving out those disabled.
func loadFile(path string) (map[string]server, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f struct {
		Servers map[string]server `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		var syntax *json.SyntaxError
		var typ *json.UnmarshalTypeError
		switch {
		case errors.As(err, &syntax): // where, so a missing comma can be found
			before := data[:min(max(int(syntax.Offset)-1, 0), len(data))] // up to the bad character
			line := bytes.Count(before, []byte("\n")) + 1
			col := len(before) - bytes.LastIndexByte(before, '\n')
			return nil, fmt.Errorf("%s: line %d, column %d: %v", path, line, col, err)
		case errors.As(err, &typ) && strings.Count(typ.Field, ".") == 1 && strings.HasPrefix(typ.Field, "mcpServers."):
			name := strings.TrimPrefix(typ.Field, "mcpServers.")
			return nil, fmt.Errorf("%s: MCP server %q must be an object, not %s: is %q a setting outside its server's braces?",
				path, txt.Clamp(name, 40), typ.Value, txt.Clamp(name, 40))
		}
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	var raw struct {
		Servers map[string]map[string]json.RawMessage `json:"mcpServers"`
	}
	json.Unmarshal(data, &raw) // it decoded above, into the same shape
	for name, s := range f.Servers {
		if s.Disabled {
			delete(f.Servers, name) // not started, and not checked, so it can be parked half-written
			continue
		}
		bad := func(format string, args ...any) error {
			return fmt.Errorf("%s: MCP server %q: %s", path, txt.Clamp(name, 40), fmt.Sprintf(format, args...))
		}
		if err := unknown(raw.Servers[name], settings); err != nil {
			return nil, bad("%v", err)
		}
		var cmds map[string]map[string]json.RawMessage
		json.Unmarshal(raw.Servers[name]["chat_commands"], &cmds)
		for n, c := range cmds {
			if err := unknown(c, commandSettings); err != nil {
				return nil, bad("chat command %q: %v", txt.Clamp(n, 40), err)
			}
			cc := s.ChatCommands[n]
			plain := cc.Args != nil || cc.Arg != "" || cc.Values != nil || cc.Resource != ""
			switch {
			case plain && (!cc.Direct || s.Addon != nil):
				return nil, bad("chat command %q: args, arg, values and resource are for a direct command of a server without an addon block", txt.Clamp(n, 40))
			case cc.Resource != "" && (cc.Tool != "" || cc.Arg != "" || cc.Args != nil):
				return nil, bad("chat command %q: a resource takes no tool, arg or args", txt.Clamp(n, 40))
			case cc.Values != nil && cc.Arg == "":
				return nil, bad("chat command %q: values without the arg they are for", txt.Clamp(n, 40))
			case cc.Tool == "" && cc.Resource == "":
				return nil, bad("chat command %q needs a tool", txt.Clamp(n, 40))
			case cc.Fallback && (!cc.Direct || s.Addon != nil):
				return nil, bad("chat command %q: fallback is for a direct command of a server without an addon block", txt.Clamp(n, 40))
			}
			if cc.Allowed != nil {
				cc.allowed = allow.Parse(*cc.Allowed)
				s.ChatCommands[n] = cc
			}
			if _, set := c["timeout"]; set {
				if !cc.Direct {
					return nil, bad("chat command %q has a timeout, which only a direct command takes", txt.Clamp(n, 40))
				}
				d, err := time.ParseDuration(cc.Timeout)
				if err != nil || d < time.Second || d > maxDirectTimeout {
					return nil, bad("chat command %q: timeout %q isn't a time from 1s to 2m, such as 15s or 1m", txt.Clamp(n, 40), txt.Clamp(cc.Timeout, 40))
				}
				cc.timeout = d
				s.ChatCommands[n] = cc
			}
		}
		if why := checkKeyboard(s.Keyboard); why != "" {
			return nil, bad("%s", why)
		}
		if s.Feed != nil {
			var entry map[string]json.RawMessage
			json.Unmarshal(raw.Servers[name]["feed"], &entry)
			if err := unknown(entry, feedSettings); err != nil {
				return nil, bad("feed: %v", err)
			}
			if s.Feed.Resource == "" {
				return nil, bad("feed needs a resource")
			}
			if d := strings.ToLower(strings.TrimSpace(s.Feed.DMs)); d != "" && d != "on" && d != "off" {
				return nil, bad("feed: dms is on or off, not %q", txt.Clamp(s.Feed.DMs, 20))
			}
		}
		switch {
		case (s.URL == "") == (s.Command == ""):
			return nil, bad("needs a url or a command, not both or neither")
		case s.AllowedTools != nil && s.BlockedTools != nil:
			return nil, bad("has both allowed_tools and blocked_tools; use one")
		}
		if s.Addon != nil {
			var entry map[string]json.RawMessage
			json.Unmarshal(raw.Servers[name]["addon"], &entry)
			if err := s.Addon.check(entry); err != nil {
				return nil, bad("%v", err)
			}
			if err := checkAddonServer(name, s); err != nil {
				return nil, bad("%v", err)
			}
		}
		if err := s.expand(); err != nil {
			return nil, bad("%v", err)
		}
		f.Servers[name] = s
	}
	return f.Servers, nil
}

// unknown is an error naming the first key of entry, in order, that is
// neither one of known nor ignored, with the keys it could be.
func unknown(entry map[string]json.RawMessage, known []string) error {
	for _, k := range slices.Sorted(maps.Keys(entry)) {
		if !slices.Contains(known, k) && !slices.Contains(ignored, k) {
			return fmt.Errorf("unknown setting %q (settings are %s)", txt.Clamp(k, 40), strings.Join(known, ", "))
		}
	}
	return nil
}

// expand fills each ${NAME} in the server's url, headers, args and env with
// the bot's environment variable NAME, so a token can stay out of the file.
// One that isn't set is an error naming it: never an empty token sent.
func (s *server) expand() (err error) {
	fill := func(p *string) {
		if err != nil {
			return
		}
		*p = envPattern.ReplaceAllStringFunc(*p, func(m string) string {
			v, ok := os.LookupEnv(m[2 : len(m)-1])
			if !ok && err == nil {
				err = fmt.Errorf("%s isn't set in the bot's environment", m)
			}
			return v
		})
	}
	fill(&s.URL)
	for i := range s.Args {
		fill(&s.Args[i])
	}
	for _, m := range []map[string]string{s.Headers, s.Env} {
		for k, v := range m {
			fill(&v)
			m[k] = v
		}
	}
	return err
}

// maxInstructions caps a server's own instructions in the system prompt.
const maxInstructions = 1000

// handshake is what a server says of itself in the MCP handshake.
type handshake struct {
	instructions string
	title        string // its name for people, its title or else its name; "" if neither
	version      string // the version it says it is; "" if none
	addon        bool   // it speaks signalbot's extension, at the bot's version
	subscribe    bool   // it takes resource subscriptions
	reload       bool   // an addon that takes ext.MethodReload
	ahead        bool   // an addon that takes ext.OutboxFrom
}

// botInfo is what the bot tells a server of itself in the handshake.
type botInfo struct {
	version  string   // the bot's version, "dev" if unknown
	network  string   // the chat network, as Info names it, for addons; on several, the first
	networks []string // every network, when on more than one
	addon    bool     // the server has an addon block: offer what addons get
	buttons  bool     // a network of the bot's shows buttons under a post
	keyboard bool     // a network of the bot's shows a DM's reply keyboard
	edit     bool     // a network of the bot's edits a text post in place
	deletes  bool     // a network of the bot's deletes a message of the bot's
	video    int      // the largest video an addon's post may have; 0 for none
	// editVideo is a network of the bot's replacing a post's video in place
	editVideo bool
	// editImages is one replacing a post's pictures in place
	editImages bool
	// pictures is the most an addon's post may have; 0 for none told
	pictures int
	sample   bool // the addon may ask the bot's model: offer sampling
	// dmFromGroups is the addon's dm_from_groups: a group command's
	// context may carry the sender's DM
	dmFromGroups bool
	// openRouter is the model's API being OpenRouter's, the only one where
	// a sampling request's "no reasoning" can turn reasoning off for sure
	openRouter bool
}

// initialize performs the MCP handshake, as self, offering signalbot's
// extension with the chat network the bot is on, reply watches to an
// addon, and sampling to one that may ask the model, and returns what the
// server said of itself.
func initialize(ctx context.Context, c conn, self botInfo) (handshake, error) {
	imageBytes := 0
	if self.pictures > 0 {
		imageBytes = maxGalleryBytes
	}
	caps := map[string]any{"experimental": map[string]any{
		ext.KeyAddon: ext.Capability{Version: ext.Version, Network: self.network, Networks: self.networks, WatchReplies: self.addon, WatchReactions: self.addon, Buttons: self.addon && self.buttons, Keyboard: self.addon && self.keyboard, NoReasoning: self.sample && self.openRouter, Reports: self.addon,
			DMFromGroups: self.addon && self.dmFromGroups, Edits: self.addon && self.edit, Deletes: self.addon && self.deletes, Ogg: self.addon, Video: self.video, EditVideo: self.editVideo, EditImages: self.editImages, MaxImages: self.pictures, ImageBytes: imageBytes},
	}}
	if self.sample {
		caps["sampling"] = map[string]any{}
	}
	res, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": protocol,
		"capabilities":    caps,
		"clientInfo":      map[string]string{"name": "signalbot", "version": self.version},
	})
	if err != nil {
		return handshake{}, err
	}
	var r struct {
		Instructions string `json:"instructions"`
		ServerInfo   struct {
			Name    string `json:"name"`
			Title   string `json:"title"`
			Version string `json:"version"`
		} `json:"serverInfo"`
		Capabilities struct {
			Experimental map[string]json.RawMessage `json:"experimental"`
			Resources    struct {
				Subscribe bool `json:"subscribe"`
			} `json:"resources"`
		} `json:"capabilities"`
	}
	json.Unmarshal(res, &r) // all optional; a bad result shows up in tools/list
	var offered ext.Capability
	addon := json.Unmarshal(r.Capabilities.Experimental[ext.KeyAddon], &offered) == nil && offered.Version == ext.Version
	return handshake{
		instructions: strings.TrimSpace(r.Instructions),
		title:        txt.SafeName(cmp.Or(r.ServerInfo.Title, r.ServerInfo.Name)),
		version:      txt.Clamp(txt.SafeName(r.ServerInfo.Version), 60),
		addon:        addon,
		reload:       addon && offered.Reload,
		ahead:        addon && offered.ReadAhead,
		subscribe:    r.Capabilities.Resources.Subscribe,
	}, c.notify(ctx, "notifications/initialized", nil)
}

// tool is a tool as a server lists it.
type tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"inputSchema"`
	Meta        struct {
		Visibility []string `json:"io.github.robdevops.signalbot/visibility"` // nil: ["model"]
		UI         struct {
			Visibility []string `json:"visibility"` // MCP Apps'; nil: ["model", "app"]
		} `json:"ui"`
	} `json:"_meta"`
}

// forModel reports whether the tool may be offered to the model: neither
// signalbot's visibility nor MCP Apps' leaves the model out.
func (t tool) forModel() bool {
	return (t.Meta.Visibility == nil || slices.Contains(t.Meta.Visibility, "model")) &&
		(t.Meta.UI.Visibility == nil || slices.Contains(t.Meta.UI.Visibility, "model"))
}

// forBot reports whether the bot may call the tool itself: only if
// signalbot's visibility says so (MCP Apps' "app" is a UI's, not the bot's).
func (t tool) forBot() bool { return slices.Contains(t.Meta.Visibility, "bot") }

// modelName is the name the model sees for a server's tool.
func modelName(server, tool string) string {
	n := unsafeToolChars.ReplaceAllString(server, "_") + "__" + unsafeToolChars.ReplaceAllString(tool, "_")
	return n[:min(len(n), 64)]
}

// start connects to every server, in name order, and offers each one's
// tools that its allowed_tools and blocked_tools let through, and that are
// for the model, as a tool group, named by those tools and then its chat
// commands. A server that cannot be reached is logged and left out. A tool
// named in either list that a reachable server does not have, or two tools
// that end up with the same name, is an error starting with the file's
// path: a typo in blocked_tools would otherwise leave the tool offered.
// Local servers are stopped when ctx ends, and the bot waits for them.
// While the model can't call tools, only direct commands are registered;
// with no model, no tools are offered. k keeps the addons' state, nil to
// run addons as plain servers; each addon started joins it.
func start(ctx context.Context, h feature.Host, path string, servers map[string]server, k *keeper, again *reruns, fd *feeds) (fallback func(context.Context, feature.Message) feature.Action, err error) {
	info := h.Info()
	base := botInfo{version: cmp.Or(info.Version, "dev"), network: info.Network, buttons: info.Caps.Buttons, keyboard: info.Caps.Keyboard, edit: info.Caps.Edit, deletes: info.Caps.Delete, openRouter: info.Provider == "openrouter"}
	if len(info.Networks) > 1 {
		base.networks = info.Networks
	}
	type owner struct{ server, tool string }
	taken := map[string]owner{} // the model's names for tools, and whose they are
	var cmds []string           // for the startup line
	var gates []*gate           // opened on return, so no request waits on one for good
	stateDirectory := ""        // read only with an addon, so MCP without one reads only MCP_CONFIG
	for _, s := range servers {
		if s.Addon != nil {
			stateDirectory = h.Env("STATE_DIRECTORY", "")
			break
		}
	}
	defer func() {
		for _, g := range gates {
			g.open(nil)
		}
	}()
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		cfg := servers[name]
		self := base
		if cfg.Addon != nil {
			// Sampling only where it can be answered: with a model, and
			// addon features on.
			self.addon, self.sample = true, cfg.Addon.Model != nil && info.Model != "" && k != nil
			self.dmFromGroups = cfg.Addon.DMFromGroups && k != nil
			self.video, self.editVideo = min(feature.MaxVideo, info.Caps.Video), info.Caps.EditVideo
			self.pictures, self.editImages = info.Caps.Pictures, info.Caps.EditMedia
		}
		var c conn = &httpConn{url: cfg.URL, headers: cfg.Headers, client: httpx.Client(2), bot: self}
		var gt *gate
		if cfg.Command != "" {
			s := &stdioConn{name: name, cfg: cfg, bot: self, redact: h.Redact}
			if cfg.Addon != nil {
				s.prefix, s.updated = envPrefix(name), make(chan struct{}, 1)
				s.state = addonStateDir(stateDirectory, name)
			}
			if self.sample {
				// Sampling is offered from initialize on, so its requests are
				// taken from then on, and wait for the addon to be ready.
				gt = &gate{ready: make(chan struct{})}
				gates = append(gates, gt)
				s.serveRequests(gt.sample)
			}
			c = s
		}
		listed, hs, err := connect(ctx, c, self)
		if err != nil {
			gt.open(nil)
			logx.Errorf("MCP server %s unavailable, its tools are left out: %s", name, describe(err, cfg.Addon != nil))
			if s, ok := c.(*stdioConn); ok {
				s.halt() // nothing would use it, or restart it
			}
			delete(servers, name) // so no key of its keyboard sends a command it never registered
			continue
		}
		logx.Noticef("MCP server %s: version %s", name, cmp.Or(hs.version, "unknown"))
		for list, names := range map[string][]string{"allowed_tools": cfg.AllowedTools, "blocked_tools": cfg.BlockedTools} {
			for _, want := range names {
				if !slices.ContainsFunc(listed, func(t tool) bool { return t.Name == want }) {
					return nil, fmt.Errorf("%s: MCP server %q: %s names %q, which the server doesn't have; its tools are: %s",
						path, name, list, txt.Clamp(want, 64), toolList(listed))
				}
			}
		}
		var a *addon
		switch {
		case cfg.Addon == nil:
		case !hs.addon:
			logx.Warnf("MCP server %s has an addon block but doesn't speak signalbot's addon extension (version %d), so it runs as a plain server", name, ext.Version)
		case k != nil:
			bot, only := map[string]bool{}, map[string]bool{}
			for _, t := range listed {
				if t.forBot() {
					bot[t.Name] = true
					only[t.Name] = !t.forModel()
				}
			}
			a = newAddon(name, cmp.Or(cfg.Name, hs.title, name), *cfg.Addon, k.doc.Secret, c, bot)
			a.only = only
			a.host, a.changed, a.dirty = h, k.changed, c.(*stdioConn).updated
			a.networks = len(info.Networks) > 1
			a.restore(k.doc.Addons[name])
			if a.cfg.DMFromGroups && slices.Contains(a.cfg.Chats, "all") {
				logx.Warnf("MCP server %s: dm_from_groups with chats \"all\" gives no DM pass: only people <NETWORK>_DM_USERS lets DM the bot get the DM; list the groups or channels by ID", name)
			}
			gt.open(a)
			k.addons = append(k.addons, a)
		}
		gt.open(nil) // a plain server: its requests are refused
		g := feature.ToolGroup{
			System:   instructions(cfg.Instructions, hs.instructions),
			Keywords: keywords(cfg.Keywords),
		}
		models := map[string]string{} // the model's name for each offered tool, by the server's
		for _, t := range listed {
			if info.Model == "" || !t.forModel() ||
				cfg.AllowedTools != nil && !slices.Contains(cfg.AllowedTools, t.Name) || slices.Contains(cfg.BlockedTools, t.Name) {
				continue
			}
			model := modelName(name, t.Name)
			if o, ok := taken[model]; ok {
				if o.server == name {
					return nil, fmt.Errorf("%s: MCP server %q: tools %q and %q both become %q for the model; block one", path, name, o.tool, t.Name, model)
				}
				return nil, fmt.Errorf("%s: MCP server %q: tool %q becomes %q for the model, as does server %q's tool %q; block one",
					path, name, t.Name, model, o.server, o.tool)
			}
			taken[model], models[t.Name] = owner{name, t.Name}, model
			if again != nil && cfg.Addon == nil {
				again.tools[name+"/"+t.Name] = true
			}
			g.Names = append(g.Names, t.Name)
			g.Tools = append(g.Tools, feature.Tool{Name: model, Description: t.Description, Schema: t.Schema,
				Run: func(ctx context.Context, args string) (string, []feature.Picture, error) {
					out, pics, err := call(ctx, c, t.Name, args)
					if again != nil && cfg.Addon == nil { // a plain server's chart: 🔄 under it, if it is the answer's one picture
						for i := range pics {
							pics[i].Post = again.toolChart(name, t.Name, args)
						}
					}
					return out, pics, err
				}})
		}
		label := name
		if !strings.Contains(strings.ToLower(name), "mcp") {
			label += " MCP" // so the intro and the log show it is an MCP server
		}
		if len(g.Names) > 0 { // before its commands join them: one line per server
			logx.Noticef("%s: %s", label, strings.Join(g.Names, ", "))
		}
		if a != nil {
			logx.Noticef("%s: an addon, with tools for the bot: %s", label, cmp.Or(strings.Join(slices.Sorted(maps.Keys(a.bot)), ", "), "none"))
		}
		list := "" // with no tools, its commands are listed under its label
		if len(g.Tools) == 0 {
			list = label
		}
		var own []string       // its chat commands, as "/name"
		var plain *plainDirect // a server without an addon block; one whose addon features are off has no direct commands
		if cfg.Addon == nil {
			plain = newPlainDirect(h, name, cmp.Or(cfg.Name, hs.title, name), c, again)
			plain.silent, plain.linkTexts, plain.hidden = cfg.Silent, cfg.LinkTexts, map[string]bool{}
			for _, t := range listed {
				if !t.forModel() {
					plain.hidden[t.Name] = true // may be a result's onPress
				}
			}
		}
		has := map[string]bool{}
		for _, t := range listed {
			has[t.Name] = true
		}
		if plain != nil && again != nil { // its charts in the model's answers are drawn again by its tools
			again.charts[name] = func(ctx context.Context, tool string, args map[string]any) feature.Action {
				if !has[tool] {
					return feature.Action{}
				}
				return plain.draw(ctx, tool, args)
			}
		}
		for _, n := range slices.Sorted(maps.Keys(cfg.ChatCommands)) {
			cc := cfg.ChatCommands[n]
			if !cc.Direct && !info.CallsTools {
				continue // a command would force a tool the model can't call
			}
			var rows [][]feature.Key // the keyboard its direct replies bring, if it has keys
			if len(cfg.Keyboard) > 0 {
				rows = keyRows(h, servers)
			}
			if cmd := command(h, name, list, n, cc, models, a, plain, has, feature.Markup{Silent: cfg.Silent, LinkTexts: cfg.LinkTexts}, rows); cmd != "" {
				own = append(own, cmd)
			}
		}
		if plain != nil && plain.unknown != nil { // at most one server's (load)
			fallback = plain.unknown
		}
		if cfg.Feed != nil && fd != nil {
			if cmd := fd.add(name, list, cmp.Or(cfg.Name, hs.title, name), *cfg.Feed, c, has, cfg.LinkTexts); cmd != "" {
				own = append(own, cmd)
			}
		}
		slices.Sort(own)
		cmds = append(cmds, own...)
		switch {
		case len(g.Tools) > 0:
			all := strings.Join(append(g.Names, own...), ", ")
			g.Listing = name + ": " + all
			g.Names = []string{"**" + label + "**: " + all} // grouped by server in {tools}, in Markdown
			h.OfferTools(g)
		case len(own) > 0: // no group to list them in
			// {tools} lists only groups with tools, so the intro names these
			// in a line of their own, as it does a group's.
			h.IntroLine("**"+label+"**: "+strings.Join(own, ", "), false)
		}
		if a != nil {
			c.(*stdioConn).ready, c.(*stdioConn).exited = a.ready, a.exited
			a.ready(ctx, hs)
			h.Go(a.work)
			h.Go(a.readOutbox)
		}
		if s, ok := c.(*stdioConn); ok {
			h.Go(func(context.Context) { s.supervise(ctx) })
		}
	}
	if len(cmds) > 0 {
		logx.Noticef("chat commands: %s", strings.Join(cmds, ", "))
	}
	return fallback, nil
}

// describe is err for the log: for an addon, only its code, never the
// server's own text.
func describe(err error, addon bool) string {
	if addon {
		return errCode(err)
	}
	return err.Error()
}

// toolList names a server's tools, the first 20 and then "…".
func toolList(tools []tool) string {
	var names []string
	for _, t := range tools[:min(len(tools), 20)] {
		names = append(names, txt.Clamp(t.Name, 64))
	}
	if len(tools) > 20 {
		names = append(names, "…")
	}
	return cmp.Or(strings.Join(names, ", "), "none")
}

// instructions is a server's system-prompt line: its config's
// "instructions" if set (even to ""), otherwise the server's own, capped.
func instructions(cfg *string, own string) string {
	if cfg != nil {
		return strings.TrimSpace(*cfg)
	}
	return txt.Clamp(own, maxInstructions)
}

// keywords is a pattern matching any of words as a whole word, ignoring
// capitals; nil without words.
func keywords(words []string) *regexp.Regexp {
	var alts []string
	for _, w := range words {
		if w = strings.TrimSpace(w); w != "" {
			alts = append(alts, regexp.QuoteMeta(w))
		}
	}
	if len(alts) == 0 {
		return nil
	}
	return regexp.MustCompile(`(?i)\b(?:` + strings.Join(alts, "|") + `)\b`)
}

// command registers chat command n of a server on h and returns it as
// "/name". A direct one calls a tool of a, the server as an addon, that the
// bot may call; any other has the model call a tool it is offered. One that
// can't be used (such a tool missing, or a bad or taken name) is logged and
// skipped, returning "". With silent, a direct one's answer notifies no
// one, where the network can send it so.
func command(h feature.Host, server, label, n string, c chatCommand, models map[string]string, a *addon, plain *plainDirect, has map[string]bool, base feature.Markup, rows [][]feature.Key) string {
	name := strings.ToLower(strings.TrimPrefix(n, "/"))
	model, offered := models[c.Tool]
	switch {
	case c.Direct && a == nil && plain == nil:
		logx.Warnf("MCP server %s: chat command /%s is direct, but the server's addon features are off; skipped", server, txt.Clamp(name, 40))
		return ""
	case c.Direct && a == nil && c.Tool != "" && !has[c.Tool]:
		logx.Warnf("MCP server %s: chat command /%s names tool %q, which the server doesn't have; skipped", server, txt.Clamp(name, 40), txt.Clamp(c.Tool, 64))
		return ""
	case c.Direct && a == nil:
	case c.Direct && !a.bot[c.Tool]:
		logx.Warnf("MCP server %s: chat command /%s names tool %q, which the bot may not call; skipped", server, txt.Clamp(name, 40), txt.Clamp(c.Tool, 64))
		return ""
	case !c.Direct && !offered:
		logx.Warnf("MCP server %s: chat command /%s names tool %q, which isn't offered; skipped", server, txt.Clamp(name, 40), txt.Clamp(c.Tool, 64))
		return ""
	}
	bare := "Put what you want after it, like /" + name + " <your request>."
	if ex := strings.TrimRight(strings.TrimSpace(c.Example), "."); ex != "" {
		bare += " Try: " + ex + "."
	}
	if !c.Direct {
		bare += " Or just ask me in plain words."
	}
	var aliases []string // the other names taken, as "/name", set before the bot runs
	run := func(ctx context.Context, m feature.Message, args string) feature.Action {
		var act feature.Action
		help := c.Help != "" && strings.EqualFold(args, "help")
		why := ""
		if c.Allowed != nil && !help { // help is open to anyone, with no lookup
			why = refusal(ctx, h, m, name, c.allowed)
		}
		switch {
		case help:
			act = feature.Action{Answer: helpText(name, c.Help, aliases)}
		case why != "":
			act = undelivered(h, m, name, why)
		case c.RequireArg && args == "":
			act = undelivered(h, m, name, bare)
		case c.Direct && a == nil:
			act = plain.run(ctx, m, name, c, args)
		case c.Direct:
			act = a.direct(ctx, m, name, c, args)
		default:
			return feature.Action{ToolChoice: model}
		}
		act.Markup.Silent = act.Markup.Silent || base.Silent
		act.Markup.LinkTexts = act.Markup.LinkTexts || base.LinkTexts
		if c.Direct && !help && why == "" {
			act = withKeys(h, m, act, rows)
		}
		return act
	}
	about, _, _ := strings.Cut(strings.TrimSpace(c.Help), "\n")
	if err := h.Command(feature.Command{Name: name, About: txt.Clamp(strings.TrimSpace(about), maxAbout), Label: label}, run); err != nil {
		logx.Warnf("MCP server %s: chat command skipped: %v", server, err)
		return ""
	}
	if c.Direct && a != nil {
		a.cmds[name] = run // what a DM pass lets its holder run
	}
	if c.Fallback && c.Direct && a == nil {
		plain.unknown = func(ctx context.Context, m feature.Message) feature.Action {
			word, args, ok := feature.ParseCommand(m.Text)
			switch {
			case !ok || !m.Addressed || !tickerLike.MatchString(word) || notTickers[word]:
				return feature.Action{} // left to the bot, as an unknown word
			case c.Allowed != nil && refusal(ctx, h, m, name, c.allowed) != "":
				return feature.Action{} // not theirs to run: as if unknown, naming no command they didn't type
			}
			act := plain.fallback(ctx, m, name, c, strings.TrimSpace(word+" "+args))
			if !act.IsZero() {
				act.Markup.Silent = act.Markup.Silent || base.Silent
				act.Markup.LinkTexts = act.Markup.LinkTexts || base.LinkTexts
				act = withKeys(h, m, act, rows)
			}
			return act
		}
	}
	for _, alias := range c.Aliases {
		alias = strings.ToLower(strings.TrimPrefix(alias, "/"))
		// Hidden: the menus list the command once, by its own name.
		if err := h.Command(feature.Command{Name: alias, Hidden: true}, run); err != nil {
			logx.Warnf("MCP server %s: alias of /%s skipped: %v", server, txt.Clamp(name, 40), err)
			continue
		}
		aliases = append(aliases, "/"+alias)
		if c.Direct && a != nil {
			a.cmds[alias] = run
		}
	}
	if c.Direct && plain != nil && plain.again != nil {
		plain.again.add(plain, name, c)
	}
	return "/" + name
}

// tickerLike is a /word a fallback command takes: up to 32 letters, digits,
// and the . - ^ = that tickers hold (BRK.B, ^GSPC, EURUSD=X); any other is
// left to the model.
var tickerLike = regexp.MustCompile(`^[\p{L}\p{N}.^=-]{1,32}$`)

// notTickers are /words a fallback never takes: a chat network's own
// (Telegram's Start button sends /start), and the bot's commands that leave
// "/usage this month" to the model.
var notTickers = map[string]bool{"start": true, "stop": true, "help": true, "settings": true, "menu": true, "cancel": true,
	"usage": true, "credits": true, "tokens": true, "intro": true}

// maxAbout caps a command's menu description, in characters: Discord's
// limit, the shortest of the networks'.
const maxAbout = 100

// undelivered answers m, /name, with why it can't run: in the chat when
// typed; when a schedule ran it (m.Delivered), nothing there, and why goes
// to the schedule's owner by DM.
func undelivered(h feature.Host, m feature.Message, name, why string) feature.Action {
	if !m.Delivered {
		return feature.Action{Answer: why}
	}
	if m.Sender != "" {
		h.Post(feature.Post{Chat: feature.Chat{User: m.Sender}, Text: "Your scheduled /" + name + " didn't post: " + why})
	}
	return feature.Action{Done: true}
}

// helpText is /name's answer to "/name help": its help, and its other
// names, if it has any.
func helpText(name, help string, aliases []string) string {
	text := strings.TrimSpace(help)
	if len(aliases) > 0 {
		text += "\n\n/" + name + " is also " + strings.Join(aliases, ", ") + "."
	}
	return text
}

// refusal is why m's sender may not run /name, as p says, or "" if they
// may: listed, or, if p lets admins or mods, one of the group's, or, in a
// DM, of a group they share with the bot.
func refusal(ctx context.Context, h feature.Host, m feature.Message, name string, p allow.Policy) string {
	failed := false
	role := func() (admin, mod bool) {
		gs, err := h.Groups(ctx, m.Sender)
		if err != nil {
			logx.Ctx(ctx).Warnf("listing groups failed: %v", err)
			failed = true
			return false, false
		}
		for _, g := range gs {
			// In a DM, any group; else this one, or the group of its topic or
			// thread (a Telegram forum topic's "group/topic", a Slack thread's
			// "channel/ts").
			if m.Chat.GroupID == "" || g.ID == m.Chat.GroupID || strings.HasPrefix(m.Chat.GroupID, g.ID+"/") {
				admin, mod = admin || g.Admin, mod || g.Mod
			}
		}
		return admin, mod
	}
	switch {
	case p.Allows(role, h.IDs(m.Sender)...):
		return ""
	case failed:
		return "Sorry, I couldn't check who may use /" + name + " right now."
	case p.Who() == "":
		return "/" + name + " isn't open to you."
	case m.Chat.GroupID != "":
		return "Only this group's " + p.Who() + " can use /" + name + "."
	}
	return "Only " + p.Who() + " of a group I'm in can use /" + name + "."
}

// connect starts the server, initializes it, and lists its tools by name,
// all of them, whoever they are for.
func connect(ctx context.Context, c conn, self botInfo) ([]tool, handshake, error) {
	ctx2, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if s, ok := c.(*stdioConn); ok {
		if err := s.start(ctx); err != nil {
			return nil, handshake{}, err
		}
	}
	hs, err := initialize(ctx2, c, self)
	if err != nil {
		return nil, handshake{}, err
	}
	var tools []tool
	cursor := ""
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		res, err := c.call(ctx2, "tools/list", params)
		if err != nil {
			return nil, handshake{}, err
		}
		var page struct {
			Tools      []tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(res, &page); err != nil {
			return nil, handshake{}, fmt.Errorf("tools/list: %v", err)
		}
		tools = append(tools, page.Tools...)
		if cursor = page.NextCursor; cursor == "" {
			slices.SortFunc(tools, func(a, b tool) int { return strings.Compare(a.Name, b.Name) })
			return slices.CompactFunc(tools, func(a, b tool) bool { return a.Name == b.Name }), hs, nil
		}
	}
}

// call runs a server's tool with the JSON arguments the model wrote, and
// returns the text to give back to the model and any pictures to send to
// the chat. err is for the log only, and never holds the arguments or the
// result.
func call(ctx context.Context, c conn, name, arguments string) (string, []feature.Picture, error) {
	args := map[string]any{}
	if strings.TrimSpace(arguments) != "" {
		if json.Unmarshal([]byte(arguments), &args) != nil {
			return "error: the arguments were not a JSON object", nil, errors.New("invalid arguments")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	res, err := c.call(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		if re, ok := errors.AsType[*rpcError](err); ok {
			return "error: " + txt.Clamp(re.Message, 500), nil, fmt.Errorf("rpc error %d", re.Code)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Sprintf("error: the tool didn't answer within %ds; try a narrower request or later", int(callTimeout.Seconds())), nil, err
		}
		return "error: the tool could not be reached", nil, err
	}
	var r toolResult
	if json.Unmarshal(res, &r) != nil {
		return "error: the tool sent a malformed result", nil, errors.New("malformed result")
	}
	var parts []string
	var pics []feature.Picture
	for _, p := range r.Content {
		if p.Type == "text" {
			parts = append(parts, p.Text)
			continue
		}
		data, err := base64.StdEncoding.DecodeString(p.Data)
		if err == nil {
			data, err = img.Safe(data) // its metadata, such as where a photo was taken, never sent
		}
		if p.Type == "image" && err == nil && img.Sendable(data) && len(pics) < feature.MaxPictures {
			pics = append(pics, feature.Picture{Data: data})
			parts = append(parts, "[image sent to the chat]")
		} else {
			parts = append(parts, "[non-text content omitted]")
		}
	}
	out := txt.Clamp(strings.Join(parts, "\n"), maxResult)
	if r.IsError {
		return "error: " + out, nil, errors.New("the tool reported an error")
	}
	return out, pics, nil
}

// toolResult is a tools/call result. An addon's _meta may make a watch or
// put buttons under the answer, for a direct command, or ask for a
// reaction, for a watch's call.
type toolResult struct {
	Content []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Data     string `json:"data"` // base64, for an image
		MimeType string `json:"mimeType"`
	} `json:"content"`
	IsError bool `json:"isError"`
	Meta    struct {
		Watch   *ext.Watch     `json:"io.github.robdevops.signalbot/watch"`
		React   string         `json:"io.github.robdevops.signalbot/react"`   // an emoji to put on the message
		Buttons [][]ext.Button `json:"io.github.robdevops.signalbot/buttons"` // a direct command's, under its answer
		OnPress string         `json:"io.github.robdevops.signalbot/onPress"` // the tool their presses call
		// LinkOffered, a failed DM post's report's: the addon offered the DM link instead
		LinkOffered bool `json:"io.github.robdevops.signalbot/linkOffered"`
	} `json:"_meta"`
}
