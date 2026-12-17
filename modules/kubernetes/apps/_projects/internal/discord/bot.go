package discord

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

var slugSanitizeRe = regexp.MustCompile(`[^a-z0-9-]+`)

func SanitizeChannelName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "_", "-")
	s = strings.ReplaceAll(s, " ", "-")
	s = slugSanitizeRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if s == "" {
		s = "channel"
	}
	if len(s) > 85 {
		s = s[:85]
	}
	return s
}

func DeadChannelName(channelID, slug string) string {
	h := sha256.Sum256([]byte(channelID + ":" + slug))
	short := hex.EncodeToString(h[:3])
	base := SanitizeChannelName(slug)
	name := fmt.Sprintf("dead-%s-%s", short, base)
	if len(name) > 100 {
		name = name[:100]
	}
	return name
}

type ChannelManager interface {
	Enabled() bool
	EnsureChannel(ctx context.Context, ownerType model.ChannelOwnerType, ownerID, slug, topic string) (model.ChannelBinding, error)
	ArchiveChannel(ctx context.Context, ownerType model.ChannelOwnerType, ownerID string) error
	PostToChannel(ctx context.Context, binding model.ChannelBinding, ownerType model.ChannelOwnerType, ownerID string, actorID *string, assumedRole, sessionID, authorDisplay string, trust model.TrustTier, content string, pingOperator bool, embed *MessageEmbed) (model.ChannelMessage, error)
}

type MessageEmbed struct {
	Title       string
	URL         string
	Description string
	Color       int
}

type Bot struct {
	cfg   config.Config
	store *store.Store
	// Dispatch resolves /run's backend; set before Start.
	Dispatch *dispatch.Dispatcher

	mu        sync.RWMutex
	session   *discordgo.Session
	botUserID string

	// api is the transport for channel, thread, webhook and message calls;
	// it is set to session on connect so tests can substitute a fake.
	api discordAPI

	webhookMu  sync.Mutex
	webhooks   map[string]*discordgo.Webhook // channelID -> webhook
	webhookIDs map[string]bool               // webhookID -> true (ignore own echoes)

	// presenceWake is a one-slot wake-up for the presence refresh loop; run
	// changes, even bursts of them, collapse into one pending refresh.
	presenceWake chan struct{}
}

func New(cfg config.Config, st *store.Store) *Bot {
	return &Bot{
		cfg:          cfg,
		store:        st,
		webhooks:     make(map[string]*discordgo.Webhook),
		webhookIDs:   make(map[string]bool),
		presenceWake: make(chan struct{}, 1),
	}
}

// PresenceStatus maps the current runs to the bot's Discord presence text:
// "Orchestrating" while an orchestrator run is active (it takes precedence
// over whatever agents it dispatched), "Running N agents" (singular for one)
// when only agent runs are active, and "Idle" when nothing is running. Runs in
// a terminal status are ignored, so callers may pass an unfiltered listing.
func PresenceStatus(runs []model.AgentRun) string {
	agents := 0
	for _, r := range runs {
		if !r.Status.IsActive() {
			continue
		}
		if r.AssumedRole == "orchestrator" {
			return "Orchestrating"
		}
		agents++
	}
	switch agents {
	case 0:
		return "Idle"
	case 1:
		return "Running 1 agent"
	default:
		return fmt.Sprintf("Running %d agents", agents)
	}
}

// notifyPresenceChange wakes the presence refresh loop without blocking.
// Extra notifications while one is already pending are dropped: the loop
// re-reads live state when it wakes.
func (b *Bot) notifyPresenceChange() {
	select {
	case b.presenceWake <- struct{}{}:
	default:
	}
}

// backendHelp describes /run's backend option from the model catalog.
func (b *Bot) backendHelp() string {
	ids := []string{"auto (default)"}
	if b.Dispatch != nil && b.Dispatch.Catalog() != nil {
		for _, m := range b.Dispatch.Catalog().Models {
			ids = append(ids, m.ID)
		}
	}
	return clipStr("Model: "+strings.Join(ids, ", ")+", or a backend spec", 100)
}

func (b *Bot) Enabled() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.session != nil
}

func (b *Bot) Start(ctx context.Context) {
	if b.cfg.DiscordBotTokenFile == "" {
		slog.Info("discord: bot token file not configured; running without Discord gateway")
		return
	}
	for {
		tokBytes, err := os.ReadFile(b.cfg.DiscordBotTokenFile)
		tok := strings.TrimSpace(string(tokBytes))
		if err != nil || tok == "" {
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
				continue
			}
		}
		if err := b.connect(ctx, tok); err != nil {
			slog.Warn("discord: connect failed, retrying", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
				continue
			}
		}
		<-ctx.Done()
		b.close()
		return
	}
}

