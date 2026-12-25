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
	sweepInterval = 5 * time.Minute
	roomGrace     = 2 * time.Minute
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
		log.Fatalln("No $BOT_TOKEN or$DISCORD_BOT_TOKEN given.")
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
	SetPermission(channelID discord.ChannelID, snowflake discord.Snowflake, data api.SetPermissionData) error
	DeleteChannel(id discord.ChannelID, reason api.AuditLogReason) error
	ModifyMember(guildID discord.GuildID, userID discord.UserID, data api.ModifyMemberData) error
	VoiceStates(guildID discord.GuildID) ([]discord.VoiceState, error)
	SendMessage(channelID discord.ChannelID, content string, embeds ...discord.Embed) (*discord.Message, error)
}

type stateClient struct {
	*state.State
}

func (sc stateClient) SetPermission(channelID discord.ChannelID, snowflake discord.Snowflake, data api.SetPermissionData) error {
	return sc.State.SetPermission(channelID, snowflake, data)
}

func (sc stateClient) SendMessage(channelID discord.ChannelID, content string, embeds ...discord.Embed) (*discord.Message, error) {
	return sc.SendMessageComplex(channelID, api.SendMessageData{
		Content: content,
		Embeds:  embeds,
		AllowedMentions: &api.AllowedMentions{
			Parse: []api.AllowedMentionType{
				api.AllowedMentionType("users"),
				api.AllowedMentionType("roles"),
			},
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
