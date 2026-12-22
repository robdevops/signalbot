// Package fsx saves files so that a crash never leaves one half-written.
package fsx

import (
	"io/fs"
	"os"
	"path/filepath"
)

// WriteAtomic replaces the file at path with data: written to a temporary
// file beside it, synced, then renamed over it, readable by its owner only.
func WriteAtomic(path string, data []byte) error { return WriteAtomicMode(path, data, 0o600) }

// WriteAtomicMode is WriteAtomic, with the file's permissions mode.
func WriteAtomicMode(path string, data []byte, mode fs.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // does nothing once renamed
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	return err
}
