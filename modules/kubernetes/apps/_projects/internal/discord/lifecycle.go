// Thread lifecycle reconcile (INFRA-22-C): a ticket's Discord thread
// (existence, archived/locked, name) follows its ticket, level-triggered
// rather than set at each call site.
//
// Triggers: the store's tickets-changed hook (create, transition, update),
// its projects-changed hook (create, archive), THREAD_UPDATE, THREAD_DELETE
// and CHANNEL_DELETE, and a sweep of every project and ticket at connect
// and every 10 minutes (repairs anything missed while the bot was down).
// They all feed one deduplicating keyed queue, drained by one worker, so
// thread backfill runs one ticket at a time and discordgo absorbs the 429s.
//
// Desired state, from the ticket (ThreadStateFor) and its project:
//   - done/wontfix, or the project is archived: a close note, then archived
//     AND locked (operator's choice). No thread is created for a closed
//     ticket that has none.
//   - any other status: the thread exists and is not locked. Discord's
//     7-day auto-archive of an idle open ticket is left alone (it keeps the
//     guild far below its 1000 active-thread limit); the next post
//     unarchives it. A locked thread on an open ticket is a reopen:
//     unarchive, unlock, then a note.
//   - the name is ThreadName(key, title). Renames are best effort and never
//     wait out a rate limit (Discord allows about 2 per 10 minutes per
//     channel); the next sync retries.
//
// The bot reads Discord's real thread state (GET on a cache miss) rather
// than trusting its own memory: the cache is dropped on every THREAD_UPDATE,
// so a close note is posted once, when the thread is actually found
// unlocked, and a restart cannot repeat it. A 404 on a thread (deleted while
// the bot was down) marks its binding deleted, as THREAD_DELETE does, and an
// open ticket then gets a new thread. Only legacy/archived bindings are never
// recreated: the old per-ticket and per-epic channels from before board
// threads stay unmanaged (state 'legacy'); the bot does not move, archive or
// delete them and lists them in its log at connect for the operator to
// delete by hand.
//
// Post and SyncTicket share a per-ticket lock, so a late post to a closed
// ticket (e.g. "PR merged" after the merge closed it) unarchives and unlocks
// the thread, posts, then archives and locks it again, with no sync in
// between.
//
// Tried/rejected: a per-call-site ArchiveChannel (MCP and UI transitions,
// MarkMerged) missed transitions made elsewhere (lifecycle finish, a
// restart mid-call) and is removed with the graveyard category and its FIFO
// eviction. Fighting the auto-archive of open tickets was rejected: it would
// keep every backlog ticket's thread active forever.
//
// Thread meta messages (INFRA-96-G): only ensureTicketThread posts the system
// meta message, when it has just created a new thread binding (bot.go).
// Existing threads are deliberately never backfilled, so SyncTicket, Sweep
// and the reconcile loop never touch a pre-existing thread's meta.

package discord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

const (
	// syncSweepInterval is how often every project and ticket is re-synced.
	syncSweepInterval = 10 * time.Minute
	// syncTimeout bounds one queued sync.
	syncTimeout = 2 * time.Minute
	// renameTimeout bounds a best-effort rename.
	renameTimeout = 15 * time.Second
	// boardReadOnlyDeny is denied to @everyone on an archived project's board.
	boardReadOnlyDeny = int64(discordgo.PermissionSendMessages |
		discordgo.PermissionSendMessagesInThreads |
		discordgo.PermissionCreatePublicThreads |
		discordgo.PermissionCreatePrivateThreads)
	// noteAuthor is the display name of the bot's own lifecycle notes.
	noteAuthor = "Projects"
)

// ── Keyed lock and queue ─────────────────────────────────────────────────────

// keyedLocks is a set of mutexes by key, created on demand and dropped when
// nobody holds or waits for them.
type keyedLocks struct {
	mu sync.Mutex
	m  map[string]*keyedLock
}

type keyedLock struct {
	mu   sync.Mutex
	refs int
}

