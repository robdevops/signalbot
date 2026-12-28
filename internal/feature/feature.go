// Package feature is the only part of the core that features use: the types
// shared by the core, features and the chat network, the Host a feature
// registers its hooks on, and the command helper.
package feature

import (
	"context"
	"encoding/json"
	"regexp"
	"time"

	"github.com/robdevops/signalbot/internal/kit/ogg"
)

// MaxPictures caps a message's images, besides its sticker, and a reply's
// pictures; MaxFiles caps its other files.
const (
	MaxPictures = 4
	MaxFiles    = 4
)

// Chat is a conversation: a group, or a DM with one user.
type Chat struct {
	GroupID string // set for a group
	User    string // in a DM, the other person: the network's ID for them
}

// Key names the chat in the core's maps.
func (c Chat) Key() string {
	if c.GroupID != "" {
		return "g:" + c.GroupID
	}
	return "u:" + c.User
}

type chargeKey struct{}

// ChargeTo is ctx naming chat as the one that pays for the model's API
// calls made with it outside a tool, through Host.CallAPI.
func ChargeTo(ctx context.Context, chat Chat) context.Context {
	return context.WithValue(ctx, chargeKey{}, chat)
}

// ChargedChat is the chat ChargeTo named in ctx, if any.
func ChargedChat(ctx context.Context) (Chat, bool) {
	c, ok := ctx.Value(chargeKey{}).(Chat)
	return c, ok
}

type noReasoningKey struct{}

// NoReasoning is ctx asking that the model's API calls made with it,
// through Host.CallAPI to "/chat/completions", go without reasoning,
// whatever the bot's MODEL_REASONING: for a short classification, faster
// and cheaper. It can only turn reasoning off, never on or up, so it is
// heeded only on OpenRouter's API (Info.Provider "openrouter"), which can
// be told to turn it off; elsewhere the bot's setting is sent.
func NoReasoning(ctx context.Context) context.Context {
	return context.WithValue(ctx, noReasoningKey{}, true)
}

// ReasoningOff reports whether NoReasoning made ctx.
func ReasoningOff(ctx context.Context) bool {
	off, _ := ctx.Value(noReasoningKey{}).(bool)
	return off
}

// Message is a message posted in a chat.
type Message struct {
	Chat      Chat
	Sender    string                             // the network's ID for the sender
	Name      string                             // the sender's display name, made safe; "" if unknown
	Handle    string                             // the sender's username on the network, made safe (txt.SafeHandle), without the @; "" if the network has none or it is unknown
	Text      string                             // the text, without the bot's @mention, other mentions as @Name or [unnamed user]
	Quote     *Quote                             // the message it replies to, if any
	Media     []Media                            // its images, then the quoted message's, at most MaxPictures; then its files and the quoted message's, at most MaxFiles; then its sticker
	Expires   time.Duration                      // the chat's disappearing-messages timer; 0 if off
	Timestamp int64                              // when it was sent, by the sender's clock, as the network names it; 0 for one the bot made, such as a scheduled post. An edit keeps the original's
	Edited    int64                              // for an edit of the message sent at Timestamp, which it replaces, when it was edited; 0 for an original
	Addressed bool                               // it mentions the bot, replies to it, starts (in a group) with one of the bot's commands, or is a DM from an allowed sender
	Bot       bool                               // for React: the bot's own message, whose Timestamp an OnSent gave; Sender is unused
	Delivered bool                               // made by Deliver, as a feature such as a schedule acts for Sender, not typed by them; the core sets it
	Pin       bool                               // for Deliver: whatever the bot sends for it, an answer or the text as written, is pinned in its chat where the network can (Caps.Pin)
	Unpin     []int64                            // for Deliver with Pin: earlier messages of the bot's in the chat, as Pinned gave them, to unpin once the new one is pinned
	Pinned    func(sent int64, unpinned []int64) // for Deliver with Pin: called by the network, once it pinned the first message it sent for it, with that message and those of Unpin now unpinned
	// Pass marks a DM, or an edit, from someone the DM gate
	// (<NETWORK>_DM_USERS) refuses, let in only because their DM holds a
	// DM pass (PassHooks.Passed): only the OnPassed hooks see it, never
	// another hook, the model or history. The network sets it.
	Pass bool
}

