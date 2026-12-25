package mcp

import (
	"slices"
	"strconv"
	"testing"
	"time"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/feature/featuretest"
)

// A timer op turns on a DM's timer. One out of range, without a lease or
// without post is refused.
func TestTimerOp(t *testing.T) {
	a, _ := reportAddon(t, &pressConn{result: `{"content":[]}`})
	h := a.host.(*featuretest.Host)
	h.TimerSet = true
	dm := a.chatID(inDM)
	const week = 7 * 24 * 3600
	n := 0
	set := func(secs int64) bool {
		n++
		return a.apply(ext.Op{ID: strconv.Itoa(n), Op: "timer", Chat: dm, Timer: secs}) == ""
	}
	if set(week) {
		t.Error("without a lease")
	}
	a.lease(inDM)
	for _, secs := range []int64{0, 3599, 4*week + 1, 1 << 62} {
		if set(secs) {
			t.Errorf("%d seconds", secs)
		}
	}
	a.cfg.Post = false
	if set(week) {
		t.Error("without post")
	}
	a.cfg.Post = true
	if !set(week) {
		t.Error("refused")
	}
	eventually(t, "the timer", func() bool {
		return slices.Equal(h.Vanishes(), []featuretest.Vanish{{Chat: inDM, D: 7 * 24 * time.Hour}})
	})
}
