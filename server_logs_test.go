package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// The log handlers run here against a pretend Discord: the bot's real session, with its
// state filled in by hand and its HTTP calls answered by fakeDiscord.

type sentMessage struct {
	ID, Channel string
	Data        discordgo.MessageSend
	Files       map[string]string
}

type fakeDiscord struct {
	mu    sync.Mutex
	next  int
	sent  []sentMessage
	made  []discordgo.GuildChannelCreateData
	audit []map[string]any
	fail  map[string]int // "METHOD /path" -> status
}

func answer(status int, body any) *http.Response {
	data, _ := json.Marshal(body)
	if raw, ok := body.(string); ok {
		data = []byte(raw)
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(data))}
}

func (f *fakeDiscord) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Host == "cdn.test" {
		return answer(200, "the file's bytes"), nil
	}
	_, path, _ := strings.Cut(r.URL.Path, "/api/v"+discordgo.APIVersion)
	if status := f.fail[r.Method+" "+path]; status != 0 {
		return answer(status, map[string]any{"message": "no"}), nil
	}
	f.next++
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case r.Method == "POST" && len(parts) == 3 && parts[0] == "channels" && parts[2] == "messages":
		m := sentMessage{ID: fmt.Sprint("sent", f.next), Channel: parts[1], Files: map[string]string{}}
		attachments := []map[string]any{}
		if kind, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind == "multipart/form-data" {
			form, err := multipart.NewReader(r.Body, params["boundary"]).ReadForm(1 << 20)
			if err != nil {
				return nil, err
			}
			json.Unmarshal([]byte(form.Value["payload_json"][0]), &m.Data)
			for _, files := range form.File {
				for _, h := range files {
					file, _ := h.Open()
					data, _ := io.ReadAll(file)
					m.Files[h.Filename] = string(data)
					attachments = append(attachments, map[string]any{"id": "1", "filename": h.Filename, "url": "https://cdn.test/" + h.Filename})
				}
			}
		} else if err := json.NewDecoder(r.Body).Decode(&m.Data); err != nil {
			return nil, err
		}
		f.sent = append(f.sent, m)
		return answer(200, map[string]any{"id": m.ID, "channel_id": m.Channel, "attachments": attachments}), nil
	case r.Method == "GET" && parts[len(parts)-1] == "audit-logs":
		return answer(200, map[string]any{"audit_log_entries": f.audit, "users": []map[string]any{
			{"id": "mod", "username": "moddy"}, {"id": "bot", "username": "blazium", "bot": true}}}), nil
	case r.Method == "POST" && len(parts) == 3 && parts[2] == "channels":
		var d discordgo.GuildChannelCreateData
		json.NewDecoder(r.Body).Decode(&d)
		f.made = append(f.made, d)
		return answer(201, map[string]any{"id": "remade", "guild_id": "g", "name": d.Name, "type": d.Type, "permission_overwrites": d.PermissionOverwrites}), nil
	}
	return answer(404, map[string]any{"message": "not found"}), nil
}

// take returns what was posted since the last call.
func (f *fakeDiscord) take() []sentMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.sent
	f.sent = nil
	return out
}

func (f *fakeDiscord) auditEntry(action discordgo.AuditLogAction, by, target, reason string, options map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	id := (time.Now().UnixMilli()-1420070400000)<<22 | int64(f.next)
	f.audit = []map[string]any{{"id": fmt.Sprint(id), "user_id": by, "target_id": target, "action_type": action, "reason": reason, "options": options}}
}

const testView = int64(discordgo.PermissionViewChannel)

func hiddenChannel(id string, kind discordgo.ChannelType) *discordgo.Channel {
	return &discordgo.Channel{ID: id, GuildID: "g", Name: id, Type: kind, PermissionOverwrites: []*discordgo.PermissionOverwrite{
		{ID: "g", Type: discordgo.PermissionOverwriteTypeRole, Deny: testView}}}
}