// Quote is the message another one replies to, as the replier's app sent it.
type Quote struct {
	Text   string // as the replier sent it, so not always what the author wrote
	Author string // the author's name, made safe; "" if unknown
	Bot    bool   // the bot wrote it
	Sender string // the network's ID for its author; "" if unknown
	Sent   int64  // when it was first sent, as Message.Timestamp names it; 0 if unknown
}

// Media is an image a message carries, another file, or its sticker.
type Media struct {
	ID      string // the network's ID for it; "" for a quoted file it can't fetch
	Quoted  bool   // from the quoted message: an image's thumbnail, or the original image or file
	Sticker bool   // a sticker, not an image
	Label   string // a sticker's emoji and pack title, e.g. `: 🙂 from "Pack"`; filled in by the network
	File    bool   // a file that isn't an image: a document, audio, …
	Name    string // a file's name as its sender gave it, unsafe; "" if none
	MIME    string // a file's type as its sender's app gave it, unchecked
	Size    int    // a file's size in bytes, as its sender's app gave it
}

// Event is something that happened in a chat besides a message. Exactly
// one of its kinds is set.
type Event struct {
	Chat     Chat
	By       Person    // who reacted, or who changed the group; ID "" if unknown, or if several did
	Reaction *Reaction // a reaction to a message
	Members  *Members  // a change in a group's members
	Pass     bool      // a reaction in a DM let in only by a DM pass: only the OnPassed hooks see it
}

// Person is someone in a chat.
type Person struct {
	ID     string // the network's ID for them
	Name   string // their display name, made safe; "" if unknown
	Handle string // their username, as Message.Handle; "" if none or unknown
}

// Reaction is an emoji put on a message, or taken back.
type Reaction struct {
	Emoji   string
	Removed bool   // the reaction was taken back
	Author  string // the network's ID for who wrote the message reacted to
	Bot     bool   // the bot wrote it
	Sent    int64  // its Timestamp, as Message.Timestamp names it
}

// Members is who joined and left a group, or that the bot was added to it.
type Members struct {
	Joined, Left []Person
	BotAdded     bool // the bot was just added: Joined and Left are empty
}

// File is a file shown to the model with a message: a PDF, or audio.
type File struct {
	Name, MIME string
	Data       []byte
}

// Action is what an OnMessage hook decides. The zero value carries on.
type Action struct {
	Answer     string                           // reply with this text, without the model (addressed messages only)
	Pictures   []Picture                        // send these with Answer, or alone, without the model; captions as for a tool's pictures (addressed messages only)
	OnSent     func(sent []int64, dropped bool) // if set with Answer or Pictures, called once: with the timestamps they went out in, or dropped (addressed messages only); alone it doesn't count
	Markup     Markup                           // what Answer and Pictures carry besides, such as buttons, where the network shows it (addressed messages only)
	ToolChoice string                           // make the model call this tool before answering (addressed messages only)
	Context    string                           // keep this text in the chat's history (unaddressed messages only)
	Done       bool                             // the hook handled the message: no answer, no model, and for an unaddressed one nothing kept and no later hook
}

// IsZero reports whether a carries on: nothing set but, at most, OnSent,
// which only follows an Answer or Pictures.
func (a Action) IsZero() bool {
	return a.Answer == "" && len(a.Pictures) == 0 && a.ToolChoice == "" && a.Context == "" && !a.Done
}

// For returns a copy of the action keeping only the fields that apply to
// m: Answer, Pictures, OnSent, Markup and ToolChoice if m is addressed,
// Context if not, and Done either way.
func (a Action) For(m Message) Action {
	if m.Addressed {
		a.Context = ""
	} else {
		a.Answer, a.Pictures, a.OnSent, a.ToolChoice, a.Markup = "", nil, nil, "", Markup{}
	}
	return a
}

