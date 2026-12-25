package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	"github.com/diamondburned/arikawa/v3/api"
	"github.com/diamondburned/arikawa/v3/discord"
	"github.com/diamondburned/arikawa/v3/gateway"
	"github.com/diamondburned/arikawa/v3/state"
	"github.com/diamondburned/arikawa/v3/state/store"
	"github.com/diamondburned/arikawa/v3/utils/json/option"
)

const (
	// sweepInterval is how often the bot reconciles Discord against what it
	// should be.
	sweepInterval = 5 * time.Minute

	// roomGrace is how long a freshly created room is left alone. A room is
	// empty for the moment between being created and its member being dragged
	// in, and the sweep must not mistake that for an abandoned room.
	roomGrace = 2 * time.Minute
)

func resolveToken() string {
	if t := strings.TrimSpace(os.Getenv("BOT_TOKEN")); t != "" {
		return t
	}
	return strings.TrimSpace(os.Getenv("DISCORD_BOT_TOKEN"))
}

func main() {
	token := resolveToken()
	if token == "" {
		log.Fatalln("No $BOT_TOKEN or $DISCORD_BOT_TOKEN given.")
	}

	cfgPath := os.Getenv("CONFIG_PATH")
	if cfgPath == "" {
		cfgPath = "config.json"
	}

	cfg, err := loadConfig(cfgPath)
	if err != nil {
		log.Fatalln("Failed to load config:", err)
	}

	s := state.New("Bot " + token)
	s.AddIntents(
		gateway.IntentGuilds |
			gateway.IntentGuildMembers |
			gateway.IntentGuildVoiceStates,
	)

	h := newHandler(s, cfg)

	if os.Getenv("SWEEP_DRY_RUN") != "" {
		h.dryRun = true
		log.Println("SWEEP_DRY_RUN is set: no channel will be deleted, only reported")
	}

	s.AddHandler(h.onReady)
	s.AddHandler(h.onGuildCreate)
	s.AddHandler(h.onVoiceStateUpdate)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	if err := s.Open(ctx); err != nil {
		log.Fatalln("cannot connect:", err)
	}

	go h.sweepEvery(ctx, sweepInterval)

	<-ctx.Done()

	if err := s.Close(); err != nil {
		log.Printf("Failed to gracefully close session: %v", err)
	}
}

type discordClient interface {
	Channel(id discord.ChannelID) (*discord.Channel, error)
	Channels(guildID discord.GuildID) ([]discord.Channel, error)
	Guilds() ([]discord.Guild, error)
	Member(guildID discord.GuildID, userID discord.UserID) (*discord.Member, error)
	CreateChannel(guildID discord.GuildID, data api.CreateChannelData) (*discord.Channel, error)
	DeleteChannel(id discord.ChannelID, reason api.AuditLogReason) error
	ModifyMember(guildID discord.GuildID, userID discord.UserID, data api.ModifyMemberData) error
	VoiceStates(guildID discord.GuildID) ([]discord.VoiceState, error)
	SendMessage(channelID discord.ChannelID, content string, embeds ...discord.Embed) (*discord.Message, error)
}

type stateClient struct {
	*state.State
}

func (sc stateClient) SendMessage(channelID discord.ChannelID, content string, embeds ...discord.Embed) (*discord.Message, error) {
	return sc.SendMessageComplex(channelID, api.SendMessageData{
		Content: content,
		Embeds:  embeds,
		AllowedMentions: &api.AllowedMentions{
			Parse: []api.AllowedMentionType{api.AllowedMentionUsers, api.AllowedMentionRoles},
		},
	})
}

type handler struct {
	s               discordClient
	cfg             Config
	mu              sync.Mutex
	userVoiceStates map[discord.UserID]discord.VoiceState
	seeded          map[discord.GuildID]struct{}
	creatingUsers   map[discord.UserID]struct{}
	ownerRooms      map[discord.UserID]discord.ChannelID
	dryRun          bool
	now             func() time.Time
}

