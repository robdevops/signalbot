// Package addon is signalbot's addon extension of MCP 2025-06-18: the wire
// format the bot and an addon share, and a ready stdio server for an addon
// written in Go. An addon is a local MCP server the bot runs as a child
// process (see docs/FILES_LINKS_TOOLS_MCP.md#addons): it answers its own
// commands without the model, reads the chat messages its watches match,
// and posts and reacts when it likes through its outbox.
//
// The bot's mcp feature and an addon both use these types, so the
// protocol is defined once. An addon in another language implements the
// same JSON, which schema.json, a JSON Schema kept in step with these types
// by a test, describes. The package uses only the standard library.
package addon

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// The protocol: the MCP version, the prefix of every key of the extension,
// the extension's version, the outbox's URI, and what goes between the
// cursor and where to read from in a read ahead (Capability.ReadAhead).
const (
	Protocol  = "2025-06-18"
	Vendor    = "io.github.robdevops.signalbot/"
	Version   = 1
	OutboxURI = "signalbot://outbox"

	OutboxFrom = "?from="
)

// MethodReload is the request the bot makes of an addon that offers
// Capability.Reload when it is itself told to reload (systemctl reload):
// read again what you keep. It has no params, and its result is an empty
// object once the reload is done; the addon logs what it found.
const MethodReload = Vendor + "reload"

// The extension's keys: the capability both sides offer in initialize, and
// the _meta keys on a call (the context), a tool (who may call it), a
// result (a watch to start, a reaction to put on the message, buttons
// under the answer and the tool their presses call) and a sampling request
// (the chat that pays, and whether to reason).
const (
	KeyAddon      = Vendor + "addon"
	KeyContext    = Vendor + "context"
	KeyVisibility = Vendor + "visibility"
	KeyWatch      = Vendor + "watch"
	KeyReact      = Vendor + "react"
	KeyButtons    = Vendor + "buttons"
	KeyOnPress    = Vendor + "onPress"
	KeyChat       = Vendor + "chat"
	KeyReasoning  = Vendor + "reasoning"
	// KeyWaiting is in an outbox read's _meta while a chat's network can't be
	// reached, or LargeWait bytes of posts or more wait in one: a Waiting for
	// each such chat, by its pseudonym (Server.Waits).
	KeyWaiting = Vendor + "waiting"
	// KeyScheduled is in a plain server's direct call's _meta, true, when
	// a schedule made the call rather than a person typing the command.
	KeyScheduled = Vendor + "scheduled"
	// KeyLinkOffered is a report call's result's _meta key
	// (ResultMeta.LinkOffered).
	KeyLinkOffered = Vendor + "linkOffered"
	// KeyFallback is in a plain server's direct call's _meta, true, when the
	// call is the bot's catch-all for a /word no command takes (a chat
	// command's "fallback"): the word is first in the text, and an empty
	// result, or an error, leaves the message to the bot, as if unknown.
	KeyFallback = Vendor + "fallback"
)

// LargeWait is the bytes of posts waiting in one chat that the bot tells of
// (KeyWaiting). It reads the outbox again, news or not, once a chat has fewer
// waiting, or its network goes down or is back.
const LargeWait = 1 << 20

// Waiting is the posts the bot has read for a chat and not sent yet: about
// how many bytes they take, with their media, and Down while the chat's
// network can't be reached, going by its last posts, or those of another
// chat there.
type Waiting struct {
	Bytes int  `json:"bytes"`
	Down  bool `json:"down,omitempty"`
}

