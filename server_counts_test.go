package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bwmarrin/discordgo"
)

// countsDiscord is a pretend Discord with one server, "g", that keeps its channels.
type countsDiscord struct {
	mu       sync.Mutex
	members  []*discordgo.Member // in ID order
	channels []*discordgo.Channel
	noIntent bool // the Server Members intent is off
	fail     map[string]int
	calls    []string // everything that changes something
}

func (f *countsDiscord) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, path, _ := strings.Cut(r.URL.Path, "/api/v"+discordgo.APIVersion)
	call := r.Method + " " + path
	if r.Method != "GET" {
		f.calls = append(f.calls, call)
	}
	if status := f.fail[call]; status != 0 {
		return answer(status, map[string]any{"message": "no", "retry_after": 500}), nil
	}
	id := strings.TrimPrefix(path, "/channels/")
	at := slices.IndexFunc(f.channels, func(c *discordgo.Channel) bool { return c.ID == id })
	switch {
	case call == "GET /guilds/g":
		return answer(200, map[string]any{"id": "g", "approximate_member_count": len(f.members)}), nil
	case call == "GET /guilds/g/members":
		if f.noIntent {
			return answer(403, map[string]any{"message": "Missing Access", "code": discordgo.ErrCodeMissingAccess}), nil
		}
		page := []*discordgo.Member{}
		for _, m := range f.members {
			if m.User.ID > r.URL.Query().Get("after") && len(page) < 1000 {
				page = append(page, m)
			}
		}
		return answer(200, page), nil
	case call == "GET /guilds/g/channels":
		return answer(200, f.channels), nil
	case call == "PATCH /guilds/g/channels":
		var order []struct {
			ID       string
			Position int
		}
		json.NewDecoder(r.Body).Decode(&order)
		for _, o := range order {
			for _, c := range f.channels {
				if c.ID == o.ID {
					c.Position = o.Position
				}
			}
		}
		return answer(204, ""), nil
	case call == "POST /guilds/g/channels":
		var d discordgo.GuildChannelCreateData
		json.NewDecoder(r.Body).Decode(&d)
		c := &discordgo.Channel{ID: fmt.Sprint("new", len(f.calls)), GuildID: "g", Name: d.Name, Type: d.Type, ParentID: d.ParentID,
			Position: d.Position, PermissionOverwrites: d.PermissionOverwrites}
		f.channels = append(f.channels, c)
		return answer(201, c), nil
	case at >= 0 && r.Method == "PATCH":
		var e discordgo.ChannelEdit
		json.NewDecoder(r.Body).Decode(&e)
		if e.Name != "" {
			f.channels[at].Name = e.Name
		}
		if e.ParentID != "" {
			f.channels[at].ParentID = e.ParentID
		}
		return answer(200, f.channels[at]), nil
	case at >= 0 && r.Method == "DELETE":
		f.channels = slices.Delete(f.channels, at, at+1)
		return answer(200, map[string]any{"id": id}), nil
	}
	return answer(404, map[string]any{"message": "not found"}), nil
}

// took is what the bot changed since the last call.
func (f *countsDiscord) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

// names are the names of the channels in the member counts' category, in order.
func (f *countsDiscord) names(c memberCounts) string {
	out := []string{}
	for _, ch := range f.channels {
		if ch.ParentID == c.Category {
			out = append(out, ch.Name)
		}
	}
	return strings.Join(out, ", ")
}

func (f *countsDiscord) join(n int, bot bool) {
	for ; n > 0; n-- {
		f.members = append(f.members, &discordgo.Member{User: &discordgo.User{ID: fmt.Sprintf("%06d", len(f.members)+1), Bot: bot}})
	}
}

// countsServer has 1003 people, 2 bots and one category. The bot's role has the permissions it needs.
func countsServer(t *testing.T) (*discordgo.Session, *countsDiscord) {
	t.Helper()
	old := servers
	servers = newMemServerStore()
	t.Cleanup(func() { servers = old })
	settingsCacheMu.Lock()
	settingsCache = map[string]cachedSettings{}
	settingsCacheMu.Unlock()
	s, err := discordgo.New("Bot test")
	if err != nil {
		t.Fatal(err)
	}
	f := &countsDiscord{fail: map[string]int{}, channels: []*discordgo.Channel{{ID: "cat", GuildID: "g", Name: "General", Type: discordgo.ChannelTypeGuildCategory}}}
	f.join(1003, false)
	f.join(2, true)
	s.Client = &http.Client{Transport: f}
	s.State.User = &discordgo.User{ID: "bot", Bot: true}
	if err := s.State.GuildAdd(&discordgo.Guild{ID: "g", Roles: []*discordgo.Role{{ID: "g"}, {ID: "helper", Permissions: countPermissions}},
		Members: []*discordgo.Member{{GuildID: "g", User: s.State.User, Roles: []string{"helper"}}}}); err != nil {
		t.Fatal(err)
	}
	return s, f
}

