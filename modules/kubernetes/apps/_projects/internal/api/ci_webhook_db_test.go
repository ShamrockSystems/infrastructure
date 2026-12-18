package api

// The webhook applies the main-CI reducer in the event's transaction
// (INFRA-134), against a real PostgreSQL when PROJECTS_TEST_DATABASE_URL is
// set.

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/ci"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

func TestGitHubWebhookAppliesCIReducerAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownGitHubWebhookTestDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	proj, err := st.CreateProject(ctx, "ci-webhook", "CIW", "CI webhook test", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repoURL := "https://github.com/ShamrockSystems/infrastructure.git"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repoURL}); err != nil {
		t.Fatal(err)
	}

	const secret = "ci-webhook-secret"
	ui := &UIServer{store: st}
	ui.ConfigureGitHubWebhook([]byte(secret), "GreenCappuccino")
	ui.ConfigureCI(ci.New(ci.Config{AppID: 6092523}))
	post := func(event, guid, body string) {
		t.Helper()
		rec := postWebhook(t, ui, event, guid, []byte(body), signWebhook([]byte(body), secret))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s %s: %d %s", event, guid, rec.Code, rec.Body.String())
		}
	}
	changed := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE type = $1 AND project_id = $2`,
			events.TypeCIMainChanged, proj.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	const sha = "f019cde5e61cae4f254b4b26611c7a1bc3a411c6"
	repo := `"repository":{"full_name":"ShamrockSystems/infrastructure"},"sender":{"login":"shamrock-ci[bot]"}`
	push := fmt.Sprintf(`{"ref":"refs/heads/main","after":%q,%s}`, sha, repo)
	post("push", "ci-push-1", push)
	post("push", "ci-push-1", push) // duplicate GUID: no reapply
	if n := changed(); n != 1 {
		t.Fatalf("ci.main.changed after push (+duplicate) = %d, want 1", n)
	}
	run := func(name, guid string) {
		post("check_run", guid, fmt.Sprintf(`{"action":"completed","check_run":{"name":%q,"status":"completed","conclusion":"success","head_sha":%q,"started_at":"2026-12-18T05:18:08Z","completed_at":"2026-12-18T05:18:09Z","pull_requests":[],"app":{"id":6092523,"name":"Shamrock CI"},"check_suite":{"head_branch":"gh-readonly-queue/main/pr-222-c3c020898f8d"},"output":{"text":"SECRET_CHECK_TEXT_MARKER"}},%s}`, name, sha, repo))
	}
	run("nixbot/nix-eval", "ci-eval")
	run("nixbot/nix-build", "ci-build")
	run("nixbot/effects", "ci-effects")
	snap, ok, err := ci.Load(ctx, pool, proj.ID, "main")
	if err != nil || !ok {
		t.Fatalf("load: ok=%v err=%v", ok, err)
	}
	if snap.Status.State != ci.StateGreen || snap.Status.HeadSHA != sha {
		t.Fatalf("state after webhook flow = %+v", snap.Status)
	}
	if n := changed(); n != 2 {
		t.Fatalf("ci.main.changed = %d, want 2 (unknown>running, running>green)", n)
	}
	var leaked int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE data::text LIKE '%SECRET_%'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("check output leaked into events: %d (%v)", leaked, err)
	}
}

func TestGitHubWebhookPostsCIStateNotesAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownGitHubWebhookTestDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	proj, err := st.CreateProject(ctx, "ci-notes", "CIN", "CI notes test", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repoURL := "https://github.com/ShamrockSystems/infrastructure.git"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repoURL}); err != nil {
		t.Fatal(err)
	}
	const head1 = "f019cde5e61cae4f254b4b26611c7a1bc3a411c6"
	const head2 = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"
	const attrFoo = "nixbot/nix-build github:ShamrockSystems/infrastructure#checks.x86_64-linux.foo"
	fp := ci.Fingerprint(testRepo, "main", "build", attrFoo)
	tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "main red", Status: model.StatusReady,
		SourceTrust: model.TrustInternal, Labels: []string{model.LabelCIMain},
		BodyMD: "## Goal\nmain red\n\nCI-Fingerprint: " + fp + "\n",
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	r := ci.New(ci.Config{AppID: 6092523})
	r.Now = func() time.Time { return now }
	const secret = "ci-notes-secret"
	ui := &UIServer{store: st}
	ui.ConfigureGitHubWebhook([]byte(secret), "GreenCappuccino")
	ui.ConfigureCI(r)
	ui.ConfigureCINotes(lifecycle.New(st, nil))
	post := func(event, guid, body string) {
		t.Helper()
		rec := postWebhook(t, ui, event, guid, []byte(body), signWebhook([]byte(body), secret))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s %s: %d %s", event, guid, rec.Code, rec.Body.String())
		}
	}
	repo := `"repository":{"full_name":"ShamrockSystems/infrastructure"},"sender":{"login":"shamrock-ci[bot]"}`
	check := func(action, name, conclusion, guid string) {
		post("check_run", guid, fmt.Sprintf(`{"action":%q,"check_run":{"name":%q,"status":"completed","conclusion":%q,"head_sha":%q,"started_at":"2026-12-18T05:18:08Z","completed_at":"2026-12-18T05:18:09Z","pull_requests":[],"app":{"id":6092523,"name":"Shamrock CI"},"check_suite":{"head_branch":"main"},"output":{"text":"SECRET_CHECK_TEXT_MARKER"}},%s}`,
			action, name, conclusion, head1, repo))
	}
	messages := func() []model.ChannelMessage {
		t.Helper()
		msgs, err := st.ListMessages(ctx, model.OwnerTicket, tk.ID, 20)
		if err != nil {
			t.Fatal(err)
		}
		return msgs
	}

	// Push + provisional failure: no note until the failure is confirmed.
	post("push", "notes-push-1", fmt.Sprintf(`{"ref":"refs/heads/main","after":%q,%s}`, head1, repo))
	check("completed", attrFoo, "failure", "notes-fail-1")
	if msgs := messages(); len(msgs) != 0 {
		t.Fatalf("provisional failure posted notes: %+v", msgs)
	}
	now = now.Add(11 * time.Minute)
	if _, err := (&ci.Reconciler{Pool: pool, Reducer: r, Notifier: lifecycle.New(st, nil)}).Tick(ctx); err != nil {
		t.Fatal(err)
	}
	msgs := messages()
	if len(msgs) != 1 {
		t.Fatalf("messages after confirmation = %d, want 1: %+v", len(msgs), msgs)
	}
	if !strings.Contains(msgs[0].Content, "main failing at f019cde") ||
		!strings.Contains(msgs[0].Content, "new failure joining the set") ||
		!strings.Contains(msgs[0].Content, "nixbot/nix-build") {
		t.Fatalf("failure note = %q", msgs[0].Content)
	}
	if msgs[0].AuthorDisplay != "Projects" || msgs[0].AssumedRole != "system" {
		t.Fatalf("note author = %+v", msgs[0])
	}
	if strings.Contains(msgs[0].Content, "SECRET_CHECK_TEXT_MARKER") {
		t.Fatal("check output leaked into the note")
	}

	// Duplicate delivery and another tick are deduped with the state-change event.
	check("completed", attrFoo, "failure", "notes-fail-1")
	now = now.Add(time.Minute)
	if _, err := (&ci.Reconciler{Pool: pool, Reducer: r, Notifier: lifecycle.New(st, nil)}).Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if msgs = messages(); len(msgs) != 1 {
		t.Fatalf("duplicate delivery/tick posted extra notes: %+v", msgs)
	}

	// Green after red: one please-close note at the new head.
	post("push", "notes-push-2", fmt.Sprintf(`{"ref":"refs/heads/main","after":%q,%s}`, head2, repo))
	post("check_run", "notes-eval-2", fmt.Sprintf(`{"action":"completed","check_run":{"name":"nixbot/nix-eval","status":"completed","conclusion":"success","head_sha":%q,"started_at":"2026-12-18T05:18:08Z","completed_at":"2026-12-18T05:18:09Z","pull_requests":[],"app":{"id":6092523,"name":"Shamrock CI"},"check_suite":{"head_branch":"main"}},%s}`, head2, repo))
	post("check_run", "notes-build-2", fmt.Sprintf(`{"action":"completed","check_run":{"name":"nixbot/nix-build","status":"completed","conclusion":"success","head_sha":%q,"started_at":"2026-12-18T05:18:08Z","completed_at":"2026-12-18T05:18:09Z","pull_requests":[],"app":{"id":6092523,"name":"Shamrock CI"},"check_suite":{"head_branch":"main"}},%s}`, head2, repo))
	post("check_run", "notes-effects-2", fmt.Sprintf(`{"action":"completed","check_run":{"name":"nixbot/effects","status":"completed","conclusion":"success","head_sha":%q,"started_at":"2026-12-18T05:18:08Z","completed_at":"2026-12-18T05:18:09Z","pull_requests":[],"app":{"id":6092523,"name":"Shamrock CI"},"check_suite":{"head_branch":"main"}},%s}`, head2, repo))
	msgs = messages()
	if len(msgs) != 2 {
		t.Fatalf("messages after green = %d, want 2: %+v", len(msgs), msgs)
	}
	if got, want := msgs[len(msgs)-1].Content, "main green at a1b2c3d; please close"; got != want {
		t.Fatalf("green note = %q, want %q", got, want)
	}
	// The note's message.posted event is internal trust and not caused by a run:
	// it cannot wake another pass through the operator-message trigger.
	var internal, caused int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE trust_tier = 'internal' AND caused_by_run_id IS NULL),
		       count(*) FILTER (WHERE caused_by_run_id IS NOT NULL)
		FROM events WHERE ticket_id = $1 AND type = $2
	`, tk.ID, events.TypeMessagePosted).Scan(&internal, &caused); err != nil {
		t.Fatal(err)
	}
	if internal != 2 || caused != 0 {
		t.Fatalf("note message.posted events: internal/unlinked=%d caused=%d, want 2/0", internal, caused)
	}
}

const testRepo = "ShamrockSystems/infrastructure"