// Additions is what an OnTurn hook adds to the model's request.
type Additions struct {
	Note        string   // a line added to the message
	HistoryNote string   // the line history keeps in Note's place; "" keeps Note
	Images      []string // data: URLs shown to the model with the message
	Files       []File   // files shown to the model with the message
	Content     bool     // Note or Files carry what a page or document says, written by whoever made it, not by the sender
}

// Picture is an image sent with a reply.
type Picture struct {
	Data []byte
	// Sticker, if set, is the picture before it was laid on a background:
	// what a network with Caps.Stickers sends in place of Data, if it is
	// the only picture, as a sticker, with the text a message of its own
	// after it. Data goes where that can't.
	Sticker     []byte
	Pack        *StickerPack // the published pack that has Sticker, for a network with Caps.StickerPacks; nil if none is known
	Name        string       // its file name without the extension, e.g. a title; "" lets the network choose
	Caption     string       // sent in place of the reply's text
	HistoryNote string       // what history keeps of it; "" keeps "[sent an image]"
	// Post, if set, is told of the post a model's reply goes out in when
	// this is the reply's only picture, before it is sent, and may give it
	// Markup and OnSent (a tool's, to put buttons under it). Ignored
	// anywhere else.
	Post func(*Post)
}

// Usage is what the model has cost: in one chat today, against the daily
// budget, and, when asked for, the API key's own totals.
type Usage struct {
	Tracked bool          // the core counts each chat's spending (DAILY_BUDGET is on); the chat's fields are zero otherwise
	Spent   float64       // US dollars this chat has spent today
	Limit   float64       // DAILY_BUDGET, in US dollars
	Resets  time.Duration // until midnight, local time, when the day's count starts again
	Key     *KeyUsage     // nil unless asked for and the API says
}

// KeyUsage is the API key's spending, as OpenRouter reports it, in US
// dollars.
type KeyUsage struct {
	Today, Week, Month, Total *float64 // nil for a period the API doesn't report
	Limit, Remaining          *float64 // the key's credit limit and what is left of it; nil without one
	Reset                     string   // how often the limit resets: "daily", "weekly", "monthly", or "" for never
}

// ToolGroup is a set of tools offered to the model together. One with no
// Tools, only Names, such as a feature's chat commands, is named only in
// the prompt's list of what the bot has, not in the intro's {tools}.
type ToolGroup struct {
	Names    []string // what it adds to the intro's {tools} and the prompt's list
	Listing  string   // its item in the system prompt's tools line
	System   string   // a system-prompt line while it is offered
	Tools    []Tool
	Keywords *regexp.Regexp // if set, offered only when a message matches, and for TOOL_LINGER_ROUNDS replies after (default 2)
	Off      func() bool    // if set, the group is left out, as if not offered, while it is true: it never blocks
}

// Tool is a function tool, run by the bot (Schema and Run), or a server tool
// run by the model's provider itself (Server only, as "<provider>:<name>",
// such as "openrouter:<name>"). A server tool is offered only when the
// model's API is that provider's.
type Tool struct {
	Name, Description string
	Schema            json.RawMessage
	Server            string
	Run               func(ctx context.Context, args string) (string, []Picture, error)
}

// StickerPack is a sticker of a published pack: the pack's ID and key, in
// hex, and the sticker's number in it.
type StickerPack struct {
	ID, Key string
	Number  int
}

