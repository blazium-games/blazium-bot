package main

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// What the server logs can record, and the plain helpers that word a log entry. No
// Discord calls in here, so all of it can be tested.
//
// Every event belongs to one kind (messages, members…). Each kind posts in its own log
// channel, or in the "everything" channel when it has none.

const (
	logAll        = "all" // the channel for every kind that has no channel of its own
	logMessages   = "messages"
	logMembers    = "members"
	logModeration = "moderation"
	logBot        = "bot"
)

type logKind struct{ Key, Emoji, Name string }

var logKinds = []logKind{
	{logMessages, "💬", "Messages"},
	{logMembers, "👥", "Members"},
	{logModeration, "🔨", "Moderation"},
	{"channels", "📁", "Channels"},
	{"roles", "🏷️", "Roles"},
	{"voice", "🔊", "Voice"},
	{"server", "🏠", "Server"},
	{"invites", "✉️", "Invites"},
	{logBot, "🤖", "Bot actions"},
}

type logEvent struct{ Key, Kind, Label string }

// Event keys are stored in the database; never change one.
var logEvents = []logEvent{
	{"message_delete", logMessages, "Message deleted"},
	{"message_edit", logMessages, "Message edited"},
	{"message_bulk_delete", logMessages, "Many messages deleted at once"},
	{"member_join", logMembers, "Member joined"},
	{"member_leave", logMembers, "Member left"},
	{"member_nickname", logMembers, "Nickname changed"},
	{"member_roles", logMembers, "Member's roles changed"},
	{"member_profile", logMembers, "Username or avatar changed"},
	{"member_ban", logModeration, "Member banned"},
	{"member_unban", logModeration, "Member unbanned"},
	{"member_kick", logModeration, "Member kicked"},
	{"member_timeout", logModeration, "Member timed out (or timeout removed)"},
	{"channel_create", "channels", "Channel created"},
	{"channel_delete", "channels", "Channel deleted"},
	{"channel_update", "channels", "Channel changed (name, topic, permissions...)"},
	{"thread_create", "channels", "Thread created"},
	{"thread_delete", "channels", "Thread deleted"},
	{"role_create", "roles", "Role created"},
	{"role_delete", "roles", "Role deleted"},
	{"role_update", "roles", "Role changed (name, color, permissions...)"},
	{"voice_join", "voice", "Joined a voice channel"},
	{"voice_leave", "voice", "Left a voice channel"},
	{"voice_move", "voice", "Moved between voice channels"},
	{"voice_mute", "voice", "Server muted or deafened"},
	{"server_update", "server", "Server settings changed"},
	{"emoji_update", "server", "Emojis added, removed or renamed"},
	{"invite_create", "invites", "Invite created"},
	{"invite_delete", "invites", "Invite deleted"},
	{"bot_panel_role", logBot, "A sign-up panel gave or took a role"},
	{"bot_form_role", logBot, "An accepted form gave a role"},
}

func findLogKind(key string) (logKind, bool) {
	for _, k := range logKinds {
		if k.Key == key {
			return k, true
		}
	}
	return logKind{}, false
}

func findLogEvent(key string) (logEvent, bool) {
	for _, e := range logEvents {
		if e.Key == key {
			return e, true
		}
	}
	return logEvent{}, false
}

// logEventChoices are the events matching what's typed, for /logs event (Discord shows 25).
func logEventChoices(typed string) []*discordgo.ApplicationCommandOptionChoice {
	typed = strings.ToLower(strings.TrimSpace(typed))
	out := []*discordgo.ApplicationCommandOptionChoice{}
	for _, e := range logEvents {
		kind, _ := findLogKind(e.Kind)
		label := kind.Name + ": " + e.Label
		if len(out) < 25 && (strings.Contains(strings.ToLower(label), typed) || strings.Contains(e.Key, typed)) {
			out = append(out, &discordgo.ApplicationCommandOptionChoice{Name: truncateRunes(label, 100), Value: e.Key})
		}
	}
	return out
}

// ============================================================================
// WORDING
// ============================================================================

const (
	colorChanged = 0x5865F2 // something neutral happened
	colorPunish  = 0xE67E22 // kicks, timeouts, server mutes
)

// quoteText is text for an embed, never empty (Discord refuses an empty field).
func quoteText(text string, most int) string {
	if strings.TrimSpace(text) == "" {
		return "*(no text)*"
	}
	return shorten(text, most)
}

func countOf(n int, word string) string { return fmt.Sprintf("%d %s%s", n, word, plural(n)) }

// longAgo is how long a time span is in plain words: "3 years, 2 months", "5 days", "4 minutes".
func longAgo(d time.Duration) string {
	days := int(d / (24 * time.Hour))
	years, months := days/365, days%365/30
	switch {
	case years > 0 && months > 0:
		return countOf(years, "year") + ", " + countOf(months, "month")
	case years > 0:
		return countOf(years, "year")
	case months > 0:
		return countOf(months, "month")
	case days > 0:
		return countOf(days, "day")
	case d >= time.Hour:
		return countOf(int(d/time.Hour), "hour")
	case d >= time.Minute:
		return countOf(int(d/time.Minute), "minute")
	}
	return "less than a minute"
}

