package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/model"
)

func TestMCPWhoamiAndExtractJSON(t *testing.T) {
	srv := NewServer(nil, nil, nil, nil, "https://project.shamrock.systems")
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

func TestDependencyBlockedMessage(t *testing.T) {
	blocked := model.Ticket{
		Key: "INFRA-12",
		BlockedBy: []model.TicketDependency{
			{Key: "INFRA-10", Status: model.StatusDone, Resolved: true},
			{Key: "INFRA-11", Status: model.StatusInProgress},
		},
		DependencyBlocked: true,
	}
	if got, want := dependencyBlockedMessage(blocked), "INFRA-12 is blocked by INFRA-11 (in_progress)"; got != want {
		t.Fatalf("dependencyBlockedMessage = %q, want %q", got, want)
	}
	resolved := model.Ticket{Key: "INFRA-12", BlockedBy: []model.TicketDependency{{Key: "INFRA-10", Status: model.StatusWontFix, Resolved: true}}}
	if got := dependencyBlockedMessage(resolved); got != "" {
		t.Fatalf("resolved blockers still refused: %q", got)
	}
	stacked := model.Ticket{
		Key: "INFRA-12",
		BlockedBy: []model.TicketDependency{
			{Key: "INFRA-10", Status: model.StatusInReview, Stacked: true, StackSatisfied: true},
			{Key: "INFRA-11", Status: model.StatusReady, Stacked: true, StackSatisfied: false},
		},
		DependencyBlocked: true,
	}
	if got, want := dependencyBlockedMessage(stacked), "INFRA-12 is blocked by INFRA-11 (ready, stacked dependency invalidated: re-stack with stack_dependency or unstack)"; got != want {
		t.Fatalf("dependencyBlockedMessage(stacked) = %q, want %q", got, want)
	}
	if got, want := dependencyBlockedMessageStrict(model.Ticket{
		Key: "INFRA-12",
		BlockedBy: []model.TicketDependency{
			{Key: "INFRA-10", Status: model.StatusInReview, Stacked: true, StackSatisfied: true},
		},
	}), "INFRA-12 is blocked by INFRA-10 (in_review, stacked dependency satisfied; done still requires the blocker to be done or wontfix)"; got != want {
		t.Fatalf("dependencyBlockedMessageStrict = %q, want %q", got, want)
	}
}

func TestFinishRunNeedsRunSession(t *testing.T) {
	srv := NewServer(nil, nil, nil, nil, "https://project.shamrock.systems")
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := auth.Caller{
			Principal:  model.Principal{ID: "p1", DisplayName: "herdr VM", TrustTier: model.TrustInternal},
			Role:       model.VirtualRole{Name: "worker"},
			SessionRef: "hc:t14",
		}
		srv.HTTPHandler().ServeHTTP(w, r.WithContext(auth.WithCaller(r.Context(), caller)))
	})
	reqBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"finish_run","arguments":{"outcome":"done","summary":"x"}}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "only for sessions dispatched as runs") {
		t.Fatalf("expected a non-run session to be refused: %s", rec.Body.String())
	}
}

func TestCreateTicketEnforcesRole(t *testing.T) {
	srv := NewServer(nil, nil, nil, nil, "https://project.shamrock.systems")
	call := func(role model.VirtualRole, status string) string {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			caller := auth.Caller{
				Principal:    model.Principal{ID: "p1", DisplayName: "herdr VM", TrustTier: model.TrustInternal},
				Role:         role,
				ProjectScope: []string{"infrastructure"},
				SessionRef:   "run:abc",
			}
			srv.HTTPHandler().ServeHTTP(w, r.WithContext(auth.WithCaller(r.Context(), caller)))
		})
		reqBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_ticket","arguments":{"project":"infrastructure","title":"sub-ticket","status":"` + status + `"}}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(reqBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Body.String()
	}

	orchestrator := model.VirtualRole{
		Name:                  "orchestrator",
		Capabilities:          []string{model.CapTicketCreate},
		AllowedCreateStatuses: []model.TicketStatus{model.StatusTriage, model.StatusBacklog, model.StatusReady},
	}
	if body := call(orchestrator, "done"); !strings.Contains(body, `may not create tickets in status`) || !strings.Contains(body, `isError":true`) {
		t.Fatalf("orchestrator created a ticket in done: %s", body)
	}

	reviewer := model.VirtualRole{
		Name:                  "reviewer",
		AllowedCreateStatuses: model.AllStatuses,
	}
	if body := call(reviewer, "triage"); !strings.Contains(body, "lacks capability") {
		t.Fatalf("role without ticket:create was not refused: %s", body)
	}
}

