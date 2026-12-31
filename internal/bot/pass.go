package bot

import (
	"context"
	"strings"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/allow"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// A DM pass (feature.PassHooks) lets someone the DM gate refuses reach one
// feature in their DM. The network hands on what they send there marked
// Pass, and the core gives it to the pass's hooks alone: never to the
// OnMessage, OnEvent or OnPress hooks, OnTurn or the model, and never into
// history. What no pass hook takes is dropped and logged as any refused DM
// (refuseDM).

// passed reports whether chat, a DM, holds a DM pass now. It never blocks.
func (b *Bot) passed(chat feature.Chat) bool {
	return chat.GroupID == "" && chat.User != "" && b.pass.Passed != nil && b.pass.Passed(chat)
}

// passSends reports whether a post marked Pass may go to chat, a DM, now:
// the pass's Sends, or else Passed. It never blocks.
func (b *Bot) passSends(chat feature.Chat) bool {
	if chat.GroupID != "" || chat.User == "" {
		return false
	}
	if b.pass.Sends != nil {
		return b.pass.Sends(chat)
	}
	return b.passed(chat)
}

// refuseDM logs a DM no pass hook took, as chat's network logs any DM its
// gate refused: by its sender's ID, once.
func (b *Bot) refuseDM(chat feature.Chat) {
	setting := strings.ToUpper(b.on(chat).Net().Name) + "_DM_USERS"
	r, _ := b.refused.LoadOrStore(setting, &allow.Refused{Setting: setting, L: b.log(chat)})
	r.(*allow.Refused).Log(chat.User)
}

// editNote is " (edit)" for an edit, for the log.
func editNote(msg feature.Message) string {
	if msg.Edited != 0 {
		return " (edit)"
	}
	return ""
}

// passMessage gives a message marked Pass to the pass's Message hook, in
// its chat's slot, and sends what it answers, kept nowhere. Untaken (a
// zero Action, or one that would only ask the model), it is refused as
// the network refuses a DM; either way it goes through respond, so a
// network that waits for an answer (Answerer) hears it is done.
func (b *Bot) passMessage(ctx context.Context, msg feature.Message) {
	var act feature.Action
	if b.pass.Message != nil {
		act = b.hookedBy(ctx, msg, func(ctx context.Context, m feature.Message) feature.Action {
			a := b.pass.Message(ctx, m)
			a.ToolChoice, a.Context = "", "" // never the model, never history
			return a
		})
	}
	if act.IsZero() {
		b.refuseDM(msg.Chat)
		act = feature.Action{Done: true}
	} else {
		logx.Ctx(ctx).Infof("received dm%s (DM pass)", editNote(msg))
	}
	b.respond(ctx, msg, act, "", nil)
}

// passPress gives a press marked Pass to the pass's Press hook, in its
// chat's slot, and answers it with what the hook answers; untaken, it is
// refused as the network refuses a DM, with no answer.
func (b *Bot) passPress(ctx context.Context, r Pressed) {
	answer := ""
	defer func() { r.Answer(answer) }() // also if the hook panics
	if b.pass.Press != nil {
		if a, ok := b.pass.Press(ctx, r.Press); ok {
			answer = a
			return
		}
	}
	b.refuseDM(r.Press.Chat)
}

// passEvent gives a reaction marked Pass to the pass's Event hook, in its
// chat's slot; untaken, it is refused as the network refuses a DM.
// Nothing is ever sent for it.
func (b *Bot) passEvent(ctx context.Context, e feature.Event) {
	if b.pass.Event != nil && b.pass.Event(ctx, e) {
		return
	}
	b.refuseDM(e.Chat)
}
