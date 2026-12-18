// Fake-API tests for the thread lifecycle reconcile (INFRA-22-C): open →
// done → reopened → wontfix, re-archiving after a late post, recreation
// after THREAD_DELETE (and after a delete the bot missed), rename, lazy
// thread backfill, and an archived project's read-only board.

package discord

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

// lifecycleFixture is boardFixture with the store hooks wired to the bot's
// sync queue, as connect does.
func lifecycleFixture(t *testing.T) (*Bot, *fakeDiscordAPI, *fakeStore, model.Project, model.Ticket) {
	t.Helper()
	b, f, st, proj, ticket := boardFixture()
	st.SetTicketsChangedHook(b.enqueueTicketSync)
	st.SetProjectsChangedHook(b.enqueueProjectSync)
	return b, f, st, proj, ticket
}

// threadState returns the fake's current state of a ticket's live thread.
func threadState(t *testing.T, f *fakeDiscordAPI, st *fakeStore, ticketID string) (model.ChannelBinding, discordgo.Channel) {
	t.Helper()
	binding, err := st.GetTicketThread(context.Background(), ticketID)
	if err != nil {
		t.Fatalf("ticket %s has no live thread: %v", ticketID, err)
	}
	ch, ok := f.state(binding.DiscordChannelID)
	if !ok {
		t.Fatalf("thread %s unknown to the fake", binding.DiscordChannelID)
	}
	if ch.ThreadMetadata == nil {
		ch.ThreadMetadata = &discordgo.ThreadMetadata{}
	}
	return binding, ch
}

// threadPosts returns the content of every webhook post into a thread.
func threadPosts(f *fakeDiscordAPI, threadID string) []string {
	var out []string
	for _, c := range f.callsTo("WebhookThreadExecute") {
		if c.Args["threadID"] == threadID {
			out = append(out, c.Args["data"].(discordgo.WebhookParams).Content)
		}
	}
	return out
}

// stateEdits returns the archived/locked edits made to a channel, in order,
// as "archived=X locked=Y".
func stateEdits(f *fakeDiscordAPI, channelID string) []string {
	var out []string
	for _, c := range f.callsTo("ChannelEdit") {
		if c.Args["channelID"] != channelID {
			continue
		}
		e := c.Args["data"].(discordgo.ChannelEdit)
		if e.Archived == nil && e.Locked == nil {
			continue
		}
		out = append(out, editString(e))
	}
	return out
}

func editString(e discordgo.ChannelEdit) string {
	s := ""
	if e.Archived != nil {
		if *e.Archived {
			s += "archived "
		} else {
			s += "unarchived "
		}
	}
	if e.Locked != nil {
		if *e.Locked {
			s += "locked"
		} else {
			s += "unlocked"
		}
	}
	return strings.TrimSpace(s)
}

// callTrace returns the calls touching a thread as short strings: "post:<content>"
// or "edit:<state>".
func callTrace(f *fakeDiscordAPI, threadID string) []string {
	var out []string
	for _, c := range f.allCalls() {
		switch c.Method {
		case "WebhookThreadExecute":
			if c.Args["threadID"] == threadID {
				out = append(out, "post:"+c.Args["data"].(discordgo.WebhookParams).Content)
			}
		case "ChannelEdit":
			if c.Args["channelID"] == threadID {
				e := c.Args["data"].(discordgo.ChannelEdit)
				if e.Name != "" {
					out = append(out, "rename:"+e.Name)
				}
				if e.Archived != nil || e.Locked != nil {
					out = append(out, "edit:"+editString(e))
				}
			}
		}
	}
	return out
}

func setStatus(st *fakeStore, ticket model.Ticket, status model.TicketStatus) model.Ticket {
	ticket.Status = status
	st.putTicket(ticket)
	return ticket
}

