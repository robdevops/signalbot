package feature

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/robdevops/signalbot/internal/kit/allow"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// GroupRefusal is why user may not change chat's what, such as "RSS feeds";
// "" if they may. A DM's person manages their own; in a group, p says who
// may: as listed by any ID they go by, or as one of that group's admins or
// mods, asked of the network only then, which may be slow to answer.
func GroupRefusal(ctx context.Context, h Host, p allow.Policy, chat Chat, user, what string) string {
	name := ""
	if chat.GroupID == "" || p.Allows(func() (admin, mod bool) {
		gs, err := h.Groups(ctx, user)
		if err != nil {
			logx.Ctx(ctx).Warnf("listing groups failed: %v", err)
			return false, false
		}
		// A forum topic's chat is its group's ID, "/" and the topic.
		i := slices.IndexFunc(gs, func(g Group) bool {
			return g.ID == chat.GroupID || strings.HasPrefix(chat.GroupID, g.ID+"/")
		})
		if i < 0 {
			return false, false
		}
		name = gs[i].Name
		return gs[i].Admin, gs[i].Mod
	}, h.IDs(user)...) {
		return ""
	}
	if p.Who() == "" {
		return "Changing this group's " + what + " isn't open to you."
	}
	return "Only " + cmp.Or(name, "this group") + "'s " + p.Who() + " can change its " + what + "."
}
