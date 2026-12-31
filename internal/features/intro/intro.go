// Package intro answers "/intro", and its alias "/help", without the model,
// with the bot's introduction (INTRO), the same text the model gives when
// asked: a DM's in a DM.
package intro

import (
	"context"

	"github.com/robdevops/signalbot/internal/feature"
)

// Register adds /intro and /help to h.
func Register(h feature.Host) error {
	answer := func(_ context.Context, m feature.Message, args string) feature.Action {
		if args != "" {
			return feature.Action{} // only the command itself; anything more carries on
		}
		info := h.Info()
		intro := h.Net(m.Chat).Intro // its network's: in a group or a DM, with the bot's name there
		if info.Model != "" {        // with no model, nothing does
			intro += "\n\nThis message did not use the model."
		}
		return feature.Action{Answer: intro}
	}
	for _, name := range []string{"intro", "help"} {
		if err := h.Command(feature.Command{Name: name}, answer); err != nil {
			return err
		}
	}
	return nil
}