// logServer is a server whose logs all go to #logs.
func logServer(t *testing.T) (*discordgo.Session, *fakeDiscord) {
	t.Helper()
	t.Setenv("DISCORD_MEMBERS_INTENT", "true")
	t.Setenv("DISCORD_MESSAGE_CONTENT_INTENT", "true")
	oldServers, oldDelay, oldCache := servers, auditDelay, recentMessages
	servers, auditDelay, recentMessages = newMemServerStore(), 0, newMessageCache(100)
	settingsCacheMu.Lock()
	settingsCache = map[string]cachedSettings{}
	settingsCacheMu.Unlock()
	lastLogAlert, recentCases, deleteCounts = map[string]time.Time{}, map[string]time.Time{}, map[string]string{}
	memberListAsked = map[string]time.Time{"g": time.Now()} // there is no gateway to ask
	t.Cleanup(func() { servers, auditDelay, recentMessages = oldServers, oldDelay, oldCache })

	s, err := discordgo.New("Bot test")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeDiscord{fail: map[string]int{}}
	s.Client = &http.Client{Transport: f}
	s.State.User = &discordgo.User{ID: "bot", Username: "blazium", Bot: true}
	member := func(id string, roles ...string) *discordgo.Member {
		return &discordgo.Member{GuildID: "g", User: &discordgo.User{ID: id, Username: id, Bot: id == "bot"}, Roles: roles}
	}
	err = s.State.GuildAdd(&discordgo.Guild{ID: "g", Name: "Blazium", OwnerID: "owner",
		Roles: []*discordgo.Role{{ID: "g", Permissions: testView}, {ID: "admin", Permissions: discordgo.PermissionAdministrator, Position: 9}, {ID: "red", Name: "Red"}},
		Channels: []*discordgo.Channel{
			{ID: "general", GuildID: "g", Name: "general"}, {ID: "voice", GuildID: "g", Type: discordgo.ChannelTypeGuildVoice},
			{ID: "cat", GuildID: "g", Name: "Staff", Type: discordgo.ChannelTypeGuildCategory},
			hiddenChannel("logs", discordgo.ChannelTypeGuildText), hiddenChannel("modlogs", discordgo.ChannelTypeGuildText), hiddenChannel("secret", discordgo.ChannelTypeGuildText),
		},
		Members: []*discordgo.Member{member("bot", "admin"), member("mod", "admin"), member("owner"), member("ann")}})
	if err != nil {
		t.Fatal(err)
	}
	editLogs(t, func(g *guildSettings) { g.setLogChannel(logAll, "logs") })
	return s, f
}

func editLogs(t *testing.T, change func(g *guildSettings)) {
	t.Helper()
	if _, err := editServerSettings("g", func(g *guildSettings) error { change(g); return nil }); err != nil {
		t.Fatal(err)
	}
}

// one is the only message posted, which must be a log entry with this title.
func one(t *testing.T, f *fakeDiscord, title string) (sentMessage, *discordgo.MessageEmbed) {
	t.Helper()
	sent := f.take()
	if len(sent) != 1 || len(sent[0].Data.Embeds) != 1 {
		t.Fatalf("want one %q entry, got %d: %+v", title, len(sent), sent)
	}
	e := sent[0].Data.Embeds[0]
	if !strings.Contains(e.Title, title) {
		t.Fatalf("title %q, want %q", e.Title, title)
	}
	return sent[0], e
}

func none(t *testing.T, f *fakeDiscord, why string) {
	t.Helper()
	if sent := f.take(); len(sent) != 0 {
		t.Fatalf("%s: posted %+v", why, sent)
	}
}

func fieldValue(e *discordgo.MessageEmbed, name string) string {
	for _, f := range e.Fields {
		if f.Name == name {
			return f.Value
		}
	}
	return ""
}

func userMessage(id, channel, author, text string) *discordgo.Message {
	return &discordgo.Message{ID: id, GuildID: "g", ChannelID: channel, Content: text, Timestamp: time.Now(),
		Author: &discordgo.User{ID: author, Username: author, Bot: author == "bot"}, Member: &discordgo.Member{Roles: []string{}}}
}

func deleted(id, channel string) *discordgo.MessageDelete {
	return &discordgo.MessageDelete{Message: &discordgo.Message{ID: id, GuildID: "g", ChannelID: channel}}
}