func (b *Bot) connect(ctx context.Context, token string) error {
	intents := discordgo.IntentsGuilds | discordgo.IntentsGuildMessages | discordgo.IntentsMessageContent
	err := b.openWithIntents(token, intents)
	if err != nil && strings.Contains(err.Error(), "4014") {
		slog.Warn("discord: Message Content Intent disallowed by Discord portal; falling back without IntentsMessageContent (enable Message Content Intent in Discord Developer Portal for full chat ingestion)")
		intents = discordgo.IntentsGuilds | discordgo.IntentsGuildMessages
		err = b.openWithIntents(token, intents)
	}
	if err != nil {
		return err
	}
	if b.store != nil {
		b.store.SetRunsChangedHook(b.notifyPresenceChange)
	}
	go b.ensureProjectChannels(ctx)
	go b.runPresenceLoop(ctx)
	return nil
}

// Presence refresh timing. Discord accepts only a few gateway presence
// updates per minute (clients are limited to about one per 15s, and excess
// updates can get the gateway connection closed), so writes are spaced at
// least presenceMinInterval apart; state changes in between coalesce and
// the latest state is sent once the interval passes. A fallback ticker
// re-reads run state even if no store hook fired, and an occasional resync
// re-sends an unchanged status so a resumed gateway session can't keep a
// stale activity.
const (
	presenceMinInterval    = 30 * time.Second
	presenceMinCheck       = 5 * time.Second
	presencePollInterval   = 60 * time.Second
	presenceResyncInterval = 15 * time.Minute
)

func (b *Bot) runPresenceLoop(ctx context.Context) {
	if b.store == nil {
		return
	}
	ticker := time.NewTicker(presencePollInterval)
	defer ticker.Stop()

	var (
		lastText  string
		lastSent  time.Time
		lastCheck time.Time
	)
	// wait sleeps for d, returning false if the context ends first. Wakes
	// that arrive meanwhile are dropped: the caller re-reads live state.
	wait := func(d time.Duration) bool {
		if d <= 0 {
			return ctx.Err() == nil
		}
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			select {
			case <-b.presenceWake:
			default:
			}
			return true
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-b.presenceWake:
		}
		if !wait(presenceMinCheck - time.Since(lastCheck)) {
			return
		}
		if !wait(presenceMinInterval - time.Since(lastSent)) {
			return
		}
		lastCheck = time.Now()

		runs, err := b.store.ListRunsFiltered(ctx, store.RunFilter{ActiveOnly: true, Limit: 200})
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("discord: presence state read failed", "err", err)
			}
			continue
		}
		text := PresenceStatus(runs)
		if text == lastText && time.Since(lastSent) < presenceResyncInterval {
			continue
		}
		s, err := b.sess()
		if err != nil {
			continue
		}
		// Bots can't show Discord's activity type 4 (custom status); the
		// "Playing <text>" activity is the closest presence bots render.
		if err := s.UpdateGameStatus(0, text); err != nil {
			if ctx.Err() == nil {
				slog.Warn("discord: presence update failed", "err", err)
			}
			continue
		}
		lastText = text
		lastSent = time.Now()
	}
}

// ensureProjectChannels reconciles Discord channels for active projects whose
// auto_create_channel is enabled (such as the seeded infrastructure project,
// which is created during startup migration before the Discord gateway connects).
func (b *Bot) ensureProjectChannels(ctx context.Context) {
	projects, err := b.store.ListProjects(ctx, false)
	if err != nil {
		slog.Warn("discord: failed to list projects for channel reconciliation", "err", err)
		return
	}
	for _, p := range projects {
		if !p.AutoCreateChannel || p.DiscordChannelID != "" {
			continue
		}
		topic := p.Name
		if b.cfg.PublicURL != "" {
			topic = b.cfg.PublicURL + "/projects/" + p.Slug
		}
		if ch, err := b.EnsureChannel(ctx, model.OwnerProject, p.ID, p.Slug, topic); err != nil {
			slog.Warn("discord: failed to ensure project channel", "project", p.Slug, "err", err)
		} else {
			slog.Info("discord: ensured project channel", "project", p.Slug, "channel_id", ch.DiscordChannelID, "name", ch.Slug)
		}
	}
}

