package main

import (
	"fmt"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

// The gateway events behind /logs, one handler per event. discordgo runs each handler in
// its own goroutine, so one may wait for the audit log without holding up the others.

func serverLogHandlers() []interface{} {
	return []interface{}{
		safely(logGuildSeen), safely(logGuildUpdate), safely(logEmojisUpdate),
		safely(logMessageCreate), safely(logMessageUpdate), safely(logMessageDelete), safely(logMessageBulkDelete),
		safely(logMemberJoin), safely(logMemberLeave), safely(logMemberUpdate), safely(logBan), safely(logUnban),
		safely(logChannelCreate), safely(logChannelDelete), safely(logChannelUpdate), safely(logThreadCreate), safely(logThreadDelete),
		safely(logRoleCreate), safely(logRoleDelete), safely(logRoleUpdate),
		safely(logVoiceState), safely(logInviteCreate), safely(logInviteDelete),
	}
}

// safely turns a panic in a handler into a log line: a log that fails must not stop the bot.
func safely[E any](handle func(*discordgo.Session, E)) func(*discordgo.Session, E) {
	return func(s *discordgo.Session, e E) {
		defer func() {
			if r := recover(); r != nil {
				appLogger.Errorf("Logging a %T panicked: %v\n%s", e, r, debug.Stack())
			}
		}()
		handle(s, e)
	}
}

func inChannel(id string) string { return "<#" + id + ">" }

func reasonField(reason string) *discordgo.MessageEmbedField {
	if strings.TrimSpace(reason) == "" {
		reason = "*none given*"
	}
	return &discordgo.MessageEmbedField{Name: "Reason", Value: shorten(reason, 1024)}
}

// addDoer adds who did something, and why, to an entry's lines.
func addDoer(lines []string, by *discordgo.User, reason string) []string {
	if by != nil {
		lines = append(lines, "**By:** "+logWho(by))
	}
	if reason != "" {
		lines = append(lines, "**Reason:** "+shorten(reason, 500))
	}
	return lines
}

// ============================================================================
// MESSAGES
// ============================================================================

// Discord's delete event carries only the message's ID, so the bot remembers recent
// messages in servers that log messages, to show what was deleted or edited.

const messageCacheSize = 20000

type cachedMessage struct {
	ID        string
	GuildID   string
	ChannelID string
	Author    *discordgo.User
	Roles     []string // the author's, when the message was sent
	Content   string
	Files     []*discordgo.MessageAttachment
	At        time.Time
}

// messageCache keeps the newest messageCacheSize messages.
type messageCache struct {
	mu    sync.Mutex
	size  int
	byID  map[string]*cachedMessage
	order []string // ring of IDs, oldest overwritten first
	next  int
}

func newMessageCache(size int) *messageCache {
	return &messageCache{size: size, byID: map[string]*cachedMessage{}, order: make([]string, size)}
}

func (c *messageCache) put(m *cachedMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.byID[m.ID]; ok {
		c.byID[m.ID] = m
		return
	}
	if old := c.order[c.next]; old != "" {
		delete(c.byID, old)
	}
	c.order[c.next] = m.ID
	c.next = (c.next + 1) % c.size
	c.byID[m.ID] = m
}

func (c *messageCache) get(id string) *cachedMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m, ok := c.byID[id]; ok {
		copied := *m
		return &copied
	}
	return nil
}

// take returns and forgets a message.
func (c *messageCache) take(id string) *cachedMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.byID[id]
	if !ok {
		return nil
	}
	delete(c.byID, id) // its slot in order is reused later; put skips IDs no longer present
	return m
}

var recentMessages = newMessageCache(messageCacheSize)

func fileNames(files []*discordgo.MessageAttachment) []string {
	names := make([]string, len(files))
	for n, f := range files {
		names[n] = f.Filename
	}
	return names
}

func logMessageCreate(s *discordgo.Session, m *discordgo.MessageCreate) {
	if m.Message == nil || m.Author == nil || m.GuildID == "" {
		return
	}
	g := serverSettings(m.GuildID)
	if g == nil || g.logChannel(logMessages) == "" || skipsMessagesIn(s, g, m.ChannelID) {
		return
	}
	c := &cachedMessage{ID: m.ID, GuildID: m.GuildID, ChannelID: m.ChannelID, Author: m.Author, Content: m.Content, Files: m.Attachments, At: m.Timestamp}
	if m.Member != nil {
		c.Roles = m.Member.Roles
	}
	// Messages that won't be logged are still remembered, so that deleting one isn't
	// logged as a message by someone unknown.
	recentMessages.put(c)
}

func skipsAuthor(g *guildSettings, c *cachedMessage) bool {
	return skipsBot(g, c.Author) || ignoresMember(g, c.Author.ID, c.Roles)
}

