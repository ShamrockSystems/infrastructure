package discord

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	// EnsureBoardChannel returns the project's active board channel,
	// creating it in the active category when missing.
	EnsureBoardChannel(ctx context.Context, project model.Project) (model.ChannelBinding, error)
	// EnsureTicketThread returns the ticket's active thread in its
	// project's board channel, creating and joining a bare thread when missing.
	EnsureTicketThread(ctx context.Context, ticket model.Ticket) (model.ChannelBinding, error)
	// SetTicketThreadState archives and locks the ticket's thread when the
	// ticket is done or wontfix, and unarchives and unlocks it otherwise.
	SetTicketThreadState(ctx context.Context, ticket model.Ticket) error
	// Post records a message and mirrors it to Discord: a ticket's thread,
	// a project's board channel, or an epic's project board channel with
	// an [epic <slug>] prefix. There is no fallback between destinations.
	Post(ctx context.Context, target PostTarget, actorID *string, assumedRole, sessionID, authorDisplay string, trust model.TrustTier, content string, pingOperator bool, embed *MessageEmbed) (model.ChannelMessage, error)
}

// PostTarget says where a post belongs. OwnerID is the ticket ID, project
// ID, or epic ID, depending on OwnerType.
type PostTarget struct {
	OwnerType model.ChannelOwnerType
	OwnerID   string
}

// botStore is the subset of *store.Store the bot uses. Tests substitute an
// in-memory implementation so the Discord behaviour can be exercised with
// the recording fake API and no database.
type botStore interface {
	SetRunsChangedHook(func())
	ListRunsFiltered(ctx context.Context, f store.RunFilter) ([]model.AgentRun, error)
	ListProjects(ctx context.Context, includeArchived bool) ([]model.Project, error)
	GetProjectByID(ctx context.Context, id string) (model.Project, error)
	GetTicketByKey(ctx context.Context, key string) (model.Ticket, error)
	GetTicketByID(ctx context.Context, id string) (model.Ticket, error)
	GetEpic(ctx context.Context, id string) (model.Epic, error)
	GetBoardChannel(ctx context.Context, projectID string) (model.ChannelBinding, error)
	GetTicketThread(ctx context.Context, ticketID string) (model.ChannelBinding, error)
	GetActiveBinding(ctx context.Context, ownerType model.ChannelOwnerType, ownerID string) (model.ChannelBinding, error)
	GetBindingByChannelID(ctx context.Context, discordChannelID string) (model.ChannelBinding, error)
	CreateChannelBinding(ctx context.Context, b model.ChannelBinding) (model.ChannelBinding, error)
	MarkBindingArchived(ctx context.Context, bindingID, graveyardCategoryID, deadSlug string) error
	MarkBindingDetachedByChannelID(ctx context.Context, discordChannelID, state string) error
	ListArchivedBindings(ctx context.Context, graveyardCategoryID string) ([]model.ChannelBinding, error)
	AppendMessage(ctx context.Context, m model.ChannelMessage) (model.ChannelMessage, error)
	UpdateMessageByDiscordID(ctx context.Context, discordMsgID, content string) error
	SoftDeleteMessageByDiscordID(ctx context.Context, discordMsgID string) error
	GetPrincipalByDiscordID(ctx context.Context, discordID string) (model.Principal, error)
	ListActiveRunsForTicket(ctx context.Context, ticketID string) ([]model.AgentRun, error)
	ListActiveRunsForProject(ctx context.Context, projectID string, noTicket bool) ([]model.AgentRun, error)
	EnqueueSteering(ctx context.Context, runID, senderDiscordID string, mode model.SteeringMode, message string) (model.SteeringMessage, error)
	CreateRun(ctx context.Context, r model.AgentRun) (model.AgentRun, error)
}

type MessageEmbed struct {
	Title       string
	URL         string
	Description string
	Color       int
}

