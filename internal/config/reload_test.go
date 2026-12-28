package config

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/robdevops/signalbot/internal/kit/logx"
)

// Apply sets what changed of the Reloadable settings alone, and an empty
// value goes back to the default; one that can't be used stays as it was.
func TestApply(t *testing.T) {
	for _, k := range Reloadable {
		t.Setenv(k, "")
	}
	t.Setenv("MODEL", "a/one")
	t.Setenv("INTRO", "hello")
	t.Setenv("HISTORY_MAX", "10")
	var logs logx.Buffer
	defer logx.SetOutput(&logs, &logs, true)()
	odd := map[string]func(string) error{"DARKMODE": func(v string) error { return errors.New(v + " is odd") }}
	err := Apply(map[string]string{"MODEL": "", "INTRO": " hello ", "DAILY_BUDGET": "3", "HISTORY_MAX": "5", "DARKMODE": "x"}, odd)
	if err == nil || err.Error() != "x is odd" || !strings.Contains(logs.String(), "changed: MODEL, DAILY_BUDGET\n") {
		t.Errorf("%v; logs %s", err, logs.String())
	}
	if Env("MODEL", "default") != "default" || Env("INTRO", "") != "hello" || Env("DAILY_BUDGET", "") != "3" || Env("HISTORY_MAX", "") != "10" || Env("DARKMODE", "") != "" {
		t.Errorf("now %v", Current())
	}
	if c := Current(); len(c) != len(Reloadable) || c["DAILY_BUDGET"] != "3" {
		t.Errorf("Current %v", c)
	}
}

// IMAGE_QUALITY is applied before IMAGE_MODEL, whose check reads it, so one
// reload can mend it and turn pictures on.
func TestApplyQualityBeforeModel(t *testing.T) {
	for _, k := range Reloadable {
		t.Setenv(k, "")
	}
	t.Setenv("IMAGE_MODEL", "off")
	t.Setenv("IMAGE_QUALITY", "ultra")
	defer logx.SetOutput(&logx.Buffer{}, &logx.Buffer{}, true)()
	var saw string
	err := Apply(map[string]string{"IMAGE_MODEL": "x/painter", "IMAGE_QUALITY": "high"}, map[string]func(string) error{
		"IMAGE_MODEL": func(string) error { saw = Env("IMAGE_QUALITY", ""); return nil },
	})
	if err != nil || saw != "high" {
		t.Errorf("%v; IMAGE_MODEL's check saw the quality %q", err, saw)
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
