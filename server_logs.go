package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Server logs: what happens in the server, posted in staff-only log channels.
//
//	/logs channel   send one kind of log (or everything) to a channel, or stop it
//	/logs event     switch one event off, or on again
//	/logs ignore    leave a channel or category, a role or a member out (run again to undo)
//	/logs bots      log what bots do too (off to start)
//	/logs private   log messages in private channels too (off to start)
//	/logs protect   put deleted logs back and ping the admins (on to start; server_log_guard.go)
//	/logs show      where everything goes
//	/logs off       stop all logging
//
// Private stays private: logs are only posted in a channel @everyone can't see (checked
// when it is chosen and again before every post), messages in channels @everyone can't see
// are logged only once staff switch that on, and the log channels are never logged
// themselves. Who did something comes from the audit log, when the bot may read it.
// The gateway events are in server_log_handlers.go.

// logSettings is the part of a server's settings that /logs changes. The channels of the
// messages, members and moderation kinds are guildSettings' own fields, which came first.
type logSettings struct {
	Channels        map[string]string `json:"channels,omitempty"` // other kinds, and "all"
	Off             []string          `json:"off,omitempty"`      // event keys switched off
	IgnoredChannels []string          `json:"ignored_channels,omitempty"`
	IgnoredRoles    []string          `json:"ignored_roles,omitempty"`
	IgnoredUsers    []string          `json:"ignored_users,omitempty"`
	Bots            bool              `json:"bots,omitempty"`
	Private         bool              `json:"private,omitempty"`
	Unprotected     bool              `json:"unprotected,omitempty"` // deleted logs stay deleted
	AlertRole       string            `json:"alert_role,omitempty"`  // pinged when logs are deleted; "" is every admin
}