// Caps is what a chat network can show and do beyond plain messages, so a
// feature can offer each where it works and something else where not.
type Caps struct {
	Buttons      bool          // buttons under a post, whose presses come back (OnPress)
	MaxButtons   int           // the most buttons one message may have; 0 for 25
	ButtonRows   int           // the most rows of them, a row at most 5; 0 for 5
	Keyboard     bool          // a DM's reply keyboard of commands (Markup.Keyboard)
	Silent       bool          // a post that doesn't notify (Markup.Silent)
	EditMedia    bool          // an edit can replace a post's picture in place; otherwise it is sent anew
	EditVideo    bool          // an edit can replace a post's video in place
	Edit         bool          // an edit replaces a text post's text in place, keeping the message
	Delete       bool          // the bot can delete its own message (Host.Delete)
	SetTimer     bool          // the bot can turn a DM's disappearing-messages timer on (Host.SetTimer)
	EditLimit    int           // how many times a message may be edited; 0 for no limit
	EditWindow   time.Duration // how long after it is sent a message may be edited; 0 for no limit
	Caption      int           // the longest text one picture carries in its own message, in UTF-16 units; 0 for no limit
	Pictures     int           // the most pictures one post shows together
	Album        bool          // several pictures are a message each, their post's buttons under its text in one after them
	Stickers     bool          // a lone picture with Sticker goes as a sticker
	StickerPacks bool          // a lone picture with Sticker and Pack goes as that pack's sticker
	Text         int           // the longest text that goes out as one message, in UTF-16 units, before it is split; 0 if a reply is never split
	// Fits, if set, says exactly whether text, sent with known (a chat's
	// names, which may become mentions), goes out as one message, where
	// Text can only say about how much does (Discord's, whose text and
	// embeds hold it however it is cut); nil: by Text. A feature asks
	// Net.Fits, which knows the chat's names.
	Fits func(text string, known map[string]string) bool
	Pin  bool // a post can be pinned in its chat (Markup.Pin), where the bot is allowed to
	// Video is the largest video a post may have, in bytes; 0 for none.
	Video int
	// Styles are the Markdown text styles the network shows as styles, of
	// StyleBold, StyleItalic, StyleStrike, StyleMono and StyleSpoiler, in
	// that order; a style it can't show is sent as plain text.
	Styles []string
}

// The text styles a network may show (Caps.Styles): **bold**, *italic*,
// ~~struck through~~, `monospace` and ||spoiler||.
const (
	StyleBold    = "bold"
	StyleItalic  = "italic"
	StyleStrike  = "strike"
	StyleMono    = "mono"
	StyleSpoiler = "spoiler"
)

// AllStyles is every text style, in Caps.Styles' order.
var AllStyles = []string{StyleBold, StyleItalic, StyleStrike, StyleMono, StyleSpoiler}

// Info is what the core knows about itself. All but Name and Tools are
// known when features register, though Images, Audio, PDFs and CallsTools turn off for
// the rest of the run if the model's API rejects them.
type Info struct {
	Name       string   // the bot's name
	Version    string   // the bot's version; "" if unknown
	Model      string   // the model's ID, such as "provider/model" on OpenRouter; "" with no model
	Images     bool     // the model takes images
	Audio      bool     // the model takes audio
	PDFs       bool     // the model's API takes PDFs
	CallsTools bool     // the model can call tools
	Provider   string   // the model API's provider, as server tools name it: "openrouter", or "" for another
	Network    string   // the chat network, as it names itself, such as "signal" or "telegram"; the first, on several
	Networks   []string // every chat network the bot is on, the first first
	Caps       Caps     // what the chat network can show and do beyond plain messages; on several, what any can (a chat's own: Host.Net)
	Tools      []string // the Names of every tool group with tools, in feature order; none when it can't call tools
	Intro      string   // INTRO with {name}, {model}, {tools} and {more} filled in, as in a group
	IntroDM    string   // the same in a DM, with IntroLine's DM-only lines too
}

// Net is what the bot is on a chat's network: Info's fields of those names
// for the network the chat is on, and its intro there (Intro in a group,
// IntroDM in a DM).
type Net struct {
	Name  string // the network, as it names itself, such as "signal"
	Bot   string // the bot's name there
	Caps  Caps
	Intro string
	// Fits says exactly whether text goes out as one message in the chat,
	// with its names, where the network can say (Caps.Fits); nil: judge
	// by Caps.Text.
	Fits func(text string) bool
	// DMLink is a link that opens a DM with the bot, for telling someone
	// how to reach it, where the network has one (Telegram's t.me link,
	// Discord's profile link) and knows it by now; "" elsewhere.
	DMLink string
}

// Store is a feature's saved state: one JSON document, written whole and
// atomically to <name>.json in the state directory, so a crash never leaves
// half of it.
type Store interface {
	// Load reads the saved document into v; found is false, with no error,
	// when nothing is saved yet. A file that can't be read is an error.
	Load(v any) (found bool, err error)
	// Save replaces the document with v. Over 4 MiB it fails and nothing is
	// written.
	Save(v any) error
}

