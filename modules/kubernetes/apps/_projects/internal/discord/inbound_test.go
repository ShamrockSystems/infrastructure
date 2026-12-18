// Tests for inbound Discord messages (INFRA-22-D): which messages are
// ingested, how trust is resolved, when operator replies are steered, the
// delivery reactions, and how slash commands choose their run scope.

package discord

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/bwmarrin/discordgo"
	"shamrock.systems/projects/internal/model"
)

func inboundFixture(t *testing.T) (*Bot, *fakeDiscordAPI, *fakeStore, model.Project, model.Ticket, model.ChannelBinding, model.ChannelBinding) {
	t.Helper()
	b, f, st, proj, ticket := boardFixture()
	b.botUserID = "bot-user"
	ctx := context.Background()
	board, err := b.EnsureBoardChannel(ctx, proj)
	if err != nil {
		t.Fatal(err)
	}
	thread, err := b.EnsureTicketThread(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	// Thread creation records the first-message meta system row; these tests
	// are about inbound chat, so start from an empty conversation.
	st.mu.Lock()
	st.messages = nil
	st.mu.Unlock()
	return b, f, st, proj, ticket, board, thread
}

var inboundMsgSeq int

func newInboundMessage(channelID, authorID, content string) *discordgo.MessageCreate {
	inboundMsgSeq++
	return &discordgo.MessageCreate{Message: &discordgo.Message{
		ID:        fmt.Sprintf("in-msg-%d", inboundMsgSeq),
		ChannelID: channelID,
		GuildID:   "guild-1",
		Author:    &discordgo.User{ID: authorID, Username: "discord-user"},
		Type:      discordgo.MessageTypeDefault,
		Content:   content,
	}}
}

func TestInboundIgnoresSystemMessagesEchoesAndUnknownChannels(t *testing.T) {
	b, f, st, proj, _, _, thread := inboundFixture(t)

	// Thread-created, thread starter, pins, joins and other system events
	// are not chat and must never be stored or steered.
	for _, typ := range []discordgo.MessageType{
		discordgo.MessageTypeThreadCreated,
		discordgo.MessageTypeThreadStarterMessage,
		discordgo.MessageTypeChannelPinnedMessage,
		discordgo.MessageTypeGuildMemberJoin,
	} {
		m := newInboundMessage(thread.DiscordChannelID, "op-user", "system")
		m.Type = typ
		b.onMessageCreate(nil, m)
	}

	// The bot's own message and webhook echoes are ignored.
	m := newInboundMessage(thread.DiscordChannelID, "bot-user", "own message")
	b.onMessageCreate(nil, m)

	b.webhookIDs["wh-1"] = true
	m = newInboundMessage(thread.DiscordChannelID, "hook-user", "known echo")
	m.WebhookID = "wh-1"
	b.onMessageCreate(nil, m)

	m = newInboundMessage(thread.DiscordChannelID, "hook-user", "unknown echo")
	m.WebhookID = "wh-not-cached"
	b.onMessageCreate(nil, m)

	// An unknown channel, a hand-made thread in the board channel, and a
	// legacy unmanaged binding are all ignored.
	b.onMessageCreate(nil, newInboundMessage("unknown-channel", "op-user", "nope"))
	b.onMessageCreate(nil, newInboundMessage("hand-made-thread", "op-user", "nope"))
	st.mu.Lock()
	st.bindings["legacy-1"] = model.ChannelBinding{
		ID: "legacy-1", OwnerType: model.OwnerProject, OwnerID: proj.ID,
		DiscordGuildID: "guild-1", DiscordChannelID: "legacy-channel",
		DiscordCategoryID: "cat-1", Kind: model.ChannelKindChannel,
		State: "legacy", Managed: false, Slug: "old",
	}
	st.mu.Unlock()
	b.onMessageCreate(nil, newInboundMessage("legacy-channel", "op-user", "nope"))

	if len(st.messages) != 0 {
		t.Fatalf("ignored messages recorded %d row(s): %+v", len(st.messages), st.messages)
	}
	if len(st.steering) != 0 {
		t.Fatalf("ignored messages queued steering: %+v", st.steering)
	}
	if f.callCount("MessageReactionAdd") != 0 {
		t.Fatalf("ignored messages got reactions: %+v", f.callsTo("MessageReactionAdd"))
	}
}

func TestInboundDefaultAndReplyHandled(t *testing.T) {
	b, _, st, _, _, _, thread := inboundFixture(t)
	reply := newInboundMessage(thread.DiscordChannelID, "op-user", "reply")
	reply.Type = discordgo.MessageTypeReply
	b.onMessageCreate(nil, newInboundMessage(thread.DiscordChannelID, "op-user", "default"))
	b.onMessageCreate(nil, reply)
	if len(st.messages) != 2 {
		t.Fatalf("default+reply stored %d messages, want 2", len(st.messages))
	}
}

func TestInboundTrustOperatorNotLoweredByPrincipal(t *testing.T) {
	b, _, st, _, _, _, thread := inboundFixture(t)
	st.prins["p-mapped"] = model.Principal{
		ID: "p-mapped", DiscordActorID: "op-role-user", DisplayName: "Mapped Operator",
		TrustTier: model.TrustForeign,
	}
	m := newInboundMessage(thread.DiscordChannelID, "op-role-user", "operator role")
	m.Member = &discordgo.Member{Roles: []string{"op-role"}}
	b.onMessageCreate(nil, m)
	if len(st.messages) != 1 {
		t.Fatalf("recorded %d messages, want 1", len(st.messages))
	}
	got := st.messages[0]
	if got.TrustTier != model.TrustOperator || got.AssumedRole != "operator" {
		t.Fatalf("operator role trust = %q assumed_role=%q, want operator/operator", got.TrustTier, got.AssumedRole)
	}
	if got.ActorPrincipalID == nil || *got.ActorPrincipalID != "p-mapped" {
		t.Fatalf("mapped principal not used for actor: %+v", got.ActorPrincipalID)
	}
	if got.AuthorDisplay != "Mapped Operator" {
		t.Fatalf("author display = %q, want mapped principal display", got.AuthorDisplay)
	}

	// Operator ID too.
	m = newInboundMessage(thread.DiscordChannelID, "op-user", "operator id")
	b.onMessageCreate(nil, m)
	if st.messages[1].TrustTier != model.TrustOperator || st.messages[1].AssumedRole != "operator" {
		t.Fatalf("operator ID trust = %q assumed_role=%q", st.messages[1].TrustTier, st.messages[1].AssumedRole)
	}

	// A mapped principal with operator trust raises a non-operator sender.
	st.prins["p-op"] = model.Principal{ID: "p-op", DiscordActorID: "mapped-op", TrustTier: model.TrustOperator}
	b.onMessageCreate(nil, newInboundMessage(thread.DiscordChannelID, "mapped-op", "raised"))
	if st.messages[2].TrustTier != model.TrustOperator || st.messages[2].AssumedRole != "operator" {
		t.Fatalf("mapped operator trust = %q assumed_role=%q", st.messages[2].TrustTier, st.messages[2].AssumedRole)
	}
}

func TestInboundForeignAndInternalNeverSteered(t *testing.T) {
	b, f, st, _, ticket, _, thread := inboundFixture(t)
	run, err := st.CreateRun(context.Background(), model.AgentRun{
		ProjectID: ticket.ProjectID, TicketID: &ticket.ID, AssumedRole: "worker",
		Backend: "qwen:high", Status: model.RunWorking,
	})
	if err != nil {
		t.Fatal(err)
	}
	st.prins["p-internal"] = model.Principal{ID: "p-internal", DiscordActorID: "internal-user", TrustTier: model.TrustInternal}

	// Foreign sender with no principal.
	b.onMessageCreate(nil, newInboundMessage(thread.DiscordChannelID, "stranger", "ignore me"))
	// Mapped internal principal.
	b.onMessageCreate(nil, newInboundMessage(thread.DiscordChannelID, "internal-user", "internal note"))

	if len(st.messages) != 2 {
		t.Fatalf("recorded %d messages, want 2", len(st.messages))
	}
	if st.messages[0].TrustTier != model.TrustForeign {
		t.Fatalf("foreign trust = %q", st.messages[0].TrustTier)
	}
	if st.messages[1].TrustTier != model.TrustInternal || st.messages[1].AssumedRole != "" {
		t.Fatalf("internal trust = %q assumed_role=%q", st.messages[1].TrustTier, st.messages[1].AssumedRole)
	}
	if len(st.steering) != 0 {
		t.Fatalf("non-operator messages queued steering for %s: %+v", run.ID, st.steering)
	}
	if f.callCount("MessageReactionAdd") != 0 {
		t.Fatalf("non-operator messages got reactions: %+v", f.callsTo("MessageReactionAdd"))
	}
}

func TestOperatorReplyInThreadSteersRunAndAcks(t *testing.T) {
	b, f, st, _, ticket, _, thread := inboundFixture(t)
	run, err := st.CreateRun(context.Background(), model.AgentRun{
		ProjectID: ticket.ProjectID, TicketID: &ticket.ID, AssumedRole: "worker",
		Backend: "qwen:high", Status: model.RunWorking,
	})
	if err != nil {
		t.Fatal(err)
	}
	m := newInboundMessage(thread.DiscordChannelID, "op-user", "please also fix the docs")
	m.Attachments = []*discordgo.MessageAttachment{{URL: "https://cdn.discordapp.com/attachments/1/shot.png"}}
	b.onMessageCreate(nil, m)

	if len(st.messages) != 1 {
		t.Fatalf("recorded %d messages, want 1", len(st.messages))
	}
	got := st.messages[0]
	if got.OwnerType != model.OwnerTicket || got.OwnerID != ticket.ID {
		t.Fatalf("stored on %s/%s, want ticket %s", got.OwnerType, got.OwnerID, ticket.ID)
	}
	if got.TrustTier != model.TrustOperator || got.AssumedRole != "operator" || got.Source != "discord" {
		t.Fatalf("stored message: %+v", got)
	}
	if got.BindingID == nil || *got.BindingID != thread.ID {
		t.Fatalf("stored binding = %v, want thread %s", got.BindingID, thread.ID)
	}
	var urls []string
	if err := json.Unmarshal(got.Attachments, &urls); err != nil || len(urls) != 1 || urls[0] != "https://cdn.discordapp.com/attachments/1/shot.png" {
		t.Fatalf("attachments = %s (%v)", got.Attachments, err)
	}

	if len(st.steering) != 1 {
		t.Fatalf("queued %d steering rows, want 1", len(st.steering))
	}
	sm := st.steering[0]
	wantMsg := "[Operator reply in INFRA-39's Discord thread] please also fix the docs"
	if sm.RunID != run.ID || sm.Mode != model.SteerQueue || sm.Message != wantMsg || sm.SenderDiscordID != "op-user" {
		t.Fatalf("steering row = %+v, want run=%s queue message=%q", sm, run.ID, wantMsg)
	}
	reactions := f.callsTo("MessageReactionAdd")
	if len(reactions) != 1 || reactions[0].Args["channelID"] != thread.DiscordChannelID || reactions[0].Args["messageID"] != m.ID || reactions[0].Args["emojiID"] != "👀" {
		t.Fatalf("queued reactions = %+v, want 👀 on %s/%s", reactions, thread.DiscordChannelID, m.ID)
	}

	// The runner's delivery ack asks the bot to react with ✅.
	b.SteerAcked(context.Background(), sm.ID, "delivered")
	reactions = f.callsTo("MessageReactionAdd")
	if len(reactions) != 2 || reactions[1].Args["emojiID"] != "✅" || reactions[1].Args["messageID"] != m.ID {
		t.Fatalf("ack reactions = %+v, want ✅ on %s", reactions, m.ID)
	}

	// Editing the message updates the stored record but never steers again.
	upd := &discordgo.MessageUpdate{Message: &discordgo.Message{ID: m.ID, GuildID: "guild-1", Content: "edited text"}}
	b.onMessageUpdate(nil, upd)
	if st.messages[0].Content != "edited text" {
		t.Fatalf("edited content = %q", st.messages[0].Content)
	}
	if len(st.steering) != 1 {
		t.Fatalf("edit queued steering again: %+v", st.steering)
	}
	if f.callCount("MessageReactionAdd") != 2 {
		t.Fatalf("edit caused reactions: %+v", f.callsTo("MessageReactionAdd"))
	}
}

func TestBoardChannelOperatorMessageSteersOnlyOrchestratorRun(t *testing.T) {
	b, f, st, proj, ticket, board, _ := inboundFixture(t)
	ctx := context.Background()
	orch, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, AssumedRole: "orchestrator", Backend: "qwen:high", Status: model.RunWorking,
	})
	if err != nil {
		t.Fatal(err)
	}
	noTicketWorker, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, AssumedRole: "worker", Backend: "qwen:high", Status: model.RunWorking,
	})
	if err != nil {
		t.Fatal(err)
	}
	ticketWorker, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &ticket.ID, AssumedRole: "worker", Backend: "qwen:high", Status: model.RunWorking,
	})
	if err != nil {
		t.Fatal(err)
	}

	m := newInboundMessage(board.DiscordChannelID, "op-user", "check the board")
	b.onMessageCreate(nil, m)
	if len(st.messages) != 1 {
		t.Fatalf("recorded %d messages, want 1", len(st.messages))
	}
	got := st.messages[0]
	if got.OwnerType != model.OwnerProject || got.OwnerID != proj.ID || got.TrustTier != model.TrustOperator {
		t.Fatalf("board message stored as %+v", got)
	}
	if len(st.steering) != 1 {
		t.Fatalf("queued %d steering rows, want 1", len(st.steering))
	}
	sm := st.steering[0]
	if sm.RunID != orch.ID || sm.Mode != model.SteerQueue || sm.Message != "check the board" {
		t.Fatalf("board steering = %+v, want orchestrator %s raw content", sm, orch.ID)
	}
	if sm.RunID == noTicketWorker.ID || sm.RunID == ticketWorker.ID {
		t.Fatalf("board message steered a non-orchestrator run")
	}
	reactions := f.callsTo("MessageReactionAdd")
	if len(reactions) != 1 || reactions[0].Args["channelID"] != board.DiscordChannelID || reactions[0].Args["emojiID"] != "👀" {
		t.Fatalf("board reactions = %+v", reactions)
	}

	// With no active orchestrator, a board message is recorded but not steered.
	if err := st.UpdateRunStatus(ctx, orch.ID, model.RunFinished, "", "", 0, ""); err != nil {
		t.Fatal(err)
	}
	b.onMessageCreate(nil, newInboundMessage(board.DiscordChannelID, "op-user", "anyone?"))
	if len(st.messages) != 2 {
		t.Fatalf("recorded %d messages, want 2", len(st.messages))
	}
	if len(st.steering) != 1 {
		t.Fatalf("board message without orchestrator queued steering: %+v", st.steering)
	}
}

