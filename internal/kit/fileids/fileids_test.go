package fileids

import (
	"strconv"
	"sync"
	"testing"
)

// The IDs kept are the last Max files', whoever adds them, each the latest
// given.
func TestIDs(t *testing.T) {
	var x IDs
	key := func(i int) Key { return KeyOf([]byte(strconv.Itoa(i))) }
	if x.Get(key(1)) != "" {
		t.Fatal("an ID before any")
	}
	var wg sync.WaitGroup
	for i := range 2 * Max {
		wg.Go(func() {
			k := key(i % (Max + 10))
			x.Put(k, "id")
			x.Get(k)
		})
	}
	wg.Wait()
	if len(x.ids) != Max || len(x.line) != Max {
		t.Fatalf("%d IDs, %d in line", len(x.ids), len(x.line))
	}
	x.Put(key(-1), "one")
	x.Put(key(-1), "")
	if got := x.Get(key(-1)); got != "one" {
		t.Fatalf("got %q", got)
	}
	x.Put(key(-1), "two")
	if got := x.Get(key(-1)); got != "two" || len(x.line) != Max {
		t.Fatalf("got %q, %d in line", got, len(x.line))
	}
}
