package signal

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/state"
)

// Signal has no way to send a picture as a sticker by itself: each sticker
// is one of a pack published on Signal's servers. So a picture goes as a
// sticker only if the add-on names the pack that has it, which signal-cli is
// given once. Else, or if that fails, it goes as the picture on dark grey.

const (
	packWait     = 20 * time.Second // the longest a post waits for a pack to be added
	packAddAgain = 10 * time.Minute // how long after a pack couldn't be added it is tried again
)

// packAwayAgain is packAddAgain where Signal couldn't be reached: less than
// a post waits between tries in a long outage, so it goes as a sticker after
// it, but enough that not every post asks. Tests shorten it.
var packAwayAgain = 30 * time.Second

// stickers is the sticker packs the bot sends from. Its zero value saves none.
type stickers struct {
	doc *state.Doc // saved; nil if it can't be

	mu     sync.Mutex // held while a pack is added to signal-cli, too
	saved  savedStickers
	missed map[string]time.Time // until when each pack that couldn't be added isn't tried again
}

// savedStickers is signal-stickers.json.
type savedStickers struct {
	Added []string `json:"added,omitempty"` // the IDs of add-ons' packs signal-cli was given
}

// open loads the packs saved in doc.
func (s *stickers) open(doc *state.Doc) {
	if _, err := doc.Load(&s.saved); err != nil {
		log.Errorf("%v; no sticker pack is saved until it can be", err)
		s.saved = savedStickers{}
		return
	}
	s.doc = doc
}

// sendSticker sends the sticker that pack has, and says whether it went, or
// may have: false leaves it to go as a picture.
func (c *Client) sendSticker(chat feature.Chat, pack feature.StickerPack, replyTo int64) (ts int64, went bool, err error) {
	if !c.addPack(pack, false) {
		return 0, false, nil
	}
	name := fmt.Sprintf("%s:%d", pack.ID, pack.Number)
	ts, err = c.postSticker(chat, name, replyTo)
	var no *refusal
	if errors.As(err, &no) && strings.Contains(strings.ToLower(no.message), "sticker") {
		// signal-cli has lost the pack, such as after its account was set
		// up again: it is given it again, once.
		if c.addPack(pack, true) {
			ts, err = c.postSticker(chat, name, replyTo)
		}
	}
	switch {
	case err == nil:
		return ts, true, nil
	case errors.As(err, &no), errors.Is(err, errNotConnected):
		log.Warnf("a sticker goes as a picture instead: %v", err)
		return 0, false, err
	}
	log.Errorf("send failed: %v", err) // it may have gone, so no picture too
	return 0, true, err
}

// addPack gives signal-cli the pack, once ever, or again if again, and says
// whether it has it. It waits at most packWait.
func (c *Client) addPack(pack feature.StickerPack, again bool) bool {
	s := &c.stickers
	s.mu.Lock()
	defer s.mu.Unlock()
	has := slices.Contains(s.saved.Added, pack.ID)
	if has && !again {
		return true
	}
	if time.Now().Before(s.missed[pack.ID]) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), packWait)
	defer cancel()
	uri := "https://signal.art/addstickers/#pack_id=" + pack.ID + "&pack_key=" + pack.Key
	var out any
	err := c.call(ctx, "addStickerPack", map[string]any{"uri": []string{uri}}, &out)
	if s.missed == nil {
		s.missed = map[string]time.Time{}
	}
	if err != nil {
		switch why := kind(err); {
		case errors.Is(err, errNotConnected), why == feature.Unsure && !errors.Is(err, context.DeadlineExceeded):
			// signal-cli is gone: until it is back, asking fails at once
		case why == feature.Down:
			s.missed[pack.ID] = time.Now().Add(packAwayAgain)
		default: // refused, or too slow, which each post would wait for
			s.missed[pack.ID] = time.Now().Add(packAddAgain)
		}
		log.Warnf("a sticker pack couldn't be added to signal-cli, so its stickers go as pictures: %v", err)
		return false
	}
	delete(s.missed, pack.ID)
	if again {
		s.missed[pack.ID] = time.Now().Add(packAddAgain) // not twice in a row: if the next send fails too, wait
	}
	if !has {
		s.saved.Added = append(s.saved.Added, pack.ID)
		if s.doc != nil {
			if err := s.doc.Save(s.saved); err != nil {
				log.Errorf("sticker packs not saved: %v", err)
			}
		}
	}
	return true
}
