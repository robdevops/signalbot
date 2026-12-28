// Package install installs signalbot's add-ons: it fetches each one's
// nightly build from GitHub, checks it against the release's SHA256SUMS,
// puts the binary in place and writes the add-on's MCP server into a file
// of its own in the MCP config directory, which it can later disable and
// enable again.
package install

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/robdevops/signalbot/internal/kit/fsx"
)

//go:embed index.json
var embedded []byte

// IndexURL is where the newest index is fetched from, so an add-on newer
// than this build can still be installed.
var IndexURL = "https://raw.githubusercontent.com/robdevops/signalbot/main/internal/features/mcp/install/index.json"

// ReleaseURL is where a release's files are downloaded from.
var ReleaseURL = func(repo, tag, file string) string {
	return "https://github.com/" + repo + "/releases/download/" + tag + "/" + file
}

// Client fetches the index and releases.
var Client = &http.Client{Timeout: 5 * time.Minute}

const (
	indexTimeout = 10 * time.Second
	maxIndex     = 1 << 20
	maxSums      = 1 << 20
	maxTarball   = 512 << 20
	maxBinary    = 512 << 20
)

// Addon is one entry of the index, under its MCP server's name.
type Addon struct {
	Repo   string            `json:"repo"`   // owner/name on GitHub
	Binary string            `json:"binary"` // the binary's name in its tarball and once installed
	About  string            `json:"about"`
	Env    map[string]string `json:"env,omitempty"`   // variables to set in the bot's environment, and what each is
	Notes  []string          `json:"notes,omitempty"` // shown after installing
	Server json.RawMessage   `json:"server"`          // its MCP server, with {dir} for the install directory
}

// Index is the add-ons by their MCP server names.
type Index map[string]Addon