func countsOn(t *testing.T, s *discordgo.Session) memberCounts {
	t.Helper()
	if _, err := turnOnCounts(s, "g"); err != nil {
		t.Fatal(err)
	}
	return serverSettings("g").Counts
}

func TestCountsOnAndOff(t *testing.T) {
	s, f := countsServer(t)
	c := countsOn(t, s)
	if got := f.names(c); got != "Members: 1003, Bots: 2, All Members: 1005" {
		t.Fatalf("channels: %s", got)
	}
	for _, ch := range f.channels {
		switch {
		case ch.ID == "cat":
			if ch.Position != 1 {
				t.Errorf("the counts go above the other categories: %d", ch.Position)
			}
			continue
		case ch.ID == c.Category:
			if ch.Position != 0 || ch.Type != discordgo.ChannelTypeGuildCategory {
				t.Errorf("category: %+v", ch)
			}
		case ch.Type != discordgo.ChannelTypeGuildVoice:
			t.Errorf("%s should be a voice channel", ch.Name)
		}
		o := ch.PermissionOverwrites
		if len(o) != 2 || o[0].ID != "g" || o[0].Deny != discordgo.PermissionVoiceConnect || o[1].ID != "bot" || o[1].Allow != countPermissions {
			t.Errorf("%s: members can't join and the bot can: %+v", ch.Name, o)
		}
	}
	if text := describeSettings(serverSettings("g")); !strings.Contains(text, "**Member counts**: <#"+c.Members+">, <#"+c.Bots+">, <#"+c.All+">") {
		t.Errorf("/settings show: %s", text)
	}

	f.took()
	if again := countsOn(t, s); again != c || len(f.took()) != 0 {
		t.Errorf("switching on twice changes nothing: %+v", again)
	}

	if _, err := turnOffCounts(s, "g"); err != nil {
		t.Fatal(err)
	}
	if len(f.channels) != 1 || f.channels[0].ID != "cat" || serverSettings("g").Counts != (memberCounts{}) {
		t.Errorf("left after switching off: %+v", f.channels)
	}
	if said, err := turnOffCounts(s, "g"); err != nil || !strings.Contains(said, "already off") {
		t.Errorf("%s %v", said, err)
	}
}

func TestCountsRefresh(t *testing.T) {
	s, f := countsServer(t)
	c := countsOn(t, s)
	f.took()
	refreshAllCounts(s)
	if got := f.took(); len(got) != 0 {
		t.Errorf("nothing changed, so nothing is renamed: %v", got)
	}
	f.join(1, true)
	refreshAllCounts(s)
	if got := strings.Join(f.took(), ", "); got != "PATCH /channels/"+c.Bots+", PATCH /channels/"+c.All {
		t.Errorf("only the numbers that changed are renamed: %s", got)
	}
	if got := f.names(c); got != "Members: 1003, Bots: 3, All Members: 1006" {
		t.Errorf("channels: %s", got)
	}

	// Too soon for Discord: the bot doesn't wait, and the other channel still changes.
	f.join(1, false)
	f.fail["PATCH /channels/"+c.Members] = 429
	refreshAllCounts(s)
	if got := f.names(c); got != "Members: 1003, Bots: 3, All Members: 1007" {
		t.Errorf("rate limited: %s", got)
	}
	delete(f.fail, "PATCH /channels/"+c.Members)
	refreshAllCounts(s)
	if got := f.names(c); got != "Members: 1004, Bots: 3, All Members: 1007" {
		t.Errorf("the next time: %s", got)
	}

	// The intent is switched off: no old numbers.
	f.noIntent = true
	f.join(1, false)
	refreshAllCounts(s)
	if got := f.names(c); got != "Members: ?, Bots: ?, All Members: 1008" {
		t.Errorf("without the member list: %s", got)
	}

	// Discord having trouble isn't the same as the intent being off.
	f.noIntent = false
	refreshAllCounts(s)
	f.took()
	f.fail["GET /guilds/g/members"] = 500
	refreshAllCounts(s)
	if got := f.took(); len(got) != 0 {
		t.Errorf("a failed count changes nothing: %v", got)
	}
}