func setTestToken(t *testing.T) {
	t.Helper()
	t.Setenv("PROJECT_MCP_TOKEN_FILE", "")
	t.Setenv("PROJECT_MCP_TOKEN", "test-token")
	t.Setenv("PROJECT_ASSUME_ROLE", "")
}

func newRetryTestBridge(apiURL string, client *http.Client) *StdioBridge {
	return &StdioBridge{
		ProjectsAPIURL: apiURL,
		DefaultRole:    "worker",
		HTTPClient:     client,
		RetryBudget:    2 * time.Second,
		AttemptTimeout: 500 * time.Millisecond,
		retryBase:      50 * time.Millisecond,
		retryMax:       200 * time.Millisecond,
	}
}

func mcpOKHandler(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID any `json:"id"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": text}},
			},
		})
	}
}

// hijackAndClose makes the server drop the connection after receiving the
// request, the ambiguous post-send failure (EOF/reset) an agent can see when
// the API restarts mid-call.
func hijackAndClose(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unavailable", http.StatusInternalServerError)
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	_ = conn.Close()
}

func TestCallToolRetriesDialFailureUntilUpstreamReturns(t *testing.T) {
	setTestToken(t)

	first := httptest.NewServer(mcpOKHandler("never reached"))
	apiURL := first.URL
	addr := first.Listener.Addr().String()
	first.Close()

	var hits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		mcpOKHandler("recovered")(w, r)
	})
	bridge := newRetryTestBridge(apiURL, nil)

	result := make(chan error, 1)
	var out bytes.Buffer
	go func() {
		result <- bridge.CallTool(context.Background(), "get_board", json.RawMessage(`{"project":"infrastructure"}`), &out)
	}()

	time.Sleep(150 * time.Millisecond)
	ns := httptest.NewUnstartedServer(handler)
	ns.Listener.Close()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("rebind test listener on %s: %v", addr, err)
	}
	ns.Listener = ln
	ns.Start()
	defer ns.Close()

	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("expected retry to succeed once upstream came up: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("CallTool did not finish within its retry budget")
	}
	if hits.Load() < 1 {
		t.Fatal("upstream server never received the retried request")
	}
	if !strings.Contains(out.String(), "recovered") {
		t.Fatalf("unexpected tool output: %q", out.String())
	}
}

func TestCallToolPersistentDownHonoursRetryBudget(t *testing.T) {
	setTestToken(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	var dials atomic.Int32
	client := &http.Client{
		Timeout: 200 * time.Millisecond,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				dials.Add(1)
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			},
		},
	}
	bridge := newRetryTestBridge("http://"+addr, client)
	bridge.RetryBudget = 400 * time.Millisecond
	bridge.AttemptTimeout = 150 * time.Millisecond

	start := time.Now()
	err = bridge.CallTool(context.Background(), "get_board", json.RawMessage(`{"project":"infrastructure"}`), io.Discard)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected an error from a persistently down upstream")
	}
	if dials.Load() < 2 {
		t.Fatalf("expected multiple attempts, got %d dial(s)", dials.Load())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("retry budget not honoured: took %s for a 400ms budget", elapsed)
	}
}

func TestCallToolRetriesAmbiguousErrorOnlyForSafeTools(t *testing.T) {
	setTestToken(t)

	t.Run("non-idempotent tools are not retried", func(t *testing.T) {
		for _, tool := range []string{"create_ticket", "post_message", "dispatch_run", "dispatch_review", "transition_ticket"} {
			t.Run(tool, func(t *testing.T) {
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					hijackAndClose(w, r)
				}))
				defer srv.Close()
				bridge := newRetryTestBridge(srv.URL, nil)
				err := bridge.CallTool(context.Background(), tool, json.RawMessage(`{}`), io.Discard)
				if err == nil {
					t.Fatalf("%s: expected an error after the reset connection", tool)
				}
				if hits.Load() != 1 {
					t.Fatalf("%s: retried an ambiguous post-send error: %d attempts", tool, hits.Load())
				}
			})
		}
	})

	t.Run("read-only and idempotent tools are retried", func(t *testing.T) {
		for _, tool := range []string{"get_ticket", "finish_run", "claim_ticket", "release_ticket"} {
			t.Run(tool, func(t *testing.T) {
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if hits.Add(1) == 1 {
						hijackAndClose(w, r)
						return
					}
					mcpOKHandler("ok")(w, r)
				}))
				defer srv.Close()
				bridge := newRetryTestBridge(srv.URL, nil)
				var out bytes.Buffer
				if err := bridge.CallTool(context.Background(), tool, json.RawMessage(`{}`), &out); err != nil {
					t.Fatalf("%s: expected retry to succeed: %v", tool, err)
				}
				if hits.Load() != 2 {
					t.Fatalf("%s: expected 2 attempts, got %d", tool, hits.Load())
				}
				if !strings.Contains(out.String(), "ok") {
					t.Fatalf("%s: unexpected output %q", tool, out.String())
				}
			})
		}
	})
}

func TestCallToolRetriesGatewayStatuses(t *testing.T) {
	setTestToken(t)
	for _, code := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hits.Add(1) == 1 {
					http.Error(w, "restarting", code)
					return
				}
				mcpOKHandler("ok")(w, r)
			}))
			defer srv.Close()
			bridge := newRetryTestBridge(srv.URL, nil)
			if err := bridge.CallTool(context.Background(), "create_ticket", json.RawMessage(`{}`), io.Discard); err != nil {
				t.Fatalf("expected retry on HTTP %d to succeed: %v", code, err)
			}
			if hits.Load() != 2 {
				t.Fatalf("HTTP %d: expected 2 attempts, got %d", code, hits.Load())
			}
		})
	}
}

func TestCallToolStopsRetryingWhenContextCancelled(t *testing.T) {
	setTestToken(t)

	var hits atomic.Int32
	first := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case first <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-first
		cancel()
	}()

	bridge := newRetryTestBridge(srv.URL, nil)
	bridge.RetryBudget = 5 * time.Second
	bridge.retryBase = 5 * time.Second
	bridge.retryMax = 5 * time.Second
	start := time.Now()
	err := bridge.CallTool(ctx, "get_board", json.RawMessage(`{}`), io.Discard)
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected cancellation to stop retries, got %d attempts", hits.Load())
	}
	if elapsed > time.Second {
		t.Fatalf("cancellation took %s", elapsed)
	}
}

func TestFinishRunAlreadyClosedIsFinalNotRetried(t *testing.T) {
	setTestToken(t)

	t.Run("direct already-closed response", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"isError": true,
					"content": []map[string]any{{"type": "text", "text": "run abc already ended (status abandoned); nothing more to do, stop here"}},
				},
			})
		}))
		defer srv.Close()
		bridge := newRetryTestBridge(srv.URL, nil)
		err := bridge.CallTool(context.Background(), "finish_run", json.RawMessage(`{"outcome":"pr_opened","summary":"x"}`), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "already ended") {
			t.Fatalf("expected already-ended refusal, got %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("already-ended response was retried: %d attempts", hits.Load())
		}
	})

	t.Run("ambiguous send then already-closed response stops", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				hijackAndClose(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"isError": true,
					"content": []map[string]any{{"type": "text", "text": "run abc already ended (status abandoned); nothing more to do, stop here"}},
				},
			})
		}))
		defer srv.Close()
		bridge := newRetryTestBridge(srv.URL, nil)
		err := bridge.CallTool(context.Background(), "finish_run", json.RawMessage(`{"outcome":"pr_opened","summary":"x"}`), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "already ended") {
			t.Fatalf("expected already-ended refusal, got %v", err)
		}
		if hits.Load() != 2 {
			t.Fatalf("expected one retry then stop, got %d attempts", hits.Load())
		}
	})
}

func TestStdioBridgeRunRetriesAndClassifiesToolCalls(t *testing.T) {
	setTestToken(t)

	t.Run("503 then success", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				http.Error(w, "restarting", http.StatusServiceUnavailable)
				return
			}
			mcpOKHandler("bridge-ok")(w, r)
		}))
		defer srv.Close()
		bridge := newRetryTestBridge(srv.URL, nil)
		in := strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"get_board","arguments":{"project":"infrastructure"}}}` + "\n")
		var out bytes.Buffer
		if err := bridge.Run(context.Background(), in, &out); err != nil {
			t.Fatal(err)
		}
		if hits.Load() != 2 {
			t.Fatalf("expected 2 attempts, got %d", hits.Load())
		}
		if !strings.Contains(out.String(), "bridge-ok") {
			t.Fatalf("unexpected bridge output: %s", out.String())
		}
	})

	t.Run("ambiguous non-idempotent tool not retried", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			hijackAndClose(w, r)
		}))
		defer srv.Close()
		bridge := newRetryTestBridge(srv.URL, nil)
		in := strings.NewReader(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"post_message","arguments":{}}}` + "\n")
		var out bytes.Buffer
		if err := bridge.Run(context.Background(), in, &out); err != nil {
			t.Fatal(err)
		}
		if hits.Load() != 1 {
			t.Fatalf("post_message was retried on an ambiguous error: %d attempts", hits.Load())
		}
		if !strings.Contains(out.String(), `"id":8`) || !strings.Contains(out.String(), `"error"`) {
			t.Fatalf("expected JSON-RPC error for id 8: %s", out.String())
		}
	})
}
