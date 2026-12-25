package bot

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/feature"
)

// tunable starts a bot whose Reloadable settings are the environment's,
// with a state directory of its own, as a reload may start a budget.
func tunable(t *testing.T, o options) *harness {
	t.Helper()
	for _, k := range config.Reloadable {
		t.Setenv(k, "")
	}
	t.Setenv("MODEL", "test/test-model")
	set := o.cfg
	o.cfg = func(c *config.Config) {
		c.StateDir = t.TempDir()
		if set != nil {
			set(c)
		}
	}
	return start(t, o)
}

// apply reloads with the settings in values changed, and the rest as now.
func (h *harness) apply(values map[string]string) error {
	h.t.Helper()
	return h.b.Apply(values)
}

// A reload changes the prompt, the intro and the reasoning, and keeps the
// chat; a setting removed goes back to its default.
func TestApplyKeepsTheChat(t *testing.T) {
	h := tunable(t, options{})
	h.ask(dm("first"))
	if err := h.apply(map[string]string{"MODEL_SYSTEM_PROMPT": "Rhyme always.", "INTRO": "I am {model}", "MODEL_REASONING": "High"}); err != nil {
		t.Fatal(err)
	}
	r, _ := h.ask(dm("second"))
	if !strings.Contains(system(r), "\nRhyme always.\n") {
		t.Errorf("system prompt %q", system(r))
	}
	equal(t, "history", contents(r), []string{"user: first", "assistant: ok", "user: second"})
	if e, _ := r["reasoning"].(map[string]any); e["effort"] != "high" {
		t.Errorf("reasoning %v", r["reasoning"])
	}
	if in := h.b.Net(feature.Chat{User: aliceID}).Intro; in != "I am test-model" {
		t.Errorf("intro %q", in)
	}
	if err := h.apply(map[string]string{"MODEL_SYSTEM_PROMPT": "", "INTRO": ""}); err != nil {
		t.Fatal(err)
	}
	r, _ = h.ask(dm("third"))
	if strings.Contains(system(r), "Rhyme") {
		t.Errorf("system prompt %q", system(r))
	}
	if logs := h.logs.String(); !strings.Contains(logs, "reload: settings changed: MODEL_REASONING, MODEL_SYSTEM_PROMPT, INTRO\n") || strings.Contains(logs, "Rhyme") {
		t.Errorf("logs %s", logs)
	}
}

// A new model is used once the list has it; one it hasn't leaves the old
// one, while the other settings still apply, and is tried again next time.
func TestApplyModel(t *testing.T) {
	h := tunable(t, options{tools: true})
	err := h.apply(map[string]string{"MODEL": "test/unknown", "MODEL_SYSTEM_PROMPT": "Be brief."})
	if err == nil || !strings.Contains(err.Error(), "test/unknown") {
		t.Fatalf("error %v", err)
	}
	r, _ := h.ask(dm("question 1"))
	if r["model"] != "test/test-model" || !strings.Contains(system(r), "\nBe brief.\n") {
		t.Fatalf("model %v, system %q", r["model"], system(r))
	}
	if err := h.apply(map[string]string{"MODEL": "test/unknown"}); err == nil {
		t.Fatal("the unknown model wasn't tried again")
	}
	if err := h.apply(map[string]string{"MODEL": "test/other-model"}); err != nil {
		t.Fatal(err)
	}
	r, _ = h.ask(dm("question 2"))
	if r["model"] != "test/other-model" || h.b.callsTools.Load() || h.b.images.Load() {
		t.Fatalf("model %v, tools %v, images %v", r["model"], h.b.callsTools.Load(), h.b.images.Load())
	}
}

// A reload changes, ends and starts the daily budget; what was spent under
// a cap still counts under the next. One that isn't a number changes nothing.
func TestApplyBudget(t *testing.T) {
	h := tunable(t, options{cfg: func(*config.Config) { t.Setenv("DAILY_BUDGET", "5") }})
	limit := func() float64 { _, n, _ := h.b.spending().usage(aliceID); return n }
	h.ask(dm("question 3")) // costs 0.001
	set := func(v string) error { return h.apply(map[string]string{"DAILY_BUDGET": v}) }
	if err := set("lots"); err == nil || h.b.spending() == nil || limit() != 5 {
		t.Fatalf("a bad budget: %v", err)
	}
	if err := set("0"); err != nil || h.b.spending() != nil {
		t.Fatalf("no budget: %v", err)
	}
	h.ask(dm("question 4"))
	if err := set("0.0005"); err != nil {
		t.Fatal(err)
	}
	n := len(h.requests())
	h.receive(dm("question 5"))
	h.nextSend()
	if len(h.requests()) != n {
		t.Fatal("a chat over the new budget was answered")
	}
	if err := set("2"); err != nil || limit() != 2 {
		t.Fatalf("raised: %v", err)
	}
	h.ask(dm("question 6"))

	h = tunable(t, options{}) // no cap at startup
	if err := set("3"); err != nil || h.b.spending() == nil || limit() != 3 {
		t.Fatalf("a first budget: %v", err)
	}
}

// A feature is asked about a changed setting alone; one it can't use stays
// as it was, and the rest still change. A tool group that is off isn't offered.
func TestApplyAsksFeatures(t *testing.T) {
	b := &Bot{takes: map[string]func(string) error{}}
	for _, k := range config.Reloadable {
		t.Setenv(k, "")
	}
	var asked []string
	b.OnSetting("DARKMODE", func(v string) error { asked = append(asked, v); return errors.New("X is odd") })
	b.OnSetting("IMAGE_QUALITY", func(v string) error { asked = append(asked, v); return nil })
	b.OnSetting("IMAGE_MODEL", func(v string) error { t.Error("asked about one that didn't change"); return nil })
	set := map[string]string{"DARKMODE": "odd", "IMAGE_QUALITY": "low", "IMAGE_MODEL": ""}
	if err := b.Apply(set); err == nil || err.Error() != "X is odd" {
		t.Errorf("error %v", err)
	}
	if !slices.Equal(asked, []string{"odd", "low"}) || config.Env("DARKMODE", "") != "" || config.Env("IMAGE_QUALITY", "") != "low" {
		t.Errorf("asked %q, now %v", asked, config.Current())
	}
	b.closing.Store(true)
	if b.Apply(set) == nil || len(asked) != 2 {
		t.Error("applied while stopping")
	}

	off := true
	h := tunable(t, options{tools: true, features: func(b *Bot) {
		b.OfferTools(feature.ToolGroup{Names: []string{"notes"}, Listing: "notes", Off: func() bool { return off },
			Tools: []feature.Tool{{Name: "note", Description: "d", Schema: []byte(`{"type":"object"}`)}}})
	}})
	r, _ := h.ask(dm("question 7"))
	if _, ok := r["tools"]; ok || len(h.b.toolNames(false)) != 0 {
		t.Errorf("offered while off: %v", r["tools"])
	}
	off = false
	r, _ = h.ask(dm("question 8"))
	if ts, _ := r["tools"].([]any); len(ts) != 1 || len(h.b.toolNames(false)) != 1 {
		t.Errorf("offered %v", r["tools"])
	}
}