type Bot struct {
	cfg   config.Config
	store botStore
	// Dispatch resolves /run's backend; set before Start.
	Dispatch *dispatch.Dispatcher

	mu        sync.RWMutex
	session   *discordgo.Session
	botUserID string

	// ensureMu serialises board-channel and ticket-thread creation so a
	// burst of posts cannot create duplicates.
	ensureMu sync.Mutex

	// api is the transport for channel, thread, webhook and message calls;
	// it is set to session on connect so tests can substitute a fake.
	api discordAPI

	webhookMu  sync.Mutex
	webhooks   map[string]*discordgo.Webhook // channelID -> webhook
	webhookIDs map[string]bool               // webhookID -> true (ignore own echoes)

	// presenceWake is a one-slot wake-up for the presence refresh loop; run
	// changes, even bursts of them, collapse into one pending refresh.
	presenceWake chan struct{}

	// steerMu guards steerAcks, the mapping from a queued steering row to
	// the operator's Discord message it came from, so the runner's ack can
	// mark that message with ✅. It is in-memory only: after a restart the
	// message is still recorded and the steering still delivered, just
	// without the ack reaction.
	steerMu   sync.Mutex
	steerAcks map[string]steerAckTarget
}

type steerAckTarget struct {
	channelID string
	messageID string
}