func TestLogDeletedMessages(t *testing.T) {
	s, f := logServer(t)
	m := userMessage("1", "general", "ann", "hello there")
	m.Attachments = []*discordgo.MessageAttachment{{Filename: "cat.png", URL: "https://cdn.test/cat.png", Size: 5}}
	logMessageCreate(s, &discordgo.MessageCreate{Message: m})
	f.auditEntry(discordgo.AuditLogActionMessageDelete, "mod", "ann", "", map[string]any{"channel_id": "general", "count": "1"})
	logMessageDelete(s, deleted("1", "general"))
	sent, e := one(t, f, "Message deleted")
	if sent.Channel != "logs" || !strings.Contains(e.Description, "hello there") || !strings.Contains(fieldValue(e, "Deleted by"), "moddy") || sent.Files["cat.png"] == "" {
		t.Fatalf("entry: %+v %+v", sent, e)
	}
	if posts, _ := servers.LogPosts("logs", nil); len(posts) != 1 || posts[0].Event != "message_delete" {
		t.Fatalf("the entry should be saved: %+v", posts)
	}

	// The same audit entry with the same count isn't about the next message, which Ann deleted herself.
	logMessageCreate(s, &discordgo.MessageCreate{Message: userMessage("2", "general", "ann", "oops")})
	logMessageDelete(s, deleted("2", "general"))
	if _, e := one(t, f, "Message deleted"); fieldValue(e, "Deleted by") != "" {
		t.Error("a member's own deletion must not be blamed on a moderator")
	}

	logMessageDelete(s, deleted("unseen", "general"))
	if _, e := one(t, f, "Message deleted"); !strings.Contains(e.Description, "didn't see it arrive") {
		t.Errorf("unknown message: %s", e.Description)
	}
}

func TestLogsLeaveThingsOut(t *testing.T) {
	s, f := logServer(t)
	send := func(id, channel, author string) {
		logMessageCreate(s, &discordgo.MessageCreate{Message: userMessage(id, channel, author, "text")})
		logMessageDelete(s, deleted(id, channel))
	}
	send("1", "general", "bot")
	none(t, f, "bots are left out")
	send("2", "secret", "ann")
	none(t, f, "private channels are left out")
	editLogs(t, func(g *guildSettings) { g.Logs.Private, g.Logs.Bots = true, true })
	send("3", "general", "bot")
	one(t, f, "Message deleted")
	send("4", "secret", "ann")
	one(t, f, "Message deleted")
	editLogs(t, func(g *guildSettings) { g.Logs.IgnoredUsers = []string{"ann"} })
	send("5", "general", "ann")
	none(t, f, "ignored member")
	editLogs(t, func(g *guildSettings) { g.Logs.IgnoredUsers, g.Logs.IgnoredChannels = nil, []string{"general"} })
	send("6", "general", "ann")
	none(t, f, "ignored channel")
	editLogs(t, func(g *guildSettings) { g.Logs.IgnoredChannels, g.Logs.Off = nil, []string{"message_delete"} })
	send("7", "general", "ann")
	none(t, f, "event switched off")

	// A log channel that was opened to everyone gets nothing but joins and leaves.
	editLogs(t, func(g *guildSettings) { g.Logs.Off = nil; g.setLogChannel(logAll, "general") })
	send("8", "voice", "ann")
	none(t, f, "public log channel")
}

func TestLogEdits(t *testing.T) {
	s, f := logServer(t)
	logMessageCreate(s, &discordgo.MessageCreate{Message: userMessage("1", "general", "ann", "before")})
	logMessageUpdate(s, &discordgo.MessageUpdate{Message: userMessage("1", "general", "ann", "before")})
	none(t, f, "a link preview isn't an edit")
	logMessageUpdate(s, &discordgo.MessageUpdate{Message: userMessage("1", "general", "ann", "after")})
	_, e := one(t, f, "Message edited")
	if fieldValue(e, "Before") != "before" || fieldValue(e, "After") != "after" {
		t.Errorf("fields: %+v", e.Fields)
	}
	logMessageDelete(s, deleted("1", "general"))
	if _, e := one(t, f, "Message deleted"); !strings.Contains(e.Description, "after") {
		t.Error("a deleted message shows its last words")
	}
}