func shownValue(v any) string {
	switch v := v.(type) {
	case bool:
		if v {
			return "yes"
		}
		return "no"
	case string:
		if v == "" {
			return "*none*"
		}
		return shorten(v, 300)
	}
	return fmt.Sprint(v)
}

// changeLines collects "**Name:** old → new" lines for the things that actually changed.
type changeLines []string

func (c *changeLines) add(label string, before, after any) {
	if before != after {
		*c = append(*c, fmt.Sprintf("**%s:** %s → %s", label, shownValue(before), shownValue(after)))
	}
}

// addedRemoved is what is in after but not before, and the other way round, in their order.
func addedRemoved(before, after []string) (added, removed []string) {
	missing := func(from, in []string) (out []string) {
		for _, x := range from {
			if !containsString(in, x) {
				out = append(out, x)
			}
		}
		return out
	}
	return missing(after, before), missing(before, after)
}

// permissionBitNames are Discord's own names for each permission, by bit.
var permissionBitNames = map[int]string{
	0: "Create Invite", 1: "Kick Members", 2: "Ban Members", 3: "Administrator", 4: "Manage Channels", 5: "Manage Server",
	6: "Add Reactions", 7: "View Audit Log", 8: "Priority Speaker", 9: "Video", 10: "View Channel", 11: "Send Messages",
	12: "Send Text-to-Speech Messages", 13: "Manage Messages", 14: "Embed Links", 15: "Attach Files", 16: "Read Message History",
	17: "Mention Everyone", 18: "Use External Emojis", 19: "View Server Insights", 20: "Connect", 21: "Speak", 22: "Mute Members",
	23: "Deafen Members", 24: "Move Members", 25: "Use Voice Activity", 26: "Change Nickname", 27: "Manage Nicknames",
	28: "Manage Roles", 29: "Manage Webhooks", 30: "Manage Expressions", 31: "Use Application Commands", 32: "Request to Speak",
	33: "Manage Events", 34: "Manage Threads", 35: "Create Public Threads", 36: "Create Private Threads",
	37: "Use External Stickers", 38: "Send Messages in Threads", 39: "Use Activities", 40: "Timeout Members",
	41: "View Monetization Analytics", 42: "Use Soundboard", 43: "Create Expressions", 44: "Create Events",
	45: "Use External Sounds", 46: "Send Voice Messages", 48: "Set Voice Channel Status", 49: "Create Polls",
	50: "Use External Apps", 51: "Pin Messages", 52: "Bypass Slowmode",
}

// permissionBitList names every permission in perms.
func permissionBitList(perms int64) []string {
	names := []string{}
	for bit := 0; bit < 63; bit++ {
		if perms&(1<<bit) == 0 {
			continue
		}
		if name, ok := permissionBitNames[bit]; ok {
			names = append(names, name)
		} else {
			names = append(names, fmt.Sprintf("Permission %d", bit))
		}
	}
	return names
}

// overwriteLines describes how a channel's permission overwrites changed, one line per role or member.
func overwriteLines(guildID string, before, after []*discordgo.PermissionOverwrite) []string {
	index := func(list []*discordgo.PermissionOverwrite) map[string]*discordgo.PermissionOverwrite {
		m := map[string]*discordgo.PermissionOverwrite{}
		for _, o := range list {
			m[o.ID] = o
		}
		return m
	}
	was, now := index(before), index(after)
	ids := []string{}
	for id := range was {
		ids = append(ids, id)
	}
	for id := range now {
		if was[id] == nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	lines := []string{}
	for _, id := range ids {
		var old, cur discordgo.PermissionOverwrite
		target, note := now[id], ""
		if was[id] == nil {
			note = " (added)"
		} else {
			old = *was[id]
		}
		if target == nil {
			target, note = was[id], " (removed)"
		} else {
			cur = *target
		}
		parts := []string{}
		if names := permissionBitList(cur.Allow &^ old.Allow); len(names) > 0 {
			parts = append(parts, "✅ "+strings.Join(names, ", "))
		}
		if names := permissionBitList(cur.Deny &^ old.Deny); len(names) > 0 {
			parts = append(parts, "❌ "+strings.Join(names, ", "))
		}
		if names := permissionBitList((old.Allow | old.Deny) &^ (cur.Allow | cur.Deny)); len(names) > 0 {
			parts = append(parts, "➖ "+strings.Join(names, ", "))
		}
		if len(parts) == 0 {
			continue
		}
		name := "<@" + id + ">"
		if id == guildID {
			name = "@everyone"
		} else if target.Type == discordgo.PermissionOverwriteTypeRole {
			name = roleMention(id)
		}
		lines = append(lines, fmt.Sprintf("**Permissions for %s%s:** %s", name, note, strings.Join(parts, "; ")))
	}
	return lines
}

var channelTypeNames = map[discordgo.ChannelType]string{
	discordgo.ChannelTypeGuildText: "text", discordgo.ChannelTypeGuildVoice: "voice", discordgo.ChannelTypeGuildCategory: "category",
	discordgo.ChannelTypeGuildNews: "announcement", discordgo.ChannelTypeGuildStageVoice: "stage", discordgo.ChannelTypeGuildForum: "forum",
	discordgo.ChannelTypeGuildMedia: "media",
}

func channelTypeName(t discordgo.ChannelType) string {
	if name, ok := channelTypeNames[t]; ok {
		return name
	}
	return "channel"
}