func (l logSettings) copy() logSettings {
	c := l
	c.Channels = map[string]string{}
	for k, v := range l.Channels {
		c.Channels[k] = v
	}
	c.Off = append([]string(nil), l.Off...)
	c.IgnoredChannels = append([]string(nil), l.IgnoredChannels...)
	c.IgnoredRoles = append([]string(nil), l.IgnoredRoles...)
	c.IgnoredUsers = append([]string(nil), l.IgnoredUsers...)
	return c
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ownLogChannel is the channel chosen for exactly this kind (or logAll), or "".
func (g *guildSettings) ownLogChannel(kind string) string {
	switch kind {
	case logMessages:
		return g.MessageLogChannel
	case logMembers:
		return g.MemberLogChannel
	case logModeration:
		return g.ModLogChannel
	}
	return g.Logs.Channels[kind]
}

func (g *guildSettings) setLogChannel(kind, channelID string) {
	switch kind {
	case logMessages:
		g.MessageLogChannel = channelID
	case logMembers:
		g.MemberLogChannel = channelID
	case logModeration:
		g.ModLogChannel = channelID
	default:
		if channelID == "" {
			delete(g.Logs.Channels, kind)
			return
		}
		if g.Logs.Channels == nil {
			g.Logs.Channels = map[string]string{}
		}
		g.Logs.Channels[kind] = channelID
	}
}

// logChannel is where a kind of log goes: its own channel, or the one for everything.
func (g *guildSettings) logChannel(kind string) string {
	if own := g.ownLogChannel(kind); own != "" {
		return own
	}
	return g.Logs.Channels[logAll]
}

// logChannelKeys are every kind plus logAll.
func logChannelKeys() []string {
	keys := []string{logAll}
	for _, k := range logKinds {
		keys = append(keys, k.Key)
	}
	return keys
}

// logChannels are all the log channels, each once.
func (g *guildSettings) logChannels() []string {
	out := []string{}
	for _, key := range logChannelKeys() {
		if id := g.ownLogChannel(key); id != "" && !containsString(out, id) {
			out = append(out, id)
		}
	}
	return out
}

func (g *guildSettings) isLogChannel(channelID string) bool {
	return containsString(g.logChannels(), channelID)
}

// replaceLogChannel points every kind that used one channel at another ("" stops them).
func (g *guildSettings) replaceLogChannel(from, to string) {
	for _, key := range logChannelKeys() {
		if g.ownLogChannel(key) == from {
			g.setLogChannel(key, to)
		}
	}
}

// settingsEditMu keeps two changes made at the same moment (two log channels deleted
// together, say) from overwriting each other.
var settingsEditMu sync.Mutex

// editServerSettings reads a server's settings afresh, changes them and saves them.
func editServerSettings(guildID string, change func(g *guildSettings) error) (*guildSettings, error) {
	settingsEditMu.Lock()
	defer settingsEditMu.Unlock()
	g, err := servers.Settings(guildID)
	if err != nil {
		return nil, err
	}
	if err := change(g); err != nil {
		return nil, err
	}
	return g, saveServerSettings(g)
}

// ============================================================================
// WHETHER TO LOG
// ============================================================================

// eventsFineInPublic only say what everyone in the server can see anyway, so a member log
// that was set up in a public channel keeps working.
var eventsFineInPublic = map[string]bool{"member_join": true, "member_leave": true}

// logTarget is where an event is logged in a server, or "" when it isn't.
func logTarget(s *discordgo.Session, g *guildSettings, event string) string {
	e, ok := findLogEvent(event)
	if g == nil || !ok || containsString(g.Logs.Off, event) {
		return ""
	}
	channelID := g.logChannel(e.Kind)
	if stateChannel(s, channelID) == nil {
		return "" // not set, or deleted while the bot was away
	}
	if !eventsFineInPublic[event] && everyoneCanSee(s, g.GuildID, channelID) {
		appLogger.Debugf("Not logging %s in %s: everyone can see the log channel %s", event, g.GuildID, channelID)
		return ""
	}
	return channelID
}

// stateChannel is a channel or thread the bot knows of, or nil.
func stateChannel(s *discordgo.Session, id string) *discordgo.Channel {
	if id == "" {
		return nil
	}
	ch, err := s.State.Channel(id)
	if err != nil {
		return nil
	}
	return ch
}

// ignoresChannel: an ignored channel (itself, the channel a thread is in, or either's
// category), or a log channel.
func ignoresChannel(s *discordgo.Session, g *guildSettings, ch *discordgo.Channel) bool {
	if ch == nil {
		return false
	}
	places := []string{ch.ID, ch.ParentID}
	if ch.IsThread() {
		if parent := stateChannel(s, ch.ParentID); parent != nil {
			places = append(places, parent.ParentID)
		}
	}
	for _, id := range places {
		if id != "" && (containsString(g.Logs.IgnoredChannels, id) || g.isLogChannel(id)) {
			return true
		}
	}
	return false
}

// ignoresMember: an ignored member, or one with an ignored role.
func ignoresMember(g *guildSettings, userID string, roles []string) bool {
	if containsString(g.Logs.IgnoredUsers, userID) {
		return true
	}
	for _, r := range roles {
		if containsString(g.Logs.IgnoredRoles, r) {
			return true
		}
	}
	return false
}

// skipsMessagesIn: messages in this channel aren't logged. A channel the bot doesn't know
// can't be checked, so it is left out.
func skipsMessagesIn(s *discordgo.Session, g *guildSettings, channelID string) bool {
	ch := stateChannel(s, channelID)
	if ch == nil || ignoresChannel(s, g, ch) {
		return true
	}
	return !g.Logs.Private && !everyoneCanSee(s, g.GuildID, channelID)
}

// skipsBot: a bot did it, and staff don't log what bots do.
func skipsBot(g *guildSettings, u *discordgo.User) bool {
	return u != nil && u.Bot && !g.Logs.Bots
}

// ============================================================================
// WHO DID IT
// ============================================================================

const auditWindow = 20 * time.Second // an audit log entry older than this is about something else

// auditDelay is the wait before reading the audit log, so the entry for what just happened
// is there. Tests set it to 0.
var auditDelay = time.Second

func botCan(s *discordgo.Session, guildID string, perm int64) bool {
	facts, err := loadRoleFacts(s, guildID)
	return err == nil && facts.BotPermissions&(perm|discordgo.PermissionAdministrator) != 0
}

func botCanIn(s *discordgo.Session, channelID string, perm int64) bool {
	perms, err := s.UserChannelPermissions(s.State.User.ID, channelID)
	return err == nil && (perms&perm == perm || perms&discordgo.PermissionAdministrator != 0)
}

// readAuditLog calls check with each recent entry, newest first, until it returns true.
// It does nothing when the bot can't read the audit log. action 0 is every action.
func readAuditLog(s *discordgo.Session, guildID string, action discordgo.AuditLogAction, check func(e *discordgo.AuditLogEntry, age time.Duration, by *discordgo.User) bool) {
	time.Sleep(auditDelay)
	if !botCan(s, guildID, discordgo.PermissionViewAuditLogs) {
		return
	}
	audit, err := s.GuildAuditLog(guildID, "", "", int(action), 15)
	if err != nil {
		appLogger.Debugf("Could not read the audit log in %s: %v", guildID, err)
		return
	}
	users := map[string]*discordgo.User{}
	for _, u := range audit.Users {
		users[u.ID] = u
	}
	for _, e := range audit.AuditLogEntries {
		by := users[e.UserID]
		if by == nil {
			by = &discordgo.User{ID: e.UserID}
		}
		if check(e, time.Since(accountCreated(e.ID)), by) {
			return
		}
	}
}

// auditDoer is who just did one of these actions to the target ("" is any), and their
// reason. nil when the bot can't tell.
func auditDoer(s *discordgo.Session, guildID, targetID string, actions ...discordgo.AuditLogAction) (by *discordgo.User, reason string) {
	filter := discordgo.AuditLogAction(0)
	if len(actions) == 1 {
		filter = actions[0]
	}
	readAuditLog(s, guildID, filter, func(e *discordgo.AuditLogEntry, age time.Duration, u *discordgo.User) bool {
		if age > auditWindow {
			return true // older than what just happened, and so are the rest
		}
		if targetID != "" && e.TargetID != targetID {
			return false
		}
		for _, a := range actions {
			if e.ActionType != nil && *e.ActionType == a {
				by, reason = u, e.Reason
				return true
			}
		}
		return false
	})
	return by, reason
}

// deleteCounts remembers how many deletes each audit log entry had. Discord adds repeat
// deletes to the same entry (its count goes up), so an entry is about what just happened
// when it is new or its count went up since the bot last looked.
var (
	deleteCountsMu sync.Mutex
	deleteCounts   = map[string]string{}
)

// messageDeleter is who deleted a message by authorID in channelID, or nil when the bot
// can't tell. Members deleting their own messages aren't in the audit log.
func messageDeleter(s *discordgo.Session, guildID, channelID, authorID string) (by *discordgo.User) {
	readAuditLog(s, guildID, discordgo.AuditLogActionMessageDelete, func(e *discordgo.AuditLogEntry, age time.Duration, u *discordgo.User) bool {
		if e.TargetID != authorID || e.Options == nil || e.Options.ChannelID != channelID {
			return false
		}
		deleteCountsMu.Lock()
		if len(deleteCounts) > 5000 {
			deleteCounts = map[string]string{}
		}
		before, seen := deleteCounts[e.ID]
		deleteCounts[e.ID] = e.Options.Count
		deleteCountsMu.Unlock()
		if (!seen && age < auditWindow) || (seen && before != e.Options.Count) {
			by = u
			return true
		}
		return false
	})
	return by
}

// Moderation done with the bot's own commands is already logged as a case, so the same
// ban or kick arriving from Discord isn't logged a second time.
var (
	recentCasesMu sync.Mutex
	recentCases   = map[string]time.Time{}
)

func noteCase(c *modCase) {
	recentCasesMu.Lock()
	defer recentCasesMu.Unlock()
	for k, at := range recentCases {
		if time.Since(at) > time.Minute {
			delete(recentCases, k)
		}
	}
	recentCases[c.GuildID+c.Action+c.UserID] = time.Now()
}

func hasRecentCase(guildID, userID string, actions ...string) bool {
	recentCasesMu.Lock()
	defer recentCasesMu.Unlock()
	for _, a := range actions {
		if at, ok := recentCases[guildID+a+userID]; ok && time.Since(at) < 30*time.Second {
			return true
		}
	}
	return false
}

// ============================================================================
// POSTING
// ============================================================================

func logWho(u *discordgo.User) string {
	switch {
	case u == nil:
		return "someone"
	case u.Username == "":
		return "<@" + u.ID + ">"
	}
	return fmt.Sprintf("<@%s> (%s)", u.ID, u.Username)
}

func logEntry(title, text string, color int, user *discordgo.User, footer string) *discordgo.MessageEmbed {
	embed := &discordgo.MessageEmbed{Title: title, Description: shorten(text, 4000), Color: color, Timestamp: time.Now().Format(time.RFC3339)}
	if user != nil && user.Username != "" {
		embed.Author = &discordgo.MessageEmbedAuthor{Name: user.Username, IconURL: user.AvatarURL("64")}
	}
	if footer != "" {
		embed.Footer = &discordgo.MessageEmbedFooter{Text: footer}
	}
	return embed
}

// postLog posts an entry where this event goes, if anywhere.
func postLog(s *discordgo.Session, guildID, event string, embed *discordgo.MessageEmbed, files ...*discordgo.File) {
	if channelID := logTarget(s, serverSettings(guildID), event); channelID != "" {
		sendLogEntry(s, guildID, channelID, event, embed, files)
	}
}

// sendLogEntry posts an entry in a log channel and remembers it, so it can be put back.
func sendLogEntry(s *discordgo.Session, guildID, channelID, event string, embed *discordgo.MessageEmbed, files []*discordgo.File) {
	if len(files) > 0 && !botCanIn(s, channelID, discordgo.PermissionAttachFiles) {
		files = nil
	}
	msg, err := s.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Embeds: []*discordgo.MessageEmbed{embed}, Files: files, AllowedMentions: &discordgo.MessageAllowedMentions{},
	})
	if err != nil {
		appLogger.Warnf("Could not post a %s log in the channel %s in %s: %v", event, channelID, guildID, err)
		return
	}
	rememberLogPost(guildID, channelID, event, embed, msg)
}

