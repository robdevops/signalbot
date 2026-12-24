package signal

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/img"
	"github.com/robdevops/signalbot/internal/kit/state"
)

// Signal has no way to send a picture as a sticker by itself: each sticker
// is one of a pack, published on Signal's servers for good and opened by
// anyone who has its ID and key, which every message with one of its
// stickers holds. So a picture goes as a sticker only if it is of a set
// (feature.StickerSet), from, in this order:
//
//   - the pack the add-on says has it, added to signal-cli once;
//   - the pack this bot published for the set, from its saved state;
//   - a pack it publishes now, once, if SIGNAL_STICKER_DIR lets it.
//
// Else, or if any of that fails, it goes as the picture on dark grey.

const (
	packWait     = 20 * time.Second // the longest a post waits for a pack to be published or added
	uploadWait   = 5 * time.Minute  // the longest signal-cli may take to publish one
	packAddAgain = 10 * time.Minute // how long after a pack couldn't be added it is tried again

	// A published pack's name and maker, shown to whoever opens it: they
	// say nothing of the bot, its account or the add-on.
	packTitle  = "Stickers"
	packAuthor = "Bot"
)

// stickers is the sticker packs the bot sends from. Its zero value uses the
// packs add-ons name, and publishes and saves none.
type stickers struct {
	doc  *state.Doc // saved; nil if it can't be
	dir  string     // where a pack is put for signal-cli to read (SIGNAL_STICKER_DIR); "" publishes none
	wait time.Duration

	mu     sync.Mutex
	saved  savedStickers
	run    map[string]chan struct{} // the sets being published, by ID, each closed when done
	failed map[string]bool          // the sets that can't be published this run
	adding sync.Mutex               // held while a pack is added to signal-cli
	missed map[string]time.Time     // when each pack couldn't be added
}

// savedStickers is signal-stickers.json.
type savedStickers struct {
	Sets  map[string]*publishedSet `json:"sets,omitempty"`  // by the set's ID: those this bot published, or began to
	Added []string                 `json:"added,omitempty"` // the IDs of add-ons' packs signal-cli was given
}

// publishedSet is a set whose publishing began, at Began, and with PackID,
// the pack it made. One without was cut short, so it may or may not be on
// Signal's servers, and isn't tried again.
type publishedSet struct {
	Began    time.Time      `json:"began"`
	PackID   string         `json:"packId,omitempty"`
	PackKey  string         `json:"packKey,omitempty"`
	Stickers map[string]int `json:"stickers,omitempty"` // each picture's hash: its sticker's number
}

// open loads the packs saved in doc, logs each one this bot published, so
// its details can be copied, and lets packs be published through dir.
func (s *stickers) open(doc *state.Doc, dir string) {
	if _, err := doc.Load(&s.saved); err != nil {
		log.Errorf("%v; no sticker pack is published or saved until it can be", err)
		s.saved = savedStickers{}
		return
	}
	s.doc = doc
	for _, id := range slices.Sorted(maps.Keys(s.saved.Sets)) {
		if p := s.saved.Sets[id]; p == nil {
			delete(s.saved.Sets, id)
		} else if p.PackID == "" {
			log.Warnf("sticker set %s: an upload begun %s never said how it ended, so it isn't tried again; to try again, which may publish a second pack, stop the bot and remove the set from %s", id, p.Began.Format(time.RFC3339), doc.Path())
		} else {
			logPack(id, p)
		}
	}
	if dir == "" {
		return
	}
	if err := usableDir(dir); err != nil {
		log.Errorf("SIGNAL_STICKER_DIR can't be used, so no sticker pack is published: %v", err)
		return
	}
	s.dir = dir
	log.Warnf("sticker packs may be published (SIGNAL_STICKER_DIR is set): each set of stickers an add-on offers, once, for good; unset it when done")
}

// usableDir fails unless dir is a full path the bot can write to.
func usableDir(dir string) error {
	if !filepath.IsAbs(dir) {
		return errors.New("it isn't a full path")
	}
	f, err := os.CreateTemp(dir, ".check-*")
	if err != nil {
		return err
	}
	f.Close()
	return os.Remove(f.Name())
}

// logPack logs the pack p that the set called id was published as, in one
// line that can be copied: the details an add-on needs to send its stickers
// from any bot. They are no secret, as every message with one has them.
func logPack(id string, p *publishedSet) {
	b, _ := json.Marshal(struct {
		Set      string         `json:"set"`
		PackID   string         `json:"packId"`
		PackKey  string         `json:"packKey"`
		Stickers map[string]int `json:"stickers"`
	}{id, p.PackID, p.PackKey, p.Stickers}) // plain values, which always encode
	log.Noticef("sticker pack published: %s", b)
}