func TestLogBulkDelete(t *testing.T) {
	s, f := logServer(t)
	for n := 1; n <= 3; n++ {
		m := userMessage(fmt.Sprint(n), "general", "ann", fmt.Sprint("word", n))
		m.Timestamp = time.Now().Add(time.Duration(n) * time.Second)
		logMessageCreate(s, &discordgo.MessageCreate{Message: m})
	}
	logMessageBulkDelete(s, &discordgo.MessageDeleteBulk{GuildID: "g", ChannelID: "general", Messages: []string{"3", "1", "2", "old"}})
	sent, e := one(t, f, "Messages deleted")
	text := sent.Files["deleted-messages.txt"]
	if !strings.Contains(e.Description, "4 messages") || strings.Index(text, "word1") > strings.Index(text, "word3") || !strings.Contains(text, "word2") {
		t.Errorf("%s %q", e.Description, sent.Files)
	}
}

func TestLogMembers(t *testing.T) {
	s, f := logServer(t)
	who := func(change func(m *discordgo.Member)) *discordgo.Member {
		m := &discordgo.Member{GuildID: "g", User: &discordgo.User{ID: "ann", Username: "ann"}}
		change(m)
		return m
	}
	same := func(*discordgo.Member) {}
	update := func(before, after *discordgo.Member) {
		logMemberUpdate(s, &discordgo.GuildMemberUpdate{Member: after, BeforeUpdate: before})
	}
	logMemberJoin(s, &discordgo.GuildMemberAdd{Member: who(same)})
	one(t, f, "Member joined")

	update(who(same), who(func(m *discordgo.Member) { m.Nick = "Annie" }))
	if _, e := one(t, f, "Nickname"); fieldValue(e, "Before") != "*none*" || fieldValue(e, "After") != "Annie" {
		t.Errorf("nickname: %+v", e.Fields)
	}
	update(who(same), who(func(m *discordgo.Member) { m.User.Username = "anna" }))
	one(t, f, "Profile changed")

	f.auditEntry(discordgo.AuditLogActionMemberRoleUpdate, "mod", "ann", "", nil)
	red := func(m *discordgo.Member) { m.Roles = []string{"red"} }
	update(who(same), who(red))
	if _, e := one(t, f, "Roles changed"); !strings.Contains(e.Description, "➕ <@&red>") || !strings.Contains(e.Description, "moddy") {
		t.Errorf("roles: %s", e.Description)
	}
	f.auditEntry(discordgo.AuditLogActionMemberRoleUpdate, "bot", "ann", "", nil)
	update(who(same), who(red))
	none(t, f, "a role the bot gave")
	update(who(func(m *discordgo.Member) { m.Roles = []string{"deleted-role"} }), who(same))
	none(t, f, "a deleted role leaving everyone")

	until, past := time.Now().Add(time.Hour), time.Now().Add(-time.Hour)
	f.auditEntry(discordgo.AuditLogActionMemberUpdate, "mod", "ann", "spam", nil)
	update(who(func(m *discordgo.Member) { m.CommunicationDisabledUntil = &past }), who(same))
	none(t, f, "a timeout that ran out by itself")
	timedOut := func(m *discordgo.Member) { m.CommunicationDisabledUntil = &until }
	update(who(same), who(timedOut))
	if _, e := one(t, f, "timed out"); !strings.Contains(e.Description, "spam") {
		t.Errorf("timeout: %s", e.Description)
	}
	noteCase(&modCase{GuildID: "g", Action: caseTimeout, UserID: "ann"})
	update(who(same), who(timedOut))
	none(t, f, "a timeout already logged as a case")

	f.auditEntry(discordgo.AuditLogActionMemberKick, "mod", "ann", "bye", nil)
	logMemberLeave(s, &discordgo.GuildMemberRemove{Member: who(same), BeforeDelete: who(red)})
	sent := f.take()
	if len(sent) != 2 || fieldValue(sent[0].Data.Embeds[0], "Roles") != "<@&red>" || fieldValue(sent[1].Data.Embeds[0], "Reason") != "bye" {
		t.Fatalf("leave and kick: %+v", sent)
	}

	f.auditEntry(discordgo.AuditLogActionMemberBanAdd, "mod", "ann", "", nil)
	logBan(s, &discordgo.GuildBanAdd{GuildID: "g", User: &discordgo.User{ID: "ann", Username: "ann"}})
	one(t, f, "Member banned")
	f.auditEntry(discordgo.AuditLogActionMemberBanAdd, "bot", "ann", "", nil)
	logBan(s, &discordgo.GuildBanAdd{GuildID: "g", User: &discordgo.User{ID: "ann", Username: "ann"}})
	none(t, f, "a ban by the bot's own command")
}