// logBotAction is for other features: log something the bot did for a member.
func logBotAction(s *discordgo.Session, guildID, event, title, text string, m *discordgo.Member) {
	g := serverSettings(guildID)
	if g == nil || m == nil || m.User == nil || ignoresMember(g, m.User.ID, m.Roles) {
		return
	}
	postLog(s, guildID, event, logEntry(title, text, colorChanged, m.User, "User ID: "+m.User.ID))
}

const (
	maxLogFiles     = 10
	maxLogFileBytes = 10 << 20 // together; what Discord takes in any server
)

// copyFiles downloads a deleted message's pictures and files while Discord still has them (best effort).
func copyFiles(s *discordgo.Session, attachments []*discordgo.MessageAttachment) []*discordgo.File {
	files := []*discordgo.File{}
	room := int64(maxLogFileBytes)
	client := &http.Client{Transport: s.Client.Transport, Timeout: 15 * time.Second}
	for _, a := range attachments {
		if len(files) == maxLogFiles || int64(a.Size) > room {
			continue
		}
		data, err := downloadFile(client, a.URL, room)
		if err != nil {
			appLogger.Debugf("Could not copy a deleted file: %v", err)
			continue
		}
		room -= int64(len(data))
		files = append(files, &discordgo.File{Name: a.Filename, ContentType: a.ContentType, Reader: strings.NewReader(data)})
	}
	return files
}