// lock locks key and returns its unlock.
func (k *keyedLocks) lock(key string) func() {
	k.mu.Lock()
	if k.m == nil {
		k.m = make(map[string]*keyedLock)
	}
	l := k.m[key]
	if l == nil {
		l = &keyedLock{}
		k.m[key] = l
	}
	l.refs++
	k.mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		k.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}

// syncQueue is a FIFO of keys with duplicates collapsed: a key queued again
// before it is processed keeps its place; one queued while it is being
// processed is processed again afterwards (level-triggered).
type syncQueue struct {
	mu      sync.Mutex
	pending map[string]bool
	order   []string
	wake    chan struct{}
}

func newSyncQueue() *syncQueue {
	return &syncQueue{pending: make(map[string]bool), wake: make(chan struct{}, 1)}
}

func (q *syncQueue) push(key string) {
	q.mu.Lock()
	if !q.pending[key] {
		q.pending[key] = true
		q.order = append(q.order, key)
	}
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *syncQueue) pop() (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.order) == 0 {
		return "", false
	}
	key := q.order[0]
	q.order = q.order[1:]
	delete(q.pending, key)
	return key, true
}

const (
	ticketKeyPrefix  = "ticket:"
	projectKeyPrefix = "project:"
)

// enqueueTicketSync queues a ticket's thread sync. It is the store's
// tickets-changed hook, so it only queues and returns.
func (b *Bot) enqueueTicketSync(ticketID string) {
	if ticketID != "" {
		b.syncQueue.push(ticketKeyPrefix + ticketID)
	}
}

// enqueueProjectSync queues a project's board sync (the projects-changed
// hook).
func (b *Bot) enqueueProjectSync(projectID string) {
	if projectID != "" {
		b.syncQueue.push(projectKeyPrefix + projectID)
	}
}

// runSyncWorker drains the sync queue until ctx ends.
func (b *Bot) runSyncWorker(ctx context.Context) {
	for {
		b.drainSyncQueue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-b.syncQueue.wake:
		}
	}
}

// drainSyncQueue processes queued syncs until the queue is empty.
func (b *Bot) drainSyncQueue(ctx context.Context) {
	for ctx.Err() == nil {
		key, ok := b.syncQueue.pop()
		if !ok {
			return
		}
		sctx, cancel := context.WithTimeout(ctx, syncTimeout)
		var err error
		switch {
		case strings.HasPrefix(key, ticketKeyPrefix):
			err = b.SyncTicket(sctx, strings.TrimPrefix(key, ticketKeyPrefix))
		case strings.HasPrefix(key, projectKeyPrefix):
			err = b.SyncProject(sctx, strings.TrimPrefix(key, projectKeyPrefix))
		}
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("discord: sync failed; the next sweep retries", "key", key, "err", err)
		}
	}
}

// runReconcileLoop reports the legacy channels once, then sweeps at connect
// and every syncSweepInterval.
func (b *Bot) runReconcileLoop(ctx context.Context) {
	if b.store == nil {
		return
	}
	b.reportLegacyChannels(ctx)
	b.Sweep(ctx)
	t := time.NewTicker(syncSweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			b.Sweep(ctx)
		}
	}
}

// Sweep queues a sync of every project (board channels first) and of every
// ticket that is open or still has a thread. Closed tickets without a thread
// are skipped: they never get one.
func (b *Bot) Sweep(ctx context.Context) {
	projects, err := b.store.ListProjects(ctx, true)
	if err != nil {
		slog.Warn("discord: sweep could not list projects", "err", err)
		return
	}
	for _, p := range projects {
		b.enqueueProjectSync(p.ID)
	}
	tickets, err := b.store.ListTickets(ctx, "", "", "", "", true)
	if err != nil {
		slog.Warn("discord: sweep could not list tickets", "err", err)
		return
	}
	for _, t := range tickets {
		if ThreadStateFor(t.Status).Locked && t.DiscordThreadID == "" {
			continue
		}
		b.enqueueTicketSync(t.ID)
	}
}

