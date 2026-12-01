# RSS feeds

A chat can follow RSS and Atom feeds: a podcast, a blog, a project's releases, a news site. The bot posts each new item to every chat that follows the feed, once, without the model.

```
/rss add https://feeds.example.com/podcast.rss
```

- `/rss add <url>` follows a feed here (`/rss <url>` does the same). The bot reads it at once, so a link that isn't a feed is refused with the reason, and nothing already in the feed is posted: only items that come out after.
- `/rss` or `/rss list` shows the feeds followed here, numbered, each linked by its own title; one that has failed three checks in a row says why.
- `/rss del <number>` stops following one, by its number in the list.
- `/rss help` says all this.

A chat follows at most 20 feeds, and the bot at most 200 among all its chats. In a group, only those `GROUP_ADMINS` allows may add and delete feeds: by default the group's admins and mods (see [Who may use the bot](CONFIGURATION.md#who-may-use-the-bot)); anyone there may list them. In a forum, each topic follows its own feeds. In a DM, its person manages their own.

## Posts

Each check posts a feed's new items to each chat that follows it, newest first, in one silent message (no notification, where the network can do that), with the feed's title, each item's title (without the feed's name where it starts with it) linked to its page (a podcast episode's, or its audio where it has no page) and an episode's length:

```
📣 Money Cafe: episode 212 (1:02:05)
```

At most 5 items go in one post; the rest are counted ("…and 3 more at Money Cafe", linked to the feed's site).

## Checking

The bot checks every followed feed every `RSS_INTERVAL` ([Configuration](CONFIGURATION.md)), 15 minutes unless set, once however many chats follow it, and asks only whether it changed since the last check (`If-None-Match`, `If-Modified-Since`), so an unchanged feed costs a few bytes. An item reaches the chats within about one interval of the bot seeing it, at any hour. `RSS_INTERVAL=off` turns `/rss` off.

A feed that can't be read is tried again after one interval, then two, four and so on, up to 6 hours between tries, or after the time a server asks for (`Retry-After` on a 429 or 503, up to a day); once it reads again it is checked every interval. A feed is fetched from the bot's own machine, only from a public address on the web's ports (80 and 443), with at most 5 redirects, 20 seconds and 5 MB.

The bot reads a feed's newest 300 items (by their dates, else as the feed lists them) and remembers them by ID (its `guid` or Atom `id`, else its link or title, hashed): every one the feed lists now, and the newest others, 500 in all, so an item is never posted twice, across restarts too. If the bot can't save what it read, it posts nothing and reads the feed again at the next check.

A feed's posts are the bot's own, never the model's: the model isn't shown them, and they aren't kept in the chat's history. A feed's text can't style a post, link elsewhere or @mention anyone in the chat: the characters that would are swapped for ones that look like them.
