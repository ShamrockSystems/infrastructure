package api

// End-to-end recovered merged webhook flow (INFRA-112) against a real
// PostgreSQL when PROJECTS_TEST_DATABASE_URL is set. It builds its own
// throwaway database when it may (CREATE DATABASE), like the other
// *_db_test.go suites. Covers a failed merged delivery reserved through the
// INFRA-97 recovery API, the signed fixture redelivered with its marker set,
// dedupe/MarkMerged idempotency, scan recovery, no runner-reconciled rows and
// the retired /v1/runner/tickets/{key}/merged route.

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

func ownMergedRecoveryE2ETestDatabase(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	shared, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("projects_test_merged_recovery_%d", time.Now().UnixNano())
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

func TestRecoveredMergedPullRequestEndToEndAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownMergedRecoveryE2ETestDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)

	// Create the project before SeedDefaults so it does not seed the default
	// infrastructure project, which names the same repository.
	proj, err := st.CreateProject(ctx, "merged-recovery", "MRG", "Merged recovery", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{
		Issuer:      "https://id.example/realms/x",
		OperatorSub: "op",
	}); err != nil {
		t.Fatal(err)
	}
	repoURL := "https://github.com/ShamrockSystems/infrastructure.git"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repoURL}); err != nil {
		t.Fatal(err)
	}
	const prURL = "https://github.com/ShamrockSystems/infrastructure/pull/135"
	ticket, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "Recovered merged PR", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTicket(ctx, ticket.ID, model.StatusReady, model.StatusInReview, prURL, nil, "system"); err != nil {
		t.Fatal(err)
	}

	const (
		guid   = "e2e-recovered-merged-delivery"
		secret = "e2e-merged-recovery-webhook-secret"
	)
	fixture := webhookFixture(t, "pull_request_closed_merged.json")

	internal := NewInternalServer(st, fakeWorkloadVerifier{}, nil, nil, nil, nil)
	internal.ConfigureWebhookRecovery(true, "https://project.example", 3)
	internalHandler := internal.Handler()
	postInternal := func(path string, body any, dst any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer fake")
		rec := httptest.NewRecorder()
		internalHandler.ServeHTTP(rec, req)
		if dst != nil && rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
				t.Fatalf("%s: %v: %s", path, err, rec.Body.String())
			}
		}
		return rec
	}

	// Seed the failed merged delivery through the INFRA-97 recovery report;
	// returning the action reserves it and sets redelivery_requested_at.
	now := time.Now().UTC()
	var reportRes model.WebhookDeliveryReportResult
	rec := postInternal("/v1/runner/webhook-deliveries/report", model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: now,
		Deliveries: []model.WebhookDeliveryObservation{{
			GUID: guid, DeliveryID: 9100, DeliveredAt: now.Add(-time.Minute),
			Status: "failed", StatusCode: 502, Event: "pull_request", Action: "closed",
		}},
	}, &reportRes)
	if rec.Code != http.StatusOK {
		t.Fatalf("failed report = %d %s", rec.Code, rec.Body.String())
	}
	if reportRes.Recorded != 1 || len(reportRes.Actions) != 1 ||
		reportRes.Actions[0].GUID != guid || reportRes.Actions[0].Attempt != 1 ||
		reportRes.Actions[0].MaxAttempts != 3 || reportRes.Actions[0].Project != proj.Slug {
		t.Fatalf("failed report result = %+v", reportRes)
	}
	requested, err := st.WebhookDeliveryRedeliveryRequested(ctx, proj.ID, guid)
	if err != nil || !requested {
		t.Fatalf("redelivery marker: requested=%v err=%v", requested, err)
	}
	var (
		attempts    int
		requestedAt *time.Time
	)
	if err := pool.QueryRow(ctx, `
		SELECT attempts, redelivery_requested_at
		FROM github_webhook_deliveries
		WHERE project_id = $1 AND guid = $2
	`, proj.ID, guid).Scan(&attempts, &requestedAt); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || requestedAt == nil {
		t.Fatalf("reserved delivery row = attempts %d requested_at %v", attempts, requestedAt)
	}

	ui := &UIServer{store: st}
	ui.ConfigureGitHubWebhook([]byte(secret), "GreenCappuccino")
	uiHandler := ui.Handler()
	postWebhook := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(fixture))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-GitHub-Delivery", guid)
		req.Header.Set("X-Hub-Signature-256", signWebhook(fixture, secret))
		rec := httptest.NewRecorder()
		uiHandler.ServeHTTP(rec, req)
		return rec
	}

	// The signed fixture delivered with the marker set records exactly one
	// reconciled merged closed event and closes the ticket through MarkMerged.
	rec = postWebhook()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("recovered merged webhook = %d %s", rec.Code, rec.Body.String())
	}
	var eventCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE dedupe_key = $1`, guid).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("deduped merged events = %d, want 1", eventCount)
	}
	var (
		evType, evSource, evProjectID, evTicketID, evSubject, evDedupe string
		trust                                                          model.TrustTier
		raw                                                            []byte
	)
	if err := pool.QueryRow(ctx, `
		SELECT type, source, COALESCE(project_id,''), COALESCE(ticket_id,''), subject,
		       trust_tier, data, COALESCE(dedupe_key,'')
		FROM events WHERE dedupe_key = $1
	`, guid).Scan(&evType, &evSource, &evProjectID, &evTicketID, &evSubject, &trust, &raw, &evDedupe); err != nil {
		t.Fatal(err)
	}
	if evType != events.TypeGithubPullRequestClosed || evSource != events.SourceGitHub ||
		evProjectID != proj.ID || evTicketID != ticket.ID ||
		evSubject != "ShamrockSystems/infrastructure#135" ||
		trust != model.TrustOperator || evDedupe != guid {
		t.Fatalf("recovered merged event envelope = type %q source %q project %q ticket %q subject %q trust %q dedupe %q",
			evType, evSource, evProjectID, evTicketID, evSubject, trust, evDedupe)
	}
	var prData events.PullRequestData
	if err := json.Unmarshal(raw, &prData); err != nil {
		t.Fatal(err)
	}
	if prData.Number != 135 || !prData.Merged || prData.MergeSHA != "merge789mergedsha" ||
		prData.Actor != "GreenCappuccino" || !prData.Reconciled {
		t.Fatalf("recovered merged event data = %+v (%s)", prData, raw)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["merged"] != true || fields["merge_sha"] != "merge789mergedsha" ||
		fields["actor"] != "GreenCappuccino" || fields["reconciled"] != true {
		t.Fatalf("recovered merged JSON = %s, want merged, merge_sha, actor and reconciled=true", raw)
	}
	if strings.Contains(string(raw), "SECRET_") {
		t.Fatalf("raw payload text stored in recovered merged event: %s", raw)
	}

	closed, err := st.GetTicketByKey(ctx, ticket.Key)
	if err != nil {
		t.Fatal(err)
	}
	if closed.Status != model.StatusDone || closed.ClosedAt == nil {
		t.Fatalf("ticket after recovered merged webhook = %s (closed %v), want done", closed.Status, closed.ClosedAt != nil)
	}
	mergeNotes := func() int {
		t.Helper()
		msgs, err := st.ListMessages(ctx, model.OwnerTicket, ticket.ID, 50)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, m := range msgs {
			if strings.Contains(m.Content, "**PR merged:** "+prURL) {
				n++
			}
		}
		return n
	}
	if got := mergeNotes(); got != 1 {
		t.Fatalf("merge notes after first delivery = %d, want 1", got)
	}
	var ticketEventsBeforeReplay int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE ticket_id = $1`, ticket.ID).Scan(&ticketEventsBeforeReplay); err != nil {
		t.Fatal(err)
	}

	// Replaying the same signed payload is accepted, writes no second event
	// and leaves MarkMerged a no-op (still done, no extra note or event).
	rec = postWebhook()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("replayed recovered merged webhook = %d %s", rec.Code, rec.Body.String())
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE dedupe_key = $1`, guid).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("replayed merged events = %d, want 1", eventCount)
	}
	replayed, err := st.GetTicketByKey(ctx, ticket.Key)
	if err != nil {
		t.Fatal(err)
	}
	if replayed.Status != model.StatusDone || replayed.ClosedAt == nil || !replayed.ClosedAt.Equal(*closed.ClosedAt) {
		t.Fatalf("ticket after replay = %s (closed %v), want done with unchanged closed_at", replayed.Status, replayed.ClosedAt)
	}
	if got := mergeNotes(); got != 1 {
		t.Fatalf("merge notes after replay = %d, want 1 (MarkMerged no-op)", got)
	}
	var ticketEventsAfterReplay int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE ticket_id = $1`, ticket.ID).Scan(&ticketEventsAfterReplay); err != nil {
		t.Fatal(err)
	}
	if ticketEventsAfterReplay != ticketEventsBeforeReplay {
		t.Fatalf("replay added ticket events: %d -> %d", ticketEventsBeforeReplay, ticketEventsAfterReplay)
	}

	// The next scan sees the redelivery as OK and marks the recovery row
	// recovered.
	var okRes model.WebhookDeliveryReportResult
	rec = postInternal("/v1/runner/webhook-deliveries/report", model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: now.Add(time.Minute),
		Deliveries: []model.WebhookDeliveryObservation{{
			GUID: guid, DeliveryID: 9101, DeliveredAt: now,
			Status: "OK", StatusCode: 202, Event: "pull_request", Action: "closed",
		}},
	}, &okRes)
	if rec.Code != http.StatusOK {
		t.Fatalf("OK report = %d %s", rec.Code, rec.Body.String())
	}
	if len(okRes.Recovered) != 1 || okRes.Recovered[0].GUID != guid || len(okRes.Actions) != 0 {
		t.Fatalf("OK report result = %+v", okRes)
	}
	var (
		recoveredAt, redeliveryAt *time.Time
		abandonedAt               *time.Time
	)
	if err := pool.QueryRow(ctx, `
		SELECT recovered_at, redelivery_requested_at, abandoned_at
		FROM github_webhook_deliveries
		WHERE project_id = $1 AND guid = $2
	`, proj.ID, guid).Scan(&recoveredAt, &redeliveryAt, &abandonedAt); err != nil {
		t.Fatal(err)
	}
	if recoveredAt == nil || abandonedAt != nil || redeliveryAt == nil {
		t.Fatalf("recovery row = recovered_at %v redelivery_requested_at %v abandoned_at %v, want recovered",
			recoveredAt, redeliveryAt, abandonedAt)
	}

	// No legacy synthetic runner-reconciled:<prURL> event was produced.
	var legacyCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM events WHERE COALESCE(dedupe_key,'') LIKE 'runner-reconciled:%'
	`).Scan(&legacyCount); err != nil {
		t.Fatal(err)
	}
	if legacyCount != 0 {
		t.Fatalf("runner-reconciled synthetic events = %d, want 0", legacyCount)
	}

	// The retired POST /v1/runner/tickets/{key}/merged route is gone.
	mergedReq := httptest.NewRequest(http.MethodPost, "/v1/runner/tickets/"+ticket.Key+"/merged",
		bytes.NewBufferString(`{"pr_url":"`+prURL+`"}`))
	mergedReq.Header.Set("Authorization", "Bearer fake")
	mergedRec := httptest.NewRecorder()
	internalHandler.ServeHTTP(mergedRec, mergedReq)
	if mergedRec.Code != http.StatusNotFound && mergedRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("retired /merged route = %d %s, want 404 or 405", mergedRec.Code, mergedRec.Body.String())
	}
}