func (b *Bot) openWithIntents(token string, intents discordgo.Intent) error {
	dg, err := discordgo.New("Bot " + token)
	if err != nil {
		return err
	}
	dg.Identify.Intents = intents

	dg.AddHandler(b.onMessageCreate)
	dg.AddHandler(b.onMessageUpdate)
	dg.AddHandler(b.onMessageDelete)
	dg.AddHandler(b.onChannelDelete)
	dg.AddHandler(b.onInteraction)

	if err := dg.Open(); err != nil {
		return err
	}

	b.mu.Lock()
	b.session = dg
	b.api = dg
	if dg.State != nil && dg.State.User != nil {
		b.botUserID = dg.State.User.ID
	}
	b.mu.Unlock()

	if err := b.registerCommands(dg); err != nil {
		slog.Warn("discord: failed to register slash commands", "err", err)
	}
	slog.Info("discord: gateway connected", "guild", b.cfg.DiscordGuildID, "active_cat", b.cfg.DiscordActiveCategory, "message_content_intent", intents&discordgo.IntentsMessageContent != 0)
	return nil
}

func (b *Bot) close() {
	if b.store != nil {
		b.store.SetRunsChangedHook(nil)
	}
	b.mu.Lock()
	s := b.session
	b.session = nil
	b.api = nil
	b.mu.Unlock()
	if s != nil {
		_ = s.Close()
	}
}

func (b *Bot) sess() (*discordgo.Session, error) {
	b.mu.RLock()
	s := b.session
	b.mu.RUnlock()
	if s == nil {
		return nil, errors.New("discord bot is not connected")
	}
	return s, nil
}

// transport returns the Discord API transport for channel, thread, webhook
// and message calls. In production it is the gateway session; tests may set
// api to a recording fake instead.
func (b *Bot) transport() (discordAPI, error) {
	b.mu.RLock()
	api := b.api
	s := b.session
	b.mu.RUnlock()
	if api != nil {
		return api, nil
	}
	if s == nil {
		return nil, errors.New("discord bot is not connected")
	}
	return s, nil
}

func (b *Bot) EnsureChannel(ctx context.Context, ownerType model.ChannelOwnerType, ownerID, slug, topic string) (model.ChannelBinding, error) {
	if existing, err := b.store.GetActiveBinding(ctx, ownerType, ownerID); err == nil {
		return existing, nil
	}
	s, err := b.transport()
	if err != nil {
		return model.ChannelBinding{}, err
	}
	name := SanitizeChannelName(slug)
	ch, err := s.GuildChannelCreateComplex(b.cfg.DiscordGuildID, discordgo.GuildChannelCreateData{
		Name:     name,
		Type:     discordgo.ChannelTypeGuildText,
		Topic:    topic,
		ParentID: b.cfg.DiscordActiveCategory,
	})
	if err != nil {
		return model.ChannelBinding{}, fmt.Errorf("discord create channel: %w", err)
	}
	return b.store.CreateChannelBinding(ctx, model.ChannelBinding{
		OwnerType:         ownerType,
		OwnerID:           ownerID,
		DiscordGuildID:    b.cfg.DiscordGuildID,
		DiscordChannelID:  ch.ID,
		DiscordCategoryID: b.cfg.DiscordActiveCategory,
		Slug:              name,
	})
}