func TestTicketThreadWithoutActiveRunRecordsOnly(t *testing.T) {
	b, f, st, _, ticket, _, thread := inboundFixture(t)
	b.onMessageCreate(nil, newInboundMessage(thread.DiscordChannelID, "op-user", "thanks"))
	if len(st.messages) != 1 || st.messages[0].OwnerID != ticket.ID || st.messages[0].TrustTier != model.TrustOperator {
		t.Fatalf("recorded messages = %+v", st.messages)
	}
	if len(st.steering) != 0 {
		t.Fatalf("no-run reply queued steering: %+v", st.steering)
	}
	if f.callCount("MessageReactionAdd") != 0 {
		t.Fatalf("no-run reply got reactions: %+v", f.callsTo("MessageReactionAdd"))
	}
}

func TestBindingScope(t *testing.T) {
	cases := []struct {
		name   string
		b      model.ChannelBinding
		owner  model.ChannelOwnerType
		id     string
		wantOK bool
	}{
		{"active project channel", model.ChannelBinding{Managed: true, State: "active", Kind: model.ChannelKindChannel, OwnerType: model.OwnerProject, OwnerID: "p1"}, model.OwnerProject, "p1", true},
		{"active ticket thread", model.ChannelBinding{Managed: true, State: "active", Kind: model.ChannelKindThread, OwnerType: model.OwnerTicket, OwnerID: "t1"}, model.OwnerTicket, "t1", true},
		{"legacy channel", model.ChannelBinding{Managed: false, State: "legacy", Kind: model.ChannelKindChannel, OwnerType: model.OwnerProject, OwnerID: "p1"}, "", "", false},
		{"unmanaged active", model.ChannelBinding{Managed: false, State: "active", Kind: model.ChannelKindChannel, OwnerType: model.OwnerProject, OwnerID: "p1"}, "", "", false},
		{"epic channel", model.ChannelBinding{Managed: true, State: "active", Kind: model.ChannelKindChannel, OwnerType: model.OwnerEpic, OwnerID: "e1"}, "", "", false},
		{"project-kind thread", model.ChannelBinding{Managed: true, State: "active", Kind: model.ChannelKindThread, OwnerType: model.OwnerProject, OwnerID: "p1"}, "", "", false},
		{"ticket-kind channel", model.ChannelBinding{Managed: true, State: "active", Kind: model.ChannelKindChannel, OwnerType: model.OwnerTicket, OwnerID: "t1"}, "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner, id, ok := bindingScope(tc.b)
			if ok != tc.wantOK || owner != tc.owner || id != tc.id {
				t.Fatalf("bindingScope() = %q %q %v, want %q %q %v", owner, id, ok, tc.owner, tc.id, tc.wantOK)
			}
		})
	}
}