// Post is what the bot posts on its own, from a timer or a worker.
type Post struct {
	Chat     Chat
	Label    string                           // history keeps the post as the bot's, as "[Label] text"; "" keeps nothing
	Text     string                           // Markdown, as written; @Name is linked to the chat's known names
	Pictures []Picture                        // sent with Text; captions as for a tool's pictures
	Clips                                     // sent with Text, to play
	OnSent   func(sent []int64, dropped bool) // if set, called once: with the timestamps sent, or dropped
	ReplyTo  int64                            // if set, sent as a reply to the bot's own earlier message in Chat that an OnSent gave this timestamp; sent plainly if the network can't find it
	Markup   Markup                           // what it carries besides its content, where the network shows it
	// Edit, if set, makes the post an edit of the bot's own earlier message
	// in Chat that an OnSent gave this timestamp: its text, pictures and
	// buttons replaced, in place where the network can, else sent anew.
	// OnSent gets the timestamps that now stand for it; an edit the network
	// refused is sent, with none. History keeps nothing of it, and Label,
	// Audio and ReplyTo are unused, and so is Video where the network has no
	// Caps.EditVideo.
	Edit int64
	// Pass lets the post go to a DM whose person the DM gate
	// (<NETWORK>_DM_USERS) refuses, while the DM holds a DM pass, or one
	// being given (PassHooks.Sends); otherwise, and in a group, it is
	// checked as any post is (Reachable).
	Pass bool
}

// Clips are what a post has to play: a sound clip, a video, both or neither.
type Clips struct {
	Audio []byte // one MP3 or Ogg Vorbis clip (AudioType), sent as audio to play, with no title
	Video *Video // nil for none
	// Why, if set, is made to say, before OnSent, why nothing went: what
	// went of it, if anything, came before that, and the same post is
	// worth sending again unless it was refused (Failure). An edit says it
	// too.
	Why *Failure
}

// Video is a video in a post.
type Video struct {
	Data []byte // an MP4, no larger than the network's Caps.Video
	Name string // its file's name, without an extension, where the network shows one; "" for "video"
}

const (
	// MaxVideo is the largest video the bot sends on any network, in bytes:
	// what Discord, the strictest, takes in a server without boosts, and
	// little enough to hold a few times over in memory, once per form it is
	// passed on in.
	MaxVideo = 20 << 20
	// VideoTimeout is how long a network gives sending a video, which takes
	// longer than a message.
	VideoTimeout = 5 * time.Minute
)

// AudioType is what a sound clip's file is named after its dot, and its
// type: an Ogg file's, or else an MP3's.
func AudioType(clip []byte) (ext, mime string) {
	if ogg.Is(clip) {
		return "ogg", "audio/ogg"
	}
	return "mp3", "audio/mpeg"
}

// Both is c's audio and video; a nil c has neither.
func (c *Clips) Both() (audio []byte, video *Video) {
	if c == nil {
		return nil, nil
	}
	return c.Audio, c.Video
}

// PassHooks are a DM pass: what lets someone the DM gate
// (<NETWORK>_DM_USERS) refuses reach the bot in their DM, and the hooks
// that alone see what they send there. Something they send that no hook
// takes is dropped, as any refused DM is. A feature gives passes for its
// own narrow use, such as an addon used in a group going on in the
// person's DM, and keeps them short-lived.
type PassHooks struct {
	// Passed reports whether chat, a DM, holds a pass now. It runs on a
	// network's reader goroutine: it must not block or call the network.
	Passed func(chat Chat) bool
	// Sends, if set, reports whether a post marked Pass may go to chat, a
	// DM, now: true while Passed is, and also while a pass is being given
	// there, so the feature's first post can go before its person may
	// send anything there. nil: Passed. It must not block.
	Sends func(chat Chat) bool
	// Message sees each message or edit marked Pass (the networks hand
	// one on addressed, as an allowed DM is), in its chat's slot. It takes it with an Action that answers or is Done; a zero
	// one, or one that would only ask the model (ToolChoice), leaves it
	// untaken.
	Message func(ctx context.Context, m Message) Action
	// Press sees a press marked Pass, in its chat's slot; ok as for
	// OnPress.
	Press func(ctx context.Context, p Press) (answer string, ok bool)
	// Event sees a reaction marked Pass, in its chat's slot, and reports
	// whether it took it. Nothing is ever sent for it.
	Event func(ctx context.Context, e Event) (taken bool)
}

