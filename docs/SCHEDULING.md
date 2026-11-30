# Scheduling

In a DM with the bot, anyone allowed to DM it (`<NETWORK>_DM_USERS`) can schedule anything they could post themselves, in that DM; in a group, only those `SCHEDULE_ALLOWED_USERS` allows, by default the group's admins and mods (see [Who may use the bot](CONFIGURATION.md#who-may-use-the-bot)):

```
/schedule "<message or /command>" <time> [every <how often>] [group name]
/schedule list            your schedules, numbered (or ls)
/schedule off <number>    pause one (or pause, stop); /schedule on <number> resumes it (or resume, start)
/schedule del <number>    delete one (or delete, remove, cancel, rm)
/schedule help
```

For example `/schedule "@signalbot what's the weather today?" 2030-01-31 07:30 every day Family`. At each run the text acts as if you had just posted it, in the DM or the named group: plain text is posted by the bot as written (with @Name turned into real mentions, and Markdown such as `**bold**` shown as bold), text that @mentions the bot gets its answer, and a `/command` runs. A direct command of an MCP server that a schedule runs posts nothing when it has nothing to show, and if it fails you are told by DM instead of the group ([MCP direct commands](FILES_LINKS_TOOLS_MCP.md#direct-commands)).

- The time is a date and a time, like `2030-01-31 09:00` or `2030-01-31T09:00` (ISO 8601), in the bot's time zone (`TZ`), or with an offset, like `2030-01-31 09:00+10:00`, or in a time zone of its own, named in brackets after it as RFC 9557 does: `2030-01-31 16:30[America/New_York]`, or by its city, `2030-01-31 16:30 [New York]`. A schedule in a time zone keeps that zone's clock through its daylight saving: every day at `16:30 [New York]` is 16:30 in New York all year, where an offset, `16:30-05:00`, stays 5 hours behind UTC, and is 17:30 in New York's summer. The zone is an IANA name in any capitals (`america/new_york`), or a city it is named by, with spaces or underscores (`New York`, `hong_kong`, `London`, `Sydney`); `/schedule list` and the confirmation name it (`Fri 8 Mar 2030 16:30 EST (New York time)`). An offset given with a zone must be the zone's at that time (`2030-01-31T09:00-04:00[America/New_York]` is refused: New York is 5 hours behind UTC in January), and RFC 9557's `!` mark is allowed (`[!America/New_York]`). A bracketed word that names no zone, typed apart from the time, is taken as the group's name. `/schedule help` shows two schedules to copy and edit, at the current time in New York, every day: one in that time zone (`/schedule "hello" 2030-01-31 05:00 [New York] every day`) and one at its offset (`/schedule "hello" 2030-01-31 05:00-05:00 every day`), to show the difference; then four more at the current time in the bot's time zone that repeat otherwise: `/schedule "hello" 2030-01-31 10:00 every 3 days`, `/schedule "hello" 2030-01-31 10:00 every weekday`, `/schedule "hello" 2030-01-31 10:00 every 20 minutes on tue-sat` (a range of days) and `/schedule "hello" 2030-01-31 10:00 every mon,wed,fri` (a list). Every time error shows the current time in the bot's time zone, ready to copy. A date with no time is refused, asking for one. A one-off in the past is refused; a repeating schedule that starts in the past first runs at its next time. A monthly schedule from the 31st runs on the last day of shorter months.
- How often, after `every`:
  - a unit: `hour`, `day`, `week`, `fortnight`, `month`, `quarter` or `year`;
  - a number of them: `every 3 days`, `every 2 months`, `every 20 minutes`, `every 2 hours`;
  - an ISO 8601 duration: `every P3D`, `every P2M`, `every P6M`, `every P1Y6M`, `every PT20M`, `every P1DT12H`;
  - days of the week: `every weekday`, `every weekend`, `every tue-sat`, `every fri-mon`, `every mon,wed,fri`, `every monday`.

  Days, weeks, months and years keep the time of day you wrote through daylight saving, in the schedule's time zone; hours and minutes are exact, so `every 24 hours` moves an hour when the clocks change, where `every day` doesn't. A repeat of a day or less can be kept to some days of the week with `on`: `every 20 minutes on weekdays`, `every hour on tue-sat`. Days of the week are by the schedule's own clock. A repeat can't be shorter than a minute, and can't mix months or years with hours or minutes. `/schedule list` says it in words: `every 3 days`, `every weekday`, `every 20 minutes on weekdays`.
- `/schedule off 2` pauses schedule 2: its times keep coming, but it posts nothing, and `/schedule list` marks it `(paused)`. `/schedule on 2` resumes it from its next time.
- Schedules due at the same time in the same chat go out 5 seconds apart, so a group's 9:00 reports don't arrive all at once. When several run [MCP direct commands](FILES_LINKS_TOOLS_MCP.md#direct-commands) of one server at once, each waits its turn for up to 10 seconds (or the command's `timeout`, if shorter) rather than being turned away as busy; one still turned away is told to you by DM.
- A paused one-off is dropped when its time comes, without a DM.
- The group name is the rest of the line, with no quotes needed. It is matched among the groups you share with the bot, ignoring capitals, emoji and extra spaces, so `family` finds "🏡 Family 🎉". No match, or more than one, is refused with your groups listed. A schedule keeps the group's ID, so it survives a rename; if you leave the group, or may no longer schedule posts there (`SCHEDULE_ALLOWED_USERS`, such as no longer an admin or mod), its runs are skipped until you can again or delete it, and `/schedule list` marks it; the same goes for a DM schedule once you may no longer DM the bot. On Discord, "your groups" are the channels you may post in, and a run is also dropped while you can't (not allowed to send there, or timed out); on Slack, the channels you are in.
- `/timer` and `/reminder` work the same as `/schedule`. Anything after one that isn't quoted, holds no time and isn't a subcommand is named back with what to try, such as `I don't know "/timer 10m". Try /schedule list, /schedule del <number>, or /schedule help.`
- When the model can call tools, it is told these three commands, so asking it for a reminder, or mistyping one as `/time`, gets you pointed to them.
- Straight and curly quotes both work. A schedule can't run `/schedule`, `/timer` or `/reminder`, so it can't make more schedules. The bot never answers its own posts, so a scheduled message that @mentions it gets exactly one answer.
- If the bot was down when a run was due, a repeating schedule skips it and a one-off up to an hour late still runs; an older one-off is dropped, and the bot tells you by DM: `I was offline at Sat 31 Jan 2030 09:00 AEDT, so your reminder "…" didn't post.`
- Schedules are saved in `schedules.json` in `STATE_DIRECTORY` until deleted. See [PRIVACY.md](../PRIVACY.md).

---

[Back to README.md](../README.md)
