// Database-backed tests for INFRA-22-C's store side: the tickets-changed and
// projects-changed hooks fire after commit, deleting a board channel marks
// its threads deleted too, and legacy bindings keep their state and are
// listed for the operator. Gated on PROJECTS_TEST_DATABASE_URL like
// inbound_db_test.go.

package discord

import (
	"context"
	"strings"
	"sync"
	"testing"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

func TestStoreLifecycleHooksAgainstPostgres(t *testing.T) {
	st := openInboundTestStore(t)
	ctx := context.Background()

	var (
		mu       sync.Mutex
		tickets  []string
		projects []string
	)
	st.SetTicketsChangedHook(func(id string) { mu.Lock(); tickets = append(tickets, id); mu.Unlock() })
	st.SetProjectsChangedHook(func(id string) { mu.Lock(); projects = append(projects, id); mu.Unlock() })
	t.Cleanup(func() { st.SetTicketsChangedHook(nil); st.SetProjectsChangedHook(nil) })

	proj := uniqueTestProject(t, st)
	ticket, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "hooked", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	title := "hooked, renamed"
	if _, err := st.UpdateTicket(ctx, ticket.ID, store.UpdateTicketParams{Title: &title}, nil, "system"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTicket(ctx, ticket.ID, model.StatusReady, model.StatusDone, "", nil, "system"); err != nil {
		t.Fatal(err)
	}
	// A conflicting transition does not commit and does not fire.
	if _, err := st.TransitionTicket(ctx, ticket.ID, model.StatusReady, model.StatusDone, "", nil, "system"); err == nil {
		t.Fatal("stale transition succeeded")
	}
	if _, err := st.ArchiveProject(ctx, proj.Slug); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotTickets, gotProjects := append([]string(nil), tickets...), append([]string(nil), projects...)
	mu.Unlock()
	if len(gotTickets) != 3 || gotTickets[0] != ticket.ID || gotTickets[2] != ticket.ID {
		t.Fatalf("tickets hook fired %v, want create, update, transition for %s", gotTickets, ticket.ID)
	}
	if len(gotProjects) != 2 || gotProjects[0] != proj.ID || gotProjects[1] != proj.ID {
		t.Fatalf("projects hook fired %v, want create and archive of %s", gotProjects, proj.ID)
	}

	// Deleting a board marks its threads deleted; a legacy binding is kept.
	board, err := st.CreateChannelBinding(ctx, model.ChannelBinding{
		OwnerType: model.OwnerProject, OwnerID: proj.ID, DiscordGuildID: "guild-1",
		DiscordChannelID: "db-lc-board-" + proj.ID, Kind: model.ChannelKindChannel, Slug: proj.Slug,
	})
	if err != nil {
		t.Fatal(err)
	}
	thread, err := st.CreateChannelBinding(ctx, model.ChannelBinding{
		OwnerType: model.OwnerTicket, OwnerID: ticket.ID, DiscordGuildID: "guild-1",
		DiscordChannelID: "db-lc-thread-" + ticket.ID, Kind: model.ChannelKindThread,
		ParentChannelID: board.DiscordChannelID, Slug: ticket.Key,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The first meta message id sticks; a retry cannot replace it. Related
	// thread lookup finds the active binding by ticket key.
	if err := st.SetChannelBindingMetaMessageID(ctx, thread.ID, "meta-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetChannelBindingMetaMessageID(ctx, thread.ID, "meta-2"); err != nil {
		t.Fatal(err)
	}
	threadWithMeta, err := st.GetTicketThread(ctx, ticket.ID)
	if err != nil || threadWithMeta.MetaMessageID != "meta-1" {
		t.Fatalf("thread meta id = %+v %v, want meta-1", threadWithMeta, err)
	}
	threadsByKey, err := st.ListActiveTicketThreadsByKeys(ctx, []string{ticket.Key, "MISSING-1"})
	if err != nil || len(threadsByKey) != 1 || threadsByKey[strings.ToUpper(ticket.Key)].ID != thread.ID {
		t.Fatalf("ListActiveTicketThreadsByKeys = %+v %v", threadsByKey, err)
	}
	legacyChannel := "db-lc-legacy-" + ticket.ID
	if _, err := st.Pool().Exec(ctx, `
		INSERT INTO channel_bindings (owner_type, owner_id, discord_guild_id, discord_channel_id, discord_category_id, kind, state, managed, slug)
		VALUES ('ticket', $1, 'guild-1', $2, '', 'channel', 'legacy', false, 'old-ticket-channel')
	`, ticket.ID, legacyChannel); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkBindingDetachedByChannelID(ctx, board.DiscordChannelID, "deleted"); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkBindingDetachedByChannelID(ctx, legacyChannel, "deleted"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{board.DiscordChannelID, thread.DiscordChannelID} {
		got, err := st.GetBindingByChannelID(ctx, id)
		if err != nil || got.State != "deleted" || got.Managed {
			t.Fatalf("binding %s after board delete: %+v %v", id, got, err)
		}
	}
	legacy, err := st.ListLegacyBindings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, l := range legacy {
		if l.DiscordChannelID == legacyChannel {
			found = l.State == "legacy"
		}
	}
	if !found {
		t.Fatalf("legacy binding %s not listed as legacy: %+v", legacyChannel, legacy)
	}
}
