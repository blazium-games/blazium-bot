package main

import (
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Gateway events behind /settings: welcome and goodbye messages and auto-roles. The
// server logs' events are in server_log_handlers.go.
//
// Joins and leaves need the Server Members intent, and message text needs the Message
// Content intent. Both are "privileged": Discord refuses the whole connection when the
// bot asks for one that isn't switched on in the Developer Portal. So the bot only asks
// when its host says so with DISCORD_MEMBERS_INTENT=true and
// DISCORD_MESSAGE_CONTENT_INTENT=true.

func envFlag(name string) bool {
	on, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv(name)))
	return on
}

func memberEventsEnabled() bool   { return envFlag("DISCORD_MEMBERS_INTENT") }
func messageContentEnabled() bool { return envFlag("DISCORD_MESSAGE_CONTENT_INTENT") }

// botIntents is every gateway intent the bot asks for.
func botIntents() discordgo.Intent {
	intents := discordgo.IntentsGuildMessages | discordgo.IntentsGuilds | discordgo.IntentsDirectMessages |
		// For the server logs: bans, emojis, invites and voice. None of these is privileged.
		discordgo.IntentsGuildBans | discordgo.IntentsGuildEmojis | discordgo.IntentsGuildInvites | discordgo.IntentsGuildVoiceStates
	if memberEventsEnabled() {
		intents |= discordgo.IntentsGuildMembers
	}
	if messageContentEnabled() {
		intents |= discordgo.IntentMessageContent
	}
	return intents
}

// serverEventHandlers are added to every shard.
func serverEventHandlers() []interface{} {
	return append([]interface{}{
		rememberSession,
		handleMemberJoin, handleMemberUpdate, handleMemberLeave,
	}, serverLogHandlers()...)
}

// ============================================================================
// MEMBERS
// ============================================================================

func accountCreated(userID string) time.Time {
	t, err := discordgo.SnowflakeTimestamp(userID)
	if err != nil {
		return time.Time{}
	}
	return t
}

func handleMemberJoin(s *discordgo.Session, m *discordgo.GuildMemberAdd) {
	if m.Member == nil || m.User == nil {
		return
	}
	g := serverSettings(m.GuildID)
	if g == nil {
		return
	}
	count := guildMemberCount(s, m.GuildID)
	if m.User.Bot {
		return
	}
	if g.WelcomeChannel != "" {
		text := renderGreeting(orDefault(g.WelcomeMessage, defaultWelcomeMessage), m.User, guildName(s, m.GuildID), count)
		if err := sendGreeting(s, g.WelcomeChannel, text, m.User.ID); err != nil {
			appLogger.Warnf("Could not post the welcome message in %s: %v", m.GuildID, err)
		}
	}
	// Members who still have to accept the server's rules get their roles once they do.
	if !m.Pending {
		giveAutoRoles(s, m.GuildID, m.User.ID, g.AutoRoles)
	}
}

func handleMemberUpdate(s *discordgo.Session, m *discordgo.GuildMemberUpdate) {
	if m.Member == nil || m.User == nil || m.User.Bot || m.BeforeUpdate == nil {
		return
	}
	if m.BeforeUpdate.Pending && !m.Pending {
		if g := serverSettings(m.GuildID); g != nil {
			giveAutoRoles(s, m.GuildID, m.User.ID, g.AutoRoles)
		}
	}
}

// giveAutoRoles hands out the auto-roles, skipping any that have since become unsafe to give.
func giveAutoRoles(s *discordgo.Session, guildID, userID string, roleIDs []string) {
	if len(roleIDs) == 0 {
		return
	}
	facts, err := loadRoleFacts(s, guildID)
	if err != nil {
		appLogger.Warnf("Auto-roles in %s: %v", guildID, err)
		return
	}
	for _, id := range roleIDs {
		role, ok := facts.Roles[id]
		if !ok {
			continue // deleted
		}
		if why := roleProblem(role, facts); why != "" {
			appLogger.Warnf("Skipping auto-role %s in %s: %s", id, guildID, why)
			continue
		}
		if err := s.GuildMemberRoleAdd(guildID, userID, id, discordgo.WithAuditLogReason(url.PathEscape("Auto-role"))); err != nil {
			appLogger.Warnf("Could not give auto-role %s in %s: %v", id, guildID, err)
		}
	}
}

func handleMemberLeave(s *discordgo.Session, m *discordgo.GuildMemberRemove) {
	if m.Member == nil || m.User == nil {
		return
	}
	g := serverSettings(m.GuildID)
	if g == nil {
		return
	}
	if g.GoodbyeChannel != "" && !m.User.Bot {
		text := renderGreeting(orDefault(g.GoodbyeMessage, defaultGoodbyeMessage), m.User, guildName(s, m.GuildID), guildMemberCount(s, m.GuildID))
		// No ping: they can't see the server any more.
		_, err := s.ChannelMessageSendComplex(g.GoodbyeChannel, &discordgo.MessageSend{
			Content: truncateRunes(text, 2000), AllowedMentions: &discordgo.MessageAllowedMentions{},
		})
		if err != nil {
			appLogger.Warnf("Could not post the goodbye message in %s: %v", m.GuildID, err)
		}
	}
}
