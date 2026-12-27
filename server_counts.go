package main

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Member counts: a category with three voice channels whose names show how many members,
// bots and both together the server has, like the ServerStats bot. Everyone sees them, and
// only admins could join them (Discord lets Administrator in everywhere).
//
//	/settings counts on:True    make them (or make missing ones again)
//	/settings counts on:False   delete them
//
// Every countsTick the bot counts again and renames the channels whose number changed.
// Discord lets a bot rename a channel only about twice in ten minutes, so they are never
// renamed on every join.
//
// Telling members from bots takes the member list, which Discord only gives to bots with
// the Server Members intent switched on in the Developer Portal. (DISCORD_MEMBERS_INTENT
// isn't needed: that is for join and leave events.) Without it the counts can't be switched
// on, and if it is switched off later the two show "?" rather than an old number.
//
// Staff who delete one of the channels are left alone: the others keep counting, and when
// all three are gone the counts are off.

const (
	countsTick         = 10 * time.Minute
	countsCategoryName = "📊 Server stats"
	countUnknown       = -1
	countPermissions   = int64(discordgo.PermissionViewChannel | discordgo.PermissionVoiceConnect | discordgo.PermissionManageChannels)
)

// memberCounts are the channels made for a server's member counts; all "" is off.
type memberCounts struct {
	Category string `json:"category,omitempty"`
	Members  string `json:"members,omitempty"`
	Bots     string `json:"bots,omitempty"`
	All      string `json:"all,omitempty"`
}

// countChannel is one of the three: what it is called, where its ID is kept and its number.
type countChannel struct {
	Label  string
	ID     *string
	Number func(t memberTally) int
}

// channels are the three count channels, in the order they are shown.
func (c *memberCounts) channels() []countChannel {
	return []countChannel{
		{"Members", &c.Members, func(t memberTally) int { return t.Members }},
		{"Bots", &c.Bots, func(t memberTally) int { return t.Bots }},
		{"All Members", &c.All, func(t memberTally) int { return t.All }},
	}
}

func (c countChannel) name(t memberTally) string {
	if n := c.Number(t); n != countUnknown {
		return fmt.Sprintf("%s: %d", c.Label, n)
	}
	return c.Label + ": ?"
}

// isCountUpdate: a channel got the kind of name the bot gives it, so the server logs leave
// the change out.
func (c *memberCounts) isCountUpdate(channelID, name string) bool {
	for _, ch := range c.channels() {
		if *ch.ID != "" && *ch.ID == channelID {
			number, ok := strings.CutPrefix(name, ch.Label+": ")
			return ok && (number == "?" || (number != "" && strings.Trim(number, "0123456789") == ""))
		}
	}
	return false
}

func (c memberCounts) describe() string {
	ids := []string{}
	for _, ch := range c.channels() {
		if *ch.ID != "" {
			ids = append(ids, "<#"+*ch.ID+">")
		}
	}
	if len(ids) == 0 {
		return "off"
	}
	return strings.Join(ids, ", ")
}

// ============================================================================
// COUNTING
// ============================================================================

type memberTally struct{ Members, Bots, All int } // countUnknown is not known

func isForbidden(err error) bool {
	var rest *discordgo.RESTError
	return errors.As(err, &rest) && rest.Response != nil && rest.Response.StatusCode == http.StatusForbidden
}

// tallyMembers goes through the server's whole member list. Discord refuses (isForbidden)
// when the Server Members intent is off.
func tallyMembers(s *discordgo.Session, guildID string) (memberTally, error) {
	const page = 1000 // Discord's most
	var t memberTally
	after := ""
	for {
		members, err := s.GuildMembers(guildID, after, page)
		if err != nil {
			return memberTally{}, err
		}
		for _, m := range members {
			if m.User.Bot {
				t.Bots++
			} else {
				t.Members++
			}
			after = m.User.ID
		}
		if len(members) < page {
			t.All = t.Members + t.Bots
			return t, nil
		}
	}
}

// tallyWhatWeCan is tallyMembers, or only the total when Discord doesn't give the bot the
// member list.
func tallyWhatWeCan(s *discordgo.Session, guildID string) (memberTally, error) {
	t, err := tallyMembers(s, guildID)
	if !isForbidden(err) {
		return t, err
	}
	g, err := s.GuildWithCounts(guildID)
	if err != nil {
		return memberTally{}, err
	}
	return memberTally{Members: countUnknown, Bots: countUnknown, All: g.ApproximateMemberCount}, nil
}

// ============================================================================
// THE CHANNELS
// ============================================================================

// countsLocks: one change at a time to a server's count channels, so two people switching
// them on together don't make them twice.
var countsLocks sync.Map

