package config

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

// Reloadable are the settings a reload applies to the running bot. The
// environment holds them for all of it: each is read with Env when it is
// used, never kept. Any other is read only at startup.
var Reloadable = []string{
	"SIGNAL_GROUP_IDS", "SIGNAL_DM_USERS", "TELEGRAM_DM_USERS", "DISCORD_DM_USERS", "SLACK_DM_USERS",
	"GROUP_ADMINS", "SCHEDULE_ALLOWED_USERS",
	"MODEL", "MODEL_REASONING", "MODEL_SYSTEM_PROMPT", "DAILY_BUDGET", "INTRO",
	"DARKMODE", "IMAGE_QUALITY", "IMAGE_MODEL", // in this order: IMAGE_MODEL's check reads the quality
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

// Apply puts the Reloadable settings in values into the environment and
// logs the names of those that changed. One that is "" is unset, so it goes
// back to its default; one values leaves out stays, and any setting that
// isn't Reloadable is ignored. One that its function in take fails on is
// left as it was, logged and named in the error.
func Apply(values map[string]string, take map[string]func(value string) error) error {
	var changed []string
	var errs []error
	for _, k := range Reloadable {
		v, ok := values[k]
		if v = strings.TrimSpace(v); !ok || v == Env(k, "") {
			continue
		}
		var err error
		if fn := take[k]; fn != nil {
			err = fn(v)
		}
		if err == nil {
			err = os.Setenv(k, v)
		}
		if err != nil {
			logx.Errorf("reload: %v; left as it was", err)
			errs = append(errs, err)
			continue
		}
		changed = append(changed, k)
	}
	logx.Noticef("reload: settings changed: %s", cmp.Or(strings.Join(changed, ", "), "none"))
	return errors.Join(errs...)
}

// DailyBudget is DAILY_BUDGET, US dollars each chat (a group or a DM) may
// spend a day, 0 for no cap; 1 if it isn't set, or, with an error, can't be
// used.
func DailyBudget() (float64, error) { return Dollars(Env("DAILY_BUDGET", "")) }

// Dollars is DailyBudget for the value v.
func Dollars(v string) (float64, error) {
	if v == "" {
		return 1, nil
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || !(n >= 0) || math.IsInf(n, 0) {
		return 1, fmt.Errorf("DAILY_BUDGET=%q is not a number of dollars, 0 or more", txt.Clamp(v, 20))
	}
	return n, nil
}
