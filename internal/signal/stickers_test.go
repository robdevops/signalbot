package signal

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/state"
)

var (
	packA, keyA = strings.Repeat("a1", 16), strings.Repeat("b2", 32) // what the fake publishes a set as
	packB, keyB = strings.Repeat("c3", 16), strings.Repeat("d4", 32) // a pack an add-on knows
)

// emblems is a set of three made-up pictures, and pic the i'th in the order
// of their hashes, as an add-on's post has it.
func emblems(t *testing.T) (set feature.StickerSet, pic func(i int) []feature.Picture) {
	t.Helper()
	byHash := map[string][]byte{}
	for i := range 3 {
		m := image.NewNRGBA(image.Rect(0, 0, 40, 20))
		for x := range 10 {
			m.SetNRGBA(10*i+x, 10, color.NRGBA{240, 200, 100, 255})
		}
		var b bytes.Buffer
		if err := png.Encode(&b, m); err != nil {
			t.Fatal(err)
		}
		h := fmt.Sprintf("%x", sha256.Sum256(b.Bytes()))
		byHash[h] = b.Bytes()
		set.Hashes = append(set.Hashes, h)
	}
	slices.Sort(set.Hashes)
	for _, h := range set.Hashes {
		set.Pictures = append(set.Pictures, byHash[h])
	}
	set.ID = strings.Repeat("5e", 32)
	return set, func(i int) []feature.Picture {
		one := set
		one.Picture = set.Hashes[i]
		return []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\ngrey"), Sticker: set.Pictures[i], Set: &one}}
	}
}

