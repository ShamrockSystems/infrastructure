package runner

// Failed GitHub webhook delivery recovery (INFRA-93-C): fixture parsing,
// exact hook URL selection (with decoy/ambiguous hooks and a secret
// sentinel that must never surface), client-side GUID grouping/selection,
// and full runner cycles with fake ghFn/apiPostFn covering discovery,
// caching/rediscovery, 202 accepted, 404/422 abandonment, rate-limit/gh
// error cycle stops, no GitHub calls when targets fail, and structured logs
// without secrets.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/model"
)

const (
	testWebhookURL      = "https://project.shamrock.systems/webhooks/github"
	hookSecretSentinel  = "HOOK_SECRET_SENTINEL"
	delivSecretSentinel = "DELIVERY_SECRET_SENTINEL"
)

func readRunnerFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return raw
}

func captureRunnerLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	old := slog.Default()
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func assertNoSecrets(t *testing.T, label, text string) {
	t.Helper()
	for _, sentinel := range []string{hookSecretSentinel, delivSecretSentinel, "sha256=DELIVERY_SECRET", "DO_NOT_LEAK"} {
		if strings.Contains(text, sentinel) {
			t.Fatalf("%s leaked secret sentinel %q:\n%s", label, sentinel, text)
		}
	}
}

func fillAPIResponse(dst any, v any) error {
	if dst == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

func TestParseGHHooksFixture(t *testing.T) {
	hooks, err := parseGHHooks(readRunnerFixture(t, "gh-hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 3 {
		t.Fatalf("parsed %d hooks, want 3", len(hooks))
	}
	byID := map[int64]ghHook{}
	for _, h := range hooks {
		byID[h.ID] = h
	}
	real, ok := byID[4242]
	if !ok {
		t.Fatal("hook 4242 missing")
	}
	if !real.Active ||
		real.Config.URL != "https://Project.Shamrock.Systems/webhooks/github/" ||
		!slices.Equal(real.Events, []string{"push", "pull_request", "check_run", "issue_comment"}) {
		t.Fatalf("hook 4242 decoded as %+v", real)
	}
	if decoy := byID[1111]; !decoy.Active || decoy.Config.URL != "https://project.shamrock.systems/webhooks/github-decoy" {
		t.Fatalf("decoy hook decoded as %+v", decoy)
	}
	if inactive := byID[4243]; inactive.Active {
		t.Fatalf("inactive hook decoded as %+v", inactive)
	}
	// The minimal struct deliberately omits config.secret: formatting or
	// forwarding a parsed hook must not expose the fixture secret sentinel.
	rendered, _ := json.Marshal(hooks)
	assertNoSecrets(t, "parsed hooks", string(rendered))

	if _, err := parseGHHooks([]byte("not json")); err == nil || !strings.Contains(err.Error(), "gh api hooks") {
		t.Fatalf("bad hooks JSON error = %v", err)
	}

	// A single cached-hook response also omits config.secret from the type.
	single := []byte(`{"id":7,"active":true,"events":["push"],"config":{"url":"https://project.shamrock.systems/webhooks/github","secret":"` + hookSecretSentinel + `"}}`)
	hook, err := parseGHHook(single)
	if err != nil || hook.ID != 7 || !hook.Active || !slices.Equal(hook.Events, []string{"push"}) {
		t.Fatalf("parseGHHook = %+v, err=%v", hook, err)
	}
	rendered, _ = json.Marshal(hook)
	assertNoSecrets(t, "parsed single hook", string(rendered))
	if _, err := parseGHHook(nil); err == nil || !strings.Contains(err.Error(), "gh api hook") {
		t.Fatalf("empty hook error = %v", err)
	}

	// `gh api --paginate` without --slurp emits concatenated arrays.
	multi := []byte(`[{"id":1,"active":true,"config":{"url":"https://a.example/h"}}]` + "\n" +
		`[{"id":2,"active":true,"config":{"url":"https://b.example/h"}}]`)
	hooks, err = parseGHHooks(multi)
	if err != nil || len(hooks) != 2 || hooks[0].ID != 1 || hooks[1].ID != 2 {
		t.Fatalf("concatenated hooks = %+v, err=%v", hooks, err)
	}
}

func TestSelectWebhookHook(t *testing.T) {
	hooks, err := parseGHHooks(readRunnerFixture(t, "gh-hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	hook, matches, ok := selectWebhookHook(hooks, testWebhookURL)
	if !ok || hook.ID != 4242 || matches != 2 {
		t.Fatalf("select fixture = hook %+v matches=%d ok=%v, want active 4242 among 2 URL matches", hook, matches, ok)
	}
	hook, matches, ok = selectWebhookHook(hooks, "https://project.shamrock.systems/webhooks/github-decoy")
	if !ok || hook.ID != 1111 || matches != 1 {
		t.Fatalf("select decoy = hook %+v matches=%d ok=%v", hook, matches, ok)
	}
	if _, matches, ok := selectWebhookHook(hooks, "https://project.shamrock.systems/webhooks/other"); ok || matches != 0 {
		t.Fatalf("select non-match = matches=%d ok=%v", matches, ok)
	}

	// Two active matches are ambiguous and skipped; the URL prefix decoy
	// does not count as a match.
	hookFor := func(id int64, active bool, rawURL string) ghHook {
		h := ghHook{ID: id, Active: active}
		h.Config.URL = rawURL
		return h
	}
	ambiguous := []ghHook{
		hookFor(1, true, testWebhookURL),
		hookFor(2, true, testWebhookURL+"/"),
		hookFor(3, true, testWebhookURL+"-decoy"),
	}
	if _, matches, ok := selectWebhookHook(ambiguous, testWebhookURL); ok || matches != 2 {
		t.Fatalf("ambiguous select = matches=%d ok=%v, want false/2", matches, ok)
	}
}

func TestParseGHDeliveriesFixtureAndSelection(t *testing.T) {
	deliveries, err := parseGHDeliveries(readRunnerFixture(t, "gh-deliveries.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 9 {
		t.Fatalf("parsed %d deliveries, want 9 across 2 pages", len(deliveries))
	}
	byID := map[int64]ghDelivery{}
	for _, d := range deliveries {
		byID[d.ID] = d
	}
	timeout, ok := byID[1005]
	if !ok {
		t.Fatal("timeout delivery 1005 missing")
	}
	if timeout.GUID != "guid-timeout" || timeout.Status != "Timeout" || timeout.StatusCode != 0 ||
		timeout.Event != "check_run" || timeout.Action != "completed" || timeout.Redelivery {
		t.Fatalf("timeout delivery decoded as %+v", timeout)
	}
	if recovered := byID[1002]; recovered.GUID != "guid-recovered" || recovered.Status != "OK" ||
		recovered.StatusCode != 202 || !recovered.Redelivery {
		t.Fatalf("recovered delivery decoded as %+v", recovered)
	}
	rendered, _ := json.Marshal(deliveries)
	assertNoSecrets(t, "parsed deliveries", string(rendered))

	if _, err := parseGHDeliveries([]byte("[not json")); err == nil || !strings.Contains(err.Error(), "gh api deliveries") {
		t.Fatalf("bad deliveries JSON error = %v", err)
	}

	notBefore := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	obs := selectWebhookDeliveries(deliveries, notBefore)
	if len(obs) != 5 {
		t.Fatalf("selected %d observations, want 5: %+v", len(obs), obs)
	}
	byGUID := map[string]model.WebhookDeliveryObservation{}
	for _, o := range obs {
		byGUID[o.GUID] = o
	}
	if _, ok := byGUID["guid-old-failed"]; ok {
		t.Fatal("delivery older than not_before selected")
	}
	if got := byGUID["guid-cross-page"]; got.DeliveryID != 1011 || got.Status != "OK" || got.StatusCode != 202 || !got.Redelivery {
		t.Fatalf("cross-page recovered group = %+v, want OK id 1011", got)
	}
	if got := byGUID["guid-recovered"]; got.DeliveryID != 1002 || got.Status != "OK" {
		t.Fatalf("recovered group = %+v, want latest OK id 1002", got)
	}
	if got := byGUID["guid-duplicate"]; got.DeliveryID != 1004 || got.Status != "Error" || got.StatusCode != 502 {
		t.Fatalf("duplicate GUID group = %+v, want latest failed id 1004/502", got)
	}
	if got := byGUID["guid-timeout"]; got.DeliveryID != 1005 || got.Status != "Timeout" || got.StatusCode != 0 ||
		got.Event != "check_run" || got.Action != "completed" {
		t.Fatalf("timeout group = %+v", got)
	}
	if got := byGUID["guid-page2-error"]; got.DeliveryID != 1012 || got.Status != "Error" || got.StatusCode != 503 {
		t.Fatalf("page2 failed group = %+v", got)
	}
	// Observations themselves carry only delivery metadata, never payloads
	// or headers from the fixture.
	obsJSON, _ := json.Marshal(obs)
	assertNoSecrets(t, "selected observations", string(obsJSON))

	all := selectWebhookDeliveries(deliveries, time.Time{})
	if len(all) != 6 {
		t.Fatalf("selection without not_before has %d groups, want 6", len(all))
	}
}

func TestParseGHIncludeStatusAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		rawWant int
		err     error
		errWant int
	}{
		{"accepted", "HTTP/2.0 202 Accepted\r\ncontent-type: application/json\r\n\r\n{}", 202, nil, 0},
		{"not found", "HTTP/1.1 404 Not Found\r\n\r\n{}", 404, errors.New("gh api: HTTP 404: Not Found"), 404},
		{"unprocessable", "HTTP/2.0 422 Unprocessable Entity\r\n\r\n{}", 422, nil, 0},
		{"empty raw status from error", "", 0, errors.New("gh api: HTTP 429: Too Many Requests (url)"), 429},
		{"status code wording", "", 0, errors.New("status code 503"), 503},
		{"not rate limit", "", 0, errors.New("connection reset by peer"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseGHIncludeStatus([]byte(tc.raw)); got != tc.rawWant {
				t.Fatalf("parseGHIncludeStatus(%q) = %d, want %d", tc.raw, got, tc.rawWant)
			}
			if got := httpStatusFromError(tc.err); got != tc.errWant {
				t.Fatalf("httpStatusFromError(%v) = %d, want %d", tc.err, got, tc.errWant)
			}
		})
	}
	// Error text reported/logged for HTTP failures is status-only, never a
	// response body.
	errText := webhookAttemptError(404, errors.New("HTTP 404: HOOK_SECRET_SENTINEL_REAL body"))
	if errText != "HTTP 404 Not Found" {
		t.Fatalf("webhookAttemptError(404) = %q", errText)
	}
	assertNoSecrets(t, "attempt error", errText)
}

func fixedWebhookNow() time.Time {
	return time.Date(2026, 12, 17, 12, 30, 0, 0, time.UTC)
}

func fixedWebhookNotBefore() time.Time {
	return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
}

func singleHookFixture(t *testing.T, hooksFixture []byte, id int64) []byte {
	t.Helper()
	hooks, err := parseGHHooks(hooksFixture)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hooks {
		if h.ID == id {
			raw, err := json.Marshal(h)
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
	}
	t.Fatalf("hook %d not in fixture", id)
	return nil
}

func TestRecoverWebhookDeliveriesCycle(t *testing.T) {
	logs := captureRunnerLogs(t)
	hooksFixture := readRunnerFixture(t, "gh-hooks.json")
	deliveriesFixture := readRunnerFixture(t, "gh-deliveries.json")
	now := fixedWebhookNow()
	acceptedRaw := []byte("HTTP/2.0 202 Accepted\r\ncontent-type: application/json\r\n\r\n{}")

	var ghCalls [][]string
	var apiPaths []string
	var reports []model.WebhookDeliveryReport
	var attempts []model.WebhookDeliveryAttemptRequest

	r := &Runner{
		cfg: config.Config{WebhookRecovery: true, WebhookRecoveryInterval: 5 * time.Minute},
		now: func() time.Time { return now },
	}
	r.ghFn = func(_ context.Context, args ...string) ([]byte, error) {
		ghCalls = append(ghCalls, append([]string(nil), args...))
		switch {
		case slices.Equal(args, []string{"api", "--paginate", "repos/ShamrockSystems/infrastructure/hooks?per_page=100"}):
			return hooksFixture, nil
		case slices.Equal(args, []string{"api", "--paginate", "--slurp", "repos/ShamrockSystems/infrastructure/hooks/4242/deliveries?per_page=100"}):
			return deliveriesFixture, nil
		case len(args) == 5 && args[0] == "api" && args[1] == "--include" && args[2] == "-X" && args[3] == "POST" &&
			strings.HasPrefix(args[4], "repos/ShamrockSystems/infrastructure/hooks/4242/deliveries/"):
			return acceptedRaw, nil
		default:
			t.Errorf("unexpected gh call %v", args)
			return nil, errors.New("unexpected gh call")
		}
	}
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		apiPaths = append(apiPaths, path)
		switch path {
		case "/v1/runner/webhook-deliveries/targets":
			if _, ok := payload.(map[string]any); !ok {
				t.Errorf("targets payload = %T, want map[string]any", payload)
			}
			return 200, fillAPIResponse(dst, model.WebhookDeliveryTargetsResponse{
				Enabled: true,
				Projects: []model.WebhookDeliveryTarget{{
					Slug:       "infrastructure",
					RepoURL:    "https://github.com/ShamrockSystems/infrastructure.git",
					WebhookURL: testWebhookURL,
					HookID:     0,
					NotBefore:  fixedWebhookNotBefore(),
				}},
			})
		case "/v1/runner/webhook-deliveries/report":
			rep, ok := payload.(model.WebhookDeliveryReport)
			if !ok {
				t.Errorf("report payload = %T", payload)
				return 500, errors.New("bad payload")
			}
			reports = append(reports, rep)
			return 200, fillAPIResponse(dst, model.WebhookDeliveryReportResult{
				Recorded: len(rep.Deliveries),
				Recovered: []model.WebhookDeliverySummary{
					{GUID: "guid-recovered", DeliveryID: 1002, Attempts: 1},
				},
				Abandoned: []model.WebhookDeliverySummary{
					{GUID: "guid-old-failed", DeliveryID: 1006, Attempts: 5, Reason: model.WebhookAbandonAttemptsExhausted},
				},
				Actions: []model.WebhookDeliveryAction{
					{Project: "infrastructure", GUID: "guid-duplicate", DeliveryID: 1004, Attempt: 1, MaxAttempts: 5},
					{Project: "infrastructure", GUID: "guid-timeout", DeliveryID: 1005, Attempt: 2, MaxAttempts: 5},
					{Project: "infrastructure", GUID: "guid-page2-error", DeliveryID: 1012, Attempt: 1, MaxAttempts: 5},
				},
			})
		case "/v1/runner/webhook-deliveries/attempts":
			req, ok := payload.(model.WebhookDeliveryAttemptRequest)
			if !ok {
				t.Errorf("attempt payload = %T", payload)
				return 500, errors.New("bad payload")
			}
			attempts = append(attempts, req)
			return 200, fillAPIResponse(dst, model.WebhookDeliveryAttemptResult{
				Project: req.Project, GUID: req.GUID, Attempts: req.Attempt,
			})
		default:
			t.Errorf("unexpected API call %s", path)
			return 404, errors.New("unexpected path")
		}
	}

	r.recoverWebhookDeliveries(context.Background())

	wantGH := [][]string{
		{"api", "--paginate", "repos/ShamrockSystems/infrastructure/hooks?per_page=100"},
		{"api", "--paginate", "--slurp", "repos/ShamrockSystems/infrastructure/hooks/4242/deliveries?per_page=100"},
		{"api", "--include", "-X", "POST", "repos/ShamrockSystems/infrastructure/hooks/4242/deliveries/1004/attempts"},
		{"api", "--include", "-X", "POST", "repos/ShamrockSystems/infrastructure/hooks/4242/deliveries/1005/attempts"},
		{"api", "--include", "-X", "POST", "repos/ShamrockSystems/infrastructure/hooks/4242/deliveries/1012/attempts"},
	}
	if !slices.EqualFunc(ghCalls, wantGH, slices.Equal[[]string]) {
		t.Fatalf("gh calls = %v\nwant %v", ghCalls, wantGH)
	}
	wantAPIPaths := []string{
		"/v1/runner/webhook-deliveries/targets",
		"/v1/runner/webhook-deliveries/report",
		"/v1/runner/webhook-deliveries/attempts",
		"/v1/runner/webhook-deliveries/attempts",
		"/v1/runner/webhook-deliveries/attempts",
	}
	if !slices.Equal(apiPaths, wantAPIPaths) {
		t.Fatalf("API paths = %v, want %v", apiPaths, wantAPIPaths)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want 1", len(reports))
	}
	rep := reports[0]
	if rep.Project != "infrastructure" || rep.HookID != 4242 || !rep.ScannedUntil.Equal(now) {
		t.Fatalf("report header = %+v", rep)
	}
	if rep.Hook == nil || !rep.Hook.Active || !slices.Equal(rep.Hook.Events, []string{"push", "pull_request", "check_run", "issue_comment"}) {
		t.Fatalf("report hook health = %+v, want discovered hook events", rep.Hook)
	}
	if got := model.MissingWebhookEvents(rep.Hook.Events); len(got) != 1 || got[0] != "check_suite" {
		t.Fatalf("hook missing events = %v, want [check_suite]", got)
	}
	if len(rep.Deliveries) != 5 {
		t.Fatalf("report deliveries = %d, want 5: %+v", len(rep.Deliveries), rep.Deliveries)
	}
	repJSON, _ := json.Marshal(rep)
	assertNoSecrets(t, "report payload", string(repJSON))

	if len(attempts) != 3 {
		t.Fatalf("attempts = %d, want 3", len(attempts))
	}
	wantAttempts := []model.WebhookDeliveryAttemptRequest{
		{Project: "infrastructure", GUID: "guid-duplicate", DeliveryID: 1004, Attempt: 1, HTTPStatus: 202},
		{Project: "infrastructure", GUID: "guid-timeout", DeliveryID: 1005, Attempt: 2, HTTPStatus: 202},
		{Project: "infrastructure", GUID: "guid-page2-error", DeliveryID: 1012, Attempt: 1, HTTPStatus: 202},
	}
	for i, want := range wantAttempts {
		if attempts[i] != want {
			t.Fatalf("attempt[%d] = %+v, want %+v", i, attempts[i], want)
		}
	}
	attJSON, _ := json.Marshal(attempts)
	assertNoSecrets(t, "attempts payload", string(attJSON))

	logText := logs.String()
	for _, want := range []string{"redelivery accepted", "delivery recovered", "delivery abandoned", "attempts_exhausted",
		"missing required events", "missing_events", "check_suite"} {
		if !strings.Contains(logText, want) {
			t.Fatalf("logs missing %q:\n%s", want, logText)
		}
	}
	assertNoSecrets(t, "cycle logs", logText)
}

func TestRecoverWebhookDeliveriesTargetsFailureNoGitHubCalls(t *testing.T) {
	cases := []struct {
		name string
		fn   func(any) (int, error)
	}{
		{"error", func(any) (int, error) { return 0, errors.New("projects down") }},
		{"http-status", func(any) (int, error) { return 503, nil }},
		{"disabled", func(dst any) (int, error) {
			return 200, fillAPIResponse(dst, model.WebhookDeliveryTargetsResponse{
				Enabled:  false,
				Projects: []model.WebhookDeliveryTarget{{Slug: "infrastructure"}},
			})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureRunnerLogs(t)
			ghCalls := 0
			apiCalls := 0
			r := &Runner{
				cfg: config.Config{WebhookRecovery: true},
				now: fixedWebhookNow,
				ghFn: func(_ context.Context, args ...string) ([]byte, error) {
					ghCalls++
					return nil, errors.New("gh must not be called")
				},
			}
			r.apiPostFn = func(_ context.Context, path string, _ any, dst any) (int, error) {
				apiCalls++
				if path != "/v1/runner/webhook-deliveries/targets" {
					t.Errorf("unexpected API call %s", path)
				}
				return tc.fn(dst)
			}
			r.recoverWebhookDeliveries(context.Background())
			if ghCalls != 0 {
				t.Fatalf("gh called %d times, want 0 when targets fail/disabled", ghCalls)
			}
			if apiCalls != 1 {
				t.Fatalf("API called %d times, want 1", apiCalls)
			}
			if tc.name != "disabled" && !strings.Contains(logs.String(), "targets failed") {
				t.Fatalf("missing targets failure log: %s", logs.String())
			}
		})
	}
}

func TestRecoverWebhookDeliveriesUsesCachedHookAndRediscover404(t *testing.T) {
	hooksFixture := readRunnerFixture(t, "gh-hooks.json")
	deliveriesFixture := readRunnerFixture(t, "gh-deliveries.json")
	hook4242Raw := singleHookFixture(t, hooksFixture, 4242)

	t.Run("cached hook id re-reads hook health instead of full discovery", func(t *testing.T) {
		logs := captureRunnerLogs(t)
		var ghCalls [][]string
		var rep model.WebhookDeliveryReport
		r := &Runner{
			cfg: config.Config{WebhookRecovery: true},
			now: fixedWebhookNow,
			ghFn: func(_ context.Context, args ...string) ([]byte, error) {
				ghCalls = append(ghCalls, append([]string(nil), args...))
				switch {
				case slices.Equal(args, []string{"api", "repos/ShamrockSystems/infrastructure/hooks/4242"}):
					return hook4242Raw, nil
				case slices.Equal(args, []string{"api", "--paginate", "--slurp", "repos/ShamrockSystems/infrastructure/hooks/4242/deliveries?per_page=100"}):
					return deliveriesFixture, nil
				default:
					t.Errorf("unexpected gh call %v", args)
					return nil, errors.New("unexpected")
				}
			},
		}
		r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
			switch path {
			case "/v1/runner/webhook-deliveries/targets":
				return 200, fillAPIResponse(dst, model.WebhookDeliveryTargetsResponse{
					Enabled: true,
					Projects: []model.WebhookDeliveryTarget{{
						Slug: "infrastructure", RepoURL: "https://github.com/ShamrockSystems/infrastructure.git",
						WebhookURL: testWebhookURL, HookID: 4242, NotBefore: fixedWebhookNotBefore(),
					}},
				})
			case "/v1/runner/webhook-deliveries/report":
				rep = payload.(model.WebhookDeliveryReport)
				return 200, fillAPIResponse(dst, model.WebhookDeliveryReportResult{Recorded: len(rep.Deliveries)})
			default:
				t.Errorf("unexpected API call %s", path)
				return 404, errors.New("unexpected")
			}
		}
		r.recoverWebhookDeliveries(context.Background())
		want := [][]string{
			{"api", "repos/ShamrockSystems/infrastructure/hooks/4242"},
			{"api", "--paginate", "--slurp", "repos/ShamrockSystems/infrastructure/hooks/4242/deliveries?per_page=100"},
		}
		if !slices.EqualFunc(ghCalls, want, slices.Equal[[]string]) || rep.HookID != 4242 {
			t.Fatalf("gh calls = %v, report hook_id = %d, want cached hook check + deliveries", ghCalls, rep.HookID)
		}
		if rep.Hook == nil || !rep.Hook.Active || len(rep.Hook.Events) != 4 {
			t.Fatalf("report hook health = %+v", rep.Hook)
		}
		if !strings.Contains(logs.String(), "missing required events") || !strings.Contains(logs.String(), "check_suite") {
			t.Fatalf("missing hook-health warning:\n%s", logs.String())
		}
		assertNoSecrets(t, "cached hook logs", logs.String())
	})

	t.Run("404 rediscovers hook and retries deliveries", func(t *testing.T) {
		logs := captureRunnerLogs(t)
		var ghCalls [][]string
		var rep model.WebhookDeliveryReport
		r := &Runner{
			cfg: config.Config{WebhookRecovery: true},
			now: fixedWebhookNow,
			ghFn: func(_ context.Context, args ...string) ([]byte, error) {
				ghCalls = append(ghCalls, append([]string(nil), args...))
				switch {
				case slices.Equal(args, []string{"api", "repos/ShamrockSystems/infrastructure/hooks/999"}):
					return nil, errors.New("gh api: HTTP 404: Not Found (https://api.github.com/repos/ShamrockSystems/infrastructure/hooks/999)")
				case slices.Equal(args, []string{"api", "--paginate", "repos/ShamrockSystems/infrastructure/hooks?per_page=100"}):
					return hooksFixture, nil
				case slices.Equal(args, []string{"api", "--paginate", "--slurp", "repos/ShamrockSystems/infrastructure/hooks/4242/deliveries?per_page=100"}):
					return deliveriesFixture, nil
				default:
					t.Errorf("unexpected gh call %v", args)
					return nil, errors.New("unexpected")
				}
			},
		}
		r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
			switch path {
			case "/v1/runner/webhook-deliveries/targets":
				return 200, fillAPIResponse(dst, model.WebhookDeliveryTargetsResponse{
					Enabled: true,
					Projects: []model.WebhookDeliveryTarget{{
						Slug: "infrastructure", RepoURL: "https://github.com/ShamrockSystems/infrastructure.git",
						WebhookURL: testWebhookURL, HookID: 999, NotBefore: fixedWebhookNotBefore(),
					}},
				})
			case "/v1/runner/webhook-deliveries/report":
				rep = payload.(model.WebhookDeliveryReport)
				return 200, fillAPIResponse(dst, model.WebhookDeliveryReportResult{Recorded: len(rep.Deliveries)})
			default:
				t.Errorf("unexpected API call %s", path)
				return 404, errors.New("unexpected")
			}
		}
		r.recoverWebhookDeliveries(context.Background())
		want := [][]string{
			{"api", "repos/ShamrockSystems/infrastructure/hooks/999"},
			{"api", "--paginate", "repos/ShamrockSystems/infrastructure/hooks?per_page=100"},
			{"api", "--paginate", "--slurp", "repos/ShamrockSystems/infrastructure/hooks/4242/deliveries?per_page=100"},
		}
		if !slices.EqualFunc(ghCalls, want, slices.Equal[[]string]) {
			t.Fatalf("gh calls = %v, want %v", ghCalls, want)
		}
		if rep.HookID != 4242 || rep.Hook == nil {
			t.Fatalf("report hook_id = %d hook = %+v, want rediscovered 4242 with health", rep.HookID, rep.Hook)
		}
		if !strings.Contains(logs.String(), "rediscovered webhook hook") {
			t.Fatalf("missing rediscovery log:\n%s", logs.String())
		}
		assertNoSecrets(t, "rediscover logs", logs.String())
	})
}

func TestRecoverWebhookDeliveriesAmbiguousHookSkipsProject(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"no match", `[{"id":1,"active":true,"config":{"url":"https://other.example/hook","secret":"HOOK_SECRET_SENTINEL_X"}}]`, "no matching webhook hook"},
		{"two active matches", `[` +
			`{"id":1,"active":true,"config":{"url":"https://project.shamrock.systems/webhooks/github","secret":"HOOK_SECRET_SENTINEL_1"}},` +
			`{"id":2,"active":true,"config":{"url":"https://project.shamrock.systems/webhooks/github/","secret":"HOOK_SECRET_SENTINEL_2"}}]`, "ambiguous matching webhook hooks"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureRunnerLogs(t)
			var ghCalls [][]string
			reportCalled := false
			r := &Runner{
				cfg: config.Config{WebhookRecovery: true},
				now: fixedWebhookNow,
				ghFn: func(_ context.Context, args ...string) ([]byte, error) {
					ghCalls = append(ghCalls, append([]string(nil), args...))
					if slices.Equal(args, []string{"api", "--paginate", "repos/ShamrockSystems/infrastructure/hooks?per_page=100"}) {
						return []byte(tc.raw), nil
					}
					t.Errorf("unexpected gh call %v", args)
					return nil, errors.New("unexpected")
				},
			}
			r.apiPostFn = func(_ context.Context, path string, _ any, dst any) (int, error) {
				switch path {
				case "/v1/runner/webhook-deliveries/targets":
					return 200, fillAPIResponse(dst, model.WebhookDeliveryTargetsResponse{
						Enabled: true,
						Projects: []model.WebhookDeliveryTarget{{
							Slug: "infrastructure", RepoURL: "https://github.com/ShamrockSystems/infrastructure.git",
							WebhookURL: testWebhookURL, HookID: 0, NotBefore: fixedWebhookNotBefore(),
						}},
					})
				case "/v1/runner/webhook-deliveries/report":
					reportCalled = true
					return 200, nil
				default:
					t.Errorf("unexpected API call %s", path)
					return 404, errors.New("unexpected")
				}
			}
			r.recoverWebhookDeliveries(context.Background())
			if len(ghCalls) != 1 {
				t.Fatalf("gh calls = %v, want only hooks discovery", ghCalls)
			}
			if reportCalled {
				t.Fatal("report was posted despite ambiguous/no hook match")
			}
			if !strings.Contains(logs.String(), tc.want) {
				t.Fatalf("logs missing %q:\n%s", tc.want, logs.String())
			}
			assertNoSecrets(t, "ambiguous hook logs", logs.String())
		})
	}
}