// Capability is the extension's entry in capabilities.experimental under
// KeyAddon. The bot offers its chat network and what it can do; an addon
// answers with the version, and Reload and ReadAhead if it can.
type Capability struct {
	Version        int      `json:"version"`
	Network        string   `json:"network,omitempty"`        // the bot's chat network, as it names itself: "signal", "telegram"; on several, the first
	Networks       []string `json:"networks,omitempty"`       // every chat network the bot is on, when it is on more than one
	WatchReplies   bool     `json:"watchReplies,omitempty"`   // the bot's: it takes a watch with Replies
	WatchReactions bool     `json:"watchReactions,omitempty"` // the bot's: it takes a watch with Reactions
	// Buttons is the bot's: its network shows buttons under a post
	// (Telegram, Discord, Slack); on several networks, any of them. The bot
	// leaves them off in a chat whose network has none.
	Buttons bool `json:"buttons,omitempty"`
	// NoReasoning is the bot's, with sampling where its model's API can
	// turn reasoning off (OpenRouter's): a sampling request's _meta may ask
	// for no reasoning (SampleMeta.Reasoning).
	NoReasoning bool `json:"noReasoning,omitempty"`
	// Reports is the bot's: a post op may name a report tool (Op.Report),
	// called once the post has been sent, or won't be. A bot without it
	// (older) ignores Op.Report and tries the post as any other, so send
	// one only to a bot that offers it (Server.Reports).
	Reports bool `json:"reports,omitempty"`
	// DMFromGroups is the bot's, offered only to an addon whose block has
	// dm_from_groups: a group direct command's or press's context may
	// carry the sender's DM (Context.DM) and the network's DM link
	// (Context.DMLink).
	DMFromGroups bool `json:"dmFromGroups,omitempty"`
	// Keyboard is the bot's: a network of its shows a DM's reply keyboard
	// (Telegram), which a post op may set (Op.Keyboard).
	Keyboard bool `json:"keyboard,omitempty"`
	// Edits is the bot's: it takes edit ops (Op "edit"), which replace an
	// earlier post's text in place, and each call's context says what its
	// chat's network can edit and show (Context.Edit, Context.Styles). A
	// bot without it (older) drops an edit op, so send one only to a bot
	// that offers it (Server.Edits).
	Edits bool `json:"edits,omitempty"`
	// Deletes is the bot's: a network of its can delete an addon's post, by
	// a delete op (Op "delete"), such as one that only set a reply keyboard
	// (Telegram). A bot without it (older) drops the op, so send one only to
	// a bot that offers it (Server.Deletes).
	Deletes bool `json:"deletes,omitempty"`
	// Ogg is the bot's: a post's Audio may be Ogg Vorbis, not only MP3. A
	// bot without it (older) drops such a post, so send one only to a bot
	// that offers it (Server.Ogg).
	Ogg bool `json:"ogg,omitempty"`
	// Video is the bot's: a post may have a video (Op.Video), and this is
	// the largest it takes, in bytes, before base64; on several networks,
	// the largest any of them does. A bot without it (older) takes none,
	// so send one only to a bot that offers it, and only if it fits
	// (Server.Video).
	Video int `json:"video,omitempty"`
	// EditVideo is the bot's: a buttons op may have a Video, which replaces
	// that of the post in place, where the chat's network can do it
	// (Context.EditVideo). A bot without it (older) changes the buttons
	// alone, so send one only to a bot that offers it (Server.EditVideo).
	EditVideo bool `json:"editVideo,omitempty"`
	// EditImages is the bot's: a buttons op may have Images, which replace
	// those of the post in place, where the chat's network can do it
	// (Context.EditImages). A bot without it (older) changes the buttons
	// alone, so send them only to a bot that offers it (Server.EditImages).
	EditImages bool `json:"editImages,omitempty"`
	// MaxImages is the bot's: the most images one post, or a direct
	// command's answer, may have on any of
	// its networks (Context.MaxImages is a chat's own), and ImageBytes the
	// most they may be in all, before base64. A bot without them (older)
	// takes 2, of 2 MiB (Server.Galleries).
	MaxImages  int `json:"maxImages,omitempty"`
	ImageBytes int `json:"imageBytes,omitempty"`
	// Reload is the addon's: it takes MethodReload (Config.Reload).
	Reload bool `json:"reload,omitempty"`
	// ReadAhead is the addon's: it takes a read of
	// OutboxURI/<cursor>?from=<cursor>, which lets go of the ops up to the
	// first cursor alone and gives the page after the second, so a post the
	// bot can't send yet doesn't keep it from reading on. Its cursors are
	// letters, digits, ".", "-" and "_". A Server always does; the bot reads
	// an addon without it (older) from the cursor alone.
	ReadAhead bool `json:"readAhead,omitempty"`
}

// The text styles a network may show from a post's Markdown
// (Context.Styles): **bold**, *italic*, ~~struck through~~, `monospace`
// and ||spoiler||.
const (
	StyleBold    = "bold"
	StyleItalic  = "italic"
	StyleStrike  = "strike"
	StyleMono    = "mono"
	StyleSpoiler = "spoiler"
)

