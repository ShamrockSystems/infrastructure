package discord

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

func boardFixture() (*Bot, *fakeDiscordAPI, *fakeStore, model.Project, model.Ticket) {
	cfg := config.Config{
		DiscordGuildID:        "guild-1",
		DiscordActiveCategory: "cat-1",
		DiscordOperatorRoleID: "op-role",
		DiscordOperatorIDs:    []string{"op-user"},
		PublicURL:             "https://project.shamrock.systems",
	}
	f := &fakeDiscordAPI{}
	st := newFakeStore()
	proj := model.Project{ID: "proj-1", Slug: "infrastructure", Name: "Shamrock Infrastructure"}
	st.projects[proj.ID] = proj
	ticket := model.Ticket{
		ID: "ticket-1", ProjectID: proj.ID, ProjectSlug: proj.Slug,
		Key: "INFRA-39", Title: "Board channels and bare threads", Status: model.StatusReady,
	}
	st.tickets[ticket.ID] = ticket
	b := New(cfg, nil)
	b.store = st
	b.api = f
	return b, f, st, proj, ticket
}

func TestEnsureBoardChannelCreation(t *testing.T) {
	b, f, st, proj, _ := boardFixture()
	ctx := context.Background()

	binding, err := b.EnsureBoardChannel(ctx, proj)
	if err != nil {
		t.Fatal(err)
	}
	calls := f.callsTo("GuildChannelCreateComplex")
	if len(calls) != 1 {
		t.Fatalf("GuildChannelCreateComplex calls = %d, want 1", len(calls))
	}
	data, ok := calls[0].Args["data"].(discordgo.GuildChannelCreateData)
	if !ok {
		t.Fatalf("unexpected create args: %#v", calls[0].Args)
	}
	if data.Name != "infrastructure" || data.Type != discordgo.ChannelTypeGuildText || data.ParentID != "cat-1" {
		t.Fatalf("board channel create data: %+v", data)
	}
	if data.Topic != "https://project.shamrock.systems/projects/infrastructure" {
		t.Fatalf("board channel topic = %q", data.Topic)
	}
	if calls[0].Args["guildID"] != "guild-1" {
		t.Fatalf("board channel guild = %v", calls[0].Args["guildID"])
	}
	if binding.Kind != model.ChannelKindChannel || binding.OwnerType != model.OwnerProject || binding.OwnerID != proj.ID {
		t.Fatalf("board binding: %+v", binding)
	}
	if binding.ParentChannelID != "" || binding.DiscordChannelID == "" || binding.DiscordGuildID != "guild-1" || binding.DiscordCategoryID != "cat-1" {
		t.Fatalf("board binding fields: %+v", binding)
	}
	if got, err := st.GetBoardChannel(ctx, proj.ID); err != nil || got.ID != binding.ID {
		t.Fatalf("GetBoardChannel: %+v %v", got, err)
	}

	again, err := b.EnsureBoardChannel(ctx, proj)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != binding.ID || f.callCount("GuildChannelCreateComplex") != 1 {
		t.Fatalf("EnsureBoardChannel not idempotent: %+v calls=%d", again, f.callCount("GuildChannelCreateComplex"))
	}
}

