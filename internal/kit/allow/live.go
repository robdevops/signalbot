package allow

import (
	"maps"
	"sync/atomic"
)

// Live is a Policy that can be read again while the bot runs. The zero
// Live lets no one.
type Live struct{ p atomic.Pointer[Policy] }

// Get is the policy now.
func (l *Live) Get() Policy {
	if p := l.p.Load(); p != nil {
		return *p
	}
	return Policy{}
}

// Set makes p the policy.
func (l *Live) Set(p Policy) { l.p.Store(&p) }

// Read makes the policy value says, as Parse reads it, the policy, and
// reports whether it differs from the one before.
func (l *Live) Read(value string) (changed bool) {
	was, p := l.Get(), Parse(value)
	if was.All == p.All && was.Admins == p.Admins && was.Mods == p.Mods && maps.Equal(was.IDs, p.IDs) {
		return false
	}
	l.Set(p)
	return true
}

// Listed is Policy's.
func (l *Live) Listed(ids ...string) bool { return l.Get().Listed(ids...) }

// Allows is Policy's.
func (l *Live) Allows(role func() (admin, mod bool), ids ...string) bool {
	return l.Get().Allows(role, ids...)
}

// Roles is Policy's.
func (l *Live) Roles() bool { return l.Get().Roles() }

// None is Policy's.
func (l *Live) None() bool { return l.Get().None() }

// Who is Policy's.
func (l *Live) Who() string { return l.Get().Who() }