func deletedMessageEmbed(c *cachedMessage) *discordgo.MessageEmbed {
	embed := logEntry("🗑️ Message deleted", fmt.Sprintf("**By %s in %s**\n\n%s", logWho(c.Author), inChannel(c.ChannelID), quoteText(c.Content, 3500)),
		colorClosed, c.Author, "Author ID: "+c.Author.ID+" · Message ID: "+c.ID)
	embed.Fields = []*discordgo.MessageEmbedField{{Name: "Sent", Value: fmt.Sprintf("<t:%d:R>", c.At.Unix()), Inline: true}}
	if len(c.Files) > 0 {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Files", Value: shorten(strings.Join(fileNames(c.Files), "\n"), 1024)})
	}
	return embed
}

func logMessageDelete(s *discordgo.Session, m *discordgo.MessageDelete) {
	if m.Message == nil {
		return
	}
	g := serverSettings(m.GuildID)
	if g == nil {
		return
	}
	c := recentMessages.take(m.ID)
	if g.isLogChannel(m.ChannelID) { // someone deleted a log entry
		guardLogEntries(s, g, m.ChannelID, []string{m.ID}, map[string]*cachedMessage{m.ID: c})
		return
	}
	if logTarget(s, g, "message_delete") == "" || skipsMessagesIn(s, g, m.ChannelID) {
		return
	}
	if c == nil || c.Author == nil {
		postLog(s, m.GuildID, "message_delete", logEntry("🗑️ Message deleted", fmt.Sprintf("A message in %s was deleted. I didn't see it arrive "+
			"(it's from before I last started, or before logs were set up), so I don't know who wrote it or what it said.", inChannel(m.ChannelID)),
			colorClosed, nil, "Message ID: "+m.ID))
		return
	}
	if skipsAuthor(g, c) {
		return
	}
	embed := deletedMessageEmbed(c)
	files := copyFiles(s, c.Files) // first: Discord removes them soon after the message
	if by := messageDeleter(s, m.GuildID, m.ChannelID, c.Author.ID); by != nil && by.ID != c.Author.ID {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Deleted by", Value: logWho(by), Inline: true})
	}
	postLog(s, m.GuildID, "message_delete", embed, files...)
}

// deletedMessagesText is a purge's messages as plain text, oldest first.
func deletedMessagesText(kept []*cachedMessage) string {
	sort.SliceStable(kept, func(a, b int) bool { return kept[a].At.Before(kept[b].At) })
	lines := []string{}
	for _, c := range kept {
		lines = append(lines, fmt.Sprintf("[%s UTC] %s (%s): %s", c.At.UTC().Format("2006-01-02 15:04"), c.Author.Username, c.Author.ID, c.Content))
		for _, name := range fileNames(c.Files) {
			lines = append(lines, "    [file] "+name)
		}
	}
	return strings.Join(lines, "\n")
}

func logMessageBulkDelete(s *discordgo.Session, m *discordgo.MessageDeleteBulk) {
	g := serverSettings(m.GuildID)
	if g == nil {
		return
	}
	cached := map[string]*cachedMessage{}
	kept := []*cachedMessage{}
	for _, id := range m.Messages {
		if c := recentMessages.take(id); c != nil {
			cached[id] = c
			if c.Author != nil && !skipsAuthor(g, c) {
				kept = append(kept, c)
			}
		}
	}
	if g.isLogChannel(m.ChannelID) { // someone purged log entries
		guardLogEntries(s, g, m.ChannelID, m.Messages, cached)
		return
	}
	target := logTarget(s, g, "message_bulk_delete")
	if target == "" || skipsMessagesIn(s, g, m.ChannelID) {
		return
	}
	text := fmt.Sprintf("**%s deleted at once in %s.**\n", countOf(len(m.Messages), "message"), inChannel(m.ChannelID))
	files := []*discordgo.File{}
	switch {
	case len(kept) == 0:
		text += "I have none of them to show."
	case !botCanIn(s, target, discordgo.PermissionAttachFiles):
		text += fmt.Sprintf("I saw %d of them arrive, but I need Attach Files here to show them.", len(kept))
	default:
		text += fmt.Sprintf("I saw %d of them arrive; their words are in the file.", len(kept))
		files = append(files, &discordgo.File{Name: "deleted-messages.txt", ContentType: "text/plain; charset=utf-8", Reader: strings.NewReader(deletedMessagesText(kept))})
	}
	postLog(s, m.GuildID, "message_bulk_delete", logEntry("🧹 Messages deleted", text, colorClosed, nil, "Channel ID: "+m.ChannelID), files...)
}

