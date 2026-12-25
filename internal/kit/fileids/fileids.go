// Package fileids remembers the IDs a chat network gave the files uploaded
// to it lately, found by the files' bytes, so that one sent again goes by
// its ID and isn't uploaded again.
package fileids

import (
	"crypto/sha256"
	"sync"
)

// Max is how many files' IDs an IDs remembers.
const Max = 1024

// Key stands for a file's bytes: their SHA-256.
type Key [sha256.Size]byte

// KeyOf is data's key.
func KeyOf(data []byte) Key { return sha256.Sum256(data) }

// IDs is the IDs of the last Max files uploaded, in memory. The zero value
// is ready to use, and it is safe for concurrent use.
type IDs struct {
	mu   sync.Mutex
	ids  map[Key]string
	line []Key // ids' keys, oldest first
}

// Get is the ID of the file k, or "" if it isn't remembered.
func (x *IDs) Get(k Key) string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.ids[k]
}

// Put remembers id for the file k, in place of an earlier one; "" does
// nothing.
func (x *IDs) Put(k Key, id string) {
	if id == "" {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.ids == nil {
		x.ids = map[Key]string{}
	}
	if _, ok := x.ids[k]; !ok {
		x.line = append(x.line, k)
	}
	x.ids[k] = id
	if len(x.line) > Max {
		delete(x.ids, x.line[0])
		x.line = x.line[1:]
	}
}