func downloadFile(client *http.Client, url string, most int64) (string, error) {
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, most+1))
	if err == nil && int64(len(data)) > most {
		err = fmt.Errorf("larger than %d bytes", most)
	}
	return string(data), err
}

// ============================================================================
// COMMAND
// ============================================================================

func logsCommand() *SlashCommandHandler {
	kind := strOpt("kind", "Which logs", true, 0)
	kind.Choices = []*discordgo.ApplicationCommandOptionChoice{{Name: "Everything (kinds without a channel of their own)", Value: logAll}}
	for _, k := range logKinds {
		kind.Choices = append(kind.Choices, &discordgo.ApplicationCommandOptionChoice{Name: k.Emoji + " " + k.Name, Value: k.Key})
	}
	event := strOpt("event", "Start typing to pick one", true, 0)
	event.Autocomplete = true
	on := func(description string) *discordgo.ApplicationCommandOption {
		o := boolOpt("on", description)
		o.Required = true
		return o
	}
	return &SlashCommandHandler{
		Name: "logs", Description: "Log what happens in the server to staff-only channels",
		Handler: handleLogsCommand, DefaultPermissions: &permManageGuild,
		Options: []*discordgo.ApplicationCommandOption{
			sub("channel", "Send one kind of log (or everything) to a staff-only channel", kind,
				channelOpt("channel", "Where they go (leave out to stop logging this kind)", false, discordgo.ChannelTypeGuildText)),
			sub("event", "Switch one event off, or on again", event, on("Log it?")),
			sub("ignore", "Leave a channel, a role or a member out of the logs (again to undo)",
				channelOpt("channel", "A channel or a whole category", false),
				roleOpt("role", "Members with this role", false), userOpt("member", "One member", false)),
			sub("bots", "Log what bots do too (off to start)", on("Log bots' messages and the changes bots make?")),
			sub("private", "Log messages in private channels too (off to start)", on("Log messages in channels @everyone can't see?")),
			sub("protect", "Put deleted logs back and ping the admins (on to start)",
				boolOpt("on", "Put back logs someone deletes, and ping about it?"),
				roleOpt("alert_role", "Who to ping instead of every admin", false), boolOpt("ping_admins", "Ping every admin again")),
			sub("show", "Where each kind of log goes, and what's left out"),
			sub("off", "Stop all logging (what's left out is remembered)"),
		},
	}
}