func TestLogServerChanges(t *testing.T) {
	s, f := logServer(t)
	general, _ := s.State.Channel("general")
	changed := *general
	changed.Name = "chat"
	changed.PermissionOverwrites = []*discordgo.PermissionOverwrite{{ID: "red", Type: discordgo.PermissionOverwriteTypeRole, Allow: discordgo.PermissionSendMessages}}
	f.auditEntry(discordgo.AuditLogActionChannelUpdate, "mod", "general", "", nil)
	logChannelUpdate(s, &discordgo.ChannelUpdate{Channel: &changed, BeforeUpdate: general})
	if _, e := one(t, f, "Channel changed"); !strings.Contains(e.Description, "general → chat") || !strings.Contains(e.Description, "<@&red> (added):** ✅ Send Messages") {
		t.Errorf("channel: %s", e.Description)
	}
	logChannelUpdate(s, &discordgo.ChannelUpdate{Channel: general, BeforeUpdate: general})
	none(t, f, "only the position changed")
	logChannelCreate(s, &discordgo.ChannelCreate{Channel: hiddenChannel("new", discordgo.ChannelTypeGuildText)})
	if _, e := one(t, f, "Channel created"); !strings.Contains(e.Description, "Private") {
		t.Errorf("private channel: %s", e.Description)
	}

	logRoleUpdate(s, &discordgo.GuildRoleUpdate{BeforeUpdate: &discordgo.Role{ID: "red", Name: "Red"},
		GuildRole: &discordgo.GuildRole{GuildID: "g", Role: &discordgo.Role{ID: "red", Name: "Red", Color: 0xFF0000, Permissions: discordgo.PermissionBanMembers}}})
	if _, e := one(t, f, "Role changed"); !strings.Contains(e.Description, "*none* → #FF0000") || !strings.Contains(e.Description, "given:** Ban Members") {
		t.Errorf("role: %s", e.Description)
	}

	voice := func(channel string, mute bool) *discordgo.VoiceState {
		return &discordgo.VoiceState{GuildID: "g", UserID: "ann", ChannelID: channel, Mute: mute, Member: &discordgo.Member{User: &discordgo.User{ID: "ann", Username: "ann"}}}
	}
	logVoiceState(s, &discordgo.VoiceStateUpdate{VoiceState: voice("voice", false)})
	one(t, f, "Joined voice")
	logVoiceState(s, &discordgo.VoiceStateUpdate{VoiceState: voice("voice", true), BeforeUpdate: voice("voice", false)})
	one(t, f, "Voice changed")
	logVoiceState(s, &discordgo.VoiceStateUpdate{VoiceState: voice("", false), BeforeUpdate: voice("voice", false)})
	one(t, f, "Left voice")

	logGuildSeen(s, &discordgo.GuildCreate{Guild: &discordgo.Guild{ID: "g", Name: "Blazium", Emojis: []*discordgo.Emoji{{ID: "e", Name: "old"}}}})
	logGuildUpdate(s, &discordgo.GuildUpdate{Guild: &discordgo.Guild{ID: "g", Name: "Blazium!"}})
	one(t, f, "Server changed")
	logEmojisUpdate(s, &discordgo.GuildEmojisUpdate{GuildID: "g", Emojis: []*discordgo.Emoji{{ID: "e", Name: "new"}}})
	if _, e := one(t, f, "Emojis changed"); !strings.Contains(e.Description, "`:old:` → `:new:`") {
		t.Errorf("emoji: %s", e.Description)
	}
	logInviteCreate(s, &discordgo.InviteCreate{GuildID: "g", ChannelID: "general", Invite: &discordgo.Invite{Code: "abc", Inviter: &discordgo.User{ID: "ann", Username: "ann"}}})
	one(t, f, "Invite created")
	logThreadCreate(s, &discordgo.ThreadCreate{NewlyCreated: true, Channel: &discordgo.Channel{ID: "th", GuildID: "g", ParentID: "general", OwnerID: "ann", Type: discordgo.ChannelTypeGuildPublicThread}})
	one(t, f, "Thread created")
	logBotAction(s, "g", "bot_panel_role", "Sign-up panel", "x", &discordgo.Member{User: &discordgo.User{ID: "ann"}})
	one(t, f, "Sign-up panel")
}

