# Contributing

The bot is a small core and features on top. [TECHNICAL.md](TECHNICAL.md) describes the design and what each does.

```
main.go, features.go    the main package at the module root: wiring, and one line per feature
features_*.go           a feature a build tag can leave out (nocharts): a variable, nil when left out
network_*.go            the chat networks this build has (nosignal, notelegram, nodiscord and noslack each leave one out; leaving out every one fails)
internal/signal/        a chat network: the signal-cli client, decoding, sending, names; only main imports it, and it imports bot
internal/telegram/      another: Telegram's Bot API, by the same rules
internal/discord/       another: Discord's gateway and REST API, by the same rules
internal/slack/         another: Slack's Web API and Socket Mode, by the same rules
internal/model/         the model client (OpenRouter or another chat completions API) and the tool loop
internal/chats/         per-chat state: history, dedupe, mention names, the mailbox
internal/timers/        one-shot timers
internal/config/        settings from the environment; config.Test, the test hooks
internal/bot/           the decision, the prompt, the hooks; wires the core, and reaches Signal through Network
internal/feature/       the ports and shared types, command parsing, featuretest
internal/features/*     one package per feature
internal/kit/*          code with two or more users and no bot knowledge
internal/features/mcp/install/ "signalbot addon": the add-on index (index.json, embedded and fetched from main), downloads checked against SHA256SUMS, and the MCP server files it writes, enables and disables
addon/                  signalbot's MCP addon extension, for the bot and any addon written in Go: its wire format, a ready stdio server, and schema.json for addons in other languages; public, standard library only
cmd/signalctl/          a small client for signal-cli's daemon socket, for one-off chores such as listing accounts and contacts, or blocking; not part of the bot
```

An entry's `server` in `internal/features/mcp/install/index.json` follows its add-on's README: change the two together. `signalbot addon` reads the index from `main`, so a change there reaches every installer once merged.

## The port rule

Features reach the core only through the ports in `internal/feature`, one per stage of the core's lifecycle:

| Stage | Port |
|---|---|
| A message arrives | `OnMessage`: carry on, answer without the model (text or pictures), choose a tool, keep text as context, or mark it done |
| The model is asked | `OnTurn` (a note on the message, images) and `OfferTools` (a `ToolGroup`) |
| Time arrives | `At`: a one-shot timer |
| Something besides a message happens | `OnEvent`: a reaction or a member change |

and the host's services, among them `Env`, `Store`, `Info`, `Media`, `Usage`, `CallAPI`, `Deliver`, `Post`, `React`, `Groups`, `Redact` and `Go` ([TECHNICAL.md](TECHNICAL.md#lifecycle-and-ports) lists them all). Hooks run in `features.go` order. An `OnMessage` hook for an unaddressed message runs on the reader goroutine, so it must not block or call the network.

If a feature can't be built on these, that's a design finding. Either a port becomes more generic, and stays tied to its stage, or the feature takes on more of the work. A feature-shaped field in the core is never the answer: delete any feature and the core doesn't change.

## Build tags

A plain `go build` has everything. A tag leaves a part out, and never adds one, so a forgotten tag can't ship a smaller bot:

- **`nocharts`** leaves out charts and their fonts. A feature that can be left out is a variable from a pair of files, `features_<name>.go` (`//go:build !no<name>`, the feature's `Register`) and `features_no<name>.go` (`//go:build no<name>`, nil). Its place in `features.go` stays, so the order is still set in one list; `enabled()` drops the nils. A scenario that needs it starts with `skipWithout(t, <name>Feature)`, and CI runs the tests with the tag too.
- **`nosignal`**, **`notelegram`**, **`nodiscord`** and **`noslack`** each leave out a chat network. A network registers itself from `network_<name>.go` (`//go:build !no<name>`), and `network.go` chooses them at startup from their settings. With every network's tag `network_none.go` stops the build with a compile error rather than making a bot that answers no one; a new network adds its tag to that file's. Each network's scenarios carry its tag, and CI runs the tests under each.

Give a feature a tag only for a real saving, such as a dependency; a runtime setting (like `FILES`) is the way to turn a feature off.

## Plain Go, no ceremony

- Use concrete types and structs freely. Add an interface only where there are two real implementations, or a test needs a fake. The one there is, `bot.Network`, is there for the bot's in-memory fake network.
- Define each type once and use it everywhere, rather than copying it per package. `Message`, `Media`, `Picture` and the port types live in `internal/feature`, and the core uses them directly.
- When a function needs many inputs, pass a typed struct, never a map or a long list of positional arguments.
- No wrappers or adapters that only pass calls through.
- Files by role, no line limit. Kit gains a package only when a second user appears.

## Guardrails

Tests in `internal/arch` enforce these:

- **Imports:** only the main package, at the module root, imports features and the networks (`internal/signal`, `internal/telegram`, `internal/discord`, `internal/slack`); a feature imports only `internal/feature`, `internal/kit` and its own packages; a network imports only `internal/feature`, kit, `internal/config` and `internal/bot` (network to core, never the reverse); `internal/config` and kit import no other internal package; a feature may also import `addon`, and `addon` imports only the standard library, since every addon builds it.
- **No feature names in the core:** the core's source mentions no feature name or feature-only word (chart, MCP, group context, `/intro`, `/schedule`, …).
- **Few ports:** the methods of `feature.Host` and `bot.Network`, and the number of optional interfaces beside `Network`, don't grow.
- **Docs:** every setting read, the core's or a feature's (`h.Env("NAME", …)`), is in the table in [docs/CONFIGURATION.md](docs/CONFIGURATION.md).

And by convention:

- **Zero features:** the core's own tests run with no features registered, on an in-memory fake network.
- **Each feature alone:** each feature's tests run on `featuretest`, a fake host.
- **Scenarios:** `scenario_test.go` drives the whole bot through a fake signal-cli socket and a fake model API (OpenRouter's, or another provider's), and checks no message text reaches the log. The golden prompts in `testdata` pin the system prompt byte for byte (`go test . -run Golden -update` rewrites them).
- **One test hook:** what a test needs to change inside the bot goes in `config.Test` (nil in production), never in an exported variable or method. The only other exports for tests only read: `logx.SetOutput` and `logx.Buffer` capture the log (kit can't import config).
- **Sizes:** `go run ./internal/arch/sizes` reports lines per package; CI reports them on each PR, not enforced.
- **Events follow the message rules:** an event is never logged or kept.
- **Save only through `Host.Store`:** a feature never writes a file itself (an `internal/arch` test checks); its saved state is one JSON document, listed in PRIVACY.md with what it holds and for how long.
- **Never log message text,** including in errors and panics, nor a URL (not even its host), file name, page title or declared type, a sticker's emoji or pack title, or a reaction's emoji. `logx` escapes line breaks; don't log what a user wrote.
- Tests use only the names Alice and Bob.

Before sending a change: `gofmt -l .`, `go vet ./...` and `go test -race ./...`, with `GOTOOLCHAIN=local`. No new dependencies.

## Adding a feature

1. Make `internal/features/<name>` with a `Register(h feature.Host) error`. Read settings with `h.Env`, register hooks and tool groups, and return an error only for a config error, which stops the bot.
2. For a command, use `h.Command(feature.Command{Name: "name", About: "What it does"}, fn)`. A name another feature has taken is refused. If the model should know the command, name it in your tool group's `Names` and `Listing`; give a command that uses no model tool a `Label` instead, such as `Label: "RSS and Atom feeds"`, under which the prompt's tools list names it, but `{tools}` doesn't.
3. For tools, call `h.OfferTools` with a `ToolGroup` (it reports whether the group was kept): `Names` for the intro's `{tools}`, `Listing` for the tools line, `System` for a prompt line while offered, and `Keywords` to offer it only when a message matches.
4. Test it on `featuretest`, without the core.
5. Add one line to `features.go`. Order matters: it is the order hooks run in and of the tools line.
6. Add its settings to the table in `docs/CONFIGURATION.md`, and a row in TECHNICAL.md's features table and a paragraph under it.

`internal/features/intro` is the smallest feature to copy.

---

[Back to TECHNICAL.md](TECHNICAL.md) · [Back to README.md](README.md)
