package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"

	"github.com/diamondburned/arikawa/v3/discord"
)

type Config struct {
	JoinToCreateChannelID discord.ChannelID     `json:"join_to_create_channel_id"`
	AnnounceChannelID     discord.ChannelID     `json:"announce_channel_id"`
	MentionModerators     bool                  `json:"mention_moderators"`
	ModeratorRoleID       discord.RoleID        `json:"moderator_role_id"`
	NonTeamPrefix         string                `json:"non_team_prefix"`
	TeamRoles             map[string]string     `json:"team_roles"`
	ModeratorAssignments  map[string][]string `json:"moderator_assignments"`
}

func loadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %q: %w", path, err)
	}

	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %q: %w", path, err)
	}

	if cfg.NonTeamPrefix == "" {
		cfg.NonTeamPrefix = "❌ NON-Team"
	}
	if cfg.TeamRoles == nil {
		cfg.TeamRoles = map[string]string{}
	}
	if cfg.ModeratorAssignments == nil {
		cfg.ModeratorAssignments = map[string][]string{}
	}

	return cfg, nil
}

func (c Config) matchTeam(roleIDs []discord.RoleID) (roleID string, teamName string, ok bool) {
	for _, rid := range roleIDs {
		key := strconv.FormatUint(uint64(rid), 10)
		if name, exists := c.TeamRoles[key]; exists {
			return key, name, true
		}
	}
	return "", "", false
}

func (c Config) assignedModerators(teamRoleID string) []discord.UserID {
	var out []discord.UserID
	seen := make(map[discord.UserID]struct{})

	for modIDStr, roles := range c.ModeratorAssignments {
		matched := false
		for _, r := range roles {
			if r == teamRoleID {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}

		parsed, err := strconv.ParseUint(modIDStr, 10, 64)
		if err != nil || parsed == 0 {
			continue
		}
		uid := discord.UserID(parsed)
		if _, dup := seen[uid]; !dup {
			seen[uid] = struct{}{}
			out = append(out, uid)
		}
	}

	return out
}