func logMessageUpdate(s *discordgo.Session, m *discordgo.MessageUpdate) {
	if m.Message == nil || m.Author == nil || m.GuildID == "" {
		return
	}
	g := serverSettings(m.GuildID)
	if g == nil || g.logChannel(logMessages) == "" || skipsMessagesIn(s, g, m.ChannelID) {
		return
	}
	before := recentMessages.get(m.ID)
	after := &cachedMessage{ID: m.ID, GuildID: m.GuildID, ChannelID: m.ChannelID, Author: m.Author, Content: m.Content, Files: m.Attachments, At: m.Timestamp}
	if m.Member != nil {
		after.Roles = m.Member.Roles
	} else if before != nil {
		after.Roles = before.Roles
	}
	recentMessages.put(after)

	old := "*(I didn't see it arrive, so I don't know)*"
	if before != nil {
		// Link previews loading also count as edits; only a change of text is logged.
		if before.Content == after.Content {
			return
		}
		old = quoteText(before.Content, 1024)
	} else if m.EditedTimestamp == nil || time.Since(*m.EditedTimestamp) > time.Minute || !messageContentEnabled() {
		return // not an edit just now, or no words to show either way
	}
	if skipsAuthor(g, after) {
		return
	}
	embed := logEntry("✏️ Message edited", fmt.Sprintf("**By %s in %s** · [jump to it](%s)", logWho(m.Author), inChannel(m.ChannelID),
		messageLink(m.GuildID, m.ChannelID, m.ID)), colorNotice, m.Author, "Author ID: "+m.Author.ID+" · Message ID: "+m.ID)
	embed.Fields = []*discordgo.MessageEmbedField{{Name: "Before", Value: old}, {Name: "After", Value: quoteText(m.Content, 1024)}}
	postLog(s, m.GuildID, "message_edit", embed)
}

// ============================================================================
// MEMBERS AND MODERATION
// ============================================================================

const newAccountAge = 7 * 24 * time.Hour

func memberJoinEmbed(u *discordgo.User, count int, now time.Time) *discordgo.MessageEmbed {
	created := accountCreated(u.ID)
	text := logWho(u) + " joined."
	if u.Bot {
		text = logWho(u) + " joined (a bot)."
	}
	made := fmt.Sprintf("<t:%d:D> (<t:%d:R>)", created.Unix(), created.Unix())
	if !created.IsZero() && now.Sub(created) < newAccountAge {
		made += "\n⚠️ **New account**"
	}
	embed := logEntry("📥 Member joined", text, colorOpened, u, "User ID: "+u.ID)
	embed.Fields = []*discordgo.MessageEmbedField{{Name: "Account made", Value: made, Inline: true}}
	if count > 0 {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Members now", Value: fmt.Sprint(count), Inline: true})
	}
	return embed
}

func logMemberJoin(s *discordgo.Session, m *discordgo.GuildMemberAdd) {
	if m.Member == nil || m.User == nil {
		return
	}
	g := serverSettings(m.GuildID)
	if logTarget(s, g, "member_join") == "" || ignoresMember(g, m.User.ID, m.Roles) {
		return
	}
	postLog(s, m.GuildID, "member_join", memberJoinEmbed(m.User, guildMemberCount(s, m.GuildID), time.Now()))
}

func logMemberLeave(s *discordgo.Session, m *discordgo.GuildMemberRemove) {
	if m.Member == nil || m.User == nil {
		return
	}
	g := serverSettings(m.GuildID)
	if g == nil {
		return
	}
	// The event itself says only who left; the rest is what the bot knew of them.
	roles, joined := []string{}, time.Time{}
	if m.BeforeDelete != nil {
		roles, joined = m.BeforeDelete.Roles, m.BeforeDelete.JoinedAt
	}
	if ignoresMember(g, m.User.ID, roles) {
		return
	}
	text := logWho(m.User) + " left."
	if m.User.Bot {
		text = logWho(m.User) + " left (a bot)."
	}
	embed := logEntry("📤 Member left", text, colorClosed, m.User, "User ID: "+m.User.ID)
	if !joined.IsZero() {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Was here for", Value: longAgo(time.Since(joined)), Inline: true})
	}
	if len(roles) > 0 {
		value := mentionAll(roles)
		if len(value) > 1024 {
			value = fmt.Sprintf("%d roles", len(roles))
		}
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Roles", Value: value})
	}
	postLog(s, m.GuildID, "member_leave", embed)

	// Discord has no event for a kick: it looks like leaving, and only the audit log tells.
	if logTarget(s, g, "member_kick") == "" {
		return
	}
	by, reason := auditDoer(s, m.GuildID, m.User.ID, discordgo.AuditLogActionMemberKick)
	if by == nil || by.ID == s.State.User.ID || hasRecentCase(m.GuildID, m.User.ID, caseKick) {
		return
	}
	kick := logEntry("👢 Member kicked", fmt.Sprintf("%s was kicked by %s.", logWho(m.User), logWho(by)), colorPunish, m.User, "User ID: "+m.User.ID)
	kick.Fields = []*discordgo.MessageEmbedField{reasonField(reason)}
	postLog(s, m.GuildID, "member_kick", kick)
}

func logBan(s *discordgo.Session, e *discordgo.GuildBanAdd) {
	logModerated(s, e.GuildID, e.User, "member_ban", discordgo.AuditLogActionMemberBanAdd, caseBan, "🔨 Member banned", "banned", colorClosed)
}

func logUnban(s *discordgo.Session, e *discordgo.GuildBanRemove) {
	logModerated(s, e.GuildID, e.User, "member_unban", discordgo.AuditLogActionMemberBanRemove, caseUnban, "🕊️ Member unbanned", "unbanned", colorOpened)
}