// uploads reports whether the bot may publish packs.
func (s *stickers) uploads() bool { return s.dir != "" }

// sendSticker sends pic, one of a set, as a sticker of its pack, and says
// whether it went, or may have: false leaves it to go as a picture.
func (c *Client) sendSticker(chat feature.Chat, pic feature.Picture, replyTo int64) (ts int64, went bool) {
	set := pic.Set
	uri, name := "", ""
	if set.Pack != "" {
		if !c.addPack(set.Pack, set.Key, false) {
			return 0, false
		}
		uri, name = packURI(set.Pack, set.Key), fmt.Sprintf("%s:%d", set.Pack, set.Number)
	} else {
		p := c.published(set)
		if p == nil {
			return 0, false
		}
		n, ok := p.Stickers[set.Picture]
		if !ok {
			return 0, false
		}
		uri, name = packURI(p.PackID, p.PackKey), fmt.Sprintf("%s:%d", p.PackID, n)
	}
	ts, err := c.postSticker(chat, name, replyTo)
	var no *refusal
	if errors.As(err, &no) && strings.Contains(strings.ToLower(no.message), "sticker") {
		// signal-cli has lost the pack, such as after its account was set
		// up again: it is given it again, once.
		if id, key, ok := parsePackURI(uri); ok && c.addPack(id, key, true) {
			ts, err = c.postSticker(chat, name, replyTo)
		}
	}
	switch {
	case err == nil:
		return ts, true
	case errors.As(err, &no), errors.Is(err, errNotConnected):
		log.Warnf("a sticker goes as a picture instead: %v", err)
		return 0, false
	}
	log.Errorf("send failed: %v", err) // it may have gone, so no picture too
	return 0, true
}

// addPack gives signal-cli the pack id with key, once ever, or again if
// again, and says whether it has it. It waits at most s.wait.
func (c *Client) addPack(id, key string, again bool) bool {
	s := &c.stickers
	s.adding.Lock()
	defer s.adding.Unlock()
	s.mu.Lock()
	has, missed := slices.Contains(s.saved.Added, id), time.Since(s.missed[id]) < packAddAgain
	s.mu.Unlock()
	if has && !again {
		return true
	}
	if missed {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.longest())
	defer cancel()
	var out any
	err := c.call(ctx, "addStickerPack", map[string]any{"uri": []string{packURI(id, key)}}, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if s.missed == nil {
			s.missed = map[string]time.Time{}
		}
		s.missed[id] = time.Now()
		log.Warnf("a sticker pack couldn't be added to signal-cli, so its stickers go as pictures: %v", err)
		return false
	}
	delete(s.missed, id)
	if again {
		// Not twice in a row: if the next send fails too, wait.
		if s.missed == nil {
			s.missed = map[string]time.Time{}
		}
		s.missed[id] = time.Now()
	}
	if !has {
		s.saved.Added = append(s.saved.Added, id)
		s.save()
	}
	return true
}

// longest is how long a post may wait for a pack.
func (s *stickers) longest() time.Duration {
	if s.wait > 0 {
		return s.wait
	}
	return packWait
}

// save saves the packs, if they can be. s.mu is held.
func (s *stickers) save() error {
	if s.doc == nil {
		return errors.New("the saved sticker packs couldn't be read")
	}
	err := s.doc.Save(s.saved)
	if err != nil {
		log.Errorf("sticker packs not saved: %v", err)
	}
	return err
}

