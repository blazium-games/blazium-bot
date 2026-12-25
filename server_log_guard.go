package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Log protection: logs can't be made to disappear, even by admins.
//
// Every log entry the bot posts is saved (table bot_log_posts, kept for logKeepDays).
// When someone deletes one, the bot posts it again and pings the admins in that log
// channel. When someone deletes a whole log channel, the bot makes it again (same name,
// place and permissions), uploads the saved entries as a file, and pings the admins there.
// Switching protection off, or stopping logging in a channel, is announced the same way,
// so it can't be done quietly.
//
// The bot can't stop an admin from deleting things (Discord doesn't allow that); it puts
// them back and tells the other admins.

const (
	logKeepDays      = 90          // saved entries older than this are forgotten
	putBackOneByOne  = 25          // more deleted at once than this come back as one file
	logAlertGap      = time.Minute // at most one ping per log channel in this time (a purge pings once)
	maxLogAdminPings = 20          // admins pinged by name when no alert role is chosen
	insteadOfDelete  = "To stop logging somewhere, use `/logs channel` or `/logs off` instead of deleting."
)

// logPost is a log entry the bot posted.
type logPost struct {
	MessageID string
	GuildID   string
	ChannelID string
	Event     string
	Embed     string // the entry as Discord's JSON
	PostedAt  time.Time
}

var (
	logAlertMu   sync.Mutex
	lastLogAlert = map[string]time.Time{} // log channel -> when the admins were last pinged there
	lastLogPrune time.Time
)

// rememberLogPost saves a posted entry so it can be put back.
func rememberLogPost(guildID, channelID, event string, embed *discordgo.MessageEmbed, msg *discordgo.Message) {
	if servers == nil || msg == nil {
		return
	}
	data, err := json.Marshal(embed)
	if err == nil {
		err = servers.AddLogPost(&logPost{MessageID: msg.ID, GuildID: guildID, ChannelID: channelID, Event: event, Embed: string(data), PostedAt: time.Now()})
	}
	if err != nil {
		appLogger.Warnf("Could not save a log entry in %s: %v", guildID, err)
	}
	rememberLogFiles(guildID, channelID, msg)

	logAlertMu.Lock()
	due := time.Since(lastLogPrune) > time.Hour
	if due {
		lastLogPrune = time.Now()
	}
	logAlertMu.Unlock()
	if due {
		if err := servers.PruneLogPosts(time.Now().AddDate(0, 0, -logKeepDays)); err != nil {
			appLogger.Warnf("Could not forget old log entries: %v", err)
		}
	}
}

// rememberLogFiles keeps the links to an entry's files, so they can be put back with it.
func rememberLogFiles(guildID, channelID string, msg *discordgo.Message) {
	if len(msg.Attachments) > 0 {
		recentMessages.put(&cachedMessage{ID: msg.ID, GuildID: guildID, ChannelID: channelID, Files: msg.Attachments, At: time.Now()})
	}
}

// ============================================================================
// TELLING THE ADMINS
// ============================================================================

// logAlertPings are the mentions for an alert: the chosen role, or else the owner and
// every admin the bot knows of (people, not bots).
func logAlertPings(s *discordgo.Session, g *guildSettings) (string, *discordgo.MessageAllowedMentions) {
	facts, err := loadRoleFacts(s, g.GuildID)
	if err != nil {
		return "", &discordgo.MessageAllowedMentions{}
	}
	if role := g.Logs.AlertRole; role != "" && facts.Roles[role] != nil {
		return roleMention(role), &discordgo.MessageAllowedMentions{Roles: []string{role}}
	}
	ids := []string{facts.OwnerID}
	if guild, err := s.State.Guild(g.GuildID); err == nil {
		s.State.RLock()
		for _, m := range guild.Members {
			if len(ids) < maxLogAdminPings && m.User != nil && !m.User.Bot && m.User.ID != facts.OwnerID &&
				guildPermissions(g.GuildID, m.Roles, facts.Roles)&discordgo.PermissionAdministrator != 0 {
				ids = append(ids, m.User.ID)
			}
		}
		s.State.RUnlock()
	}
	return "<@" + strings.Join(ids, "> <@") + ">", &discordgo.MessageAllowedMentions{Users: ids}
}