func (b *Bot) ArchiveChannel(ctx context.Context, ownerType model.ChannelOwnerType, ownerID string) error {
	binding, err := b.store.GetActiveBinding(ctx, ownerType, ownerID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	s, err := b.sess()
	if err != nil {
		return err
	}

	deadName := DeadChannelName(binding.DiscordChannelID, binding.Slug)
	// Lock channel read-only for @everyone (GuildID == @everyone role ID).
	_ = s.ChannelPermissionSet(binding.DiscordChannelID, binding.DiscordGuildID, discordgo.PermissionOverwriteTypeRole, 0, discordgo.PermissionSendMessages)
	if _, err := s.ChannelEdit(binding.DiscordChannelID, &discordgo.ChannelEdit{
		Name:     deadName,
		ParentID: b.cfg.DiscordGraveyardCat,
	}); err != nil {
		return fmt.Errorf("discord move to graveyard: %w", err)
	}
	if err := b.store.MarkBindingArchived(ctx, binding.ID, b.cfg.DiscordGraveyardCat, deadName); err != nil {
		return err
	}

	// Enforce rolling FIFO cap in graveyard category.
	archived, err := b.store.ListArchivedBindings(ctx, b.cfg.DiscordGraveyardCat)
	if err != nil {
		return err
	}
	maxGraveyard := b.cfg.DiscordGraveyardMax
	if maxGraveyard <= 0 {
		maxGraveyard = 8
	}
	for len(archived) > maxGraveyard {
		oldest := archived[0]
		archived = archived[1:]
		if _, err := s.ChannelDelete(oldest.DiscordChannelID); err != nil {
			slog.Warn("discord: failed to evict oldest graveyard channel", "channel", oldest.DiscordChannelID, "err", err)
		}
		_ = b.store.MarkBindingDetachedByChannelID(ctx, oldest.DiscordChannelID, "deleted")
	}
	return nil
}

func (b *Bot) ensureWebhook(s discordAPI, channelID string) (*discordgo.Webhook, error) {
	b.webhookMu.Lock()
	if wh, ok := b.webhooks[channelID]; ok {
		b.webhookMu.Unlock()
		return wh, nil
	}
	b.webhookMu.Unlock()

	existing, err := s.ChannelWebhooks(channelID)
	if err == nil {
		for _, wh := range existing {
			if wh.Name == "shamrock-projects" && wh.Token != "" {
				b.webhookMu.Lock()
				b.webhooks[channelID] = wh
				b.webhookIDs[wh.ID] = true
				b.webhookMu.Unlock()
				return wh, nil
			}
		}
	}
	wh, err := s.WebhookCreate(channelID, "shamrock-projects", "")
	if err != nil {
		return nil, err
	}
	b.webhookMu.Lock()
	b.webhooks[channelID] = wh
	b.webhookIDs[wh.ID] = true
	b.webhookMu.Unlock()
	return wh, nil
}

// sessionAvatarBase is DiceBear's Landscape style (CC0), served by its
// public HTTP API. The major version is pinned because a new DiceBear major
// may draw a different picture for the same seed. PNG, not SVG: Discord does
// not render SVG avatars. (The style is "landscape", singular; the
// "landscapes" path 404s on every API version, checked 2026-12-16.)
const sessionAvatarBase = "https://api.dicebear.com/11.x/landscape/png"

// SessionAvatarURL returns the webhook avatar for posts made by one agent
// session: a DiceBear Landscape picture seeded by the session id (for runs,
// the run id), so a session always shows the same picture and different runs
// are told apart at a glance. The URL is a pure function of the id, with no
// state to keep. An empty session (a human posting through MCP or the UI)
// returns "", which leaves the webhook's default icon.
func SessionAvatarURL(sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	q := url.Values{}
	q.Set("seed", sessionID)
	q.Set("size", "128")
	return sessionAvatarBase + "?" + q.Encode()
}

func (b *Bot) PostToChannel(
	ctx context.Context,
	binding model.ChannelBinding,
	ownerType model.ChannelOwnerType,
	ownerID string,
	actorID *string,
	assumedRole, sessionID, authorDisplay string,
	trust model.TrustTier,
	content string,
	pingOperator bool,
	embed *MessageEmbed,
) (model.ChannelMessage, error) {
	var sidPtr *string
	if sessionID != "" {
		sidPtr = &sessionID
	}
	var bindPtr *string
	if binding.ID != "" {
		bindPtr = &binding.ID
	}

	var discordMsgID *string
	if s, err := b.transport(); err == nil && binding.DiscordChannelID != "" && binding.Managed {
		allowed := &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}
		fullContent := content
		if pingOperator {
			var pings []string
			if b.cfg.DiscordOperatorRoleID != "" {
				allowed.Roles = []string{b.cfg.DiscordOperatorRoleID}
				pings = append(pings, "<@&"+b.cfg.DiscordOperatorRoleID+">")
			}
			if len(b.cfg.DiscordOperatorIDs) > 0 {
				allowed.Users = b.cfg.DiscordOperatorIDs
				for _, id := range b.cfg.DiscordOperatorIDs {
					pings = append(pings, "<@"+id+">")
				}
			}
			if len(pings) > 0 {
				fullContent = strings.Join(pings, " ") + " " + fullContent
			}
		}

		var embeds []*discordgo.MessageEmbed
		if embed != nil {
			embeds = append(embeds, &discordgo.MessageEmbed{
				Title:       embed.Title,
				URL:         embed.URL,
				Description: embed.Description,
				Color:       embed.Color,
			})
		}

		if wh, whErr := b.ensureWebhook(s, binding.DiscordChannelID); whErr == nil {
			msg, err := s.WebhookExecute(wh.ID, wh.Token, true, &discordgo.WebhookParams{
				Username:        clipStr(authorDisplay, 80),
				AvatarURL:       SessionAvatarURL(sessionID),
				Content:         clipStr(fullContent, 1950),
				Embeds:          embeds,
				AllowedMentions: allowed,
			})
			if err == nil && msg != nil {
				discordMsgID = &msg.ID
			} else if err != nil {
				slog.Warn("discord: webhook post failed", "channel", binding.DiscordChannelID, "err", err)
			}
		} else {
			msg, err := s.ChannelMessageSendComplex(binding.DiscordChannelID, &discordgo.MessageSend{
				Content:         clipStr(fmt.Sprintf("**%s**: %s", authorDisplay, fullContent), 1950),
				Embeds:          embeds,
				AllowedMentions: allowed,
			})
			if err == nil && msg != nil {
				discordMsgID = &msg.ID
			}
		}
	}

	return b.store.AppendMessage(ctx, model.ChannelMessage{
		BindingID:        bindPtr,
		OwnerType:        ownerType,
		OwnerID:          ownerID,
		Source:           "mcp",
		DiscordMessageID: discordMsgID,
		ActorPrincipalID: actorID,
		AssumedRole:      assumedRole,
		SessionID:        sidPtr,
		AuthorDisplay:    authorDisplay,
		TrustTier:        trust,
		Content:          content,
	})
}

