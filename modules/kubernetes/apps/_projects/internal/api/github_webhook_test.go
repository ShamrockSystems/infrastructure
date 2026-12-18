package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

const webhookTestSecret = "test-github-webhook-secret-0123456789abcdef"

type fakeGitHubStore struct {
	project    model.Project
	hasProject bool
	ticket     model.Ticket
	hasTicket  bool

	events   []events.Event
	seen     map[string]bool
	inserted []bool
	emitErr  error

	redeliveryRequested map[string]bool
	markerErr           error
	markerHits          int
	gotMarkerProjectID  string
	gotMarkerGUID       string

	findProjectErr error
	findTicketErr  error

	gotRepo    string
	gotPRURL   string
	gotBranch  string
	lookupHits int

	queueChecks      []string
	queueChecksErr   error
	gotQueueTicketID string
	queueCheckHits   int
}

func (f *fakeGitHubStore) FindGitHubProject(_ context.Context, repo string) (model.Project, bool, error) {
	f.gotRepo = repo
	if f.findProjectErr != nil {
		return model.Project{}, false, f.findProjectErr
	}
	return f.project, f.hasProject, nil
}

func (f *fakeGitHubStore) FindGitHubTicket(_ context.Context, projectID, prURL, branch string) (model.Ticket, bool, error) {
	f.lookupHits++
	f.gotPRURL, f.gotBranch = prURL, branch
	if f.findTicketErr != nil {
		return model.Ticket{}, false, f.findTicketErr
	}
	if f.hasTicket && projectID != f.project.ID {
		return model.Ticket{}, false, nil
	}
	return f.ticket, f.hasTicket, nil
}

func (f *fakeGitHubStore) WebhookDeliveryRedeliveryRequested(_ context.Context, projectID, guid string) (bool, error) {
	f.markerHits++
	f.gotMarkerProjectID, f.gotMarkerGUID = projectID, guid
	if f.markerErr != nil {
		return false, f.markerErr
	}
	return f.redeliveryRequested[guid], nil
}

func (f *fakeGitHubStore) QueueCheckFailures(_ context.Context, ticketID string, _ int) ([]string, error) {
	f.queueCheckHits++
	f.gotQueueTicketID = ticketID
	if f.queueChecksErr != nil {
		return nil, f.queueChecksErr
	}
	return append([]string(nil), f.queueChecks...), nil
}

func (f *fakeGitHubStore) EmitEventOnce(_ context.Context, ev events.Event) (events.Event, bool, error) {
	if f.emitErr != nil {
		return events.Event{}, false, f.emitErr
	}
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	if ev.DedupeKey != "" && f.seen[ev.DedupeKey] {
		f.inserted = append(f.inserted, false)
		return events.Event{}, false, nil
	}
	if ev.DedupeKey != "" {
		f.seen[ev.DedupeKey] = true
	}
	f.events = append(f.events, ev)
	f.inserted = append(f.inserted, true)
	return ev, true, nil
}

type fakeMerger struct {
	calls  []string
	closed bool
	err    error
}

func (f *fakeMerger) MarkMerged(_ context.Context, key, prURL string) (bool, error) {
	f.calls = append(f.calls, key+" "+prURL)
	if f.err != nil {
		return false, f.err
	}
	return f.closed, nil
}

type fakeQueueHandler struct {
	markCalls  []string
	clearCalls []string
	markErr    error
	clearErr   error
}

func (f *fakeQueueHandler) MarkQueueFailed(_ context.Context, key, prURL, repo string, prNumber int, reason string, checks []string) (bool, error) {
	f.markCalls = append(f.markCalls, key+" "+prURL+" "+repo+"#"+fmt.Sprint(prNumber)+" "+reason+" ["+strings.Join(checks, ",")+"]")
	if f.markErr != nil {
		return false, f.markErr
	}
	return true, nil
}

func (f *fakeQueueHandler) ClearQueueFailed(_ context.Context, key string) (bool, error) {
	f.clearCalls = append(f.clearCalls, key)
	if f.clearErr != nil {
		return false, f.clearErr
	}
	return true, nil
}

func webhookFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "github", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func signWebhook(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func newWebhookServer(secret string, st githubEventStore, merger githubTicketMerger) *UIServer {
	s := &UIServer{githubStore: st, githubMerger: merger}
	if secret != "" {
		s.ConfigureGitHubWebhook([]byte(secret), "GreenCappuccino")
	}
	return s
}

func postWebhook(t *testing.T, s *UIServer, event, delivery string, body []byte, sig string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if event != "" {
		req.Header.Set("X-GitHub-Event", event)
	}
	if delivery != "" {
		req.Header.Set("X-GitHub-Delivery", delivery)
	}
	if sig != "" {
		req.Header.Set("X-Hub-Signature-256", sig)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestGitHubWebhookUnconfigured(t *testing.T) {
	s := newWebhookServer("", &fakeGitHubStore{}, nil)
	body := webhookFixture(t, "ping.json")
	rec := postWebhook(t, s, "ping", "d-1", body, signWebhook(body, webhookTestSecret))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unconfigured status = %d %s, want 404", rec.Code, rec.Body.String())
	}
}

func TestGitHubWebhookSignatures(t *testing.T) {
	s := newWebhookServer(webhookTestSecret, &fakeGitHubStore{}, nil)
	body := webhookFixture(t, "ping.json")
	valid := signWebhook(body, webhookTestSecret)

	cases := []struct {
		name string
		sig  string
		want int
	}{
		{"missing", "", http.StatusUnauthorized},
		{"wrong prefix", "sha1=" + strings.TrimPrefix(valid, "sha256="), http.StatusUnauthorized},
		{"bad hex", "sha256=zzzz", http.StatusUnauthorized},
		{"short", "sha256=abcd", http.StatusUnauthorized},
		{"wrong secret", signWebhook(body, "not-the-secret"), http.StatusUnauthorized},
		{"valid", valid, http.StatusAccepted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postWebhook(t, s, "ping", "d-sig", body, tc.sig)
			if rec.Code != tc.want {
				t.Fatalf("status = %d %s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
		})
	}
}

func TestGitHubWebhookBodyCap(t *testing.T) {
	s := newWebhookServer(webhookTestSecret, &fakeGitHubStore{}, nil)
	body := bytes.Repeat([]byte("a"), MaxGitHubWebhookBody+1)
	rec := postWebhook(t, s, "push", "d-big", body, signWebhook(body, webhookTestSecret))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d %s, want 413", rec.Code, rec.Body.String())
	}
}

func TestGitHubWebhookPing(t *testing.T) {
	st := &fakeGitHubStore{hasProject: true}
	s := newWebhookServer(webhookTestSecret, st, nil)
	body := webhookFixture(t, "ping.json")
	rec := postWebhook(t, s, "ping", "d-ping", body, signWebhook(body, webhookTestSecret))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("ping status = %d %s, want 202", rec.Code, rec.Body.String())
	}
	if len(st.events) != 0 || st.lookupHits != 0 || st.markerHits != 0 {
		t.Fatalf("ping touched the store: events=%d lookups=%d markers=%d", len(st.events), st.lookupHits, st.markerHits)
	}
}

func TestGitHubWebhookRecordsClosedMergedAndMapsTicket(t *testing.T) {
	ticket := model.Ticket{ID: "ticket-1", ProjectID: "proj-1", Key: "INFRA-55"}
	st := &fakeGitHubStore{
		project:    model.Project{ID: "proj-1", Slug: "infrastructure"},
		hasProject: true,
		ticket:     ticket,
		hasTicket:  true,
	}
	merger := &fakeMerger{closed: true}
	s := newWebhookServer(webhookTestSecret, st, merger)
	body := webhookFixture(t, "pull_request_closed_merged.json")
	rec := postWebhook(t, s, "pull_request", "delivery-closed-1", body, signWebhook(body, webhookTestSecret))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d %s, want 202", rec.Code, rec.Body.String())
	}
	if st.gotRepo != "shamrocksystems/infrastructure" {
		t.Fatalf("repo lookup = %q", st.gotRepo)
	}
	const prURL = "https://github.com/ShamrockSystems/infrastructure/pull/135"
	if st.gotPRURL != prURL || st.gotBranch != "agent/infra-55" {
		t.Fatalf("ticket mapping args = pr %q branch %q", st.gotPRURL, st.gotBranch)
	}
	if len(st.events) != 1 {
		t.Fatalf("stored %d events, want 1", len(st.events))
	}
	ev := st.events[0]
	if ev.Type != events.TypeGithubPullRequestClosed || ev.Source != events.SourceGitHub ||
		ev.ProjectID != "proj-1" || ev.TicketID != "ticket-1" ||
		ev.Subject != "ShamrockSystems/infrastructure#135" ||
		ev.TrustTier != model.TrustOperator || ev.DedupeKey != "delivery-closed-1" {
		t.Fatalf("event envelope: %+v", ev)
	}
	data, ok := ev.Data.(events.PullRequestData)
	if !ok {
		t.Fatalf("event data type = %T", ev.Data)
	}
	if data.Number != 135 || !data.Merged || data.HeadSHA != "abc123headsha456" ||
		data.MergeSHA != "merge789mergedsha" || data.MergeCommitSHA != "merge789mergedsha" ||
		data.MergedAt != "2026-12-17T15:00:00Z" || data.Actor != "GreenCappuccino" ||
		data.Branch != "agent/infra-55" || data.Reconciled {
		t.Fatalf("event data: %+v", data)
	}
	encoded, _ := json.Marshal(ev.Data)
	if strings.Contains(string(encoded), "SECRET_") {
		t.Fatalf("raw payload marker in event data: %s", encoded)
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["merge_sha"] != "merge789mergedsha" || fields["merge_commit_sha"] != "merge789mergedsha" ||
		fields["merged_at"] != "2026-12-17T15:00:00Z" || fields["actor"] != "GreenCappuccino" {
		t.Fatalf("merged event data JSON = %s, want merge_sha, merge_commit_sha, merged_at and actor", encoded)
	}
	if len(merger.calls) != 1 || merger.calls[0] != "INFRA-55 "+prURL {
		t.Fatalf("MarkMerged calls = %v", merger.calls)
	}
	if st.markerHits != 1 || st.gotMarkerProjectID != "proj-1" || st.gotMarkerGUID != "delivery-closed-1" {
		t.Fatalf("marker lookup = hits %d project %q guid %q", st.markerHits, st.gotMarkerProjectID, st.gotMarkerGUID)
	}
}

func TestGitHubWebhookReplayDedupes(t *testing.T) {
	st := &fakeGitHubStore{
		project:    model.Project{ID: "proj-1", Slug: "infrastructure"},
		hasProject: true,
		ticket:     model.Ticket{ID: "ticket-1", ProjectID: "proj-1", Key: "INFRA-55"},
		hasTicket:  true,
	}
	merger := &fakeMerger{}
	s := newWebhookServer(webhookTestSecret, st, merger)
	body := webhookFixture(t, "pull_request_opened.json")
	sig := signWebhook(body, webhookTestSecret)
	for i := 0; i < 2; i++ {
		rec := postWebhook(t, s, "pull_request", "delivery-replay", body, sig)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("attempt %d status = %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if len(st.events) != 1 {
		t.Fatalf("replay stored %d events, want 1", len(st.events))
	}
	if len(st.inserted) != 2 || !st.inserted[0] || st.inserted[1] {
		t.Fatalf("inserted flags = %v, want [true false]", st.inserted)
	}
	if len(merger.calls) != 0 {
		t.Fatalf("non-merge event called MarkMerged: %v", merger.calls)
	}
}

// eventReconciledFlag marshals event data and reports the reconciled boolean
// and whether the JSON key is present at all (omitempty drops false).
func eventReconciledFlag(t *testing.T, data any) (value, present bool) {
	t.Helper()
	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	raw, ok := fields["reconciled"]
	if !ok {
		return false, false
	}
	v, ok := raw.(bool)
	if !ok {
		t.Fatalf("reconciled field = %T %v, want bool (%s)", raw, raw, encoded)
	}
	return v, true
}

func TestGitHubWebhookReconciledAcrossFixtures(t *testing.T) {
	const prURL = "https://github.com/ShamrockSystems/infrastructure/pull/135"
	cases := []struct {
		fixture string
		event   string
	}{
		{"pull_request_opened.json", "pull_request"},
		{"pull_request_closed_merged.json", "pull_request"},
		{"pull_request_closed_unmerged.json", "pull_request"},
		{"pull_request_reopened.json", "pull_request"},
		{"pull_request_synchronize.json", "pull_request"},
		{"pull_request_ready_for_review.json", "pull_request"},
		{"pull_request_enqueued.json", "pull_request"},
		{"pull_request_dequeued.json", "pull_request"},
		{"pull_request_auto_merge_enabled.json", "pull_request"},
		{"pull_request_auto_merge_disabled.json", "pull_request"},
		{"pull_request_review_submitted.json", "pull_request_review"},
		{"check_run_created.json", "check_run"},
		{"check_run_main_completed.json", "check_run"},
		{"check_run_completed.json", "check_run"},
		{"check_run_queue_failed.json", "check_run"},
		{"check_suite_requested.json", "check_suite"},
		{"check_suite_completed.json", "check_suite"},
		{"check_suite_queue_completed.json", "check_suite"},
		{"issue_comment_created.json", "issue_comment"},
		{"push.json", "push"},
	}
	for _, tc := range cases {
		for _, marked := range []bool{false, true} {
			name := tc.fixture + "/normal"
			if marked {
				name = tc.fixture + "/redelivered"
			}
			t.Run(name, func(t *testing.T) {
				delivery := "delivery-fixture-" + tc.fixture
				st := &fakeGitHubStore{
					project:    model.Project{ID: "proj-1", Slug: "infrastructure"},
					hasProject: true,
					ticket:     model.Ticket{ID: "ticket-1", ProjectID: "proj-1", Key: "INFRA-55"},
					hasTicket:  true,
				}
				if marked {
					st.redeliveryRequested = map[string]bool{delivery: true}
				}
				merger := &fakeMerger{}
				s := newWebhookServer(webhookTestSecret, st, merger)
				body := webhookFixture(t, tc.fixture)
				rec := postWebhook(t, s, tc.event, delivery, body, signWebhook(body, webhookTestSecret))
				if rec.Code != http.StatusAccepted {
					t.Fatalf("status = %d %s, want 202", rec.Code, rec.Body.String())
				}
				if len(st.events) != 1 {
					t.Fatalf("stored %d events, want 1", len(st.events))
				}
				if st.markerHits != 1 || st.gotMarkerProjectID != "proj-1" || st.gotMarkerGUID != delivery {
					t.Fatalf("marker lookup = hits %d project %q guid %q", st.markerHits, st.gotMarkerProjectID, st.gotMarkerGUID)
				}
				got, present := eventReconciledFlag(t, st.events[0].Data)
				if marked {
					if !present || !got {
						t.Fatalf("redelivered data reconciled = %v (present %v), want present true", got, present)
					}
				} else if present {
					t.Fatalf("normal delivery has reconciled flag = %v", got)
				}
				if tc.fixture == "pull_request_closed_merged.json" {
					encoded, err := json.Marshal(st.events[0].Data)
					if err != nil {
						t.Fatal(err)
					}
					var fields map[string]any
					if err := json.Unmarshal(encoded, &fields); err != nil {
						t.Fatal(err)
					}
					if fields["merge_sha"] != "merge789mergedsha" || fields["merge_commit_sha"] != "merge789mergedsha" ||
						fields["merged_at"] != "2026-12-17T15:00:00Z" || fields["actor"] != "GreenCappuccino" {
						t.Fatalf("merged provenance = %s, want merge_sha, merge_commit_sha, merged_at and actor", encoded)
					}
				}
				wantMergedCalls := 0
				if tc.fixture == "pull_request_closed_merged.json" {
					wantMergedCalls = 1
				}
				if len(merger.calls) != wantMergedCalls {
					t.Fatalf("MarkMerged calls = %v, want %d", merger.calls, wantMergedCalls)
				}
				if wantMergedCalls == 1 && merger.calls[0] != "INFRA-55 "+prURL {
					t.Fatalf("MarkMerged call = %q", merger.calls[0])
				}
			})
		}
	}
}

func TestGitHubWebhookReconciledReplayInsertsOnce(t *testing.T) {
	const (
		delivery = "delivery-reconciled-replay"
		prURL    = "https://github.com/ShamrockSystems/infrastructure/pull/135"
	)
	st := &fakeGitHubStore{
		project:             model.Project{ID: "proj-1", Slug: "infrastructure"},
		hasProject:          true,
		ticket:              model.Ticket{ID: "ticket-1", ProjectID: "proj-1", Key: "INFRA-55"},
		hasTicket:           true,
		redeliveryRequested: map[string]bool{delivery: true},
	}
	merger := &fakeMerger{closed: true}
	s := newWebhookServer(webhookTestSecret, st, merger)
	body := webhookFixture(t, "pull_request_closed_merged.json")
	sig := signWebhook(body, webhookTestSecret)
	for i := 0; i < 2; i++ {
		rec := postWebhook(t, s, "pull_request", delivery, body, sig)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("attempt %d status = %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if len(st.events) != 1 {
		t.Fatalf("replay stored %d events, want 1", len(st.events))
	}
	if len(st.inserted) != 2 || !st.inserted[0] || st.inserted[1] {
		t.Fatalf("inserted flags = %v, want [true false]", st.inserted)
	}
	ev := st.events[0]
	if ev.Type != events.TypeGithubPullRequestClosed || ev.DedupeKey != delivery {
		t.Fatalf("stored event = %+v", ev)
	}
	data, ok := ev.Data.(events.PullRequestData)
	if !ok {
		t.Fatalf("event data type = %T", ev.Data)
	}
	if !data.Merged || data.MergeSHA != "merge789mergedsha" || data.Actor != "GreenCappuccino" ||
		!data.Reconciled || data.Number != 135 {
		t.Fatalf("stored merged reconciled data = %+v", data)
	}
	if st.markerHits != 2 || st.gotMarkerProjectID != "proj-1" || st.gotMarkerGUID != delivery {
		t.Fatalf("marker lookups = %d project %q guid %q, want 2 for delivery", st.markerHits, st.gotMarkerProjectID, st.gotMarkerGUID)
	}
	// A merged pull_request.closed still drives MarkMerged on the replay;
	// MarkMerged itself is idempotent, so the second call is expected too.
	if len(merger.calls) != 2 || merger.calls[0] != "INFRA-55 "+prURL || merger.calls[1] != "INFRA-55 "+prURL {
		t.Fatalf("MarkMerged calls = %v, want 2 for %s", merger.calls, prURL)
	}
}

func TestGitHubWebhookReplayKeepsFirstWriteWhenMarkerAppearsLater(t *testing.T) {
	const delivery = "delivery-first-write"
	st := &fakeGitHubStore{
		project:    model.Project{ID: "proj-1", Slug: "infrastructure"},
		hasProject: true,
		ticket:     model.Ticket{ID: "ticket-1", ProjectID: "proj-1", Key: "INFRA-55"},
		hasTicket:  true,
	}
	merger := &fakeMerger{}
	s := newWebhookServer(webhookTestSecret, st, merger)
	body := webhookFixture(t, "pull_request_closed_merged.json")
	sig := signWebhook(body, webhookTestSecret)
	rec := postWebhook(t, s, "pull_request", delivery, body, sig)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("original status = %d %s", rec.Code, rec.Body.String())
	}
	if got, present := eventReconciledFlag(t, st.events[0].Data); present || got {
		t.Fatalf("original data reconciled = %v (present %v), want absent", got, present)
	}
	// The reconciler later marks the delivery; a replay is deduped by GUID and
	// the already-recorded event stays reconciled=false (first-write-wins).
	st.redeliveryRequested = map[string]bool{delivery: true}
	rec = postWebhook(t, s, "pull_request", delivery, body, sig)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("replay status = %d %s", rec.Code, rec.Body.String())
	}
	if len(st.events) != 1 || len(st.inserted) != 2 || !st.inserted[0] || st.inserted[1] {
		t.Fatalf("stored=%d inserted=%v, want one event with [true false]", len(st.events), st.inserted)
	}
	if got, present := eventReconciledFlag(t, st.events[0].Data); present || got {
		t.Fatalf("existing event changed reconciled = %v (present %v), want absent", got, present)
	}
	if len(merger.calls) != 2 {
		t.Fatalf("MarkMerged calls = %v, want 2", merger.calls)
	}
}

func TestGitHubWebhookRecoveryMarkerLookupErrorContinues(t *testing.T) {
	old := slog.Default()
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	st := &fakeGitHubStore{
		project:    model.Project{ID: "proj-1", Slug: "infrastructure"},
		hasProject: true,
		ticket:     model.Ticket{ID: "ticket-1", ProjectID: "proj-1", Key: "INFRA-55"},
		hasTicket:  true,
		markerErr:  errors.New("recovery store unavailable"),
	}
	s := newWebhookServer(webhookTestSecret, st, &fakeMerger{})
	body := webhookFixture(t, "issue_comment_created.json")
	rec := postWebhook(t, s, "issue_comment", "delivery-marker-error", body, signWebhook(body, webhookTestSecret))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d %s, want 202 despite marker lookup error", rec.Code, rec.Body.String())
	}
	if st.markerHits != 1 {
		t.Fatalf("marker lookups = %d, want 1", st.markerHits)
	}
	if len(st.events) != 1 {
		t.Fatalf("stored %d events, want 1", len(st.events))
	}
	if got, present := eventReconciledFlag(t, st.events[0].Data); present || got {
		t.Fatalf("data reconciled = %v (present %v), want absent after lookup error", got, present)
	}
	logs := buf.String()
	if !strings.Contains(logs, `"level":"WARN"`) || !strings.Contains(logs, "recovery marker lookup failed") {
		t.Fatalf("marker lookup error was not logged as a warning: %s", logs)
	}
	if strings.Contains(logs, webhookTestSecret) || strings.Contains(logs, "SECRET_COMMENT_MARKER") {
		t.Fatalf("secret or raw payload appeared in logs: %s", logs)
	}
}