// Markup is what a post carries besides its content, on a network that
// shows it (Info.Caps); another sends the post without it.
type Markup struct {
	Silent     bool       // sent without a notification
	Buttons    [][]Button // rows of buttons under the post's last message; a press is a Press
	Keyboard   [][]Key    // in a DM, the chat's reply keyboard from now on
	NoKeyboard bool       // in a DM, the reply keyboard taken away
	// KeyboardIfStale sends Keyboard only where the DM's kept keyboard
	// differs from it, and never where /keyboard off took it away.
	KeyboardIfStale bool
	LinkTexts       bool                               // where links show as "text (url)" (Signal), a message with more than 3 shows their texts alone, so a list of linked items stays readable
	Pin             bool                               // pinned in its chat once sent, without a notice, where the network can (Caps.Pin) and the bot may: a post of several messages pins its first
	Unpin           []int64                            // with Pin: the bot's earlier messages in the chat (as Send returned them) to unpin once this one is pinned
	Pinned          func(sent int64, unpinned []int64) // with Pin: called once the network pinned the first message sent, with it and those of Unpin now unpinned (or already); not if the pin failed
}

// Button is a button under a post. Pressing it is a Press with its Data.
type Button struct {
	Label     string
	Data      string // at most 64 bytes
	Highlight bool   // shown highlighted where the network can, such as a setting that is on (Telegram: blue)
	Style     string // "success" or "danger" overrides Highlight
}

// Key is a key of a DM's reply keyboard: a message of exactly its Label is
// handled as if Command, such as "/rain", had been sent.
type Key struct {
	Label, Command string
}

// Press is someone pressing a button under one of the bot's messages.
type Press struct {
	Chat Chat
	By   Person // who pressed it
	Sent int64  // the message the button is under, as an OnSent named it
	Data string // the button's Data
	Pass bool   // a press in a DM let in only by a DM pass: only the OnPassed hooks see it
}

// Group is a group chat, as Groups lists it for a user: Admin if they are
// one of its admins, Mod one of its moderators, as each network has them
// (docs/CONFIGURATION.md, "Who may use the bot").
type Group struct {
	ID, Name   string
	Admin, Mod bool
}