// Context is the message a call the bot makes came from, in the call's
// _meta under KeyContext: pseudonyms for its chat and sender, a handle for
// it, and the bot's receive times in whole seconds, never the sender's
// clock.
type Context struct {
	Chat      string `json:"chat"`   // c_…, the chat's pseudonym
	Sender    string `json:"sender"` // u_…, the sender's, in that chat unless global_ids
	Ref       string `json:"ref"`    // r_…, the message, for a react op
	Addressed bool   `json:"addressed"`
	Group     bool   `json:"group"`
	Sent      int64  `json:"sent"`               // when the bot got it, in Unix seconds
	Edited    int64  `json:"edited"`             // when the bot got the edit; 0 for an original
	Name      string `json:"name,omitempty"`     // the sender's display name, or their username where the bot knows none, with the names permission
	Handle    string `json:"handle,omitempty"`   // the sender's username on networks that have one (Telegram, Discord, Slack; Signal's where its contact list has it), without the @, with the handles permission (apart from names)
	Deadline  int64  `json:"deadline,omitempty"` // a direct call's: when the bot stops waiting, in Unix seconds
	Network   string `json:"network,omitempty"`  // the chat's network, when the bot is on more than one
	// Buttons is whether this chat's network shows buttons under a post: a
	// direct command's result may then have ResultMeta.Buttons that people
	// see. On a bot on several networks, Server.Buttons is any of them;
	// this is the chat's own.
	Buttons bool `json:"buttons,omitempty"`
	// MaxButtons and ButtonRows are, with Buttons, how many buttons one
	// message in this chat may have, and in how many rows, at most 5 to a
	// row: 100 in 100 rows on Telegram, 100 in 25 on Slack, 25 in 5 on
	// Discord. Both are 0 from an older bot, which takes 25 buttons, in 25
	// rows on Telegram and 5 elsewhere.
	MaxButtons int `json:"maxButtons,omitempty"`
	ButtonRows int `json:"buttonRows,omitempty"`
	// Keyboard is whether this chat is a DM on a network with a reply
	// keyboard (Telegram), which a post op may set (Op.Keyboard).
	Keyboard bool `json:"keyboard,omitempty"`
	// KeyboardMax is the maximum length of an add-on reply key in characters.
	KeyboardMax int `json:"keyboardMax,omitempty"`
	// Edit is whether an edit op (Op "edit") can replace the text of the
	// addon's posts in this chat in place, with a bot that takes them
	// (Capability.Edits): true on all four networks. EditLimit is how
	// many times one message may be edited, 0 for no limit (Signal: 10),
	// and EditWindow how long after it was sent, in seconds: the
	// network's limit (Signal: a day) or how long the bot remembers a
	// post's text for edits (a day), whichever is shorter.
	Edit       bool  `json:"edit,omitempty"`
	EditLimit  int   `json:"editLimit,omitempty"`
	EditWindow int64 `json:"editWindow,omitempty"`
	// EditVideo is whether a buttons op's Video can replace the video of
	// the addon's post with buttons in this chat in place (Telegram).
	// Where it isn't true, post the next video as a new message.
	EditVideo bool `json:"editVideo,omitempty"`
	// EditImages is whether a buttons op's Images can replace those of the
	// addon's post with buttons in this chat in place (Telegram, Discord
	// and Slack). Where it isn't true, post the next as a new message.
	EditImages bool `json:"editImages,omitempty"`
	// MaxImages is the most images one post in this chat, or a direct
	// command's answer, may have, shown
	// together: 10 on Telegram, Discord and Slack, 32 on Signal. 0 from an
	// older bot, which takes 2. Server.Galleries splits a larger set.
	MaxImages int `json:"maxImages,omitempty"`
	// Timer is the chat's disappearing-messages timer in seconds, 0 while
	// it is off. Nil where a timer op can't turn it on, for a press or a
	// reaction, and from an older bot.
	Timer *int64 `json:"timer,omitempty"`
	// SetTimer is whether a timer op can turn that timer on in a DM on
	// this chat's network (Signal), such as this chat, or in a group, DM.
	SetTimer bool `json:"setTimer,omitempty"`
	// Styles are the text styles this chat's network shows from a post's
	// Markdown, of StyleBold, StyleItalic, StyleStrike, StyleMono and
	// StyleSpoiler, in that order; one it can't show goes as plain text
	// (Slack shows no spoilers). Absent from an older bot.
	Styles []string `json:"styles,omitempty"`
	// DM is a group direct command's or press's, with the addon block's
	// dm_from_groups (Server.DMFromGroups): c_…, the pseudonym of the
	// sender's (or presser's) DM with the bot, the Chat the addon sees
	// when they write there, leased to the addon for 24 hours as the
	// call's own chat is, so it may post there, such as to go on with
	// what the command started where the group isn't disturbed. Post
	// there with a report (Op.Report): the network may refuse a first DM
	// (on Telegram until the person has started the bot; on Discord if
	// they turned off DMs from the server's members). Someone the bot's
	// <NETWORK>_DM_USERS doesn't let DM it gets one only in a group or
	// channel the addon block's chats lists by ID (never "all"), or a
	// topic or thread in one, and then it is
	// offered, not yet leased: a DM pass, with which what they send there
	// reaches this addon alone (its direct commands, buttons and
	// watches), for 24 hours from their last use of it, is given only if
	// the addon uses the DM: a post op to DM, read from the outbox while
	// the call runs or within 15 seconds after it, is sent there, or it
	// isn't sent and the post's report call's result says the addon
	// offered them DMLink instead (ResultMeta.LinkOffered). Otherwise
	// nothing of it is kept, and a later post there is dropped. So post
	// there with a report, during the call. Once they hold a pass, each
	// use renews it, and DM is leased as for anyone else.
	// Absent where the bot may not DM them, in a DM, for a message a
	// schedule delivered, and in every other call.
	DM string `json:"dm,omitempty"`
	// DMLink is a group direct command's or press's, with dm_from_groups,
	// whether or not DM is there: a link that opens a DM with the bot,
	// where the network has one; "" elsewhere (Signal), where the addon
	// says it in words. For telling someone how to reach the bot when a
	// DM couldn't be sent, or DM is absent. On Telegram it is
	// https://t.me/<bot>, which opens the bot's chat with its Start
	// button; add ?start=<command> (letters, digits and _, as Telegram
	// allows) and pressing Start sends /<command> there, so the person
	// needn't type it. On Discord it is https://discord.com/users/<bot
	// id>, the bot's profile, with its Message button. On Slack it is
	// https://slack.com/app_redirect?app=<app id>&team=<workspace id>,
	// the bot's App Home, whose Messages tab is its DM.
	DMLink string `json:"dmLink,omitempty"`
}