func TestGitHubWebhookClosesOnlyMergedClosed(t *testing.T) {
	st := &fakeGitHubStore{
		project:    model.Project{ID: "proj-1", Slug: "infrastructure"},
		hasProject: true,
		ticket:     model.Ticket{ID: "ticket-1", ProjectID: "proj-1", Key: "INFRA-55"},
		hasTicket:  true,
	}
	merger := &fakeMerger{}
	s := newWebhookServer(webhookTestSecret, st, merger)
	for i, tc := range []struct {
		fixture  string
		delivery string
		merged   bool
	}{
		{"pull_request_opened.json", "d-open", false},
		{"pull_request_closed_unmerged.json", "d-closed-no", false},
		{"pull_request_closed_merged.json", "d-closed-yes", true},
	} {
		body := webhookFixture(t, tc.fixture)
		rec := postWebhook(t, s, "pull_request", tc.delivery, body, signWebhook(body, webhookTestSecret))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s status = %d %s", tc.fixture, rec.Code, rec.Body.String())
		}
		data := st.events[len(st.events)-1].Data.(events.PullRequestData)
		if data.Merged != tc.merged {
			t.Fatalf("%s merged = %v, want %v", tc.fixture, data.Merged, tc.merged)
		}
		wantCalls := 0
		if tc.merged {
			wantCalls = 1
		}
		if len(merger.calls) != wantCalls {
			t.Fatalf("after %s (step %d) merger calls = %v, want %d", tc.fixture, i, merger.calls, wantCalls)
		}
	}
}

