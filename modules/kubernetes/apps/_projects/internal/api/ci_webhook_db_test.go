package api

// The webhook applies the main-CI reducer in the event's transaction
// (INFRA-134), against a real PostgreSQL when PROJECTS_TEST_DATABASE_URL is
// set.

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"

	"shamrock.systems/projects/internal/ci"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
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
