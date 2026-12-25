package main

import (
	"errors"
	"testing"
	"time"

	"github.com/diamondburned/arikawa/v3/api"
	"github.com/diamondburned/arikawa/v3/discord"
	"github.com/diamondburned/arikawa/v3/gateway"
	"github.com/diamondburned/arikawa/v3/state/store"
)

var errChannelNotFound = errors.New("unknown channel")

const (
	testGuild  = discord.GuildID(1)
	roomsCat   = discord.ChannelID(50)
	lobbyID    = discord.ChannelID(1582526033721032755)
	announceID = discord.ChannelID(102)
	lobbyText  = discord.ChannelID(101)
	otherCat   = discord.ChannelID(60)
	otherID    = discord.ChannelID(300)
	userA      = discord.UserID(10)
	userB      = discord.UserID(11)
	modUserID  = discord.UserID(1191762376098316392)
	teamRoleID = discord.RoleID(1581765414562570482)
	modRoleID  = discord.RoleID(1466111840122699892)
)

var now = time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC)

type sentMsg struct {
	channelID discord.ChannelID
	content   string
}

type permCall struct {
	channelID discord.ChannelID
	targetID  discord.Snowflake
	data      api.SetPermissionData
}

type fakeDiscord struct {
	t              *testing.T
	channels       map[discord.ChannelID]discord.Channel
	voice          map[discord.UserID]discord.VoiceState
	members        map[discord.UserID]discord.Member
	created        time.Time
	deleted        []discord.ChannelID
	moves          map[discord.UserID]discord.ChannelID
	failDelete     map[discord.ChannelID]bool
	failGuilds     bool
	voiceCacheCold bool
	messages       []sentMsg
	perms          []permCall
}

func newFakeDiscord(t *testing.T) *fakeDiscord {
	return &fakeDiscord{
		t: t,
		channels: map[discord.ChannelID]discord.Channel{
			roomsCat:   {ID: roomsCat, GuildID: testGuild, Name: "rooms", Type: discord.GuildCategory},
			lobbyID:    {ID: lobbyID, GuildID: testGuild, Name: "join-to-create", Type: discord.GuildVoice, ParentID: roomsCat},
			announceID: {ID: announceID, GuildID: testGuild, Name: "announcements", Type: discord.GuildText, ParentID: roomsCat},
			lobbyText:  {ID: lobbyText, GuildID: testGuild, Name: "how-it-works", Type: discord.GuildText, ParentID: roomsCat},
			otherCat:   {ID: otherCat, GuildID: testGuild, Name: "general", Type: discord.GuildCategory},
			otherID:    {ID: otherID, GuildID: testGuild, Name: "lounge", Type: discord.GuildVoice, ParentID: otherCat},
		},
		voice:      map[discord.UserID]discord.VoiceState{},
		members:    map[discord.UserID]discord.Member{},
		created:    now,
		moves:      map[discord.UserID]discord.ChannelID{},
		failDelete: map[discord.ChannelID]bool{},
	}
}

func (f *fakeDiscord) Channel(id discord.ChannelID) (*discord.Channel, error) {
	c, ok := f.channels[id]
	if !ok {
		return nil, errChannelNotFound
	}
	return &c, nil
}