func TestGitHubWebhookIgnoresUnknownRepositoryAndUnsupported(t *testing.T) {
	st := &fakeGitHubStore{hasProject: false}
	s := newWebhookServer(webhookTestSecret, st, nil)
	body := webhookFixture(t, "pull_request_opened.json")
	rec := postWebhook(t, s, "pull_request", "d-unknown", body, signWebhook(body, webhookTestSecret))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("unknown repo status = %d %s, want 202", rec.Code, rec.Body.String())
	}
	if len(st.events) != 0 {
		t.Fatalf("unknown repo stored %d events", len(st.events))
	}
	payload := []byte(`{"action":"labeled"}`)
	rec = postWebhook(t, s, "pull_request", "d-labeled", payload, signWebhook(payload, webhookTestSecret))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("unsupported action status = %d %s, want 202", rec.Code, rec.Body.String())
	}
	if len(st.events) != 0 {
		t.Fatalf("unsupported action stored event")
	}
	if st.markerHits != 0 {
		t.Fatalf("ignored events looked up recovery marker %d time(s)", st.markerHits)
	}
}

func TestGitHubWebhookHandlesAllEventTypes(t *testing.T) {
	prURL := "https://github.com/ShamrockSystems/infrastructure/pull/135"
	cases := []struct {
		fixture     string
		event       string
		wantType    string
		wantData    any
		wantNoPRURL bool
	}{
		{"pull_request_opened.json", "pull_request", events.TypeGithubPullRequestOpened, events.PullRequestData{}, false},
		{"pull_request_enqueued.json", "pull_request", events.TypeGithubPullRequestEnqueued, events.PullRequestData{}, false},
		{"pull_request_dequeued.json", "pull_request", events.TypeGithubPullRequestDequeued, events.PullRequestData{}, false},
		{"pull_request_auto_merge_enabled.json", "pull_request", events.TypeGithubPullRequestAutoMergeEnabled, events.PullRequestData{}, false},
		{"pull_request_auto_merge_disabled.json", "pull_request", events.TypeGithubPullRequestAutoMergeDisabled, events.PullRequestData{}, false},
		{"pull_request_review_submitted.json", "pull_request_review", events.TypeGithubPullRequestReviewSubmitted, events.PullRequestReviewData{}, false},
		{"check_run_created.json", "check_run", events.TypeGithubCheckRunCreated, events.CheckData{}, true},
		{"check_run_main_completed.json", "check_run", events.TypeGithubCheckRunCompleted, events.CheckData{}, true},
		{"check_run_completed.json", "check_run", events.TypeGithubCheckRunCompleted, events.CheckData{}, false},
		{"check_run_queue_failed.json", "check_run", events.TypeGithubCheckRunCompleted, events.CheckData{}, false},
		{"check_suite_requested.json", "check_suite", events.TypeGithubCheckSuiteRequested, events.CheckData{}, true},
		{"check_suite_completed.json", "check_suite", events.TypeGithubCheckSuiteCompleted, events.CheckData{}, false},
		{"check_suite_queue_completed.json", "check_suite", events.TypeGithubCheckSuiteCompleted, events.CheckData{}, false},
		{"issue_comment_created.json", "issue_comment", events.TypeGithubIssueCommentCreated, events.IssueCommentData{}, false},
		{"push.json", "push", events.TypeGithubPush, events.PushData{}, false},
	}
	for i, tc := range cases {
		st := &fakeGitHubStore{
			project:    model.Project{ID: "proj-1", Slug: "infrastructure"},
			hasProject: true,
			ticket:     model.Ticket{ID: "ticket-1", ProjectID: "proj-1", Key: "INFRA-55"},
			hasTicket:  true,
		}
		s := newWebhookServer(webhookTestSecret, st, &fakeMerger{})
		body := webhookFixture(t, tc.fixture)
		rec := postWebhook(t, s, tc.event, "delivery-all-"+tc.event, body, signWebhook(body, webhookTestSecret))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s status = %d %s", tc.fixture, rec.Code, rec.Body.String())
		}
		if len(st.events) != 1 || st.events[0].Type != tc.wantType {
			t.Fatalf("%s events = %+v", tc.fixture, st.events)
		}
		if got := st.events[0].Data; got == nil || reflect.TypeOf(got) != reflect.TypeOf(tc.wantData) {
			t.Fatalf("%s data type = %T, want %T", tc.fixture, got, tc.wantData)
		}
		if _, ok := st.events[0].Data.(events.PushData); ok {
			if st.gotPRURL != "" {
				t.Fatalf("%s push mapped by pr_url %q", tc.fixture, st.gotPRURL)
			}
		} else if tc.wantNoPRURL {
			if st.gotPRURL != "" {
				t.Fatalf("%s main check mapped by pr_url %q, want none", tc.fixture, st.gotPRURL)
			}
		} else if st.gotPRURL != prURL {
			t.Fatalf("%s ticket mapping pr_url = %q, want %q", tc.fixture, st.gotPRURL, prURL)
		}
		encoded, err := json.Marshal(st.events[0].Data)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "SECRET_") {
			t.Fatalf("%s raw payload marker in event data: %s", tc.fixture, encoded)
		}
		for _, marker := range []string{"SECRET_CHECK_MARKER", "SECRET_CHECK_SUMMARY_MARKER", "SECRET_CHECK_TEXT_MARKER"} {
			if strings.Contains(string(encoded), marker) {
				t.Fatalf("%s check output sentinel %s leaked: %s", tc.fixture, marker, encoded)
			}
		}
		for _, field := range []string{`"output"`, `"text"`, `"summary"`, `"title"`} {
			if strings.Contains(string(encoded), field) {
				t.Fatalf("%s raw output field %s in event data: %s", tc.fixture, field, encoded)
			}
		}
		_ = i
	}
}

