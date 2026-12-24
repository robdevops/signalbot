package config

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// Apply sets what changed of the Reloadable settings alone, and an empty
// value goes back to the default.
func TestApply(t *testing.T) {
	for _, k := range Reloadable {
		t.Setenv(k, "")
	}
	t.Setenv("MODEL", "a/one")
	t.Setenv("INTRO", "hello")
	t.Setenv("HISTORY_MAX", "10")
	got := Apply(map[string]string{"MODEL": "", "INTRO": " hello ", "DAILY_BUDGET": "3", "HISTORY_MAX": "5"})
	if !slices.Equal(got, []string{"MODEL", "DAILY_BUDGET"}) {
		t.Errorf("changed %q", got)
	}
	if Env("MODEL", "default") != "default" || Env("INTRO", "") != "hello" || Env("DAILY_BUDGET", "") != "3" || Env("HISTORY_MAX", "") != "10" {
		t.Errorf("now %v", Current())
	}
	if c := Current(); len(c) != len(Reloadable) || c["DAILY_BUDGET"] != "3" {
		t.Errorf("Current %v", c)
	}
}

func TestReread(t *testing.T) {
	for _, k := range Reloadable {
		t.Setenv(k, "")
	}
	was := &Config{Model: "a/one", DailyBudget: 7, DailyBudgetSet: true, HistoryMax: 3}
	for _, bad := range []string{"lots", "-1", "NaN", "Inf"} {
		t.Setenv("DAILY_BUDGET", bad)
		if c, err := was.Reread(); err == nil || c.DailyBudget != 7 || !c.DailyBudgetSet {
			t.Errorf("%s: %+v, %v", bad, c, err)
		}
	}
	t.Setenv("DAILY_BUDGET", "0")
	t.Setenv("MODEL", "a/two")
	c, err := was.Reread()
	if err != nil || c.DailyBudget != 0 || !c.DailyBudgetSet || c.Model != "a/two" || c.HistoryMax != 3 || was.Model != "a/one" {
		t.Errorf("%+v, %v", c, err)
	}
	t.Setenv("DAILY_BUDGET", "")
	if c, err := was.Reread(); err != nil || c.DailyBudget != defaultBudget || c.DailyBudgetSet {
		t.Errorf("unset: %+v, %v", c, err)
	}
}

// docs/CONFIGURATION.md lists just the settings a reload applies.
func TestReloadableIsDocumented(t *testing.T) {
	data, err := os.ReadFile("../../docs/CONFIGURATION.md")
	if err != nil {
		t.Fatal(err)
	}
	_, list, _ := strings.Cut(string(data), "keeping its chats and connections: ")
	list, _, _ = strings.Cut(list, ". ")
	if want := "`" + strings.Join(Reloadable, "`, `") + "`"; list != want {
		t.Errorf("listed\n%s\nwant\n%s", list, want)
	}
}
