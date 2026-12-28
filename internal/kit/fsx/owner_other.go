//go:build !unix

package fsx

import (
	"io/fs"
	"os"
)

// keepOwner does nothing where files have no owner by number.
func keepOwner(*os.File, fs.FileInfo) error { return nil }