func New(cfg config.Config, st *store.Store) *Bot {
	b := &Bot{
		cfg:          cfg,
		webhooks:     make(map[string]*discordgo.Webhook),
		webhookIDs:   make(map[string]bool),
		presenceWake: make(chan struct{}, 1),
		steerAcks:    make(map[string]steerAckTarget),
	}
	if st != nil {
		b.store = st
	}
	return b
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
	return b.session != nil || b.api != nil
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

// ensureProjectChannels reconciles the board channel for every non-archived
// project at connect (including the seeded infrastructure project, created
// before the Discord gateway connects, and projects that predate board
// channels).
func (b *Bot) ensureProjectChannels(ctx context.Context) {
	projects, err := b.store.ListProjects(ctx, false)
	if err != nil {
		slog.Warn("discord: failed to list projects for board channel reconciliation", "err", err)
		return
	}
	for _, p := range projects {
		if ch, err := b.EnsureBoardChannel(ctx, p); err != nil {
			slog.Warn("discord: failed to ensure board channel", "project", p.Slug, "err", err)
		} else {
			slog.Info("discord: ensured board channel", "project", p.Slug, "channel_id", ch.DiscordChannelID, "name", ch.Slug)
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

const (
	// threadAutoArchiveMinutes is Discord's 7-day thread auto-archive.
	threadAutoArchiveMinutes = 7 * 24 * 60
	// maxPostRunes leaves headroom under Discord's 2000-character limit.
	maxPostRunes = 1950
)

// EnsureBoardChannel returns the project's board channel binding, creating
// the text channel in the active category named after the project slug with
// the board URL as its topic when missing.
func (b *Bot) EnsureBoardChannel(ctx context.Context, project model.Project) (model.ChannelBinding, error) {
	b.ensureMu.Lock()
	defer b.ensureMu.Unlock()
	return b.ensureBoardChannel(ctx, project)
}

func (b *Bot) ensureBoardChannel(ctx context.Context, project model.Project) (model.ChannelBinding, error) {
	existing, err := b.store.GetBoardChannel(ctx, project.ID)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return model.ChannelBinding{}, err
	}
	api, err := b.transport()
	if err != nil {
		return model.ChannelBinding{}, err
	}
	name := SanitizeChannelName(project.Slug)
	topic := project.Name
	if b.cfg.PublicURL != "" {
		topic = strings.TrimRight(b.cfg.PublicURL, "/") + "/projects/" + project.Slug
	}
	ch, err := api.GuildChannelCreateComplex(b.cfg.DiscordGuildID, discordgo.GuildChannelCreateData{
		Name:     name,
		Type:     discordgo.ChannelTypeGuildText,
		Topic:    topic,
		ParentID: b.cfg.DiscordActiveCategory,
	})
	if err != nil {
		return model.ChannelBinding{}, fmt.Errorf("discord create board channel: %w", err)
	}
	return b.store.CreateChannelBinding(ctx, model.ChannelBinding{
		OwnerType:         model.OwnerProject,
		OwnerID:           project.ID,
		DiscordGuildID:    b.cfg.DiscordGuildID,
		DiscordChannelID:  ch.ID,
		DiscordCategoryID: b.cfg.DiscordActiveCategory,
		Kind:              model.ChannelKindChannel,
		Slug:              name,
	})
}

// EnsureTicketThread returns the ticket's active thread binding, creating a
// bare public thread directly in the project's board channel when missing
// (no starter card: the operator chose bare threads). The bot joins it, and
// it auto-archives after 7 days.
func (b *Bot) EnsureTicketThread(ctx context.Context, ticket model.Ticket) (model.ChannelBinding, error) {
	b.ensureMu.Lock()
	defer b.ensureMu.Unlock()
	return b.ensureTicketThread(ctx, ticket)
}

func (b *Bot) ensureTicketThread(ctx context.Context, ticket model.Ticket) (model.ChannelBinding, error) {
	existing, err := b.store.GetTicketThread(ctx, ticket.ID)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return model.ChannelBinding{}, err
	}
	project, err := b.store.GetProjectByID(ctx, ticket.ProjectID)
	if err != nil {
		return model.ChannelBinding{}, fmt.Errorf("project for ticket %s: %w", ticket.Key, err)
	}
	board, err := b.ensureBoardChannel(ctx, project)
	if err != nil {
		return model.ChannelBinding{}, err
	}
	api, err := b.transport()
	if err != nil {
		return model.ChannelBinding{}, err
	}
	thread, err := api.ThreadStart(board.DiscordChannelID, ThreadName(ticket.Key, ticket.Title), discordgo.ChannelTypeGuildPublicThread, threadAutoArchiveMinutes)
	if err != nil {
		return model.ChannelBinding{}, fmt.Errorf("discord start thread for %s: %w", ticket.Key, err)
	}
	if err := api.ThreadJoin(thread.ID); err != nil {
		slog.Warn("discord: failed to join ticket thread", "ticket", ticket.Key, "thread", thread.ID, "err", err)
	}
	return b.store.CreateChannelBinding(ctx, model.ChannelBinding{
		OwnerType:         model.OwnerTicket,
		OwnerID:           ticket.ID,
		DiscordGuildID:    b.cfg.DiscordGuildID,
		DiscordChannelID:  thread.ID,
		DiscordCategoryID: board.DiscordCategoryID,
		Kind:              model.ChannelKindThread,
		ParentChannelID:   board.DiscordChannelID,
		Slug:              SanitizeChannelName(ticket.Key),
	})
}

// SetTicketThreadState archives and locks the ticket's thread when the ticket
// is done or wontfix, and unarchives and unlocks it otherwise. A ticket with
// no thread is left alone (done/wontfix tickets get no thread).
func (b *Bot) SetTicketThreadState(ctx context.Context, ticket model.Ticket) error {
	binding, err := b.store.GetTicketThread(ctx, ticket.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	api, err := b.transport()
	if err != nil {
		return nil
	}
	state := ThreadStateFor(ticket.Status)
	archived, locked := state.Archived, state.Locked
	if _, err := api.ChannelEdit(binding.DiscordChannelID, &discordgo.ChannelEdit{
		Archived: &archived,
		Locked:   &locked,
	}); err != nil {
		return fmt.Errorf("discord edit thread state for %s: %w", ticket.Key, err)
	}
	return nil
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

func (b *Bot) Post(
	ctx context.Context,
	target PostTarget,
	actorID *string,
	assumedRole, sessionID, authorDisplay string,
	trust model.TrustTier,
	content string,
	pingOperator bool,
	embed *MessageEmbed,
) (model.ChannelMessage, error) {
	var (
		binding        model.ChannelBinding
		threadID       string
		boardID        string
		displayContent = content
	)
	api, apiErr := b.transport()
	switch target.OwnerType {
	case model.OwnerTicket:
		ticket, err := b.store.GetTicketByID(ctx, target.OwnerID)
		if err != nil {
			return model.ChannelMessage{}, fmt.Errorf("ticket %s: %w", target.OwnerID, err)
		}
		if apiErr == nil {
			binding, err = b.EnsureTicketThread(ctx, ticket)
			if err != nil {
				return model.ChannelMessage{}, err
			}
			threadID = binding.DiscordChannelID
			boardID = binding.ParentChannelID
			if boardID == "" {
				if board, err := b.store.GetBoardChannel(ctx, ticket.ProjectID); err == nil {
					boardID = board.DiscordChannelID
				}
			}
			if boardID == "" {
				return model.ChannelMessage{}, fmt.Errorf("ticket %s has no board channel", ticket.Key)
			}
		}
	case model.OwnerProject:
		project, err := b.store.GetProjectByID(ctx, target.OwnerID)
		if err != nil {
			return model.ChannelMessage{}, fmt.Errorf("project %s: %w", target.OwnerID, err)
		}
		if apiErr == nil {
			binding, err = b.EnsureBoardChannel(ctx, project)
			if err != nil {
				return model.ChannelMessage{}, err
			}
			boardID = binding.DiscordChannelID
		}
	case model.OwnerEpic:
		epic, err := b.store.GetEpic(ctx, target.OwnerID)
		if err != nil {
			return model.ChannelMessage{}, fmt.Errorf("epic %s: %w", target.OwnerID, err)
		}
		project, err := b.store.GetProjectByID(ctx, epic.ProjectID)
		if err != nil {
			return model.ChannelMessage{}, fmt.Errorf("project %s: %w", epic.ProjectID, err)
		}
		displayContent = fmt.Sprintf("[epic %s] %s", epic.Slug, content)
		if apiErr == nil {
			binding, err = b.EnsureBoardChannel(ctx, project)
			if err != nil {
				return model.ChannelMessage{}, err
			}
			boardID = binding.DiscordChannelID
		}
	default:
		return model.ChannelMessage{}, fmt.Errorf("invalid post target %q", target.OwnerType)
	}

	var discordMsgID *string
	if apiErr == nil {
		allowed := &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}
		fullContent := displayContent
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

		parts := SplitMessage(fullContent, maxPostRunes)
		wh, whErr := b.ensureWebhook(api, boardID)
		for i, part := range parts {
			params := &discordgo.WebhookParams{
				Username:        clipStr(authorDisplay, 80),
				AvatarURL:       SessionAvatarURL(sessionID),
				Content:         part,
				AllowedMentions: allowed,
			}
			if i == 0 && len(embeds) > 0 {
				params.Embeds = embeds
			}
			var (
				msg *discordgo.Message
				err error
			)
			if whErr == nil {
				if threadID != "" {
					msg, err = api.WebhookThreadExecute(wh.ID, wh.Token, true, threadID, params)
				} else {
					msg, err = api.WebhookExecute(wh.ID, wh.Token, true, params)
				}
				if err != nil {
					slog.Warn("discord: webhook post failed", "channel", boardID, "thread", threadID, "err", err)
				}
			} else {
				targetChannel := boardID
				if threadID != "" {
					targetChannel = threadID
				}
				send := &discordgo.MessageSend{
					Content:         clipStr(fmt.Sprintf("**%s**: %s", authorDisplay, part), maxPostRunes),
					AllowedMentions: allowed,
				}
				if i == 0 && len(embeds) > 0 {
					send.Embeds = embeds
				}
				msg, err = api.ChannelMessageSendComplex(targetChannel, send)
			}
			if err == nil && msg != nil && discordMsgID == nil {
				id := msg.ID
				discordMsgID = &id
			}
		}
	}

	var sidPtr *string
	if sessionID != "" {
		sidPtr = &sessionID
	}
	var bindPtr *string
	if binding.ID != "" {
		bindPtr = &binding.ID
	}
	return b.store.AppendMessage(ctx, model.ChannelMessage{
		BindingID:        bindPtr,
		OwnerType:        target.OwnerType,
		OwnerID:          target.OwnerID,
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
	if m == nil || m.Message == nil || m.Author == nil || m.GuildID != b.cfg.DiscordGuildID {
		return
	}
	// Only human chat messages are ingested. Thread-created/thread-starter
	// cards, pins, joins and other system events carry no operator text and
	// must never be stored or steered.
	if m.Type != discordgo.MessageTypeDefault && m.Type != discordgo.MessageTypeReply {
		return
	}
	if m.Author.ID == b.botUserID {
		return
	}
	// Webhooks are the bot's own mirrors (or another integration's): never
	// treat them as an operator speaking, even if a webhook id is not in
	// our cache yet after a restart.
	if m.WebhookID != "" {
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
	if err != nil {
		slog.Info("discord: ignoring message in unknown channel", "channel_id", m.ChannelID, "author_id", m.Author.ID, "err", err)
		return
	}
	ownerType, ownerID, ok := bindingScope(binding)
	if !ok {
		slog.Info("discord: ignoring message in unsupported or unmanaged channel", "channel_id", m.ChannelID, "kind", binding.Kind, "owner_type", binding.OwnerType, "state", binding.State, "author_id", m.Author.ID)
		return
	}

	var principal *model.Principal
	if p, err := b.store.GetPrincipalByDiscordID(ctx, m.Author.ID); err == nil {
		principal = &p
	}
	var memberRoles []string
	if m.Member != nil {
		memberRoles = m.Member.Roles
	}
	trust := b.inboundTrust(m.Author.ID, memberRoles, principal)
	display := m.Author.Username
	var actorID *string
	if principal != nil {
		actorID = &principal.ID
		if principal.DisplayName != "" {
			display = principal.DisplayName
		}
	}
	assumedRole := ""
	if trust == model.TrustOperator {
		assumedRole = "operator"
	}
	msgID := m.ID
	if _, err := b.store.AppendMessage(ctx, model.ChannelMessage{
		BindingID:        &binding.ID,
		OwnerType:        ownerType,
		OwnerID:          ownerID,
		Source:           "discord",
		DiscordMessageID: &msgID,
		ActorPrincipalID: actorID,
		AssumedRole:      assumedRole,
		AuthorDisplay:    display,
		TrustTier:        trust,
		Content:          m.Content,
		Attachments:      attachmentURLs(m.Attachments),
	}); err != nil {
		slog.Warn("discord: failed to record inbound message", "channel_id", m.ChannelID, "message_id", m.ID, "err", err)
		return
	}

	// Only operator-trust messages are ever steered: foreign or internal
	// senders are recorded for history, but cannot inject text into a run's
	// terminal.
	if trust == model.TrustOperator {
		b.steerOperatorMessage(ctx, ownerType, ownerID, m.Message)
	}
}

// bindingScope resolves a binding that may receive inbound chat and slash
// commands: a managed active ticket thread, or a managed active project
// board channel. Legacy, archived, deleted, epic and hand-made thread
// bindings are not valid scopes.
func bindingScope(b model.ChannelBinding) (model.ChannelOwnerType, string, bool) {
	if !b.Managed || b.State != "active" {
		return "", "", false
	}
	switch b.Kind {
	case model.ChannelKindThread:
		if b.OwnerType == model.OwnerTicket {
			return model.OwnerTicket, b.OwnerID, true
		}
	case model.ChannelKindChannel:
		if b.OwnerType == model.OwnerProject {
			return model.OwnerProject, b.OwnerID, true
		}
	}
	return "", "", false
}

// trustRank orders trust tiers so a mapped principal can raise a sender's
// trust but never lower operator role/ID trust.
func trustRank(t model.TrustTier) int {
	switch t {
	case model.TrustOperator:
		return 3
	case model.TrustInternal:
		return 2
	case model.TrustForeign:
		return 1
	default:
		return 0
	}
}

// inboundTrust is the trust of an inbound Discord message: operator role or
// IDs give operator trust; a mapped principal may only raise it.
func (b *Bot) inboundTrust(authorID string, roles []string, principal *model.Principal) model.TrustTier {
	trust := model.TrustForeign
	if b.isOperatorActor(authorID, roles) {
		trust = model.TrustOperator
	}
	if principal != nil && trustRank(principal.TrustTier) > trustRank(trust) {
		trust = principal.TrustTier
	}
	return trust
}

// attachmentURLs encodes Discord attachment URLs for channel_messages.
func attachmentURLs(atts []*discordgo.MessageAttachment) json.RawMessage {
	if len(atts) == 0 {
		return nil
	}
	urls := make([]string, 0, len(atts))
	for _, a := range atts {
		if a != nil && a.URL != "" {
			urls = append(urls, a.URL)
		}
	}
	if len(urls) == 0 {
		return nil
	}
	raw, err := json.Marshal(urls)
	if err != nil {
		return nil
	}
	return raw
}

// steerOperatorMessage queues an operator-trust Discord message for the run
// that should see it: a ticket thread's active run(s), or a board channel's
// active no-ticket orchestrator run(s). It frames thread replies with the
// ticket key so the agent knows where the text came from. It also adds the
// 👀 reaction once at least one steering row is queued.
func (b *Bot) steerOperatorMessage(ctx context.Context, ownerType model.ChannelOwnerType, ownerID string, m *discordgo.Message) {
	var (
		runs    []model.AgentRun
		message string
	)
	switch ownerType {
	case model.OwnerTicket:
		ticket, err := b.store.GetTicketByID(ctx, ownerID)
		if err != nil {
			slog.Warn("discord: operator reply for unknown ticket", "ticket_id", ownerID, "err", err)
			return
		}
		runs, err = b.store.ListActiveRunsForTicket(ctx, ticket.ID)
		if err != nil {
			slog.Warn("discord: failed to list ticket runs for operator reply", "ticket", ticket.Key, "err", err)
			return
		}
		message = fmt.Sprintf("[Operator reply in %s's Discord thread] %s", ticket.Key, m.Content)
	case model.OwnerProject:
		active, err := b.store.ListActiveRunsForProject(ctx, ownerID, true)
		if err != nil {
			slog.Warn("discord: failed to list project runs for operator message", "project_id", ownerID, "err", err)
			return
		}
		for _, r := range active {
			if r.AssumedRole == "orchestrator" {
				runs = append(runs, r)
			}
		}
		message = m.Content
	default:
		return
	}
	if len(runs) == 0 {
		return
	}
	queued := false
	for _, run := range runs {
		sm, err := b.store.EnqueueSteering(ctx, run.ID, m.Author.ID, model.SteerQueue, message)
		if err != nil {
			slog.Warn("discord: failed to queue operator steering", "run_id", run.ID, "err", err)
			continue
		}
		b.rememberSteerAck(sm.ID, m.ChannelID, m.ID)
		queued = true
	}
	if !queued {
		return
	}
	api, err := b.transport()
	if err != nil {
		return
	}
	if err := api.MessageReactionAdd(m.ChannelID, m.ID, "👀"); err != nil {
		slog.Warn("discord: failed to add queued reaction", "channel_id", m.ChannelID, "message_id", m.ID, "err", err)
	}
}

func (b *Bot) rememberSteerAck(steeringID, channelID, messageID string) {
	if steeringID == "" {
		return
	}
	b.steerMu.Lock()
	if b.steerAcks == nil {
		b.steerAcks = make(map[string]steerAckTarget)
	}
	b.steerAcks[steeringID] = steerAckTarget{channelID: channelID, messageID: messageID}
	b.steerMu.Unlock()
}

// SteerAcked is called when the runner acknowledges a steering message. A
// delivered steering row marks the operator's Discord message with ✅; the
// pending mapping is dropped either way.
func (b *Bot) SteerAcked(ctx context.Context, steeringID, status string) {
	b.steerMu.Lock()
	target, ok := b.steerAcks[steeringID]
	if ok {
		delete(b.steerAcks, steeringID)
	}
	b.steerMu.Unlock()
	if !ok || status != "delivered" {
		return
	}
	api, err := b.transport()
	if err != nil {
		return
	}
	if err := api.MessageReactionAdd(target.channelID, target.messageID, "✅"); err != nil {
		slog.Warn("discord: failed to add ack reaction", "channel_id", target.channelID, "message_id", target.messageID, "err", err)
	}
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
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionBoolean, Name: "all", Description: "In a board channel, include runs attached to tickets (default: project runs without a ticket)"},
			},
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
				{Type: discordgo.ApplicationCommandOptionBoolean, Name: "all", Description: "In a board channel, include runs attached to tickets (default: project runs without a ticket)"},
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
				{Type: discordgo.ApplicationCommandOptionBoolean, Name: "all", Description: "In a board channel, include runs attached to tickets (default: project runs without a ticket)"},
			},
		},
		{
			Name:        "stop",
			Description: "Interrupt or terminate an attached herdr session",
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionString, Name: "session", Description: "Target session (required when multiple sessions are attached)", Autocomplete: true},
				{Type: discordgo.ApplicationCommandOptionBoolean, Name: "kill", Description: "Kill the session instead of just interrupting"},
				{Type: discordgo.ApplicationCommandOptionBoolean, Name: "all", Description: "In a board channel, include runs attached to tickets (default: project runs without a ticket)"},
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
	if _, _, ok := bindingScope(binding); err != nil || !ok {
		respondEphemeral(s, i, "This thread or board channel is not managed by Projects.")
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

// activeRunsForBinding lists the active runs attached to a thread (its
// ticket's runs) or to a board channel (the project's runs without a ticket).
func (b *Bot) activeRunsForBinding(ctx context.Context, binding model.ChannelBinding) ([]model.AgentRun, error) {
	return b.activeRunsForBindingScope(ctx, binding, false)
}

// activeRunsForBindingScope lists the active runs the slash commands act on:
// a ticket thread's ticket runs; a board channel's project runs without a
// ticket normally, or every active project run when all is true.
func (b *Bot) activeRunsForBindingScope(ctx context.Context, binding model.ChannelBinding, all bool) ([]model.AgentRun, error) {
	if binding.Kind == model.ChannelKindThread || binding.OwnerType == model.OwnerTicket {
		return b.store.ListActiveRunsForTicket(ctx, binding.OwnerID)
	}
	if binding.OwnerType == model.OwnerEpic {
		ep, err := b.store.GetEpic(ctx, binding.OwnerID)
		if err != nil {
			return nil, err
		}
		return b.store.ListActiveRunsForProject(ctx, ep.ProjectID, !all)
	}
	return b.store.ListActiveRunsForProject(ctx, binding.OwnerID, !all)
}

func (b *Bot) handleAutocomplete(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) {
	binding, err := b.store.GetBindingByChannelID(ctx, i.ChannelID)
	if _, _, ok := bindingScope(binding); err != nil || !ok {
		return
	}
	all := optBool(i.ApplicationCommandData().Options, "all")
	runs, _ := b.activeRunsForBindingScope(ctx, binding, all)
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
	all := optBool(i.ApplicationCommandData().Options, "all")
	runs, err := b.activeRunsForBindingScope(ctx, binding, all)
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

// runScopeForBinding resolves the project and optional ticket a /run in
// this binding attaches to. A ticket thread defaults to its ticket; the
// board channel makes a project run without a ticket unless a ticket key is
// given explicitly.
func (b *Bot) runScopeForBinding(ctx context.Context, binding model.ChannelBinding) (string, *string, error) {
	switch {
	case binding.Kind == model.ChannelKindThread || binding.OwnerType == model.OwnerTicket:
		t, err := b.store.GetTicketByID(ctx, binding.OwnerID)
		if err != nil {
			return "", nil, err
		}
		id := t.ID
		return t.ProjectID, &id, nil
	case binding.OwnerType == model.OwnerEpic:
		ep, err := b.store.GetEpic(ctx, binding.OwnerID)
		if err != nil {
			return "", nil, err
		}
		return ep.ProjectID, nil, nil
	case binding.OwnerType == model.OwnerProject:
		return binding.OwnerID, nil, nil
	default:
		return "", nil, errors.New("unsupported binding")
	}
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

	projectID, ticketID, err := b.runScopeForBinding(ctx, binding)
	if err != nil {
		respondEphemeral(s, i, "Failed to resolve this thread or board channel.")
		return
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
	all := optBool(opts, "all")
	runs, err := b.activeRunsForBindingScope(ctx, binding, all)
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
	all := optBool(opts, "all")
	runs, err := b.activeRunsForBindingScope(ctx, binding, all)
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

	all := optBool(opts, "all")
	runs, err := b.activeRunsForBindingScope(ctx, binding, all)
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