func registerServerLogs() {
	registerGuildCommand(logsCommand())
	registerAutocompleteRoute("logs", handleLogsAutocomplete)
}

func handleLogsAutocomplete(s *discordgo.Session, i *discordgo.InteractionCreate) {
	f := focusedOption(i)
	if f == nil || f.Name != "event" {
		respondChoices(s, i, nil)
		return
	}
	respondChoices(s, i, logEventChoices(fmt.Sprint(f.Value)))
}

func handleLogsCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i.GuildID == "" || !canManageServer(i) {
		respondEphemeral(s, i, "You need the **Manage Server** permission for this.")
		return
	}
	if servers == nil {
		respondEphemeral(s, i, "Logs need the database, which isn't available right now.")
		return
	}
	if err := deferEphemeral(s, i); err != nil {
		appLogger.Warnf("Could not defer /logs: %v", err)
		return
	}
	sub, opts := commandOptions(i)
	msg, err := runLogs(s, i, sub, opts)
	if err != nil {
		msg = errorText("/logs "+sub, err)
	}
	editResponse(s, i, shorten(msg, 2000))
}

func runLogs(s *discordgo.Session, i *discordgo.InteractionCreate, sub string, opts cmdOpts) (string, error) {
	on, onGiven := optBool(opts, "on")
	switch sub {
	case "show":
		g, err := servers.Settings(i.GuildID)
		if err != nil {
			return "", err
		}
		return describeLogs(s, g), nil
	case "channel":
		kind, _ := optString(opts, "kind")
		channelID := ""
		if ch := optChannel(i, opts, "channel"); ch != nil {
			channelID = ch.ID
		}
		return setLogKindChannel(s, i.GuildID, interactionUser(i), kind, channelID)
	case "event":
		key, _ := optString(opts, "event")
		e, ok := findLogEvent(key)
		if !ok {
			return "", userErrorf("Pick an event from the list as you type.")
		}
		_, err := editServerSettings(i.GuildID, func(g *guildSettings) error {
			g.Logs.Off, _ = removeString(g.Logs.Off, key)
			if !on {
				g.Logs.Off = append(g.Logs.Off, key)
			}
			return nil
		})
		if on {
			return fmt.Sprintf("**%s** is logged again.", e.Label), err
		}
		return fmt.Sprintf("**%s** isn't logged any more.", e.Label), err
	case "ignore":
		return toggleLogIgnores(i, opts)
	case "bots":
		_, err := editServerSettings(i.GuildID, func(g *guildSettings) error { g.Logs.Bots = on; return nil })
		if on {
			return "What bots do is logged now too.", err
		}
		return "What bots do is left out now (a bot joining or leaving is still logged).", err
	case "private":
		_, err := editServerSettings(i.GuildID, func(g *guildSettings) error { g.Logs.Private = on; return nil })
		if on {
			return "Messages in private channels (any @everyone can't see) are logged now too, unless ignored.", err
		}
		return "Messages in private channels are left out now.", err
	case "protect":
		admins, _ := optBool(opts, "ping_admins")
		role := optRole(i, opts, "alert_role")
		if !onGiven && role == nil && !admins {
			return "", userErrorf("Choose `on`, an `alert_role`, or `ping_admins`.")
		}
		var change *bool
		if onGiven {
			change = &on
		}
		return setLogProtection(s, i.GuildID, interactionUser(i), change, role, admins)
	case "off":
		g, err := servers.Settings(i.GuildID)
		if err != nil {
			return "", err
		}
		announceLogChange(s, g, g.logChannels(), fmt.Sprintf("⚠️ %s stopped all logging.", logWho(interactionUser(i))))
		_, err = editServerSettings(i.GuildID, func(g *guildSettings) error {
			for _, id := range g.logChannels() {
				g.replaceLogChannel(id, "")
			}
			return nil
		})
		return "Nothing is logged any more. Use `/logs channel` to start again.", err
	}
	return "", userErrorf("Unknown setting.")
}