// ── Gateway Event Handlers ───────────────────────────────────────────────────

func (b *Bot) onMessageCreate(s *discordgo.Session, m *discordgo.MessageCreate) {
	if m.Author == nil || m.GuildID != b.cfg.DiscordGuildID {
		return
	}
	if m.Author.ID == b.botUserID {
		return
	}
	b.webhookMu.Lock()
	isOwnWebhook := b.webhookIDs[m.WebhookID]
	b.webhookMu.Unlock()
	if isOwnWebhook {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	binding, err := b.store.GetBindingByChannelID(ctx, m.ChannelID)
	if err != nil || !binding.Managed {
		return
	}
	trust := model.TrustForeign
	var actorID *string
	display := m.Author.Username
	var memberRoles []string
	if m.Member != nil {
		memberRoles = m.Member.Roles
	}
	if b.isOperatorActor(m.Author.ID, memberRoles) {
		trust = model.TrustOperator
	}
	if p, err := b.store.GetPrincipalByDiscordID(ctx, m.Author.ID); err == nil {
		actorID = &p.ID
		trust = p.TrustTier
		if p.DisplayName != "" {
			display = p.DisplayName
		}
	}
	msgID := m.ID
	_, _ = b.store.AppendMessage(ctx, model.ChannelMessage{
		BindingID:        &binding.ID,
		OwnerType:        binding.OwnerType,
		OwnerID:          binding.OwnerID,
		Source:           "discord",
		DiscordMessageID: &msgID,
		ActorPrincipalID: actorID,
		AuthorDisplay:    display,
		TrustTier:        trust,
		Content:          m.Content,
	})
}

func (b *Bot) onMessageUpdate(s *discordgo.Session, m *discordgo.MessageUpdate) {
	if m.GuildID != b.cfg.DiscordGuildID || m.Content == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = b.store.UpdateMessageByDiscordID(ctx, m.ID, m.Content)
}

func (b *Bot) onMessageDelete(s *discordgo.Session, m *discordgo.MessageDelete) {
	if m.GuildID != b.cfg.DiscordGuildID {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = b.store.SoftDeleteMessageByDiscordID(ctx, m.ID)
}

func (b *Bot) onChannelDelete(s *discordgo.Session, c *discordgo.ChannelDelete) {
	if c.GuildID != b.cfg.DiscordGuildID {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = b.store.MarkBindingDetachedByChannelID(ctx, c.ID, "deleted")
}

// ── Slash Commands & 0/1/N Steering ──────────────────────────────────────────

func (b *Bot) registerCommands(s *discordgo.Session) error {
	cmds := []*discordgo.ApplicationCommand{
		{
			Name:        "sessions",
			Description: "List active herdr sessions attached to this channel",
		},
		{
			Name:        "run",
			Description: "Start a new herdr agent session attached to this channel",
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionString, Name: "prompt", Description: "Task prompt for the agent", Required: true},
				{Type: discordgo.ApplicationCommandOptionString, Name: "ticket", Description: "Optional ticket key (e.g. INFRA-42)"},
				{Type: discordgo.ApplicationCommandOptionString, Name: "role", Description: "Virtual assumed role (worker | orchestrator | reviewer)"},
				{Type: discordgo.ApplicationCommandOptionString, Name: "backend", Description: b.backendHelp()},
			},
		},
		{
			Name:        "steer",
			Description: "Send steering instructions to an attached herdr session",
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionString, Name: "message", Description: "Instruction to send", Required: true},
				{Type: discordgo.ApplicationCommandOptionString, Name: "session", Description: "Target session (required when multiple sessions are attached)", Autocomplete: true},
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "mode",
					Description: "Delivery mode (default: queue until idle)",
					Choices: []*discordgo.ApplicationCommandOptionChoice{
						{Name: "queue (wait until idle)", Value: "queue"},
						{Name: "interrupt (ctrl+c then send)", Value: "interrupt"},
						{Name: "immediate (send right now)", Value: "immediate"},
					},
				},
			},
		},
		{
			Name:        "broadcast",
			Description: "Send a message to ALL active herdr sessions attached to this channel",
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionString, Name: "message", Description: "Broadcast message", Required: true},
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "mode",
					Description: "Delivery mode",
					Choices: []*discordgo.ApplicationCommandOptionChoice{
						{Name: "queue", Value: "queue"},
						{Name: "interrupt", Value: "interrupt"},
						{Name: "immediate", Value: "immediate"},
					},
				},
			},
		},
		{
			Name:        "stop",
			Description: "Interrupt or terminate an attached herdr session",
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionString, Name: "session", Description: "Target session (required when multiple sessions are attached)", Autocomplete: true},
				{Type: discordgo.ApplicationCommandOptionBoolean, Name: "kill", Description: "Kill the session instead of just interrupting"},
			},
		},
	}
	_, err := s.ApplicationCommandBulkOverwrite(s.State.User.ID, b.cfg.DiscordGuildID, cmds)
	return err
}

