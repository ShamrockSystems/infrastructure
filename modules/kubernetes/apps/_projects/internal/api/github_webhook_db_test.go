package api

// GitHub webhook store/mapping integration (INFRA-37-E) against a real
// PostgreSQL when PROJECTS_TEST_DATABASE_URL is set. Builds its own throwaway
// database when it may (CREATE DATABASE), like the other *_db_test.go suites.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

func ownGitHubWebhookTestDatabase(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	shared, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("projects_test_github_%d", time.Now().UnixNano())
	if _, err := shared.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Logf("sharing the test database (CREATE DATABASE: %v)", err)
		t.Cleanup(shared.Close)
		return shared
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = shared.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name)
		shared.Close()
	})
	return pool
}

func TestGitHubWebhookAgainstPostgres(t *testing.T) {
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

	proj, err := st.CreateProject(ctx, "gh-test", "GH", "GitHub webhook test", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repoURL := "https://github.com/ShamrockSystems/infrastructure.git"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repoURL}); err != nil {
		t.Fatal(err)
	}

	// Ticket mapped by pr_url.
	tPR, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "PR mapped", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	const pr135 = "https://github.com/ShamrockSystems/infrastructure/pull/135"
	if _, err := st.TransitionTicket(ctx, tPR.ID, model.StatusReady, model.StatusInReview, pr135, nil, "system"); err != nil {
		t.Fatal(err)
	}
	// Ticket mapped by its agent/<key> branch only.
	tBranch, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "Branch mapped", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	secret := "db-test-github-webhook-secret"
	ui := &UIServer{store: st}
	ui.ConfigureGitHubWebhook([]byte(secret), "GreenCappuccino")

	post := func(event, delivery string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", event)
		req.Header.Set("X-GitHub-Delivery", delivery)
		req.Header.Set("X-Hub-Signature-256", signWebhook(body, secret))
		rec := httptest.NewRecorder()
		ui.Handler().ServeHTTP(rec, req)
		return rec
	}

	eventByDedupe := func(key string) (events.Event, []byte, bool) {
		t.Helper()
		var ev events.Event
		var raw []byte
		err := pool.QueryRow(ctx, `
			SELECT seq, id, type, source, COALESCE(project_id,''), COALESCE(ticket_id,''),
			       subject, trust_tier, data, schema_version, COALESCE(dedupe_key,''),
			       occurred_at, recorded_at
			FROM events WHERE dedupe_key = $1
		`, key).Scan(&ev.Seq, &ev.ID, &ev.Type, &ev.Source, &ev.ProjectID, &ev.TicketID,
			&ev.Subject, &ev.TrustTier, &raw, &ev.SchemaVersion, &ev.DedupeKey, &ev.Time, &ev.RecordedAt)
		if err != nil {
			return events.Event{}, nil, false
		}
		ev.SpecVersion = events.SpecVersion
		return ev, raw, true
	}

	// ── Webhook closed+merged records the event and drives MarkMerged ──
	closedMerged := webhookFixture(t, "pull_request_closed_merged.json")
	rec := post("pull_request", "db-delivery-closed", closedMerged)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("closed merged status = %d %s", rec.Code, rec.Body.String())
	}
	tk, err := st.GetTicketByKey(ctx, tPR.Key)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != model.StatusDone {
		t.Fatalf("ticket status after merged webhook = %s, want done", tk.Status)
	}
	ev, raw, ok := eventByDedupe("db-delivery-closed")
	if !ok {
		t.Fatal("closed merged event not stored")
	}
	if ev.Type != events.TypeGithubPullRequestClosed || ev.Source != events.SourceGitHub ||
		ev.ProjectID != proj.ID || ev.TicketID != tPR.ID ||
		ev.Subject != "ShamrockSystems/infrastructure#135" ||
		ev.TrustTier != model.TrustOperator {
		t.Fatalf("closed merged event: %+v", ev)
	}
	var prData events.PullRequestData
	if err := json.Unmarshal(raw, &prData); err != nil {
		t.Fatal(err)
	}
	if prData.Number != 135 || !prData.Merged || prData.Reconciled || prData.Branch != "agent/infra-55" ||
		prData.MergeSHA != "merge789mergedsha" || prData.MergeCommitSHA != "merge789mergedsha" ||
		prData.MergedAt != "2026-12-17T15:00:00Z" || prData.Actor != "GreenCappuccino" {
		t.Fatalf("closed merged data: %+v (%s)", prData, raw)
	}
	var prFields map[string]any
	if err := json.Unmarshal(raw, &prFields); err != nil {
		t.Fatal(err)
	}
	if prFields["merge_sha"] != "merge789mergedsha" || prFields["merge_commit_sha"] != "merge789mergedsha" ||
		prFields["merged_at"] != "2026-12-17T15:00:00Z" || prFields["actor"] != "GreenCappuccino" {
		t.Fatalf("stored merged JSON = %s, want merge_sha, merge_commit_sha, merged_at and actor", raw)
	}
	if strings.Contains(string(raw), "SECRET_") {
		t.Fatalf("raw payload text stored in event data: %s", raw)
	}

	// Replay of the same delivery is accepted but adds no event.
	var before int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE type = $1`, events.TypeGithubPullRequestClosed).Scan(&before); err != nil {
		t.Fatal(err)
	}
	rec = post("pull_request", "db-delivery-closed", closedMerged)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("replay status = %d %s", rec.Code, rec.Body.String())
	}
	var after int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE type = $1`, events.TypeGithubPullRequestClosed).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("replay wrote events: %d -> %d", before, after)
	}

	// ── Ticket mapping falls back to the agent/<key> branch ──
	var opened map[string]any
	if err := json.Unmarshal(webhookFixture(t, "pull_request_opened.json"), &opened); err != nil {
		t.Fatal(err)
	}
	prObj := opened["pull_request"].(map[string]any)
	prObj["html_url"] = "https://github.com/ShamrockSystems/infrastructure/pull/999"
	prObj["number"] = float64(999)
	prObj["head"].(map[string]any)["ref"] = "agent/" + strings.ToLower(tBranch.Key)
	opened["number"] = float64(999)
	branchBody, err := json.Marshal(opened)
	if err != nil {
		t.Fatal(err)
	}
	rec = post("pull_request", "db-delivery-branch", branchBody)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("branch mapped status = %d %s", rec.Code, rec.Body.String())
	}
	branchEv, _, ok := eventByDedupe("db-delivery-branch")
	if !ok {
		t.Fatal("branch mapped event not stored")
	}
	if branchEv.TicketID != tBranch.ID {
		t.Fatalf("branch mapped ticket = %q, want %q", branchEv.TicketID, tBranch.ID)
	}

	// Push on an agent branch maps the same way.
	pushBody := []byte(`{"ref":"refs/heads/agent/` + strings.ToLower(tBranch.Key) +
		`","after":"after123","repository":{"full_name":"ShamrockSystems/infrastructure",` +
		`"html_url":"https://github.com/ShamrockSystems/infrastructure","owner":{"login":"ShamrockSystems"}},` +
		`"sender":{"login":"GreenCappuccino","type":"User"}}`)
	rec = post("push", "db-delivery-push", pushBody)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("push status = %d %s", rec.Code, rec.Body.String())
	}
	pushEv, _, ok := eventByDedupe("db-delivery-push")
	if !ok {
		t.Fatal("push event not stored")
	}
	if pushEv.Type != events.TypeGithubPush || pushEv.TicketID != tBranch.ID || pushEv.ProjectID != proj.ID {
		t.Fatalf("push event: %+v", pushEv)
	}

	// ── Repository no project names is ignored ──
	unknownBody := []byte(`{"ref":"refs/heads/agent/gh-2","after":"x","repository":{` +
		`"full_name":"Other/repo","html_url":"https://github.com/Other/repo","owner":{"login":"Other"}},` +
		`"sender":{"login":"GreenCappuccino","type":"User"}}`)
	rec = post("push", "db-delivery-unknown", unknownBody)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("unknown repo status = %d %s", rec.Code, rec.Body.String())
	}
	if _, _, ok := eventByDedupe("db-delivery-unknown"); ok {
		t.Fatal("event stored for repository no project names")
	}

	// The webhook secret never appears in any stored event.
	var secretHits int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM events
		WHERE data::text LIKE '%' || $1 || '%'
		   OR subject LIKE '%' || $1 || '%'
		   OR COALESCE(dedupe_key,'') LIKE '%' || $1 || '%'
	`, secret).Scan(&secretHits); err != nil {
		t.Fatal(err)
	}
	if secretHits != 0 {
		t.Fatalf("webhook secret found in %d event row(s)", secretHits)
	}
}

func TestGitHubWebhookQueueAgainstPostgres(t *testing.T) {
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
	proj, err := st.CreateProject(ctx, "queue-test", "Q", "Merge queue webhook test", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repoURL := "https://github.com/ShamrockSystems/infrastructure.git"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repoURL}); err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "Queued PR", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	const prURL = "https://github.com/ShamrockSystems/infrastructure/pull/135"
	if _, err := st.TransitionTicket(ctx, tk.ID, model.StatusReady, model.StatusInReview, prURL, nil, "system"); err != nil {
		t.Fatal(err)
	}

	const secret = "db-test-queue-webhook-secret"
	ui := &UIServer{store: st}
	ui.ConfigureGitHubWebhook([]byte(secret), "GreenCappuccino")
	post := func(event, delivery string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", event)
		req.Header.Set("X-GitHub-Delivery", delivery)
		req.Header.Set("X-Hub-Signature-256", signWebhook(body, secret))
		rec := httptest.NewRecorder()
		ui.Handler().ServeHTTP(rec, req)
		return rec
	}
	labels := func() []string {
		t.Helper()
		got, err := st.GetTicketByKey(ctx, tk.Key)
		if err != nil {
			t.Fatal(err)
		}
		return got.Labels
	}
	messages := func() []model.ChannelMessage {
		t.Helper()
		msgs, err := st.ListMessages(ctx, model.OwnerTicket, tk.ID, 20)
		if err != nil {
			t.Fatal(err)
		}
		return msgs
	}
	containsLabel := func(l string) bool {
		for _, x := range labels() {
			if x == l {
				return true
			}
		}
		return false
	}

	// A queue check_run on the merge-group branch attaches to PR 135 and the
	// ticket, so the failure name is available when the dequeue arrives.
	checkBody := webhookFixture(t, "check_run_queue_failed.json")
	if rec := post("check_run", "db-queue-check", checkBody); rec.Code != http.StatusAccepted {
		t.Fatalf("queue check status = %d %s", rec.Code, rec.Body.String())
	}
	var checkTicketID string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(ticket_id,'') FROM events WHERE dedupe_key = $1`, "db-queue-check").Scan(&checkTicketID); err != nil {
		t.Fatal(err)
	}
	if checkTicketID != tk.ID {
		t.Fatalf("queue check event ticket = %q, want %q", checkTicketID, tk.ID)
	}

	// A failed dequeue labels the ticket, posts the reason/checks/nixbot link,
	// and leaves it in in_review; replay adds no message and no event.
	dequeueBody := webhookFixture(t, "pull_request_dequeued.json")
	for i := 0; i < 2; i++ {
		if rec := post("pull_request", "db-queue-dequeued", dequeueBody); rec.Code != http.StatusAccepted {
			t.Fatalf("dequeue attempt %d status = %d %s", i, rec.Code, rec.Body.String())
		}
	}
	got, err := st.GetTicketByKey(ctx, tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.StatusInReview || !containsLabel(model.LabelQueueFailed) {
		t.Fatalf("ticket after dequeue = %s labels=%v, want in_review + queue-failed", got.Status, got.Labels)
	}
	var dequeuedCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE dedupe_key = $1`, "db-queue-dequeued").Scan(&dequeuedCount); err != nil {
		t.Fatal(err)
	}
	if dequeuedCount != 1 {
		t.Fatalf("dequeue event count = %d, want 1", dequeuedCount)
	}
	msgs := messages()
	if len(msgs) != 1 {
		t.Fatalf("queue messages = %d, want 1: %+v", len(msgs), msgs)
	}
	for _, want := range []string{"PR #135 removed from merge queue", "CI_FAILURE", "nixbot/nix-build", "https://nixbot.shamrock.systems/repos/github/ShamrockSystems/infrastructure/builds"} {
		if !strings.Contains(msgs[0].Content, want) {
			t.Fatalf("queue message lacks %q:\n%s", want, msgs[0].Content)
		}
	}

	// A new head clears the label and leaves the ticket in review.
	syncBody := webhookFixture(t, "pull_request_synchronize.json")
	if rec := post("pull_request", "db-queue-sync", syncBody); rec.Code != http.StatusAccepted {
		t.Fatalf("synchronize status = %d %s", rec.Code, rec.Body.String())
	}
	if containsLabel(model.LabelQueueFailed) {
		t.Fatalf("synchronize left queue-failed: %v", labels())
	}

	// Enqueue clears it too.
	dequeueBody2 := bytes.Replace(dequeueBody, []byte("CI_FAILURE"), []byte("CI_TIMEOUT"), 1)
	if rec := post("pull_request", "db-queue-dequeued-timeout", dequeueBody2); rec.Code != http.StatusAccepted {
		t.Fatalf("dequeue timeout status = %d %s", rec.Code, rec.Body.String())
	}
	if !containsLabel(model.LabelQueueFailed) {
		t.Fatalf("timeout dequeue did not set queue-failed: %v", labels())
	}
	enqueueBody := webhookFixture(t, "pull_request_enqueued.json")
	if rec := post("pull_request", "db-queue-enqueued", enqueueBody); rec.Code != http.StatusAccepted {
		t.Fatalf("enqueue status = %d %s", rec.Code, rec.Body.String())
	}
	if containsLabel(model.LabelQueueFailed) {
		t.Fatalf("enqueue left queue-failed: %v", labels())
	}

	// A merged close clears the label and closes the ticket through MarkMerged.
	if rec := post("pull_request", "db-queue-dequeued-before-merge", dequeueBody); rec.Code != http.StatusAccepted {
		t.Fatalf("dequeue before merge status = %d %s", rec.Code, rec.Body.String())
	}
	if !containsLabel(model.LabelQueueFailed) {
		t.Fatalf("dequeue before merge did not set queue-failed: %v", labels())
	}
	closedBody := webhookFixture(t, "pull_request_closed_merged.json")
	if rec := post("pull_request", "db-queue-closed", closedBody); rec.Code != http.StatusAccepted {
		t.Fatalf("merged close status = %d %s", rec.Code, rec.Body.String())
	}
	got, err = st.GetTicketByKey(ctx, tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.StatusDone || containsLabel(model.LabelQueueFailed) {
		t.Fatalf("ticket after merged close = %s labels=%v, want done without queue-failed", got.Status, got.Labels)
	}

	// A merged or ALREADY_MERGED dequeue reason does not label the ticket.
	tk2, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "Already merged", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	const pr2URL = "https://github.com/ShamrockSystems/infrastructure/pull/136"
	if _, err := st.TransitionTicket(ctx, tk2.ID, model.StatusReady, model.StatusInReview, pr2URL, nil, "system"); err != nil {
		t.Fatal(err)
	}
	alreadyMerged := bytes.Replace(dequeueBody, []byte("CI_FAILURE"), []byte("ALREADY_MERGED"), 1)
	alreadyMerged = bytes.Replace(alreadyMerged, []byte("/pull/135"), []byte("/pull/136"), 1)
	for _, field := range [][]byte{[]byte(`"number": 135`), []byte(`"number":135`)} {
		alreadyMerged = bytes.ReplaceAll(alreadyMerged, field, []byte(`"number": 136`))
	}
	alreadyMerged = bytes.Replace(alreadyMerged, []byte(`"html_url": "https://github.com/ShamrockSystems/infrastructure/pull/136"`), []byte(`"html_url": "https://github.com/ShamrockSystems/infrastructure/pull/136"`), 1)
	if rec := post("pull_request", "db-queue-already-merged", alreadyMerged); rec.Code != http.StatusAccepted {
		t.Fatalf("already merged status = %d %s", rec.Code, rec.Body.String())
	}
	got2, err := st.GetTicketByKey(ctx, tk2.Key)
	if err != nil {
		t.Fatal(err)
	}
	if got2.Status != model.StatusInReview || strings.Contains(strings.Join(got2.Labels, ","), model.LabelQueueFailed) {
		t.Fatalf("ALREADY_MERGED ticket = %s labels=%v, want unlabeled in_review", got2.Status, got2.Labels)
	}
}
