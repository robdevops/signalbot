package config

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/robdevops/signalbot/internal/kit/txt"
)

// Reloadable are the settings a reload applies to the running bot; any
// other is read only at startup.
var Reloadable = []string{
	"SIGNAL_GROUP_IDS", "SIGNAL_DM_USERS", "TELEGRAM_DM_USERS", "DISCORD_DM_USERS", "SLACK_DM_USERS",
	"GROUP_ADMINS", "SCHEDULE_ALLOWED_USERS",
	"MODEL", "MODEL_REASONING", "MODEL_SYSTEM_PROMPT", "DAILY_BUDGET", "INTRO",
	"DARKMODE", "IMAGE_MODEL", "IMAGE_QUALITY",
}

// Current is the Reloadable settings as the environment has them, "" for
// one unset.
func Current() map[string]string {
	out := map[string]string{}
	for _, k := range Reloadable {
		out[k] = os.Getenv(k)
	}
	return out
}

// Apply puts the Reloadable settings in values into the environment, where
// Env reads them, and returns the names of those that changed. One that is
// "" is unset, so it goes back to its default; one values leaves out stays,
// and any setting that isn't Reloadable is ignored.
func Apply(values map[string]string) (changed []string) {
	for _, k := range Reloadable {
		v, ok := values[k]
		if !ok || strings.TrimSpace(v) == Env(k, "") {
			continue
		}
		if err := os.Setenv(k, v); err == nil { // it fails only for a value no environment can hold
			changed = append(changed, k)
		}
	}
	return changed
}

// readTunable reads the core's settings that a reload applies, but for the
// daily budget.
func (c *Config) readTunable() {
	c.Model = Env("MODEL", "deepseek/deepseek-v4.1-flash-1214")
	c.Reasoning = strings.ToLower(Env("MODEL_REASONING", "low"))
	c.SystemPrompt = Env("MODEL_SYSTEM_PROMPT", "")
	c.Intro = Env("INTRO", DefaultIntro)
}

// Reread is c with the core's Reloadable settings read again. A
// DAILY_BUDGET that can't be read is an error, and c's is kept.
func (c *Config) Reread() (*Config, error) {
	n := *c
	n.readTunable()
	v := Env("DAILY_BUDGET", "")
	if v == "" {
		n.DailyBudget, n.DailyBudgetSet = defaultBudget, false
		return &n, nil
	}
	d, err := parseDollars("DAILY_BUDGET", v)
	if err != nil {
		return &n, err
	}
	n.DailyBudget, n.DailyBudgetSet = d, true
	return &n, nil
}

// defaultBudget is DAILY_BUDGET's default, in dollars.
const defaultBudget = 1

// parseDollars is v, the setting key's value, as dollars, 0 or more.
func parseDollars(key, v string) (float64, error) {
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || !(n >= 0) || math.IsInf(n, 0) {
		return 0, fmt.Errorf("%s=%q is not a number of dollars, 0 or more", key, txt.Clamp(v, 20))
	}
	return n, nil
}
