package bot

import (
	"cmp"
	"errors"
	"strings"

	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/model"
)

// ai is the model's client now, nil with no model. Whether there is one
// never changes while the bot runs.
func (b *Bot) ai() *model.Client { return b.client.Load() }

// spending is the daily budget, nil with no cap now.
func (b *Bot) spending() *budget {
	if limit, _ := config.DailyBudget(); limit == 0 {
		return nil
	}
	return b.budget
}

// OnSetting makes take what decides on a new value of the setting key.
func (b *Bot) OnSetting(key string, take func(value string) error) { b.takes[key] = take }

// Apply makes values, by name, the settings, those of config.Reloadable
// only. Work under way carries on, chats keep their history and connections
// stay up. A setting that can't be used is left as it was, and is named in
// the error.
func (b *Bot) Apply(values map[string]string) error {
	b.applying.Lock()
	defer b.applying.Unlock()
	if b.closing.Load() {
		return errors.New("the bot is stopping")
	}
	return config.Apply(values, b.takes)
}

// takeModel makes v the model, once the API's list has it.
func (b *Bot) takeModel(v string) error {
	ai := b.ai().With(cmp.Or(v, config.DefaultModel), b.ai().Reasoning())
	caps, err := ai.Check(b.ctx)
	if err != nil {
		return err
	}
	if caps.CallsTools && !b.callsTools.Load() {
		logx.Warnf("commands that need a model that can call tools may be missing until the bot is restarted")
	}
	b.setModel(ai, caps)
	return nil
}

func (b *Bot) takeReasoning(v string) error {
	b.client.Store(b.ai().With(b.ai().Model(), strings.ToLower(cmp.Or(v, config.DefaultReasoning))))
	return nil
}

// setModel makes ai the model asked, which can take caps.
func (b *Bot) setModel(ai *model.Client, caps model.Caps) {
	b.client.Store(ai)
	b.images.Store(caps.Images)
	b.audio.Store(caps.Audio)
	b.files.Store(caps.PDFs)
	b.callsTools.Store(caps.CallsTools)
	logx.Noticef("model %s, reasoning %s, images %v, audio %v, PDFs %v, tools %v", ai.Model(), ai.Reasoning(), caps.Images, caps.Audio, caps.PDFs, caps.CallsTools)
	if !caps.CallsTools {
		logx.Warnf("model %s can't call tools, so tools are off", ai.Model())
	}
}

// openBudget starts the daily budget, where the API reports what a reply
// costs.
func (b *Bot) openBudget() {
	limit, err := config.DailyBudget()
	if err != nil {
		logx.Warnf("%v; using %g", err, limit)
	}
	switch {
	case b.ai().ReportsCost():
		b.budget = newBudget(b.cfg.StateDir, b.now)
		if limit > 0 {
			logx.Noticef("daily budget $%.2f per chat", limit)
		}
	case limit > 0 && err == nil && config.Env("DAILY_BUDGET", "") != "":
		logx.Warnf("DAILY_BUDGET=%g is ignored: only OpenRouter reports what a reply costs, so spending is not capped", limit)
	case limit > 0:
		logx.Noticef("DAILY_BUDGET isn't applied: only OpenRouter reports what a reply costs")
	}
}