// Watch is what a direct command's result asks for, in its _meta under
// KeyWatch: the messages matching Pattern in the command's chat, until
// Until, go to Tool instead of the model. With Replies, it takes only
// replies to the addon's own messages, and Pattern, which may then be
// empty, must match them too; offer it only to a bot whose Capability has
// WatchReplies.
type Watch struct {
	ID      string `json:"id"`
	Pattern string `json:"pattern,omitempty"` // RE2; needed unless Replies
	Until   string `json:"until"`             // RFC 3339
	Tool    string `json:"tool"`              // called with each message it matches, as {"text": …}
	Guard   string `json:"guard,omitempty"`   // the answer, while it lasts, to a message addressed to the bot that quotes the command's pictures
	Replies bool   `json:"replies,omitempty"` // only replies to the command's answer and the addon's posts in the chat while it lives; in a DM, every message
	// Reactions: also reactions put on, or taken off, the command's answer
	// and the addon's posts in the chat while it lives, each a call of Tool
	// with {"reaction": emoji, "removed": bool} and the reactor's context;
	// a Discord server's or Slack workspace's own emoji is ":name:".
	// Offer it only to a bot whose Capability has WatchReactions.
	Reactions bool `json:"reactions,omitempty"`
	// Over is the answer, for an hour after the watch ends, to a message
	// addressed to the bot that replies to one of the addon's messages it
	// knew, in place of the model's: "That game is over."
	Over string `json:"over,omitempty"`
}

// Content is one block of a tool's result: text, or an image.
type Content struct {
	Type     string `json:"type"` // "text" or "image"
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"` // an image's bytes, in base64
	MimeType string `json:"mimeType,omitempty"`
}

