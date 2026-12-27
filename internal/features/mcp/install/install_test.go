package install

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// entry is one file in a test tarball.
type entry struct {
	name, body string
	typ        byte
}

func tarball(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o755, Size: int64(len(e.body)), Typeflag: e.typ}
		if e.typ == 0 {
			h.Typeflag = tar.TypeReg
		}
		switch h.Typeflag {
		case tar.TypeSymlink:
			h.Size, h.Linkname = 0, "/etc/passwd"
		case tar.TypeDir:
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

// release serves a release's files, by name, at ReleaseURL, and the
// index at IndexURL, for the test.
func release(t *testing.T, index string, files map[string][]byte) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.json" && index != "" {
			w.Write([]byte(index))
			return
		}
		if b, ok := files[strings.TrimPrefix(r.URL.Path, "/robdevops/X/releases/download/nightly/")]; ok {
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	oldIndex, oldRelease := IndexURL, ReleaseURL
	IndexURL = srv.URL + "/index.json"
	ReleaseURL = func(repo, tag, file string) string {
		return srv.URL + "/" + repo + "/releases/download/" + tag + "/" + file
	}
	t.Cleanup(func() { IndexURL, ReleaseURL = oldIndex, oldRelease })
}

func sums(files map[string][]byte) []byte {
	var b strings.Builder
	for name, data := range files {
		s := sha256.Sum256(data)
		b.WriteString(hex.EncodeToString(s[:]) + "  " + name + "\n")
	}
	return []byte(b.String())
}

var testAddon = Addon{Repo: "robdevops/X", Binary: "x", Server: json.RawMessage(`{"command": "{dir}/x"}`)}

func TestEmbedded(t *testing.T) {
	idx := Embedded()
	for _, name := range []string{"geo", "songs", "quiz", "story"} {
		if a, ok := idx[name]; !ok || !strings.Contains(string(a.Server), `"{dir}/`+a.Binary+`"`) {
			t.Errorf("%s: %+v", name, a)
		}
	}
	if _, ok := idx["geo"].Env["GEO_MAPILLARY_TOKEN"]; !ok {
		t.Error("geo should say to set GEO_MAPILLARY_TOKEN")
	}
}

func TestParse(t *testing.T) {
	for _, bad := range []string{
		`{}`,
		`{"addons": {"../x": {"repo": "a/b", "binary": "x", "server": {"command": "c"}}}}`,
		`{"addons": {"x": {"repo": "a/../b", "binary": "x", "server": {"command": "c"}}}}`,
		`{"addons": {"x": {"repo": "ab", "binary": "x", "server": {"command": "c"}}}}`,
		`{"addons": {"x": {"repo": "a/b", "binary": "../x", "server": {"command": "c"}}}}`,
		`{"addons": {"x": {"repo": "a/b", "binary": "x", "server": {}}}}`,
		`{"addons": {"x": {"repo": "a/b", "binary": "x", "server": "c"}}}`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
}

func TestFetch(t *testing.T) {
	release(t, `{"addons": {"new": {"repo": "a/b", "binary": "n", "server": {"command": "{dir}/n"}}}}`, nil)
	if idx, err := Fetch(context.Background()); err != nil || len(idx) != 1 || idx["new"].Binary != "n" {
		t.Fatalf("fetched: %+v, %v", idx, err)
	}
	release(t, `{"addons": {}}`, nil)
	if idx, err := Fetch(context.Background()); err == nil || idx["geo"].Binary != "geoguess" {
		t.Fatalf("a bad index falls back to the built-in one: %v, %v", idx, err)
	}
	release(t, "", nil)
	if idx, err := Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "404") || idx["geo"].Binary != "geoguess" {
		t.Fatalf("a failed fetch falls back to the built-in one: %v", err)
	}
}