func TestEnsureTicketThreadIsBareAndJoins(t *testing.T) {
	b, f, st, proj, ticket := boardFixture()
	ctx := context.Background()

	binding, err := b.EnsureTicketThread(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	board, err := st.GetBoardChannel(ctx, proj.ID)
	if err != nil {
		t.Fatalf("board channel not ensured before thread: %v", err)
	}
	startCalls := f.callsTo("ThreadStart")
	if len(startCalls) != 1 {
		t.Fatalf("ThreadStart calls = %d, want 1", len(startCalls))
	}
	args := startCalls[0].Args
	if args["channelID"] != board.DiscordChannelID {
		t.Fatalf("ThreadStart channel = %v, want board %s", args["channelID"], board.DiscordChannelID)
	}
	if args["name"] != ThreadName(ticket.Key, ticket.Title) {
		t.Fatalf("ThreadStart name = %v", args["name"])
	}
	if args["type"] != discordgo.ChannelTypeGuildPublicThread {
		t.Fatalf("ThreadStart type = %v, want public thread", args["type"])
	}
	if args["archiveDuration"] != 7*24*60 {
		t.Fatalf("ThreadStart archiveDuration = %v, want 10080", args["archiveDuration"])
	}
	if f.callCount("ThreadJoin") != 1 {
		t.Fatalf("ThreadJoin calls = %d, want 1", f.callCount("ThreadJoin"))
	}
	if f.callCount("ChannelMessageSendComplex") != 0 || f.callCount("WebhookExecute") != 0 {
		t.Fatal("bare thread must not post a starter card")
	}
	if binding.Kind != model.ChannelKindThread || binding.OwnerType != model.OwnerTicket || binding.OwnerID != ticket.ID {
		t.Fatalf("thread binding: %+v", binding)
	}
	if binding.ParentChannelID != board.DiscordChannelID {
		t.Fatalf("thread parent = %q, want board %q", binding.ParentChannelID, board.DiscordChannelID)
	}
	if binding.DiscordGuildID != "guild-1" || binding.DiscordCategoryID != board.DiscordCategoryID {
		t.Fatalf("thread binding guild/category: %+v", binding)
	}
	if got, err := st.GetTicketThread(ctx, ticket.ID); err != nil || got.ID != binding.ID {
		t.Fatalf("GetTicketThread: %+v %v", got, err)
	}

	again, err := b.EnsureTicketThread(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != binding.ID || f.callCount("ThreadStart") != 1 || f.callCount("ThreadJoin") != 1 {
		t.Fatalf("EnsureTicketThread not idempotent: %+v starts=%d joins=%d", again, f.callCount("ThreadStart"), f.callCount("ThreadJoin"))
	}
}

func TestPostTicketUsesThreadWebhook(t *testing.T) {
	b, f, st, _, ticket := boardFixture()
	ctx := context.Background()
	actor := "actor-1"

	msg, err := b.Post(ctx, PostTarget{OwnerType: model.OwnerTicket, OwnerID: ticket.ID}, &actor, "worker", "run-1", "herdr VM [worker]", model.TrustInternal, "hello thread", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	thread, err := st.GetTicketThread(ctx, ticket.ID)
	if err != nil {
		t.Fatal(err)
	}
	board, err := st.GetBoardChannel(ctx, ticket.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if f.callCount("ThreadStart") != 1 {
		t.Fatalf("ticket post did not lazily ensure its thread (ThreadStart=%d)", f.callCount("ThreadStart"))
	}
	if f.callCount("WebhookExecute") != 0 {
		t.Fatal("ticket post fell back to (or also posted in) the board channel")
	}
	execCalls := f.callsTo("WebhookThreadExecute")
	if len(execCalls) != 1 {
		t.Fatalf("WebhookThreadExecute calls = %d, want 1", len(execCalls))
	}
	if execCalls[0].Args["threadID"] != thread.DiscordChannelID {
		t.Fatalf("WebhookThreadExecute threadID = %v, want %q", execCalls[0].Args["threadID"], thread.DiscordChannelID)
	}
	whCalls := f.callsTo("WebhookCreate")
	if len(whCalls) != 1 || whCalls[0].Args["channelID"] != board.DiscordChannelID {
		t.Fatalf("webhook must be created on the board channel: %+v", whCalls)
	}
	if id, _ := execCalls[0].Args["webhookID"].(string); !strings.HasPrefix(id, "fake-webhook-") {
		t.Fatalf("WebhookThreadExecute webhookID = %v", execCalls[0].Args["webhookID"])
	}
	params := execCalls[0].Args["data"].(discordgo.WebhookParams)
	if params.Content != "hello thread" {
		t.Fatalf("posted content = %q", params.Content)
	}
	if params.Username != "herdr VM [worker]" || params.AvatarURL != SessionAvatarURL("run-1") {
		t.Fatalf("webhook author/avatar: %+v", params)
	}
	if f.callCount("ChannelMessageSendComplex") != 0 {
		t.Fatal("ticket thread post used a plain bot message instead of the webhook")
	}
	if msg.OwnerType != model.OwnerTicket || msg.OwnerID != ticket.ID || msg.Content != "hello thread" {
		t.Fatalf("stored message: %+v", msg)
	}
	if msg.BindingID == nil || *msg.BindingID != thread.ID {
		t.Fatalf("stored message binding = %v, want thread %s", msg.BindingID, thread.ID)
	}
	if msg.DiscordMessageID == nil || *msg.DiscordMessageID == "" {
		t.Fatalf("stored message missing Discord id: %+v", msg)
	}
}

func TestPostProjectUsesBoardWebhook(t *testing.T) {
	b, f, st, proj, _ := boardFixture()
	ctx := context.Background()

	msg, err := b.Post(ctx, PostTarget{OwnerType: model.OwnerProject, OwnerID: proj.ID}, nil, "orchestrator", "run-2", "orchestrator", model.TrustInternal, "board note", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	board, err := st.GetBoardChannel(ctx, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	if f.callCount("ThreadStart") != 0 {
		t.Fatal("project post created a ticket thread")
	}
	if f.callCount("WebhookThreadExecute") != 0 {
		t.Fatal("project post used WebhookThreadExecute")
	}
	execCalls := f.callsTo("WebhookExecute")
	if len(execCalls) != 1 {
		t.Fatalf("WebhookExecute calls = %d, want 1", len(execCalls))
	}
	params := execCalls[0].Args["data"].(discordgo.WebhookParams)
	if params.Content != "board note" {
		t.Fatalf("posted content = %q", params.Content)
	}
	if msg.OwnerType != model.OwnerProject || msg.OwnerID != proj.ID {
		t.Fatalf("stored message: %+v", msg)
	}
	if msg.BindingID == nil || *msg.BindingID != board.ID {
		t.Fatalf("stored message binding = %v, want board %s", msg.BindingID, board.ID)
	}
}

func TestPostEpicUsesBoardChannelWithPrefix(t *testing.T) {
	b, f, st, proj, _ := boardFixture()
	ctx := context.Background()
	epic := model.Epic{ID: "epic-1", ProjectID: proj.ID, Slug: "infra-22", Title: "Discord rework", Status: "open"}
	st.epics[epic.ID] = epic

	msg, err := b.Post(ctx, PostTarget{OwnerType: model.OwnerEpic, OwnerID: epic.ID}, nil, "orchestrator", "", "orchestrator", model.TrustInternal, "epic update", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.callCount("ThreadStart") != 0 || f.callCount("WebhookThreadExecute") != 0 {
		t.Fatal("epic post used a thread instead of the board channel")
	}
	execCalls := f.callsTo("WebhookExecute")
	if len(execCalls) != 1 {
		t.Fatalf("WebhookExecute calls = %d, want 1", len(execCalls))
	}
	params := execCalls[0].Args["data"].(discordgo.WebhookParams)
	if params.Content != "[epic infra-22] epic update" {
		t.Fatalf("epic post content = %q", params.Content)
	}
	if msg.OwnerType != model.OwnerEpic || msg.OwnerID != epic.ID || msg.Content != "epic update" {
		t.Fatalf("stored epic message: %+v", msg)
	}
	board, _ := st.GetBoardChannel(ctx, proj.ID)
	if msg.BindingID == nil || *msg.BindingID != board.ID {
		t.Fatalf("epic message binding = %v, want board %s", msg.BindingID, board.ID)
	}
}

func TestPostSplitsLongMessagesAndCachesWebhook(t *testing.T) {
	b, f, st, proj, _ := boardFixture()
	ctx := context.Background()

	long := strings.Repeat("x", maxPostRunes*2+120)
	msg, err := b.Post(ctx, PostTarget{OwnerType: model.OwnerProject, OwnerID: proj.ID}, nil, "orchestrator", "", "orchestrator", model.TrustInternal, long, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if msg.Content != long {
		t.Fatal("stored message should keep the full content")
	}
	parts := SplitMessage(long, maxPostRunes)
	if len(parts) != 3 {
		t.Fatalf("test content splits into %d parts, want 3", len(parts))
	}
	execCalls := f.callsTo("WebhookExecute")
	if len(execCalls) != len(parts) {
		t.Fatalf("WebhookExecute calls = %d, want %d", len(execCalls), len(parts))
	}
	for i, call := range execCalls {
		params := call.Args["data"].(discordgo.WebhookParams)
		if utf8.RuneCountInString(params.Content) > maxPostRunes {
			t.Fatalf("part %d is %d runes, over limit %d", i, utf8.RuneCountInString(params.Content), maxPostRunes)
		}
		if params.Content != parts[i] {
			t.Fatalf("part %d differs from SplitMessage", i)
		}
	}
	if f.callCount("WebhookCreate") != 1 || f.callCount("ChannelWebhooks") != 1 {
		t.Fatalf("webhook not cached: create=%d list=%d", f.callCount("WebhookCreate"), f.callCount("ChannelWebhooks"))
	}

	// A second post reuses the cached webhook; beyond four parts the last part
	// is truncated by SplitMessage.
	veryLong := strings.Repeat("y", maxPostRunes*5)
	if _, err := b.Post(ctx, PostTarget{OwnerType: model.OwnerProject, OwnerID: proj.ID}, nil, "orchestrator", "", "orchestrator", model.TrustInternal, veryLong, false, nil); err != nil {
		t.Fatal(err)
	}
	if f.callCount("WebhookCreate") != 1 || f.callCount("ChannelWebhooks") != 1 {
		t.Fatalf("webhook cache missed on second post: create=%d list=%d", f.callCount("WebhookCreate"), f.callCount("ChannelWebhooks"))
	}
	execCalls = f.callsTo("WebhookExecute")
	if len(execCalls) != len(parts)+maxMessageParts {
		t.Fatalf("total WebhookExecute calls = %d, want %d", len(execCalls), len(parts)+maxMessageParts)
	}
	last := execCalls[len(execCalls)-1].Args["data"].(discordgo.WebhookParams)
	if !strings.HasSuffix(last.Content, "…") {
		t.Fatalf("truncated final part %q lacks an ellipsis", last.Content)
	}
	boards, _ := st.GetBoardChannel(ctx, proj.ID)
	if boards.ID == "" {
		t.Fatal("board binding missing")
	}
}

func TestPostNoFallbackWhenThreadCreationFails(t *testing.T) {
	b, f, st, proj, ticket := boardFixture()
	ctx := context.Background()
	// The board channel exists; starting the ticket thread fails.
	if _, err := b.EnsureBoardChannel(ctx, proj); err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("missing Create Public Threads permission")
	f.threadStartFunc = func(_, _ string, _ discordgo.ChannelType, _ int) (*discordgo.Channel, error) {
		return nil, wantErr
	}

	if _, err := b.Post(ctx, PostTarget{OwnerType: model.OwnerTicket, OwnerID: ticket.ID}, nil, "worker", "", "agent", model.TrustInternal, "must not fall back", false, nil); !errors.Is(err, wantErr) {
		t.Fatalf("Post error = %v, want %v", err, wantErr)
	}
	if f.callCount("WebhookExecute") != 0 || f.callCount("WebhookThreadExecute") != 0 || f.callCount("ChannelMessageSendComplex") != 0 {
		t.Fatalf("failed thread ensure posted somewhere: board=%d thread=%d plain=%d",
			f.callCount("WebhookExecute"), f.callCount("WebhookThreadExecute"), f.callCount("ChannelMessageSendComplex"))
	}
	if len(st.messages) != 0 {
		t.Fatalf("failed thread ensure stored %d message(s)", len(st.messages))
	}
	if _, err := st.GetTicketThread(ctx, ticket.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("thread binding stored despite create failure: %v", err)
	}

	// An unknown target type is an error and posts nothing.
	if _, err := b.Post(ctx, PostTarget{OwnerType: "nonsense", OwnerID: "x"}, nil, "worker", "", "agent", model.TrustInternal, "nope", false, nil); err == nil {
		t.Fatal("unknown target type accepted")
	}
	if f.callCount("WebhookExecute") != 0 || f.callCount("WebhookThreadExecute") != 0 || f.callCount("ChannelMessageSendComplex") != 0 {
		t.Fatal("unknown target posted something")
	}
}

func TestSetTicketThreadStateArchivesAndLocks(t *testing.T) {
	b, f, _, _, ticket := boardFixture()
	ctx := context.Background()
	if _, err := b.EnsureTicketThread(ctx, ticket); err != nil {
		t.Fatal(err)
	}
	thread, err := b.store.GetTicketThread(ctx, ticket.ID)
	if err != nil {
		t.Fatal(err)
	}

	done := ticket
	done.Status = model.StatusDone
	if err := b.SetTicketThreadState(ctx, done); err != nil {
		t.Fatal(err)
	}
	edits := f.callsTo("ChannelEdit")
	if len(edits) != 1 {
		t.Fatalf("ChannelEdit calls = %d, want 1", len(edits))
	}
	if edits[0].Args["channelID"] != thread.DiscordChannelID {
		t.Fatalf("edited channel = %v, want thread %q", edits[0].Args["channelID"], thread.DiscordChannelID)
	}
	edit := edits[0].Args["data"].(discordgo.ChannelEdit)
	if edit.Archived == nil || !*edit.Archived || edit.Locked == nil || !*edit.Locked {
		t.Fatalf("done thread edit = %+v, want archived and locked", edit)
	}

	reopened := ticket
	reopened.Status = model.StatusReady
	if err := b.SetTicketThreadState(ctx, reopened); err != nil {
		t.Fatal(err)
	}
	edits = f.callsTo("ChannelEdit")
	edit = edits[len(edits)-1].Args["data"].(discordgo.ChannelEdit)
	if edit.Archived == nil || *edit.Archived || edit.Locked == nil || *edit.Locked {
		t.Fatalf("reopened thread edit = %+v, want unarchived and unlocked", edit)
	}
}