// MarshalJSON writes a text block's text even when it is empty, as MCP's
// TextContent requires.
func (c Content) MarshalJSON() ([]byte, error) {
	type plain Content
	if c.Type != "text" {
		return json.Marshal(plain(c))
	}
	return json.Marshal(struct {
		plain
		Text string `json:"text"`
	}{plain(c), c.Text})
}

// Result is a tool's result.
type Result struct {
	Content []Content   `json:"content"`
	IsError bool        `json:"isError,omitempty"`
	Meta    *ResultMeta `json:"_meta,omitempty"`
}

// ResultMeta is what a result asks of the bot besides its content.
type ResultMeta struct {
	// Watch, a direct command's, an OnPress call's, a watch's call's, or a
	// sent post's report call's, in that call's chat (a report's: the
	// post's): one with the ID of a live watch in the chat replaces it,
	// keeping the addon's messages it knows, so a game can keep its watch
	// going.
	Watch *Watch `json:"io.github.robdevops.signalbot/watch,omitempty"`
	React string `json:"io.github.robdevops.signalbot/react,omitempty"` // a watch's call's only: an emoji for the message it took
	// Buttons under a direct answer's last message: at most 5 per row,
	// and as many buttons and rows as the chat's network takes
	// (Context.MaxButtons and ButtonRows), where supported (the bot's
	// Capability has Buttons); elsewhere they are left off, so offer
	// a typed command too.
	Buttons [][]Button `json:"io.github.robdevops.signalbot/buttons,omitempty"`
	// OnPress, with Buttons and only with them: one of the addon's tools for
	// the bot alone, called with each press, with Press as its arguments
	// and the presser's context in _meta.
	OnPress string `json:"io.github.robdevops.signalbot/onPress,omitempty"`
	// Toast, an OnPress call's: with no content, shown to the presser for
	// a moment (at most 200 characters), the post left as it was; such as
	// why the press can't be done. An addon's press says so in its text.
	Toast string `json:"io.github.robdevops.signalbot/toast,omitempty"`
	// LinkOffered, a report call's only, for a post to a group context's
	// DM (Context.DM) that the network didn't take (Report.Reason
	// ReportFailed): true when the addon, instead, has offered the person
	// a way into that DM: the context's DMLink, or, on a network with
	// none, words saying how to open it, such as in a post to the group.
	// For someone the bot's <NETWORK>_DM_USERS doesn't let DM it, this is
	// what gives the DM pass the DM was for, as a post sent to the DM
	// does; with neither, no pass is given. Ignored on any other call.
	LinkOffered bool `json:"io.github.robdevops.signalbot/linkOffered,omitempty"`
}

// ButtonStyle requests a semantic color where supported.
type ButtonStyle string

const (
	ButtonSuccess ButtonStyle = "success"
	ButtonDanger  ButtonStyle = "danger"
)

// Button is a button under a direct command's answer.
type Button struct {
	Label     string      `json:"label"`               // what it shows: 1 to 40 characters, with no space around them
	Data      string      `json:"data"`                // what a press passes to OnPress: 1 to 64 bytes
	Highlight bool        `json:"highlight,omitempty"` // shown highlighted where the network can, such as the choice shown now
	Style     ButtonStyle `json:"style,omitempty"`     // takes precedence over Highlight where supported
}

// Press is the arguments of a result's OnPress tool when one of its
// buttons is pressed. The presser's context is in the call's _meta under
// KeyContext, as a direct command's: its Ref is the message pressed. The
// result's text, if any, is shown to the presser for a moment, at most 200
// characters; the call has 5 seconds.
type Press struct {
	Press string `json:"press"` // the button's Data
}

// Text is a result of words alone.
func Text(s string) Result { return Result{Content: []Content{{Type: "text", Text: s}}} }