func newHandler(s discordClient, cfg Config) *handler {
	if sc, ok := s.(*state.State); ok {
		s = stateClient{sc}
	}
	return &handler{
		s:               s,
		cfg:             cfg,
		userVoiceStates: make(map[discord.UserID]discord.VoiceState),
		seeded:          make(map[discord.GuildID]struct{}),
		creatingUsers:   make(map[discord.UserID]struct{}),
		ownerRooms:      make(map[discord.UserID]discord.ChannelID),
		now:             time.Now,
	}
}

func (h *handler) onReady(e *gateway.ReadyEvent) {
	h.mu.Lock()
	h.seeded = make(map[discord.GuildID]struct{})
	h.creatingUsers = make(map[discord.UserID]struct{})
	h.mu.Unlock()

	log.Println("connected to the gateway as", e.User.Username)
}

func (h *handler) onGuildCreate(e *gateway.GuildCreateEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.seeded[e.ID] = struct{}{}
}

func (h *handler) isSeeded(guildID discord.GuildID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	_, ok := h.seeded[guildID]
	return ok
}

func (h *handler) onVoiceStateUpdate(evt *gateway.VoiceStateUpdateEvent) {
	h.mu.Lock()
	before := h.userVoiceStates[evt.UserID]
	h.userVoiceStates[evt.UserID] = evt.VoiceState
	seeded := h.seeded[evt.GuildID]

	if before.ChannelID == evt.ChannelID {
		h.mu.Unlock()
		return
	}

	guildID := evt.GuildID
	if !guildID.IsValid() {
		guildID = before.GuildID
	}

	shouldJoin := evt.ChannelID.IsValid() && evt.ChannelID == h.cfg.JoinToCreateChannelID
	var existingRoom discord.ChannelID
	inFlight := false
	if shouldJoin {
		if _, busy := h.creatingUsers[evt.UserID]; busy {
			inFlight = true
		} else if roomID, ok := h.ownerRooms[evt.UserID]; ok {
			existingRoom = roomID
		} else {
			h.creatingUsers[evt.UserID] = struct{}{}
		}
	}

	shouldCleanup := before.ChannelID.IsValid() && before.ChannelID != h.cfg.JoinToCreateChannelID && seeded
	h.mu.Unlock()

	log.Printf("User %s changed voice channel from %s to %s", evt.UserID, before.ChannelID, evt.ChannelID)

	if shouldJoin && !inFlight {
		if existingRoom.IsValid() {
			if _, err := h.s.Channel(existingRoom); err == nil {
				if err := h.s.ModifyMember(guildID, evt.UserID, api.ModifyMemberData{VoiceChannel: existingRoom}); err == nil {
					goto cleanup
				}
			}
			h.mu.Lock()
			delete(h.ownerRooms, evt.UserID)
			h.creatingUsers[evt.UserID] = struct{}{}
			h.mu.Unlock()
		}
		h.onJoin(guildID, evt)
	}

cleanup:
	if shouldCleanup {
		h.cleanUp(guildID, before.ChannelID)
	}
}