func TestCountsRefused(t *testing.T) {
	s, f := countsServer(t)
	f.noIntent = true
	if _, err := turnOnCounts(s, "g"); err == nil || !strings.Contains(err.Error(), "Server Members Intent") {
		t.Errorf("without the intent: %v", err)
	}
	f.noIntent = false
	role, _ := s.State.Role("g", "helper")
	role.Permissions = discordgo.PermissionViewChannel | discordgo.PermissionVoiceConnect
	if _, err := turnOnCounts(s, "g"); err == nil || !strings.Contains(err.Error(), "Manage Channels") {
		t.Errorf("without Manage Channels: %v", err)
	}
	if got := f.took(); len(got) != 0 {
		t.Errorf("nothing should be made: %v", got)
	}
	// Discord refuses to delete: the settings stay, so it can be tried again.
	role.Permissions = countPermissions
	c := countsOn(t, s)
	f.fail["DELETE /channels/"+c.Bots] = 403
	if _, err := turnOffCounts(s, "g"); err == nil {
		t.Error("the refusal should be told")
	}
	if left := serverSettings("g").Counts; left != (memberCounts{Category: c.Category, Bots: c.Bots, All: c.All}) {
		t.Errorf("left: %+v", left)
	}
}

func TestCountsDeletedChannels(t *testing.T) {
	s, f := countsServer(t)
	c := countsOn(t, s)
	drop := func(ids ...string) {
		f.channels = slices.DeleteFunc(f.channels, func(ch *discordgo.Channel) bool { return slices.Contains(ids, ch.ID) })
	}
	drop(c.Bots)
	f.join(1, false)
	refreshAllCounts(s)
	if got := f.names(c); got != "Members: 1004, All Members: 1006" {
		t.Errorf("the others keep counting: %s", got)
	}
	fixed := countsOn(t, s)
	if got := f.names(c); fixed.Category != c.Category || fixed.Members != c.Members || got != "Members: 1004, All Members: 1006, Bots: 2" {
		t.Errorf("only the missing one is made again: %+v, %s", fixed, got)
	}

	// Without its category, the channels are kept and get a new one.
	drop(c.Category)
	for _, ch := range f.channels {
		ch.ParentID = ""
	}
	if c = countsOn(t, s); c.Category == fixed.Category || c.Members != fixed.Members || f.names(c) != "Members: 1004, All Members: 1006, Bots: 2" {
		t.Errorf("a new category: %+v, %s", c, f.names(c))
	}

	// The category stays when staff use it for something else.
	f.channels = append(f.channels, &discordgo.Channel{ID: "extra", ParentID: c.Category, Name: "extra"})
	if said, err := turnOffCounts(s, "g"); err != nil || !strings.Contains(said, "I left the category") || f.names(c) != "extra" {
		t.Errorf("%s, %v, %s", said, err, f.names(c))
	}

	c = countsOn(t, s)
	drop(c.Members, c.Bots, c.All)
	refreshAllCounts(s)
	if left := serverSettings("g").Counts; left != (memberCounts{}) {
		t.Errorf("all three deleted switches the counts off: %+v", left)
	}
}

// The updates must not fill the server logs, even when staff log what bots do.
func TestCountUpdatesAreNotLogged(t *testing.T) {
	s, f := logServer(t)
	f.auditEntry(discordgo.AuditLogActionChannelUpdate, "bot", "voice", "", nil)
	editLogs(t, func(g *guildSettings) {
		g.Logs.Bots = true
		g.Counts = memberCounts{Members: "voice"}
	})
	renamed := func(id, from, to string) {
		logChannelUpdate(s, &discordgo.ChannelUpdate{Channel: &discordgo.Channel{ID: id, GuildID: "g", Name: to},
			BeforeUpdate: &discordgo.Channel{ID: id, GuildID: "g", Name: from}})
	}
	renamed("voice", "Members: 9", "Members: 10")
	renamed("voice", "Members: 10", "Members: ?")
	none(t, f, "a count went up")
	renamed("voice", "Members: 10", "Members: lots")
	one(t, f, "Channel changed")
	renamed("general", "Members: 9", "Members: 10")
	one(t, f, "Channel changed")
}