func TestGitHubWebhookQueueDequeueFailureAndReplay(t *testing.T) {
	const prURL = "https://github.com/ShamrockSystems/infrastructure/pull/135"
	st := &fakeGitHubStore{
		project:     model.Project{ID: "proj-1", Slug: "infrastructure"},
		hasProject:  true,
		ticket:      model.Ticket{ID: "ticket-1", ProjectID: "proj-1", Key: "INFRA-55", PRURL: prURL},
		hasTicket:   true,
		queueChecks: []string{"nixbot/nix-build", "nixbot/nix-eval"},
	}
	qh := &fakeQueueHandler{}
	s := newWebhookServer(webhookTestSecret, st, &fakeMerger{})
	s.githubQueue = qh
	body := webhookFixture(t, "pull_request_dequeued.json")
	sig := signWebhook(body, webhookTestSecret)
	for attempt := 0; attempt < 2; attempt++ {
		rec := postWebhook(t, s, "pull_request", "delivery-dequeued-1", body, sig)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("attempt %d status = %d %s", attempt, rec.Code, rec.Body.String())
		}
	}
	if len(st.events) != 1 {
		t.Fatalf("replay stored %d events, want 1", len(st.events))
	}
	if len(st.inserted) != 2 || !st.inserted[0] || st.inserted[1] {
		t.Fatalf("inserted flags = %v, want [true false]", st.inserted)
	}
	ev := st.events[0]
	if ev.Type != events.TypeGithubPullRequestDequeued || ev.TicketID != "ticket-1" {
		t.Fatalf("dequeued event = %+v", ev)
	}
	data := ev.Data.(events.PullRequestData)
	if data.Reason != "CI_FAILURE" || data.Number != 135 {
		t.Fatalf("dequeued data = %+v", data)
	}
	if st.gotQueueTicketID != "ticket-1" || st.queueCheckHits != 1 {
		t.Fatalf("queue check lookup = ticket %q hits %d, want ticket-1 once", st.gotQueueTicketID, st.queueCheckHits)
	}
	if len(qh.markCalls) != 1 || qh.markCalls[0] != "INFRA-55 "+prURL+" ShamrockSystems/infrastructure#135 CI_FAILURE [nixbot/nix-build,nixbot/nix-eval]" {
		t.Fatalf("MarkQueueFailed calls = %v", qh.markCalls)
	}
	if len(qh.clearCalls) != 0 {
		t.Fatalf("dequeue failure cleared label: %v", qh.clearCalls)
	}
}

