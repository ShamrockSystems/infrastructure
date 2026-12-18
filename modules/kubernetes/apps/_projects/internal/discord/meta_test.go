// Fake-API tests for the ticket thread meta message (INFRA-96-G): first
// message placement, system author/row, Projects and Discord thread links,
// no ping, idempotence on retry and recreates, no later rewriting, no
// backfill for pre-existing threads, and subtask threads in the board channel.

package discord

import (
	"context"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	"shamrock.systems/projects/internal/model"
)

func TestThreadMetaMessageFirstWithLinksAndNoPing(t *testing.T) {
	b, f, st, proj, ticket := boardFixture()
	ctx := context.Background()

	ticket.Priority = "high"
	parent := model.Ticket{ID: "ticket-parent", ProjectID: proj.ID, Key: "INFRA-96", Title: "Parent ticket", Status: model.StatusInProgress}
	sub1 := model.Ticket{ID: "ticket-sub1", ProjectID: proj.ID, Key: "INFRA-109", Title: "Child one", Status: model.StatusReady}
	sub2 := model.Ticket{ID: "ticket-sub2", ProjectID: proj.ID, Key: "INFRA-110", Title: "Child two", Status: model.StatusBacklog}
	blocker := model.Ticket{ID: "ticket-blocker", ProjectID: proj.ID, Key: "INFRA-103", Title: "Blocker ticket", Status: model.StatusDone}
	dependent := model.Ticket{ID: "ticket-dependent", ProjectID: proj.ID, Key: "INFRA-120", Title: "Dependent ticket", Status: model.StatusTriage}
	for _, tk := range []model.Ticket{parent, sub1, sub2, blocker, dependent} {
		st.tickets[tk.ID] = tk
	}
	ticket.Parent = &model.TicketRef{Key: parent.Key, Title: parent.Title, Status: parent.Status}
	ticket.Subtasks = []model.TicketRef{
		{Key: sub1.Key, Title: sub1.Title, Status: sub1.Status},
		{Key: sub2.Key, Title: sub2.Title, Status: sub2.Status},
	}
	ticket.BlockedBy = []model.TicketDependency{{Key: blocker.Key, Title: blocker.Title, Status: blocker.Status, Resolved: true}}
	ticket.Blocks = []model.TicketDependency{{Key: dependent.Key, Title: dependent.Title, Status: dependent.Status}}
	st.tickets[ticket.ID] = ticket

	// Active thread bindings for three related tickets; sub2's binding is
	// deleted, so its meta link must stay Projects-only.
	for _, tk := range []model.Ticket{parent, sub1, blocker, dependent} {
		st.bindings["binding-"+tk.ID] = model.ChannelBinding{
			ID: "binding-" + tk.ID, OwnerType: model.OwnerTicket, OwnerID: tk.ID,
			DiscordGuildID: "guild-1", DiscordChannelID: "thread-" + tk.ID,
			DiscordCategoryID: "cat-1", Kind: model.ChannelKindThread,
			State: "active", Managed: true, Slug: tk.Key, MetaMessageID: "old-meta-" + tk.ID,
		}
	}
	st.bindings["binding-sub2-deleted"] = model.ChannelBinding{
		ID: "binding-sub2-deleted", OwnerType: model.OwnerTicket, OwnerID: sub2.ID,
		DiscordGuildID: "guild-1", DiscordChannelID: "thread-deleted-sub2",
		DiscordCategoryID: "cat-1", Kind: model.ChannelKindThread,
		State: "deleted", Managed: false, Slug: sub2.Key,
	}

	binding, err := b.EnsureTicketThread(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	board, err := st.GetBoardChannel(ctx, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	starts := f.callsTo("ThreadStart")
	if len(starts) != 1 || starts[0].Args["channelID"] != board.DiscordChannelID {
		t.Fatalf("thread not started in the project board channel: %+v", starts)
	}
	if binding.ParentChannelID != board.DiscordChannelID || binding.Kind != model.ChannelKindThread {
		t.Fatalf("thread binding: %+v", binding)
	}

	// The meta post is the first and only thread post, after ThreadStart.
	execCalls := f.callsTo("WebhookThreadExecute")
	if len(execCalls) != 1 {
		t.Fatalf("WebhookThreadExecute calls = %d, want 1 meta post", len(execCalls))
	}
	call := execCalls[0]
	if call.Args["threadID"] != binding.DiscordChannelID {
		t.Fatalf("meta posted to %v, want thread %q", call.Args["threadID"], binding.DiscordChannelID)
	}
	params := call.Args["data"].(discordgo.WebhookParams)
	if params.Username != metaAuthor || params.AvatarURL != "" {
		t.Fatalf("meta author/avatar = %q / %q", params.Username, params.AvatarURL)
	}
	if params.AllowedMentions == nil || len(params.AllowedMentions.Parse) != 0 || len(params.AllowedMentions.Roles) != 0 || len(params.AllowedMentions.Users) != 0 {
		t.Fatalf("meta message allows mentions: %+v", params.AllowedMentions)
	}
	if strings.Contains(params.Content, "<@") || strings.Contains(params.Content, "@everyone") || strings.Contains(params.Content, "@here") {
		t.Fatalf("meta content pings someone: %q", params.Content)
	}

	wantLines := []string{
		"[INFRA-39 · Board channels and bare threads](https://project.shamrock.systems/t/INFRA-39)",
		"status: ready · priority: high",
		"parent: [INFRA-96 · Parent ticket](https://project.shamrock.systems/t/INFRA-96) ([thread](https://discord.com/channels/guild-1/thread-ticket-parent))",
		"subtasks: [INFRA-109 · Child one](https://project.shamrock.systems/t/INFRA-109) ([thread](https://discord.com/channels/guild-1/thread-ticket-sub1)), [INFRA-110 · Child two](https://project.shamrock.systems/t/INFRA-110)",
		"blocked-by: [INFRA-103 · Blocker ticket](https://project.shamrock.systems/t/INFRA-103) ([thread](https://discord.com/channels/guild-1/thread-ticket-blocker))",
		"blocks: [INFRA-120 · Dependent ticket](https://project.shamrock.systems/t/INFRA-120) ([thread](https://discord.com/channels/guild-1/thread-ticket-dependent))",
	}
	for _, line := range wantLines {
		if !strings.Contains(params.Content, line) {
			t.Fatalf("meta content missing %q:\n%s", line, params.Content)
		}
	}
	if strings.Contains(params.Content, "thread-deleted-sub2") {
		t.Fatalf("meta linked a deleted thread:\n%s", params.Content)
	}

	if len(st.messages) != 1 {
		t.Fatalf("recorded %d message(s), want 1 meta row: %+v", len(st.messages), st.messages)
	}
	meta := st.messages[0]
	if meta.OwnerType != model.OwnerTicket || meta.OwnerID != ticket.ID || meta.BindingID == nil || *meta.BindingID != binding.ID {
		t.Fatalf("meta row owner/binding: %+v", meta)
	}
	if meta.Source != "system" || meta.AssumedRole != "system" || meta.AuthorDisplay != metaAuthor || meta.TrustTier != model.TrustInternal {
		t.Fatalf("meta row system fields: %+v", meta)
	}
	if meta.DiscordMessageID == nil || *meta.DiscordMessageID != binding.MetaMessageID || binding.MetaMessageID == "" {
		t.Fatalf("meta ids: binding=%q row=%v", binding.MetaMessageID, meta.DiscordMessageID)
	}
	if meta.Content != params.Content {
		t.Fatalf("meta row content differs from Discord content")
	}
	got, err := st.GetTicketThread(ctx, ticket.ID)
	if err != nil || got.MetaMessageID != binding.MetaMessageID {
		t.Fatalf("stored binding meta id = %q (%v), want %q", got.MetaMessageID, err, binding.MetaMessageID)
	}
}

func TestThreadMetaIsIdempotentAndRepostsOnRecreatedBinding(t *testing.T) {
	b, f, st, _, ticket := boardFixture()
	ctx := context.Background()

	first, err := b.EnsureTicketThread(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	if first.MetaMessageID == "" || f.callCount("ThreadStart") != 1 || f.callCount("WebhookThreadExecute") != 1 || len(st.messages) != 1 {
		t.Fatalf("first thread: binding=%+v starts=%d posts=%d messages=%d",
			first, f.callCount("ThreadStart"), f.callCount("WebhookThreadExecute"), len(st.messages))
	}

	// Retry: the active binding is returned and nothing is posted twice.
	again, err := b.EnsureTicketThread(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != first.ID || again.MetaMessageID != first.MetaMessageID {
		t.Fatalf("retry binding = %+v, want %+v", again, first)
	}
	if f.callCount("ThreadStart") != 1 || f.callCount("WebhookThreadExecute") != 1 || len(st.messages) != 1 {
		t.Fatalf("retry duplicated: starts=%d posts=%d messages=%d", f.callCount("ThreadStart"), f.callCount("WebhookThreadExecute"), len(st.messages))
	}

	// A deleted thread marks the binding detached; the recreated binding
	// gets a new thread and its own single meta message.
	f.deleteChannel(first.DiscordChannelID)
	if err := st.MarkBindingDetachedByChannelID(ctx, first.DiscordChannelID, "deleted"); err != nil {
		t.Fatal(err)
	}
	second, err := b.EnsureTicketThread(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID || second.DiscordChannelID == first.DiscordChannelID {
		t.Fatalf("binding not recreated: first=%+v second=%+v", first, second)
	}
	if second.MetaMessageID == "" || second.MetaMessageID == first.MetaMessageID {
		t.Fatalf("recreated binding meta id = %q, want a new id (old %q)", second.MetaMessageID, first.MetaMessageID)
	}
	if st.bindings[first.ID].MetaMessageID != first.MetaMessageID {
		t.Fatalf("old binding lost its meta id: %+v", st.bindings[first.ID])
	}
	if f.callCount("ThreadStart") != 2 || f.callCount("WebhookThreadExecute") != 2 || len(st.messages) != 2 {
		t.Fatalf("recreate: starts=%d posts=%d messages=%d, want 2/2/2",
			f.callCount("ThreadStart"), f.callCount("WebhookThreadExecute"), len(st.messages))
	}
	for _, threadID := range []string{first.DiscordChannelID, second.DiscordChannelID} {
		if posts := threadPosts(f, threadID); len(posts) != 1 || !strings.Contains(posts[0], ticket.Key) {
			t.Fatalf("thread %s posts = %q, want one meta post", threadID, posts)
		}
	}

	third, err := b.EnsureTicketThread(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	if third.ID != second.ID || third.MetaMessageID != second.MetaMessageID || f.callCount("WebhookThreadExecute") != 2 || len(st.messages) != 2 {
		t.Fatalf("ensure after recreate duplicated meta: %+v posts=%d", third, f.callCount("WebhookThreadExecute"))
	}
}

func TestThreadMetaNotRewrittenWhenLinksChangeLater(t *testing.T) {
	b, f, st, proj, ticket := boardFixture()
	ctx := context.Background()
	st.SetTicketsChangedHook(b.enqueueTicketSync)

	binding, err := b.EnsureTicketThread(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	if binding.MetaMessageID == "" {
		t.Fatal("new binding has no meta id")
	}

	child := model.Ticket{ID: "ticket-child", ProjectID: proj.ID, Key: "INFRA-111", Title: "Added later", Status: model.StatusReady}
	st.tickets[child.ID] = child
	ticket.Subtasks = []model.TicketRef{{Key: child.Key, Title: child.Title, Status: child.Status}}
	st.tickets[ticket.ID] = ticket
	b.enqueueTicketSync(ticket.ID)
	b.drainSyncQueue(ctx)
	b.Sweep(ctx)
	b.drainSyncQueue(ctx)

	again, err := b.EnsureTicketThread(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	if again.MetaMessageID != binding.MetaMessageID || len(threadPosts(f, binding.DiscordChannelID)) != 1 {
		t.Fatalf("meta rewrote after link change: binding=%+v main-thread-posts=%d",
			again, len(threadPosts(f, binding.DiscordChannelID)))
	}
	var mainMessages []model.ChannelMessage
	for _, m := range st.messages {
		if m.OwnerID == ticket.ID {
			mainMessages = append(mainMessages, m)
		}
	}
	if len(mainMessages) != 1 {
		t.Fatalf("main ticket recorded %d messages, want 1 meta: %+v", len(mainMessages), mainMessages)
	}
	if strings.Contains(mainMessages[0].Content, child.Key) {
		t.Fatalf("meta content changed after link edit:\n%s", mainMessages[0].Content)
	}
}

func TestNoMetaBackfillForExistingThreads(t *testing.T) {
	b, f, st, proj, ticket := lifecycleFixture(t)
	ctx := context.Background()

	board, err := b.EnsureBoardChannel(ctx, proj)
	if err != nil {
		t.Fatal(err)
	}
	f.track(&discordgo.Channel{
		ID: "prior-thread", Name: ThreadName(ticket.Key, ticket.Title),
		ParentID: board.DiscordChannelID, ThreadMetadata: &discordgo.ThreadMetadata{},
	})
	existing, err := st.CreateChannelBinding(ctx, model.ChannelBinding{
		OwnerType: model.OwnerTicket, OwnerID: ticket.ID, DiscordGuildID: "guild-1",
		DiscordChannelID: "prior-thread", DiscordCategoryID: "cat-1",
		Kind: model.ChannelKindThread, ParentChannelID: board.DiscordChannelID, Slug: ticket.Key,
	})
	if err != nil {
		t.Fatal(err)
	}
	if existing.MetaMessageID != "" {
		t.Fatalf("pre-existing binding unexpectedly has meta id %q", existing.MetaMessageID)
	}

	// Sync, sweep and an explicit ensure must all leave pre-existing threads
	// without a retroactive meta message.
	if err := b.SyncTicket(ctx, ticket.ID); err != nil {
		t.Fatal(err)
	}
	b.Sweep(ctx)
	b.drainSyncQueue(ctx)
	if _, err := b.EnsureTicketThread(ctx, ticket); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetTicketThread(ctx, ticket.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != existing.ID || got.MetaMessageID != "" {
		t.Fatalf("existing binding got meta backfill: %+v", got)
	}
	if f.callCount("WebhookThreadExecute") != 0 || f.callCount("WebhookExecute") != 0 || f.callCount("ChannelMessageSendComplex") != 0 {
		t.Fatalf("backfill posted something: thread=%d board=%d plain=%d",
			f.callCount("WebhookThreadExecute"), f.callCount("WebhookExecute"), f.callCount("ChannelMessageSendComplex"))
	}
	if len(st.messages) != 0 {
		t.Fatalf("backfill recorded %d message(s): %+v", len(st.messages), st.messages)
	}
}

func TestSubtaskGetsOwnThreadInBoardWithParentMetaLink(t *testing.T) {
	b, f, st, proj, parent := boardFixture()
	ctx := context.Background()

	st.bindings["parent-thread-binding"] = model.ChannelBinding{
		ID: "parent-thread-binding", OwnerType: model.OwnerTicket, OwnerID: parent.ID,
		DiscordGuildID: "guild-1", DiscordChannelID: "thread-parent",
		DiscordCategoryID: "cat-1", Kind: model.ChannelKindThread,
		State: "active", Managed: true, Slug: parent.Key,
	}
	sub := model.Ticket{
		ID: "ticket-sub", ProjectID: proj.ID, Key: "INFRA-40", Title: "Subtask work",
		Status: model.StatusReady, Priority: "medium",
		Parent: &model.TicketRef{Key: parent.Key, Title: parent.Title, Status: parent.Status},
	}
	st.tickets[sub.ID] = sub

	binding, err := b.EnsureTicketThread(ctx, sub)
	if err != nil {
		t.Fatal(err)
	}
	board, err := st.GetBoardChannel(ctx, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	starts := f.callsTo("ThreadStart")
	if len(starts) != 1 || starts[0].Args["channelID"] != board.DiscordChannelID || starts[0].Args["type"] != discordgo.ChannelTypeGuildPublicThread {
		t.Fatalf("subtask thread not started in the board channel: %+v", starts)
	}
	if binding.ParentChannelID != board.DiscordChannelID || binding.OwnerID != sub.ID {
		t.Fatalf("subtask thread binding: %+v", binding)
	}
	posts := f.callsTo("WebhookThreadExecute")
	if len(posts) != 1 || posts[0].Args["threadID"] != binding.DiscordChannelID {
		t.Fatalf("subtask meta post: %+v", posts)
	}
	params := posts[0].Args["data"].(discordgo.WebhookParams)
	wantParent := "[INFRA-39 · Board channels and bare threads](https://project.shamrock.systems/t/INFRA-39) ([thread](https://discord.com/channels/guild-1/thread-parent))"
	if !strings.Contains(params.Content, wantParent) {
		t.Fatalf("subtask meta missing parent Projects/thread link:\n%s", params.Content)
	}
	if !strings.Contains(params.Content, "[INFRA-40 · Subtask work](https://project.shamrock.systems/t/INFRA-40)") {
		t.Fatalf("subtask meta missing its own Projects link:\n%s", params.Content)
	}
}
