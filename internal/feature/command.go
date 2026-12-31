package feature

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
)

var validName = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// Command is a chat command, and how it shows in the networks' command
// menus (Telegram's "/" menu, Discord's slash commands, Slack's manifest).
type Command struct {
	Name   string // 1 to 32 lowercase letters, digits, _ or -, without the "/"
	About  string // what it does; "" for its Label, or, with none, its name
	Label  string // its line in the prompt's list of what the bot has, "**label**: /a, /b", so the model can point a near-miss to it; "" for one its feature's ToolGroup names
	Hidden bool   // another name for a listed command: recognised, but left out of menus a person picks from
}

// Commands is the commands taken on one host, for its Command: Take checks
// a name and refuses one already taken.
type Commands struct {
	mu    sync.Mutex
	taken map[string]Command
}

// Take claims cmd's name, or says why it can't be: not a valid one, or
// already taken.
func (c *Commands) Take(cmd Command) error {
	name := cmd.Name
	if !validName.MatchString(name) {
		return fmt.Errorf("command /%s: a name is 1 to 32 lowercase letters, digits, _ or -", name)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.taken[name]; ok {
		return fmt.Errorf("command /%s is already taken", name)
	}
	if c.taken == nil {
		c.taken = map[string]Command{}
	}
	cmd.About = cmp.Or(cmd.About, cmd.Label)
	c.taken[name] = cmd
	return nil
}

// Listed is groups with cmd's name in the one for its Label, new if it is
// the label's first; as they are without a Label.
func (cmd Command) Listed(groups []ToolGroup) []ToolGroup {
	if cmd.Label == "" {
		return groups
	}
	head := "**" + cmd.Label + "**: /"
	for _, g := range groups {
		if len(g.Tools) == 0 && len(g.Names) == 1 && strings.HasPrefix(g.Names[0], head) {
			g.Names[0] += ", /" + cmd.Name
			return groups
		}
	}
	return append(groups, ToolGroup{Names: []string{head + cmd.Name}})
}

// Has reports whether name is taken.
func (c *Commands) Has(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.taken[name]
	return ok
}

// List is the commands taken, sorted by name.
func (c *Commands) List() []Command {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.SortedFunc(maps.Values(c.taken), func(a, b Command) int { return strings.Compare(a.Name, b.Name) })
}

// CommandHook is the OnMessage hook for command name: an addressed message
// that is "/name" or "/name args", the name in any case, gets fn's Action.
func CommandHook(name string, fn func(ctx context.Context, m Message, args string) Action) func(context.Context, Message) Action {
	return func(ctx context.Context, m Message) Action {
		if n, args, ok := ParseCommand(m.Text); ok && m.Addressed && n == name {
			return fn(ctx, m, args)
		}
		return Action{}
	}
}

// ParseCommand splits "/name args" into the lowercased name and the args.
func ParseCommand(text string) (name, args string, ok bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return "", "", false
	}
	name, args = text[1:], ""
	if i := strings.IndexFunc(name, unicode.IsSpace); i >= 0 {
		name, args = name[:i], strings.TrimSpace(name[i:])
	}
	return strings.ToLower(name), args, name != ""
}