func interactionUserID(i *discordgo.InteractionCreate) (string, []string) {
	if i.Member != nil && i.Member.User != nil {
		return i.Member.User.ID, i.Member.Roles
	}
	if i.User != nil {
		return i.User.ID, nil
	}
	return "", nil
}

func (b *Bot) isOperatorActor(userID string, roles []string) bool {
	if b.cfg.DiscordOperatorRoleID != "" && slices.Contains(roles, b.cfg.DiscordOperatorRoleID) {
		return true
	}
	return userID != "" && slices.Contains(b.cfg.DiscordOperatorIDs, userID)
}

func (b *Bot) onInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	uid, roles := interactionUserID(i)
	if i.Type == discordgo.InteractionApplicationCommandAutocomplete {
		if !b.isOperatorActor(uid, roles) {
			_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
				Type: discordgo.InteractionApplicationCommandAutocompleteResult,
				Data: &discordgo.InteractionResponseData{},
			})
			return
		}
		b.handleAutocomplete(ctx, s, i)
		return
	}
	if i.Type != discordgo.InteractionApplicationCommand {
		return
	}
	if !b.isOperatorActor(uid, roles) {
		respondEphemeral(s, i, "Permission denied: only Shamrock Wrangler operators may control herdr sessions.")
		return
	}

	binding, err := b.store.GetBindingByChannelID(ctx, i.ChannelID)
	if err != nil || !binding.Managed {
		respondEphemeral(s, i, "This channel is not an active managed project/epic/ticket channel.")
		return
	}

	data := i.ApplicationCommandData()
	switch data.Name {
	case "sessions":
		b.cmdSessions(ctx, s, i, binding)
	case "run":
		b.cmdRun(ctx, s, i, binding, uid)
	case "steer":
		b.cmdSteer(ctx, s, i, binding, uid)
	case "broadcast":
		b.cmdBroadcast(ctx, s, i, binding, uid)
	case "stop":
		b.cmdStop(ctx, s, i, binding, uid)
	}
}

func (b *Bot) handleAutocomplete(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) {
	binding, err := b.store.GetBindingByChannelID(ctx, i.ChannelID)
	if err != nil {
		return
	}
	runs, _ := b.store.ListActiveRunsForBinding(ctx, binding.ID)
	var choices []*discordgo.ApplicationCommandOptionChoice
	for _, r := range runs {
		addr := r.HCAddr
		if addr == "" {
			addr = "queued"
		}
		label := fmt.Sprintf("%s · %s · %s · %s", addr, r.AssumedRole, r.Backend, r.Status)
		if r.TicketKey != "" {
			label += " · " + r.TicketKey
		}
		choices = append(choices, &discordgo.ApplicationCommandOptionChoice{
			Name:  clipStr(label, 100),
			Value: r.ID,
		})
	}
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionApplicationCommandAutocompleteResult,
		Data: &discordgo.InteractionResponseData{Choices: choices},
	})
}

