package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeHub struct{ n int }

func (f fakeHub) Subscribers() int { return f.n }

func scrapeText(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	m.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}
	return rec.Body.String()
}

func TestCountersAndHubGauge(t *testing.T) {
	m := New(nil, fakeHub{n: 3})
	m.RecordRunOutcome("pr_opened", "worker", "finished")
	m.RecordRunOutcome("unreported", "", "abandoned")
	m.RecordRunClaimed()
	m.RecordGitHubWebhook("github.pull_request.opened", "accepted")
	m.RecordSchedulerTick("ok")

	body := scrapeText(t, m)
	for _, want := range []string{
		`projects_event_hub_subscribers 3`,
		`projects_run_outcomes_total{outcome="pr_opened",role="worker",status="finished"} 1`,
		`projects_run_outcomes_total{outcome="unreported",role="unknown",status="abandoned"} 1`,
		`projects_runs_claimed_total 1`,
		`projects_github_webhooks_total{event="github.pull_request.opened",result="accepted"} 1`,
		`projects_scheduler_ticks_total{result="ok"} 1`,
		`go_goroutines `,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scrape missing %q", want)
		}
	}
}

func TestNilSafety(t *testing.T) {
	var m *Metrics
	m.RecordRunOutcome("done", "worker", "finished")
	m.RecordRunClaimed()
	m.RecordGitHubWebhook("ping", "ping")
	m.RecordSchedulerTick("ok")

	mux := http.NewServeMux()
	if got := m.InstrumentMux("api", mux, nil, nil); got != mux {
		t.Fatalf("nil InstrumentMux should return mux unchanged")
	}
}

func TestInstrumentMuxUsesPatternAndPreservesFlusher(t *testing.T) {
	m := New(nil, nil)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /api/v1/tickets/{key}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	flushed := false
	mux.HandleFunc("GET /api/v1/events/stream", func(w http.ResponseWriter, _ *http.Request) {
		f, ok := w.(http.Flusher)
		if !ok {
			t.Error("wrapped ResponseWriter does not implement http.Flusher")
			return
		}
		f.Flush()
		flushed = true
	})

	h := m.InstrumentMux("ui", mux, []string{"GET /metrics"}, []string{"GET /api/v1/events/stream"})

	for _, path := range []string{"/metrics", "/api/v1/tickets/INFRA-89", "/api/v1/events/stream", "/does-not-exist"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	}
	if !flushed {
		t.Fatal("SSE stream Flush was not called")
	}

	body := scrapeText(t, m)
	for _, want := range []string{
		`projects_http_requests_total{method="GET",route="GET /api/v1/tickets/{key}",server="ui",status="201"} 1`,
		`projects_http_requests_total{method="GET",route="GET /api/v1/events/stream",server="ui",status="200"} 1`,
		`projects_http_requests_total{method="GET",route="unmatched",server="ui",status="404"} 1`,
		`projects_http_request_duration_seconds_count{method="GET",route="GET /api/v1/tickets/{key}",server="ui"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scrape missing %q", want)
		}
	}
	for _, forbid := range []string{
		`INFRA-89`,
		`route="GET /metrics"`,
		`projects_http_request_duration_seconds_count{method="GET",route="GET /api/v1/events/stream"`,
	} {
		if strings.Contains(body, forbid) {
			t.Errorf("scrape unexpectedly contained %q", forbid)
		}
	}
}