func lockCounts(guildID string) (unlock func()) {
	mu, _ := countsLocks.LoadOrStore(guildID, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

func saveCounts(guildID string, c memberCounts) error {
	_, err := editServerSettings(guildID, func(g *guildSettings) error { g.Counts = c; return nil })
	return err
}

func channelsByID(channels []*discordgo.Channel) map[string]*discordgo.Channel {
	out := map[string]*discordgo.Channel{}
	for _, ch := range channels {
		out[ch.ID] = ch
	}
	return out
}

// turnOnCounts makes the category and its three channels. Ones that are still there are kept.
func turnOnCounts(s *discordgo.Session, guildID string) (string, error) {
	defer lockCounts(guildID)()
	for _, p := range []struct {
		bit  int64
		name string
	}{{discordgo.PermissionViewChannel, "View Channels"}, {discordgo.PermissionVoiceConnect, "Connect"}, {discordgo.PermissionManageChannels, "Manage Channels"}} {
		if !botCan(s, guildID, p.bit) {
			return "", userErrorf("I need the **%s** permission to make the count channels and keep them up to date.", p.name)
		}
	}
	tally, err := tallyMembers(s, guildID)
	if isForbidden(err) {
		return "", userErrorf("I can't tell members from bots: Discord doesn't let me see the member list. The bot's host must turn on the " +
			"Server Members Intent (Discord Developer Portal > Bot > Privileged Gateway Intents). Then run this again.")
	}
	if err != nil {
		return "", err
	}
	g, err := servers.Settings(guildID)
	if err != nil {
		return "", err
	}
	list, err := s.GuildChannels(guildID)
	if err != nil {
		return "", err
	}
	counts, there := g.Counts, channelsByID(list)
	makeErr := makeCountChannels(s, guildID, &counts, there, tally)
	// Saved even when Discord stopped partway, so what was made is used the next time.
	if err := saveCounts(guildID, counts); err != nil {
		removeCountChannels(s, &counts, func(id string) bool { return there[id] == nil })
		return "", err
	}
	if makeErr != nil {
		var rest *discordgo.RESTError
		if errors.As(makeErr, &rest) && rest.Message != nil && rest.Message.Code == discordgo.ErrCodeMaximumNumberOfGuildChannelsReached {
			return "", userErrorf("The server is at Discord's limit of %d channels. Delete some and run this again.", guildChannelLimit)
		}
		return "", discordRefusal("make the count channels", makeErr)
	}
	renameCountChannels(s, guildID, &counts, there, tally)
	return fmt.Sprintf("The member counts are on: %s. I count again every %d minutes. You can drag the category wherever you like.",
		counts.describe(), int(countsTick.Minutes())), nil
}

// makeCountChannels makes whichever of the category and channels aren't there, and puts
// their IDs in counts.
func makeCountChannels(s *discordgo.Session, guildID string, counts *memberCounts, there map[string]*discordgo.Channel, tally memberTally) error {
	overwrites := []*discordgo.PermissionOverwrite{
		{ID: guildID, Type: discordgo.PermissionOverwriteTypeRole, Deny: discordgo.PermissionVoiceConnect},
		// Discord lets the bot rename a voice channel only when it may connect to it.
		{ID: s.State.User.ID, Type: discordgo.PermissionOverwriteTypeMember, Allow: countPermissions},
	}
	reason := discordgo.WithAuditLogReason("Member counts")
	if there[counts.Category] == nil {
		category, err := s.GuildChannelCreateComplex(guildID, discordgo.GuildChannelCreateData{
			Name: countsCategoryName, Type: discordgo.ChannelTypeGuildCategory, PermissionOverwrites: overwrites}, reason)
		if err != nil {
			return err
		}
		counts.Category = category.ID
		moveCategoryToTop(s, guildID, category.ID, there)
	}
	for n, ch := range counts.channels() {
		if now := there[*ch.ID]; now != nil {
			if now.ParentID == "" { // its category was deleted
				if _, err := s.ChannelEdit(now.ID, &discordgo.ChannelEdit{ParentID: counts.Category}, reason); err != nil {
					return err
				}
			}
			continue
		}
		made, err := s.GuildChannelCreateComplex(guildID, discordgo.GuildChannelCreateData{
			Name: ch.name(tally), Type: discordgo.ChannelTypeGuildVoice, ParentID: counts.Category, Position: n + 1, PermissionOverwrites: overwrites}, reason)
		if err != nil {
			return err
		}
		*ch.ID = made.ID
	}
	return nil
}

// moveCategoryToTop puts a new category above the others (Discord adds it at the bottom).
// Staff can also drag it, so failing is no problem.
func moveCategoryToTop(s *discordgo.Session, guildID, categoryID string, there map[string]*discordgo.Channel) {
	others := []*discordgo.Channel{}
	for _, ch := range there {
		if ch.Type == discordgo.ChannelTypeGuildCategory {
			others = append(others, ch)
		}
	}
	sort.Slice(others, func(a, b int) bool {
		if others[a].Position != others[b].Position {
			return others[a].Position < others[b].Position
		}
		return accountCreated(others[a].ID).Before(accountCreated(others[b].ID))
	})
	order := []*discordgo.Channel{{ID: categoryID, Position: 0}}
	for n, ch := range others {
		order = append(order, &discordgo.Channel{ID: ch.ID, Position: n + 1})
	}
	if err := s.GuildChannelsReorder(guildID, order); err != nil {
		appLogger.Debugf("Could not move the member counts to the top in %s: %v", guildID, err)
	}
}

// renameCountChannels renames the channels whose number changed. there is how they are now.
func renameCountChannels(s *discordgo.Session, guildID string, counts *memberCounts, there map[string]*discordgo.Channel, tally memberTally) {
	for _, ch := range counts.channels() {
		now := there[*ch.ID]
		if now == nil || now.Name == ch.name(tally) {
			continue
		}
		// When Discord says it's too soon, the next tick tries again; waiting would hold everything up for minutes.
		_, err := s.ChannelEdit(*ch.ID, &discordgo.ChannelEdit{Name: ch.name(tally)},
			discordgo.WithRetryOnRatelimit(false), discordgo.WithAuditLogReason("Member counts"))
		if err != nil {
			appLogger.Warnf("Could not update the member count %s in %s: %v", *ch.ID, guildID, err)
		}
	}
}

// removeCountChannels deletes the channels, and then the category, that pick chooses, and
// clears them in counts. It stops at the first one Discord refuses to delete.
func removeCountChannels(s *discordgo.Session, counts *memberCounts, pick func(id string) bool) error {
	ids := []*string{}
	for _, ch := range counts.channels() {
		ids = append(ids, ch.ID)
	}
	for _, id := range append(ids, &counts.Category) {
		if *id == "" || !pick(*id) {
			continue
		}
		if _, err := s.ChannelDelete(*id, discordgo.WithAuditLogReason("Member counts switched off")); err != nil && !isNotFound(err) {
			return err
		}
		*id = ""
	}
	return nil
}

// turnOffCounts deletes the channels. The category stays when staff put other channels in it.
func turnOffCounts(s *discordgo.Session, guildID string) (string, error) {
	defer lockCounts(guildID)()
	g, err := servers.Settings(guildID)
	if err != nil {
		return "", err
	}
	if g.Counts == (memberCounts{}) {
		return "The member counts are already off.", nil
	}
	list, err := s.GuildChannels(guildID)
	if err != nil {
		return "", err
	}
	counts, shared := g.Counts, false
	for _, ch := range list {
		if ch.ParentID != "" && ch.ParentID == counts.Category && ch.ID != counts.Members && ch.ID != counts.Bots && ch.ID != counts.All {
			shared = true
		}
	}
	refused := removeCountChannels(s, &counts, func(id string) bool { return id != counts.Category || !shared })
	if refused == nil {
		counts = memberCounts{}
	}
	if err := saveCounts(guildID, counts); err != nil {
		return "", err
	}
	if refused != nil {
		return "", discordRefusal("delete all the count channels", refused)
	}
	if shared {
		return "The member counts are off and their channels are deleted. I left the category, because it has other channels in it.", nil
	}
	return "The member counts are off and their channels are deleted.", nil
}

// ============================================================================
// KEEPING THEM UP TO DATE
// ============================================================================

func countsLoop() {
	for {
		if CommandManager != nil && CommandManager.getShuttingDown() {
			return
		}
		if s := currentSession(); s != nil && servers != nil {
			refreshAllCounts(s)
		}
		time.Sleep(countsTick)
	}
}

func refreshAllCounts(s *discordgo.Session) {
	guilds, err := servers.CountGuilds()
	if err != nil {
		appLogger.Warnf("Could not read which servers have member counts: %v", err)
		return
	}
	for _, id := range guilds {
		if err := refreshCounts(s, id); isForbidden(err) || isNotFound(err) {
			appLogger.Debugf("Not updating the member counts in %s, the bot isn't in it: %v", id, err)
		} else if err != nil {
			appLogger.Warnf("Could not update the member counts in %s: %v", id, err)
		}
	}
}

// refreshCounts counts a server's members again and updates its channels.
func refreshCounts(s *discordgo.Session, guildID string) error {
	defer lockCounts(guildID)()
	g, err := servers.Settings(guildID)
	if err != nil {
		return err
	}
	if g.Counts == (memberCounts{}) {
		return nil // switched off just now
	}
	list, err := s.GuildChannels(guildID)
	if err != nil {
		return err
	}
	counts, there := g.Counts, channelsByID(list)
	if there[counts.Members] == nil && there[counts.Bots] == nil && there[counts.All] == nil {
		appLogger.Infof("The member count channels in %s were deleted, so they are off now", guildID)
		return saveCounts(guildID, memberCounts{})
	}
	tally, err := tallyWhatWeCan(s, guildID)
	if err != nil {
		return err
	}
	renameCountChannels(s, guildID, &counts, there, tally)
	return nil
}