func (h *handler) onJoin(guildID discord.GuildID, evt *gateway.VoiceStateUpdateEvent) {
	releaseCreating := func() {
		h.mu.Lock()
		delete(h.creatingUsers, evt.UserID)
		h.mu.Unlock()
	}

	lobby, err := h.s.Channel(evt.ChannelID)
	if err != nil {
		log.Println("Failed to get the joined channel:", err)
		releaseCreating()
		return
	}

	if lobby.Type != discord.GuildVoice || lobby.ID != h.cfg.JoinToCreateChannelID {
		releaseCreating()
		return
	}

	if !lobby.ParentID.IsValid() {
		log.Printf("Refusing to create a room: lobby %s is not in a category", lobby.ID)
		releaseCreating()
		return
	}

	var roleIDs []discord.RoleID
	if evt.Member != nil {
		roleIDs = evt.Member.RoleIDs
	} else if member, err := h.s.Member(guildID, evt.UserID); err == nil {
		roleIDs = member.RoleIDs
	}

	teamRoleID, teamName, isTeam := h.cfg.matchTeam(roleIDs)
	var roomName string
	var mods []discord.UserID
	if isTeam {
		roomName = "Team - " + teamName
		mods = h.cfg.assignedModerators(teamRoleID)
	} else {
		roomName = fmt.Sprintf("%s - %d", h.cfg.NonTeamPrefix, evt.UserID)
	}

	overwrites := h.buildOverwrites(evt.UserID, mods)

	room, err := h.s.CreateChannel(guildID, api.CreateChannelData{
		Name:                 roomName,
		Type:                 discord.GuildVoice,
		CategoryID:           lobby.ParentID,
		PermissionOverwrites: overwrites,
	})
	if err != nil {
		log.Println("Failed to create the temporary room:", err)
		releaseCreating()
		return
	}

	h.mu.Lock()
	h.ownerRooms[evt.UserID] = room.ID
	delete(h.creatingUsers, evt.UserID)
	h.mu.Unlock()

	if err := h.s.ModifyMember(guildID, evt.UserID, api.ModifyMemberData{VoiceChannel: room.ID}); err != nil {
		log.Println("Failed to move the member into the temporary room:", err)
		h.mu.Lock()
		delete(h.ownerRooms, evt.UserID)
		h.mu.Unlock()
		if err := h.s.DeleteChannel(room.ID, "nobody could be moved into it"); err != nil {
			log.Println("Failed to delete the unused temporary room:", err)
		}
		return
	}

	h.announceRoom(room.ID, evt.UserID, roomName, isTeam, mods)
}

func (h *handler) buildOverwrites(ownerID discord.UserID, mods []discord.UserID) []discord.Overwrite {
	overwrites := []discord.Overwrite{
		{
			ID:    discord.Snowflake(ownerID),
			Type:  discord.OverwriteMember,
			Allow: discord.ViewChannel | discord.Connect,
		},
	}

	if h.cfg.ModeratorRoleID.IsValid() {
		overwrites = append(overwrites, discord.Overwrite{
			ID:    discord.Snowflake(h.cfg.ModeratorRoleID),
			Type:  discord.OverwriteRole,
			Allow: discord.ViewChannel | discord.Connect | discord.MoveMembers,
		})
	}

	for _, modID := range mods {
		overwrites = append(overwrites, discord.Overwrite{
			ID:    discord.Snowflake(modID),
			Type:  discord.OverwriteMember,
			Allow: discord.ViewChannel | discord.Connect | discord.MoveMembers,
		})
	}

	return overwrites
}

func (h *handler) announceRoom(roomID discord.ChannelID, ownerID discord.UserID, roomName string, isTeam bool, mods []discord.UserID) {
	if !h.cfg.AnnounceChannelID.IsValid() {
		return
	}

	var parts []string
	parts = append(parts, fmt.Sprintf("🎙️ **%s** (<#%d>) بواسطة <@%d>", roomName, roomID, ownerID))

	if h.cfg.MentionModerators {
		var mentions []string
		if h.cfg.ModeratorRoleID.IsValid() {
			mentions = append(mentions, fmt.Sprintf("<@&%d>", h.cfg.ModeratorRoleID))
		}
		for _, modID := range mods {
			mentions = append(mentions, fmt.Sprintf("<@%d>", modID))
		}
		if len(mentions) > 0 {
			parts = append(parts, "المودريتورز: "+strings.Join(mentions, " "))
		}
	}

	if !isTeam {
		parts = append(parts, "(بدون رول فريق)")
	}

	if _, err := h.s.SendMessage(h.cfg.AnnounceChannelID, strings.Join(parts, "\n")); err != nil {
		log.Println("Failed to send room announcement:", err)
	}
}