func TestGitHubWebhookQueueDequeueMergedReasonsIgnored(t *testing.T) {
	for _, reason := range []string{"MERGED", "ALREADY_MERGED", "already_merged"} {
		t.Run(reason, func(t *testing.T) {
			st := &fakeGitHubStore{
				project:    model.Project{ID: "proj-1", Slug: "infrastructure"},
				hasProject: true,
				ticket:     model.Ticket{ID: "ticket-1", ProjectID: "proj-1", Key: "INFRA-55"},
				hasTicket:  true,
			}
			qh := &fakeQueueHandler{}
			s := newWebhookServer(webhookTestSecret, st, &fakeMerger{})
			s.githubQueue = qh
			body := bytes.Replace(webhookFixture(t, "pull_request_dequeued.json"), []byte(`"CI_FAILURE"`), []byte(`"`+reason+`"`), 1)
			rec := postWebhook(t, s, "pull_request", "delivery-merged-"+reason, body, signWebhook(body, webhookTestSecret))
			if rec.Code != http.StatusAccepted {
				t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
			}
			if len(qh.markCalls) != 0 || len(qh.clearCalls) != 0 || st.queueCheckHits != 0 {
				t.Fatalf("merged dequeue side effects: mark=%v clear=%v checks=%d", qh.markCalls, qh.clearCalls, st.queueCheckHits)
			}
			if len(st.events) != 1 || st.events[0].Data.(events.PullRequestData).Reason != reason {
				t.Fatalf("stored events = %+v", st.events)
			}
		})
	}
}