// tellLogAdmins pings the admins in a log channel.
func tellLogAdmins(s *discordgo.Session, g *guildSettings, channelID, text string, files ...*discordgo.File) {
	logAlertMu.Lock()
	lastLogAlert[channelID] = time.Now()
	logAlertMu.Unlock()
	mentions, allowed := logAlertPings(s, g)
	_, err := s.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Content: shorten(strings.TrimSpace("🚨 "+mentions)+"\n"+text, 2000), Files: files, AllowedMentions: allowed,
	})
	if err != nil {
		appLogger.Warnf("Could not alert the admins in %s: %v", g.GuildID, err)
	}
}

func alertedRecently(channelID string) bool {
	logAlertMu.Lock()
	defer logAlertMu.Unlock()
	return time.Since(lastLogAlert[channelID]) < logAlertGap
}

// announceLogChange tells the admins in each of these log channels about a change of
// settings, when protection is on.
func announceLogChange(s *discordgo.Session, g *guildSettings, channelIDs []string, text string) {
	if g.Logs.Unprotected {
		return
	}
	for _, id := range channelIDs {
		if stateChannel(s, id) != nil {
			tellLogAdmins(s, g, id, text)
		}
	}
}

func deleterName(u *discordgo.User) string {
	if u == nil {
		return "Someone (I couldn't tell who)"
	}
	return logWho(u)
}

// ============================================================================
// PUTTING LOGS BACK
// ============================================================================

// guardLogEntries: messages were deleted from a log channel. Put the log entries among
// them back and ping the admins. cached holds what the bot remembers of their files.
func guardLogEntries(s *discordgo.Session, g *guildSettings, channelID string, messageIDs []string, cached map[string]*cachedMessage) {
	if g.Logs.Unprotected {
		return
	}
	posts, err := servers.LogPosts(channelID, messageIDs)
	if err != nil {
		appLogger.Warnf("Could not look up deleted log entries in %s: %v", g.GuildID, err)
		return
	}
	if len(posts) == 0 {
		return // not log entries (staff talking in the log channel, say)
	}
	var by *discordgo.User
	if len(messageIDs) > 1 {
		by, _ = auditDoer(s, g.GuildID, channelID, discordgo.AuditLogActionMessageBulkDelete)
	} else {
		by = messageDeleter(s, g.GuildID, channelID, s.State.User.ID)
	}
	put := 0
	if len(posts) > putBackOneByOne {
		_, err := s.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
			Content: fmt.Sprintf("📜 %d deleted log entries, put back as a file:", len(posts)),
			Files:   []*discordgo.File{logPostsFile(posts, "put-back-logs.txt")},
		})
		if err == nil {
			put = len(posts)
		} else {
			appLogger.Warnf("Could not put log entries back in %s: %v", g.GuildID, err)
		}
	} else {
		for _, p := range posts {
			if err := putLogBack(s, p, cached[p.MessageID]); err != nil {
				appLogger.Warnf("Could not put a log entry back in %s: %v", g.GuildID, err)
				continue
			}
			put++
		}
	}
	if alertedRecently(channelID) {
		return
	}
	things := "a log entry"
	if len(posts) > 1 {
		things = fmt.Sprintf("%d log entries", len(posts))
	}
	result := "I've put back everything they deleted."
	if put < len(posts) {
		result = fmt.Sprintf("I could only put back %d of them.", put)
	}
	tellLogAdmins(s, g, channelID, fmt.Sprintf("**Someone tried to delete the logs.** %s deleted %s in <#%s>. %s\n%s",
		deleterName(by), things, channelID, result, insteadOfDelete))
}