func TestThreadLifecycleOpenDoneReopenWontfix(t *testing.T) {
	b, f, st, _, ticket := lifecycleFixture(t)
	ctx := context.Background()

	// Created (ready): the hook queues a sync, which creates the thread.
	st.putTicket(ticket)
	b.drainSyncQueue(ctx)
	binding, ch := threadState(t, f, st, ticket.ID)
	thread := binding.DiscordChannelID
	if ch.ThreadMetadata.Archived || ch.ThreadMetadata.Locked || ch.Name != ThreadName(ticket.Key, ticket.Title) {
		t.Fatalf("new thread state: %+v %+v", ch, ch.ThreadMetadata)
	}

	// Done: close note, then archived and locked.
	ticket = setStatus(st, ticket, model.StatusDone)
	b.drainSyncQueue(ctx)
	_, ch = threadState(t, f, st, ticket.ID)
	if !ch.ThreadMetadata.Archived || !ch.ThreadMetadata.Locked {
		t.Fatalf("done thread not archived and locked: %+v", ch.ThreadMetadata)
	}
	trace := callTrace(f, thread)
	if len(trace) != 3 || !strings.HasPrefix(trace[0], "post:[INFRA-39 · ") || !strings.HasPrefix(trace[1], "post:**INFRA-39 closed (done).**") || trace[2] != "edit:archived locked" {
		t.Fatalf("close trace = %q, want meta, close note then archive+lock", trace)
	}

	// Idempotent: syncing again, or after a restart with an empty cache
	// (Discord's state is read back), changes nothing and posts no second
	// close note.
	before := len(f.allCalls())
	if err := b.SyncTicket(ctx, ticket.ID); err != nil {
		t.Fatal(err)
	}
	if got := len(f.allCalls()); got != before {
		t.Fatalf("in-sync SyncTicket made %d Discord call(s)", got-before)
	}
	restarted := New(b.cfg, nil)
	restarted.store = st
	restarted.api = f
	if err := restarted.SyncTicket(ctx, ticket.ID); err != nil {
		t.Fatal(err)
	}
	if len(callTrace(f, thread)) != 3 {
		t.Fatalf("restart re-closed the thread: %q", callTrace(f, thread))
	}

	// Reopened: unarchive and unlock, then a note.
	ticket = setStatus(st, ticket, model.StatusReady)
	b.drainSyncQueue(ctx)
	_, ch = threadState(t, f, st, ticket.ID)
	if ch.ThreadMetadata.Archived || ch.ThreadMetadata.Locked {
		t.Fatalf("reopened thread still closed: %+v", ch.ThreadMetadata)
	}
	trace = callTrace(f, thread)[3:]
	if len(trace) != 2 || trace[0] != "edit:unarchived unlocked" || !strings.HasPrefix(trace[1], "post:**INFRA-39 reopened (ready).**") {
		t.Fatalf("reopen trace = %q", trace)
	}

	// Wontfix: closed again, with its own note.
	ticket = setStatus(st, ticket, model.StatusWontFix)
	b.drainSyncQueue(ctx)
	_, ch = threadState(t, f, st, ticket.ID)
	if !ch.ThreadMetadata.Archived || !ch.ThreadMetadata.Locked {
		t.Fatalf("wontfix thread not archived and locked: %+v", ch.ThreadMetadata)
	}
	trace = callTrace(f, thread)[5:]
	if len(trace) != 2 || !strings.HasPrefix(trace[0], "post:**INFRA-39 closed (wontfix).**") || trace[1] != "edit:archived locked" {
		t.Fatalf("wontfix trace = %q", trace)
	}

	if f.callCount("ThreadStart") != 1 {
		t.Fatalf("lifecycle created %d threads, want 1", f.callCount("ThreadStart"))
	}
	// The notes are recorded on the ticket, as the system.
	var notes int
	for _, m := range st.messages {
		if m.OwnerType == model.OwnerTicket && m.OwnerID == ticket.ID && m.AuthorDisplay == noteAuthor && m.AssumedRole == "system" {
			notes++
		}
	}
	if notes != 3 {
		t.Fatalf("recorded %d lifecycle notes, want 3", notes)
	}
}