func TestDownload(t *testing.T) {
	ctx := context.Background()
	good := tarball(t, entry{name: "x-addon-linux-amd64/", typ: tar.TypeDir}, entry{name: "x-addon-linux-amd64/README.md", body: "r"}, entry{name: "x-addon-linux-amd64/x", body: "BIN"})
	files := map[string][]byte{"x-addon-linux-amd64.tar.gz": good}
	files["SHA256SUMS"] = sums(files)
	release(t, "", files)
	if bin, err := Download(ctx, testAddon, "linux-amd64"); err != nil || string(bin) != "BIN" {
		t.Fatalf("download: %q, %v", bin, err)
	}
	if _, err := Download(ctx, testAddon, "darwin-arm64"); err == nil || !strings.Contains(err.Error(), "linux-amd64 and linux-arm64") {
		t.Errorf("another platform: %v", err)
	}
	if _, err := Download(ctx, testAddon, "linux-arm64"); err == nil || !strings.Contains(err.Error(), "no sum for x-addon-linux-arm64.tar.gz") {
		t.Errorf("no sum: %v", err)
	}
	files["x-addon-linux-amd64.tar.gz"] = tarball(t, entry{name: "x-addon-linux-amd64/x", body: "EVIL"})
	if _, err := Download(ctx, testAddon, "linux-amd64"); err == nil || !strings.Contains(err.Error(), "doesn't match its SHA256SUMS") {
		t.Errorf("a changed tarball: %v", err)
	}
	for why, tgz := range map[string][]byte{
		"unsafe path":          tarball(t, entry{name: "../x", body: "B"}),
		"unsafe path ":         tarball(t, entry{name: "/x", body: "B"}),
		"isn't a regular file": tarball(t, entry{name: "x-addon-linux-amd64/x", typ: tar.TypeSymlink}),
		"has no x":             tarball(t, entry{name: "x-addon-linux-amd64/y", body: "B"}),
	} {
		delete(files, "SHA256SUMS")
		files["x-addon-linux-amd64.tar.gz"] = tgz
		files["SHA256SUMS"] = sums(map[string][]byte{"x-addon-linux-amd64.tar.gz": tgz})
		if _, err := Download(ctx, testAddon, "linux-amd64"); err == nil || !strings.Contains(err.Error(), strings.TrimSpace(why)) {
			t.Errorf("%s: %v", why, err)
		}
	}
}

// TestDownloadOldName: a release whose names don't say "addon" still
// installs, and the new name wins where a release has both.
func TestDownloadOldName(t *testing.T) {
	ctx := context.Background()
	files := map[string][]byte{"x-linux-amd64.tar.gz": tarball(t, entry{name: "x-linux-amd64/x", body: "OLD"})}
	files["SHA256SUMS"] = sums(files)
	release(t, "", files)
	if bin, err := Download(ctx, testAddon, "linux-amd64"); err != nil || string(bin) != "OLD" {
		t.Fatalf("the old name: %q, %v", bin, err)
	}
	delete(files, "SHA256SUMS")
	files["x-addon-linux-amd64.tar.gz"] = tarball(t, entry{name: "x-addon-linux-amd64/x", body: "NEW"})
	files["SHA256SUMS"] = sums(files)
	if bin, err := Download(ctx, testAddon, "linux-amd64"); err != nil || string(bin) != "NEW" {
		t.Fatalf("both names: %q, %v", bin, err)
	}
}

