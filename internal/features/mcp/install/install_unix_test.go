//go:build unix

package install

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The bot's user can enter the folders an install makes, whatever root's
// umask; one there already keeps its mode.
func TestPutBinaryUmask(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077))
	top := t.TempDir()
	os.Chmod(top, 0o700)
	dir := filepath.Join(top, "a", "b")
	if err := PutBinary(dir, "x", []byte("one")); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{top: 0o700, filepath.Dir(dir): 0o755, dir: 0o755} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v, %v, want %v", p, fi.Mode(), err, want)
		}
	}
}

// A server file that is a link stays one, and what it links to is changed.
func TestSetDisabledLink(t *testing.T) {
	config, target := t.TempDir(), filepath.Join(t.TempDir(), "real.json")
	os.WriteFile(target, []byte(`{"mcpServers":{"x":{}}}`), 0o600)
	link := filepath.Join(config, "x.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if changed, err := SetDisabled(config, "x", true); !changed || err != nil {
		t.Fatal(changed, err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced")
	}
	if b, _ := os.ReadFile(target); string(b) != `{"mcpServers":{"x":{"disabled": true}}}` {
		t.Errorf("the file: %s", b)
	}
}

// The file stays the bot's user's, so the bot can still read it.
func TestSetDisabledOwner(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("only root can give a file away")
	}
	config := t.TempDir()
	p := filepath.Join(config, "x.json")
	os.WriteFile(p, []byte(`{"mcpServers":{"x":{}}}`), 0o600)
	if err := os.Chown(p, 65532, 65533); err != nil {
		t.Skip(err)
	}
	if _, err := SetDisabled(config, "x", true); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if s := fi.Sys().(*syscall.Stat_t); s.Uid != 65532 || s.Gid != 65533 || fi.Mode().Perm() != 0o600 {
		t.Errorf("owner %d:%d, mode %v", s.Uid, s.Gid, fi.Mode())
	}
}

// A directory the user can't read is an error, not one with no servers.
func TestFindUnreadable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read any directory")
	}
	config := t.TempDir()
	os.WriteFile(filepath.Join(config, "x.json"), []byte(`{"mcpServers":{"x":{}}}`), 0o600)
	os.Chmod(config, 0)
	defer os.Chmod(config, 0o700)
	if _, state, err := Find(config, "x"); !errors.Is(err, os.ErrPermission) {
		t.Errorf("%v, %v", state, err)
	}
}
