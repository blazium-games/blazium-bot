This is a Discord bot for Blazium
## Running a server

Besides sign-up panels, tickets and forms, the bot has the everyday tools for running a community server:

- **Moderation**: `/warn`, `/timeout`, `/untimeout`, `/kick`, `/ban`, `/unban`. Each one becomes a numbered case (`/cases`, `/case show|reason|delete`), is posted to the mod log and is sent to the member by DM. Members level with or above the moderator (or the bot) can't be acted on.
- **Channel tools**: `/purge` (with member, text and bot filters), `/slowmode`, `/lock`, `/unlock`.
- **Settings** (`/settings`, Manage Server): welcome and goodbye messages with `{user}`, `{username}`, `{server}` and `{count}`, auto-roles for new members, and member counts. See [Member counts](#member-counts).
- **Logs** (`/logs`, Manage Server): what happens in the server, posted to staff-only channels. See [Server logs](#server-logs).
- **Announcements** (`/announce send|edit`, Manage Server): write a styled embed in a pop-up (title, message, color, image, footer), optionally ping @everyone, @here or a role, publish it to following servers, and edit it later from its message link.
- **Reminders** (`/remind me|list|cancel`, everyone): "remind me in 2h about…" by DM or in the channel. Stored in Postgres, so they survive restarts.
- **Info**: `/serverinfo`, `/userinfo`, `/avatar`, `/roleinfo`, and `/help`, which lists only the commands the member can use.

Settings and case history are stored in Postgres (`POSTGRES_CON_STRING`).

### Server logs

`/logs channel` sends everything to one channel, or each kind to its own: messages, members, moderation, channels, roles, voice, server, invites, and the bot's own actions. The bot looks in the audit log to say who did it and why.

- `/logs event` switches a single event on or off, and `/logs ignore` leaves out a channel, role or member.
- Messages from bots and in private channels are left out unless `/logs bots` or `/logs private` switches them on.
- A log channel must be hidden from @everyone. If it is opened up later, only joins, leaves and the bot's own cases still go there.
- **Protection** (`/logs protect`, on by default): log entries that someone deletes are put back, a deleted log channel is made again with its last entries, and the server's admins (or a role you choose) are pinged. For this, the bot keeps its log entries, including the text of deleted messages, in Postgres for 90 days.

The bot needs View Audit Log (who did it), Attach Files (deleted files and purges) and Manage Channels (making a deleted log channel again). `/logs show` lists what is set up and what is missing.

### Member counts

`/settings counts on:True` makes a category at the top of the server with three voice channels that everyone sees and only admins could join:

- **Members**: people, without bots
- **Bots**
- **All Members**: both together

The bot counts again every 10 minutes, because Discord lets it rename a channel only about twice in that time. `/settings counts on:False` deletes the channels. If you delete one of the channels yourself, the others keep counting, and `on:True` makes it again. The updates are left out of the server logs.

The bot needs View Channels, Connect and Manage Channels, and the Server Members Intent must be switched on in the Developer Portal so that it can tell people from bots. `DISCORD_MEMBERS_INTENT` isn't needed for this. If the intent is switched off later, Members and Bots show `?` and All Members keeps counting.

### Privileged intents

Some of these need privileged gateway intents. Discord refuses the bot's whole connection if it asks for one that isn't switched on, so the bot only asks when told to:

| Variable | Turn on in the Developer Portal (Bot > Privileged Gateway Intents) | Needed for |
| --- | --- | --- |
| `DISCORD_MEMBERS_INTENT=true` | Server Members Intent | welcome and goodbye messages, auto-roles, and in the logs: joins, leaves, roles, nicknames and timeouts |
| `DISCORD_MESSAGE_CONTENT_INTENT=true` | Message Content Intent | the text of deleted and edited messages in the logs |