// Op is one thing an addon's outbox asks the bot to do.
type Op struct {
	ID string `json:"id"`
	// Op is "post", "react", "unwatch", "buttons", "edit", "delete", "timer" or "typing": the
	// bot shown typing in Chat, once the addon's posts waiting there have
	// gone, until its next post there or 10 seconds at most, such as before
	// a line of a story; it needs what a post needs.
	//
	// An edit op replaces the text of the addon's earlier post op Post in
	// Chat with Text, filled in and clamped as a post's, by an edit of its
	// message in place, such as a draft struck through and then its final
	// words: offer it only to a bot whose Capability has Edits. It needs
	// what a post needs, isn't counted against the rate, and keeps its
	// place among the addon's posts and typing ops in the chat, after
	// those read before it. Only a post of text alone that went in one
	// message can be edited (one merged with others keeps their text as
	// it is), within the network's limits (Context.EditLimit,
	// Context.EditWindow) and while the bot remembers its text, which is
	// in memory only: after a restart an edit of an earlier post is
	// refused. A post with buttons is edited by a buttons op with Text
	// instead. An edit that can't be done is dropped, never sent as a new
	// message; with Report, its report says so.
	//
	// A delete op deletes the message of the addon's earlier post op Post in
	// Chat, once the addon's posts read before it have gone: offer it only
	// to a bot whose Capability has Deletes. It needs what a post needs, but
	// isn't counted against the rate. Only a post that went alone in one
	// message is deleted, while the bot remembers it (a day); it is dropped
	// where the chat's network can't. Telegram's apps take a reply keyboard
	// away with the message that set it, so delete that one only after a
	// later post has set the next.
	//
	// A timer op turns on the disappearing-messages timer of the DM Chat,
	// for Timer seconds: only once the person asked for it, and only where
	// the Context has SetTimer. It is dropped in a group, and where a timer
	// is already on. It needs what a post needs, but isn't counted against
	// the rate.
	Op      string  `json:"op"`
	Chat    string  `json:"chat,omitempty"`    // a post's, unwatch's, buttons op's, edit op's, delete op's, typing op's or reaction-to-a-post's chat pseudonym
	Text    string  `json:"text,omitempty"`    // a post's, with {u_…} placeholders the bot fills in with names; or a buttons op's: its answer's new text; or an edit op's: the post's new text
	Images  []Image `json:"images,omitempty"`  // a post's, shown together: at most Context.MaxImages, of Capability.ImageBytes in all (an older bot: 2, of 2 MiB); see Server.Galleries. Or a buttons op's, in a chat whose Context has EditImages: images that replace what the answer or post shows, as Video does (on Telegram the first alone)
	Ref     string  `json:"ref,omitempty"`     // a reaction's message: a context's ref; or else Post
	Emoji   string  `json:"emoji,omitempty"`   // a reaction's
	Watch   string  `json:"watch,omitempty"`   // the ID of the watch an unwatch ends, or whose answer a buttons op is for (or Post)
	ReplyTo string  `json:"replyTo,omitempty"` // a post's: the ID of an earlier post of the addon's in the same chat, which it is sent as a reply to
	Audio   *Audio  `json:"audio,omitempty"`   // a post's: one clip to play, MP3 or, for a bot that takes it (Server.Ogg), Ogg Vorbis, at most 2 MB
	// Video is a post's: one video to play, with Text as its caption where
	// that fits. Send it only to a bot whose Capability has Video, and
	// only if it is no larger than that. If the chat's network won't take
	// it, the post goes without it, so Text shouldn't count on it.
	//
	// Or a buttons op's, in a chat whose Context has EditVideo: the video
	// that replaces what the answer or post shows, by an edit of its message
	// in place, such as the next of a row of clips when its Next is pressed.
	// Text is then its whole caption (none if empty), cut to what one takes
	// (1024 characters). It needs what a post needs, and isn't
	// counted against the rate. Send the bytes each time: the bot uploads
	// to the network only what it hasn't lately. An op whose video can't go
	// is dropped, its buttons too. Images replace a post's by the same rules;
	// an op with both shows the video.
	Video *Video `json:"video,omitempty"`
	// Post is a reaction's, in place of Ref: the ID of an earlier post of
	// the addon's in Chat, as ReplyTo names it, so the bot reacts to its
	// own message, such as ⏰ on a question whose time runs out. Or a
	// buttons op's, in place of Watch: the post whose buttons it replaces.
	// Or an edit op's: the post whose text it replaces.
	Post string `json:"post,omitempty"`
	// Buttons is a post's: buttons under it, by the same rules
	// as ResultMeta.Buttons, with OnPress; a post with buttons is a message
	// of its own. Or a buttons op's: buttons that replace the
	// buttons under the addon's direct answer whose result started Watch,
	// or its post op Post, in Chat, its presses still calling its OnPress and
	// its text kept unless the op has Text, which replaces it (filled in
	// and clamped as a post's, and kept by later buttons ops), such as a lobby's Start once enough players have joined.
	// An answer the bot doesn't remember, such as one sent where its
	// network shows no buttons, is left as it is; so is one after a
	// restart, which keeps its buttons but not its text, unless the op has
	// Text.
	Buttons [][]Button `json:"buttons,omitempty"`
	// OnPress is a post's, with Buttons and only with them: one of the
	// addon's tools for the bot alone, called as ResultMeta.OnPress is.
	OnPress string `json:"onPress,omitempty"`
	// Silent is a post's: sent without a notification where the network
	// can (Telegram, Discord); elsewhere it notifies as any post. A silent
	// post and one that isn't are never merged.
	Silent bool `json:"silent,omitempty"`
	// Report is a post's: one of the addon's tools for the bot alone,
	// called once the post has been sent, or won't be, with Report as its
	// arguments, such as to react to a command once its answer went to
	// another chat, or say something else when it didn't. A post with a
	// report is tried once, never again later, and never merged with
	// another post. Send it only to a bot whose Capability has Reports.
	// Or an edit op's: called once the edit has been made, or won't be,
	// as a post's is (Sent is then whether the message was edited).
	Report string `json:"report,omitempty"`
	// Timer is a timer op's: the timer in seconds, from an hour to 4 weeks.
	Timer int64 `json:"timer,omitempty"`
	// Keyboard is a post's, in a DM on a network with a reply keyboard
	// (Context.Keyboard, Capability.Keyboard): the DM's keyboard from this
	// post on, a key a row, at most 5 keys, each a label as a button's.
	// Pressing a key sends its label as the person's message, as if typed,
	// so it reaches the addon as any message would, such as through a
	// watch. A post with Buttons can't carry it, as a message has one or
	// the other: the keyboard is left off. Elsewhere it is left off, and
	// the post is sent without it. NoKeyboard is a post's: the DM's
	// keyboard taken away, such as once its question is answered; it
	// takes away any keyboard, the bot's own too.
	Keyboard   []string `json:"keyboard,omitempty"`
	NoKeyboard bool     `json:"noKeyboard,omitempty"`
}