func logModerated(s *discordgo.Session, guildID string, u *discordgo.User, event string, action discordgo.AuditLogAction, ownCase, title, verb string, color int) {
	g := serverSettings(guildID)
	if u == nil || logTarget(s, g, event) == "" || ignoresMember(g, u.ID, nil) {
		return
	}
	by, reason := auditDoer(s, guildID, u.ID, action)
	if hasRecentCase(guildID, u.ID, ownCase) || (by != nil && by.ID == s.State.User.ID) {
		return // done with the bot's own command, and already logged as a case
	}
	text := fmt.Sprintf("%s was %s.", logWho(u), verb)
	if by != nil {
		text = fmt.Sprintf("%s was %s by %s.", logWho(u), verb, logWho(by))
	}
	embed := logEntry(title, text, color, u, "User ID: "+u.ID)
	embed.Fields = []*discordgo.MessageEmbedField{reasonField(reason)}
	postLog(s, guildID, event, embed)
}

func logMemberUpdate(s *discordgo.Session, m *discordgo.GuildMemberUpdate) {
	if m.Member == nil || m.User == nil || m.BeforeUpdate == nil {
		return // without what the bot knew before, there is nothing to compare
	}
	g := serverSettings(m.GuildID)
	if g == nil || ignoresMember(g, m.User.ID, m.Roles) || ignoresMember(g, m.User.ID, m.BeforeUpdate.Roles) {
		return
	}
	logNickname(s, m)
	logProfile(s, g, m)
	logMemberRoles(s, g, m)
	logTimeout(s, g, m)
}

func logNickname(s *discordgo.Session, m *discordgo.GuildMemberUpdate) {
	if m.BeforeUpdate.Nick == m.Nick {
		return
	}
	embed := logEntry("🪪 Nickname changed", logWho(m.User), colorNotice, m.User, "User ID: "+m.User.ID)
	embed.Fields = []*discordgo.MessageEmbedField{
		{Name: "Before", Value: shownValue(m.BeforeUpdate.Nick), Inline: true}, {Name: "After", Value: shownValue(m.Nick), Inline: true},
	}
	postLog(s, m.GuildID, "member_nickname", embed)
}

func logProfile(s *discordgo.Session, g *guildSettings, m *discordgo.GuildMemberUpdate) {
	old := m.BeforeUpdate.User
	if old == nil || old.Username == "" || skipsBot(g, m.User) {
		return
	}
	var lines changeLines
	lines.add("Username", old.Username, m.User.Username)
	lines.add("Display name", old.GlobalName, m.User.GlobalName)
	if old.Avatar != m.User.Avatar {
		lines = append(lines, "**Avatar** changed (the new one is on the right).")
	}
	if len(lines) == 0 {
		return
	}
	embed := logEntry("👤 Profile changed", logWho(m.User)+"\n"+strings.Join(lines, "\n"), colorChanged, m.User, "User ID: "+m.User.ID)
	if old.Avatar != m.User.Avatar {
		embed.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: m.User.AvatarURL("128")}
	}
	postLog(s, m.GuildID, "member_profile", embed)
}

func logMemberRoles(s *discordgo.Session, g *guildSettings, m *discordgo.GuildMemberUpdate) {
	added, removed := addedRemoved(m.BeforeUpdate.Roles, m.Roles)
	lines := []string{logWho(m.User)}
	for _, id := range added {
		lines = append(lines, "➕ "+roleMention(id))
	}
	for _, id := range removed {
		// A deleted role leaves everyone at once; that is logged as the role's deletion.
		if _, err := s.State.Role(m.GuildID, id); err == nil {
			lines = append(lines, "➖ "+roleMention(id))
		}
	}
	if len(lines) == 1 || logTarget(s, g, "member_roles") == "" {
		return
	}
	by, reason := auditDoer(s, m.GuildID, m.User.ID, discordgo.AuditLogActionMemberRoleUpdate)
	if skipsBot(g, by) {
		return
	}
	postLog(s, m.GuildID, "member_roles", logEntry("🏷️ Roles changed", strings.Join(addDoer(lines, by, reason), "\n"), colorChanged, m.User, "User ID: "+m.User.ID))
}

// activeTimeout is when a member's timeout ends, or the zero time if they aren't timed out now.
func activeTimeout(m *discordgo.Member, now time.Time) time.Time {
	if m.CommunicationDisabledUntil == nil || !m.CommunicationDisabledUntil.After(now) {
		return time.Time{}
	}
	return *m.CommunicationDisabledUntil
}