// reportLegacyChannels logs the old per-ticket and per-epic channels that
// migration 008 left unmanaged, for the operator to delete by hand. The bot
// never touches them.
func (b *Bot) reportLegacyChannels(ctx context.Context) {
	legacy, err := b.store.ListLegacyBindings(ctx)
	if err != nil {
		slog.Warn("discord: could not list legacy channels", "err", err)
		return
	}
	if len(legacy) == 0 {
		return
	}
	slog.Warn("discord: legacy per-ticket/per-epic channels are unmanaged; the operator deletes them by hand", "count", len(legacy))
	for _, l := range legacy {
		slog.Info("discord: legacy channel to delete by hand",
			"owner_type", l.OwnerType, "owner_id", l.OwnerID, "name", l.Slug,
			"channel_id", l.DiscordChannelID, "url", model.DiscordChannelURL(l.DiscordGuildID, l.DiscordChannelID))
	}
}

// ── Project boards ───────────────────────────────────────────────────────────

// SyncProject makes a project's board match the project: an active project
// has a board channel (recreated after a delete); an archived project's
// board is made read-only and kept in place. The project's tickets are
// queued too, so their threads follow (an archived project closes its
// threads; a recreated board gets new ones).
func (b *Bot) SyncProject(ctx context.Context, projectID string) error {
	api, err := b.transport()
	if err != nil {
		return nil
	}
	project, err := b.store.GetProjectByID(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if project.ArchivedAt == nil {
		if _, err := b.EnsureBoardChannel(ctx, project); err != nil {
			return err
		}
	} else if board, err := b.store.GetBoardChannel(ctx, project.ID); err == nil {
		if err := b.makeBoardReadOnly(ctx, api, board); err != nil {
			return err
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	tickets, err := b.store.ListTickets(ctx, project.Slug, "", "", "", true)
	if err != nil {
		return err
	}
	for _, t := range tickets {
		if ThreadStateFor(t.Status).Locked && t.DiscordThreadID == "" {
			continue
		}
		b.enqueueTicketSync(t.ID)
	}
	return nil
}

// makeBoardReadOnly denies @everyone (the role whose id is the guild id)
// sending and starting threads in an archived project's board channel,
// keeping any other bits of its existing overwrite. Done once per board per
// process.
func (b *Bot) makeBoardReadOnly(ctx context.Context, api discordAPI, board model.ChannelBinding) error {
	id := board.DiscordChannelID
	b.threadMu.Lock()
	done := b.readOnlyBoards[id]
	b.threadMu.Unlock()
	if done {
		return nil
	}
	everyone := board.DiscordGuildID
	if everyone == "" {
		everyone = b.cfg.DiscordGuildID
	}
	var allow, deny int64
	ch, err := api.Channel(id)
	if isUnknownChannel(err) {
		b.boardGone(ctx, id)
		return nil
	}
	if err != nil {
		return fmt.Errorf("discord read board channel: %w", err)
	}
	for _, o := range ch.PermissionOverwrites {
		if o != nil && o.ID == everyone && o.Type == discordgo.PermissionOverwriteTypeRole {
			allow, deny = o.Allow, o.Deny
		}
	}
	if err := api.ChannelPermissionSet(id, everyone, discordgo.PermissionOverwriteTypeRole, allow&^boardReadOnlyDeny, deny|boardReadOnlyDeny); err != nil {
		if isUnknownChannel(err) {
			b.boardGone(ctx, id)
			return nil
		}
		return fmt.Errorf("discord make board read-only: %w", err)
	}
	b.threadMu.Lock()
	if b.readOnlyBoards == nil {
		b.readOnlyBoards = make(map[string]bool)
	}
	b.readOnlyBoards[id] = true
	b.threadMu.Unlock()
	return nil
}

// boardGone marks a deleted board channel's binding (and its threads')
// deleted.
func (b *Bot) boardGone(ctx context.Context, channelID string) {
	slog.Info("discord: board channel is gone", "channel", channelID)
	_ = b.store.MarkBindingDetachedByChannelID(ctx, channelID, "deleted")
	b.forgetChannel(channelID)
}

// ── Ticket threads ───────────────────────────────────────────────────────────

// threadObs is a thread's observed Discord state.
type threadObs struct {
	Archived bool
	Locked   bool
	Name     string
}

func (b *Bot) cachedThread(id string) (threadObs, bool) {
	b.threadMu.Lock()
	defer b.threadMu.Unlock()
	obs, ok := b.threads[id]
	return obs, ok
}

func (b *Bot) rememberThread(id string, obs threadObs) {
	b.threadMu.Lock()
	defer b.threadMu.Unlock()
	if b.threads == nil {
		b.threads = make(map[string]threadObs)
	}
	b.threads[id] = obs
}

// updateThread applies fn to a cached thread state; an uncached thread stays
// uncached (the next sync reads it from Discord).
func (b *Bot) updateThread(id string, fn func(*threadObs)) {
	b.threadMu.Lock()
	defer b.threadMu.Unlock()
	if obs, ok := b.threads[id]; ok {
		fn(&obs)
		b.threads[id] = obs
	}
}

// forgetThread drops a thread's cached state so the next sync reads it.
func (b *Bot) forgetThread(id string) {
	b.threadMu.Lock()
	defer b.threadMu.Unlock()
	delete(b.threads, id)
}

// forgetChannel drops everything cached about a deleted channel or thread.
func (b *Bot) forgetChannel(id string) {
	b.threadMu.Lock()
	delete(b.threads, id)
	delete(b.joinedThreads, id)
	delete(b.readOnlyBoards, id)
	b.threadMu.Unlock()
	b.webhookMu.Lock()
	delete(b.webhooks, id)
	b.webhookMu.Unlock()
}

// observeThread returns a thread's state, from the cache or from Discord.
func (b *Bot) observeThread(api discordAPI, id string) (threadObs, error) {
	if obs, ok := b.cachedThread(id); ok {
		return obs, nil
	}
	ch, err := api.Channel(id)
	if err != nil {
		return threadObs{}, err
	}
	obs := threadObs{Name: ch.Name}
	if ch.ThreadMetadata != nil {
		obs.Archived = ch.ThreadMetadata.Archived
		obs.Locked = ch.ThreadMetadata.Locked
	}
	b.rememberThread(id, obs)
	return obs, nil
}

// threadGone marks a deleted thread's binding deleted, so the next sync of
// an open ticket creates a new thread.
func (b *Bot) threadGone(ctx context.Context, binding model.ChannelBinding) {
	slog.Info("discord: ticket thread is gone", "ticket_id", binding.OwnerID, "thread", binding.DiscordChannelID)
	_ = b.store.MarkBindingDetachedByChannelID(ctx, binding.DiscordChannelID, "deleted")
	b.forgetChannel(binding.DiscordChannelID)
}

// currentThread returns a ticket's live thread binding and state;
// store.ErrNotFound when it has none (a thread found deleted is marked so).
func (b *Bot) currentThread(ctx context.Context, api discordAPI, ticketID string) (model.ChannelBinding, threadObs, error) {
	binding, err := b.store.GetTicketThread(ctx, ticketID)
	if err != nil {
		return model.ChannelBinding{}, threadObs{}, err
	}
	obs, err := b.observeThread(api, binding.DiscordChannelID)
	if isUnknownChannel(err) {
		b.threadGone(ctx, binding)
		return model.ChannelBinding{}, threadObs{}, store.ErrNotFound
	}
	if err != nil {
		return model.ChannelBinding{}, threadObs{}, fmt.Errorf("discord read thread: %w", err)
	}
	return binding, obs, nil
}

// ticketClosed reports whether a ticket's thread should be archived and
// locked: the ticket is done or wontfix, or its project is archived.
func ticketClosed(ticket model.Ticket, project model.Project) bool {
	return ThreadStateFor(ticket.Status).Locked || project.ArchivedAt != nil
}

// SyncTicket makes a ticket's thread match the ticket (see the file
// header). It is idempotent: an in-sync thread costs no Discord call once
// its state is cached.
func (b *Bot) SyncTicket(ctx context.Context, ticketID string) error {
	unlock := b.ticketLocks.lock(ticketID)
	defer unlock()
	return b.syncTicketLocked(ctx, ticketID)
}

func (b *Bot) syncTicketLocked(ctx context.Context, ticketID string) error {
	api, err := b.transport()
	if err != nil {
		return nil // not connected; the sweep at connect catches up
	}
	ticket, err := b.store.GetTicketByID(ctx, ticketID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	project, err := b.store.GetProjectByID(ctx, ticket.ProjectID)
	if err != nil {
		return fmt.Errorf("project for ticket %s: %w", ticket.Key, err)
	}
	closed := ticketClosed(ticket, project)
	binding, obs, err := b.currentThread(ctx, api, ticket.ID)
	if errors.Is(err, store.ErrNotFound) {
		if closed {
			return nil // done/wontfix tickets get no thread unless reopened
		}
		_, err = b.ensureTicketThreadLocked(ctx, ticket)
		return err
	}
	if err != nil {
		return err
	}
	if closed {
		return b.closeThread(ctx, api, ticket, project, binding, obs)
	}
	return b.openThread(ctx, api, ticket, binding, obs)
}

// closeThread brings a closed ticket's thread to archived and locked. A
// thread found unlocked is being closed now: it is renamed while still
// editable, gets the close note, then is archived and locked.
func (b *Bot) closeThread(ctx context.Context, api discordAPI, ticket model.Ticket, project model.Project, binding model.ChannelBinding, obs threadObs) error {
	if obs.Archived && obs.Locked {
		return nil
	}
	if !obs.Locked {
		if obs.Archived {
			// Auto-archived while open: unarchive to note and rename.
			if err := b.setThreadState(ctx, api, binding, false, false); err != nil {
				return err
			}
			obs.Archived = false
		}
		b.joinThread(api, ticket.Key, binding.DiscordChannelID)
		b.renameThread(api, ticket, binding, obs)
		b.postThreadNote(ctx, api, ticket, binding, closeNote(ticket, project))
	}
	return b.setThreadState(ctx, api, binding, true, true)
}

// openThread brings an open ticket's thread to unlocked. A locked thread is
// a reopen: unarchive, unlock, then a note. Discord's auto-archive of an
// idle open thread is left alone.
func (b *Bot) openThread(ctx context.Context, api discordAPI, ticket model.Ticket, binding model.ChannelBinding, obs threadObs) error {
	if obs.Locked {
		if err := b.setThreadState(ctx, api, binding, false, false); err != nil {
			return err
		}
		obs.Archived, obs.Locked = false, false
		b.joinThread(api, ticket.Key, binding.DiscordChannelID)
		b.renameThread(api, ticket, binding, obs)
		b.postThreadNote(ctx, api, ticket, binding, reopenNote(ticket))
		return nil
	}
	if obs.Archived {
		return nil
	}
	b.joinThread(api, ticket.Key, binding.DiscordChannelID)
	b.renameThread(api, ticket, binding, obs)
	return nil
}

// openThreadForPost readies a ticket's thread for a post while the caller
// holds the ticket's lock. An open ticket without a thread gets one; a
// closed ticket without one gets none (the zero binding: record only). An
// archived or locked thread is unarchived and unlocked. The returned func,
// run after the post, closes a closed ticket's thread again: archive and
// lock if it was locked before the post, or the full close (note, archive,
// lock) if the ticket closed while its thread was still open.
func (b *Bot) openThreadForPost(ctx context.Context, api discordAPI, ticket model.Ticket) (model.ChannelBinding, func(), error) {
	project, err := b.store.GetProjectByID(ctx, ticket.ProjectID)
	if err != nil {
		return model.ChannelBinding{}, nil, fmt.Errorf("project for ticket %s: %w", ticket.Key, err)
	}
	closed := ticketClosed(ticket, project)
	binding, obs, err := b.currentThread(ctx, api, ticket.ID)
	if errors.Is(err, store.ErrNotFound) {
		if closed {
			return model.ChannelBinding{}, nil, nil
		}
		binding, err = b.ensureTicketThreadLocked(ctx, ticket)
		return binding, nil, err
	}
	if err != nil {
		return model.ChannelBinding{}, nil, err
	}
	wasLocked := obs.Locked
	if obs.Archived || obs.Locked {
		if err := b.setThreadState(ctx, api, binding, false, false); err != nil {
			// Post anyway: a webhook post still unarchives an unlocked thread.
			slog.Warn("discord: could not reopen thread for a post", "ticket", ticket.Key, "thread", binding.DiscordChannelID, "err", err)
		} else {
			obs.Archived, obs.Locked = false, false
			b.joinThread(api, ticket.Key, binding.DiscordChannelID)
		}
	}
	if !closed {
		return binding, nil, nil
	}
	return binding, func() {
		var err error
		if wasLocked {
			err = b.setThreadState(ctx, api, binding, true, true)
		} else {
			err = b.closeThread(ctx, api, ticket, project, binding, obs)
		}
		if err != nil {
			slog.Warn("discord: could not close thread again after a post", "ticket", ticket.Key, "thread", binding.DiscordChannelID, "err", err)
		}
	}, nil
}

// setThreadState sets a thread's archived and locked flags.
func (b *Bot) setThreadState(ctx context.Context, api discordAPI, binding model.ChannelBinding, archived, locked bool) error {
	id := binding.DiscordChannelID
	if _, err := api.ChannelEdit(id, &discordgo.ChannelEdit{Archived: &archived, Locked: &locked}); err != nil {
		if isUnknownChannel(err) {
			b.threadGone(ctx, binding)
		}
		return fmt.Errorf("discord set thread %s archived=%t locked=%t: %w", id, archived, locked, err)
	}
	b.updateThread(id, func(o *threadObs) { o.Archived, o.Locked = archived, locked })
	return nil
}

// renameThread renames an unarchived thread to match its ticket's title,
// best effort: it never waits out Discord's rename rate limit, and a failed
// rename is retried by a later sync.
func (b *Bot) renameThread(api discordAPI, ticket model.Ticket, binding model.ChannelBinding, obs threadObs) {
	want := ThreadName(ticket.Key, ticket.Title)
	if obs.Archived || obs.Name == want {
		return
	}
	id := binding.DiscordChannelID
	ctx, cancel := context.WithTimeout(context.Background(), renameTimeout)
	defer cancel()
	if _, err := api.ChannelEdit(id, &discordgo.ChannelEdit{Name: want}, discordgo.WithRetryOnRatelimit(false), discordgo.WithContext(ctx)); err != nil {
		slog.Info("discord: thread rename deferred (best effort)", "ticket", ticket.Key, "thread", id, "err", err)
		return
	}
	b.updateThread(id, func(o *threadObs) { o.Name = want })
}

// joinThread makes the bot a member of a thread (so it receives messages
// there), once per thread per process. It covers threads another bot
// instance created. Discord refuses to join an archived thread, so callers
// join after unarchiving.
func (b *Bot) joinThread(api discordAPI, ticketKey, id string) {
	b.threadMu.Lock()
	joined := b.joinedThreads[id]
	b.threadMu.Unlock()
	if joined {
		return
	}
	if err := api.ThreadJoin(id); err != nil {
		slog.Warn("discord: failed to join ticket thread", "ticket", ticketKey, "thread", id, "err", err)
		return
	}
	b.threadMu.Lock()
	if b.joinedThreads == nil {
		b.joinedThreads = make(map[string]bool)
	}
	b.joinedThreads[id] = true
	b.threadMu.Unlock()
}

// postThreadNote posts and records one of the bot's lifecycle notes in a
// ticket's thread.
func (b *Bot) postThreadNote(ctx context.Context, api discordAPI, ticket model.Ticket, binding model.ChannelBinding, content string) {
	boardID := b.threadBoardID(ctx, binding, ticket.ProjectID)
	if boardID == "" {
		return
	}
	msgID := b.deliver(api, boardID, binding.DiscordChannelID, noteAuthor, "", content, false, nil, nil)
	bindingID := binding.ID
	if _, err := b.store.AppendMessage(ctx, model.ChannelMessage{
		BindingID:        &bindingID,
		OwnerType:        model.OwnerTicket,
		OwnerID:          ticket.ID,
		Source:           "system",
		DiscordMessageID: msgID,
		AssumedRole:      "system",
		AuthorDisplay:    noteAuthor,
		TrustTier:        model.TrustInternal,
		Content:          content,
	}); err != nil {
		slog.Warn("discord: failed to record thread note", "ticket", ticket.Key, "err", err)
	}
}

func closeNote(ticket model.Ticket, project model.Project) string {
	if !ThreadStateFor(ticket.Status).Locked && project.ArchivedAt != nil {
		return fmt.Sprintf("**Project %s is archived.** This thread is now archived and locked.", project.Slug)
	}
	return fmt.Sprintf("**%s closed (%s).** This thread is now archived and locked; it reopens if the ticket does.", ticket.Key, ticket.Status)
}

func reopenNote(ticket model.Ticket) string {
	return fmt.Sprintf("**%s reopened (%s).** This thread is unlocked again.", ticket.Key, ticket.Status)
}

// isUnknownChannel reports whether err is Discord's 404 for a deleted
// channel or thread.
func isUnknownChannel(err error) bool {
	var re *discordgo.RESTError
	if !errors.As(err, &re) {
		return false
	}
	if re.Message != nil && re.Message.Code == discordgo.ErrCodeUnknownChannel {
		return true
	}
	return re.Response != nil && re.Response.StatusCode == http.StatusNotFound
}

// ── Gateway events ───────────────────────────────────────────────────────────

// onThreadUpdate drops the thread's cached state (the bot's own edits come
// back here too) and queues its ticket's sync, which re-reads Discord and
// repairs any drift: a hand rename, unlock or lock.
func (b *Bot) onThreadUpdate(_ *discordgo.Session, t *discordgo.ThreadUpdate) {
	if t == nil || t.Channel == nil || t.GuildID != b.cfg.DiscordGuildID {
		return
	}
	b.forgetThread(t.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	binding, err := b.store.GetBindingByChannelID(ctx, t.ID)
	if err != nil || binding.State != "active" || binding.OwnerType != model.OwnerTicket {
		return
	}
	b.enqueueTicketSync(binding.OwnerID)
}

func (b *Bot) onThreadDelete(_ *discordgo.Session, t *discordgo.ThreadDelete) {
	if t == nil || t.Channel == nil || t.GuildID != b.cfg.DiscordGuildID {
		return
	}
	b.channelDeleted(t.ID)
}

// channelDeleted handles THREAD_DELETE and CHANNEL_DELETE: an active binding
// (and, for a board, its threads) is marked deleted and its owner queued, so
// the next sync recreates what is still wanted. Legacy and archived bindings
// keep their state and are never recreated.
func (b *Bot) channelDeleted(channelID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	binding, err := b.store.GetBindingByChannelID(ctx, channelID)
	if err != nil || binding.State != "active" {
		return
	}
	if err := b.store.MarkBindingDetachedByChannelID(ctx, channelID, "deleted"); err != nil {
		slog.Warn("discord: failed to mark deleted binding", "channel", channelID, "err", err)
		return
	}
	b.forgetChannel(channelID)
	switch binding.OwnerType {
	case model.OwnerTicket:
		b.enqueueTicketSync(binding.OwnerID)
	case model.OwnerProject:
		b.enqueueProjectSync(binding.OwnerID)
	}
}
