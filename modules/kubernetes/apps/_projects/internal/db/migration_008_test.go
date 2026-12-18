package db

// Migration 008 (INFRA-39) against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set. It builds a throwaway database beside
// that URL, applies 001..007, seeds the pre-008 shape (active project, epic
// and ticket channel bindings, messages, a run with binding_id), applies
// 008 and checks the migrated schema, data and the new store methods.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

func TestMigration008BoardThreads(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownMigrationDatabase(t, ctx, url)

	// Apply only the migrations before 008, recording them as applied.
	if _, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`); err != nil {
		t.Fatal(err)
	}
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if name >= "008_board_threads.sql" {
			continue
		}
		sqlBytes, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("apply pre-008 migration %s: %v", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations(version) VALUES ($1)`, name); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// Seed the pre-008 world: a project (with auto_create_channel), an epic,
	// a ticket, active channel bindings for all three, messages and a run.
	var projID, epicID, ticketID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO projects (slug, key_prefix, name, description, auto_create_channel)
		VALUES ('mig', 'MIG', 'Migration test', '', true)
		RETURNING id
	`).Scan(&projID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO epics (project_id, slug, title) VALUES ($1, 'ep', 'Epic') RETURNING id
	`, projID).Scan(&epicID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO tickets (project_id, epic_id, number, key, title, status)
		VALUES ($1, $2, 1, 'MIG-1', 'Migration ticket', 'ready')
		RETURNING id
	`, projID, epicID).Scan(&ticketID); err != nil {
		t.Fatal(err)
	}
	var projBind, epicBind, ticketBind string
	if err := pool.QueryRow(ctx, `
		INSERT INTO channel_bindings (owner_type, owner_id, discord_guild_id, discord_channel_id, discord_category_id, state, managed, slug)
		VALUES ('project', $1, 'guild-1', 'chan-project', 'cat-1', 'active', true, 'mig')
		RETURNING id
	`, projID).Scan(&projBind); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO channel_bindings (owner_type, owner_id, discord_guild_id, discord_channel_id, discord_category_id, state, managed, slug)
		VALUES ('epic', $1, 'guild-1', 'chan-epic', 'cat-1', 'active', true, 'mig-ep')
		RETURNING id
	`, epicID).Scan(&epicBind); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO channel_bindings (owner_type, owner_id, discord_guild_id, discord_channel_id, discord_category_id, state, managed, slug)
		VALUES ('ticket', $1, 'guild-1', 'chan-ticket', 'cat-1', 'active', true, 'mig-1')
		RETURNING id
	`, ticketID).Scan(&ticketBind); err != nil {
		t.Fatal(err)
	}
	insertMsg := func(bindingID, ownerType, ownerID, content string) string {
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO channel_messages (binding_id, owner_type, owner_id, source, author_display, trust_tier, content)
			VALUES ($1, $2, $3, 'mcp', 'tester', 'internal', $4)
			RETURNING id
		`, bindingID, ownerType, ownerID, content).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	msgProject := insertMsg(projBind, "project", projID, "project history")
	msgTicket := insertMsg(ticketBind, "ticket", ticketID, "ticket history")
	msgEpic := insertMsg(epicBind, "epic", epicID, "epic history")

	var runID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_runs (project_id, ticket_id, binding_id, assumed_role, backend, prompt, status)
		VALUES ($1, $2, $3, 'worker', 'qwen:high', 'old prompt', 'finished')
		RETURNING id
	`, projID, ticketID, ticketBind).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO virtual_roles (name, capabilities)
		VALUES ('operator', '["discord:post_message","discord:create_channel"]'::jsonb)
		ON CONFLICT (name) DO UPDATE SET capabilities = EXCLUDED.capabilities
	`); err != nil {
		t.Fatal(err)
	}

	// Apply 008 (and whatever migrations come after it).
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// Schema: new columns exist; dropped columns are gone.
	hasColumn := func(table, column string) bool {
		t.Helper()
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2
			)
		`, table, column).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		return exists
	}
	for _, c := range []struct{ table, column string }{
		{"channel_bindings", "kind"},
		{"channel_bindings", "parent_channel_id"},
		{"channel_bindings", "meta_message_id"},
	} {
		if !hasColumn(c.table, c.column) {
			t.Fatalf("%s.%s missing after migrations", c.table, c.column)
		}
	}
	for _, c := range []struct{ table, column string }{
		{"projects", "auto_create_channel"},
		{"agent_runs", "binding_id"},
	} {
		if hasColumn(c.table, c.column) {
			t.Fatalf("%s.%s still present after migration 008", c.table, c.column)
		}
	}

	// Bindings: project stays active and is a channel; epic and ticket
	// become legacy and unmanaged.
	type bindingRow struct {
		state, kind, parent string
		managed             bool
	}
	getBinding := func(id string) bindingRow {
		t.Helper()
		var b bindingRow
		if err := pool.QueryRow(ctx, `
			SELECT state, managed, kind, parent_channel_id FROM channel_bindings WHERE id = $1
		`, id).Scan(&b.state, &b.managed, &b.kind, &b.parent); err != nil {
			t.Fatal(err)
		}
		return b
	}
	if b := getBinding(projBind); b.state != "active" || !b.managed || b.kind != model.ChannelKindChannel || b.parent != "" {
		t.Fatalf("project binding after migration: %+v", b)
	}
	if b := getBinding(epicBind); b.state != "legacy" || b.managed || b.kind != model.ChannelKindChannel || b.parent != "" {
		t.Fatalf("epic binding after migration: %+v", b)
	}
	if b := getBinding(ticketBind); b.state != "legacy" || b.managed || b.kind != model.ChannelKindChannel || b.parent != "" {
		t.Fatalf("ticket binding after migration: %+v", b)
	}

	// Message history untouched: same rows, bindings, owners and content.
	msgChecks := []struct {
		id, bindingID, ownerType, ownerID, content string
	}{
		{msgProject, projBind, "project", projID, "project history"},
		{msgTicket, ticketBind, "ticket", ticketID, "ticket history"},
		{msgEpic, epicBind, "epic", epicID, "epic history"},
	}
	for _, want := range msgChecks {
		var got struct {
			binding, ownerType, ownerID, content string
		}
		if err := pool.QueryRow(ctx, `
			SELECT COALESCE(binding_id, ''), owner_type, owner_id, content
			FROM channel_messages WHERE id = $1
		`, want.id).Scan(&got.binding, &got.ownerType, &got.ownerID, &got.content); err != nil {
			t.Fatalf("message %s lost: %v", want.id, err)
		}
		if got.binding != want.bindingID || got.ownerType != want.ownerType || got.ownerID != want.ownerID || got.content != want.content {
			t.Fatalf("message %s changed: %+v", want.id, got)
		}
	}
	var msgCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM channel_messages`).Scan(&msgCount); err != nil {
		t.Fatal(err)
	}
	if msgCount != len(msgChecks) {
		t.Fatalf("channel_messages count = %d, want %d", msgCount, len(msgChecks))
	}

	// The old run survives without its binding_id column.
	var runStatus, runBackend string
	if err := pool.QueryRow(ctx, `SELECT status, backend FROM agent_runs WHERE id = $1`, runID).Scan(&runStatus, &runBackend); err != nil {
		t.Fatalf("run lost: %v", err)
	}
	if runStatus != "finished" || runBackend != "qwen:high" {
		t.Fatalf("run changed: %s %s", runStatus, runBackend)
	}

	// The widened state check accepts legacy, and the kind check rejects
	// anything else.
	if _, err := pool.Exec(ctx, `
		INSERT INTO channel_bindings (owner_type, owner_id, discord_guild_id, discord_channel_id, discord_category_id, kind, state, managed, slug)
		VALUES ('epic', 'x', 'guild-1', 'chan-other', 'cat-1', 'channel', 'legacy', false, 'other')
	`); err != nil {
		t.Fatalf("legacy state rejected: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO channel_bindings (owner_type, owner_id, discord_guild_id, discord_channel_id, discord_category_id, kind, state, managed, slug)
		VALUES ('epic', 'x', 'guild-1', 'chan-bad-state', 'cat-1', 'channel', 'bogus', false, 'bad')
	`); err == nil {
		t.Fatal("bogus binding state accepted")
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO channel_bindings (owner_type, owner_id, discord_guild_id, discord_channel_id, discord_category_id, kind, state, managed, slug)
		VALUES ('epic', 'x', 'guild-1', 'chan-bad-kind', 'cat-1', 'forum', 'legacy', false, 'bad')
	`); err == nil {
		t.Fatal("bogus binding kind accepted")
	}

	// The removed capability is cleared from existing role rows.
	var caps []byte
	if err := pool.QueryRow(ctx, `SELECT capabilities FROM virtual_roles WHERE name = 'operator'`).Scan(&caps); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(caps), "discord:create_channel") {
		t.Fatalf("role still carries discord:create_channel: %s", caps)
	}
	if !strings.Contains(string(caps), model.CapDiscordPost) {
		t.Fatalf("role lost unrelated capabilities: %s", caps)
	}

	// Store methods on the migrated schema.
	st := store.New(pool)
	board, err := st.GetBoardChannel(ctx, projID)
	if err != nil || board.ID != projBind || board.Kind != model.ChannelKindChannel || board.DiscordChannelID != "chan-project" {
		t.Fatalf("GetBoardChannel: %+v %v", board, err)
	}
	if _, err := st.GetTicketThread(ctx, ticketID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("legacy ticket binding resolved as a thread: %v", err)
	}

	thread, err := st.CreateChannelBinding(ctx, model.ChannelBinding{
		OwnerType:         model.OwnerTicket,
		OwnerID:           ticketID,
		DiscordGuildID:    "guild-1",
		DiscordChannelID:  "chan-thread",
		DiscordCategoryID: "cat-1",
		Kind:              model.ChannelKindThread,
		ParentChannelID:   board.DiscordChannelID,
		Slug:              "mig-1",
	})
	if err != nil || thread.ID == "" || thread.Kind != model.ChannelKindThread || thread.ParentChannelID != "chan-project" {
		t.Fatalf("CreateChannelBinding thread: %+v %v", thread, err)
	}
	gotThread, err := st.GetTicketThread(ctx, ticketID)
	if err != nil || gotThread.ID != thread.ID || gotThread.Kind != model.ChannelKindThread || gotThread.ParentChannelID != "chan-project" {
		t.Fatalf("GetTicketThread: %+v %v", gotThread, err)
	}
	byChannel, err := st.GetBindingByChannelID(ctx, "chan-thread")
	if err != nil || byChannel.Kind != model.ChannelKindThread || byChannel.ID != thread.ID {
		t.Fatalf("GetBindingByChannelID: %+v %v", byChannel, err)
	}
	tk, err := st.GetTicketByKey(ctx, "MIG-1")
	if err != nil {
		t.Fatal(err)
	}
	if tk.DiscordThreadID != "chan-thread" || tk.DiscordURL != "https://discord.com/channels/guild-1/chan-thread" {
		t.Fatalf("ticket thread fields: %+v", tk)
	}

	// Active-run lookups: per ticket and per project (with and without ticket).
	ticketRun, err := st.CreateRun(ctx, model.AgentRun{ProjectID: projID, TicketID: &ticketID, AssumedRole: "worker", Backend: "qwen:high", Prompt: "ticket work"})
	if err != nil {
		t.Fatal(err)
	}
	projectRun, err := st.CreateRun(ctx, model.AgentRun{ProjectID: projID, AssumedRole: "orchestrator", Backend: "qwen:high", Prompt: "project work"})
	if err != nil {
		t.Fatal(err)
	}
	runsForTicket, err := st.ListActiveRunsForTicket(ctx, ticketID)
	if err != nil || len(runsForTicket) != 1 || runsForTicket[0].ID != ticketRun.ID {
		t.Fatalf("ListActiveRunsForTicket: %+v %v", runsForTicket, err)
	}
	noTicket, err := st.ListActiveRunsForProject(ctx, projID, true)
	if err != nil || len(noTicket) != 1 || noTicket[0].ID != projectRun.ID {
		t.Fatalf("ListActiveRunsForProject(noTicket): %+v %v", noTicket, err)
	}
	allProject, err := st.ListActiveRunsForProject(ctx, projID, false)
	if err != nil || len(allProject) != 2 {
		t.Fatalf("ListActiveRunsForProject(all): %+v %v", allProject, err)
	}
	var ids []string
	for _, r := range allProject {
		ids = append(ids, r.ID)
	}
	sort.Strings(ids)
	wantIDs := []string{ticketRun.ID, projectRun.ID}
	sort.Strings(wantIDs)
	if !slices.Equal(ids, wantIDs) {
		t.Fatalf("project runs = %v, want %v", ids, wantIDs)
	}
}

// ownMigrationDatabase connects to a fresh throwaway database made beside
// url's. If the role may not create databases the test is skipped: it needs
// a schema_migrations table it can control to stop before migration 008.
func ownMigrationDatabase(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	shared, err := Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("projects_test_mig008_%d", time.Now().UnixNano())
	if _, err := shared.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		shared.Close()
		t.Skipf("cannot create a throwaway database for migration 008: %v", err)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		shared.Close()
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		_, _ = shared.Exec(ctx, "DROP DATABASE IF EXISTS "+name)
		shared.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = shared.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name)
		shared.Close()
	})
	return pool
}