// Report is the arguments of a post's Report tool, or an edit op's: the
// op's ID, its chat, and whether it was sent (an edit: made). When it wasn't, Reason says why:
// ReportRefused or ReportFailed; treat any other as not sent. A report
// call has no context in its _meta, since no one did anything; its
// result may start a watch in Chat when Sent (ResultMeta.Watch), may say,
// when a DM failed, that the addon offered the DM link instead
// (ResultMeta.LinkOffered), and is otherwise ignored.
type Report struct {
	Op string `json:"op"` // the post op's ID, or the edit op's
	// Chat is c_…, the post's chat: always there when Sent; absent on a
	// refused post whose chat isn't a pseudonym at all, such as a typo.
	Chat   string `json:"chat,omitempty"`
	Sent   bool   `json:"sent"`
	Reason string `json:"reason,omitempty"`
}

// Report reasons.
const (
	// ReportRefused: the bot wouldn't send it, such as with no post
	// permission, no lease on its chat, over the rate, or empty; or
	// wouldn't make an edit, such as of a post it doesn't remember, or
	// past the network's edit limits.
	ReportRefused = "refused"
	// ReportFailed: the network didn't take it, such as a first DM to
	// someone it won't let the bot message (on Telegram, someone who never
	// started the bot; on Discord, someone who turned off DMs from the
	// server's members), a chat no longer reachable, a full mailbox, or an
	// outage.
	ReportFailed = "failed"
)

// Audio is a clip in a post, sent to play, with no title of its own: on
// Telegram, Signal and Discord a voice message.
type Audio struct {
	Data     string `json:"data"`     // base64
	MimeType string `json:"mimeType"` // "audio/mpeg" or "audio/ogg"
}

// ogg is whether a, nil for none, isn't the MP3 every bot takes.
func (a *Audio) ogg() bool { return a != nil && a.MimeType == "audio/ogg" }