// Host is the core as features see it. Hooks run in feature order. The
// ctx a hook or a tool's Run gets for a chat carries the log of that
// chat's network (logx.Ctx), whose lines start with its name, "Signal: ":
// a feature logs what it does for the chat there. At's and Go's ctx carry
// none, so a line there about a chat uses logx.For(Net(chat).Name).
type Host interface {
	// OnMessage sees every message. For an unaddressed one it runs on the
	// reader goroutine, so it must not block or call the network. The first
	// Action that isn't zero, counting only what applies to the message,
	// wins.
	OnMessage(func(context.Context, Message) Action)
	// OnRepeat registers a read-only predicate for messages a feature can
	// take even when their content matches an earlier message.
	OnRepeat(func(Message) bool)
	// OnTurn adds to the model's request for the addressed message being
	// answered.
	OnTurn(func(context.Context, Message) Additions)
	// OnEvent sees each event on a slot of its own, so it may block or call
	// the network: a reaction in order with its chat's messages, a member
	// change once the network has worked it out, which can be after later
	// messages. The first non-empty reply returned is sent to the chat,
	// without the model.
	OnEvent(func(context.Context, Event) (reply string))
	// OnPress sees each press of a button under the bot's messages, in its
	// chat's slot, so it may block or call the network. The first hook
	// that takes it (ok) wins; its answer, if not "", is shown to the
	// presser for a moment.
	OnPress(func(context.Context, Press) (answer string, ok bool))
	// OnReload runs fn each time the bot is told to reload (SIGHUP), one
	// reload at a time, so it may block. ctx ends when the bot stops.
	OnReload(fn func(ctx context.Context))
	// OnSetting has a reload that changes the setting key, one it applies
	// (docs/CONFIGURATION.md marks them), ask take first whether value, ""
	// if it is now unset, can be used: with an error it stays as it was.
	// Read such a setting with Env at each use, rather than keep it.
	OnSetting(key string, take func(value string) error)
	// Command registers /name: an addressed message whose text is "/name"
	// or "/name args", the name in any case, gets fn's Action. A name is 1
	// to 32 lowercase letters, digits, _ or -, and is refused if another
	// feature has taken it.
	Command(name string, fn func(ctx context.Context, m Message, args string) Action) error
	// Fallback registers the catch-all: an addressed message whose text is
	// "/word" or "/word args", where no command is named word, gets fn's
	// Action once every OnMessage hook has passed, with word lowercased;
	// a zero Action leaves it to the model. One per host: a second fails.
	Fallback(fn func(ctx context.Context, m Message, word, args string) Action) error
	// ListCommands names commands that use no model tool in the prompt's
	// list of what the bot has, as "**label**: /a, /b", so the model can
	// point a near-miss to them.
	ListCommands(label string, names ...string)
	// Keys sets the keys whose labels stand for their commands in any DM:
	// a message of exactly one, where the DM's own keyboard has no such
	// label, is handled as its command, so an old keyboard still works.
	Keys(keys []Key)
	// Describe sets how /name shows in the networks' command menus
	// (Telegram's "/" menu, Discord's slash commands, Slack's manifest):
	// about, in place of the label of a ListCommands group that names it;
	// with about "", not at all, as for another name of a command already
	// listed.
	Describe(name, about string)
	// OfferTools offers a group of tools to the model, keeping only the
	// tools the model's API can run; kept is false if it can run none.
	OfferTools(ToolGroup) (kept bool)
	// IntroLine adds a paragraph to the bot's introduction, where INTRO has
	// {more}, such as a pointer to a command.
	IntroLine(line string)
	// IntroLineDM adds a paragraph to the bot's introduction in a DM only.
	IntroLineDM(line string)
	// At runs fn once at t, however late, passing the time it was due. It
	// fails when too many timers are set.
	At(name string, t time.Time, fn func(ctx context.Context, due time.Time)) (cancel func(), err error)

	// Env reads a feature's own setting. The docs test finds each name
	// passed to it.
	Env(key, def string) string
	// Store opens the feature's saved state, called name (lowercase
	// letters, digits, - and _, up to 32), while it registers. It fails,
	// stopping the bot, if the state directory can't be listed and written,
	// or another feature took the name.
	Store(name string) (Store, error)
	// Info says what the bot is.
	Info() Info
	// Net says what the bot is on chat's network: on several networks, each
	// chat's may differ, such as in its buttons.
	Net(chat Chat) Net
	// Media fetches the bytes of msg.Media[i].
	Media(ctx context.Context, msg Message, i int) ([]byte, error)
	// Deliver acts on msg as if its sender had just posted it in its chat.
	Deliver(msg Message)
	// Post sends a post from the bot to its chat, as written, never through
	// the model, through the chat's mailbox, if the bot may still post
	// there.
	Post(p Post)
	// React puts emoji on msg in chat, as a reaction from the bot, through
	// the chat's mailbox at low priority: unless msg was deleted or edited
	// since, and unless the reaction is dropped to make room. chat mirrors
	// the network's React; msg's own Chat is ignored. A message the bot
	// made (Timestamp 0) can't be reacted to; nothing happens. One the bot
	// sent, with Bot set, can be.
	React(chat Chat, msg Message, emoji string)
	// SetTimer turns on the disappearing-messages timer of a DM, where the
	// network can (Caps.SetTimer), for d, and reports whether it did: never
	// in a group, nor over a timer already on. A DM pass is enough. It asks
	// the network, so a feature calls it only where it may block.
	SetTimer(ctx context.Context, chat Chat, d time.Duration) bool
	// Delete deletes the bot's own message sent in chat, where the network
	// can (Caps.Delete), and reports whether it is gone, or if not, why. In
	// a DM, a DM pass is enough. It asks the network, so a feature calls it
	// only where it may block.
	Delete(ctx context.Context, chat Chat, sent int64) (gone bool, why Failure)
	// Typing shows the bot typing in chat until stop is called, which may
	// be called more than once. It does nothing while the bot stops.
	Typing(chat Chat) (stop func())
	// Reachable reports whether the bot may post in chat on its own now: a
	// group it is still in and answers in, or the DM of someone allowed to
	// DM it (<NETWORK>_DM_USERS), as Post checks before it sends. It asks
	// the network, which can take up to 10 seconds, so a feature asks only
	// where it may block, such as in a chat's slot; false while the bot
	// stops. A DM pass never makes it true.
	Reachable(ctx context.Context, chat Chat) bool
	// OnPassed registers the DM pass: a network lets in a DM its DM gate
	// refuses while hooks.Passed says the DM holds one, marked Pass, and
	// only hooks see it. What no hook takes is dropped, logged as the
	// network logs a refused DM, and kept nowhere. One per host: a second
	// fails, as does one without Passed.
	OnPassed(hooks PassHooks) error
	// Passable reports whether chat, a DM, could ever hold a DM pass:
	// false for a group, and for a sender the network shows where no
	// person is, whom it can't DM (Telegram's anonymous admins and
	// channels). It never blocks.
	Passable(chat Chat) bool
	// Within is the group that chat, a group chat, is part of, where the
	// network shows a part of a group as a chat of its own with an ID of
	// its own: a Discord thread's channel, while the network knows it. It
	// is "" for any other chat, and for a thread whose channel the network
	// doesn't know. (A Telegram topic's or a Slack thread's GroupID is its
	// group's, then "/" and more.) It never blocks.
	Within(chat Chat) string
	// Stopping reports whether the bot has begun to stop: a post dropped
	// now was dropped for that, and is never sent before a restart.
	Stopping() bool
	// Groups lists the groups the bot shares with user.
	Groups(ctx context.Context, user string) ([]Group, error)
	// Group is the group with ID id as the bot shares it with user, asked
	// of the group's network directly where it can, so a group is found
	// even if Groups wouldn't list it (on Telegram, one not seen since the
	// bot started); in is false if user isn't in it. err is a failed
	// lookup, which says nothing either way.
	Group(ctx context.Context, user, id string) (g Group, in bool, err error)
	// IDs are the IDs user goes by on their network, for a setting that
	// lists people: user first, then any other the network knows, such as
	// a Signal user's phone number.
	IDs(user string) []string
	// CallAPI posts body as JSON to path (such as "/images" or
	// "/chat/completions") at the model's API and returns the response
	// body. Inside a tool's Run, what it cost counts toward the reply and
	// the chat's daily budget. Outside one, ctx must come from ChargeTo:
	// the core refuses the call when that chat is over its daily budget,
	// makes it, and adds what it cost to that chat's budget. Without
	// either, it refuses. For "/chat/completions" the core sets the model
	// to the bot's own, whatever the body says, and on OpenRouter asks for
	// the cost to be reported. The core adds the key, and on OpenRouter
	// asks for providers that don't collect the data; a feature never sees
	// the key.
	CallAPI(ctx context.Context, path string, body map[string]any) (json.RawMessage, error)
	// Usage is what the model has cost in chat today, and with key the API
	// key's own totals too, when the API reports them (OpenRouter's).
	Usage(ctx context.Context, chat Chat, key bool) Usage
	// Redact replaces every name, username and ID of anyone but the bot in
	// text with "redacted", for logging text the bot doesn't control.
	Redact(text string) string
	// Go runs fn for as long as the bot runs: its ctx ends when the bot
	// stops, which then waits for fn to return.
	Go(fn func(ctx context.Context))
}

// NotKept ends a history note for n things the model was shown but history
// doesn't keep, saying how it can be shown them again.
func NotKept(n int) string {
	if n == 1 {
		return "; it isn't kept, so to see it again they must reply to the message with it and mention you"
	}
	return "; they aren't kept, so to see them again they must reply to the message with them and mention you"
}