func TestGitHubWebhookQueueClearEvents(t *testing.T) {
	const prURL = "https://github.com/ShamrockSystems/infrastructure/pull/135"
	st := &fakeGitHubStore{
		project:    model.Project{ID: "proj-1", Slug: "infrastructure"},
		hasProject: true,
		ticket:     model.Ticket{ID: "ticket-1", ProjectID: "proj-1", Key: "INFRA-55", PRURL: prURL},
		hasTicket:  true,
	}
	qh := &fakeQueueHandler{}
	merger := &fakeMerger{closed: true}
	s := newWebhookServer(webhookTestSecret, st, merger)
	s.githubQueue = qh
	cases := []struct {
		fixture  string
		delivery string
	}{
		{"pull_request_synchronize.json", "d-clear-sync"},
		{"pull_request_enqueued.json", "d-clear-enqueued"},
		{"pull_request_closed_merged.json", "d-clear-merged"},
	}
	for _, tc := range cases {
		body := webhookFixture(t, tc.fixture)
		sig := signWebhook(body, webhookTestSecret)
		for attempt := 0; attempt < 2; attempt++ {
			rec := postWebhook(t, s, "pull_request", tc.delivery, body, sig)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("%s attempt %d status = %d %s", tc.fixture, attempt, rec.Code, rec.Body.String())
			}
		}
	}
	if len(qh.clearCalls) != 3 {
		t.Fatalf("clear calls = %v, want one per clear event and none on replays", qh.clearCalls)
	}
	for _, key := range qh.clearCalls {
		if key != "INFRA-55" {
			t.Fatalf("clear call key = %q", key)
		}
	}
	if len(qh.markCalls) != 0 {
		t.Fatalf("clear events marked queue-failed: %v", qh.markCalls)
	}
	if len(merger.calls) != 2 {
		t.Fatalf("MarkMerged calls = %v, want original + replay", merger.calls)
	}
}

