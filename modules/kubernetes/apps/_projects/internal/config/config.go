package config

import (
	"os"
	"strconv"
	"strings"
)

type Config struct {
	UIListen         string
	APIListen        string
	PublicURL        string
	DatabaseURL      string
	Issuer           string
	KeycloakInternal string
	ClientID         string
	ClientSecretFile string
	OperatorSub      string

	// Discord (Phase 3; optional until bot token file exists)
	DiscordBotTokenFile    string
	DiscordAppID           string
	DiscordGuildID         string
	DiscordActiveCategory  string
	DiscordGraveyardCat    string
	DiscordGraveyardMax    int
	DiscordOperatorRoleID  string
	DiscordOperatorIDs     []string

	// Runner mode (`projects runner`)
	ProjectsAPIURL       string
	KeycloakTokenURL     string
	KeycloakTokenPath    string
	HerdrWorkdir         string
	HerdrSpawnScript     string
	StrataMaxConcurrent  int
	P4000MaxConcurrent   int
	CloudMaxConcurrent   int
	RunnerPollIntervalMs int
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envIntOr(k string, def int) int {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func envList(k string) []string {
	var out []string
	for _, p := range strings.Split(os.Getenv(k), ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func LoadServer() Config {
	return Config{
		UIListen:              envOr("PROJECTS_UI_LISTEN", ":8080"),
		APIListen:             envOr("PROJECTS_API_LISTEN", ":8081"),
		PublicURL:             strings.TrimRight(envOr("PROJECTS_PUBLIC_URL", "https://project.shamrock.systems"), "/"),
		DatabaseURL:           os.Getenv("DATABASE_URL"),
		Issuer:                strings.TrimRight(envOr("PROJECTS_ISSUER", "https://id.shamrock.systems/realms/shamrock"), "/"),
		KeycloakInternal:      strings.TrimRight(envOr("PROJECTS_KEYCLOAK_INTERNAL", "http://keycloak-service.keycloak.svc.cluster.local:8080"), "/"),
		ClientID:              envOr("PROJECTS_CLIENT_ID", "projects"),
		ClientSecretFile:      envOr("PROJECTS_CLIENT_SECRET_FILE", "/run/oidc/clientSecret"),
		OperatorSub:           os.Getenv("PROJECTS_OPERATOR_SUB"),
		DiscordBotTokenFile:   os.Getenv("PROJECTS_DISCORD_BOT_TOKEN_FILE"),
		DiscordAppID:          envOr("PROJECTS_DISCORD_APP_ID", "1582674648691114139"),
		DiscordGuildID:        envOr("PROJECTS_DISCORD_GUILD_ID", "1090406981153591307"),
		DiscordActiveCategory: envOr("PROJECTS_DISCORD_ACTIVE_CATEGORY_ID", "1582630696546082856"),
		DiscordGraveyardCat:   envOr("PROJECTS_DISCORD_GRAVEYARD_CATEGORY_ID", "1582672610964283422"),
		DiscordGraveyardMax:   envIntOr("PROJECTS_DISCORD_GRAVEYARD_MAX", 8),
		DiscordOperatorRoleID: envOr("PROJECTS_DISCORD_OPERATOR_ROLE_ID", "1582681391366152343"),
		DiscordOperatorIDs:    envList("PROJECTS_DISCORD_OPERATOR_IDS"),
	}
}

func LoadRunner() Config {
	return Config{
		ProjectsAPIURL:       strings.TrimRight(envOr("PROJECTS_API_URL", "http://projects.projects.svc.cluster.local:8081"), "/"),
		KeycloakTokenURL:     envOr("PROJECTS_KEYCLOAK_TOKEN_URL", "http://keycloak-service.keycloak.svc.cluster.local:8080/realms/shamrock/protocol/openid-connect/token"),
		KeycloakTokenPath:    envOr("PROJECTS_KEYCLOAK_TOKEN_PATH", "/var/run/secrets/keycloak/token"),
		HerdrWorkdir:         envOr("PROJECTS_HERDR_WORKDIR", "/home/shamrock/work/infrastructure"),
		HerdrSpawnScript:     envOr("PROJECTS_HERDR_SPAWN_SCRIPT", "/home/shamrock/.pi/agent/skills/herdr-subagents/scripts/spawn.sh"),
		StrataMaxConcurrent:  envIntOr("PROJECTS_LANE_STRATA_MAX", 1),
		P4000MaxConcurrent:   envIntOr("PROJECTS_LANE_P4000_MAX", 1),
		CloudMaxConcurrent:   envIntOr("PROJECTS_LANE_CLOUD_MAX", 3),
		RunnerPollIntervalMs: envIntOr("PROJECTS_RUNNER_POLL_MS", 2000),
	}
}