func logTimeout(s *discordgo.Session, g *guildSettings, m *discordgo.GuildMemberUpdate) {
	now := time.Now()
	was, until := activeTimeout(m.BeforeUpdate, now), activeTimeout(m.Member, now)
	if was.Equal(until) || logTarget(s, g, "member_timeout") == "" {
		return
	}
	by, reason := auditDoer(s, m.GuildID, m.User.ID, discordgo.AuditLogActionMemberUpdate)
	if hasRecentCase(m.GuildID, m.User.ID, caseTimeout, caseUntime) || (by != nil && by.ID == s.State.User.ID) {
		return // done with the bot's own command, and already logged as a case
	}
	title, color, text := "⏳ Member timed out", colorPunish, fmt.Sprintf("%s is timed out until <t:%d:f>.", logWho(m.User), until.Unix())
	if until.IsZero() {
		title, color, text = "⌛ Timeout removed", colorOpened, logWho(m.User)+"'s timeout was taken off."
	}
	postLog(s, m.GuildID, "member_timeout", logEntry(title, strings.Join(addDoer([]string{text}, by, reason), "\n"), color, m.User, "User ID: "+m.User.ID))
}

// ============================================================================
// CHANNELS AND THREADS
// ============================================================================

func logChannelEvent(s *discordgo.Session, ch *discordgo.Channel, event, title string, color int, lines []string, actions ...discordgo.AuditLogAction) {
	g := serverSettings(ch.GuildID)
	if logTarget(s, g, event) == "" || ignoresChannel(s, g, ch) {
		return
	}
	by, reason := auditDoer(s, ch.GuildID, ch.ID, actions...)
	if skipsBot(g, by) {
		return
	}
	postLog(s, ch.GuildID, event, logEntry(title, strings.Join(addDoer(lines, by, reason), "\n"), color, nil, "Channel ID: "+ch.ID))
}

func channelName(s *discordgo.Session, id string) string {
	if ch := stateChannel(s, id); ch != nil {
		return ch.Name
	}
	return ""
}

func describeChannel(s *discordgo.Session, ch *discordgo.Channel) []string {
	lines := []string{"**Name:** " + ch.Name, "**Type:** " + channelTypeName(ch.Type)}
	if parent := channelName(s, ch.ParentID); parent != "" {
		lines = append(lines, "**Category:** "+parent)
	}
	if guild, err := lookupGuild(s, ch.GuildID); err == nil && ch.Type != discordgo.ChannelTypeGuildCategory && !everyoneSees(guild, ch) {
		lines = append(lines, "🔒 Private: @everyone can't see it")
	}
	return lines
}

func logChannelCreate(s *discordgo.Session, e *discordgo.ChannelCreate) {
	if e.Channel == nil || e.GuildID == "" {
		return
	}
	logChannelEvent(s, e.Channel, "channel_create", "📁 Channel created", colorOpened,
		append([]string{inChannel(e.ID)}, describeChannel(s, e.Channel)...), discordgo.AuditLogActionChannelCreate)
}

func logChannelDelete(s *discordgo.Session, e *discordgo.ChannelDelete) {
	if e.Channel == nil || e.GuildID == "" {
		return
	}
	if g := serverSettings(e.GuildID); g != nil && g.isLogChannel(e.ID) { // someone deleted a log channel
		guardLogChannel(s, g, e.Channel)
		return
	}
	logChannelEvent(s, e.Channel, "channel_delete", "🗑️ Channel deleted", colorClosed, describeChannel(s, e.Channel), discordgo.AuditLogActionChannelDelete)
}

func logChannelUpdate(s *discordgo.Session, e *discordgo.ChannelUpdate) {
	if e.Channel == nil || e.GuildID == "" || e.BeforeUpdate == nil {
		return
	}
	old := e.BeforeUpdate
	var lines changeLines
	lines.add("Name", old.Name, e.Name)
	lines.add("Topic", old.Topic, e.Topic)
	if old.ParentID != e.ParentID {
		lines.add("Category", channelName(s, old.ParentID), channelName(s, e.ParentID))
	}
	lines.add("Age-restricted", old.NSFW, e.NSFW)
	lines.add("Slowmode (seconds)", old.RateLimitPerUser, e.RateLimitPerUser)
	lines.add("User limit", old.UserLimit, e.UserLimit)
	actions := []discordgo.AuditLogAction{discordgo.AuditLogActionChannelUpdate}
	if perms := overwriteLines(e.GuildID, old.PermissionOverwrites, e.PermissionOverwrites); len(perms) > 0 {
		lines = append(lines, perms...)
		actions = append(actions, discordgo.AuditLogActionChannelOverwriteCreate, discordgo.AuditLogActionChannelOverwriteUpdate, discordgo.AuditLogActionChannelOverwriteDelete)
	}
	if len(lines) == 0 {
		return // only its position moved, or something that isn't shown
	}
	if g := serverSettings(e.GuildID); g != nil && len(lines) == 1 && old.Name != e.Name && g.Counts.isCountUpdate(e.ID, e.Name) {
		return // the member counts went up or down
	}
	logChannelEvent(s, e.Channel, "channel_update", "🛠️ Channel changed", colorNotice, append([]string{inChannel(e.ID)}, lines...), actions...)
}