func TestGitHubWebhookQueueFailureCheckLookupErrorStillMarks(t *testing.T) {
	st := &fakeGitHubStore{
		project:        model.Project{ID: "proj-1", Slug: "infrastructure"},
		hasProject:     true,
		ticket:         model.Ticket{ID: "ticket-1", ProjectID: "proj-1", Key: "INFRA-55"},
		hasTicket:      true,
		queueChecksErr: errors.New("event query failed"),
	}
	qh := &fakeQueueHandler{}
	s := newWebhookServer(webhookTestSecret, st, &fakeMerger{})
	s.githubQueue = qh
	body := webhookFixture(t, "pull_request_dequeued.json")
	rec := postWebhook(t, s, "pull_request", "d-queue-check-err", body, signWebhook(body, webhookTestSecret))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	if len(qh.markCalls) != 1 || !strings.HasSuffix(qh.markCalls[0], "CI_FAILURE []") {
		t.Fatalf("MarkQueueFailed calls = %v, want nil checks after lookup error", qh.markCalls)
	}
}

func TestQueueDequeueMergedReasons(t *testing.T) {
	for _, reason := range []string{"MERGED", "merged", "ALREADY_MERGED", " already_merged "} {
		if !queueDequeueMerged(reason) {
			t.Errorf("queueDequeueMerged(%q) = false, want true", reason)
		}
	}
	for _, reason := range []string{"", "CI_FAILURE", "CI_TIMEOUT", "MERGE_CONFLICT", "MANUAL", "QUEUE_CLEARED"} {
		if queueDequeueMerged(reason) {
			t.Errorf("queueDequeueMerged(%q) = true, want false", reason)
		}
	}
}

func TestGitHubWebhookInvalidJSONAndUnknownEvent(t *testing.T) {
	st := &fakeGitHubStore{}
	s := newWebhookServer(webhookTestSecret, st, nil)
	bad := []byte(`{"action":`)
	rec := postWebhook(t, s, "pull_request", "d-bad", bad, signWebhook(bad, webhookTestSecret))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed JSON status = %d %s, want 400", rec.Code, rec.Body.String())
	}
	unknown := []byte(`{"whatever":true}`)
	rec = postWebhook(t, s, "installation", "d-unknown-event", unknown, signWebhook(unknown, webhookTestSecret))
	if rec.Code != http.StatusAccepted || len(st.events) != 0 {
		t.Fatalf("unknown event status = %d events=%d", rec.Code, len(st.events))
	}
}

func TestGitHubWebhookNeverLogsSecretOrPayload(t *testing.T) {
	old := slog.Default()
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	st := &fakeGitHubStore{
		project:    model.Project{ID: "proj-1", Slug: "infrastructure"},
		hasProject: true,
		ticket:     model.Ticket{ID: "ticket-1", ProjectID: "proj-1", Key: "INFRA-55"},
		hasTicket:  true,
	}
	s := newWebhookServer(webhookTestSecret, st, &fakeMerger{})
	body := webhookFixture(t, "issue_comment_created.json")
	rec := postWebhook(t, s, "issue_comment", "d-log", body, signWebhook(body, webhookTestSecret))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("valid status = %d %s", rec.Code, rec.Body.String())
	}
	// A bad signature path logs too, and must not echo the header or body.
	badRec := postWebhook(t, s, "issue_comment", "d-log-bad", body, "sha256="+strings.Repeat("0", 64))
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature status = %d", badRec.Code)
	}
	// Malformed body containing the secret itself must not be logged.
	secretBody := []byte(`{"action":"created","secret":"` + webhookTestSecret + `"`)
	rec = postWebhook(t, s, "issue_comment", "d-log-malformed", secretBody, signWebhook(secretBody, webhookTestSecret))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed status = %d", rec.Code)
	}

	logs := buf.String()
	if strings.Contains(logs, webhookTestSecret) {
		t.Fatalf("webhook secret appeared in logs: %s", logs)
	}
	if strings.Contains(logs, "SECRET_COMMENT_MARKER") || strings.Contains(logs, "SECRET_TITLE_MARKER") {
		t.Fatalf("raw payload text appeared in logs: %s", logs)
	}
}

func TestLoadWebhookSecret(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret")
	if err := os.WriteFile(path, []byte("abc123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadWebhookSecret(path)
	if err != nil || string(got) != "abc123" {
		t.Fatalf("LoadWebhookSecret = %q err=%v", got, err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadWebhookSecret(empty); err != nil || len(got) != 0 {
		t.Fatalf("empty secret = %q err=%v", got, err)
	}
	if _, err := LoadWebhookSecret(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing secret err = %v", err)
	}
	if got, err := LoadWebhookSecret(""); err != nil || got != nil {
		t.Fatalf("empty path = %q err=%v", got, err)
	}
}