// Video is a video in a post, sent to play in the chat.
type Video struct {
	Data     string `json:"data"`           // base64
	MimeType string `json:"mimeType"`       // "video/mp4"
	Name     string `json:"name,omitempty"` // its file's name, without an extension, where the network shows one; "" is "video"
}

// size is v's size in bytes, before base64.
func (v *Video) size() int { return rawSize(v.Data) }

// rawSize is the size in bytes of what data, in base64, holds.
func rawSize(data string) int {
	pad := len(data) - len(strings.TrimRight(data, "="))
	return base64.StdEncoding.DecodedLen(len(data)) - pad
}

// Image is an image in a post.
type Image struct {
	Data     string `json:"data"` // base64
	MimeType string `json:"mimeType"`
	Name     string `json:"name,omitempty"`
	// Sticker marks a still PNG or WebP that is see-through around what it
	// shows, such as an emblem, not a photo or a chart. Alone in its post,
	// it goes as a sticker where the network has them for a bot (Telegram),
	// the post's Text a message of its own after it; anywhere else it goes
	// as a picture, laid on dark grey so that light art shows. A bot that
	// doesn't know the field sends the picture as it is.
	Sticker bool `json:"sticker,omitempty"`
	// Pack, with Sticker, is the published pack that has the picture, for a
	// network whose stickers come only from one (Signal). Without it, the
	// picture goes there on dark grey. Anyone in a chat that gets one of a
	// pack's stickers can open the whole pack.
	Pack *StickerPack `json:"pack,omitempty"`
}

// StickerPack is a sticker of a pack published on Signal.
type StickerPack struct {
	ID     string `json:"id"`     // the pack's ID, in hex
	Key    string `json:"key"`    // the pack's key, in hex: with ID, what opens it
	Number int    `json:"number"` // the sticker's number in it, from 0
}

// Page is what reading the outbox at OutboxURI + "/" + cursor returns, with
// OutboxFrom and a later cursor after it to read ahead.
type Page struct {
	Cursor string `json:"cursor"`
	More   bool   `json:"more"`
	Ops    []Op   `json:"ops"`
}

// Held is an op the bot hasn't let go of yet, as an addon saves it to post
// it after a restart (Server.Outbox, Server.Restore).
type Held struct {
	Op     Op        `json:"op"`
	Queued time.Time `json:"queued"`
}

// SampleRequest is MCP's sampling/createMessage params, as an addon asks
// the bot's model (Server.Sample): the bot runs it on its own model and
// charges the chat in Meta. The bot takes text alone.
type SampleRequest struct {
	Messages     []SampleMessage `json:"messages"`
	SystemPrompt string          `json:"systemPrompt,omitempty"`
	MaxTokens    int             `json:"maxTokens"`             // the bot caps it at the addon block's max_tokens
	Temperature  *float64        `json:"temperature,omitempty"` // nil is the model's own
	Meta         SampleMeta      `json:"_meta"`
}

// SampleMeta is a sampling request's _meta.
type SampleMeta struct {
	Chat string `json:"io.github.robdevops.signalbot/chat"` // c_…, the chat that pays, one the addon may post in now
	// Reasoning "none" (ReasoningNone) asks the bot's model to answer
	// without reasoning: faster and cheaper, for a short classification.
	// "" or any other value leaves the bot's own setting, so a request can
	// lower reasoning, never raise it. A bot whose capability has
	// noReasoning (Server.NoReasoning) takes it; one without (older, or on
	// an API that can't turn reasoning off) ignores it and reasons as set,
	// as it also does for a model whose reasoning can't be turned off.
	Reasoning string `json:"io.github.robdevops.signalbot/reasoning,omitempty"`
}

// ReasoningNone is SampleMeta.Reasoning asking for no reasoning.
const ReasoningNone = "none"

// SampleMessage is one message of a sampling request: what the user or the
// assistant said.
type SampleMessage struct {
	Role    string  `json:"role"` // "user" or "assistant"
	Content Content `json:"content"`
}

// SampleResult is the bot's answer to a sampling request: MCP's
// CreateMessageResult.
type SampleResult struct {
	Role       string  `json:"role"` // "assistant"
	Content    Content `json:"content"`
	Model      string  `json:"model"`                // the model that wrote it
	StopReason string  `json:"stopReason,omitempty"` // "endTurn", "maxTokens", …
}
