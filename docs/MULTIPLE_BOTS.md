# Several bots on one host

Each bot is its own signalbot process with its own identity on the network (its own name and avatar), its own settings, MCP servers, keyboard and command menu, and its own saved state: history, schedules, alerts, budget. You add whichever bot you want to each group.

Nothing in signalbot listens on a port or uses a fixed path, so the processes can't collide. What they can't share is an account on a network: each bot needs its own.

## What each bot needs

| Network | Its own | Why |
|---|---|---|
| Telegram | bot token, from [@BotFather](https://t.me/BotFather) `/newbot` | Telegram gives each update to one poller: two processes on one token take each other's messages |
| Discord | application and bot token | One gateway session per bot user |
| Slack | app, with its own bot and app tokens | One Socket Mode connection per app |
| Signal | phone number or ACI (UUID), set as its `SIGNAL_ACCOUNT` | Each bot names its account in requests except `listAccounts` and ignores messages addressed to other accounts |

A bot can be on several networks at once, as one bot can.

## systemd

`signalbot@.service` is `signalbot.service` with the instance's name in its files: `signalbot@NAME` reads `/etc/signalbot-NAME.env`, keeps its state in `/var/lib/private/signalbot-NAME`, and logs as `signalbot-NAME`.

1. Build and install once, as in the [README](../README.md#install-as-a-systemd-service), then the template:
   ```
   sudo cp signalbot@.service /etc/systemd/system/
   sudo systemctl daemon-reload
   ```
2. For each bot, an env file, readable by root only, with its own account (the table above) and model key:
   ```
   sudo install -m 600 /dev/null /etc/signalbot-weather.env
   sudoedit /etc/signalbot-weather.env
   ```
3. Its MCP servers, keyboard and commands: a servers file of its own, `/etc/signalbot-NAME-mcp.json`. In a drop-in (`sudo systemctl edit signalbot@weather`) add:
   ```
   [Service]
   LoadCredential=mcp.json:/etc/signalbot-weather-mcp.json
   Environment=MCP_CONFIG=%d/mcp.json
   ```
   or, for every instance at once, uncomment those two lines in the template itself (each then needs its file).
4. Start it:
   ```
   sudo systemctl enable --now signalbot@weather
   journalctl -fu signalbot@weather
   ```

An existing `signalbot.service` can stay as it is beside them, as the first bot.

Updating: one build and `sudo install` serves them all; restart each (`sudo systemctl restart 'signalbot@*'`, and `signalbot` if it runs too). `sudo systemctl reload 'signalbot@*'` has each read its [settings](CONFIGURATION.md) and [what it keeps](FILES_LINKS_TOOLS_MCP.md#addons) again without stopping.

### A second Signal number

Register or link the number with signal-cli as you did the first (`signal-cli -a +15550002 register`, then `verify`; or `link`), with the daemon stopped. One daemon then serves both numbers, as long as its `ExecStart` has no `-a` (as in [`examples/signal-cli.service`](../examples/signal-cli.service)); restart it.

Each bot's env file names its account, and both keep the same `SIGNALCLI_SOCKET`:
```
SIGNAL_ACCOUNT=+15550001   # /etc/signalbot.env
SIGNAL_ACCOUNT=+15550002   # /etc/signalbot-finance.env
```
For a login-based account with `"number": null`, use the `aci` from `listAccounts` (`signalctl accounts` lists each account's number and ACI), for example `SIGNAL_ACCOUNT=abcdef00-0000-4000-8000-000000000000`. Both the bot and `signalctl` send UUIDs in lowercase. The daemon must accept the UUID as the JSON-RPC `account` and identify incoming messages by that UUID when serving multiple accounts.

Without `SIGNAL_ACCOUNT`, a bot takes the first account signal-cli lists and names none in its requests, which a daemon serving several accounts may refuse. `signalctl` reads `SIGNAL_ACCOUNT` too, and `-account` wins over it for one run: `signalctl -account +15550003 contacts`. An `account` in `call`'s params wins over both: `signalctl call listGroups '{"account":"+15550003"}'`.

Startup logs `connected as <ID>`: check that each bot's is its own account ID.

Alternatively, run a daemon per number on its own port (`signal-cli -a +15550002 -o json daemon --tcp 127.0.0.1:7584 …`) and point that bot's `SIGNALCLI_SOCKET` at it; `SIGNAL_ACCOUNT` is then optional.

## Docker

Add a service per bot to `compose.yaml`, each with its own `container_name`, `env_file` and data folder:
```yaml
  weatherbot:
    image: signalbot
    container_name: weatherbot
    env_file: /etc/signalbot-weather.env
    volumes:
      - /var/lib/private/signalbot-weather:/data
    # the rest as the signalbot service
```

## Add-ons

Add-on binaries can be shared (`/opt/signalbot-addons/...`). Each bot runs its own copy of an add-on, with that bot's settings, and the add-on's state is kept in the bot's state folder unless its `<NAME>_STATE_DIR` says otherwise: so two bots playing the same game keep separate scores. If you set a `<NAME>_STATE_DIR`, give each bot its own.

## Costs

Each process uses up to 512 MB (`MemoryMax`), and has its own model budget (`DAILY_BUDGET` and the rest, per env file).