func optString(opts []*discordgo.ApplicationCommandInteractionDataOption, name string) string {
	for _, o := range opts {
		if o.Name == name {
			return o.StringValue()
		}
	}
	return ""
}

func optBool(opts []*discordgo.ApplicationCommandInteractionDataOption, name string) bool {
	for _, o := range opts {
		if o.Name == name {
			return o.BoolValue()
		}
	}
	return false
}

func ResolveTargetRun(runs []model.AgentRun, selector string) (model.AgentRun, error) {
	if len(runs) == 0 {
		return model.AgentRun{}, errors.New("no active sessions attached to this channel; use `/run` to start one")
	}
	if selector == "" {
		if len(runs) == 1 {
			return runs[0], nil
		}
		var names []string
		for _, r := range runs {
			addr := r.HCAddr
			if addr == "" {
				addr = r.ID[:8]
			}
			names = append(names, fmt.Sprintf("`%s` (%s/%s/%s)", addr, r.AssumedRole, r.Backend, r.Status))
		}
		return model.AgentRun{}, fmt.Errorf("%d active sessions attached (%s); specify `session:` or use `/broadcast`", len(runs), strings.Join(names, ", "))
	}
	for _, r := range runs {
		if r.ID == selector || r.HCAddr == selector || r.HCName == selector {
			return r, nil
		}
	}
	return model.AgentRun{}, fmt.Errorf("session %q not found among active sessions in this channel", selector)
}

func (b *Bot) cmdSessions(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, binding model.ChannelBinding) {
	runs, err := b.store.ListActiveRunsForBinding(ctx, binding.ID)
	if err != nil {
		respondEphemeral(s, i, "Failed to query sessions: "+err.Error())
		return
	}
	if len(runs) == 0 {
		respondEphemeral(s, i, "No active sessions attached to this channel.")
		return
	}
	var lines []string
	for _, r := range runs {
		addr := r.HCAddr
		if addr == "" {
			addr = "queued"
		}
		line := fmt.Sprintf("• `%s` (`%s`) — **%s** · `%s` · role `%s` · turns: %d", r.ID[:8], addr, r.Status, r.Backend, r.AssumedRole, r.TurnCount)
		if r.TicketKey != "" {
			line += " · " + r.TicketKey
		}
		lines = append(lines, line)
	}
	respondEphemeral(s, i, strings.Join(lines, "\n"))
}

func (b *Bot) cmdRun(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, binding model.ChannelBinding, uid string) {
	opts := i.ApplicationCommandData().Options
	prompt := optString(opts, "prompt")
	ticketKey := optString(opts, "ticket")
	role := optString(opts, "role")
	if role == "" {
		role = "worker"
	}
	backend := optString(opts, "backend")
	choice, err := b.Dispatch.Resolve(ctx, catalog.Request{Backend: backend, Role: role})
	if err != nil {
		respondEphemeral(s, i, "Can't queue: "+err.Error())
		return
	}
	backend = choice.Backend

	var projectID string
	var ticketID *string
	switch binding.OwnerType {
	case model.OwnerProject:
		projectID = binding.OwnerID
	case model.OwnerEpic:
		ep, err := b.store.GetEpic(ctx, binding.OwnerID)
		if err != nil {
			respondEphemeral(s, i, "Failed to resolve epic project.")
			return
		}
		projectID = ep.ProjectID
	case model.OwnerTicket:
		var t model.Ticket
		err := b.store.Pool().QueryRow(ctx, `SELECT id, project_id, key FROM tickets WHERE id = $1`, binding.OwnerID).Scan(&t.ID, &t.ProjectID, &t.Key)
		if err != nil {
			respondEphemeral(s, i, "Failed to resolve ticket.")
			return
		}
		projectID = t.ProjectID
		ticketID = &t.ID
	}
	if ticketKey != "" {
		t, err := b.store.GetTicketByKey(ctx, ticketKey)
		if err != nil {
			respondEphemeral(s, i, fmt.Sprintf("Unknown ticket %q.", ticketKey))
			return
		}
		projectID = t.ProjectID
		ticketID = &t.ID
	}

	var reqPrincipal *string
	if p, err := b.store.GetPrincipalByDiscordID(ctx, uid); err == nil {
		reqPrincipal = &p.ID
	}
	run, err := b.store.CreateRun(ctx, model.AgentRun{
		ProjectID:              projectID,
		TicketID:               ticketID,
		BindingID:              &binding.ID,
		RequestedByPrincipalID: reqPrincipal,
		AssumedRole:            role,
		Backend:                backend,
		Prompt:                 prompt,
		Status:                 model.RunQueued,
		ModelNote:              choice.Note,
	})
	if err != nil {
		respondEphemeral(s, i, "Failed to queue run: "+err.Error())
		return
	}
	respondPublic(s, i, fmt.Sprintf("Queued session `%s` (`%s`, role `%s`): %s", run.ID[:8], backend, role, choice.Note))
}