func logThreadCreate(s *discordgo.Session, e *discordgo.ThreadCreate) {
	// Discord also sends this when the bot is let into an existing thread.
	if e.Channel == nil || !e.NewlyCreated {
		return
	}
	g := serverSettings(e.GuildID)
	if logTarget(s, g, "thread_create") == "" || ignoresChannel(s, g, e.Channel) {
		return
	}
	lines := []string{inChannel(e.ID), "**Name:** " + e.Name, "**In:** " + inChannel(e.ParentID)}
	if e.OwnerID != "" {
		owner := lookupMember(s, e.GuildID, e.OwnerID)
		if owner != nil && owner.User != nil {
			if skipsBot(g, owner.User) || ignoresMember(g, e.OwnerID, owner.Roles) {
				return
			}
			lines = append(lines, "**By:** "+logWho(owner.User))
		} else if ignoresMember(g, e.OwnerID, nil) {
			return
		}
	}
	if e.Type == discordgo.ChannelTypeGuildPrivateThread {
		lines = append(lines, "🔒 Private thread")
	}
	postLog(s, e.GuildID, "thread_create", logEntry("🧵 Thread created", strings.Join(lines, "\n"), colorOpened, nil, "Thread ID: "+e.ID))
}

func logThreadDelete(s *discordgo.Session, e *discordgo.ThreadDelete) {
	if e.Channel == nil {
		return
	}
	lines := []string{"**In:** " + inChannel(e.ParentID)}
	if e.BeforeDelete != nil { // the event itself doesn't carry the name
		lines = append([]string{"**Name:** " + e.BeforeDelete.Name}, lines...)
	}
	logChannelEvent(s, e.Channel, "thread_delete", "🧵 Thread deleted", colorClosed, lines, discordgo.AuditLogActionThreadDelete)
}

// ============================================================================
// ROLES
// ============================================================================

func logRoleEvent(s *discordgo.Session, guildID, roleID, event, title string, color int, lines []string, action discordgo.AuditLogAction) {
	g := serverSettings(guildID)
	if logTarget(s, g, event) == "" {
		return
	}
	by, reason := auditDoer(s, guildID, roleID, action)
	if skipsBot(g, by) {
		return
	}
	postLog(s, guildID, event, logEntry(title, strings.Join(addDoer(lines, by, reason), "\n"), color, nil, "Role ID: "+roleID))
}

func logRoleCreate(s *discordgo.Session, e *discordgo.GuildRoleCreate) {
	if e.GuildRole == nil || e.Role == nil {
		return
	}
	logRoleEvent(s, e.GuildID, e.Role.ID, "role_create", "🏷️ Role created", colorOpened,
		[]string{fmt.Sprintf("%s (%s)", roleMention(e.Role.ID), e.Role.Name)}, discordgo.AuditLogActionRoleCreate)
}

func logRoleDelete(s *discordgo.Session, e *discordgo.GuildRoleDelete) {
	lines := []string{"A role I didn't know was deleted."}
	if e.BeforeDelete != nil {
		lines = []string{"**Name:** " + e.BeforeDelete.Name}
	}
	if guild, err := s.State.Guild(e.GuildID); err == nil && memberEventsEnabled() {
		had := 0
		s.State.RLock()
		for _, m := range guild.Members {
			if containsString(m.Roles, e.RoleID) {
				had++
			}
		}
		s.State.RUnlock()
		lines = append(lines, fmt.Sprintf("**Members who had it:** %d", had))
	}
	logRoleEvent(s, e.GuildID, e.RoleID, "role_delete", "🗑️ Role deleted", colorClosed, lines, discordgo.AuditLogActionRoleDelete)
}

func roleColor(c int) string {
	if c == 0 {
		return ""
	}
	return fmt.Sprintf("#%06X", c)
}

func logRoleUpdate(s *discordgo.Session, e *discordgo.GuildRoleUpdate) {
	if e.GuildRole == nil || e.Role == nil || e.BeforeUpdate == nil {
		return
	}
	old := e.BeforeUpdate
	var lines changeLines
	lines.add("Name", old.Name, e.Role.Name)
	lines.add("Color", roleColor(old.Color), roleColor(e.Role.Color))
	lines.add("Shown separately", old.Hoist, e.Role.Hoist)
	lines.add("Anyone can ping it", old.Mentionable, e.Role.Mentionable)
	if given := permissionBitList(e.Role.Permissions &^ old.Permissions); len(given) > 0 {
		lines = append(lines, "**Permissions given:** "+strings.Join(given, ", "))
	}
	if taken := permissionBitList(old.Permissions &^ e.Role.Permissions); len(taken) > 0 {
		lines = append(lines, "**Permissions taken away:** "+strings.Join(taken, ", "))
	}
	if len(lines) == 0 {
		return // only its position moved
	}
	logRoleEvent(s, e.GuildID, e.Role.ID, "role_update", "🛠️ Role changed", colorNotice,
		append([]string{roleMention(e.Role.ID)}, lines...), discordgo.AuditLogActionRoleUpdate)
}

// ============================================================================
// VOICE
// ============================================================================

