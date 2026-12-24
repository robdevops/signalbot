package bot

import (
	"errors"
	"strings"

	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/model"
)

// tuned is the core's settings that a reload may change, with the client
// of the model they name, nil with no model. It is replaced whole, never
// changed, so a reader's copy agrees with itself. Its other settings are
// as they were at startup, as Bot.cfg's are.
type tuned struct {
	*config.Config
	ai *model.Client
}

// ai is the model's client now, nil with no model. Whether there is one
// never changes while the bot runs.
func (b *Bot) ai() *model.Client {
	if t := b.tuned.Load(); t != nil {
		return t.ai
	}
	return nil
}

// spending is the daily budget, nil with no cap now.
func (b *Bot) spending() *budget {
	if d := b.daily.Load(); d.caps() {
		return d
	}
	return nil
}

// Apply puts values, by name, into the environment, those of
// config.Reloadable only, and has the core, the networks and the features
// read theirs again. Work under way carries on, chats keep their history
// and connections stay up. A setting that can't be used is logged, named in the
// error, and what it set is left as it was.
func (b *Bot) Apply(values map[string]string) error {
	b.applying.Lock()
	defer b.applying.Unlock()
	if b.closing.Load() {
		return errors.New("the bot is stopping")
	}
	if changed := config.Apply(values); len(changed) > 0 {
		logx.Noticef("reload: settings changed: %s", strings.Join(changed, ", "))
	} else {
		logx.Noticef("reload: no setting it applies changed")
	}
	// All are read, changed now or not: one that failed at an earlier
	// reload, such as a model that couldn't be checked, is tried again.
	errs := []error{b.readSettings()}
	if r, ok := b.net.(Reconfigurer); ok {
		r.ReadSettings()
	}
	for _, fn := range b.settings {
		errs = append(errs, fn())
	}
	err := errors.Join(errs...)
	if err != nil {
		for line := range strings.Lines(err.Error()) {
			logx.Errorf("reload: %s; left as it was", strings.TrimSpace(line))
		}
	}
	return err
}

// readSettings reads the core's own settings again.
func (b *Bot) readSettings() error {
	was := b.tuned.Load()
	cfg, budgetErr := was.Reread()
	now := tuned{Config: cfg, ai: was.ai}
	if was.ai == nil { // no model: only commands are answered
		b.tuned.Store(&now)
		return budgetErr
	}
	var modelErr error
	switch {
	case cfg.Model != was.Model:
		now.ai = was.ai.With(cfg.Model, cfg.Reasoning)
		caps, err := now.ai.Check(b.ctx)
		if err == nil {
			tools := b.callsTools.Load()
			b.setModel(now, caps)
			if caps.CallsTools && !tools {
				logx.Warnf("commands that need a model that can call tools may be missing until the bot is restarted")
			}
			break
		}
		modelErr = err
		cfg.Model = was.Model
		fallthrough
	case cfg.Reasoning != was.Reasoning:
		now.ai = was.ai.With(cfg.Model, cfg.Reasoning)
		b.tuned.Store(&now)
		if cfg.Reasoning != was.Reasoning {
			logx.Noticef("model %s, reasoning %s", cfg.Model, cfg.Reasoning)
		}
	default:
		b.tuned.Store(&now)
	}
	if cfg.DailyBudget != was.DailyBudget || cfg.DailyBudgetSet != was.DailyBudgetSet {
		b.setBudget(cfg)
	}
	return errors.Join(modelErr, budgetErr)
}

// setModel makes t's model the one asked, which can take caps.
func (b *Bot) setModel(t tuned, caps model.Caps) {
	b.tuned.Store(&t)
	b.images.Store(caps.Images)
	b.audio.Store(caps.Audio)
	b.files.Store(caps.PDFs)
	b.callsTools.Store(caps.CallsTools)
	logx.Noticef("model %s, reasoning %s, images %v, audio %v, PDFs %v, tools %v", t.Model, t.Reasoning, caps.Images, caps.Audio, caps.PDFs, caps.CallsTools)
	if !caps.CallsTools {
		logx.Warnf("model %s can't call tools, so tools are off", t.Model)
	}
}

// setBudget makes cfg's daily budget the cap. What each chat has spent
// today stays counted when the cap changes; what it spends while there is
// none isn't counted.
func (b *Bot) setBudget(cfg *config.Config) {
	d := b.daily.Load()
	switch {
	case cfg.DailyBudget <= 0:
		if d != nil {
			d.setLimit(0)
			logx.Noticef("no daily budget")
		}
	case !b.ai().ReportsCost() && cfg.DailyBudgetSet:
		logx.Warnf("DAILY_BUDGET=%g is ignored: only OpenRouter reports what a reply costs, so spending is not capped", cfg.DailyBudget)
	case !b.ai().ReportsCost():
		logx.Noticef("DAILY_BUDGET isn't applied: only OpenRouter reports what a reply costs")
	default:
		if d == nil {
			b.daily.Store(newBudget(cfg.StateDir, cfg.DailyBudget, b.now))
		} else {
			d.setLimit(cfg.DailyBudget)
		}
		logx.Noticef("daily budget $%.2f per chat", cfg.DailyBudget)
	}
}