func (b *Bot) cmdSteer(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, binding model.ChannelBinding, uid string) {
	opts := i.ApplicationCommandData().Options
	msg := optString(opts, "message")
	selector := optString(opts, "session")
	mode := model.SteeringMode(optString(opts, "mode"))
	if mode == "" {
		mode = model.SteerQueue
	}
	runs, err := b.store.ListActiveRunsForBinding(ctx, binding.ID)
	if err != nil {
		respondEphemeral(s, i, "Failed to query sessions: "+err.Error())
		return
	}
	target, err := ResolveTargetRun(runs, selector)
	if err != nil {
		respondEphemeral(s, i, err.Error())
		return
	}
	if _, err := b.store.EnqueueSteering(ctx, target.ID, uid, mode, msg); err != nil {
		respondEphemeral(s, i, "Failed to queue steering: "+err.Error())
		return
	}
	_, _ = b.store.AppendMessage(ctx, model.ChannelMessage{
		BindingID:     &binding.ID,
		OwnerType:     binding.OwnerType,
		OwnerID:       binding.OwnerID,
		Source:        "discord",
		SessionID:     &target.ID,
		AuthorDisplay: "Operator (/steer)",
		TrustTier:     model.TrustOperator,
		Content:       fmt.Sprintf("[steer %s -> %s] %s", mode, target.ID[:8], msg),
	})
	respondPublic(s, i, fmt.Sprintf("Steer (%s) queued for `%s` (`%s`): %s", mode, target.ID[:8], target.HCAddr, clipStr(msg, 200)))
}

func (b *Bot) cmdBroadcast(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, binding model.ChannelBinding, uid string) {
	opts := i.ApplicationCommandData().Options
	msg := optString(opts, "message")
	mode := model.SteeringMode(optString(opts, "mode"))
	if mode == "" {
		mode = model.SteerQueue
	}
	runs, err := b.store.ListActiveRunsForBinding(ctx, binding.ID)
	if err != nil {
		respondEphemeral(s, i, "Failed to query sessions: "+err.Error())
		return
	}
	if len(runs) == 0 {
		respondEphemeral(s, i, "No active sessions attached to this channel.")
		return
	}
	for _, r := range runs {
		_, _ = b.store.EnqueueSteering(ctx, r.ID, uid, mode, msg)
	}
	respondPublic(s, i, fmt.Sprintf("Broadcast (%s) queued to %d attached session(s): %s", mode, len(runs), clipStr(msg, 200)))
}

func (b *Bot) cmdStop(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, binding model.ChannelBinding, uid string) {
	opts := i.ApplicationCommandData().Options
	selector := optString(opts, "session")
	kill := optBool(opts, "kill")

	runs, err := b.store.ListActiveRunsForBinding(ctx, binding.ID)
	if err != nil {
		respondEphemeral(s, i, "Failed to query sessions: "+err.Error())
		return
	}
	target, err := ResolveTargetRun(runs, selector)
	if err != nil {
		respondEphemeral(s, i, err.Error())
		return
	}
	msg := "__interrupt__"
	if kill {
		msg = "__kill__"
	}
	if _, err := b.store.EnqueueSteering(ctx, target.ID, uid, model.SteerInterrupt, msg); err != nil {
		respondEphemeral(s, i, "Failed to enqueue stop signal: "+err.Error())
		return
	}
	action := "Interrupt"
	if kill {
		action = "Kill"
	}
	respondPublic(s, i, fmt.Sprintf("%s requested for session `%s` (`%s`)", action, target.ID[:8], target.HCAddr))
}

func respondEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, text string) {
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: clipStr(text, 1950),
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}

func respondPublic(s *discordgo.Session, i *discordgo.InteractionCreate, text string) {
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content:         clipStr(text, 1950),
			AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}},
		},
	})
}

func clipStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max-1] + "…"
}
