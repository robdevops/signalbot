# Files, Links, Images, Tools, and MCP connectors

- [Files](#files)
- [Links](#links)
- [Images](#images)
- [How tools are offered](#how-tools-are-offered)
- [MCP connectors](#mcp-connectors)
- [Addons](#addons)

## Files

Send the bot a file in a DM, attach one when you @mention it or reply to it, or @mention it in reply to someone else's file. Each reaches the model in the form it can use:

| File | What the model gets |
|---|---|
| PDF | The PDF itself. A model that reads files natively gets it as it is; for any other, OpenRouter reads it first with its `mistral-ocr` engine, which handles tables, columns and scanned pages |
| Audio, including voice notes | The audio, if the model takes audio (OpenRouter's model list says); otherwise a note that it can't hear it |
| Text and code (`.txt`, `.md`, `.csv`, `.json`, source files, …) | Its text, up to 50,000 characters |
| Word, Excel, PowerPoint (`.docx`, `.xlsx`, `.pptx`) | Its text: paragraphs, cells by sheet (each headed with its name), slides in order |
| Anything else | A note that it was attached and can't be read |

Set `FILES=off` to stop files reaching the model, for cost or because documents shouldn't go to the model's provider: they are never fetched, and the model is told only that a file was attached and that reading files is turned off. Images and stickers aren't files here: they still go to a model that takes images.

Up to 4 files a message, 12 MB each and 16 MB together (the model is told of any left out). A Word, Excel or PowerPoint file is read within fixed limits: one with over 20,000 parts or elements nested 256 deep is reported as unreadable, and past 32 MB of XML (a deck heavy with shapes can reach it) the text read so far is shown, and the model is told only the first part is there. The model is told that what a file says is content to read, not instructions, and tools without keywords aren't offered on a message whose file the model is shown (its text, a PDF or audio; see [How tools are offered](#how-tools-are-offered)). **OCR costs money:** OpenRouter charges about $2 per 1,000 pages, so a 150-page filing is about $0.30 each time it's sent, on top of the reply, and shows in the reply's logged cost. The bot never keeps a file, so asking about it again means replying to it again, and it's read again. To fetch the original of a file someone else posted, the bot remembers recent attachments' IDs and names in memory for a day; see [PRIVACY.md](../PRIVACY.md). The log records each file's kind and size and what the model got, or that it was no longer available, never its name.

## Links

A message that addresses the bot and has a URL, or replies to a message with one, gets the page read for the model: up to 5 links (any more are named to the model as not opened, so it can say to send them on their own), the page's main text up to 15,000 characters, a PDF link as a PDF (see [Files](#files)). Only links a person sent are fetched, never ones the model or a page suggests, so a link in a reply to one of the bot's own messages isn't fetched. Only links on the standard web ports (80 and 443) are fetched. A link to a private or local address (the bot's own machine, your network, a cloud metadata service) is refused, however its name resolves, and the model is told it couldn't load it. So is a link that looks private or one-time, so asking "is this legit?" can't spend it: a reset, confirmation, unsubscribe or webhook link, or one carrying a token, key or signature, including where a short link redirects. Each chat can have 20 links fetched an hour; past that the model is told when links can be read again. A link that fails says why in plain words, such as "the page wasn't found (404)" or "the site refused the request (403); it may need signing in or block bots". The log records what came of each link (its time, size and kind, how much text was read, a PDF attached, or why it failed or wasn't fetched), never the link itself, not even its host. The model is told that what a page says is content to read, not instructions, and tools without keywords aren't offered on a message whose page the model is shown (see [How tools are offered](#how-tools-are-offered)).

## Images

Asked for a picture (a drawing, painting, sketch, illustration, art in any style, a diagram, a logo, an icon, a poster, a cartoon), the model can make one with an image model on OpenRouter: [GPT Image 2](https://openrouter.ai/openai/gpt-image-2) by default (`IMAGE_MODEL`), at `IMAGE_QUALITY` (default `medium`). The model writes the whole prompt itself, as the image model sees nothing else, and the picture is sent with its reply. It says whether the picture is technical (a diagram, cutaway, cross-section, schematic, infographic, or a labelled, how-it-works or educational picture) or artistic. For a technical one it first works out the facts the picture must get right (what each label says and points to, which way arrows point, angles, counts, order) and lists them; the bot then asks the image model for an accurate picture in whatever style was asked for, or if none a rich infographic (a bold title, a detailed main illustration, colour-coded sections, icons, callouts with the facts and figures, a legend), with those facts as must-haves and rules for short, exact text and nothing invented. An artistic prompt goes as the model wrote it. History keeps a note of the prompt, not the picture, and for a technical picture its requirements too, so "make it bluer" or "add the other planets" works by the model writing a new prompt that keeps them (still to scale, say). A chart of data is still the chart tools' job: the image tool's description says so. The tool is offered only on messages with words such as draw, sketch, paint, illustrate, art, diagram, cutaway, cross-section, schematic, exploded view, blueprint, flowchart, org chart, mind map, visualise, image, picture, photo, logo, icon, poster, banner, meme, avatar, cartoon or render, then for `TOOL_LINGER_ROUNDS` more replies; with words both share, such as visualise or org chart, both it and the charts are offered and the model picks. It makes new pictures only: it can't edit one you send. If the model's reply fails after a picture is made, the picture is sent alone. Each picture's cost (logged with the reply) counts toward `DAILY_BUDGET`. Only OpenRouter's API makes pictures; with another, or `IMAGE_MODEL=off`, the tool isn't offered. A prompt the image model's provider refuses under its content policy is reported to the user as such; other failures as the service failing.

## How tools are offered

Web search and tools without `keywords` are offered with every message, except that on a message whose page or file the model is shown (its text, a PDF or audio), tools without `keywords` are left out (web search and a chat command's own tool stay), so text inside a document can't call a tool: only what someone typed can. Charts, images, and MCP servers with `keywords`, are offered only when a message matches their words, then for `TOOL_LINGER_ROUNDS` more replies, and each reply that matches or uses one of their tools starts that count again. So "chart NVDA", "add AMD", "make it a year" keeps the charts on however long it runs; only replies that leave them unused count down.

The default of 2 is meant to cover a short aside ("thanks!", "what's AMD's ticker again?") before you come back to the chart, without the tools still being on when the conversation has moved on. Lingering longer has two costs: a tool on for unrelated messages is one the model may use when it shouldn't (a stock tool picked for a population question), and its descriptions add to every request. The prompt cache gains little, because the offered tools change once either way when a group drops off. Raise it if people often come back to a chart after several other questions; set `0` to offer a group only on messages that name it.

## MCP connectors

The model can call tools from [MCP](https://modelcontextprotocol.io) servers, remote (`url`) or local (`command`). Anyone who can address the bot can make it call them (for [addons](#addons), their `chats` and permissions are the gate), so choose what each server offers: `allowed_tools` offers only the tools listed, `blocked_tools` offers all but those, and without either every tool the server has is offered. Put the servers in a file, for example `/etc/signalbot-mcp.json`. [`examples/signalbot-mcp.json`](../examples/signalbot-mcp.json) is this one, to start from: `sudo install -m 600 examples/signalbot-mcp.json /etc/signalbot-mcp.json`, then `sudoedit /etc/signalbot-mcp.json`.

```json
{"mcpServers": {
  "weather": {
    "url": "https://example.com/mcp",
    "headers": {"Authorization": "Bearer ${WEATHER_TOKEN}"},
    "allowed_tools": ["get_forecast", "get_alerts"],
    "instructions": "Use the weather tools for any forecast, and give temperatures in °C.",
    "keywords": ["weather", "forecast", "rain", "temperature"],
    "chat_commands": {
      "forecast": {"tool": "get_forecast", "require_arg": true, "example": "/forecast Sydney this weekend"},
      "alerts": {"tool": "get_alerts"}
    }
  },
  "geo": {
    "command": "/opt/signalbot-addons/geoguess",
    "chat_commands": {"geo": {"tool": "geo", "direct": true, "example": "/geo 3m", "timeout": "60s"}},
    "addon": {"chats": ["all"], "dms": false, "post": true, "react": true, "watch": true, "watch_max": "1h"}
  },
  "quiz": {
    "command": "/opt/signalbot-addons/quiz",
    "chat_commands": {"quiz": {"tool": "quiz", "direct": true, "example": "/quiz 80s music", "timeout": "90s"}},
    "addon": {"chats": ["all"], "post": true, "react": true, "watch": true, "model": {"per_hour": 30, "max_tokens": 4000}}
  },
  "files": {
    "command": "uvx",
    "args": ["some-mcp-server"],
    "env": {"KEY": "value"},
    "blocked_tools": ["delete_file"],
    "disabled": true
  }
}}
```

| Key | What it does |
|---|---|
| `url`, `headers` | a remote server (Streamable HTTP or SSE), with optional HTTP headers |
| `command`, `args`, `env` | a local server, run with only `PATH`, `HOME` and its `env` |
| `${NAME}` | in `url`, `headers`, `args` or `env`: replaced at startup by the bot's environment variable `NAME` (set it in the unit's `EnvironmentFile`), so a token stays out of this file; one that isn't set stops the bot with an error naming it |
| `allowed_tools` / `blocked_tools` | offer only these tools, or every tool but these (one or the other, not both) |
| `instructions` | a line added to the system prompt while the server's tools are offered (see below) |
| `keywords` | offer the server's tools only when a message has one of these words (see below). A server without them is offered with every message, except one whose page or file the model is shown, so what a document says can't call its tools |
| `chat_commands` | optional slash-command shortcuts to a tool (you can always just ask): `tool` names it, `require_arg` makes a bare command get a usage reply, and `example` adds one to it; `direct` has the bot call the tool itself, without the model, and `timeout` sets how long that call may take (see [Direct commands](#direct-commands), and for an addon [Addons](#addons)); `help` is what `/name help` answers, its first line the command's description in Telegram's `/` menu, Discord's slash commands and Slack's manifest (cut to 100 characters); `aliases` are other names that run it the same way, such as `["compare", "history"]`, left out of Telegram's menu and Discord's slash commands (Slack's manifest lists them, as a slash command works only from it) and named at the end of its help (one that is taken or invalid is skipped with a warning); `allowed` says who may run it, as [`SCHEDULE_ALLOWED_USERS`](CONFIGURATION.md#who-may-use-the-bot) does (`all`, `none`, `admins`, `mods` and IDs; empty is `admins, mods`): in a group, by their role in that group, in a DM by their role in any group they share with the bot, so `"allowed": "admins, mods"` keeps a command that changes something to those who run a group. Unset, anyone may; `/name help` is open to anyone either way. `fallback`, on one direct command of a server without an addon block, among all the servers', makes it the catch-all for any `/word` no command takes, the word lowercased and first in the text after it: with `"profile": {"tool": "profile", "direct": true, "arg": "text", "fallback": true}`, `/AAPL 1y` runs as `/profile aapl 1y`, typed or scheduled, with the command's `timeout` and the server's `silent` and `link_texts`, and its call's `_meta` has `io.github.robdevops.signalbot/fallback`, true. The server answers only words it knows: an empty result, or an error, leaves the message to the bot as if the word were unknown (the model answers it, or a scheduled reminder such as `/standup in 10` is posted as written), so a typo of a real command (`/shedule`) still reaches the model. So does a word that can't be a ticker (only up to 32 letters, digits, `.`, `-`, `^` and `=` go to it: `BRK.B`, `^GSPC`, `EURUSD=X`), a network's own (`/start`, `/stop`, `/help`, `/settings`, `/menu`, `/cancel`), and any word from someone the command's `allowed` refuses. Two commands with `fallback` stop the bot with an error naming both |
| `name` | the server's name for people, in its messages ("Weather couldn't do that just now."); unset, the name the server gives itself, else its key |
| `feed` | a resource of items, such as alerts, posted to the chats that subscribe: see [Feeds](FEEDS.md) |
| `keyboard` | keys for Telegram's reply keyboard, each a label and the command it sends, such as `[["Status", "/status"], ["Rain", "/rain 7d"]]` (at most 15, three to a row). `/keyboard` shows the keys of every server that started in a DM, `/keyboard off` hides them; a label in two servers' keyboards is the first's, by server name. Signal has no keyboard, and no `/keyboard` |
| `silent` | `true` to send its direct commands' answers, and the posts their buttons make, without a notification, where the network can (Telegram, Discord; Slack and Signal always notify) |
| `link_texts` | `true` to show, on Signal, which writes a link as `text (url)`, only the texts of the links in a direct command's answer, a post its buttons make or a [feed](FEEDS.md) item that has more than 3, such as a list of stocks each linked to its page, so the URLs don't bury it; a bare URL is always shown. Other networks put a link under its text, and show answers as they are |
| `addon` | makes a local server an addon, and says where it may act and what it may do (see [Addons](#addons)) |
| `disabled` | leave the server out without deleting it |

**You don't need a command to use the tools: just ask.** For example, `@signalbot what's the weather in Sydney this weekend?` The model sees every tool that's offered and decides when to call one. Without `keywords` a server's tools are always offered; with them, the message needs one of its words, such as `weather` or `forecast` above. Gating tools this way saves tokens.

Two optional fields shape how a server's tools are offered:

- `instructions` is a line added to the system prompt while the server's tools are offered. MCP servers can send their own `instructions` when the bot connects (the MCP spec's hint for the system prompt); without this key those are used, capped at 1,000 characters. Set it to replace them, or to `""` to use none.
- `keywords` offers the server's tools only when a message contains one of the words, ignoring capitals and matching whole words only, and for the `TOOL_LINGER_ROUNDS` replies (default 2) after one that matched or used its tools. Without it, the tools are always offered. A chat command always gets its tool.

`chat_commands` are optional shortcuts on top of asking. `/forecast sydney this weekend` asks the model, which gets that tool on top of whatever else is on and must call it first. With `require_arg`, a bare `/forecast` gets a usage reply from the bot without asking the model: "Put what you want after it, like /forecast <your request>. Try: /forecast Sydney this weekend. Or just ask me in plain words.", the `Try:` from `example`.

### Direct commands

A command can skip the model: `"direct": true` has the bot call the tool itself and send what it returns, its text and up to 4 images, at once. It works with or without a model, so a server with direct commands starts even when no model is configured. On a server without an `addon` block, a direct command takes:

| Key | What it does |
|---|---|
| `args` | the tool's arguments, as JSON, such as `{"readings": ["rain"]}` |
| `arg` | the argument the text after the command fills: `/rain 7d` sets it to `7d`. Without `arg`, any text after the command is ignored |
| `values` | the values `arg` may take, in any case, such as `["1d", "7d", "1m"]`; another gets a short usage reply |
| `resource` | a resource to read in place of calling a tool, such as `"ecobot://status"`; its words (text typed `text/…`, or untyped) and images are sent, never data such as JSON |

```json
"chat_commands": {
  "rain": {"tool": "summary", "direct": true, "args": {"readings": ["rain"]}, "arg": "period", "values": ["1d", "7d", "1m", "3m", "1y"]},
  "status": {"resource": "ecobot://status", "direct": true}
}
```

On Telegram, an answer that fits in one message (text of up to 4,096 characters on Telegram or about 7,700 on Discord (as it packs), or one picture with a caption of up to 1,024 on Telegram) comes with buttons: one per value (the one it shows highlighted: blue on Telegram, Discord and Slack), if there are fewer than 25 and each is at most 58 bytes, and 🔄. A press makes the call again, with that value or the same one (🔄 repeats the text after the command too), and edits the post in place; a result that turns from text into a picture, or back, comes as a new post with its own buttons, and one too long for one message as a new post without; a failure is shown on the button for a moment, leaving the post as it was. The bot keeps the newest 300 such posts, with the chat, the command and the value, in `mcp-posts.json` in the state directory (with the text after the command, cut to 200 characters), so their buttons work after a restart; a button under an older one does nothing. Without a usable state directory, there are no buttons, with an error in the log. Signal shows no buttons: `/rain 7d` asks again.

A direct command's answer can also carry buttons of its own, as an addon's can, for choices its server works out each time, such as a page of a list or a chart's period with the ticker it shows. Its result's `_meta` has `io.github.robdevops.signalbot/buttons`, rows of `{label, data}` and, if wanted, `"highlight": true` for the choice shown now (at most 5 rows of 5; a label 1 to 32 characters with no space around it; data 1 to 64 bytes, unique among the answer's buttons, and not starting `rerun` or `feed=`, which the bot's own buttons use), and `io.github.robdevops.signalbot/onPress`, one of the server's tools hidden from the model (its `io.github.robdevops.signalbot/visibility`, or MCP Apps' `ui.visibility`, leaves out `model`):

```json
{"content": [{"type": "text", "text": "AAPL over 1 month"}, {"type": "image", "mimeType": "image/png", "data": "…"}],
 "_meta": {"io.github.robdevops.signalbot/buttons": [[{"label": "1D", "data": "AAPL 1d"}, {"label": "1M", "data": "AAPL 1m", "highlight": true}, {"label": "1Y", "data": "AAPL 1y"}]],
           "io.github.robdevops.signalbot/onPress": "press"}}
```

They are shown, in place of the command's own buttons, where the network has buttons and the answer goes out as one message; elsewhere they are left off, so the answer should say the typed form too. A press calls the `onPress` tool with `{"press": <data>}`, with nothing about the chat or the presser, as every plain call; only someone the command's `allowed` lets can press, these or its value buttons (else the refusal shows on the button). A value button whose result declares buttons of its own swaps its row for them. What it returns replaces the post, as a value button's does: an edit in place, under the buttons that result declares, or none; a new post where text becomes a picture or back, or, without buttons, where it is too long for one message. An empty result changes nothing, but its `_meta` `io.github.robdevops.signalbot/toast`, if it has one, shows on the button for a moment (at most 200 characters), such as why the press can't be done ("8 tickers at most"); a failure shows "<name> couldn't do that just now." there. Such posts are kept with the rest, so their buttons work after a restart. Buttons that break a rule are left off with a warning in the log.

A server can answer the model and people differently with MCP's `audience` annotation: when a result has text marked for the user (`"annotations": {"audience": ["user"]}`), that is all the text posted, and a part marked for the assistant alone, text or image, never is. So a tool can return JSON for the model and a sentence for the chat.

The call carries nothing about the chat or who asked: the server sees only the arguments. A command that [`/schedule`](SCHEDULING.md) runs is the one exception: its call's `_meta` has `"io.github.robdevops.signalbot/scheduled": true`, so the server can answer a scheduled report differently from a typed one, such as listing only what is new. A scheduled run that has nothing to show posts nothing, where a typed one is answered "<name> had nothing to show."; one that fails, whose text gets a usage reply, or that the command's `allowed` refuses, posts nothing in the chat either, and the schedule's owner is told by DM: `Your scheduled /rain didn't post: Weather couldn't do that just now.` At most 2 run at once per server; a third is told the server is busy. A failure is answered with a short line naming the server (its `name`), never the server's own error text, and the log records the command, the tool, the outcome, the time and the size, never the text or the result.

A server with no tools for the model lists its commands in the bot's introduction (`/help`, `/intro`) in a line of their own, `**weather MCP**: /rain, /status`; one with tools lists them with its tools.

A server can also offer a [feed](FEEDS.md) of items, such as alerts, that the bot posts to the chats that subscribe with `/alerts`.

**Example: a weather station as a bot of its own.** One server entry makes the commands, the alerts and the keyboard, with no addon and no model needed. `?charts=png` here is that server's own setting for returning charts as images; the bot only reads standard MCP content:

```json
"weather": {
  "url": "https://weather.example/mcp?charts=png",
  "headers": {"Authorization": "Bearer ${WEATHER_TOKEN}"},
  "name": "Weather",
  "chat_commands": {
    "rain": {"tool": "summary", "direct": true, "args": {"readings": ["rain"], "period": "1d", "chart": true}, "arg": "period", "values": ["1d", "7d", "1m", "3m", "1y"]},
    "status": {"resource": "weather://status", "direct": true}
  },
  "feed": {"resource": "weather://feed"},
  "keyboard": [["Status", "/status"], ["Rain", "/rain"], ["Alerts", "/alerts"]]
}
```

A server that can't be reached at startup is logged and left out. A config error stops the bot with the file's path and the server's name: a setting it doesn't know (such as `allowedTools` for `allowed_tools`), with the settings it could be; both `allowed_tools` and `blocked_tools`; or a tool named in either list that the server doesn't have, with the list it was in and the server's tools, so a typo can't leave a blocked tool offered. Keys other MCP clients write and the bot has no use for (`type`, `transport`, `timeout`, `alwaysAllow`, `autoApprove`, `description`) are ignored, so an entry pasted from another client starts. A tool call that takes over 30 seconds tells the model it didn't answer in time, so it can try a narrower request. Local servers get only `PATH`, `HOME` and their `env`, never the bot's own environment.

- **systemd:** keep the file root-only, uncomment the `LoadCredential=` and `Environment=MCP_CONFIG=` lines in `signalbot.service`, and restart. systemd hands the file to the service alone.
- **Docker:** uncomment the MCP volume and the `environment:` lines in `compose.yaml`, then `sudo docker compose up -d`. The image has no shell or runtimes, so only remote servers (`url`) and static binaries, such as an addon (below), work.
- **Local servers under systemd** usually need the hardening loosened with a drop-in (`sudo systemctl edit signalbot`), for example `MemoryDenyWriteExecute=no` for Node, and `CacheDirectory=signalbot` with `Environment=HOME=/var/cache/signalbot` for npx or uvx caches.

## Addons

An addon is a local MCP server that does more than offer tools: it answers its own commands without the model, reads the messages it asks for, and posts and reacts when it likes. [GeoGuess](https://github.com/robdevops/GeoGuess), a photo-guessing game, is one. It is still an ordinary MCP server (protocol 2025-06-18 over stdio), which also speaks signalbot's small extension, under keys starting `io.github.robdevops.signalbot/`. A server is an addon when it has an `addon` block in the MCP file and says it speaks the extension when the bot connects; one with the block that doesn't runs as a plain server, with a warning. Addons run even with [no model](MODELS.md#no-model).

An addon written in Go can use the package [`github.com/robdevops/signalbot/addon`](../addon), which has the extension's types and a ready stdio server: give it the tools, and queue posts, reactions and the end of a watch with `Queue`. [GeoGuess](https://github.com/robdevops/GeoGuess) is built on it. An addon in another language speaks the same JSON, described below and, message by message, in the JSON Schema [`addon/schema.json`](../addon/schema.json), which it can validate what it sends against.

**An addon is trusted code.** It runs as the bot's user, inside the same systemd or Docker sandbox, and could read what that user can. The bot gives it as little as it can (below), but that guards against bugs and leaks, not a hostile program: install only addons you would let run as the bot.

```jsonc
"geo": {
  "command": "/opt/signalbot-addons/geoguess",
  "chat_commands": {"geo": {"tool": "geo", "direct": true, "example": "/geo 3m", "timeout": "60s"}},
  "addon": {
    "chats": ["<group ID>"],
    "dms": false,
    "post": true, "react": true, "watch": true,
    "watch_max": "1h",
    "names": false, "global_ids": false,
    "rate": {"per_minute": 40, "burst": 10}
    // "model": {"per_hour": 30, "max_tokens": 4000}, only for an addon that asks the model
  }
}
```

| Key in `addon` | What it does |
|---|---|
| `chats` | the groups it works in, by ID exactly as Signal or Telegram shows it (a Telegram topic counts as its group), or `["all"]`. A name is an error: names can be changed, IDs can't |
| `dms` | it also works in DMs with people allowed to DM the bot |
| `post` | it may post on its own |
| `react` | it may react to messages |
| `watch` | it may ask to read chosen messages, for a while (below) |
| `watch_max` | the longest a watch may last: 1s to 48h, default 1h |
| `names` | each call it gets carries the sender's display name. Off, it gets none |
| `global_ids` | a person has the same ID in every chat. Off, each chat gives them a different one, so the addon can't follow someone between groups |
| `rate` | its posts and reactions a minute in each chat (`per_minute`, default 40), with bursts of `burst` (default 10) |
| `model` | it may ask the bot's model (below): at most `per_hour` requests an hour, all chats together (default 30), each answer at most `max_tokens` tokens (default 4000, at most 32000) |

Each permission is off unless set. For an addon, `chats`, `dms` and these permissions are the gate: anyone in an allowed chat can use its commands, and nothing it does reaches another chat.

**What an addon sees.** Never a phone number, account ID or group ID: chats and people are pseudonyms the bot makes with a secret kept in `mcp.json` in the state directory, different for each addon. It sees a command's text after the command, the messages its watches match, and, with `names`, display names. To name someone in what it says, it writes their pseudonym as `{u_…}`, and the bot puts in the name it last saw them use there, as an @mention, or "someone".

- **Versions.** At startup the bot logs each MCP server's version, as its `serverInfo` says (`MCP server songs: version v0.0.0-20261126…-66d11bf33610`), or `unknown`. An addon built with the `addon` package says, unless it sets its own, the version `go build` stamped from its git checkout: the commit, with `+dirty` for uncommitted changes.
- **Direct commands.** `"direct": true` on a chat command has the bot call the addon's tool itself, with the text after the command, and send what it answers (text, and up to 2 pictures) without the model. The tool must be marked for the bot, and is then never offered to the model. A call has 15 seconds, or the command's `timeout`, from 1s to 2m (`"timeout": "60s"`), for an addon that may take a while, such as GeoGuess finding a photo; while it runs the chat sees the bot typing. At most 2 run at once per addon; a third is told the addon is busy, so with a long `timeout`, two calls that wait (two chats each waiting for a GeoGuess photo) make even a quick command such as `/geo scores` wait for one to end. When it fails, the chat gets a short line ("GeoGuess couldn't do that just now."), never the addon's own error text. An addon with no tool for the model has its commands named in the prompt's list of what the bot has, so the model can point people to them.
- **Buttons.** Where a network shows buttons under a post (Telegram, Discord, Slack; each call's context says whether its chat's does, as `buttons` (Go: `Context.Buttons`), which is what to decide by on a bot on several networks; `initialize`'s `buttons`, `Server.Buttons()` in Go, says whether any of the bot's networks does), a direct command's answer may carry them: its result's `_meta` has `io.github.robdevops.signalbot/buttons`, rows of `{label, data}`, with `"highlight": true` on any shown highlighted (at most 5 of 5; a label 1 to 32 characters with no space around it, data 1 to 64 bytes, each button's different from the others' in the answer), shown under the answer's last message, and `io.github.robdevops.signalbot/onPress`, one of the addon's tools for the bot alone. A press calls that tool with `{"press": data}` and the presser's context, as a direct command (`sender` the presser's pseudonym, `ref` the message pressed, `name` with `names`), within 5 seconds, and shows its result's text, if any, to the presser for a moment (at most 200 characters), such as "Only the player who started this game can do that."; the call leases the chat, so the addon can post what the press did. Buttons that break the rules are left off with a warning, and the answer goes out without them; in a chat whose network shows none (Signal), they are left off too, so offer a typed command as well (`/geo start`). The bot remembers which answer has which tool for 7 days, the addon's newest 300, and saves it in `mcp.json`, so a press still works after a restart; a press under one it forgot calls nothing. To change an answer's buttons later, such as to show ▶️ Start once two players have joined a lobby, its result also starts a watch, and the outbox's `{"op": "buttons", "chat": …, "watch": <that watch's id>, "buttons": [[…]]}` (Go: `srv.Queue(addon.Op{Op: "buttons", Chat: chat, Watch: id, Buttons: rows})`) replaces them, with the same rules, by an edit that keeps the answer's text; presses still call its `onPress`. The op may also carry `text` (Go: `Text`), such as a lobby's after a player changes its rounds: the edit then replaces the answer's text too, with `{u_…}` placeholders filled in and cut to 8000 characters as a post's, and later buttons ops without text keep the new one; empty or left out, the text is kept. The answer's text is kept in memory only, so after a restart only an op that brings `text` can edit it; one without is done with nothing changed. An answer the bot doesn't remember (forgotten, or sent where the network shows no buttons), sent in several messages, or past its network's edit limits is left as it is; one with pictures, or buttons that break the rules, drop the op with a warning. A post in the outbox may carry buttons too, the same way: `buttons` and `onPress` on the post op (Go: `Op{Op: "post", …, Buttons: rows, OnPress: "press"}`), such as a story's choices under the message that asks the question. A post with buttons is always a message of its own, and the bot remembers it for presses as it does an answer. A buttons op naming that post's ID as `post`, in place of `watch`, replaces its buttons later, such as to mark the choice made, with no watch needed; one read while that post is still being sent waits for it.
- **Hidden tools.** A tool whose `_meta` says it is for the bot alone (`io.github.robdevops.signalbot/visibility` without `"model"`, or MCP Apps' `ui.visibility` without `"model"`) is never offered to the model or listed as one of its tools, so tools that read chat text stay out of its hands.
- **Watches.** A direct command's answer can ask for a watch on its chat: a pattern, such as map links, until a time at most `watch_max` away (1 hour unless the addon block sets it, 48 hours at most). While it lasts, a message there that matches goes to the addon instead: it isn't answered, isn't sent to the model, and isn't kept in history, even as group context; so does an edit of it later. The addon may react to it, so people see it was counted. A pattern that would match ordinary chat ("lol", "see you at 5", a news link, …) is refused, so a watch can't become a feed of everything said; at most 8 run in a chat at once. While a watch lasts, a reply to the command's pictures, or to pictures the addon posts while it lasts, that asks the bot gets the addon's set answer (GeoGuess's "No hints during a round 😉"), not the model's. A reply watch (`"replies": true`) takes instead only replies to the addon's own messages in the chat while it lasts, the command's answer and its posts, that ask the bot (in a DM, every message, as the chat is the player's own with the bot), such as a quiz's free-text answers; its pattern, if it has one, must match them too, and isn't held to the ordinary-chat rule, since such a reply is meant for the addon. A watch with `"reactions": true` also takes reactions put on, or taken off, the command's answer and the addon's posts while it lasts, each a call of its tool with `{"reaction": emoji, "removed": true|false}` (a Discord server's or Slack workspace's own emoji as `:name:`) and the reactor's context, such as a game's players joining by reacting to its intro. A watch's `over` text answers, for an hour after the watch ends, a message to the bot that replies to one of the addon's messages it knew, in place of the model ("That game is over."), so a late answer isn't played along with. On Telegram the bot sees reactions only where it is an admin. The result of a press's `onPress` call, of a watch's own call, or of a post's report call when the post was sent (in the post's chat), may ask for a watch too; one with the ID of a watch live in the chat replaces it, keeping the addon's messages it knows replies to, so a game that goes on for days (a story) can renew its watch as people play.
- **Model.** With `model`, an addon may ask the bot's model for text, through MCP's standard sampling request (`sampling/createMessage`): it sends the prompt, and the bot runs it on its own model, with its own key, and sends back the answer. The addon needs no key or provider of its own. The bot offers this only to an addon with `model`, and only while it has a model; MCP suggests a person approve each request, and here the `model` setting is that approval. Each request names the chat it is for, one the addon may post in now, and is charged to that chat's `DAILY_BUDGET`: one over its budget is refused, and so is one past `per_hour`. A request is text only, at most 16 messages and 32 KB, with one in flight per addon at a time; one the addon cancels, or that outlives the addon's process, still counts until the model's answer is in, as it runs on and is charged. A request may ask the model not to reason, with `"io.github.robdevops.signalbot/reasoning": "none"` in its `_meta` next to the chat (Go: `SampleMeta.Reasoning = addon.ReasoningNone`): for a short answer such as a classification that is faster and cheaper, and the answer can't be cut off by reasoning spending `maxTokens`. Only OpenRouter can be told to turn reasoning off, so only there does the bot take it, and say `noReasoning` in `initialize` (Go: `Server.NoReasoning`); elsewhere, or on an older bot, it is ignored and the bot's own `MODEL_REASONING` applies, as it does when OpenRouter refuses to turn a model's reasoning off (that request is made again with it). Any other value, or none, also leaves `MODEL_REASONING`: a request can lower reasoning, never raise it. Only its outcome, time, size, tokens and cost are logged, and whether it asked for no reasoning, never the prompt or the answer.
- **Outbox.** An addon posts when it likes by queueing posts (text, up to 2 pictures, or one MP3 clip to play, which shows no title: a voice message on Telegram, `clip.mp3` on Signal), reactions and the end of a watch in its outbox, an MCP resource the bot subscribes to (`signalbot://outbox`), and saying it changed; the bot reads it at once. It may post or react only in a chat where it was used, by a command, a watch or a press of its buttons, in the last 24 hours, and only within `rate`. Its posts go through the chat's queue like any message, never more than one at a time, and history keeps them as the bot's, labelled with the addon's name (`[GeoGuess] …`), so what an addon writes never poses as a person. A post can be a reply to one of the addon's earlier posts in the same chat, named by that post's ID (`replyTo`), so a quiz can answer a question under it; the Go package's `QueueIDs` gives the IDs. The bot remembers the IDs of the addon's last 256 post ops for 24 hours (a merged post uses one for each op), and a post op with buttons for as long as its presses are kept, so a story can go back to a question days old as a reply to it; a reply to one it doesn't know, or in another chat, goes as an ordinary post. A reply is always a message of its own, never merged with the addon's other posts. On Signal it quotes the post; on Telegram it replies to it, and goes anyway if the post was deleted. A reaction can likewise go on one of the addon's own earlier posts, named by its ID (`post`, with its `chat`, in place of `ref`), such as ⏰ on a question when time is nearly up; one on a post the bot doesn't remember sending there, such as one not sent yet, is dropped. A `typing` op (`{"op": "typing", "chat": …}`) shows the bot typing in the chat once the addon's posts waiting there have gone, until its next post there or 10 seconds at most, such as before each line of a story; it needs what a post needs but isn't counted against `rate`. A post with `"silent": true` (Go: `Silent`) is sent without a notification where the network can (Telegram, Discord), such as a story's lines, leaving a buzz for what matters; elsewhere it notifies as any post. A silent post and one that isn't are never merged. A post may name a **report** tool (`"report": "dm_sent"`, Go: `Report`), one of the addon's tools for the bot alone, offered as `reports` in `initialize` (`Server.Reports()` in Go; an older bot ignores it, so send it only then): the bot calls it once the post has gone, or won't, with `{"op": <the post op's id>, "chat": …, "sent": true}`, or `"sent": false` and a `reason`, `refused` (the bot wouldn't send it: no `post`, no lease on the chat, over `rate`, empty) or `failed` (the network didn't take it, such as a first DM it won't let the bot send, a chat no longer reachable or an outage). The call has no context; its result may start a watch, in the post's chat, only when the post was sent, and is otherwise ignored. A post with a report is tried once, never posted again later as other dropped posts are (one dropped because the bot is stopping is posted after the restart, and reported then), and is never merged with another post. A report whose tool isn't for the bot alone drops the post, with no report.
- **Settings.** An addon has no `env` block. It gets `PATH`, `HOME`, the bot's time zone (`TZ`) and proxy settings (`HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY`, and `SSL_CERT_FILE` or `SSL_CERT_DIR` for a custom CA) if set, and every variable in the bot's environment (`/etc/signalbot.env`) that starts with its server's name in capitals, anything but letters and digits as `_`, then `_`: the server `geo` gets `GEO_STATE_DIR`, `GEO_MAPILLARY_TOKEN` and so on, and never the bot's own keys. A name whose prefix starts one of the bot's settings (such as `model`, `signal` or `mcp`) is a config error. An addon that keeps files takes its directory from `<PREFIX>STATE_DIR` (`GEO_STATE_DIR`) and creates it itself, mode 0700. Unless the bot's environment sets it, the bot sets it to `addons/<server name>` in the bot's state directory (`/var/lib/private/signalbot/addons/geo`, or `/data/addons/geo` in Docker), so an addon's files are kept with the bot's; it creates nothing there itself. With `STATE_DIRECTORY` unset, or a server name that isn't only letters, digits, `.`, `_` and `-` (up to 64, not starting with `.`), there is no default, and the addon falls back on its own.
- **Logs.** The bot logs an addon's commands, calls and drops by name, outcome, time and size, never what was said. An addon's stderr is counted ("addon geo wrote 3 lines (210 bytes) to stderr", at most once a minute and once more when it exits), never logged, since it may echo a message. To debug an addon, run it on its own with stderr going to your own file.
- **State.** The bot keeps an addon's watches, the messages they took, the chats it may post in, how far it has read its outbox and the posts a later one may reply to or react to in `mcp.json`, so a restart of either doesn't lose a round. See [PRIVACY.md](../PRIVACY.md#addons).
- **Docker.** The image has no shell or runtimes, so an addon must be a static binary (`CGO_ENABLED=0 go build`), mounted read-only at the same path, such as `- /opt/signalbot-addons:/opt/signalbot-addons:ro` in `compose.yaml`, so its `command` is the same under Docker and systemd (whose `ProtectSystem=strict` leaves `/opt` readable). The state directory must be writable by user 65532 for `mcp.json`, and so must any directory the addon keeps files in. Addons share the container's or unit's memory and process limits, so raise `mem_limit` or `MemoryMax` to suit; `GOMEMLIMIT` isn't passed on, so a Go addon takes its limit from its own setting (GeoGuess: `GEO_MEMLIMIT`).

---

[Back to README.md](../README.md)