// packClient is a client of f that saves its packs in stateDir and
// publishes them through dir, "" to publish none.
func packClient(t *testing.T, f *fake, stateDir, dir string) *Client {
	t.Helper()
	c := newClient(f.sock, allowAll(), nil)
	c.stickers.open(state.Open(stateDir, state.SignalStickers), dir)
	c.stickers.wait = 5 * time.Second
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

var alice = feature.Chat{User: aliceID}

// publishes makes f answer uploadStickerPack as signal-cli does, reading
// the pack while it is there; the pack is left in *got.
func publishes(t *testing.T, f *fake, got *map[string][]byte) {
	f.hook("uploadStickerPack", func(p map[string]any) string {
		path, _ := p["path"].(string)
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o644 || filepath.Ext(path) != ".zip" {
			t.Errorf("the pack's file %v: %v", fi, err)
		}
		z, err := zip.OpenReader(path)
		if err != nil {
			t.Errorf("the pack: %v", err)
			return `{}`
		}
		defer z.Close()
		files := map[string][]byte{}
		for _, e := range z.File {
			r, _ := e.Open()
			files[e.Name], _ = io.ReadAll(r)
			r.Close()
		}
		*got = files
		return fmt.Sprintf(`{"url":"https://signal.art/addstickers/#pack_id=%s&pack_key=%s"}`, packA, keyA)
	})
}

// The first sticker of a set publishes the whole set, once, its details
// saved and logged; the sticker goes, then its text. After a restart, even
// with publishing turned off, the pack is used and its details are logged
// again, with nothing published or added.
func TestPublishStickers(t *testing.T) {
	logs := captureLogs(t)
	f := newFake(t)
	var pack map[string][]byte
	publishes(t, f, &pack)
	stateDir, dir := t.TempDir(), t.TempDir()
	set, pic := emblems(t)
	c := packClient(t, f, stateDir, dir)
	if caps := c.Caps(); !caps.StickerSets || !caps.StickerUpload || caps.Stickers {
		t.Fatalf("caps %+v", caps)
	}

	ids := c.Send(alice, "**An** emblem.", pic(2), nil, 0, nil, feature.Markup{})
	sends := f.calls("send")
	if !reflect.DeepEqual(ids, []int64{1001, 1002}) || len(sends) != 2 {
		t.Fatalf("ids %v, %d sends", ids, len(sends))
	}
	if sends[0]["sticker"] != packA+":2" || sends[0]["message"] != nil || sends[0]["attachments"] != nil || sends[1]["message"] != "An emblem." || sends[1]["attachments"] != nil {
		t.Errorf("sent %v", sends)
	}
	if ids := c.Send(alice, "", pic(0), nil, 0, nil, feature.Markup{}); !reflect.DeepEqual(ids, []int64{1003}) {
		t.Errorf("a second: ids %v", ids)
	}

	var m struct {
		Title, Author string
		Stickers      []struct{ File, ContentType string }
	}
	if err := json.Unmarshal(pack["manifest.json"], &m); err != nil || m.Title != "Stickers" || m.Author != "Bot" || len(m.Stickers) != 3 {
		t.Fatalf("manifest %+v: %v", m, err)
	}
	for _, s := range m.Stickers {
		im, format, err := image.Decode(bytes.NewReader(pack[s.File]))
		if err != nil || format != "webp" || s.ContentType != "image/webp" || im.Bounds() != image.Rect(0, 0, 512, 512) || len(pack[s.File]) > 300<<10 {
			t.Errorf("%s: %s %v", s.File, format, err)
		}
		if _, _, _, a := im.At(0, 0).RGBA(); a != 0 {
			t.Errorf("%s isn't see-through around its picture", s.File)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left behind %v", left)
	}

	line := fmt.Sprintf(`Signal: sticker pack published: {"set":"%s","packId":"%s","packKey":"%s","stickers":{"%s":0,"%s":1,"%s":2}}`,
		set.ID, packA, keyA, set.Hashes[0], set.Hashes[1], set.Hashes[2])
	if n := strings.Count(logs.String(), line+"\n"); n != 1 {
		t.Errorf("%d lines %s\nin %s", n, line, logs)
	}
	fi, err := os.Stat(filepath.Join(stateDir, "signal-stickers.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("saved %v: %v", fi, err)
	}

	c = packClient(t, f, stateDir, "")
	if n := strings.Count(logs.String(), line+"\n"); n != 2 {
		t.Errorf("after a restart, %d lines", n)
	}
	c.Send(alice, "", pic(1), nil, 0, nil, feature.Markup{})
	names, pictures := stickersSent(f)
	if !slices.Equal(names, []string{packA + ":2", packA + ":0", packA + ":1"}) || pictures != 0 {
		t.Errorf("stickers %v, %d pictures", names, pictures)
	}
	if n := len(f.calls("uploadStickerPack")); n != 1 || len(f.calls("addStickerPack")) != 0 {
		t.Errorf("%d published, %d added", n, len(f.calls("addStickerPack")))
	}
}

// Many first stickers at once publish one pack, and all wait for it.
func TestPublishStickersOnce(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	f.hook("uploadStickerPack", func(map[string]any) string {
		time.Sleep(100 * time.Millisecond)
		return fmt.Sprintf(`{"url":"https://signal.art/addstickers/#pack_id=%s&pack_key=%s"}`, packA, keyA)
	})
	_, pic := emblems(t)
	c := packClient(t, f, t.TempDir(), t.TempDir())
	var wg sync.WaitGroup
	for i := range 9 {
		wg.Go(func() { c.Send(alice, "", pic(i%3), nil, 0, nil, feature.Markup{}) })
	}
	wg.Wait()
	names, pictures := stickersSent(f)
	if n := len(f.calls("uploadStickerPack")); n != 1 || len(names) != 9 || pictures != 0 {
		t.Errorf("%d published, %d stickers, %d pictures", n, len(names), pictures)
	}
}

// An upload that takes long holds a post up only so long: it goes as a
// picture, with its text, and later ones as stickers.
func TestPublishStickersSlowly(t *testing.T) {
	logs := captureLogs(t)
	f := newFake(t)
	finish := make(chan struct{})
	f.hook("uploadStickerPack", func(map[string]any) string {
		<-finish
		return fmt.Sprintf(`{"url":"https://signal.art/addstickers/#pack_id=%s&pack_key=%s"}`, packA, keyA)
	})
	_, pic := emblems(t)
	c := packClient(t, f, t.TempDir(), t.TempDir())
	c.stickers.wait = 20 * time.Millisecond
	go func() {
		eventually(t, "the picture", func() bool { _, n := stickersSent(f); return n == 1 })
		close(finish)
	}()
	// The fake answers one request at a time, so the picture's send is
	// answered once the upload is.
	if ids := c.Send(alice, "An emblem.", pic(0), nil, 0, nil, feature.Markup{}); len(ids) != 1 {
		t.Errorf("ids %v", ids)
	}
	if p := f.calls("send"); len(p) != 1 || p[0]["message"] != "An emblem." {
		t.Errorf("sent %v", p)
	}
	eventually(t, "the pack", func() bool { return strings.Contains(logs.String(), "sticker pack published") })
	c.Send(alice, "", pic(0), nil, 0, nil, feature.Markup{})
	if names, _ := stickersSent(f); len(names) != 1 {
		t.Errorf("stickers %v", names)
	}
}

// An upload signal-cli refuses leaves nothing behind and is tried again
// only after a restart; one that ends in a way that can't tell whether a
// pack was made is never tried again, not even then. Each sticker goes as
// its picture.
func TestPublishStickersFails(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		again        int // the uploads after a restart, in all
	}{
		{"refused", `error {"code":-1,"message":"Invalid sticker pack: too big"}`, 2},
		{"no such method", `error {"code":-32601,"message":"Method not implemented"}`, 2},
		{"unknown", `error {"code":-3,"message":"Upload error (maybe image size too large):timeout"}`, 1},
		{"no pack in the answer", `{"url":"https://signal.art/"}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			f := newFake(t)
			f.hook("uploadStickerPack", func(map[string]any) string { return tc.answer })
			stateDir, dir := t.TempDir(), t.TempDir()
			_, pic := emblems(t)
			c := packClient(t, f, stateDir, dir)
			for i := range 3 {
				if ids := c.Send(alice, "An emblem.", pic(i), nil, 0, nil, feature.Markup{}); len(ids) != 1 {
					t.Errorf("ids %v", ids)
				}
			}
			names, pictures := stickersSent(f)
			if n := len(f.calls("uploadStickerPack")); n != 1 || len(names) != 0 || pictures != 3 {
				t.Errorf("%d uploads, stickers %v, %d pictures", n, names, pictures)
			}
			c = packClient(t, f, stateDir, dir)
			c.Send(alice, "", pic(0), nil, 0, nil, feature.Markup{})
			if n := len(f.calls("uploadStickerPack")); n != tc.again {
				t.Errorf("%d uploads after a restart, not %d", n, tc.again)
			}
			if unknown := strings.Contains(logs.String(), "never said how it ended"); unknown != (tc.again == 1) {
				t.Errorf("logs %s", logs)
			}
		})
	}
}

// With SIGNAL_STICKER_DIR unset, wrong, or the saved packs unreadable,
// nothing is published: a set with no known pack goes as pictures, as does
// a picture of no set.
func TestPublishNoStickers(t *testing.T) {
	captureLogs(t)
	broken := t.TempDir()
	if err := os.WriteFile(filepath.Join(broken, "signal-stickers.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, pic := emblems(t)
	for _, tc := range []struct{ name, state, dir string }{
		{"off", t.TempDir(), ""},
		{"not a full path", t.TempDir(), "."},
		{"no such directory", t.TempDir(), filepath.Join(t.TempDir(), "none")},
		{"unreadable state", broken, t.TempDir()},
	} {
		f := newFake(t)
		c := packClient(t, f, tc.state, tc.dir)
		if c.Caps().StickerUpload {
			t.Errorf("%s: offers to publish", tc.name)
		}
		c.Send(alice, "An emblem.", pic(0), nil, 0, nil, feature.Markup{})
		lone := pic(0)
		lone[0].Set = nil
		c.Send(alice, "", lone, nil, 0, nil, feature.Markup{})
		names, pictures := stickersSent(f)
		if n := len(f.calls("uploadStickerPack")); n != 0 || len(names) != 0 || pictures != 2 || f.calls("send")[0]["message"] != "An emblem." {
			t.Errorf("%s: %d uploads, stickers %v, %d pictures", tc.name, n, names, pictures)
		}
	}
}

// A pack the add-on knows is used whether or not packs may be published,
// and nothing is ever published for it: signal-cli is given it once, also
// across a restart, and again if it lost it.
func TestKnownStickerPack(t *testing.T) {
	for _, on := range []bool{true, false} {
		captureLogs(t)
		f := newFake(t)
		f.set("addStickerPack", `{}`)
		stateDir, dir := t.TempDir(), ""
		if on {
			dir = t.TempDir()
		}
		_, pic := emblems(t)
		known := pic(1)
		known[0].Set.Pack, known[0].Set.Key, known[0].Set.Number = packB, keyB, 4
		c := packClient(t, f, stateDir, dir)
		c.Send(alice, "", known, nil, 0, nil, feature.Markup{})
		c.Send(alice, "", known, nil, 0, nil, feature.Markup{})
		c = packClient(t, f, stateDir, dir)
		c.Send(alice, "", known, nil, 0, nil, feature.Markup{})
		names, pictures := stickersSent(f)
		if !slices.Equal(names, []string{packB + ":4", packB + ":4", packB + ":4"}) || pictures != 0 {
			t.Errorf("publishing %v: stickers %v, %d pictures", on, names, pictures)
		}
		added := f.calls("addStickerPack")
		if len(added) != 1 || !reflect.DeepEqual(added[0]["uri"], []any{"https://signal.art/addstickers/#pack_id=" + packB + "&pack_key=" + keyB}) {
			t.Errorf("publishing %v: added %v", on, added)
		}

		lost := true
		f.hook("send", func(p map[string]any) string {
			if p["sticker"] != nil && lost {
				lost = false
				return `error {"code":-1,"message":"Failed to send sticker: Sticker pack not found"}`
			}
			return `{"timestamp":2000}`
		})
		if ids := c.Send(alice, "", known, nil, 0, nil, feature.Markup{}); !reflect.DeepEqual(ids, []int64{2000}) || len(f.calls("addStickerPack")) != 2 {
			t.Errorf("lost: ids %v, added %d", ids, len(f.calls("addStickerPack")))
		}
		if n := len(f.calls("uploadStickerPack")); n != 0 {
			t.Errorf("publishing %v: %d published", on, n)
		}
	}
}

// A known pack signal-cli can't be given isn't replaced by one published
// here: its stickers go as pictures, and it isn't asked for at each one.
func TestKnownStickerPackUnusable(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	f.set("addStickerPack", `error {"code":-3,"message":"Install sticker pack failed"}`)
	_, pic := emblems(t)
	known := pic(1)
	known[0].Set.Pack, known[0].Set.Key = packB, keyB
	c := packClient(t, f, t.TempDir(), t.TempDir())
	c.Send(alice, "An emblem.", known, nil, 0, nil, feature.Markup{})
	c.Send(alice, "An emblem.", known, nil, 0, nil, feature.Markup{})
	names, pictures := stickersSent(f)
	if len(names) != 0 || pictures != 2 || len(f.calls("addStickerPack")) != 1 || len(f.calls("uploadStickerPack")) != 0 {
		t.Errorf("stickers %v, %d pictures, added %d, published %d", names, pictures, len(f.calls("addStickerPack")), len(f.calls("uploadStickerPack")))
	}
}
