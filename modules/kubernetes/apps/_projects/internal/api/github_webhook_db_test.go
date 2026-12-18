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
	"shamrock.systems/projects/internal/lifecycle"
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
	lc := lifecycle.New(st, nil)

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
	// Ticket for the runner's gh pr view reconciler.
	tRec, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "Reconciled merged PR", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	const pr200 = "https://github.com/ShamrockSystems/infrastructure/pull/200"
	if _, err := st.TransitionTicket(ctx, tRec.ID, model.StatusReady, model.StatusInReview, pr200, nil, "system"); err != nil {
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
		prData.MergeSHA != "merge789mergedsha" || prData.Actor != "GreenCappuccino" {
		t.Fatalf("closed merged data: %+v (%s)", prData, raw)
	}
	var prFields map[string]any
	if err := json.Unmarshal(raw, &prFields); err != nil {
		t.Fatal(err)
	}
	if prFields["merge_sha"] != "merge789mergedsha" || prFields["actor"] != "GreenCappuccino" {
		t.Fatalf("stored merged JSON = %s, want merge_sha and actor", raw)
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

	// ── Recovery marker: already-recorded original stays reconciled=false ──
	const webhookURL = "https://project.example/webhooks/github"
	reserve := func(guid, event, action string, statusCode int) model.WebhookDeliveryReportResult {
		t.Helper()
		at := time.Now().UTC()
		res, err := st.RecordWebhookDeliveryReport(ctx, model.WebhookDeliveryReport{
			Project:      proj.Slug,
			HookID:       4242,
			ScannedUntil: at,
			Deliveries: []model.WebhookDeliveryObservation{{
				GUID:        guid,
				DeliveryID:  7000 + int64(len(guid)),
				DeliveredAt: at.Add(-time.Minute),
				Status:      "failed",
				StatusCode:  statusCode,
				Event:       event,
				Action:      action,
			}},
		}, webhookURL, at, 5)
		if err != nil {
			t.Fatalf("reserve %s: %v", guid, err)
		}
		if len(res.Actions) != 1 || res.Actions[0].GUID != guid {
			t.Fatalf("reserve %s actions = %+v", guid, res.Actions)
		}
		if requested, err := st.WebhookDeliveryRedeliveryRequested(ctx, proj.ID, guid); err != nil || !requested {
			t.Fatalf("marker %s: requested=%v err=%v", guid, requested, err)
		}
		return res
	}

	// Reserve an attempt for the GUID whose original event was already stored
	// before GitHub saw a timeout; the replay dedupes and keeps reconciled=false.
	reserve("db-delivery-closed", "pull_request", "closed", 502)
	rec = post("pull_request", "db-delivery-closed", closedMerged)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("marked replay status = %d %s", rec.Code, rec.Body.String())
	}
	var closedCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE dedupe_key = $1`, "db-delivery-closed").Scan(&closedCount); err != nil {
		t.Fatal(err)
	}
	if closedCount != 1 {
		t.Fatalf("marked replay stored %d closed events, want 1", closedCount)
	}
	_, closedRaw, ok := eventByDedupe("db-delivery-closed")
	if !ok {
		t.Fatal("closed merged event disappeared")
	}
	var closedData events.PullRequestData
	if err := json.Unmarshal(closedRaw, &closedData); err != nil {
		t.Fatal(err)
	}
	if closedData.Reconciled || closedData.MergeSHA != "merge789mergedsha" || closedData.Actor != "GreenCappuccino" {
		t.Fatalf("existing first-written event changed: %s", closedRaw)
	}

	// ── Reconciler-requested redelivery records the event reconciled ──
	const reconciledGUID = "db-delivery-reconciled"
	reserve(reconciledGUID, "check_run", "completed", 0)
	checkRun := webhookFixture(t, "check_run_completed.json")
	rec = post("check_run", reconciledGUID, checkRun)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("reconciled delivery status = %d %s", rec.Code, rec.Body.String())
	}
	reconciledEv, reconciledRaw, ok := eventByDedupe(reconciledGUID)
	if !ok {
		t.Fatal("reconciled event not stored")
	}
	if reconciledEv.Type != events.TypeGithubCheckRunCompleted || reconciledEv.ProjectID != proj.ID || reconciledEv.TicketID != tPR.ID {
		t.Fatalf("reconciled event: %+v", reconciledEv)
	}
	var checkData events.CheckData
	if err := json.Unmarshal(reconciledRaw, &checkData); err != nil {
		t.Fatal(err)
	}
	if !checkData.Reconciled || checkData.Name != "build" || checkData.Conclusion != "success" {
		t.Fatalf("reconciled check data: %+v (%s)", checkData, reconciledRaw)
	}
	var reconciledFields map[string]any
	if err := json.Unmarshal(reconciledRaw, &reconciledFields); err != nil {
		t.Fatal(err)
	}
	if got, ok := reconciledFields["reconciled"]; !ok || got != true {
		t.Fatalf("stored reconciled JSON = %s, want reconciled=true", reconciledRaw)
	}
	countReconciled := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE dedupe_key = $1`, reconciledGUID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := countReconciled(); got != 1 {
		t.Fatalf("reconciled event count = %d, want 1", got)
	}
	rec = post("check_run", reconciledGUID, checkRun)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("reconciled replay status = %d %s", rec.Code, rec.Body.String())
	}
	if got := countReconciled(); got != 1 {
		t.Fatalf("reconciled replay created duplicates: count = %d, want 1", got)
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

	// ── Runner gh pr view reconciler records a synthetic merged event ──
	internal := NewInternalServer(st, nil, nil, nil, lc, nil)
	mergedReq := httptest.NewRequest(http.MethodPost, "/v1/runner/tickets/"+tRec.Key+"/merged",
		bytes.NewBufferString(`{"pr_url":"`+pr200+`"}`))
	mergedReq.SetPathValue("key", tRec.Key)
	mergedRec := httptest.NewRecorder()
	internal.handleRunnerTicketMerged(mergedRec, mergedReq)
	if mergedRec.Code != http.StatusOK || !strings.Contains(mergedRec.Body.String(), `"closed":true`) {
		t.Fatalf("reconciler status = %d %s", mergedRec.Code, mergedRec.Body.String())
	}
	tkRec, _ := st.GetTicketByKey(ctx, tRec.Key)
	if tkRec.Status != model.StatusDone {
		t.Fatalf("reconciled ticket status = %s, want done", tkRec.Status)
	}
	reconciledKey := "runner-reconciled:" + pr200
	syn, synRaw, ok := eventByDedupe(reconciledKey)
	if !ok {
		t.Fatal("synthetic reconciled event not stored")
	}
	if syn.Type != events.TypeGithubPullRequestClosed || syn.Source != events.SourceGitHub ||
		syn.TicketID != tRec.ID || syn.Subject != "ShamrockSystems/infrastructure#200" ||
		syn.TrustTier != model.TrustInternal {
		t.Fatalf("synthetic event: %+v", syn)
	}
	var synData events.PullRequestData
	if err := json.Unmarshal(synRaw, &synData); err != nil {
		t.Fatal(err)
	}
	if !synData.Merged || !synData.Reconciled || synData.Number != 200 {
		t.Fatalf("synthetic data: %+v (%s)", synData, synRaw)
	}

	// Calling the reconciler again is a no-op on both event and ticket.
	mergedRec2 := httptest.NewRecorder()
	mergedReq2 := httptest.NewRequest(http.MethodPost, "/v1/runner/tickets/"+tRec.Key+"/merged",
		bytes.NewBufferString(`{"pr_url":"`+pr200+`"}`))
	mergedReq2.SetPathValue("key", tRec.Key)
	internal.handleRunnerTicketMerged(mergedRec2, mergedReq2)
	if mergedRec2.Code != http.StatusOK || !strings.Contains(mergedRec2.Body.String(), `"closed":false`) {
		t.Fatalf("second reconciler status = %d %s", mergedRec2.Code, mergedRec2.Body.String())
	}
	var synthCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE dedupe_key = $1`, reconciledKey).Scan(&synthCount); err != nil {
		t.Fatal(err)
	}
	if synthCount != 1 {
		t.Fatalf("synthetic event count = %d, want 1", synthCount)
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