func TestSlashCommandRunScopes(t *testing.T) {
	b, _, st, proj, ticket, board, thread := inboundFixture(t)
	ctx := context.Background()
	ticketRun, _ := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &ticket.ID, AssumedRole: "worker", Status: model.RunWorking})
	orchNoTicket, _ := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, AssumedRole: "orchestrator", Status: model.RunWorking})
	workerNoTicket, _ := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, AssumedRole: "worker", Status: model.RunWorking})
	_, _ = st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &ticket.ID, AssumedRole: "worker", Status: model.RunFinished})
	otherProjectRun, _ := st.CreateRun(ctx, model.AgentRun{ProjectID: "other-project", AssumedRole: "worker", Status: model.RunWorking})

	ids := func(runs []model.AgentRun) map[string]bool {
		out := map[string]bool{}
		for _, r := range runs {
			out[r.ID] = true
		}
		return out
	}

	got, err := b.activeRunsForBindingScope(ctx, thread, false)
	if err != nil || len(got) != 1 || !ids(got)[ticketRun.ID] {
		t.Fatalf("thread runs = %+v (%v), want only %s", got, err, ticketRun.ID)
	}
	got, err = b.activeRunsForBindingScope(ctx, thread, true)
	if err != nil || len(got) != 1 || !ids(got)[ticketRun.ID] {
		t.Fatalf("thread runs with all = %+v (%v), want only %s", got, err, ticketRun.ID)
	}

	got, err = b.activeRunsForBindingScope(ctx, board, false)
	gotIDs := ids(got)
	if err != nil || len(got) != 2 || !gotIDs[orchNoTicket.ID] || !gotIDs[workerNoTicket.ID] {
		t.Fatalf("board runs = %+v (%v), want no-ticket runs only", got, err)
	}
	if gotIDs[ticketRun.ID] || gotIDs[otherProjectRun.ID] {
		t.Fatalf("board runs include wrong project/ticket run: %+v", got)
	}

	got, err = b.activeRunsForBindingScope(ctx, board, true)
	gotIDs = ids(got)
	if err != nil || len(got) != 3 || !gotIDs[ticketRun.ID] || !gotIDs[orchNoTicket.ID] || !gotIDs[workerNoTicket.ID] {
		t.Fatalf("board runs with all = %+v (%v), want all project runs", got, err)
	}

	// /run in a thread defaults to that thread's ticket; in the board
	// channel it creates a no-ticket project run.
	projectID, ticketID, err := b.runScopeForBinding(ctx, thread)
	if err != nil || projectID != proj.ID || ticketID == nil || *ticketID != ticket.ID {
		t.Fatalf("thread run scope = %q %v %v", projectID, ticketID, err)
	}
	projectID, ticketID, err = b.runScopeForBinding(ctx, board)
	if err != nil || projectID != proj.ID || ticketID != nil {
		t.Fatalf("board run scope = %q %v %v", projectID, ticketID, err)
	}
}