func (h *handler) cleanUp(guildID discord.GuildID, channelID discord.ChannelID) {
	if !h.isSeeded(guildID) {
		return
	}

	channel, err := h.s.Channel(channelID)
	if err != nil {
		log.Println("Failed to get the channel the member left:", err)
		return
	}

	lobby, err := h.lobby(guildID)
	if err != nil || lobby == nil {
		return
	}

	if !isTemporaryRoom(channel, lobby) || h.occupied(guildID, channelID) {
		return
	}

	if h.dryRun {
		log.Printf("Would delete the empty temporary room %s (%q)", channel.ID, channel.Name)
		return
	}

	if err := h.s.DeleteChannel(channelID, "the temporary room is empty"); err != nil {
		log.Println("Failed to delete the temporary room:", err)
		return
	}

	h.removeRoomOwner(channelID)
}

func (h *handler) removeRoomOwner(channelID discord.ChannelID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for owner, ch := range h.ownerRooms {
		if ch == channelID {
			delete(h.ownerRooms, owner)
		}
	}
}

func (h *handler) sweepEvery(ctx context.Context, interval time.Duration) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(time.Minute):
	}

	for {
		h.sweep()

		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func (h *handler) sweep() {
	guilds, err := h.s.Guilds()
	if err != nil {
		log.Println("Sweep failed to list the guilds:", err)
		return
	}

	for _, guild := range guilds {
		h.sweepGuild(guild.ID)
	}
}

func (h *handler) sweepGuild(guildID discord.GuildID) {
	if !h.isSeeded(guildID) {
		return
	}

	channels, err := h.s.Channels(guildID)
	if err != nil {
		log.Println("Sweep failed to list the channels:", err)
		return
	}

	lobby := findLobby(channels, h.cfg.JoinToCreateChannelID)
	if lobby == nil {
		log.Printf("Sweep skipped guild %s: lobby channel %s not found", guildID, h.cfg.JoinToCreateChannelID)
		return
	}

	if !lobby.ParentID.IsValid() {
		log.Printf("Sweep skipped guild %s: lobby %s is not in a category", guildID, lobby.ID)
		return
	}

	for i := range channels {
		room := &channels[i]

		if !isTemporaryRoom(room, lobby) {
			continue
		}
		if h.now().Sub(room.ID.Time()) < roomGrace {
			continue
		}
		if h.occupied(guildID, room.ID) {
			continue
		}

		if h.dryRun {
			log.Printf("Sweep would delete the empty temporary room %s (%q), created %s",
				room.ID, room.Name, room.ID.Time().Format(time.RFC3339))
			continue
		}

		log.Printf("Sweep deleting the empty temporary room %s (%q)", room.ID, room.Name)
		if err := h.s.DeleteChannel(room.ID, "the temporary room is empty"); err != nil {
			log.Println("Sweep failed to delete the temporary room:", err)
			continue
		}
		h.removeRoomOwner(room.ID)
	}
}

func (h *handler) lobby(guildID discord.GuildID) (*discord.Channel, error) {
	channels, err := h.s.Channels(guildID)
	if err != nil {
		log.Println("Failed to list the guild channels:", err)
		return nil, err
	}
	return findLobby(channels, h.cfg.JoinToCreateChannelID), nil
}

func findLobby(channels []discord.Channel, lobbyID discord.ChannelID) *discord.Channel {
	for i := range channels {
		if channels[i].Type == discord.GuildVoice && channels[i].ID == lobbyID {
			return &channels[i]
		}
	}
	return nil
}

func isTemporaryRoom(channel, lobby *discord.Channel) bool {
	return channel.Type == discord.GuildVoice &&
		channel.ID != lobby.ID &&
		lobby.ParentID.IsValid() &&
		channel.ParentID == lobby.ParentID
}

func (h *handler) occupied(guildID discord.GuildID, channelID discord.ChannelID) bool {
	states, err := h.s.VoiceStates(guildID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false
		}
		log.Println("Failed to read the voice states:", err)
		return true
	}

	for _, vs := range states {
		if vs.ChannelID == channelID {
			return true
		}
	}
	return false
}

var _ = option.False