func (f *fakeDiscord) Channels(guildID discord.GuildID) ([]discord.Channel, error) {
	var out []discord.Channel
	for _, c := range f.channels {
		if c.GuildID == guildID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeDiscord) Guilds() ([]discord.Guild, error) {
	if f.failGuilds {
		return nil, errors.New("gateway is down")
	}
	return []discord.Guild{{ID: testGuild}}, nil
}

func (f *fakeDiscord) Member(_ discord.GuildID, userID discord.UserID) (*discord.Member, error) {
	m, ok := f.members[userID]
	if !ok {
		return &discord.Member{User: discord.User{ID: userID, Username: "tester"}}, nil
	}
	return &m, nil
}

func (f *fakeDiscord) CreateChannel(guildID discord.GuildID, data api.CreateChannelData) (*discord.Channel, error) {
	id := discord.ChannelID(discord.NewSnowflake(f.created))
	f.created = f.created.Add(time.Second)

	c := discord.Channel{
		ID:       id,
		GuildID:  guildID,
		Name:     data.Name,
		Type:     data.Type,
		ParentID: data.CategoryID,
	}
	f.channels[id] = c
	return &c, nil
}

func (f *fakeDiscord) SetPermission(channelID discord.ChannelID, snowflake discord.Snowflake, data api.SetPermissionData) error {
	f.perms = append(f.perms, permCall{
		channelID: channelID,
		targetID:  snowflake,
		data:      data,
	})
	return nil
}

func (f *fakeDiscord) DeleteChannel(id discord.ChannelID, _ api.AuditLogReason) error {
	if f.failDelete[id] {
		return errors.New("500 internal server error")
	}
	if _, ok := f.channels[id]; !ok {
		return errChannelNotFound
	}
	delete(f.channels, id)
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeDiscord) ModifyMember(_ discord.GuildID, userID discord.UserID, data api.ModifyMemberData) error {
	f.moves[userID] = data.VoiceChannel
	return nil
}

func (f *fakeDiscord) VoiceStates(guildID discord.GuildID) ([]discord.VoiceState, error) {
	if f.voiceCacheCold {
		return nil, store.ErrNotFound
	}

	var out []discord.VoiceState
	for _, vs := range f.voice {
		if vs.GuildID == guildID {
			out = append(out, vs)
		}
	}
	return out, nil
}

func (f *fakeDiscord) SendMessage(channelID discord.ChannelID, content string, _ ...discord.Embed) (*discord.Message, error) {
	f.messages = append(f.messages, sentMsg{channelID: channelID, content: content})
	return &discord.Message{ChannelID: channelID, Content: content}, nil
}

func (f *fakeDiscord) exists(id discord.ChannelID) bool {
	_, ok := f.channels[id]
	return ok
}

func (f *fakeDiscord) move(h *handler, user discord.UserID, chID discord.ChannelID) {
	f.t.Helper()

	if chID.IsValid() {
		f.voice[user] = discord.VoiceState{GuildID: testGuild, ChannelID: chID, UserID: user}
	} else {
		delete(f.voice, user)
	}

	roles := []discord.RoleID{}
	if m, ok := f.members[user]; ok {
		roles = m.RoleIDs
	}

	h.onVoiceStateUpdate(&gateway.VoiceStateUpdateEvent{
		VoiceState: discord.VoiceState{
			GuildID:   testGuild,
			ChannelID: chID,
			UserID:    user,
			Member:    &discord.Member{User: discord.User{ID: user, Username: "tester"}, RoleIDs: roles},
		},
	})
}

func testConfig() Config {
	return Config{
		JoinToCreateChannelID: lobbyID,
		AnnounceChannelID:     announceID,
		MentionModerators:     true,
		ModeratorRoleID:       modRoleID,
		NonTeamPrefix:         "❌ NON-Team",
		TeamRoles: map[string]string{
			"1581765414562570482": "Ikari",
		},
		ModeratorAssignments: map[string][]string{
			"1191762376098316392": {"1581765414562570482"},
		},
	}
}

func newTestHandler(f *fakeDiscord) *handler {
	h := newHandler(f, testConfig())
	h.now = func() time.Time { return now }
	h.onGuildCreate(&gateway.GuildCreateEvent{Guild: discord.Guild{ID: testGuild}})
	return h
}

func joinLobby(t *testing.T, f *fakeDiscord, h *handler, user discord.UserID) discord.ChannelID {
	t.Helper()

	f.move(h, user, lobbyID)
	room, ok := f.moves[user]
	if !ok || !room.IsValid() {
		t.Fatalf("user %d was not moved into a room", user)
	}
	f.move(h, user, room)
	return room
}

func TestTeamRoomNameOverwritesAndAnnouncement(t *testing.T) {
	f := newFakeDiscord(t)
	f.members[userA] = discord.Member{
		User:    discord.User{ID: userA, Username: "captain"},
		RoleIDs: []discord.RoleID{teamRoleID},
	}
	h := newTestHandler(f)

	roomID := joinLobby(t, f, h, userA)
	room := f.channels[roomID]

	if room.Name != "Team - Ikari" {
		t.Fatalf("expected room name 'Team - Ikari', got %q", room.Name)
	}

	hasOwner, hasModRole, hasAssignedMod := false, false, false
	for _, p := range f.perms {
		if p.channelID != roomID {
			continue
		}
		if p.data.Type == discord.OverwriteMember && p.targetID == discord.Snowflake(userA) {
			hasOwner = true
		}
		if p.data.Type == discord.OverwriteRole && p.targetID == discord.Snowflake(modRoleID) {
			hasModRole = true
		}
		if p.data.Type == discord.OverwriteMember && p.targetID == discord.Snowflake(modUserID) {
			hasAssignedMod = true
		}
	}

	if !hasOwner || !hasModRole || !hasAssignedMod {
		t.Fatalf("missing overwrites: owner=%v modRole=%v assignedMod=%v", hasOwner, hasModRole, hasAssignedMod)
	}

	if len(f.messages) != 1 || f.messages[0].channelID != announceID {
		t.Fatalf("expected 1 announcement in %d, got %+v", announceID, f.messages)
	}
}

func TestRoomDeletedWhenLastUserLeaves(t *testing.T) {
	f := newFakeDiscord(t)
	h := newTestHandler(f)

	room := joinLobby(t, f, h, userA)
	f.move(h, userA, otherID)

	if f.exists(room) {
		t.Fatalf("room %d survived after last user left", room)
	}
}

func TestSweepCollectsOrphanedRoom(t *testing.T) {
	f := newFakeDiscord(t)
	h := newTestHandler(f)

	room := joinLobby(t, f, h, userA)
	delete(f.voice, userA)

	h.now = func() time.Time { return now.Add(roomGrace) }
	h.sweep()

	if f.exists(room) {
		t.Fatalf("sweep did not delete room %d", room)
	}
}
