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
	return write(path, data, func(f *os.File) error { return f.Chmod(mode) })
}

// Rewrite is WriteAtomic for a file that exists, which keeps its owner,
// group and permissions. A link stays one: the file it names is replaced.
func Rewrite(path string, data []byte) error {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	return write(path, data, func(f *os.File) error {
		if err := keepOwner(f, fi); err != nil {
			return err
		}
		return f.Chmod(fi.Mode().Perm())
	})
}

// write replaces the file at path with data, by way of a temporary file
// that access gives its owner and permissions.
func write(path string, data []byte, access func(*os.File) error) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // does nothing once renamed
	_, err = f.Write(data)
	if err == nil {
		err = access(f)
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
