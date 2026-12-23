package bot

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"sync"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/state"
)

// keyboards are the reply keyboards posts set in DMs: each DM's labels and
// the commands they stand for (/keyboard's; an addon's keys stand for none). They are saved in keyboards.json, under a
// hash of each chat's key, so the file holds no ID as such (a hash could
// be matched by trying every ID, as budget.json's); it is read when first
// needed, and a state directory that can't be written keeps them in
// memory.
type keyboards struct {
	mu      sync.Mutex
	doc     *state.Doc
	loaded  bool
	failing bool                         // the last save failed, which was logged
	chats   map[string]map[string]string // by hashed chat key: label to command, or offKeys
	keys    map[string]string            // Keys' labels, which stand for their commands in any DM
}

// offKeys is a DM's entry once /keyboard off took its keyboard away, so a
// keyboard sent only where it is stale (Markup.KeyboardIfStale) stays away;
// a label is never empty, so it is no key.
var offKeys = map[string]string{"": "off"}

// isOff reports whether m is offKeys.
func isOff(m map[string]string) bool {
	return len(m) == 1 && m[""] == "off"
}

// keyboardsName is the keyboards' saved state, which no feature may open.
const keyboardsName = state.Keyboards

// maxKeyboards caps the DMs whose keyboard is kept.
const maxKeyboards = 10000

func newKeyboards(dir string) *keyboards {
	return &keyboards{doc: state.Open(state.Dir(dir), keyboardsName), chats: map[string]map[string]string{}}
}

// hashKey is a chat's key as the file names it.
func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// load reads the saved keyboards the first time. k.mu is held.
func (k *keyboards) load() {
	if k.loaded {
		return
	}
	k.loaded = true
	var saved map[string]map[string]string
	switch found, err := k.doc.Load(&saved); {
	case err != nil:
		logx.Warnf("%v, so the DMs' keyboards start empty", err)
	case found && saved != nil:
		k.chats = saved
		if k.prune() {
			k.save()
		}
	}
}

// prune drops the keys that stand for no command, an addon's labels that
// an earlier version saved, and the chats left with none; it says whether
// any were dropped. k.mu is held.
func (k *keyboards) prune() bool {
	pruned := false
	for h, m := range k.chats {
		for label, cmd := range m {
			if cmd == "" {
				delete(m, label)
				pruned = true
			}
		}
		if len(m) == 0 {
			delete(k.chats, h)
			pruned = true
		}
	}
	return pruned
}

// save writes the keyboards, logging only the first of a run of failed
// saves. k.mu is held.
func (k *keyboards) save() {
	switch err := k.doc.Save(k.chats); {
	case err != nil && !k.failing:
		logx.Warnf("the DMs' keyboards not saved, kept in memory until a save works: %v", err)
		k.failing = true
	case err == nil:
		k.failing = false
	}
}

// command is the command a message of text stands for in the chat whose
// key is key: one of its keyboard's labels, exactly, that stands for one.
func (k *keyboards) command(key, text string) (string, bool) {
	if text == "" {
		return "", false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.load()
	m := k.chats[hashKey(key)]
	if isOff(m) {
		m = nil
	}
	cmd, ok := m[text]
	if !ok {
		cmd = k.keys[text]
	}
	return cmd, cmd != ""
}

// defaults sets Keys' labels.
func (k *keyboards) defaults(keys []feature.Key) {
	m := map[string]string{}
	for _, key := range keys {
		if key.Label != "" && key.Command != "" {
			m[key.Label] = key.Command
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.keys = m
}

// fresh reports whether the chat whose key is key needn't be sent keys,
// as a keyboard sent only where it is stale: its kept keyboard is the
// same, or /keyboard off took it away.
func (k *keyboards) fresh(key string, keys [][]feature.Key) bool {
	want := commands(keys)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.load()
	m, ok := k.chats[hashKey(key)]
	return ok && (isOff(m) || maps.Equal(m, want))
}

// commands is the labels of keys that stand for a command, to their
// commands.
func commands(keys [][]feature.Key) map[string]string {
	m := map[string]string{}
	for _, row := range keys {
		for _, key := range row {
			if key.Command != "" {
				m[key.Label] = key.Command
			}
		}
	}
	return m
}

// set makes keys the keyboard of the chat whose key is key, or with none
// takes it away, and saves them all; l is the chat's network's log. Only
// keys that stand for a command are kept: an addon's keys are labels
// alone, sent as typed, so a keyboard of them only takes away the one
// kept, and its labels are never saved. off, with no keys, keeps that the
// keyboard was turned off (offKeys).
func (k *keyboards) set(l logx.L, key string, keys [][]feature.Key, off bool) {
	m := commands(keys)
	if off {
		m = maps.Clone(offKeys)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.load()
	h := hashKey(key)
	if len(m) == 0 {
		if _, ok := k.chats[h]; !ok {
			return
		}
		delete(k.chats, h)
	} else {
		if _, ok := k.chats[h]; !ok && len(k.chats) >= maxKeyboards {
			l.Warnf("a DM's keyboard isn't kept: %d already are", maxKeyboards)
			return
		}
		k.chats[h] = m
	}
	k.save()
}
