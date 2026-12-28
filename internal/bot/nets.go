package bot

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// Owner is a Network that can say whether a chat is its own, by the shape
// of its IDs, so a bot on several networks sends each chat's messages on
// the one it is on. A network that can't say owns no chat but its own
// messages' when it is one of several, and every chat when it is alone.
type Owner interface {
	Owns(chat feature.Chat) bool
}

// Grouper is a Network that can look up one group a user shares with the
// bot directly, for Host.Group, where Groups may list only some (on
// Telegram, those seen since the bot started).
type Grouper interface {
	Group(ctx context.Context, user, id string) (g feature.Group, in bool, err error)
}

// Aliaser is a Network that knows the other IDs a user goes by, for
// Host.IDs: user first, then the others, such as a Signal user's number.
type Aliaser interface {
	IDs(user string) []string
}

// TimerSetter is a Network whose DMs the bot can turn a
// disappearing-messages timer on in (Host.SetTimer, Caps.SetTimer).
type TimerSetter interface {
	SetTimer(ctx context.Context, chat feature.Chat, d time.Duration) bool
}

// Deleter is a Network that can delete the bot's own message sent in chat
// (Host.Delete, Caps.Delete), and says whether it is gone,
// or if not, why.
type Deleter interface {
	Delete(ctx context.Context, chat feature.Chat, sent int64) (gone bool, why feature.Failure)
}

// Answerer is a Network that wants to know which message the bot is
// answering in a chat, so the reply goes where that message expects one,
// such as a Discord slash command's "thinking…". In the chat's slot,
// Answering comes before anything is sent for the message (msg its
// Timestamp; 0 for a scheduled post) and Answered after, whether or not
// anything was.
type Answerer interface {
	Answering(chat feature.Chat, msg int64)
	Answered(chat feature.Chat)
}

// DMLinker is a Network with a link that opens a DM with the bot, for
// Net.DMLink: "" until it knows it. It never blocks.
type DMLinker interface {
	DMLink() string
}

// DMRefuser is a Network that logs a DM its DM gate refused; the core
// calls it for a DM a pass let in that no pass hook took, so it is logged
// as any refused DM is.
type DMRefuser interface {
	RefuseDM(chat feature.Chat)
}

// DMPasser is a Network some of whose DMs can never hold a DM pass, such
// as Telegram's senders where no person is (Host.Passable). It never
// blocks.
type DMPasser interface {
	Passable(chat feature.Chat) bool
}

// Nester is a Network that shows a part of a group as a chat of its own,
// with an ID of its own, such as a Discord thread (Host.Within). It never
// blocks.
type Nester interface {
	Within(chat feature.Chat) string
}

// Reloader is a Network that keeps something it can load again, for
// Bot.Reload, such as Signal's contact list. It never blocks.
type Reloader interface {
	Reload()
}

// joined is several networks as one: each chat's calls go to the network
// that owns it, and Run, Watch and WaitID go to all of them. Its Name,
// BotName and Prompt are the first network's, and Caps what any of them
// can do: for a chat's own, ask the network that owns it (Bot.on).
type joined struct {
	all  []Network
	late sync.Map // each Network one post waited upWait for in vain
}

// Join is nets as one Network, for New: the network itself if there is
// one.
func Join(nets ...Network) Network {
	if len(nets) == 1 {
		return nets[0]
	}
	return &joined{all: nets}
}

// on is the network chat is on: the first that owns it, else the first.
func (j *joined) on(chat feature.Chat) Network {
	for _, n := range j.all {
		if o, ok := n.(Owner); ok && o.Owns(chat) {
			return n
		}
	}
	return j.all[0]
}

// Run runs every network until ctx ends, each handing its messages to
// handle, and returns once all have stopped.
func (j *joined) Run(ctx context.Context, handle func(Received)) {
	var wg sync.WaitGroup
	for _, n := range j.all {
		wg.Go(func() { n.Run(ctx, handle) })
	}
	wg.Wait()
}

func (j *joined) Watch(w Watch) {
	for _, n := range j.all {
		n.Watch(w)
	}
}

func (j *joined) Reload() {
	for _, n := range j.all {
		if r, ok := n.(Reloader); ok {
			r.Reload()
		}
	}
}

// WaitID waits for the first network to know the bot's ID, and returns
// it; "" if ctx ends first.
func (j *joined) WaitID(ctx context.Context) string {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ids := make(chan string, len(j.all))
	for _, n := range j.all {
		go func() { ids <- n.WaitID(ctx) }()
	}
	for range j.all {
		if id := <-ids; id != "" {
			return id
		}
	}
	return ""
}

func (j *joined) Send(chat feature.Chat, text string, pics []feature.Picture, known map[string]string, replyTo int64, clips *feature.Clips, mk feature.Markup) []int64 {
	return j.on(chat).Send(chat, text, pics, known, replyTo, clips, mk)
}

func (j *joined) Edit(chat feature.Chat, sent int64, text string, pics []feature.Picture, known map[string]string, clips *feature.Clips, mk feature.Markup) []int64 {
	return j.on(chat).Edit(chat, sent, text, pics, known, clips, mk)
}

