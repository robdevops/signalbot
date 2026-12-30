package signal

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/state"
)

var (
	packID, packKey = strings.Repeat("c3", 16), strings.Repeat("d4", 32) // a pack an add-on knows

	alice = feature.Chat{User: aliceID}
)

// emblem is a see-through picture an add-on posts, of pack, or nil for none.
func emblem(pack *feature.StickerPack) []feature.Picture {
	return []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\ngrey"), Sticker: []byte("\x89PNG\r\n\x1a\nclear"), Pack: pack}}
}

// packClient is a client of f that saves its packs in stateDir.
func packClient(t *testing.T, f *fake, stateDir string) *Client {
	t.Helper()
	c := newClient(f.sock, allowAll(), nil)
	c.stickers.open(state.Open(stateDir, state.SignalStickers))
	run(t, c, f)
	return c
}

// stickersSent is the stickers f was sent, and pictures how many pictures.
func stickersSent(f *fake) (names []string, pictures int) {
	for _, p := range f.calls("send") {
		if s, ok := p["sticker"].(string); ok {
			names = append(names, s)
		} else if p["attachments"] != nil {
			pictures++
		}
	}
	return names, pictures
}

// A picture of a pack goes as its sticker, then the text. signal-cli is
// given the pack once, also across a restart, and again if it lost it.
func TestStickerPack(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	f.set("addStickerPack", `{}`)
	stateDir, pic := t.TempDir(), emblem(&feature.StickerPack{ID: packID, Key: packKey, Number: 4})
	c := packClient(t, f, stateDir)
	if caps := c.Caps(); !caps.StickerPacks || caps.Stickers {
		t.Fatalf("caps %+v", caps)
	}
	ids := c.Send(alice, "**An** emblem.", pic, nil, 0, nil, feature.Markup{})
	sends := f.calls("send")
	if !reflect.DeepEqual(ids, []int64{1001, 1002}) || len(sends) != 2 {
		t.Fatalf("ids %v, %d sends", ids, len(sends))
	}
	if sends[0]["sticker"] != packID+":4" || sends[0]["message"] != nil || sends[0]["attachments"] != nil || sends[1]["message"] != "An emblem." || sends[1]["attachments"] != nil {
		t.Errorf("sent %v", sends)
	}
	if ids := c.Send(alice, "", pic, nil, 0, nil, feature.Markup{}); !reflect.DeepEqual(ids, []int64{1003}) {
		t.Errorf("with no text: ids %v", ids)
	}
	c = packClient(t, f, stateDir)
	c.Send(alice, "", pic, nil, 0, nil, feature.Markup{})
	names, pictures := stickersSent(f)
	if !slices.Equal(names, []string{packID + ":4", packID + ":4", packID + ":4"}) || pictures != 0 {
		t.Errorf("stickers %v, %d pictures", names, pictures)
	}
	added := f.calls("addStickerPack")
	if len(added) != 1 || !reflect.DeepEqual(added[0]["uri"], []any{"https://signal.art/addstickers/#pack_id=" + packID + "&pack_key=" + packKey}) {
		t.Errorf("added %v", added)
	}

	lost := true
	f.hook("send", func(p map[string]any) string {
		if p["sticker"] != nil && lost {
			lost = false
			return `error {"code":-1,"message":"Failed to send sticker: Sticker pack not found"}`
		}
		return `{"timestamp":2000}`
	})
	if ids := c.Send(alice, "", pic, nil, 0, nil, feature.Markup{}); !reflect.DeepEqual(ids, []int64{2000}) || len(f.calls("addStickerPack")) != 2 {
		t.Errorf("lost: ids %v, added %d", ids, len(f.calls("addStickerPack")))
	}
}

// A picture of no pack, or of one signal-cli can't be given, goes as a
// picture with its text, and the pack isn't asked for at each one.
func TestStickerPackUnusable(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	f.set("addStickerPack", `error {"code":-3,"message":"Install sticker pack failed"}`)
	c := packClient(t, f, t.TempDir())
	known := emblem(&feature.StickerPack{ID: packID, Key: packKey})
	for _, pic := range [][]feature.Picture{emblem(nil), known, known} {
		if ids := c.Send(alice, "An emblem.", pic, nil, 0, nil, feature.Markup{}); len(ids) != 1 {
			t.Errorf("ids %v", ids)
		}
	}
	if names, pictures := stickersSent(f); len(names) != 0 || pictures != 3 || len(f.calls("addStickerPack")) != 1 {
		t.Errorf("stickers %v, %d pictures, added %d", names, pictures, len(f.calls("addStickerPack")))
	}
}

// Stickers go also when the saved packs can't be read, which are left as
// they are.
func TestStickerPacksUnreadable(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	f.set("addStickerPack", `{}`)
	dir := t.TempDir()
	file := filepath.Join(dir, "signal-stickers.json")
	if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := packClient(t, f, dir)
	c.Send(alice, "", emblem(&feature.StickerPack{ID: packID, Key: packKey}), nil, 0, nil, feature.Markup{})
	if names, _ := stickersSent(f); len(names) != 1 {
		t.Errorf("stickers %v", names)
	}
	if b, _ := os.ReadFile(file); string(b) != "{" {
		t.Errorf("saved over: %q", b)
	}
}

// A sticker whose pack couldn't be asked for, signal-cli being away, goes
// as one once signal-cli is back.
func TestStickerPackAway(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	f.set("addStickerPack", `{}`)
	c := newClient(f.sock, allowAll(), nil)
	pic := emblem(&feature.StickerPack{ID: packID, Key: packKey, Number: 4})
	if ids := c.Send(alice, "", pic, nil, 0, nil, feature.Markup{}); len(ids) != 0 {
		t.Fatalf("not connected: ids %v", ids)
	}
	run(t, c, f)
	c.Send(alice, "", pic, nil, 0, nil, feature.Markup{})
	if names, pictures := stickersSent(f); len(names) != 1 || pictures != 0 {
		t.Errorf("stickers %v, %d pictures", names, pictures)
	}
}

// A pack that couldn't be added as signal-cli went away while asked, or
// couldn't reach Signal, is asked for again soon; one refused isn't.
func TestStickerPackAskedAgain(t *testing.T) {
	defer func(d time.Duration) { packAwayAgain = d }(packAwayAgain)
	packAwayAgain = 0
	pic := emblem(&feature.StickerPack{ID: packID, Key: packKey, Number: 4})
	for _, tc := range []struct {
		name, answer string
		stickers     int
	}{
		{"connection dropped", "drop", 1},
		{"Signal away", away, 1},
		{"refused", `error {"code":-1,"message":"Invalid sticker pack"}`, 0},
	} {
		captureLogs(t)
		f := newFake(t)
		c := newClient(f.sock, allowAll(), nil)
		c.backoff = 10 * time.Millisecond
		_, conn := run(t, c, f)
		f.hook("addStickerPack", func(map[string]any) string {
			if tc.answer == "drop" {
				conn.Close()
				return "silence"
			}
			return tc.answer
		})
		c.Send(alice, "", pic, nil, 0, nil, feature.Markup{})
		f.hook("addStickerPack", func(map[string]any) string { return `{}` })
		c.awayAt.Store(0)
		eventually(t, "signal-cli back", func() bool { return c.Up(t.Context()) })
		c.Send(alice, "", pic, nil, 0, nil, feature.Markup{})
		if names, _ := stickersSent(f); len(names) != tc.stickers {
			t.Errorf("%s: stickers %v", tc.name, names)
		}
	}
}
