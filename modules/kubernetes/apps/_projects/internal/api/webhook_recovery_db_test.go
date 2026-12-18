package api

// Failed GitHub webhook delivery recovery (INFRA-93-A) against a real
// PostgreSQL when PROJECTS_TEST_DATABASE_URL is set. Builds its own
// throwaway database when it may (CREATE DATABASE), like the other
// *_db_test.go suites. Covers the 026 schema, targets/marker lookup,
// transitions (recovered, 404/422, rate-limit deferral, attempts exhausted,
// retention expiry/pruning), auth and the per-scan action cap.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

func ownWebhookRecoveryTestDatabase(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	shared, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("projects_test_webhook_recovery_%d", time.Now().UnixNano())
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

type otherWorkloadVerifier struct{}

func (otherWorkloadVerifier) VerifyWorkload(context.Context, string) (string, string, string, error) {
	return "https://id.example/realms/x", "workload:cve-scanner", "cve-scanner", nil
}

func approxTime(t *testing.T, label string, got, want time.Time, tolerance time.Duration) {
	t.Helper()
	diff := got.Sub(want)
	if diff < 0 {
		diff = -diff
	}
	if diff > tolerance {
		t.Fatalf("%s = %v, want %v (±%v)", label, got, want, tolerance)
	}
}

func TestWebhookRecoveryAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownWebhookRecoveryTestDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	proj, err := st.CreateProject(ctx, "infra", "INFRA", "Infrastructure", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	const repoURL = "https://github.com/Example/Repo.git"
	repo := repoURL
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repo}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProject(ctx, "norepo", "NOR", "No repo", "", nil, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}

	// Schema: migration 026's tables, columns and due-rows partial index.
	expectColumns := map[string][]string{
		"github_webhook_scans": {
			"project_id", "hook_id", "hook_url", "watermark", "last_scan_at", "last_scan_error", "updated_at",
			"hook_missing_events", "hook_health_notified",
		},
		"github_webhook_deliveries": {
			"project_id", "guid", "delivery_id", "event", "action", "status", "status_code",
			"first_seen_at", "last_seen_at", "attempts", "next_attempt_at", "redelivery_requested_at",
			"last_attempt_at", "last_attempt_http", "last_attempt_error",
			"recovered_at", "abandoned_at", "abandon_reason",
		},
	}
	for table, cols := range expectColumns {
		rows, err := pool.Query(ctx, `
			SELECT column_name FROM information_schema.columns WHERE table_name = $1
		`, table)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				t.Fatal(err)
			}
			got = append(got, c)
		}
		rows.Close()
		for _, want := range cols {
			if !slices.Contains(got, want) {
				t.Fatalf("%s missing column %s (has %v)", table, want, got)
			}
		}
	}
	var indexExists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM pg_indexes
			WHERE tablename = 'github_webhook_deliveries'
			  AND indexname = 'idx_github_webhook_deliveries_due'
			  AND indexdef ILIKE '%WHERE%recovered_at IS NULL%'
		)
	`).Scan(&indexExists); err != nil {
		t.Fatal(err)
	}
	if !indexExists {
		t.Fatal("due-rows partial index missing")
	}

	const publicURL = "https://project.example/"
	const webhookURL = "https://project.example/webhooks/github"
	srv := NewInternalServer(st, fakeWorkloadVerifier{}, nil, nil, nil, nil)
	srv.ConfigureWebhookRecovery(true, publicURL, 2)
	handler := srv.Handler()

	post := func(h http.Handler, path string, body any, dst any) (int, string) {
		t.Helper()
		var rdr *bytes.Reader
		if raw, ok := body.([]byte); ok {
			rdr = bytes.NewReader(raw)
		} else {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rdr = bytes.NewReader(b)
		}
		req := httptest.NewRequest(http.MethodPost, path, rdr)
		req.Header.Set("Authorization", "Bearer fake")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if dst != nil && rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
				t.Fatalf("%s: %v: %s", path, err, rec.Body.String())
			}
		}
		return rec.Code, rec.Body.String()
	}

	// ── Auth on all three endpoints ──
	for _, path := range []string{
		"/v1/runner/webhook-deliveries/targets",
		"/v1/runner/webhook-deliveries/report",
		"/v1/runner/webhook-deliveries/attempts",
	} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without bearer = %d, want 401", path, rec.Code)
		}
	}
	// Register a non-herdr workload so auth reaches the runner scope check.
	if _, err := st.CreatePrincipal(ctx, model.Principal{
		Kind: model.PrincipalWorkload, Issuer: "https://id.example/realms/x",
		Subject: "workload:cve-scanner", Azp: "cve-scanner",
		DisplayName: "CVE Scanner", TrustTier: model.TrustInternal,
	}); err != nil {
		t.Fatal(err)
	}
	otherSrv := NewInternalServer(st, otherWorkloadVerifier{}, nil, nil, nil, nil)
	otherSrv.ConfigureWebhookRecovery(true, publicURL, 2)
	if code, msg := post(otherSrv.Handler(), "/v1/runner/webhook-deliveries/targets", map[string]any{}, nil); code != http.StatusForbidden {
		t.Fatalf("targets as non-herdr = %d %s, want 403", code, msg)
	}

	// ── Unconfigured webhook: enabled=false and no targets ──
	unconfigured := NewInternalServer(st, fakeWorkloadVerifier{}, nil, nil, nil, nil)
	unconfigured.ConfigureWebhookRecovery(false, publicURL, 2)
	var off model.WebhookDeliveryTargetsResponse
	if code, msg := post(unconfigured.Handler(), "/v1/runner/webhook-deliveries/targets", map[string]any{}, &off); code != http.StatusOK {
		t.Fatalf("unconfigured targets = %d %s", code, msg)
	}
	if off.Enabled || len(off.Projects) != 0 {
		t.Fatalf("unconfigured targets = %+v, want disabled and empty", off)
	}

	// ── Configured targets: webhook URL from PROJECTS_PUBLIC_URL, cached
	// hook_id zero, first-run 24h lookback, only projects with a repo ──
	var targets model.WebhookDeliveryTargetsResponse
	if code, msg := post(handler, "/v1/runner/webhook-deliveries/targets", map[string]any{}, &targets); code != http.StatusOK {
		t.Fatalf("targets = %d %s", code, msg)
	}
	if !targets.Enabled || len(targets.Projects) != 1 {
		t.Fatalf("targets = %+v, want enabled with just infra", targets)
	}
	tg := targets.Projects[0]
	if tg.Slug != "infra" || tg.RepoURL != repoURL || tg.WebhookURL != webhookURL || tg.HookID != 0 {
		t.Fatalf("target = %+v", tg)
	}
	approxTime(t, "first-run not_before", tg.NotBefore, time.Now().UTC().Add(-model.WebhookRecoveryLookback), 10*time.Second)

	report := func(rep model.WebhookDeliveryReport, dst *model.WebhookDeliveryReportResult) model.WebhookDeliveryReportResult {
		t.Helper()
		var res model.WebhookDeliveryReportResult
		if code, msg := post(handler, "/v1/runner/webhook-deliveries/report", rep, &res); code != http.StatusOK {
			t.Fatalf("report = %d %s", code, msg)
		}
		if dst != nil {
			*dst = res
		}
		return res
	}
	obs := func(guid string, id int64, delivered time.Time, status string, code int) model.WebhookDeliveryObservation {
		return model.WebhookDeliveryObservation{
			GUID: guid, DeliveryID: id, DeliveredAt: delivered, Status: status, StatusCode: code,
			Event: "pull_request", Action: "opened",
		}
	}
	attempt := func(req model.WebhookDeliveryAttemptRequest, dst *model.WebhookDeliveryAttemptResult) model.WebhookDeliveryAttemptResult {
		t.Helper()
		var res model.WebhookDeliveryAttemptResult
		if code, msg := post(handler, "/v1/runner/webhook-deliveries/attempts", req, &res); code != http.StatusOK {
			t.Fatalf("attempts = %d %s", code, msg)
		}
		if dst != nil {
			*dst = res
		}
		return res
	}
	makeDue := func(guid string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `
			UPDATE github_webhook_deliveries
			SET next_attempt_at = now() - interval '1 second'
			WHERE project_id = $1 AND guid = $2
		`, proj.ID, guid); err != nil {
			t.Fatal(err)
		}
	}
	type row struct {
		DeliveryID      int64
		Attempts        int
		NextAttemptAt   *time.Time
		LastAttemptAt   *time.Time
		RedeliveryAt    *time.Time
		LastAttemptHTTP int
		LastAttemptErr  string
		RecoveredAt     *time.Time
		AbandonedAt     *time.Time
		AbandonReason   string
	}
	getRow := func(guid string) row {
		t.Helper()
		var r row
		err := pool.QueryRow(ctx, `
			SELECT delivery_id, attempts, next_attempt_at, last_attempt_at, redelivery_requested_at,
			       last_attempt_http, last_attempt_error, recovered_at, abandoned_at, abandon_reason
			FROM github_webhook_deliveries WHERE project_id = $1 AND guid = $2
		`, proj.ID, guid).Scan(&r.DeliveryID, &r.Attempts, &r.NextAttemptAt, &r.LastAttemptAt, &r.RedeliveryAt,
			&r.LastAttemptHTTP, &r.LastAttemptErr, &r.RecoveredAt, &r.AbandonedAt, &r.AbandonReason)
		if err != nil {
			t.Fatalf("row %s: %v", guid, err)
		}
		return r
	}

	// ── Immediate first attempt, GUID grouping (duplicate failed entries),
	// atomic attempts increment and marker set before the response ──
	now := time.Now().UTC()
	delivered1 := now.Add(-time.Hour)
	scanned1 := now
	res := report(model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: scanned1,
		Deliveries: []model.WebhookDeliveryObservation{
			obs("guid-1", 101, delivered1, "failed", 502),
			obs("guid-1", 102, delivered1.Add(time.Minute), "timeout", 0),
		},
	}, nil)
	if res.Recorded != 1 || len(res.Actions) != 1 {
		t.Fatalf("first report = %+v", res)
	}
	act := res.Actions[0]
	if act.Project != proj.Slug || act.GUID != "guid-1" || act.DeliveryID != 102 || act.Attempt != 1 || act.MaxAttempts != 2 {
		t.Fatalf("first action = %+v", act)
	}
	r1 := getRow("guid-1")
	if r1.Attempts != 1 || r1.LastAttemptAt == nil || r1.RedeliveryAt == nil || r1.NextAttemptAt == nil {
		t.Fatalf("reserved row = %+v", r1)
	}
	approxTime(t, "first next_attempt_at", *r1.NextAttemptAt, now.Add(2*time.Minute), 5*time.Second)
	if requested, err := st.WebhookDeliveryRedeliveryRequested(ctx, proj.ID, "guid-1"); err != nil || !requested {
		t.Fatalf("marker guid-1: requested=%v err=%v", requested, err)
	}
	if requested, err := st.WebhookDeliveryRedeliveryRequested(ctx, proj.ID, "no-such-guid"); err != nil || requested {
		t.Fatalf("marker unknown: requested=%v err=%v", requested, err)
	}

	// Scan row cached hook id/url/watermark; targets now use cached hook id
	// and the oldest unresolved failed delivery as not_before.
	var hookID int64
	var hookURL string
	var watermark, lastScan *time.Time
	var scanErr string
	if err := pool.QueryRow(ctx, `
		SELECT hook_id, hook_url, watermark, last_scan_at, last_scan_error
		FROM github_webhook_scans WHERE project_id = $1
	`, proj.ID).Scan(&hookID, &hookURL, &watermark, &lastScan, &scanErr); err != nil {
		t.Fatal(err)
	}
	if hookID != 4242 || hookURL != webhookURL || watermark == nil || lastScan == nil || scanErr != "" {
		t.Fatalf("scan row = hook %d url %q watermark %v last %v err %q", hookID, hookURL, watermark, lastScan, scanErr)
	}
	approxTime(t, "watermark", *watermark, scanned1, time.Second)
	if code, msg := post(handler, "/v1/runner/webhook-deliveries/targets", map[string]any{}, &targets); code != http.StatusOK {
		t.Fatalf("targets after scan = %d %s", code, msg)
	}
	if targets.Projects[0].HookID != 4242 {
		t.Fatalf("cached hook_id = %d, want 4242", targets.Projects[0].HookID)
	}
	approxTime(t, "oldest unresolved not_before", targets.Projects[0].NotBefore, delivered1, time.Millisecond)

	// Not due yet: no action and attempts not incremented.
	res = report(model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: now,
		Deliveries: []model.WebhookDeliveryObservation{obs("guid-1", 102, delivered1.Add(time.Minute), "timeout", 0)},
	}, nil)
	if len(res.Actions) != 0 {
		t.Fatalf("early report returned actions: %+v", res)
	}
	if r := getRow("guid-1"); r.Attempts != 1 {
		t.Fatalf("early report changed attempts: %d", r.Attempts)
	}

	// Second attempt reserves attempts=2 and sets next backoff (attempt 2 ->
	// 4m), then an ordinary failure at the cap abandons immediately.
	makeDue("guid-1")
	res = report(model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: now,
		Deliveries: []model.WebhookDeliveryObservation{obs("guid-1", 102, delivered1.Add(time.Minute), "timeout", 0)},
	}, nil)
	if len(res.Actions) != 1 || res.Actions[0].Attempt != 2 || res.Actions[0].MaxAttempts != 2 {
		t.Fatalf("second action = %+v", res)
	}
	r1 = getRow("guid-1")
	approxTime(t, "second next_attempt_at", *r1.NextAttemptAt, time.Now().UTC().Add(4*time.Minute), 5*time.Second)
	var attRes model.WebhookDeliveryAttemptResult
	attempt(model.WebhookDeliveryAttemptRequest{
		Project: proj.Slug, GUID: "guid-1", DeliveryID: 102, Attempt: 2, HTTPStatus: 500, Error: "handler broke",
	}, &attRes)
	if !attRes.Abandoned || attRes.Reason != model.WebhookAbandonAttemptsExhausted || attRes.Attempts != 2 {
		t.Fatalf("attempts-exhausted result = %+v", attRes)
	}
	r1 = getRow("guid-1")
	if r1.AbandonedAt == nil || r1.AbandonReason != model.WebhookAbandonAttemptsExhausted || r1.NextAttemptAt != nil ||
		r1.LastAttemptHTTP != 500 || r1.LastAttemptErr != "handler broke" {
		t.Fatalf("abandoned row = %+v", r1)
	}

	// ── 404/422 abandonment and 403/429 rate-limit deferral (refunds the
	// reserved attempt) ──
	now = time.Now().UTC()
	res = report(model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: now,
		Deliveries: []model.WebhookDeliveryObservation{
			obs("guid-404", 201, now, "failed", 500),
			obs("guid-422", 301, now, "failed", 500),
			obs("guid-429", 401, now, "failed", 500),
		},
	}, nil)
	if len(res.Actions) != 3 {
		t.Fatalf("three actions = %+v", res)
	}
	attempt(model.WebhookDeliveryAttemptRequest{
		Project: proj.Slug, GUID: "guid-404", DeliveryID: 201, Attempt: 1, HTTPStatus: 404, Error: "delivery not found",
	}, &attRes)
	if !attRes.Abandoned || attRes.Reason != model.WebhookAbandonHTTP404 {
		t.Fatalf("404 result = %+v", attRes)
	}
	if r := getRow("guid-404"); r.AbandonedAt == nil || r.AbandonReason != model.WebhookAbandonHTTP404 {
		t.Fatalf("404 row = %+v", r)
	}
	attempt(model.WebhookDeliveryAttemptRequest{
		Project: proj.Slug, GUID: "guid-422", DeliveryID: 301, Attempt: 1, HTTPStatus: 422, Error: "unprocessable",
	}, &attRes)
	if !attRes.Abandoned || attRes.Reason != model.WebhookAbandonHTTP422 {
		t.Fatalf("422 result = %+v", attRes)
	}
	if r := getRow("guid-422"); r.AbandonedAt == nil || r.AbandonReason != model.WebhookAbandonHTTP422 {
		t.Fatalf("422 row = %+v", r)
	}
	rateNow := time.Now().UTC()
	attempt(model.WebhookDeliveryAttemptRequest{
		Project: proj.Slug, GUID: "guid-429", DeliveryID: 401, Attempt: 1, HTTPStatus: 429, Error: "rate limit",
	}, &attRes)
	if attRes.Abandoned || attRes.Attempts != 0 || attRes.NextAttemptAt == nil {
		t.Fatalf("rate-limit result = %+v", attRes)
	}
	approxTime(t, "rate-limit defer", *attRes.NextAttemptAt, rateNow.Add(model.WebhookRecoveryRateLimitDefer), 5*time.Second)
	if r := getRow("guid-429"); r.Attempts != 0 || r.AbandonedAt != nil || r.RecoveredAt != nil {
		t.Fatalf("rate-limit row = %+v", r)
	}
	// Not due while deferred, then due again as attempt 1 (not attempt 2).
	res = report(model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: time.Now().UTC(),
		Deliveries: []model.WebhookDeliveryObservation{obs("guid-429", 401, delivered1, "failed", 500)},
	}, nil)
	if len(res.Actions) != 0 {
		t.Fatalf("deferred report returned actions: %+v", res)
	}
	makeDue("guid-429")
	res = report(model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: time.Now().UTC(),
		Deliveries: []model.WebhookDeliveryObservation{obs("guid-429", 401, delivered1, "failed", 500)},
	}, nil)
	if len(res.Actions) != 1 || res.Actions[0].Attempt != 1 {
		t.Fatalf("post-rate-limit action = %+v, want attempt 1", res.Actions)
	}
	// A 202 accepted response at the attempt cap is not delivery success:
	// leave the row for the next scan to observe OK or failure.
	makeDue("guid-429")
	res = report(model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: time.Now().UTC(),
		Deliveries: []model.WebhookDeliveryObservation{obs("guid-429", 401, delivered1, "failed", 500)},
	}, nil)
	if len(res.Actions) != 1 || res.Actions[0].Attempt != 2 {
		t.Fatalf("accepted-cap action = %+v", res.Actions)
	}
	attempt(model.WebhookDeliveryAttemptRequest{
		Project: proj.Slug, GUID: "guid-429", DeliveryID: 401, Attempt: 2, HTTPStatus: 202,
	}, &attRes)
	if attRes.Abandoned || attRes.Attempts != 2 {
		t.Fatalf("202 accepted result = %+v", attRes)
	}
	if r := getRow("guid-429"); r.AbandonedAt != nil || r.LastAttemptHTTP != 202 {
		t.Fatalf("202 accepted row = %+v", r)
	}

	// ── Any OK recovers a GUID (including mixed failed+OK entries), the
	// recovered transition logs once, and terminal rows never return actions ──
	var oldLogger *slog.Logger = slog.Default()
	var logBuf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	res = report(model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: time.Now().UTC(),
		Deliveries: []model.WebhookDeliveryObservation{
			obs("guid-429", 402, delivered1.Add(2*time.Minute), "OK", 202),
			obs("guid-mixed", 501, delivered1, "failed", 500),
		},
	}, nil)
	if len(res.Recovered) != 1 || res.Recovered[0].GUID != "guid-429" {
		t.Fatalf("guid-429 recovery = %+v", res.Recovered)
	}
	if len(res.Actions) != 1 || res.Actions[0].GUID != "guid-mixed" || res.Actions[0].Attempt != 1 {
		t.Fatalf("guid-mixed setup action = %+v", res.Actions)
	}
	r429 := getRow("guid-429")
	if r429.RecoveredAt == nil || r429.AbandonedAt != nil || r429.NextAttemptAt != nil {
		t.Fatalf("guid-429 recovered row = %+v", r429)
	}

	res = report(model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: time.Now().UTC(),
		Deliveries: []model.WebhookDeliveryObservation{
			obs("guid-429", 402, delivered1.Add(2*time.Minute), "OK", 202),
			obs("guid-mixed", 501, delivered1, "failed", 500),
			obs("guid-mixed", 502, delivered1.Add(time.Minute), "OK", 202),
		},
	}, nil)
	if len(res.Recovered) != 1 || res.Recovered[0].GUID != "guid-mixed" {
		t.Fatalf("mixed recovery = %+v", res.Recovered)
	}
	if len(res.Actions) != 0 {
		t.Fatalf("recovered delivery returned actions: %+v", res.Actions)
	}
	rm := getRow("guid-mixed")
	if rm.RecoveredAt == nil || rm.NextAttemptAt != nil || rm.Attempts != 1 {
		t.Fatalf("guid-mixed recovered row = %+v", rm)
	}

	// Report the same observations again: terminal rows are skipped and no
	// second recovered transition is logged.
	res = report(model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: time.Now().UTC(),
		Deliveries: []model.WebhookDeliveryObservation{
			obs("guid-429", 402, delivered1.Add(2*time.Minute), "OK", 202),
			obs("guid-mixed", 502, delivered1.Add(time.Minute), "OK", 202),
		},
	}, nil)
	slog.SetDefault(oldLogger)
	if len(res.Recovered) != 0 || len(res.Actions) != 0 {
		t.Fatalf("terminal replay = %+v", res)
	}
	recoveredLines := 0
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line not JSON: %q", line)
		}
		if entry["msg"] == "github webhook recovery: delivery recovered" {
			recoveredLines++
			guid, _ := entry["delivery_guid"].(string)
			if guid != "guid-429" && guid != "guid-mixed" {
				t.Fatalf("unexpected recovered log: %s", line)
			}
		}
	}
	if recoveredLines != 2 {
		t.Fatalf("recovered log lines = %d, want one each for guid-429 and guid-mixed: %s", recoveredLines, logBuf.String())
	}

	// ── Per-scan action cap: 20 oldest failed first, remainder next scan ──
	capNow := time.Now().UTC()
	capObs := make([]model.WebhookDeliveryObservation, 0, 25)
	for i := 0; i < 25; i++ {
		guid := fmt.Sprintf("cap-%02d", i)
		delivered := capNow.Add(-time.Duration(25-i) * time.Minute)
		capObs = append(capObs, obs(guid, int64(1000+i), delivered, "failed", 500))
	}
	res = report(model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: capNow, Deliveries: capObs,
	}, nil)
	if len(res.Actions) != model.WebhookRecoveryActionCap {
		t.Fatalf("first capped scan actions = %d, want %d", len(res.Actions), model.WebhookRecoveryActionCap)
	}
	for i, a := range res.Actions {
		want := fmt.Sprintf("cap-%02d", i)
		if a.GUID != want || a.Attempt != 1 {
			t.Fatalf("action %d = %+v, want %s attempt 1 (oldest first)", i, a, want)
		}
	}
	if r := getRow("cap-00"); r.Attempts != 1 || r.NextAttemptAt == nil || !r.NextAttemptAt.After(capNow) {
		t.Fatalf("cap-00 reserved row = %+v", r)
	}
	if r := getRow("cap-20"); r.Attempts != 0 || r.NextAttemptAt == nil {
		t.Fatalf("cap-20 must stay unreserved and due: %+v", r)
	}
	// The 20 reserved rows are now backoff-deferred; the remaining 5 are due
	// and come back in the next scan.
	res = report(model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: time.Now().UTC(), Deliveries: capObs,
	}, nil)
	if len(res.Actions) != 5 {
		t.Fatalf("second capped scan actions = %d, want 5", len(res.Actions))
	}
	for i, a := range res.Actions {
		want := fmt.Sprintf("cap-%02d", 20+i)
		if a.GUID != want || a.Attempt != 1 {
			t.Fatalf("second action %d = %+v, want %s attempt 1", i, a, want)
		}
	}

	// ── Retention expiry (unresolved older than 30 days) and 30-day
	// terminal-row pruning ──
	oldDelivered := time.Now().UTC().Add(-31 * 24 * time.Hour)
	res = report(model.WebhookDeliveryReport{
		Project: proj.Slug, HookID: 4242, ScannedUntil: time.Now().UTC(),
		Deliveries: []model.WebhookDeliveryObservation{obs("guid-expired", 700, oldDelivered, "failed", 500)},
	}, nil)
	if len(res.Actions) != 0 || len(res.Abandoned) != 1 || res.Abandoned[0].GUID != "guid-expired" ||
		res.Abandoned[0].Reason != model.WebhookAbandonRetentionExpired {
		t.Fatalf("expired report = %+v", res)
	}
	if r := getRow("guid-expired"); r.AbandonedAt == nil || r.AbandonReason != model.WebhookAbandonRetentionExpired {
		t.Fatalf("expired row = %+v", r)
	}

	oldTerminal := time.Now().UTC().Add(-31 * 24 * time.Hour)
	if _, err := pool.Exec(ctx, `
		UPDATE github_webhook_deliveries SET abandoned_at = $3
		WHERE project_id = $1 AND guid = $2
	`, proj.ID, "guid-1", oldTerminal); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().UTC().Add(-model.WebhookRecoveryRetention)
	if n, err := st.PruneWebhookDeliveries(ctx, cutoff); err != nil || n != 1 {
		t.Fatalf("PruneWebhookDeliveries = %d, %v; want 1", n, err)
	}
	var cnt int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM github_webhook_deliveries WHERE project_id=$1 AND guid=$2`, proj.ID, "guid-1").Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("guid-1 after direct prune = %d, %v", cnt, err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE github_webhook_deliveries SET abandoned_at = $3
		WHERE project_id = $1 AND guid = $2
	`, proj.ID, "guid-404", oldTerminal); err != nil {
		t.Fatal(err)
	}
	report(model.WebhookDeliveryReport{Project: proj.Slug, HookID: 4242, ScannedUntil: time.Now().UTC()}, nil)
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM github_webhook_deliveries WHERE project_id=$1 AND guid=$2`, proj.ID, "guid-404").Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("guid-404 after scan prune = %d, %v", cnt, err)
	}

	// ── Validation, not-found and body caps ──
	if code, msg := post(handler, "/v1/runner/webhook-deliveries/attempts", model.WebhookDeliveryAttemptRequest{
		Project: proj.Slug, GUID: "", HTTPStatus: 202,
	}, nil); code != http.StatusBadRequest {
		t.Fatalf("attempts missing guid = %d %s", code, msg)
	}
	if code, msg := post(handler, "/v1/runner/webhook-deliveries/attempts", model.WebhookDeliveryAttemptRequest{
		Project: proj.Slug, GUID: "no-such-guid", HTTPStatus: 202,
	}, nil); code != http.StatusNotFound {
		t.Fatalf("attempts unknown guid = %d %s", code, msg)
	}
	if code, _ := post(handler, "/v1/runner/webhook-deliveries/report", bytes.Repeat([]byte("a"), 1<<20+1), nil); code != http.StatusBadRequest {
		t.Fatalf("oversized report = %d, want 400", code)
	}
	if code, _ := post(handler, "/v1/runner/webhook-deliveries/attempts", bytes.Repeat([]byte("a"), 1<<16+1), nil); code != http.StatusBadRequest {
		t.Fatalf("oversized attempts = %d, want 400", code)
	}
}