func TestOpenTicketToleratesAutoArchive(t *testing.T) {
	b, f, st, _, ticket := lifecycleFixture(t)
	ctx := context.Background()
	st.putTicket(ticket)
	b.drainSyncQueue(ctx)
	binding, _ := threadState(t, f, st, ticket.ID)

	// Discord's 7-day auto-archive of an idle open ticket: the THREAD_UPDATE
	// sync leaves it archived (no unarchive, no note).
	before := len(callTrace(f, binding.DiscordChannelID))
	f.setThreadState(binding.DiscordChannelID, true, false, "")
	b.onThreadUpdate(nil, &discordgo.ThreadUpdate{Channel: &discordgo.Channel{ID: binding.DiscordChannelID, GuildID: "guild-1"}})
	b.drainSyncQueue(ctx)
	if got := callTrace(f, binding.DiscordChannelID); len(got) != before {
		t.Fatalf("auto-archived open thread was touched: %q", got)
	}

	// The next post unarchives it (and leaves it open: the ticket is open).
	if _, err := b.Post(ctx, PostTarget{OwnerType: model.OwnerTicket, OwnerID: ticket.ID}, nil, "worker", "", "agent", model.TrustInternal, "back to work", false, nil); err != nil {
		t.Fatal(err)
	}
	trace := callTrace(f, binding.DiscordChannelID)[before:]
	if len(trace) != 2 || trace[0] != "edit:unarchived unlocked" || trace[1] != "post:back to work" {
		t.Fatalf("post to auto-archived thread trace = %q", trace)
	}
}

func TestLatePostToClosedTicketReArchives(t *testing.T) {
	b, f, st, _, ticket := lifecycleFixture(t)
	ctx := context.Background()
	st.putTicket(ticket)
	b.drainSyncQueue(ctx)
	binding, _ := threadState(t, f, st, ticket.ID)
	thread := binding.DiscordChannelID
	ticket = setStatus(st, ticket, model.StatusDone)
	b.drainSyncQueue(ctx)
	closed := len(callTrace(f, thread))

	// A late note to the closed ticket ("PR merged"): unarchive and unlock,
	// post, then archive and lock again, with no second close note.
	if _, err := b.Post(ctx, PostTarget{OwnerType: model.OwnerTicket, OwnerID: ticket.ID}, nil, "system", "", "herdr-runner", model.TrustInternal, "**PR merged:** #1", false, nil); err != nil {
		t.Fatal(err)
	}
	trace := callTrace(f, thread)[closed:]
	want := []string{"edit:unarchived unlocked", "post:**PR merged:** #1", "edit:archived locked"}
	if strings.Join(trace, "|") != strings.Join(want, "|") {
		t.Fatalf("late post trace = %q, want %q", trace, want)
	}
	_, ch := threadState(t, f, st, ticket.ID)
	if !ch.ThreadMetadata.Archived || !ch.ThreadMetadata.Locked {
		t.Fatalf("thread left open after a late post: %+v", ch.ThreadMetadata)
	}
	// A sync afterwards (e.g. from the THREAD_UPDATE events) finds it in
	// sync and posts nothing.
	f.setThreadState(thread, true, true, "")
	b.forgetThread(thread)
	b.enqueueTicketSync(ticket.ID)
	b.drainSyncQueue(ctx)
	if got := callTrace(f, thread)[closed:]; len(got) != 3 {
		t.Fatalf("sync after late post changed the thread: %q", got)
	}
}

func TestPostBeforeCloseSyncFinishesTheClose(t *testing.T) {
	b, f, st, _, ticket := lifecycleFixture(t)
	ctx := context.Background()
	st.putTicket(ticket)
	b.drainSyncQueue(ctx)
	binding, _ := threadState(t, f, st, ticket.ID)
	thread := binding.DiscordChannelID

	// The ticket closes, and a post arrives before its queued sync runs
	// (MarkMerged's note racing the hook): post, close note, archive+lock.
	ticket = setStatus(st, ticket, model.StatusDone)
	if _, err := b.Post(ctx, PostTarget{OwnerType: model.OwnerTicket, OwnerID: ticket.ID}, nil, "system", "", "herdr-runner", model.TrustInternal, "**PR merged:** #2", false, nil); err != nil {
		t.Fatal(err)
	}
	b.drainSyncQueue(ctx)
	trace := callTrace(f, thread)
	if len(trace) != 4 || !strings.HasPrefix(trace[0], "post:[INFRA-39 · ") || trace[1] != "post:**PR merged:** #2" || !strings.HasPrefix(trace[2], "post:**INFRA-39 closed (done).**") || trace[3] != "edit:archived locked" {
		t.Fatalf("trace = %q, want meta, post, close note, archive+lock", trace)
	}
	// The post is recorded before the close note.
	if n := len(st.messages); n < 2 || st.messages[n-2].Content != "**PR merged:** #2" || st.messages[n-1].AuthorDisplay != noteAuthor {
		t.Fatalf("message order: %+v", st.messages)
	}
}