// Caps is what any of the networks can do: whether a feature needs to
// prepare for buttons at all. A chat's own are its network's.
func (j *joined) Caps() feature.Caps {
	var c feature.Caps
	var styles []string
	for _, n := range j.all {
		nc := n.Caps()
		c.Buttons, c.Keyboard, c.Silent, c.EditMedia = c.Buttons || nc.Buttons, c.Keyboard || nc.Keyboard, c.Silent || nc.Silent, c.EditMedia || nc.EditMedia
		c.EditLimit, c.EditWindow, c.Caption, c.Video = max(c.EditLimit, nc.EditLimit), max(c.EditWindow, nc.EditWindow), max(c.Caption, nc.Caption), max(c.Video, nc.Video)
		c.SetTimer, c.Delete = c.SetTimer || nc.SetTimer, c.Delete || nc.Delete
		c.Pictures, c.Album = max(c.Pictures, nc.Pictures), c.Album || nc.Album
		c.Edit, c.EditVideo, c.Stickers, c.StickerPacks = c.Edit || nc.Edit, c.EditVideo || nc.EditVideo, c.Stickers || nc.Stickers, c.StickerPacks || nc.StickerPacks
		styles = append(styles, nc.Styles...)
	}
	for _, st := range feature.AllStyles { // any network's, in their order
		if slices.Contains(styles, st) {
			c.Styles = append(c.Styles, st)
		}
	}
	return c
}

func (j *joined) React(chat feature.Chat, msg feature.Message, emoji string) (on, refused bool) {
	return j.on(chat).React(chat, msg, emoji)
}

func (j *joined) Typing(chat feature.Chat) (stop func()) { return j.on(chat).Typing(chat) }

// upWait is how long Delivered and Reachable wait for a chat's network to
// be up, holding its chat's slot.
var upWait = 2 * time.Minute

// Delivered and Reachable wait, in the chat's slot, for the chat's network
// to know the bot's ID, as on one network the timers do: they start once
// the first network is up, and a post due then on another waits for its
// own, not dropped at once. They wait at most upWait, and once one has in
// vain, later ones don't until the network is up, so one that stays down,
// such as one refusing the bot's token, doesn't hold slots the others need.
func (j *joined) Delivered(ctx context.Context, msg feature.Message) (Ready, bool) {
	n := j.on(msg.Chat)
	if !j.up(ctx, n) {
		return Ready{}, false
	}
	return n.Delivered(ctx, msg)
}

func (j *joined) Reachable(ctx context.Context, chat feature.Chat) bool {
	n := j.on(chat)
	return j.up(ctx, n) && n.Reachable(ctx, chat)
}

// Up asks every network; the bot asks the chat's own (unreached).
func (j *joined) Up(ctx context.Context) bool {
	return !slices.ContainsFunc(j.all, func(n Network) bool { return !n.Up(ctx) })
}

// up waits up to upWait for n to know the bot's ID, or only a moment if
// that ran out before, and reports whether it does, logging it if not,
// unless ctx ended: the bot is stopping.
func (j *joined) up(ctx context.Context, n Network) bool {
	limit := upWait
	if _, late := j.late.Load(n); late {
		limit = 10 * time.Millisecond // not none: a known ID must win over the wait's end
	}
	wait, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if n.WaitID(wait) != "" {
		return true
	}
	if ctx.Err() == nil {
		j.late.Store(n, true)
		logx.Ctx(ctx).Warnf("a post didn't go: its network isn't connected after %s", upWait)
	}
	return false
}

func (j *joined) Name() string    { return j.all[0].Name() }
func (j *joined) BotName() string { return j.all[0].BotName() }
func (j *joined) Prompt() string  { return j.all[0].Prompt() }

func (j *joined) Media(ctx context.Context, msg feature.Message, i int) ([]byte, error) {
	return j.on(msg.Chat).Media(ctx, msg, i)
}

// Groups are the groups user shares with the bot, asked of the network
// user is on.
func (j *joined) Groups(ctx context.Context, user string) ([]feature.Group, error) {
	return j.on(feature.Chat{User: user}).Groups(ctx, user)
}

// Redact hides what any of the networks would hide.
func (j *joined) Redact(text string) string {
	for _, n := range j.all {
		text = n.Redact(text)
	}
	return text
}

// on is the network chat is on.
func (b *Bot) on(chat feature.Chat) Network {
	if j, ok := b.net.(*joined); ok {
		return j.on(chat)
	}
	return b.net
}

// Net is what features know of chat's network.
func (b *Bot) Net(chat feature.Chat) feature.Net {
	n := b.on(chat)
	net := feature.Net{Name: n.Name(), Bot: n.BotName(), Caps: n.Caps(), Intro: b.introOn(n, chat.GroupID == "")}
	if l, ok := n.(DMLinker); ok {
		net.DMLink = l.DMLink()
	}
	if fits := net.Caps.Fits; fits != nil {
		net.Fits = func(text string) bool { return fits(text, b.chats.Names(chat.Key())) } // as Send gets them
	}
	return net
}

// networks are the names of the networks the bot is on, in order.
func (b *Bot) networks() []string {
	if j, ok := b.net.(*joined); ok {
		var names []string
		for _, n := range j.all {
			names = append(names, n.Name())
		}
		return names
	}
	return []string{b.net.Name()}
}
