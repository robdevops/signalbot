//go:build unix

package install

import (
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
