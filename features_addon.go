package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/robdevops/signalbot/internal/features/mcp/install"
)

func init() {
	commands["addon"] = func(args []string) int { return addonCmd(context.Background(), args, os.Stdout, os.Stderr) }
}

const addonUsage = `usage:
  signalbot addon list                 the add-ons there are, and which are installed
  signalbot addon install <name>       download one, check it, and add its MCP server, enabled
  signalbot addon disable <name>       turn its MCP server off
  signalbot addon enable <name>        turn it on again
flags, before or after the name:
  -dir <directory>      where add-on binaries go (default /opt/signalbot-addons)
  -config <directory>   the MCP server files: MCP_CONFIG when it is a directory, else /etc/signalbot/mcp.d
                        (/etc/signalbot-NAME/mcp.d for signalbot@NAME)
Restart signalbot after a change.`

// addonCmd runs "signalbot addon …" and gives its exit status.
func addonCmd(ctx context.Context, args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("addon", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", "/opt/signalbot-addons", "")
	config := fs.String("config", defaultConfigDir(), "")
	var pos []string
	for rest := args; ; { // flags may come after the name too
		if err := fs.Parse(rest); err != nil {
			fmt.Fprintln(errOut, addonUsage)
			return 2
		}
		if fs.NArg() == 0 {
			break
		}
		pos, rest = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
	if len(pos) == 0 || (pos[0] == "list") != (len(pos) == 1) || len(pos) > 2 || !slices.Contains([]string{"list", "install", "enable", "disable"}, pos[0]) {
		fmt.Fprintln(errOut, addonUsage)
		return 2
	}
	if c, err := filepath.Abs(*config); err == nil {
		*config = c
	}
	if err := install.CheckConfigDir(*config); err != nil {
		fmt.Fprintln(errOut, "signalbot addon:", err)
		return 1
	}
	var err error
	switch pos[0] {
	case "list":
		err = addonList(ctx, *dir, *config, out, errOut)
	case "install":
		err = addonInstall(ctx, pos[1], *dir, *config, out, errOut)
	default:
		err = addonEnable(pos[1], *config, pos[0] == "disable", out)
	}
	if err != nil {
		fmt.Fprintln(errOut, "signalbot addon:", err)
		return 1
	}
	return 0
}

// defaultConfigDir is MCP_CONFIG when it is a directory, else
// /etc/signalbot/mcp.d.
func defaultConfigDir() string {
	if c := strings.TrimSpace(os.Getenv("MCP_CONFIG")); c != "" {
		if _, err := os.Stat(c); err == nil {
			return c // a file is refused, with how to move it
		}
	}
	return "/etc/signalbot/mcp.d"
}

func index(ctx context.Context, errOut io.Writer) install.Index {
	idx, err := install.Fetch(ctx)
	if err != nil {
		fmt.Fprintf(errOut, "couldn't fetch the newest add-on list (%v), so this is the one built into signalbot\n", err)
	}
	return idx
}

func addonList(ctx context.Context, dir, config string, out, errOut io.Writer) error {
	idx := index(ctx, errOut)
	for _, n := range slices.Sorted(maps.Keys(idx)) {
		a := idx[n]
		_, state, err := install.Find(config, n)
		if err != nil {
			return err
		}
		_, binErr := os.Stat(filepath.Join(dir, a.Binary))
		status := map[install.State]string{install.NotConfigured: "not installed", install.Enabled: "enabled", install.Disabled: "disabled"}[state]
		if state != install.NotConfigured && binErr != nil {
			status += ", but " + filepath.Join(dir, a.Binary) + " is missing"
		} else if state == install.NotConfigured && binErr == nil {
			status = "downloaded, not configured"
		}
		fmt.Fprintf(out, "%-8s %-15s %s\n", n, status, a.About)
	}
	return nil
}

func addonInstall(ctx context.Context, name, dir, config string, out, errOut io.Writer) error {
	idx := index(ctx, errOut)
	a, ok := idx[name]
	if !ok {
		return fmt.Errorf("there is no add-on %q; signalbot addon list shows them", name)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	server, err := install.ServerConfig(name, a, abs)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "downloading %s from github.com/%s (nightly) …\n", a.Binary, a.Repo)
	bin, err := install.Download(ctx, a, runtime.GOOS+"-"+runtime.GOARCH)
	if err != nil {
		return err
	}
	if err := install.PutBinary(abs, a.Binary, bin); err != nil {
		return err
	}
	fmt.Fprintf(out, "checked against SHA256SUMS and installed as %s\n", filepath.Join(abs, a.Binary))
	file := filepath.Join(config, name+".json")
	switch at, state, err := install.Find(config, name); {
	case err != nil:
		return err
	case state != install.NotConfigured:
		fmt.Fprintf(out, "its MCP server is already in %s (%s), left as it is\n", at, map[install.State]string{install.Enabled: "enabled", install.Disabled: "disabled"}[state])
	default:
		if _, err := install.WriteConfig(config, name, server); err != nil {
			return err
		}
		fmt.Fprintf(out, "wrote its MCP server, enabled, to %s\n", file)
	}
	u := unitFor(config)
	fmt.Fprintln(out, "\nNext:")
	for _, k := range slices.Sorted(maps.Keys(a.Env)) {
		fmt.Fprintf(out, "- Set %s in %s's environment (%s): %s\n", k, u.name, u.env, a.Env[k])
	}
	fmt.Fprintf(out, "- It answers in every group (\"chats\": [\"all\"]); list group IDs there in %s to limit it.\n", file)
	for _, n := range a.Notes {
		fmt.Fprintln(out, "-", strings.ReplaceAll(n, "/var/lib/private/signalbot ", u.state+" "))
	}
	fmt.Fprintf(out, "- Make sure %s reads %s: under systemd, LoadCredential=mcp.d:%s and Environment=MCP_CONFIG=%%d/mcp.d_*.json (sudo systemctl edit %s), as the commented lines in %s show.\n", u.name, config, config, u.name, u.file)
	fmt.Fprintf(out, "- Restart it: sudo systemctl restart %s\n", u.name)
	return nil
}

// unit is the systemd unit an MCP config directory is for, and its files.
type unit struct {
	name  string // signalbot, or signalbot@NAME
	file  string // the unit file to copy from
	env   string // its environment file
	state string // its state directory
}

// unitFor is the unit that config is for: signalbot@NAME's when config is
// in /etc/signalbot-NAME, as that unit's commented lines have it, else
// signalbot's.
func unitFor(config string) unit {
	if name, ok := strings.CutPrefix(filepath.Base(filepath.Dir(config)), "signalbot-"); ok && name != "" && filepath.Dir(filepath.Dir(config)) == "/etc" {
		return unit{"signalbot@" + name, "signalbot@.service", "/etc/signalbot-" + name + ".env", "/var/lib/private/signalbot-" + name}
	}
	return unit{"signalbot", "signalbot.service", "/etc/signalbot.env", "/var/lib/private/signalbot"}
}

func addonEnable(name, config string, disable bool, out io.Writer) error {
	changed, err := install.SetDisabled(config, name, disable)
	if err != nil {
		return err
	}
	word := "enabled"
	if disable {
		word = "disabled"
	}
	if !changed {
		fmt.Fprintf(out, "%s is already %s\n", name, word)
		return nil
	}
	fmt.Fprintf(out, "%s %s; restart %s for it to take effect (sudo systemctl restart %s)\n", name, word, unitFor(config).name, unitFor(config).name)
	return nil
}