// Parse reads an index and checks each entry has what installing needs.
func Parse(data []byte) (Index, error) {
	var f struct {
		Addons Index `json:"addons"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	if len(f.Addons) == 0 {
		return nil, errors.New("no add-ons in it")
	}
	for name, a := range f.Addons {
		var server map[string]json.RawMessage
		switch {
		case !validName(name):
			return nil, fmt.Errorf("add-on %q: the name must be letters, digits, - and _", name)
		case strings.Count(a.Repo, "/") != 1 || strings.ContainsAny(a.Repo, " ?#\\") || strings.Contains(a.Repo, ".."):
			return nil, fmt.Errorf("add-on %q: repo %q isn't owner/name", name, a.Repo)
		case !validName(a.Binary):
			return nil, fmt.Errorf("add-on %q: binary %q must be letters, digits, - and _", name, a.Binary)
		case json.Unmarshal(a.Server, &server) != nil || len(server) == 0:
			return nil, fmt.Errorf("add-on %q: server must be an object with its settings", name)
		}
	}
	return f.Addons, nil
}

func validName(s string) bool {
	return s != "" && len(s) <= 64 && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") == ""
}

// Embedded is the index built into this binary.
func Embedded() Index {
	idx, err := Parse(embedded)
	if err != nil {
		panic("addons: the built-in index.json: " + err.Error())
	}
	return idx
}

// Fetch gets the newest index, or, if that fails, gives the built-in one
// and why the fetch failed.
func Fetch(ctx context.Context) (Index, error) {
	ctx, cancel := context.WithTimeout(ctx, indexTimeout)
	defer cancel()
	data, err := get(ctx, IndexURL, maxIndex)
	if err == nil {
		var idx Index
		if idx, err = Parse(data); err == nil {
			return idx, nil
		}
	}
	return Embedded(), err
}

// get downloads url, refusing more than limit bytes.
func get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %v", url, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s: larger than %d MB", url, limit>>20)
	}
	return data, nil
}

// Platforms are those the add-ons are built for.
var Platforms = []string{"linux-amd64", "linux-arm64"}

// Download fetches a's nightly build for platform ("linux-amd64"), checks
// it against the release's SHA256SUMS, and gives the binary inside. The
// sums come from the same release, so they show the file arrived whole,
// not who built it: that trust is in GitHub and the add-on's repository.
func Download(ctx context.Context, a Addon, platform string) ([]byte, error) {
	if !slices.Contains(Platforms, platform) {
		return nil, fmt.Errorf("there are builds for %s only, not %s", strings.Join(Platforms, " and "), platform)
	}
	sums, err := get(ctx, ReleaseURL(a.Repo, "nightly", "SHA256SUMS"), maxSums)
	if err != nil {
		return nil, err
	}
	dir := a.Binary + "-addon-" + platform // the folder inside, and the tarball's name
	want, err := sumOf(sums, dir+".tar.gz")
	if err != nil {
		return nil, err
	}
	tarball := dir + ".tar.gz"
	data, err := get(ctx, ReleaseURL(a.Repo, "nightly", tarball), maxTarball)
	if err != nil {
		return nil, err
	}
	if got := sha256.Sum256(data); hex.EncodeToString(got[:]) != want {
		return nil, fmt.Errorf("%s doesn't match its SHA256SUMS, so it wasn't installed", tarball)
	}
	return binaryIn(data, a.Binary, dir)
}

// sumOf finds file's sha256 in a SHA256SUMS file.
func sumOf(sums []byte, file string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		sum, name, ok := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		name = strings.TrimPrefix(strings.TrimSpace(name), "*")
		if ok && name == file && len(sum) == 64 {
			if _, err := hex.DecodeString(sum); err == nil {
				return strings.ToLower(sum), nil
			}
		}
	}
	return "", fmt.Errorf("SHA256SUMS has no sum for %s", file)
}

// binaryIn gives the regular file dir/name (or name) in a gzipped tarball,
// and refuses the tarball if any entry would land outside its folder.
func binaryIn(tgz []byte, name, dir string) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(zr)
	var bin []byte
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		p := h.Name
		if path.IsAbs(p) || strings.Contains(p, "\\") || slices.Contains(strings.Split(p, "/"), "..") {
			return nil, fmt.Errorf("the tarball has an unsafe path, %q", p)
		}
		if p = path.Clean(p); p != dir+"/"+name && p != name {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("%s in the tarball isn't a regular file", p)
		}
		if bin, err = io.ReadAll(io.LimitReader(tr, maxBinary+1)); err != nil {
			return nil, err
		}
		if len(bin) > maxBinary {
			return nil, fmt.Errorf("%s is larger than %d MB", p, maxBinary>>20)
		}
	}
	if bin == nil {
		return nil, fmt.Errorf("the tarball has no %s", name)
	}
	return bin, nil
}

// PutBinary writes bin as dir/name, executable, by a rename, so a copy
// that is running is left whole. The folders it makes can be entered by
// the bot's user, whatever the umask.
func PutBinary(dir, name string, bin []byte) error {
	var made []string
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); !errors.Is(err, fs.ErrNotExist) || d == filepath.Dir(d) {
			break
		}
		made = append(made, d)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, d := range made {
		if err := os.Chmod(d, 0o755); err != nil {
			return err
		}
	}
	return writeFile(filepath.Join(dir, name), bin, 0o755)
}

// writeFile writes data to p by way of a temporary file and a rename.
func writeFile(p string, data []byte, mode fs.FileMode) error {
	return fsx.WriteAtomicMode(p, data, mode)
}

// CheckConfigDir refuses a config that is a file, not a directory.
func CheckConfigDir(dir string) error {
	if fi, err := os.Stat(dir); err == nil && !fi.IsDir() {
		return fmt.Errorf("%s is a file; add-ons are written into a directory of MCP server files. "+
			"Move it into one, for example: sudo install -d -m 700 /etc/signalbot/mcp.d && sudo mv %s /etc/signalbot/mcp.d/servers.json, "+
			"then point MCP_CONFIG at the directory", dir, dir)
	}
	return nil
}

// ServerConfig is a's MCP server file as installing writes it: the
// server under name, its command in dir.
func ServerConfig(name string, a Addon, dir string) ([]byte, error) {
	d, err := json.Marshal(dir)
	if err != nil {
		return nil, err
	}
	server := bytes.ReplaceAll(bytes.TrimSpace(a.Server), []byte("{dir}"), d[1:len(d)-1])
	// "disabled" first, where "signalbot addon disable" changes it
	server = slices.Concat([]byte(`{"disabled": false, `), bytes.TrimSpace(server[1:]))
	key, _ := json.Marshal(name)
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(`{"mcpServers": {`+string(key)+`: `+string(server)+`}}`), "", "  "); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}

// WriteConfig writes data as config/name.json, readable by its owner
// only, unless the file is there already, which it leaves as it is, with
// the owner's changes. It reports whether it wrote the file.
func WriteConfig(config, name string, data []byte) (bool, error) {
	if err := CheckConfigDir(config); err != nil {
		return false, err
	}
	if err := os.MkdirAll(config, 0o700); err != nil {
		return false, err
	}
	p := filepath.Join(config, name+".json")
	if _, err := os.Lstat(p); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return true, writeFile(p, data, 0o600)
}

// State is whether an add-on's server is configured, and enabled.
type State int

const (
	NotConfigured State = iota
	Enabled
	Disabled
)

// Find gives the file of config that has the server name, and its
// state. A server the owner wrote elsewhere in the directory counts too.
func Find(config, name string) (string, State, error) {
	files, err := filepath.Glob(filepath.Join(config, "*.json"))
	if err != nil {
		return "", NotConfigured, err
	}
	if own := filepath.Join(config, name+".json"); slices.Contains(files, own) { // its own file first
		files = append([]string{own}, slices.DeleteFunc(files, func(f string) bool { return f == own })...)
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return "", NotConfigured, err
		}
		s, err := locate(data, name)
		if err != nil {
			return "", NotConfigured, fmt.Errorf("%s: %v", f, err)
		}
		if s.found {
			if s.disabled {
				return f, Disabled, nil
			}
			return f, Enabled, nil
		}
	}
	return "", NotConfigured, nil
}

// SetDisabled turns the server name in config on or off, by changing or
// adding its "disabled" in place, so the rest of its file stays as the
// owner wrote it. It reports whether anything changed.
func SetDisabled(config, name string, disabled bool) (bool, error) {
	file, state, err := Find(config, name)
	switch {
	case err != nil:
		return false, err
	case state == NotConfigured:
		return false, fmt.Errorf("no MCP server %q in %s", name, config)
	case (state == Disabled) == disabled:
		return false, nil
	}
	fi, err := os.Stat(file)
	if err != nil {
		return false, err
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return false, err
	}
	s, err := locate(data, name)
	if err != nil {
		return false, fmt.Errorf("%s: %v", file, err)
	}
	value := "false"
	if disabled {
		value = "true"
	}
	var out []byte
	if s.valueEnd > 0 {
		out = slices.Concat(data[:s.valueStart], []byte(value), data[s.valueEnd:])
	} else {
		sep := ","
		switch {
		case s.empty:
			sep = ""
		case s.open < len(data) && !strings.ContainsRune(" \t\r\n", rune(data[s.open])):
			sep = ", "
		}
		out = slices.Concat(data[:s.open], []byte(`"disabled": `+value+sep), data[s.open:])
	}
	return true, writeFile(file, out, fi.Mode().Perm())
}

// spot is where a server is in a file of MCP_CONFIG.
type spot struct {
	found, disabled, empty bool
	open                   int // just after the server's {
	valueStart, valueEnd   int // its "disabled" value, if it has one
}

// locate finds the server name in data, a {"mcpServers": {…}} file.
func locate(data []byte, name string) (spot, error) {
	var s spot
	dec := json.NewDecoder(bytes.NewReader(data))
	delim := func(want json.Delim) error {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		if d, ok := t.(json.Delim); !ok || d != want {
			return fmt.Errorf("expected %q", want)
		}
		return nil
	}
	key := func() (string, bool, error) { // the next key, or false at the end of the object
		if !dec.More() {
			_, err := dec.Token()
			return "", false, err
		}
		t, err := dec.Token()
		if err != nil {
			return "", false, err
		}
		k, _ := t.(string)
		return k, true, nil
	}
	skip := func() error { var v json.RawMessage; return dec.Decode(&v) }
	if err := delim('{'); err != nil {
		return s, err
	}
	for {
		k, ok, err := key()
		if err != nil || !ok {
			return s, err
		}
		if k != "mcpServers" {
			if err := skip(); err != nil {
				return s, err
			}
			continue
		}
		if err := delim('{'); err != nil {
			return s, fmt.Errorf("mcpServers: %v", err)
		}
		for {
			k, ok, err := key()
			if err != nil || !ok {
				return s, err
			}
			if k != name || s.found {
				if err := skip(); err != nil {
					return s, err
				}
				continue
			}
			if err := delim('{'); err != nil {
				return s, fmt.Errorf("MCP server %q: %v", name, err)
			}
			s.found, s.open, s.empty = true, int(dec.InputOffset()), !dec.More()
			for {
				k, ok, err := key()
				if err != nil {
					return s, err
				}
				if !ok {
					break
				}
				var v json.RawMessage
				if err := dec.Decode(&v); err != nil {
					return s, err
				}
				if k == "disabled" {
					s.valueEnd = int(dec.InputOffset())
					s.valueStart = s.valueEnd - len(v)
					s.disabled = string(v) == "true"
				}
			}
		}
	}
}
