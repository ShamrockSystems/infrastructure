package mcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/model"
)

func TestMCPWhoamiAndExtractJSON(t *testing.T) {
	srv := NewServer(nil, nil, "https://project.shamrock.systems")
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := auth.Caller{
			Principal:    model.Principal{ID: "p1", DisplayName: "herdr VM", TrustTier: model.TrustInternal},
			Role:         model.VirtualRole{Name: "worker", Capabilities: []string{model.CapTicketCreate}},
			ProjectScope: []string{"infrastructure"},
			SessionRef:   "hc:t14",
		}
		srv.HTTPHandler().ServeHTTP(w, r.WithContext(auth.WithCaller(r.Context(), caller)))
	})

	reqBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"assumed_role": "worker"`) && !strings.Contains(rec.Body.String(), `\"assumed_role\": \"worker\"`) {
		t.Fatalf("expected worker role in response: %s", rec.Body.String())
	}

	sse := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1}\n\n")
	got := extractJSONPayload("text/event-stream", sse)
	var parsed map[string]any
	if err := json.Unmarshal(got, &parsed); err != nil {
		t.Fatalf("extractJSONPayload invalid json: %v (%q)", err, string(got))
	}
}