// published is the pack this bot published for set, published now if it may
// be and never was, or nil if there is none, or none yet: one being
// published is waited for at most s.wait, then goes on without the post.
func (c *Client) published(set *feature.StickerSet) *publishedSet {
	s := &c.stickers
	s.mu.Lock()
	done := s.run[set.ID]
	if done == nil {
		if p := s.saved.Sets[set.ID]; p != nil || s.dir == "" || len(set.Pictures) == 0 || s.failed[set.ID] {
			s.mu.Unlock()
			if p != nil && p.PackID != "" {
				return p
			}
			return nil
		}
		if s.saved.Sets == nil {
			s.saved.Sets = map[string]*publishedSet{}
		}
		if s.run == nil {
			s.run, s.failed = map[string]chan struct{}{}, map[string]bool{}
		}
		done = make(chan struct{})
		s.run[set.ID] = done
		go func() {
			defer close(done)
			defer log.Recover("publishing a sticker pack")
			c.publish(set)
		}()
	}
	s.mu.Unlock()
	select {
	case <-done:
	case <-time.After(s.longest()):
		log.Warnf("a sticker pack is still being published, so this sticker goes as a picture")
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.saved.Sets[set.ID]; p != nil && p.PackID != "" {
		return p
	}
	return nil
}

// publish publishes set as a pack, and saves and logs it. That it began is
// saved first: whatever cuts it short, it is never begun again by itself,
// unless signal-cli says that nothing was published, and then not before a
// restart.
func (c *Client) publish(set *feature.StickerSet) {
	s := &c.stickers
	p := &publishedSet{Began: time.Now().UTC().Truncate(time.Second), Stickers: map[string]int{}}
	for i, h := range set.Hashes {
		p.Stickers[h] = i
	}
	undo := func(why error) {
		log.Errorf("a sticker pack wasn't published, so its stickers go as pictures: %v", why)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.failed[set.ID] = true
		if s.saved.Sets[set.ID] != nil {
			delete(s.saved.Sets, set.ID)
			s.save()
		}
		delete(s.run, set.ID)
	}
	path, err := writePack(s.dir, set.Pictures)
	if err != nil {
		undo(err)
		return
	}
	defer os.Remove(path)
	s.mu.Lock()
	s.saved.Sets[set.ID] = &publishedSet{Began: p.Began}
	err = s.save()
	s.mu.Unlock()
	if err != nil {
		undo(err)
		return
	}
	log.Noticef("publishing a sticker pack of %d", len(set.Pictures))
	ctx, cancel := context.WithTimeout(context.Background(), uploadWait)
	defer cancel()
	var r struct {
		URL string `json:"url"`
	}
	err = c.call(ctx, "uploadStickerPack", map[string]any{"path": path}, &r)
	var no *refusal
	if errors.Is(err, errNotConnected) || errors.As(err, &no) && (no.code == codeUser || no.code == codeNoMethod) {
		undo(err)
		return
	}
	id, key, ok := parsePackURI(r.URL)
	if err == nil && !ok {
		err = errors.New("signal-cli's answer has no pack")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.run, set.ID)
	if err != nil {
		log.Errorf("sticker set %s: can't tell whether its pack was published, so it isn't tried again, and its stickers go as pictures: %v", set.ID, err)
		return
	}
	p.PackID, p.PackKey = id, key
	s.saved.Sets[set.ID] = p
	logPack(set.ID, p) // before it is saved: if that fails, this is all there is of it
	s.save()
}

// signal-cli's error codes that say a request did nothing: it was wrong,
// or this signal-cli has no such method.
const (
	codeUser     = -1
	codeNoMethod = -32601
)

// writePack puts a sticker pack of pictures in dir, for signal-cli to read,
// as a zip under a name nobody can guess, and returns its path.
func writePack(dir string, pictures [][]byte) (path string, err error) {
	type entry struct {
		File        string `json:"file"`
		ContentType string `json:"contentType"`
		Emoji       string `json:"emoji"`
	}
	manifest := struct {
		Title    string  `json:"title"`
		Author   string  `json:"author"`
		Stickers []entry `json:"stickers"`
	}{Title: packTitle, Author: packAuthor}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	add := func(name string, data []byte) error {
		w, err := z.Create(name)
		if err == nil {
			_, err = w.Write(data)
		}
		return err
	}
	for i, pic := range pictures {
		data, err := img.SquareSticker(pic)
		if err != nil {
			return "", fmt.Errorf("sticker %d of %d: %w", i+1, len(pictures), err)
		}
		e := entry{File: fmt.Sprintf("%d.webp", i), ContentType: "image/webp"}
		if err := add(e.File, data); err != nil {
			return "", err
		}
		manifest.Stickers = append(manifest.Stickers, e)
	}
	m, _ := json.Marshal(manifest) // plain values, which always encode
	if err := errors.Join(add("manifest.json", m), z.Close()); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "stickers-*.zip")
	if err != nil {
		return "", err
	}
	_, err = f.Write(b.Bytes())
	err = errors.Join(err, f.Chmod(0o644), f.Close()) // signal-cli is another user
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// packURI is the link that opens a pack, as Signal's apps write it.
func packURI(id, key string) string {
	return "https://signal.art/addstickers/#pack_id=" + id + "&pack_key=" + key
}

var hexOnly = regexp.MustCompile(`^[0-9a-f]+$`)

// parsePackURI is packURI's reverse.
func parsePackURI(uri string) (id, key string, ok bool) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", "", false
	}
	q, err := url.ParseQuery(u.Fragment)
	id, key = strings.ToLower(q.Get("pack_id")), strings.ToLower(q.Get("pack_key"))
	return id, key, err == nil && hexOnly.MatchString(id) && hexOnly.MatchString(key)
}