func TestLogProtectionPutsEntriesBack(t *testing.T) {
	s, f := logServer(t)
	postLog(s, "g", "role_create", logEntry("Role created", "words", 1, nil, "Role ID: 1"))
	first, _ := one(t, f, "Role created")
	logMessageDelete(s, deleted("chatter", "logs"))
	none(t, f, "staff talk in the log channel isn't an entry")

	f.auditEntry(discordgo.AuditLogActionMessageDelete, "mod", "bot", "", map[string]any{"channel_id": "logs", "count": "1"})
	logMessageDelete(s, deleted(first.ID, "logs"))
	sent := f.take()
	if len(sent) != 2 || !strings.Contains(sent[0].Data.Embeds[0].Footer.Text, "Role ID: 1 · Put back") {
		t.Fatalf("put back: %+v", sent)
	}
	alert := sent[1].Data
	if !strings.Contains(alert.Content, "moddy") || !strings.Contains(alert.Content, "<@owner>") || !strings.Contains(alert.Content, "<@mod>") || strings.Contains(alert.Content, "<@ann>") {
		t.Errorf("alert: %s", alert.Content)
	}
	if len(alert.AllowedMentions.Users) != 2 {
		t.Errorf("pings: %+v", alert.AllowedMentions)
	}

	// Deleting the copy puts it back again, with one note and no second ping within a minute.
	logMessageDelete(s, deleted(sent[0].ID, "logs"))
	if _, e := one(t, f, "Role created"); strings.Count(e.Footer.Text, "Put back") != 1 {
		t.Errorf("footer: %s", e.Footer.Text)
	}

	editLogs(t, func(g *guildSettings) { g.Logs.Unprotected = true })
	posts, _ := servers.LogPosts("logs", nil)
	logMessageDelete(s, deleted(posts[0].MessageID, "logs"))
	none(t, f, "protection is off")
}

func TestLogProtectionPurge(t *testing.T) {
	s, f := logServer(t)
	ids := []string{}
	for n := 0; n < putBackOneByOne+5; n++ {
		postLog(s, "g", "role_create", logEntry(fmt.Sprint("Entry ", n), "", 1, nil, ""))
	}
	for _, m := range f.take() {
		ids = append(ids, m.ID)
	}
	logMessageBulkDelete(s, &discordgo.MessageDeleteBulk{GuildID: "g", ChannelID: "logs", Messages: ids})
	sent := f.take()
	if len(sent) != 2 || !strings.Contains(sent[0].Files["put-back-logs.txt"], "Entry 29") || !strings.Contains(sent[1].Data.Content, "30 log entries") {
		t.Fatalf("purge: %+v", sent)
	}
}