func logVoiceState(s *discordgo.Session, e *discordgo.VoiceStateUpdate) {
	if e.VoiceState == nil || e.Member == nil || e.Member.User == nil {
		return
	}
	g, u := serverSettings(e.GuildID), e.Member.User
	if g == nil || skipsBot(g, u) || ignoresMember(g, u.ID, e.Member.Roles) {
		return
	}
	was := ""
	if e.BeforeUpdate != nil {
		was = e.BeforeUpdate.ChannelID
	}
	place := e.ChannelID
	if place == "" {
		place = was
	}
	if place == "" || ignoresChannel(s, g, stateChannel(s, place)) {
		return
	}
	post := func(event, title, text string, color int) {
		postLog(s, e.GuildID, event, logEntry(title, logWho(u)+" "+text, color, u, "User ID: "+u.ID))
	}
	switch {
	case was == e.ChannelID:
	case was == "":
		post("voice_join", "🔊 Joined voice", "joined "+inChannel(e.ChannelID), colorOpened)
	case e.ChannelID == "":
		post("voice_leave", "🔇 Left voice", "left "+inChannel(was), colorClosed)
	default:
		post("voice_move", "🔀 Moved voice channels", "moved from "+inChannel(was)+" to "+inChannel(e.ChannelID), colorChanged)
	}
	if e.BeforeUpdate == nil {
		return
	}
	changes := []string{}
	for _, c := range []struct {
		was, now bool
		on, off  string
	}{{e.BeforeUpdate.Mute, e.Mute, "server muted", "server unmuted"}, {e.BeforeUpdate.Deaf, e.Deaf, "server deafened", "server undeafened"}} {
		if c.now && !c.was {
			changes = append(changes, c.on)
		} else if c.was && !c.now {
			changes = append(changes, c.off)
		}
	}
	if len(changes) > 0 {
		post("voice_mute", "🎙️ Voice changed", "was "+strings.Join(changes, " and "), colorPunish)
	}
}

// ============================================================================
// THE SERVER ITSELF
// ============================================================================

// discordgo doesn't say what a server or its emojis looked like before a change, so the
// bot keeps its own copy of the parts that are logged.
type guildLook struct {
	Name, Description, OwnerID, AfkChannelID, SystemChannelID, Icon, Banner string
	Verification                                                            discordgo.VerificationLevel
	Filter                                                                  discordgo.ExplicitContentFilterLevel
}

var (
	guildLooksMu sync.Mutex
	guildLooks   = map[string]guildLook{}
	guildEmojis  = map[string][]discordgo.Emoji{}
)

func lookOf(g *discordgo.Guild) guildLook {
	return guildLook{Name: g.Name, Description: g.Description, OwnerID: g.OwnerID, AfkChannelID: g.AfkChannelID, SystemChannelID: g.SystemChannelID,
		Icon: g.Icon, Banner: g.Banner, Verification: g.VerificationLevel, Filter: g.ExplicitContentFilter}
}

func copyEmojis(list []*discordgo.Emoji) []discordgo.Emoji {
	out := make([]discordgo.Emoji, len(list))
	for n, e := range list {
		out[n] = *e
	}
	return out
}

func logGuildSeen(s *discordgo.Session, e *discordgo.GuildCreate) {
	if e.Guild == nil || e.Unavailable {
		return
	}
	guildLooksMu.Lock()
	guildLooks[e.ID] = lookOf(e.Guild)
	guildEmojis[e.ID] = copyEmojis(e.Emojis)
	guildLooksMu.Unlock()
	loadMembersForLogs(s, e.ID)
}

// Without the member list, the bot can't say what a nickname or someone's roles were
// before a change. Discord sends it only when asked, so the bot asks for servers that
// have logs, one at a time and at most once a minute for each.
var (
	memberListMu    sync.Mutex
	memberListAsked = map[string]time.Time{}
)

func loadMembersForLogs(s *discordgo.Session, guildID string) {
	if !memberEventsEnabled() {
		return
	}
	if g := serverSettings(guildID); g == nil || len(g.logChannels()) == 0 {
		return
	}
	memberListMu.Lock()
	defer memberListMu.Unlock()
	if time.Since(memberListAsked[guildID]) < time.Minute {
		return
	}
	memberListAsked[guildID] = time.Now()
	if err := s.RequestGuildMembers(guildID, "", 0, "", false); err != nil {
		appLogger.Warnf("Could not ask for the members of %s: %v", guildID, err)
		return
	}
	time.Sleep(600 * time.Millisecond) // Discord allows 120 gateway messages a minute
}

var verificationNames = []string{"none", "low", "medium", "high", "very high"}
var filterNames = []string{"off", "members without roles", "all members"}

func nameAt(names []string, n int) string {
	if n >= 0 && n < len(names) {
		return names[n]
	}
	return fmt.Sprint(n)
}

func mentionOr(prefix, id string) string {
	if id == "" {
		return ""
	}
	return "<" + prefix + id + ">"
}

