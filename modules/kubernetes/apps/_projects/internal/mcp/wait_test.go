package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseWaitTimeout(t *testing.T) {
	if d, err := parseWaitTimeout("", "worker"); err != nil || d != 2*time.Hour {
		t.Fatalf("default timeout = %v, %v; want 2h", d, err)
	}
	if d, err := parseWaitTimeout("24h", "reviewer"); err != nil || d != 24*time.Hour {
		t.Fatalf("24h reviewer: %v %v", d, err)
	}
	if _, err := parseWaitTimeout("24h1s", "worker"); err == nil {
		t.Fatal("worker past 24h accepted")
	}
	if d, err := parseWaitTimeout("7d", "orchestrator"); err != nil || d != 7*24*time.Hour {
		t.Fatalf("7d orchestrator: %v %v", d, err)
	}
	if _, err := parseWaitTimeout("8d", "orchestrator"); err == nil {
		t.Fatal("orchestrator past 7d accepted")
	}
	for _, bad := range []string{"0", "-5m", "soon"} {
		if _, err := parseWaitTimeout(bad, "worker"); err == nil {
			t.Fatalf("bad timeout %q accepted", bad)
		}
	}
}

func TestWaitForEventDescriptionSaysEndTurn(t *testing.T) {
	srv := NewServer(nil, nil, nil, nil, "https://project.example")
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	srv.HTTPHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var rpc struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpc); err != nil {
		t.Fatalf("tools/list decode: %v (%s)", err, rec.Body.String())
	}
	descs := map[string]string{}
	for _, tool := range rpc.Result.Tools {
		descs[tool.Name] = tool.Description
	}
	for _, name := range []string{"wait_for_event", "cancel_wait"} {
		if descs[name] == "" {
			t.Fatalf("%s missing from tools/list", name)
		}
	}
	if !strings.Contains(strings.ToLower(descs["wait_for_event"]), "end your turn") {
		t.Fatalf("wait_for_event description does not say to end the turn: %q", descs["wait_for_event"])
	}
}