func TestRecoverWebhookDeliveriesListFailureStopsCycle(t *testing.T) {
	cases := []struct {
		name string
		err  error
		log  string
	}{
		{"rate limited 403", errors.New("gh api: HTTP 403: API rate limit exceeded (https://api.github.com/repos/x/y/hooks/1)"), "hook check failed"},
		{"generic gh error", errors.New("gh api: exit status 1: connection reset"), "hook check failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureRunnerLogs(t)
			var ghCalls [][]string
			reportCalled := false
			r := &Runner{
				cfg: config.Config{WebhookRecovery: true},
				now: fixedWebhookNow,
				ghFn: func(_ context.Context, args ...string) ([]byte, error) {
					ghCalls = append(ghCalls, append([]string(nil), args...))
					return nil, tc.err
				},
			}
			r.apiPostFn = func(_ context.Context, path string, _ any, dst any) (int, error) {
				switch path {
				case "/v1/runner/webhook-deliveries/targets":
					return 200, fillAPIResponse(dst, model.WebhookDeliveryTargetsResponse{
						Enabled: true,
						Projects: []model.WebhookDeliveryTarget{
							{Slug: "one", RepoURL: "https://github.com/ShamrockSystems/one.git", WebhookURL: testWebhookURL, HookID: 11, NotBefore: fixedWebhookNotBefore()},
							{Slug: "two", RepoURL: "https://github.com/ShamrockSystems/two.git", WebhookURL: testWebhookURL, HookID: 22, NotBefore: fixedWebhookNotBefore()},
						},
					})
				case "/v1/runner/webhook-deliveries/report":
					reportCalled = true
					return 200, nil
				default:
					t.Errorf("unexpected API call %s", path)
					return 404, errors.New("unexpected")
				}
			}
			r.recoverWebhookDeliveries(context.Background())
			if len(ghCalls) != 1 {
				t.Fatalf("gh calls = %v, want cycle stopped after first project's gh error", ghCalls)
			}
			if reportCalled {
				t.Fatal("report posted after deliveries gh error")
			}
			if !strings.Contains(logs.String(), tc.log) {
				t.Fatalf("logs missing %q:\n%s", tc.log, logs.String())
			}
			if tc.name == "rate limited 403" && !strings.Contains(logs.String(), `"rate_limited":true`) {
				t.Fatalf("rate-limit log missing rate_limited field:\n%s", logs.String())
			}
		})
	}
}