func putLogBack(s *discordgo.Session, p logPost, cached *cachedMessage) error {
	var embed discordgo.MessageEmbed
	if err := json.Unmarshal([]byte(p.Embed), &embed); err != nil {
		return err
	}
	note := "Put back after someone deleted it"
	if embed.Footer != nil && embed.Footer.Text != "" {
		note = embed.Footer.Text + " · " + note
	}
	embed.Footer = &discordgo.MessageEmbedFooter{Text: note}
	send := &discordgo.MessageSend{Embeds: []*discordgo.MessageEmbed{&embed}, AllowedMentions: &discordgo.MessageAllowedMentions{}}
	if cached != nil {
		send.Files = copyFiles(s, cached.Files)
	}
	msg, err := s.ChannelMessageSendComplex(p.ChannelID, send)
	if err != nil {
		return err
	}
	rememberLogFiles(p.GuildID, p.ChannelID, msg)
	// The saved entry stays as it first was, so putting it back twice doesn't add the note twice.
	return servers.MoveLogPost(p.MessageID, msg.ID)
}

// logPostsText is saved entries as plain text, oldest first.
func logPostsText(posts []logPost) string {
	blocks := []string{}
	indent := func(text string) string { return strings.ReplaceAll(text, "\n", "\n  ") }
	for _, p := range posts {
		var e discordgo.MessageEmbed
		if json.Unmarshal([]byte(p.Embed), &e) != nil {
			continue
		}
		lines := []string{fmt.Sprintf("[%s UTC] %s", p.PostedAt.UTC().Format("2006-01-02 15:04"), e.Title)}
		if e.Author != nil {
			lines = append(lines, "  "+e.Author.Name)
		}
		if e.Description != "" {
			lines = append(lines, "  "+indent(e.Description))
		}
		for _, f := range e.Fields {
			lines = append(lines, "  "+f.Name+": "+indent(f.Value))
		}
		if e.Footer != nil {
			lines = append(lines, "  ("+e.Footer.Text+")")
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	return strings.Join(blocks, "\n\n")
}

func logPostsFile(posts []logPost, name string) *discordgo.File {
	text := logPostsText(posts)
	if len(text) > maxLogFileBytes { // keep the newest
		text = "(older entries left out)\n" + strings.ToValidUTF8(text[len(text)-maxLogFileBytes+100:], "")
	}
	return &discordgo.File{Name: name, ContentType: "text/plain; charset=utf-8", Reader: strings.NewReader(text)}
}

// guardLogChannel: a log channel was deleted. Make it again with the saved entries, and
// ping the admins there.
func guardLogChannel(s *discordgo.Session, g *guildSettings, ch *discordgo.Channel) {
	by, _ := auditDoer(s, g.GuildID, ch.ID, discordgo.AuditLogActionChannelDelete)
	made, err := (*discordgo.Channel)(nil), error(nil)
	if !g.Logs.Unprotected {
		if made, err = remakeLogChannel(s, ch); err != nil {
			appLogger.Warnf("Could not make a deleted log channel again in %s: %v", g.GuildID, err)
		}
	}
	newID := ""
	if made != nil {
		newID = made.ID
	}
	g, err = editServerSettings(g.GuildID, func(g *guildSettings) error { g.replaceLogChannel(ch.ID, newID); return nil })
	if err != nil {
		appLogger.Errorf("Could not save the log channels: %v", err)
		return
	}
	if g.Logs.Unprotected {
		return
	}
	if made == nil {
		if rest := g.logChannels(); len(rest) > 0 {
			announceLogChange(s, g, rest[:1], fmt.Sprintf("**Someone deleted a log channel.** %s deleted #%s. I couldn't make it again: "+
				"I need Manage Channels, and every permission that channel gave out.", deleterName(by), ch.Name))
		}
		return
	}
	saved, files := "I had no entries saved for it.", []*discordgo.File{}
	if err := servers.MoveLogPosts(ch.ID, made.ID); err != nil {
		appLogger.Warnf("Could not move saved log entries: %v", err)
	}
	if posts, err := servers.LogPosts(made.ID, nil); err != nil {
		appLogger.Warnf("Could not read saved log entries: %v", err)
	} else if len(posts) > 0 {
		saved = fmt.Sprintf("The %s I had saved (from the last %d days) are in the file.", entriesCount(len(posts)), logKeepDays)
		files = append(files, logPostsFile(posts, "saved-logs.txt"))
	}
	tellLogAdmins(s, g, made.ID, fmt.Sprintf("**Someone tried to delete the logs.** %s deleted this log channel. I've made it again. %s\n%s",
		deleterName(by), saved, insteadOfDelete), files...)
}

func entriesCount(n int) string {
	if n == 1 {
		return "1 entry"
	}
	return fmt.Sprintf("%d entries", n)
}

// remakeLogChannel makes a deleted log channel again. It fails rather than make one that
// more people can see.
func remakeLogChannel(s *discordgo.Session, ch *discordgo.Channel) (*discordgo.Channel, error) {
	if !botCan(s, ch.GuildID, discordgo.PermissionManageChannels) {
		return nil, errors.New("the bot doesn't have Manage Channels")
	}
	data := discordgo.GuildChannelCreateData{
		Name: ch.Name, Type: ch.Type, Topic: ch.Topic, Position: ch.Position, NSFW: ch.NSFW, PermissionOverwrites: ch.PermissionOverwrites,
	}
	if stateChannel(s, ch.ParentID) != nil { // its category may have been deleted too
		data.ParentID = ch.ParentID
	}
	made, err := s.GuildChannelCreateComplex(ch.GuildID, data, discordgo.WithAuditLogReason("A log channel was deleted, so the bot put it back"))
	if err != nil {
		return nil, err
	}
	// Known at once, so logs posted before Discord's own event arrives aren't lost.
	if made.GuildID == "" {
		made.GuildID = ch.GuildID
	}
	if stateChannel(s, made.ID) == nil {
		if err := s.State.ChannelAdd(made); err != nil {
			appLogger.Debugf("Could not remember the new log channel: %v", err)
		}
	}
	return made, nil
}

// ============================================================================
// THE SETTING
// ============================================================================

// setLogProtection switches protection on or off (nil leaves it) and chooses who is pinged.
func setLogProtection(s *discordgo.Session, guildID string, by *discordgo.User, on *bool, role *discordgo.Role, pingAdmins bool) (string, error) {
	if role != nil && role.ID == guildID {
		return "", userErrorf("Pick a role to ping (not @everyone).")
	}
	before, err := servers.Settings(guildID)
	if err != nil {
		return "", err
	}
	if on != nil && !*on { // tell the admins before it goes quiet
		announceLogChange(s, before, before.logChannels(), fmt.Sprintf("⚠️ %s switched off log protection. Deleted logs won't be put back any more.", logWho(by)))
	}
	_, err = editServerSettings(guildID, func(g *guildSettings) error {
		if on != nil {
			g.Logs.Unprotected = !*on
		}
		if role != nil {
			g.Logs.AlertRole = role.ID
		} else if pingAdmins {
			g.Logs.AlertRole = ""
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	said := []string{}
	if role != nil {
		said = append(said, fmt.Sprintf("Alerts ping %s now.", roleMention(role.ID)))
		if !role.Mentionable && !botCan(s, guildID, discordgo.PermissionMentionEveryone) {
			said = append(said, "I can't ping it yet: make the role mentionable, or give me Mention Everyone.")
		}
	} else if pingAdmins {
		said = append(said, "Alerts ping every admin now.")
	}
	if on != nil && *on {
		said = append(said, "Log protection is on: deleted logs are put back and the admins are pinged.")
	} else if on != nil {
		said = append(said, "Log protection is off: deleted logs stay deleted.")
	}
	return strings.Join(said, " "), nil
}
