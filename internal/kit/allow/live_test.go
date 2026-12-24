package allow

import "testing"

func TestLive(t *testing.T) {
	var l Live
	if l.Listed("a") || !l.None() {
		t.Errorf("the zero Live lets %s", l.Who())
	}
	for _, c := range []struct {
		value   string
		changed bool
		alice   bool
	}{
		{"alice, admins", true, true},
		{"admins,alice", false, true},
		{"alice", true, true},
		{"bob", true, false},
		{"all", true, true},
		{"none", true, false},
	} {
		if got := l.Read(c.value); got != c.changed || l.Listed("alice") != c.alice {
			t.Errorf("%s: changed %v, alice %v", c.value, got, l.Listed("alice"))
		}
	}
}
