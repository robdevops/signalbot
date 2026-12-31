package arch_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robdevops/signalbot/internal/arch"
	"github.com/robdevops/signalbot/internal/bot"
	"github.com/robdevops/signalbot/internal/feature"
)

const (
	root   = "../.."
	module = "github.com/robdevops/signalbot/"
)

// goFiles is every Go file in the module, by its path from the root.
func goFiles(t *testing.T) []string {
	t.Helper()
	files, err := arch.Files(root)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		out = append(out, f.Path)
	}
	return out
}

// under reports whether p is dir or inside it.
func under(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

// Only the main package, at the module root, imports features and the chat
// network (internal/signal); a feature imports only internal/feature, kit
// and its own packages, so never internal/bot; internal/feature imports only
// its own packages and kit; internal/signal imports only those,
// internal/config and internal/bot (for Received: the network depends on
// the core, never the reverse); internal/config and kit import no other
// internal package. addon, the public package of signalbot's MCP addon
// extension that the bot and every addon written in Go share, imports
// nothing of the bot's; a feature may import it, as it may import kit.
func TestImports(t *testing.T) {
	for _, p := range goFiles(t) {
		f, err := parser.ParseFile(token.NewFileSet(), root+"/"+p, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		dir := path.Dir(p)
		own := dir // a feature's own packages: everything under internal/features/<name>
		if parts := strings.Split(dir, "/"); len(parts) >= 3 && parts[1] == "features" {
			own = strings.Join(parts[:3], "/")
		}
		for _, spec := range f.Imports {
			imp, _ := strconv.Unquote(spec.Path.Value)
			// addon is built into every addon, so it needs nothing beyond the
			// standard library, whose paths have no dot in their first part.
			if under(dir, "addon") && !strings.HasPrefix(imp, module) && strings.Contains(strings.Split(imp, "/")[0], ".") {
				t.Errorf("%s imports %s, outside the standard library", p, imp)
			}
			if !strings.HasPrefix(imp, module) {
				continue
			}
			imp = strings.TrimPrefix(imp, module)
			var ok bool
			switch {
			case under(dir, "internal/features"):
				ok = under(imp, "internal/feature") || under(imp, "internal/kit") || under(imp, own) || under(imp, "addon")
			case under(dir, "addon"):
				ok = under(imp, "addon")
			case under(dir, "internal/feature"):
				ok = under(imp, "internal/feature") || under(imp, "internal/kit")
			case under(dir, "internal/signal"), under(dir, "internal/telegram"), under(dir, "internal/discord"), under(dir, "internal/slack"):
				ok = under(imp, "internal/feature") || under(imp, "internal/kit") || imp == "internal/config" || imp == "internal/bot"
			case under(dir, "internal/kit"), dir == "internal/config":
				ok = under(imp, "internal/kit")
			default:
				ok = dir == "." || !under(imp, "internal/features") && !under(imp, "internal/signal") && !under(imp, "internal/telegram") && !under(imp, "internal/discord") && !under(imp, "internal/slack")
			}
			if !ok {
				t.Errorf("%s imports %s", p, imp)
			}
		}
	}
}

// featureWords are the names of features and words only they use.
var featureWords = regexp.MustCompile(`(?i)chart|donut|\bpies?\b|mcp|groupctx|group.?context|websearch|web.?search|\bvision\b|/intro|/schedule|imagegen|make_image|gpt-image`)

// The core never mentions a feature, so deleting one leaves it unchanged.
// The scenarios at the module root test the whole bot, features included.
func TestNoFeatureWordsInTheCore(t *testing.T) {
	for _, p := range goFiles(t) {
		core := under(p, "internal") || path.Dir(p) == "."
		scenario := strings.HasPrefix(p, "scenario_")
		if !core || scenario || under(p, "internal/features") || under(p, "internal/arch") || p == "features.go" || strings.HasPrefix(p, "features_") {
			continue
		}
		data, err := os.ReadFile(root + "/" + p)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			if w := featureWords.FindString(line); w != "" {
				t.Errorf("%s:%d mentions %q", p, i+1, w)
			}
		}
	}
	if w := featureWords.FindString("make_pie_chart, mcp, web search, Vision, /schedule"); w == "" {
		t.Error("the pattern finds nothing")
	}
}

// The ports stay few: these are the most methods and interfaces there may
// be, lowered when one goes.
func TestPortsStayFew(t *testing.T) {
	optional := 0
	for _, p := range goFiles(t) {
		if path.Dir(p) != "internal/bot" || strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), root+"/"+p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if s, ok := n.(*ast.TypeSpec); ok && s.Name.Name != "Network" && s.Name.Name != "Received" {
				if _, ok := s.Type.(*ast.InterfaceType); ok {
					optional++
				}
			}
			return true
		})
	}
	for _, c := range []struct {
		what     string
		got, max int
	}{
		{"methods of feature.Host", reflect.TypeFor[feature.Host]().NumMethod(), 35},
		{"methods of bot.Network", reflect.TypeFor[bot.Network]().NumMethod(), 17},
		{"optional network interfaces in internal/bot", optional, 10},
	} {
		if c.got > c.max {
			t.Errorf("%d %s, at most %d: make a port more generic, or let the feature do more of the work", c.got, c.what, c.max)
		}
	}
}