// TestWebhookHookHealthAgainstPostgres covers INFRA-137's server side: a
// report whose hook observation lacks push/check_run/check_suite records the
// missing names in github_webhook_scans and ci_status.unknown_reason, logs
// the transition, and posts exactly one project note per unhealthy episode
// (reset on recovery). State stays unknown with no event-log backfill.
func TestWebhookHookHealthAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownWebhookRecoveryTestDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	proj, err := st.CreateProject(ctx, "webhook-health", "WH", "Webhook health", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repoURL := "https://github.com/Example/Repo.git"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repoURL}); err != nil {
		t.Fatal(err)
	}
	// A second project that only ever reports a healthy hook must not get a
	// ci_status row created (no backfill; state stays absent/unknown).
	healthyOnly, err := st.CreateProject(ctx, "healthy-only", "HO", "Healthy only", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateProject(ctx, healthyOnly.Slug, store.UpdateProjectParams{RepoURL: &repoURL}); err != nil {
		t.Fatal(err)
	}

	srv := NewInternalServer(st, fakeWorkloadVerifier{}, nil, nil, nil, nil)
	srv.ConfigureWebhookRecovery(true, "https://project.example", 2)
	handler := srv.Handler()
	report := func(project string, hook *model.WebhookHookHealth) model.WebhookDeliveryReportResult {
		t.Helper()
		body, err := json.Marshal(model.WebhookDeliveryReport{
			Project: project, HookID: 4242, ScannedUntil: time.Now().UTC(), Hook: hook,
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/runner/webhook-deliveries/report", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer fake")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("report = %d %s", rec.Code, rec.Body.String())
		}
		var res model.WebhookDeliveryReportResult
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	scanHealth := func(projectID string) (missing []string, notified bool) {
		t.Helper()
		if err := pool.QueryRow(ctx, `
			SELECT hook_missing_events, hook_health_notified
			FROM github_webhook_scans WHERE project_id = $1
		`, projectID).Scan(&missing, &notified); err != nil {
			t.Fatal(err)
		}
		return missing, notified
	}
	ciRow := func(projectID string) (state, reason string, missing []string, exists bool) {
		t.Helper()
		err := pool.QueryRow(ctx, `
			SELECT state, unknown_reason, webhook_missing_events
			FROM ci_status WHERE project_id = $1 AND branch = 'main'
		`, projectID).Scan(&state, &reason, &missing)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", nil, false
		}
		if err != nil {
			t.Fatal(err)
		}
		return state, reason, missing, true
	}
	notes := func(projectID string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM channel_messages
			WHERE owner_type = 'project' AND owner_id = $1 AND source = 'system'
		`, projectID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Healthy-only report: no ci_status row, no note, health recorded healthy.
	report(healthyOnly.Slug, &model.WebhookHookHealth{Active: true, Events: []string{"push", "check_run", "check_suite"}})
	if _, _, _, ok := ciRow(healthyOnly.ID); ok {
		t.Fatal("healthy report created a ci_status row without a push (backfill)")
	}
	if n := notes(healthyOnly.ID); n != 0 {
		t.Fatalf("healthy report posted %d notes", n)
	}

	// First unhealthy observation: missing events stored, ci_status unknown
	// carries the hook-health reason, one project note posted and the
	// transition logged once without any payload/secret.
	var logBuf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	unhealthy := &model.WebhookHookHealth{Active: true, Events: []string{"push"}}
	res := report(proj.Slug, unhealthy)
	slog.SetDefault(oldLogger)
	if res.HookHealth == nil || !res.HookHealth.Notify || res.HookHealth.ProjectID != proj.ID {
		t.Fatalf("first unhealthy report HookHealth = %+v", res.HookHealth)
	}
	if missing, notified := scanHealth(proj.ID); !slices.Equal(missing, []string{"check_run", "check_suite"}) || !notified {
		t.Fatalf("scan health after unhealthy = %v notified=%v", missing, notified)
	}
	state, reason, missing, ok := ciRow(proj.ID)
	if !ok || state != "unknown" || !strings.Contains(reason, "check_run, check_suite") ||
		!slices.Equal(missing, []string{"check_run", "check_suite"}) {
		t.Fatalf("ci_status after unhealthy = state %q reason %q missing %v ok=%v", state, reason, missing, ok)
	}
	if n := notes(proj.ID); n != 1 {
		t.Fatalf("project notes after first unhealthy = %d, want 1", n)
	}
	var noteContent string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM channel_messages
		WHERE owner_type = 'project' AND owner_id = $1 AND source = 'system'
	`, proj.ID).Scan(&noteContent); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(noteContent, "missing required events: check_run, check_suite") ||
		strings.Contains(noteContent, "SECRET") {
		t.Fatalf("project note = %q", noteContent)
	}
	logText := logBuf.String()
	if !strings.Contains(logText, "repository hook is missing required events") ||
		!strings.Contains(logText, "check_run") || !strings.Contains(logText, "check_suite") {
		t.Fatalf("missing hook-health log:\n%s", logText)
	}

	// Repeat the same unhealthy report: no second note, no duplicate
	// transition log, health state unchanged.
	logBuf.Reset()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	res = report(proj.Slug, unhealthy)
	slog.SetDefault(oldLogger)
	if res.HookHealth == nil || res.HookHealth.Notify || res.HookHealth.Changed {
		t.Fatalf("repeat unhealthy report HookHealth = %+v", res.HookHealth)
	}
	if n := notes(proj.ID); n != 1 {
		t.Fatalf("project notes after repeat unhealthy = %d, want 1", n)
	}
	if strings.Contains(logBuf.String(), "repository hook is missing required events") {
		t.Fatalf("repeat unhealthy logged transition again:\n%s", logBuf.String())
	}

	// Recovery: missing cleared, marker reset, reason falls back to no-push
	// and no extra note is posted.
	report(proj.Slug, &model.WebhookHookHealth{Active: true, Events: []string{"push", "check_run", "check_suite"}})
	if missing, notified := scanHealth(proj.ID); len(missing) != 0 || notified {
		t.Fatalf("scan health after recovery = %v notified=%v", missing, notified)
	}
	state, reason, missing, ok = ciRow(proj.ID)
	if !ok || state != "unknown" || !strings.Contains(reason, "no push to main") || len(missing) != 0 {
		t.Fatalf("ci_status after recovery = state %q reason %q missing %v ok=%v", state, reason, missing, ok)
	}
	if n := notes(proj.ID); n != 1 {
		t.Fatalf("project notes after recovery = %d, want 1", n)
	}

	// A later outage is a new episode: one more note, not repeating.
	report(proj.Slug, unhealthy)
	if n := notes(proj.ID); n != 2 {
		t.Fatalf("project notes after second outage = %d, want 2", n)
	}
	report(proj.Slug, unhealthy)
	if n := notes(proj.ID); n != 2 {
		t.Fatalf("project notes after repeated second outage = %d, want 2", n)
	}
}
