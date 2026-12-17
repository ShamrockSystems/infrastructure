// Database-backed tests for INFRA-22-D: an operator reply in a ticket thread
// with an active run creates a steering_queue row and a ticket message with
// trust_tier=operator, and the orchestration brief treats an operator reply
// on a blocked ticket as answered. Gated on PROJECTS_TEST_DATABASE_URL like
// lifecycle_db_test.go.

package discord

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/store"
)

func openInboundTestStore(t *testing.T) *store.Store {
	t.Helper()
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	return store.New(pool)
}

func uniqueTestProject(t *testing.T, st *store.Store) model.Project {
	t.Helper()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	proj, err := st.CreateProject(context.Background(), "db-inbound-"+suffix, "IDB"+suffix, "Inbound DB test", "", nil, "qwen:high", "")
	if err != nil {
		t.Fatal(err)
	}
	return proj
}

func TestOperatorReplyInThreadAgainstPostgres(t *testing.T) {
	st := openInboundTestStore(t)
	ctx := context.Background()
	proj := uniqueTestProject(t, st)
	ticket, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "operator reply in thread", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	board, err := st.CreateChannelBinding(ctx, model.ChannelBinding{
		OwnerType: model.OwnerProject, OwnerID: proj.ID,
		DiscordGuildID: "guild-1", DiscordChannelID: "db-board-" + proj.ID,
		DiscordCategoryID: "cat-1", Kind: model.ChannelKindChannel, Slug: proj.Slug,
	})
	if err != nil {
		t.Fatal(err)
	}
	thread, err := st.CreateChannelBinding(ctx, model.ChannelBinding{
		OwnerType: model.OwnerTicket, OwnerID: ticket.ID,
		DiscordGuildID: "guild-1", DiscordChannelID: "db-thread-" + ticket.ID,
		DiscordCategoryID: "cat-1", Kind: model.ChannelKindThread, ParentChannelID: board.DiscordChannelID,
		Slug: ticket.Key,
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &ticket.ID, AssumedRole: "worker",
		Backend: "qwen:high", Prompt: "work on it", Status: model.RunWorking,
	})
	if err != nil {
		t.Fatal(err)
	}

	f := &fakeDiscordAPI{}
	b := New(config.Config{
		DiscordGuildID:        "guild-1",
		DiscordOperatorRoleID: "op-role",
		DiscordOperatorIDs:    []string{"op-user"},
	}, st)
	b.botUserID = "bot-user"
	b.api = f

	m := &discordgo.MessageCreate{Message: &discordgo.Message{
		ID: "db-msg-1", ChannelID: thread.DiscordChannelID, GuildID: "guild-1",
		Author:  &discordgo.User{ID: "op-user", Username: "cappy"},
		Type:    discordgo.MessageTypeDefault,
		Content: "please also run the tests",
		Attachments: []*discordgo.MessageAttachment{
			{URL: "https://cdn.discordapp.com/attachments/1/shot.png"},
		},
	}}
	b.onMessageCreate(nil, m)

	msgs, err := st.ListMessages(ctx, model.OwnerTicket, ticket.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("ticket messages = %d, want 1", len(msgs))
	}
	got := msgs[0]
	if got.TrustTier != model.TrustOperator || got.AssumedRole != "operator" || got.Source != "discord" {
		t.Fatalf("stored message: %+v", got)
	}
	if got.DiscordMessageID == nil || *got.DiscordMessageID != "db-msg-1" {
		t.Fatalf("stored discord message id = %v", got.DiscordMessageID)
	}
	if got.BindingID == nil || *got.BindingID != thread.ID {
		t.Fatalf("stored binding = %v, want thread %s", got.BindingID, thread.ID)
	}
	var urls []string
	if err := json.Unmarshal(got.Attachments, &urls); err != nil || len(urls) != 1 || urls[0] != "https://cdn.discordapp.com/attachments/1/shot.png" {
		t.Fatalf("stored attachments = %s (%v)", got.Attachments, err)
	}

	pending, err := st.ListPendingSteering(ctx, []string{run.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("steering_queue pending rows = %d, want 1", len(pending))
	}
	wantFrame := fmt.Sprintf("[Operator reply in %s's Discord thread] please also run the tests", ticket.Key)
	if pending[0].Mode != model.SteerQueue || pending[0].Message != wantFrame || pending[0].SenderDiscordID != "op-user" {
		t.Fatalf("steering row = %+v, want queue %q", pending[0], wantFrame)
	}
	reactions := f.callsTo("MessageReactionAdd")
	if len(reactions) != 1 || reactions[0].Args["emojiID"] != "👀" {
		t.Fatalf("queued reactions = %+v, want 👀", reactions)
	}
	b.SteerAcked(ctx, pending[0].ID, "delivered")
	reactions = f.callsTo("MessageReactionAdd")
	if len(reactions) != 2 || reactions[1].Args["emojiID"] != "✅" {
		t.Fatalf("ack reactions = %+v, want ✅", reactions)
	}
}

func TestBriefAnsweredRuleForBlockedTicketsAgainstPostgres(t *testing.T) {
	st := openInboundTestStore(t)
	ctx := context.Background()
	proj := uniqueTestProject(t, st)

	blocked := func(title string, labels []string) model.Ticket {
		tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: title, Status: model.StatusBlocked,
			Labels: labels, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	appendMsg := func(tk model.Ticket, trust model.TrustTier, content string) {
		if _, err := st.AppendMessage(ctx, model.ChannelMessage{
			OwnerType: model.OwnerTicket, OwnerID: tk.ID, Source: "discord",
			AuthorDisplay: "someone", TrustTier: trust, Content: content,
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	needsInfo := blocked("waiting on an answer", []string{orchestration.LabelNeedsInfo})
	agentBlocked := blocked("blocked on a grant", []string{orchestration.LabelAgentBlocked})
	agentFailed := blocked("run failed", []string{orchestration.LabelAgentFailed})
	stillWaiting := blocked("no operator reply yet", []string{orchestration.LabelAgentBlocked})
	for _, tk := range []model.Ticket{needsInfo, agentBlocked, agentFailed} {
		appendMsg(tk, model.TrustInternal, "questions?")
		appendMsg(tk, model.TrustOperator, "here is the answer")
	}
	appendMsg(stillWaiting, model.TrustInternal, "agent output")

	b, err := orchestration.BuildBrief(ctx, st, proj.Slug, time.Hour, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	keysOf := func(items []orchestration.Item) map[string]bool {
		out := map[string]bool{}
		for _, it := range items {
			out[it.Key] = true
		}
		return out
	}
	answered := keysOf(b.Answered)
	unreported := keysOf(b.Unreported)
	for _, tk := range []model.Ticket{needsInfo, agentBlocked, agentFailed} {
		if !answered[tk.Key] {
			t.Fatalf("%s should be answered by the operator's reply: answered=%v unreported=%v", tk.Key, b.Answered, b.Unreported)
		}
		if unreported[tk.Key] {
			t.Fatalf("%s should not also be unreported", tk.Key)
		}
	}
	if answered[stillWaiting.Key] || !unreported[stillWaiting.Key] {
		t.Fatalf("ticket without an operator reply should remain unreported: answered=%v unreported=%v", b.Answered, b.Unreported)
	}
}
