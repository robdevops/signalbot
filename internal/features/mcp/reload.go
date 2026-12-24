package mcp

import (
	"context"
	"sync"
	"time"

	ext "github.com/robdevops/signalbot/addon"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// reloadTimeout is how long an addon has to reload: it may read many
// files, or fetch some.
const reloadTimeout = 10 * time.Minute

// reload passes the bot's reload to every addon that offered to take it,
// all at once, and waits for them, logging how each went. The others are
// left as they are.
func (k *keeper) reload(ctx context.Context) {
	var wg sync.WaitGroup
	for _, a := range k.addons {
		if !a.reloads.Load() {
			logx.Noticef("MCP server %s doesn't take a reload, so it is left as it is", a.server)
			continue
		}
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, reloadTimeout)
			defer cancel()
			if _, err := a.conn.call(ctx, ext.MethodReload, nil); err != nil {
				logx.Warnf("MCP server %s failed to reload: %s", a.server, errCode(err))
				return
			}
			logx.Noticef("MCP server %s reloaded", a.server)
		})
	}
	wg.Wait()
}
