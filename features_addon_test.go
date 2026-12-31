package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/robdevops/signalbot/internal/features/mcp/install"
)

// TestAddonCmd installs an add-on from a fake index and release, lists
// it, and disables and enables it, as "signalbot addon" does.
func TestAddonCmd(t *testing.T) {
	platform := runtime.GOOS + "-" + runtime.GOARCH
	if !slices.Contains(install.Platforms, platform) {
		t.Skip("no add-on builds for", platform)
	}
	var tgz bytes.Buffer
	zw := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(zw)
	tw.WriteHeader(&tar.Header{Name: "g-addon-" + platform + "/g", Mode: 0o755, Size: 3, Typeflag: tar.TypeReg})
	tw.Write([]byte("BIN"))
	tw.Close()
	zw.Close()
	sum := sha256.Sum256(tgz.Bytes())
	index := `{"addons": {"geo": {"repo": "r/G", "binary": "g", "about": "Geo",
		"env": {"GEO_MAPILLARY_TOKEN": "optional: a token"}, "notes": ["Add stories."],
		"server": {"command": "{dir}/g", "addon": {"chats": ["all"]}}}}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			w.Write([]byte(index))
		case "/r/G/releases/download/nightly/SHA256SUMS":
			w.Write([]byte(hex.EncodeToString(sum[:]) + "  g-addon-" + platform + ".tar.gz\n"))
		case "/r/G/releases/download/nightly/g-addon-" + platform + ".tar.gz":
			w.Write(tgz.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	oldIndex, oldRelease := install.IndexURL, install.ReleaseURL
	install.IndexURL = srv.URL + "/index.json"
	install.ReleaseURL = func(repo, tag, file string) string {
		return srv.URL + "/" + repo + "/releases/download/" + tag + "/" + file
	}
	defer func() { install.IndexURL, install.ReleaseURL = oldIndex, oldRelease }()

	tmp := t.TempDir()
	dir, config := filepath.Join(tmp, "bin"), filepath.Join(tmp, "mcp.d")
	run := func(args ...string) (string, string, int) {
		var out, errOut bytes.Buffer
		code := addonCmd(context.Background(), append(args, "-dir", dir, "-config", config), &out, &errOut)
		return out.String(), errOut.String(), code
	}
	if out, _, code := run("list"); code != 0 || !strings.Contains(out, "geo      not installed   Geo") {
		t.Fatalf("list: %d %q", code, out)
	}
	out, errOut, code := run("install", "geo")
	if code != 0 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	for _, want := range []string{"Set GEO_MAPILLARY_TOKEN in signalbot's environment", "- Add stories.", "wrote its MCP server, enabled, to " + filepath.Join(config, "geo.json"), "restart signalbot"} {
		if !strings.Contains(out, want) {
			t.Errorf("install's output has no %q:\n%s", want, out)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "g")); string(b) != "BIN" {
		t.Errorf("binary %q", b)
	}
	if out, _, _ := run("list"); !strings.Contains(out, "geo      enabled") {
		t.Errorf("list after install: %q", out)
	}
	if out, _, _ := run("install", "geo"); !strings.Contains(out, "already in") {
		t.Errorf("a second install keeps the config: %q", out)
	}
	if out, _, code := run("disable", "geo"); code != 0 || !strings.Contains(out, "geo disabled") {
		t.Errorf("disable: %d %q", code, out)
	}
	if out, _, _ := run("list"); !strings.Contains(out, "geo      disabled") {
		t.Errorf("list after disable: %q", out)
	}
	if out, _, code := run("enable", "geo"); code != 0 || !strings.Contains(out, "geo enabled") {
		t.Errorf("enable: %d %q", code, out)
	}
	if _, errOut, code := run("install", "nope"); code != 1 || !strings.Contains(errOut, `no add-on "nope"`) {
		t.Errorf("an unknown add-on: %d %q", code, errOut)
	}
	for _, args := range [][]string{{}, {"list", "x"}, {"install"}, {"remove", "geo"}, {"install", "a", "b"}, {"-bad"}} {
		if _, errOut, code := run(args...); code != 2 || !strings.HasPrefix(errOut, "usage:") {
			t.Errorf("%q: %d %q", args, code, errOut)
		}
	}
	own, other := filepath.Join(config, "geo.json"), filepath.Join(config, "servers.json")
	os.Rename(own, other)
	if out, _, code := run("install", "geo"); code != 0 || !strings.Contains(out, "list group IDs there in "+other) {
		t.Errorf("a server in another file: %d %q", code, out)
	}
	os.Rename(other, own)
	os.WriteFile(own, []byte(`{"mcpServers": {"other": {"command": "x"}}}`), 0o600)
	if out, errOut, code := run("install", "geo"); code != 1 || strings.Contains(out, "wrote") || !strings.Contains(errOut, own+" is there already") {
		t.Errorf("its file holds another server: %d %q %q", code, out, errOut)
	}
	config = own
	if _, errOut, code := run("list"); code != 1 || !strings.Contains(errOut, "is a file") {
		t.Errorf("a file as the config: %d %q", code, errOut)
	}
}

func TestUnitFor(t *testing.T) {
	for config, want := range map[string]unit{
		"/etc/signalbot/mcp.d":      {"signalbot", "signalbot.service", "/etc/signalbot.env", "/var/lib/private/signalbot"},
		"/etc/signalbot-main/mcp.d": {"signalbot@main", "signalbot@.service", "/etc/signalbot-main.env", "/var/lib/private/signalbot-main"},
		"/srv/signalbot-main/mcp.d": {"signalbot", "signalbot.service", "/etc/signalbot.env", "/var/lib/private/signalbot"},
		"/etc/signalbot-/mcp.d":     {"signalbot", "signalbot.service", "/etc/signalbot.env", "/var/lib/private/signalbot"},
	} {
		if got := unitFor(config); got != want {
			t.Errorf("unitFor(%s) = %+v, want %+v", config, got, want)
		}
	}
}