func TestPostToClosedTicketWithoutThreadIsRecordOnly(t *testing.T) {
	b, f, st, _, ticket := lifecycleFixture(t)
	ctx := context.Background()
	ticket = setStatus(st, ticket, model.StatusDone)
	b.drainSyncQueue(ctx)
	msg, err := b.Post(ctx, PostTarget{OwnerType: model.OwnerTicket, OwnerID: ticket.ID}, nil, "system", "", "x", model.TrustInternal, "late", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.callCount("ThreadStart") != 0 || f.callCount("WebhookThreadExecute") != 0 || f.callCount("WebhookExecute") != 0 {
		t.Fatal("a closed ticket without a thread got one (or a post elsewhere)")
	}
	if msg.Content != "late" || msg.BindingID != nil || msg.DiscordMessageID != nil {
		t.Fatalf("record-only message: %+v", msg)
	}
}

func TestThreadDeleteRecreatesThread(t *testing.T) {
	b, f, st, _, ticket := lifecycleFixture(t)
	ctx := context.Background()
	st.putTicket(ticket)
	b.drainSyncQueue(ctx)
	old, _ := threadState(t, f, st, ticket.ID)

	// THREAD_DELETE marks the binding deleted and queues a sync, which
	// creates a new thread.
	f.deleteChannel(old.DiscordChannelID)
	b.onThreadDelete(nil, &discordgo.ThreadDelete{Channel: &discordgo.Channel{ID: old.DiscordChannelID, GuildID: "guild-1"}})
	if got := st.bindings[old.ID]; got.State != "deleted" {
		t.Fatalf("deleted thread binding state = %q", got.State)
	}
	b.drainSyncQueue(ctx)
	fresh, ch := threadState(t, f, st, ticket.ID)
	if fresh.ID == old.ID || fresh.DiscordChannelID == old.DiscordChannelID {
		t.Fatalf("thread not recreated: %+v", fresh)
	}
	if ch.ThreadMetadata.Archived || ch.ThreadMetadata.Locked {
		t.Fatalf("recreated thread is closed: %+v", ch.ThreadMetadata)
	}

	// A delete the bot missed (it was down): the next sync reads a 404,
	// marks the binding deleted and recreates the thread.
	f.deleteChannel(fresh.DiscordChannelID)
	restarted := New(b.cfg, nil)
	restarted.store = st
	restarted.api = f
	if err := restarted.SyncTicket(ctx, ticket.ID); err != nil {
		t.Fatal(err)
	}
	third, _ := threadState(t, f, st, ticket.ID)
	if third.ID == fresh.ID || st.bindings[fresh.ID].State != "deleted" {
		t.Fatalf("missed delete not repaired: third=%+v fresh=%+v", third, st.bindings[fresh.ID])
	}
	if f.callCount("ThreadStart") != 3 {
		t.Fatalf("ThreadStart = %d, want 3", f.callCount("ThreadStart"))
	}

	// A deleted thread of a closed ticket is not recreated.
	ticket = setStatus(st, ticket, model.StatusDone)
	b.drainSyncQueue(ctx)
	f.deleteChannel(third.DiscordChannelID)
	b.onThreadDelete(nil, &discordgo.ThreadDelete{Channel: &discordgo.Channel{ID: third.DiscordChannelID, GuildID: "guild-1"}})
	b.drainSyncQueue(ctx)
	if _, err := st.GetTicketThread(ctx, ticket.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("closed ticket got a new thread: %v", err)
	}
	if f.callCount("ThreadStart") != 3 {
		t.Fatalf("ThreadStart = %d after closed delete, want 3", f.callCount("ThreadStart"))
	}
}

func TestLegacyBindingsAreNeverRecreatedOrTouched(t *testing.T) {
	b, f, st, _, ticket := lifecycleFixture(t)
	ctx := context.Background()
	st.bindings["legacy-1"] = model.ChannelBinding{
		ID: "legacy-1", OwnerType: model.OwnerTicket, OwnerID: ticket.ID, DiscordGuildID: "guild-1",
		DiscordChannelID: "old-ticket-channel", Kind: model.ChannelKindChannel, State: "legacy", Slug: "infra-39",
	}
	st.bindings["legacy-2"] = model.ChannelBinding{
		ID: "legacy-2", OwnerType: model.OwnerEpic, OwnerID: "epic-1", DiscordGuildID: "guild-1",
		DiscordChannelID: "old-epic-channel", Kind: model.ChannelKindChannel, State: "legacy", Slug: "infra-22",
	}

	// The operator deletes the old channels by hand: the bindings stay legacy.
	b.onChannelDelete(nil, &discordgo.ChannelDelete{Channel: &discordgo.Channel{ID: "old-ticket-channel", GuildID: "guild-1"}})
	b.channelDeleted("old-epic-channel")
	if st.bindings["legacy-1"].State != "legacy" || st.bindings["legacy-2"].State != "legacy" {
		t.Fatalf("legacy bindings changed: %+v %+v", st.bindings["legacy-1"], st.bindings["legacy-2"])
	}

	b.reportLegacyChannels(ctx)
	b.Sweep(ctx)
	b.drainSyncQueue(ctx)
	for _, c := range f.allCalls() {
		for _, v := range c.Args {
			if v == "old-ticket-channel" || v == "old-epic-channel" {
				t.Fatalf("bot touched a legacy channel: %+v", c)
			}
		}
	}
	legacy, _ := st.ListLegacyBindings(ctx)
	if len(legacy) != 2 {
		t.Fatalf("ListLegacyBindings = %d, want 2", len(legacy))
	}
}

func TestBoardDeleteRecreatesBoardAndThreads(t *testing.T) {
	b, f, st, proj, ticket := lifecycleFixture(t)
	ctx := context.Background()
	st.putTicket(ticket)
	b.drainSyncQueue(ctx)
	oldThread, _ := threadState(t, f, st, ticket.ID)
	oldBoard, _ := st.GetBoardChannel(ctx, proj.ID)

	f.deleteChannel(oldBoard.DiscordChannelID)
	f.deleteChannel(oldThread.DiscordChannelID)
	b.onChannelDelete(nil, &discordgo.ChannelDelete{Channel: &discordgo.Channel{ID: oldBoard.DiscordChannelID, GuildID: "guild-1"}})
	if st.bindings[oldBoard.ID].State != "deleted" || st.bindings[oldThread.ID].State != "deleted" {
		t.Fatalf("board delete did not mark board and thread deleted: %q %q", st.bindings[oldBoard.ID].State, st.bindings[oldThread.ID].State)
	}
	b.drainSyncQueue(ctx)
	newBoard, err := st.GetBoardChannel(ctx, proj.ID)
	if err != nil || newBoard.DiscordChannelID == oldBoard.DiscordChannelID {
		t.Fatalf("board not recreated: %+v %v", newBoard, err)
	}
	newThread, _ := threadState(t, f, st, ticket.ID)
	if newThread.ParentChannelID != newBoard.DiscordChannelID {
		t.Fatalf("thread not recreated in the new board: %+v", newThread)
	}
}

func TestThreadRenameIsBestEffort(t *testing.T) {
	b, f, st, _, ticket := lifecycleFixture(t)
	ctx := context.Background()
	st.putTicket(ticket)
	b.drainSyncQueue(ctx)
	binding, _ := threadState(t, f, st, ticket.ID)
	thread := binding.DiscordChannelID

	// Title edit: the thread is renamed.
	ticket.Title = "Board channels, bare threads and lifecycle"
	st.putTicket(ticket)
	b.drainSyncQueue(ctx)
	_, ch := threadState(t, f, st, ticket.ID)
	if want := ThreadName(ticket.Key, ticket.Title); ch.Name != want {
		t.Fatalf("thread name = %q, want %q", ch.Name, want)
	}

	// Rate-limited: the rename is skipped, the sync still succeeds, and a
	// later sync retries.
	f.channelEditFunc = func(channelID string, _ *discordgo.ChannelEdit) (*discordgo.Channel, error) {
		return nil, &discordgo.RateLimitError{RateLimit: &discordgo.RateLimit{TooManyRequests: &discordgo.TooManyRequests{RetryAfter: 5 * time.Minute}, URL: "channels/" + channelID}}
	}
	ticket.Title = "Renamed again"
	st.putTicket(ticket)
	b.drainSyncQueue(ctx)
	if _, ch = threadState(t, f, st, ticket.ID); ch.Name == ThreadName(ticket.Key, ticket.Title) {
		t.Fatal("rate-limited rename applied")
	}
	f.channelEditFunc = nil
	if err := b.SyncTicket(ctx, ticket.ID); err != nil {
		t.Fatal(err)
	}
	if _, ch = threadState(t, f, st, ticket.ID); ch.Name != ThreadName(ticket.Key, ticket.Title) {
		t.Fatalf("rename not retried: %q", ch.Name)
	}

	// A hand rename in Discord is put back after its THREAD_UPDATE.
	f.setThreadState(thread, false, false, "something else")
	b.onThreadUpdate(nil, &discordgo.ThreadUpdate{Channel: &discordgo.Channel{ID: thread, GuildID: "guild-1"}})
	b.drainSyncQueue(ctx)
	if _, ch = threadState(t, f, st, ticket.ID); ch.Name != ThreadName(ticket.Key, ticket.Title) {
		t.Fatalf("hand rename not reverted: %q", ch.Name)
	}
}

func TestSweepBackfillsThreadsLazily(t *testing.T) {
	b, f, st, proj, ticket := lifecycleFixture(t)
	ctx := context.Background()
	open2 := model.Ticket{ID: "ticket-2", ProjectID: proj.ID, Key: "INFRA-40", Title: "Lifecycle", Status: model.StatusInProgress}
	done := model.Ticket{ID: "ticket-3", ProjectID: proj.ID, Key: "INFRA-41", Title: "Done already", Status: model.StatusDone}
	wontfix := model.Ticket{ID: "ticket-4", ProjectID: proj.ID, Key: "INFRA-42", Title: "Never", Status: model.StatusWontFix}
	// Tickets that predate threads: stored without firing the hook.
	for _, tk := range []model.Ticket{ticket, open2, done, wontfix} {
		st.tickets[tk.ID] = tk
	}

	b.Sweep(ctx)
	b.drainSyncQueue(ctx)
	if f.callCount("GuildChannelCreateComplex") != 1 {
		t.Fatalf("board channels created = %d, want 1", f.callCount("GuildChannelCreateComplex"))
	}
	for _, tk := range []model.Ticket{ticket, open2} {
		if _, err := st.GetTicketThread(ctx, tk.ID); err != nil {
			t.Fatalf("open ticket %s not backfilled: %v", tk.Key, err)
		}
	}
	for _, tk := range []model.Ticket{done, wontfix} {
		if _, err := st.GetTicketThread(ctx, tk.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("closed ticket %s got a thread", tk.Key)
		}
	}
	if f.callCount("ThreadStart") != 2 {
		t.Fatalf("ThreadStart = %d, want 2", f.callCount("ThreadStart"))
	}

	// A second sweep is a no-op on Discord.
	before := len(f.allCalls())
	b.Sweep(ctx)
	b.drainSyncQueue(ctx)
	if got := len(f.allCalls()); got != before {
		t.Fatalf("second sweep made %d Discord call(s)", got-before)
	}

	// Reopening a done ticket backfills its thread.
	setStatus(st, done, model.StatusReady)
	b.drainSyncQueue(ctx)
	if _, err := st.GetTicketThread(ctx, done.ID); err != nil {
		t.Fatalf("reopened ticket has no thread: %v", err)
	}
}

func TestSyncJoinsThreadsItDidNotCreate(t *testing.T) {
	b, f, st, proj, ticket := lifecycleFixture(t)
	ctx := context.Background()
	board, err := b.EnsureBoardChannel(ctx, proj)
	if err != nil {
		t.Fatal(err)
	}
	// A thread made by an earlier bot process: known to the store and
	// Discord, not joined by this process.
	f.track(&discordgo.Channel{ID: "prior-thread", Name: ThreadName(ticket.Key, ticket.Title), ParentID: board.DiscordChannelID, ThreadMetadata: &discordgo.ThreadMetadata{}})
	if _, err := st.CreateChannelBinding(ctx, model.ChannelBinding{
		OwnerType: model.OwnerTicket, OwnerID: ticket.ID, DiscordGuildID: "guild-1",
		DiscordChannelID: "prior-thread", Kind: model.ChannelKindThread, ParentChannelID: board.DiscordChannelID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.SyncTicket(ctx, ticket.ID); err != nil {
		t.Fatal(err)
	}
	joins := f.callsTo("ThreadJoin")
	if len(joins) != 1 || joins[0].Args["id"] != "prior-thread" {
		t.Fatalf("ThreadJoin calls = %+v", joins)
	}
	if err := b.SyncTicket(ctx, ticket.ID); err != nil {
		t.Fatal(err)
	}
	if f.callCount("ThreadJoin") != 1 {
		t.Fatal("joined the same thread twice")
	}
}

func TestArchivedProjectBoardReadOnlyAndThreadsClosed(t *testing.T) {
	b, f, st, proj, ticket := lifecycleFixture(t)
	ctx := context.Background()
	st.putTicket(ticket)
	b.drainSyncQueue(ctx)
	board, _ := st.GetBoardChannel(ctx, proj.ID)
	binding, _ := threadState(t, f, st, ticket.ID)

	now := time.Now()
	proj.ArchivedAt = &now
	st.projects[proj.ID] = proj
	b.enqueueProjectSync(proj.ID)
	b.drainSyncQueue(ctx)

	sets := f.callsTo("ChannelPermissionSet")
	if len(sets) != 1 {
		t.Fatalf("ChannelPermissionSet calls = %d, want 1", len(sets))
	}
	a := sets[0].Args
	if a["channelID"] != board.DiscordChannelID || a["targetID"] != "guild-1" || a["targetType"] != discordgo.PermissionOverwriteTypeRole {
		t.Fatalf("permission set args: %+v", a)
	}
	if deny := a["deny"].(int64); deny&discordgo.PermissionSendMessages == 0 || deny&discordgo.PermissionSendMessagesInThreads == 0 || deny&discordgo.PermissionCreatePublicThreads == 0 {
		t.Fatalf("board deny bits = %b", deny)
	}
	if f.isDeleted(board.DiscordChannelID) || f.callCount("GuildChannelCreateComplex") != 1 {
		t.Fatal("archived board was not kept in place")
	}
	if _, ch := threadState(t, f, st, ticket.ID); !ch.ThreadMetadata.Archived || !ch.ThreadMetadata.Locked {
		t.Fatalf("archived project's open thread not closed: %+v", ch.ThreadMetadata)
	}
	if posts := threadPosts(f, binding.DiscordChannelID); len(posts) != 2 || !strings.Contains(posts[0], "/t/INFRA-39") || !strings.Contains(posts[1], "is archived") {
		t.Fatalf("archived project close note: %q", posts)
	}

	// Once per board per process.
	b.Sweep(ctx)
	b.drainSyncQueue(ctx)
	if f.callCount("ChannelPermissionSet") != 1 {
		t.Fatalf("board made read-only %d times", f.callCount("ChannelPermissionSet"))
	}
}

func TestKeyedLocksSerialisePerKey(t *testing.T) {
	var k keyedLocks
	unlockA := k.lock("a")
	done := make(chan struct{})
	go func() {
		unlock := k.lock("a")
		unlock()
		close(done)
	}()
	// Another key is independent.
	unlockB := k.lock("b")
	unlockB()
	select {
	case <-done:
		t.Fatal("second lock on the same key did not wait")
	case <-time.After(20 * time.Millisecond):
	}
	unlockA()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("waiter never got the lock")
	}
	k.mu.Lock()
	n := len(k.m)
	k.mu.Unlock()
	if n != 0 {
		t.Fatalf("keyedLocks kept %d idle entries", n)
	}
}

func TestSyncQueueDeduplicates(t *testing.T) {
	q := newSyncQueue()
	q.push("ticket:a")
	q.push("ticket:b")
	q.push("ticket:a")
	var got []string
	for {
		k, ok := q.pop()
		if !ok {
			break
		}
		got = append(got, k)
	}
	if strings.Join(got, ",") != "ticket:a,ticket:b" {
		t.Fatalf("queue order = %v", got)
	}
	q.push("ticket:a")
	if k, _ := q.pop(); k != "ticket:a" {
		t.Fatal("a processed key could not be queued again")
	}
}