func TestPutBinary(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	for _, body := range []string{"one", "two"} {
		if err := PutBinary(dir, "x", []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	fi, err := os.Stat(filepath.Join(dir, "x"))
	if b, _ := os.ReadFile(filepath.Join(dir, "x")); err != nil || string(b) != "two" || fi.Mode().Perm() != 0o755 {
		t.Fatalf("%q, %v", b, fi.Mode())
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

func TestConfig(t *testing.T) {
	config := filepath.Join(t.TempDir(), "mcp.d")
	data, err := ServerConfig("x", testAddon, `/opt/a "b"`)
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Servers map[string]struct {
			Command  string `json:"command"`
			Disabled bool   `json:"disabled"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &f); err != nil || f.Servers["x"].Command != `/opt/a "b"/x` || f.Servers["x"].Disabled {
		t.Fatalf("%s: %v", data, err)
	}
	if wrote, err := WriteConfig(config, "x", data); !wrote || err != nil {
		t.Fatal(wrote, err)
	}
	p := filepath.Join(config, "x.json")
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v, %v", fi.Mode(), err)
	}
	if di, _ := os.Stat(config); di.Mode().Perm() != 0o700 {
		t.Errorf("directory mode %v", di.Mode())
	}
	if _, state, _ := Find(config, "x"); state != Enabled {
		t.Errorf("state %v", state)
	}
	os.WriteFile(p, []byte("edited"), 0o600)
	if wrote, err := WriteConfig(config, "x", data); wrote || err != nil {
		t.Fatal("an existing file must be kept", wrote, err)
	}
	if b, _ := os.ReadFile(p); string(b) != "edited" {
		t.Errorf("overwritten: %s", b)
	}
	if _, err := WriteConfig(p, "x", data); err == nil || !strings.Contains(err.Error(), "is a file") {
		t.Errorf("a file as the config: %v", err)
	}
}

func TestSetDisabled(t *testing.T) {
	config := t.TempDir()
	// The owner's file, with its own layout, several servers and no
	// "disabled" for the one changed.
	mine := "{\n  \"other\": 1,\n  \"mcpServers\": {\n    \"a\": {\"url\": \"u\", \"disabled\": false},\n    \"geo\": {\n      \"command\": \"/x\"\n    },\n    \"z\": {\"disabled\" : true,\"url\":\"u\"}\n  }\n}\n"
	p := filepath.Join(config, "servers.json")
	os.WriteFile(p, []byte(mine), 0o640)
	os.WriteFile(filepath.Join(config, "notes.txt"), []byte("not a server file"), 0o600)
	read := func() string { b, _ := os.ReadFile(p); return string(b) }
	if changed, err := SetDisabled(config, "geo", false); changed || err != nil {
		t.Fatal("already enabled", changed, err)
	}
	if changed, err := SetDisabled(config, "geo", true); !changed || err != nil {
		t.Fatal(changed, err)
	}
	want := strings.Replace(mine, "\"geo\": {\n", "\"geo\": {\"disabled\": true,\n", 1)
	if got := read(); got != want {
		t.Fatalf("inserted:\n%s", got)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o640 {
		t.Errorf("mode %v", fi.Mode())
	}
	if _, state, _ := Find(config, "geo"); state != Disabled {
		t.Errorf("state %v", state)
	}
	if changed, err := SetDisabled(config, "geo", true); changed || err != nil {
		t.Fatal("already disabled", changed, err)
	}
	SetDisabled(config, "geo", false)
	if got := read(); got != strings.Replace(want, `"disabled": true`, `"disabled": false`, 1) {
		t.Fatalf("replaced:\n%s", got)
	}
	SetDisabled(config, "z", false)
	SetDisabled(config, "a", true)
	if got := read(); !strings.Contains(got, `"z": {"disabled" : false,"url":"u"}`) || !strings.Contains(got, `"a": {"url": "u", "disabled": true}`) {
		t.Fatalf("others:\n%s", got)
	}
	os.WriteFile(filepath.Join(config, "e.json"), []byte(`{"mcpServers":{"e":{}}}`), 0o600)
	SetDisabled(config, "e", true)
	if b, _ := os.ReadFile(filepath.Join(config, "e.json")); string(b) != `{"mcpServers":{"e":{"disabled": true}}}` {
		t.Errorf("an empty server: %s", b)
	}
	if _, err := SetDisabled(config, "nope", true); err == nil {
		t.Error("an unknown server must be an error")
	}
	os.WriteFile(filepath.Join(config, "bad.json"), []byte(`{"mcpServers": [`), 0o600)
	if _, err := SetDisabled(config, "nope", true); err == nil || !strings.Contains(err.Error(), "bad.json") {
		t.Errorf("a broken file is named: %v", err)
	}
}
