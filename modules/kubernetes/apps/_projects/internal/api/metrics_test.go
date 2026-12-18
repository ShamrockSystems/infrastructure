package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/mcp"
	"shamrock.systems/projects/internal/metrics"
)

func TestInternalServerMetricsEndpoint(t *testing.T) {
	srv := NewInternalServer(nil, nil, nil, mcp.NewServer(nil, nil, nil, nil, ""), nil, nil)

	// Unconfigured: /metrics is not registered.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("without SetMetrics: GET /metrics status = %d, want 404", rec.Code)
	}

	m := metrics.New(nil, nil)
	srv.SetMetrics(m)
	h := srv.Handler()

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `projects_http_requests_total{method="GET",route="GET /healthz",server="api",status="200"} 1`) {
		t.Errorf("expected /healthz request counter in /metrics output")
	}
	if strings.Contains(body, `route="GET /metrics"`) {
		t.Errorf("self-scrape /metrics should not be counted in HTTP metrics")
	}
}

func TestUIServerDoesNotExposeMetrics(t *testing.T) {
	m := metrics.New(nil, nil)
	ui := NewUIServer(nil, &auth.OIDCWeb{}, nil, nil, nil, "", "")
	ui.SetMetrics(m)
	h := ui.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if strings.Contains(rec.Body.String(), "projects_http_requests_total") {
		t.Fatalf("UI listener must not serve Prometheus /metrics")
	}

	// Verify the UI listener still records metrics to the shared registry
	// (including unconfigured webhook rejection).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/github", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unconfigured webhook status = %d, want 404", rec.Code)
	}

	rec = httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	if !strings.Contains(body, `projects_github_webhooks_total{event="unverified",result="not_configured"} 1`) {
		t.Errorf("expected unconfigured webhook metric in registry")
	}
	if !strings.Contains(body, `projects_http_requests_total{method="POST",route="POST /webhooks/github",server="ui",status="404"} 1`) {
		t.Errorf("expected UI webhook HTTP metric in registry")
	}
}