func TestRecoverWebhookDeliveriesRedeliveryOutcomes(t *testing.T) {
	deliveriesFixture := readRunnerFixture(t, "gh-deliveries.json")
	hook4242Raw := singleHookFixture(t, readRunnerFixture(t, "gh-hooks.json"), 4242)

	type actionOutcome struct {
		raw []byte
		err error
	}
	newRunner := func(t *testing.T, actions []model.WebhookDeliveryAction, outcomes map[int64]actionOutcome, attempts *[]model.WebhookDeliveryAttemptRequest) (*Runner, *[][]string) {
		t.Helper()
		ghCalls := &[][]string{}
		r := &Runner{
			cfg: config.Config{WebhookRecovery: true},
			now: fixedWebhookNow,
			ghFn: func(_ context.Context, args ...string) ([]byte, error) {
				*ghCalls = append(*ghCalls, append([]string(nil), args...))
				switch {
				case slices.Equal(args, []string{"api", "repos/ShamrockSystems/infrastructure/hooks/4242"}):
					return hook4242Raw, nil
				case slices.Equal(args, []string{"api", "--paginate", "--slurp", "repos/ShamrockSystems/infrastructure/hooks/4242/deliveries?per_page=100"}):
					return deliveriesFixture, nil
				case len(args) == 5 && args[0] == "api" && args[1] == "--include" && args[2] == "-X" && args[3] == "POST":
					var id int64
					for _, a := range actions {
						if strings.HasSuffix(args[4], "/deliveries/"+jsonInt(a.DeliveryID)+"/attempts") {
							id = a.DeliveryID
						}
					}
					out, ok := outcomes[id]
					if !ok {
						t.Errorf("no outcome for gh call %v", args)
						return nil, errors.New("unexpected")
					}
					return out.raw, out.err
				default:
					t.Errorf("unexpected gh call %v", args)
					return nil, errors.New("unexpected")
				}
			},
		}
		r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
			switch path {
			case "/v1/runner/webhook-deliveries/targets":
				return 200, fillAPIResponse(dst, model.WebhookDeliveryTargetsResponse{
					Enabled: true,
					Projects: []model.WebhookDeliveryTarget{{
						Slug: "infrastructure", RepoURL: "https://github.com/ShamrockSystems/infrastructure.git",
						WebhookURL: testWebhookURL, HookID: 4242, NotBefore: fixedWebhookNotBefore(),
					}},
				})
			case "/v1/runner/webhook-deliveries/report":
				return 200, fillAPIResponse(dst, model.WebhookDeliveryReportResult{Recorded: 5, Actions: actions})
			case "/v1/runner/webhook-deliveries/attempts":
				req := payload.(model.WebhookDeliveryAttemptRequest)
				*attempts = append(*attempts, req)
				res := model.WebhookDeliveryAttemptResult{Project: req.Project, GUID: req.GUID, Attempts: req.Attempt}
				switch req.HTTPStatus {
				case 404:
					res.Abandoned, res.Reason = true, model.WebhookAbandonHTTP404
				case 422:
					res.Abandoned, res.Reason = true, model.WebhookAbandonHTTP422
				}
				return 200, fillAPIResponse(dst, res)
			default:
				t.Errorf("unexpected API call %s", path)
				return 404, errors.New("unexpected")
			}
		}
		return r, ghCalls
	}

	t.Run("404 and 422 abandon and continue", func(t *testing.T) {
		logs := captureRunnerLogs(t)
		actions := []model.WebhookDeliveryAction{
			{Project: "infrastructure", GUID: "guid-duplicate", DeliveryID: 1004, Attempt: 1, MaxAttempts: 5},
			{Project: "infrastructure", GUID: "guid-timeout", DeliveryID: 1005, Attempt: 1, MaxAttempts: 5},
		}
		outcomes := map[int64]actionOutcome{
			1004: {raw: []byte("HTTP/2.0 404 Not Found\r\n\r\n{}"), err: errors.New("gh api: HTTP 404: Not Found")},
			1005: {raw: []byte("HTTP/2.0 422 Unprocessable Entity\r\n\r\n{}"), err: errors.New("gh api: HTTP 422: Validation Failed")},
		}
		var attempts []model.WebhookDeliveryAttemptRequest
		r, ghCalls := newRunner(t, actions, outcomes, &attempts)
		r.recoverWebhookDeliveries(context.Background())
		if len(attempts) != 2 {
			t.Fatalf("attempts reported = %d, want 2: %+v", len(attempts), attempts)
		}
		if attempts[0].HTTPStatus != 404 || attempts[0].Error != "HTTP 404 Not Found" {
			t.Fatalf("404 attempt = %+v", attempts[0])
		}
		if attempts[1].HTTPStatus != 422 || attempts[1].Error != "HTTP 422 Unprocessable Entity" {
			t.Fatalf("422 attempt = %+v", attempts[1])
		}
		if len(*ghCalls) != 4 {
			t.Fatalf("gh calls = %v, want hook + deliveries + 2 attempts", *ghCalls)
		}
		logText := logs.String()
		for _, want := range []string{"http_404", "http_422", `"http_status":404`, `"http_status":422`} {
			if !strings.Contains(logText, want) {
				t.Fatalf("logs missing %q:\n%s", want, logText)
			}
		}
		assertNoSecrets(t, "abandon logs", logText)
	})

	t.Run("rate limit 429 reports and stops cycle", func(t *testing.T) {
		logs := captureRunnerLogs(t)
		actions := []model.WebhookDeliveryAction{
			{Project: "infrastructure", GUID: "guid-duplicate", DeliveryID: 1004, Attempt: 1, MaxAttempts: 5},
			{Project: "infrastructure", GUID: "guid-timeout", DeliveryID: 1005, Attempt: 1, MaxAttempts: 5},
		}
		outcomes := map[int64]actionOutcome{
			1004: {raw: []byte("HTTP/2.0 429 Too Many Requests\r\n\r\n{}"), err: errors.New("gh api: HTTP 429: Too Many Requests")},
		}
		var attempts []model.WebhookDeliveryAttemptRequest
		r, ghCalls := newRunner(t, actions, outcomes, &attempts)
		r.recoverWebhookDeliveries(context.Background())
		if len(attempts) != 1 || attempts[0].HTTPStatus != 429 || attempts[0].Error != "HTTP 429 Too Many Requests" {
			t.Fatalf("rate-limited attempts = %+v, want one 429 report", attempts)
		}
		if len(*ghCalls) != 3 {
			t.Fatalf("gh calls = %v, want hook + deliveries + one attempt (second action skipped)", *ghCalls)
		}
		if !strings.Contains(logs.String(), "redelivery rate limited; stopping cycle") {
			t.Fatalf("missing rate limit log:\n%s", logs.String())
		}
	})

	t.Run("rate limit message with no HTTP status stops cycle", func(t *testing.T) {
		captureRunnerLogs(t)
		actions := []model.WebhookDeliveryAction{
			{Project: "infrastructure", GUID: "guid-duplicate", DeliveryID: 1004, Attempt: 1, MaxAttempts: 5},
			{Project: "infrastructure", GUID: "guid-timeout", DeliveryID: 1005, Attempt: 1, MaxAttempts: 5},
		}
		outcomes := map[int64]actionOutcome{
			1004: {err: errors.New("gh api: secondary rate limit exceeded")},
		}
		var attempts []model.WebhookDeliveryAttemptRequest
		r, ghCalls := newRunner(t, actions, outcomes, &attempts)
		r.recoverWebhookDeliveries(context.Background())
		if len(attempts) != 1 || attempts[0].HTTPStatus != 0 ||
			!strings.Contains(strings.ToLower(attempts[0].Error), "rate limit") {
			t.Fatalf("rate-limit message attempt = %+v", attempts)
		}
		if len(*ghCalls) != 3 {
			t.Fatalf("gh calls = %v, want hook + deliveries + one attempt", *ghCalls)
		}
	})

	t.Run("generic gh error reports and stops cycle", func(t *testing.T) {
		logs := captureRunnerLogs(t)
		actions := []model.WebhookDeliveryAction{
			{Project: "infrastructure", GUID: "guid-duplicate", DeliveryID: 1004, Attempt: 1, MaxAttempts: 5},
			{Project: "infrastructure", GUID: "guid-timeout", DeliveryID: 1005, Attempt: 1, MaxAttempts: 5},
		}
		outcomes := map[int64]actionOutcome{
			1004: {err: errors.New("gh api: exit status 1: connection reset by peer")},
		}
		var attempts []model.WebhookDeliveryAttemptRequest
		r, ghCalls := newRunner(t, actions, outcomes, &attempts)
		r.recoverWebhookDeliveries(context.Background())
		if len(attempts) != 1 || attempts[0].HTTPStatus != 0 ||
			!strings.Contains(attempts[0].Error, "connection reset") {
			t.Fatalf("generic gh error attempt = %+v", attempts)
		}
		if len(*ghCalls) != 3 {
			t.Fatalf("gh calls = %v, want hook + deliveries + one attempt", *ghCalls)
		}
		if !strings.Contains(logs.String(), "redelivery failed; stopping cycle") {
			t.Fatalf("missing failure log:\n%s", logs.String())
		}
	})

	t.Run("unexpected 500 status without gh error stops cycle", func(t *testing.T) {
		captureRunnerLogs(t)
		actions := []model.WebhookDeliveryAction{
			{Project: "infrastructure", GUID: "guid-duplicate", DeliveryID: 1004, Attempt: 1, MaxAttempts: 5},
			{Project: "infrastructure", GUID: "guid-timeout", DeliveryID: 1005, Attempt: 1, MaxAttempts: 5},
		}
		outcomes := map[int64]actionOutcome{
			1004: {raw: []byte("HTTP/2.0 500 Internal Server Error\r\n\r\n{}")},
		}
		var attempts []model.WebhookDeliveryAttemptRequest
		r, ghCalls := newRunner(t, actions, outcomes, &attempts)
		r.recoverWebhookDeliveries(context.Background())
		if len(attempts) != 1 || attempts[0].HTTPStatus != 500 || attempts[0].Error != "HTTP 500 Internal Server Error" {
			t.Fatalf("500 attempt = %+v", attempts)
		}
		if len(*ghCalls) != 3 {
			t.Fatalf("gh calls = %v, want hook + deliveries + one attempt", *ghCalls)
		}
	})
}

func jsonInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