// No Go file, core or feature, test or not, is written for one bot built on
// signalbot: a role is an MCP server and its config, served by the
// features any bot can use.
func TestNoRolesInTheCode(t *testing.T) {
	roles := regexp.MustCompile(`(?i)ecobot|finbot|ecobridge`)
	for _, p := range goFiles(t) {
		if p == "internal/arch/arch_test.go" {
			continue
		}
		data, err := os.ReadFile(root + "/" + p)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			if w := roles.FindString(line); w != "" {
				t.Errorf("%s:%d mentions %q", p, i+1, w)
			}
		}
	}
}

// Every setting the bot reads is in docs/CONFIGURATION.md's table: each
// one its code names to Env, the core's (and number's, in config) or each
// feature's, or to allow.Live.
func TestSettingsAreDocumented(t *testing.T) {
	var settings []string
	env := regexp.MustCompile(`\b(?:Env|number|Live)\((?:[\w.]+, )?"([A-Z0-9_]+)"`)
	for _, p := range goFiles(t) {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		data, err := os.ReadFile(root + "/" + p)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range env.FindAllStringSubmatch(string(data), -1) {
			settings = append(settings, m[1])
		}
	}
	readme, err := os.ReadFile(root + "/docs/CONFIGURATION.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"MAX_CONCURRENCY", "SIGNAL_DM_USERS", "MCP_CONFIG"} { // one each from config, signal and a feature
		if !slices.Contains(settings, s) {
			t.Fatalf("%s not found in %v", s, settings)
		}
	}
	for _, s := range settings {
		if !strings.Contains(string(readme), "\n| `"+s+"` |") {
			t.Errorf("%s is not in docs/CONFIGURATION.md's table", s)
		}
	}
}

// fileImports are packages a feature may not import, under any name: they
// write files, or are the store's own parts.
var fileImports = map[string]bool{"io/ioutil": true, module + "internal/kit/fsx": true, module + "internal/kit/state": true}

// osWrites are the functions of package os that change files.
var osWrites = map[string]bool{"WriteFile": true, "Create": true, "CreateTemp": true, "OpenFile": true, "Mkdir": true,
	"MkdirAll": true, "MkdirTemp": true, "Rename": true, "Remove": true, "RemoveAll": true, "Chmod": true, "Chown": true,
	"Lchown": true, "Chtimes": true, "Symlink": true, "Link": true, "Truncate": true}

// fileWrites lists, for Go source, each way it changes files: an import of
// a package in fileImports, a dot-import of os, or any use of a function in
// osWrites through os's name, whatever that is, called or not.
func fileWrites(t *testing.T, src string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	osName := ""
	for _, spec := range f.Imports {
		imp, _ := strconv.Unquote(spec.Path.Value)
		name := path.Base(imp)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		switch {
		case fileImports[imp]:
			out = append(out, "imports "+imp)
		case imp == "os" && name == ".":
			out = append(out, "dot-imports os")
		case imp == "os":
			osName = name
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && osName != "" {
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == osName && osWrites[sel.Sel.Name] {
				out = append(out, osName+"."+sel.Sel.Name)
			}
		}
		return true
	})
	return out
}

// A feature saves only through Host.Store, so every file the bot writes is
// a named document in the state directory, listed in PRIVACY.md. (A child
// process, such as a local MCP server, can still write files: this checks
// the bot's own code.) The one exception is internal/features/mcp/install,
// which the bot never runs: "signalbot addon" runs it instead of the bot,
// as the owner, to put an addon's binary and server file where they say.
func TestFeaturesSaveOnlyThroughTheStore(t *testing.T) {
	for _, p := range goFiles(t) {
		if !under(p, "internal/features") || under(p, "internal/features/mcp/install") || strings.HasSuffix(p, "_test.go") {
			continue
		}
		data, err := os.ReadFile(root + "/" + p)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range fileWrites(t, string(data)) {
			t.Errorf("%s writes files itself (%s): use Host.Store", p, w)
		}
	}
	// ... and nothing the bot runs imports it.
	for _, p := range goFiles(t) {
		if under(p, "internal/features/mcp/install") || strings.HasSuffix(p, "_test.go") || p == "features_addon.go" {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), root+"/"+p, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range f.Imports {
			if imp, _ := strconv.Unquote(spec.Path.Value); imp == module+"internal/features/mcp/install" {
				t.Errorf("%s imports the addon installer, which only features_addon.go may", p)
			}
		}
	}
	for src, want := range map[string]int{
		"package x\nimport \"os\"\nfunc f() { os.WriteFile(\"p\", nil, 0) }":                              1,
		"package x\nimport xos \"os\"\nfunc f() { w := xos.WriteFile; _ = w; xos.Rename (\"a\", \"b\") }": 2,
		"package x\nimport \"io/ioutil\"\nvar _ = ioutil.WriteFile":                                       1,
		"package x\nimport . \"os\"\nvar _ = Getenv":                                                      1,
		"package x\nimport \"" + module + "internal/kit/fsx\"\nvar _ = fsx.WriteAtomic":                   1,
		"package x\nimport \"os\"\nfunc f() { os.ReadFile(\"p\"); os.LookupEnv(\"K\") }":                  0,
	} {
		if got := fileWrites(t, src); len(got) != want {
			t.Errorf("%q: found %v, want %d", src, got, want)
		}
	}
}