// checkServerLogChannel: logs may only go to a text channel that @everyone can't see, where the bot can post.
func checkServerLogChannel(s *discordgo.Session, guildID, channelID string) error {
	ch := stateChannel(s, channelID)
	if ch == nil {
		return userErrorf("I can't see that channel.")
	}
	if ch.GuildID != guildID || ch.Type != discordgo.ChannelTypeGuildText {
		return userErrorf("Pick a text channel for the logs.")
	}
	if everyoneCanSee(s, guildID, channelID) {
		return userErrorf("Everyone can see <#%s>. Logs hold deleted messages and other private things, so pick a channel only staff can see "+
			"(deny View Channel to @everyone there first).", channelID)
	}
	if !botCanIn(s, channelID, discordgo.PermissionViewChannel|discordgo.PermissionSendMessages|discordgo.PermissionEmbedLinks) {
		return userErrorf("I need View Channel, Send Messages and Embed Links in <#%s>.", channelID)
	}
	return nil
}

// setLogKindChannel sends one kind of log (or logAll) to a channel, or stops it ("").
func setLogKindChannel(s *discordgo.Session, guildID string, by *discordgo.User, kind, channelID string) (string, error) {
	k, ok := findLogKind(kind)
	if !ok && kind != logAll {
		return "", userErrorf("That isn't a kind of log.")
	}
	if channelID == "" {
		return stopLogKind(s, guildID, by, k)
	}
	if err := checkServerLogChannel(s, guildID, channelID); err != nil {
		return "", err
	}
	g, err := editServerSettings(guildID, func(g *guildSettings) error { g.setLogChannel(kind, channelID); return nil })
	if err != nil {
		return "", err
	}
	go loadMembersForLogs(s, guildID)
	said := fmt.Sprintf("%s logs now go to <#%s>.", k.Name, channelID)
	if kind == logAll {
		said = fmt.Sprintf("Every kind of log without a channel of its own now goes to <#%s>.", channelID)
	}
	if !botCanIn(s, channelID, discordgo.PermissionAttachFiles) {
		said += "\nGive me **Attach Files** there too, so I can post deleted pictures and files again."
	}
	if !botCan(s, guildID, discordgo.PermissionViewAuditLogs) {
		said += "\nGive me **View Audit Log** so I can say who did things."
	}
	return said + logIntentWarnings(g), nil
}

// stopLogKind stops a kind of log; the zero kind is logAll.
func stopLogKind(s *discordgo.Session, guildID string, by *discordgo.User, k logKind) (string, error) {
	kind, what := k.Key, k.Name+" logs"
	if kind == "" {
		kind, what = logAll, "the logs for everything else"
	}
	before, err := servers.Settings(guildID)
	if err != nil {
		return "", err
	}
	if stopped := before.ownLogChannel(kind); stopped != "" {
		announceLogChange(s, before, []string{stopped}, fmt.Sprintf("⚠️ %s stopped %s here.", logWho(by), what))
	}
	g, err := editServerSettings(guildID, func(g *guildSettings) error { g.setLogChannel(kind, ""); return nil })
	if err != nil {
		return "", err
	}
	if kind == logAll {
		return "Kinds without a channel of their own aren't logged any more.", nil
	}
	if rest := g.logChannel(kind); rest != "" {
		return fmt.Sprintf("%s logs now go to <#%s> with everything else.", k.Name, rest), nil
	}
	return k.Name + " aren't logged any more.", nil
}