func TestLogProtectionRemakesChannel(t *testing.T) {
	s, f := logServer(t)
	postLog(s, "g", "role_create", logEntry("Role created", "words", 1, nil, ""))
	f.take()
	ch, _ := s.State.Channel("logs")
	ch.ParentID = "gone"
	gone := *ch
	s.State.ChannelRemove(ch)
	f.auditEntry(discordgo.AuditLogActionChannelDelete, "mod", "logs", "", nil)
	logChannelDelete(s, &discordgo.ChannelDelete{Channel: &gone})
	if len(f.made) != 1 || f.made[0].ParentID != "" || len(f.made[0].PermissionOverwrites) != 1 {
		t.Fatalf("made: %+v", f.made)
	}
	sent := f.take()
	if len(sent) != 1 || sent[0].Channel != "remade" || !strings.Contains(sent[0].Files["saved-logs.txt"], "words") || !strings.Contains(sent[0].Data.Content, "moddy") {
		t.Fatalf("alert: %+v", sent)
	}
	if g := serverSettings("g"); g.logChannel("roles") != "remade" {
		t.Errorf("logs go to %q", g.logChannel("roles"))
	}

	// When it can't be made again, another log channel hears about it and nothing public is made.
	editLogs(t, func(g *guildSettings) { g.setLogChannel(logModeration, "modlogs") })
	f.fail["POST /guilds/g/channels"] = 403
	logChannelDelete(s, &discordgo.ChannelDelete{Channel: hiddenChannel("remade", discordgo.ChannelTypeGuildText)})
	sent = f.take()
	if len(sent) != 1 || sent[0].Channel != "modlogs" || serverSettings("g").Logs.Channels[logAll] != "" {
		t.Fatalf("fallback: %+v", sent)
	}
}

func TestLogSettings(t *testing.T) {
	s, f := logServer(t)
	by := &discordgo.User{ID: "mod", Username: "moddy"}
	if _, err := setLogKindChannel(s, "g", by, "roles", "general"); err == nil || !strings.Contains(err.Error(), "Everyone can see") {
		t.Errorf("a public channel must be refused: %v", err)
	}
	if _, err := setLogKindChannel(s, "g", by, "roles", "voice"); err == nil {
		t.Error("a voice channel must be refused")
	}
	if said, err := setLogKindChannel(s, "g", by, logModeration, "modlogs"); err != nil || !strings.Contains(said, "<#modlogs>") {
		t.Fatalf("%s %v", said, err)
	}
	postModLog(s, "g", &discordgo.MessageEmbed{Title: "Case"})
	if sent, _ := one(t, f, "Case"); sent.Channel != "modlogs" {
		t.Errorf("cases go to %s", sent.Channel)
	}
	said, err := setLogKindChannel(s, "g", by, logModeration, "")
	if err != nil || !strings.Contains(said, "<#logs> with everything else") {
		t.Errorf("%s %v", said, err)
	}
	if sent := f.take(); len(sent) != 1 || sent[0].Channel != "modlogs" || !strings.Contains(sent[0].Data.Content, "stopped Moderation logs") {
		t.Errorf("stopping is announced: %+v", sent)
	}
	off := false
	if _, err := setLogProtection(s, "g", by, &off, &discordgo.Role{ID: "red"}, false); err != nil {
		t.Fatal(err)
	}
	if sent := f.take(); len(sent) != 1 || !strings.Contains(sent[0].Data.Content, "switched off log protection") {
		t.Errorf("announcement: %+v", sent)
	}
	if g := serverSettings("g"); !g.Logs.Unprotected || g.Logs.AlertRole != "red" {
		t.Errorf("settings: %+v", g.Logs)
	}
	if text := describeLogs(s, serverSettings("g")); !strings.Contains(text, "Roles: <#logs>") || len(text) > 2000 {
		t.Errorf("show: %s", text)
	}
}

func TestLogCatalogue(t *testing.T) {
	seen := map[string]bool{}
	for _, e := range logEvents {
		if _, ok := findLogKind(e.Kind); !ok || seen[e.Key] {
			t.Errorf("event %+v", e)
		}
		seen[e.Key] = true
	}
	if n := len(logEventChoices("")); n != 25 {
		t.Errorf("%d choices", n)
	}
	if c := logEventChoices("VOICE"); len(c) < 4 {
		t.Errorf("voice: %d", len(c))
	}
	for d, want := range map[time.Duration]string{800 * 24 * time.Hour: "2 years, 2 months", 26 * time.Hour: "1 day", 5 * time.Minute: "5 minutes", 0: "less than a minute"} {
		if got := longAgo(d); got != want {
			t.Errorf("longAgo(%v) = %q", d, got)
		}
	}
}

// A handler that panics must not take the whole bot down.
func TestLogHandlersRecover(t *testing.T) {
	safely(func(*discordgo.Session, *discordgo.GuildBanAdd) { panic("boom") })(nil, nil)
}