func guildChanges(old, now guildLook) []string {
	var lines changeLines
	lines.add("Name", old.Name, now.Name)
	lines.add("Description", old.Description, now.Description)
	lines.add("Owner", mentionOr("@", old.OwnerID), mentionOr("@", now.OwnerID))
	lines.add("Verification level", nameAt(verificationNames, int(old.Verification)), nameAt(verificationNames, int(now.Verification)))
	lines.add("Content filter", nameAt(filterNames, int(old.Filter)), nameAt(filterNames, int(now.Filter)))
	lines.add("AFK channel", mentionOr("#", old.AfkChannelID), mentionOr("#", now.AfkChannelID))
	lines.add("System messages channel", mentionOr("#", old.SystemChannelID), mentionOr("#", now.SystemChannelID))
	if old.Icon != now.Icon {
		lines = append(lines, "**Icon** changed")
	}
	if old.Banner != now.Banner {
		lines = append(lines, "**Banner** changed")
	}
	return lines
}

func logGuildUpdate(s *discordgo.Session, e *discordgo.GuildUpdate) {
	if e.Guild == nil {
		return
	}
	now := lookOf(e.Guild)
	guildLooksMu.Lock()
	old, known := guildLooks[e.ID]
	guildLooks[e.ID] = now
	guildLooksMu.Unlock()
	lines := guildChanges(old, now)
	g := serverSettings(e.ID)
	if !known || len(lines) == 0 || logTarget(s, g, "server_update") == "" {
		return
	}
	by, reason := auditDoer(s, e.ID, "", discordgo.AuditLogActionGuildUpdate)
	if skipsBot(g, by) {
		return
	}
	embed := logEntry("🏠 Server changed", strings.Join(addDoer(lines, by, reason), "\n"), colorNotice, nil, "Server ID: "+e.ID)
	if e.Icon != "" {
		embed.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: e.IconURL("128")}
	}
	postLog(s, e.ID, "server_update", embed)
}

func emojiChanges(old, now []discordgo.Emoji) []string {
	was := map[string]discordgo.Emoji{}
	for _, e := range old {
		was[e.ID] = e
	}
	lines, is := []string{}, map[string]bool{}
	for _, e := range now {
		is[e.ID] = true
		if before, ok := was[e.ID]; !ok {
			lines = append(lines, fmt.Sprintf("➕ %s `:%s:`", e.MessageFormat(), e.Name))
		} else if before.Name != e.Name {
			lines = append(lines, fmt.Sprintf("✏️ %s `:%s:` → `:%s:`", e.MessageFormat(), before.Name, e.Name))
		}
	}
	for _, e := range old {
		if !is[e.ID] {
			lines = append(lines, fmt.Sprintf("➖ `:%s:`", e.Name))
		}
	}
	return lines
}

func logEmojisUpdate(s *discordgo.Session, e *discordgo.GuildEmojisUpdate) {
	now := copyEmojis(e.Emojis)
	guildLooksMu.Lock()
	old, known := guildEmojis[e.GuildID]
	guildEmojis[e.GuildID] = now
	guildLooksMu.Unlock()
	if lines := emojiChanges(old, now); known && len(lines) > 0 {
		postLog(s, e.GuildID, "emoji_update", logEntry("😀 Emojis changed", strings.Join(lines, "\n"), colorChanged, nil, ""))
	}
}

// ============================================================================
// INVITES
// ============================================================================

func logInviteCreate(s *discordgo.Session, e *discordgo.InviteCreate) {
	if e.Invite == nil {
		return
	}
	g := serverSettings(e.GuildID)
	if g == nil || ignoresChannel(s, g, stateChannel(s, e.ChannelID)) {
		return
	}
	if u := e.Inviter; u != nil {
		roles := []string{}
		if m, err := s.State.Member(e.GuildID, u.ID); err == nil {
			roles = m.Roles
		}
		if skipsBot(g, u) || ignoresMember(g, u.ID, roles) {
			return
		}
	}
	uses, lasts := "no limit", "for ever"
	if e.MaxUses > 0 {
		uses = fmt.Sprint(e.MaxUses)
	}
	if e.MaxAge > 0 {
		from := e.CreatedAt
		if from.IsZero() {
			from = time.Now()
		}
		lasts = fmt.Sprintf("until <t:%d:f>", from.Add(time.Duration(e.MaxAge)*time.Second).Unix())
	}
	postLog(s, e.GuildID, "invite_create", logEntry("✉️ Invite created", fmt.Sprintf("**Code:** `%s`\n**For:** %s\n**By:** %s\n**Uses:** %s · **Lasts:** %s",
		e.Code, inChannel(e.ChannelID), logWho(e.Inviter), uses, lasts), colorOpened, e.Inviter, ""))
}

func logInviteDelete(s *discordgo.Session, e *discordgo.InviteDelete) {
	g := serverSettings(e.GuildID)
	if g == nil || ignoresChannel(s, g, stateChannel(s, e.ChannelID)) {
		return
	}
	postLog(s, e.GuildID, "invite_delete", logEntry("✉️ Invite deleted", fmt.Sprintf("**Code:** `%s`\n**For:** %s", e.Code, inChannel(e.ChannelID)), colorClosed, nil, ""))
}