func toggleLogIgnores(i *discordgo.InteractionCreate, opts cmdOpts) (string, error) {
	ch, role, user := optChannel(i, opts, "channel"), optRole(i, opts, "role"), optUser(i, opts, "member")
	if ch == nil && role == nil && user == nil {
		return "", userErrorf("Pick a channel, a role or a member to leave out (or let back in).")
	}
	said := []string{}
	toggle := func(list *[]string, id, mention string) {
		var had bool
		if *list, had = removeString(*list, id); had {
			said = append(said, mention+" is logged again.")
			return
		}
		*list = append(*list, id)
		said = append(said, mention+" is left out of the logs now.")
	}
	_, err := editServerSettings(i.GuildID, func(g *guildSettings) error {
		if ch != nil {
			toggle(&g.Logs.IgnoredChannels, ch.ID, "<#"+ch.ID+">")
		}
		if role != nil {
			toggle(&g.Logs.IgnoredRoles, role.ID, roleMention(role.ID))
		}
		if user != nil {
			toggle(&g.Logs.IgnoredUsers, user.ID, "<@"+user.ID+">")
		}
		return nil
	})
	return strings.Join(said, "\n"), err
}

// logChannelLines is one line for each kind of log: where it goes, and which events are off.
func logChannelLines(g *guildSettings) []string {
	lines := []string{}
	for _, k := range logKinds {
		target := g.logChannel(k.Key)
		line := fmt.Sprintf("%s %s: %s", k.Emoji, k.Name, channelOrOff(target))
		off := []string{}
		for _, key := range g.Logs.Off {
			if e, ok := findLogEvent(key); ok && e.Kind == k.Key {
				off = append(off, e.Label)
			}
		}
		if target != "" && len(off) > 0 {
			line += " (not: " + strings.Join(off, ", ") + ")"
		}
		lines = append(lines, line)
	}
	return lines
}

func logIntentWarnings(g *guildSettings) string {
	said := ""
	if !memberEventsEnabled() && (g.logChannel(logMembers) != "" || g.logChannel(logModeration) != "") {
		said += "\n⚠️ Joins, leaves, nicknames, role changes, kicks and timeouts need the Server Members intent: the bot's host must turn it on " +
			"(Discord Developer Portal, and DISCORD_MEMBERS_INTENT=true)."
	}
	if !messageContentEnabled() && g.logChannel(logMessages) != "" {
		said += "\n⚠️ Without the Message Content intent (DISCORD_MESSAGE_CONTENT_INTENT=true), I can't show what messages said or log edits."
	}
	return said
}

// describeLogs is /logs show.
func describeLogs(s *discordgo.Session, g *guildSettings) string {
	onOff := func(on bool) string {
		if on {
			return "logged"
		}
		return "left out"
	}
	lines := append([]string{"📜 **Server logs**"}, logChannelLines(g)...)
	lines = append(lines, "Kinds without a channel of their own: "+channelOrOff(g.Logs.Channels[logAll]), "",
		fmt.Sprintf("**Bots:** %s · **Private channels' messages:** %s", onOff(g.Logs.Bots), onOff(g.Logs.Private)))
	left := []string{}
	for _, id := range g.Logs.IgnoredChannels {
		left = append(left, "<#"+id+">")
	}
	for _, id := range g.Logs.IgnoredRoles {
		left = append(left, roleMention(id))
	}
	for _, id := range g.Logs.IgnoredUsers {
		left = append(left, "<@"+id+">")
	}
	if len(left) == 0 {
		left = []string{"nothing"}
	}
	lines = append(lines, "**Left out:** "+shorten(strings.Join(left, ", "), 400))
	pinged := "every admin"
	if g.Logs.AlertRole != "" {
		pinged = roleMention(g.Logs.AlertRole)
	}
	if g.Logs.Unprotected {
		lines = append(lines, "**Protection:** off")
	} else {
		lines = append(lines, "**Protection:** on, deleted logs are put back and "+pinged+" is pinged")
	}
	for _, id := range g.logChannels() {
		if everyoneCanSee(s, g.GuildID, id) {
			lines = append(lines, fmt.Sprintf("⚠️ Everyone can see <#%s>, so only joins, leaves and the bot's own cases are posted there.", id))
		}
	}
	return strings.Join(lines, "\n") + logIntentWarnings(g)
}
