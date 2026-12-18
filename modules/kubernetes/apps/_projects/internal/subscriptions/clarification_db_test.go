package subscriptions_test

// Interactive ask-and-wait (INFRA-61) against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set: request_clarification creates the
// structured question record, labels the ticket and parks the run on a wait;
// the answer posts an operator message to the ticket, fires the wait and
// wakes the run once (no duplicate wake when the matcher scans the event).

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

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/mcp"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

func TestClarificationAskAndWaitAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/test", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)

	var workerID, opID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE subject = 'workload:herdr'`).Scan(&workerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE subject = 'op'`).Scan(&opID); err != nil {
		t.Fatal(err)
	}
	workerPrincipal, err := st.GetPrincipalByID(ctx, workerID)
	if err != nil {
		t.Fatal(err)
	}
	workerRole, err := st.GetVirtualRole(ctx, "worker")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, "clarify", "CLAR", "Clarify", "", &workerID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "Ask and wait", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &ticket.ID, AssumedRole: "worker",
		Backend: "qwen:high", Prompt: "x", Status: model.RunWorking,
	})
	if err != nil {
		t.Fatal(err)
	}
	mcpSrv := mcp.NewServer(st, nil, lifecycle.New(st, nil), nil, "https://project.example")
	callTool := func(caller auth.Caller, name string, args map[string]any) (bool, string, map[string]any) {
		t.Helper()
		rawArgs, _ := json.Marshal(args)
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, rawArgs)
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		mcpSrv.HTTPHandler().ServeHTTP(rec, req.WithContext(auth.WithCaller(req.Context(), caller)))
		if rec.Code != http.StatusOK {
			t.Fatalf("MCP %s HTTP %d: %s", name, rec.Code, rec.Body.String())
		}
		var rpc struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &rpc); err != nil {
			t.Fatalf("MCP response: %v (%s)", err, rec.Body.String())
		}
		text := ""
		if len(rpc.Result.Content) > 0 {
			text = rpc.Result.Content[0].Text
		}
		var out map[string]any
		if !rpc.Result.IsError {
			_ = json.Unmarshal([]byte(text), &out)
		}
		return rpc.Result.IsError, text, out
	}

	matcher := subscriptions.NewMatcher(pool, subscriptions.WakeAction{})
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}

	caller := auth.Caller{
		Principal: workerPrincipal, Role: workerRole,
		ProjectScope: []string{proj.Slug}, SessionRef: model.RunSessionRef(run.ID),
	}
	isErr, text, parked := callTool(caller, "request_clarification", map[string]any{
		"key": ticket.Key,
		"questions": []any{
			map[string]any{"question": "Which host?", "options": []string{"greennet", "hellebore0"}},
			"Why?",
		},
	})
	if isErr || parked["parked"] != true {
		t.Fatalf("request_clarification: err=%v %s", isErr, text)
	}
	clarID, _ := parked["clarification_id"].(string)
	subID, _ := parked["subscription_id"].(string)
	if clarID == "" || subID == "" {
		t.Fatalf("missing clarification/subscription id: %s", text)
	}
	cl, err := st.GetClarification(ctx, clarID)
	if err != nil {
		t.Fatal(err)
	}
	if cl.Status != model.ClarificationOpen || cl.RunID != run.ID || cl.TicketKey != ticket.Key ||
		cl.MessageID == "" || cl.SubscriptionID != subID || len(cl.Questions) != 2 {
		t.Fatalf("stored clarification = %+v", cl)
	}
	if cl.Questions[0].ID != "q1" || cl.Questions[0].Question != "Which host?" ||
		len(cl.Questions[0].Options) != 2 || cl.Questions[0].Options[0] != "greennet" {
		t.Fatalf("questions = %+v", cl.Questions)
	}
	sub, err := st.GetSubscription(ctx, subID)
	if err != nil {
		t.Fatal(err)
	}
	if sub.Status != subscriptions.StatusOpen || sub.OwnerKind != subscriptions.OwnerRun || sub.RunID != run.ID ||
		len(sub.Filter.Types) != 1 || sub.Filter.Types[0] != events.TypeClarificationAnswered ||
		!strings.Contains(sub.WhereExpr, cl.ID) || !strings.Contains(sub.Note, ticket.Key) {
		t.Fatalf("wait subscription = %+v", sub)
	}
	if !strings.Contains(strings.Join(sub.Filter.Types, ","), events.TypeClarificationAnswered) {
		t.Fatalf("subscription does not wait for clarification answer: %+v", sub.Filter)
	}
	if !cl.CreatedAt.IsZero() && (sub.ExpiresAt.Before(time.Now().Add(23 * time.Hour))) {
		t.Fatalf("clarification wait expires too soon: %v", sub.ExpiresAt)
	}
	tk, err := st.GetTicketByKey(ctx, ticket.Key)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(tk.Labels, "needs-info") {
		t.Fatalf("ticket labels = %v, want needs-info", tk.Labels)
	}
	msgs, err := st.ListMessages(ctx, model.OwnerTicket, ticket.ID, 20)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("ticket messages: %v %v", msgs, err)
	}
	last := msgs[len(msgs)-1]
	if last.TrustTier != model.TrustInternal || !strings.Contains(last.Content, "Which host?") || !strings.Contains(last.Content, "- greennet") {
		t.Fatalf("question message = %+v", last)
	}

	// The idle run parks on the clarification wait.
	if err := st.UpdateRunStatus(ctx, run.ID, model.RunIdle, "t1", "proj-clar1", 1, ""); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetRun(ctx, run.ID)
	if err != nil || got.Status != model.RunWaiting || !strings.Contains(got.WaitingOn, ticket.Key) {
		t.Fatalf("run after idle = %+v %v", got, err)
	}

	// Answering posts the operator message, fires the wait and wakes the run.
	updated, answerMsg, err := st.CompleteClarificationAnswer(ctx, store.CompleteClarificationParams{
		ClarificationID:  cl.ID,
		Answers:          []model.ClarificationAnswer{{QuestionID: "q1", Answer: "GreenNet"}, {QuestionID: "q2", Answer: "it routes home"}},
		ActorPrincipalID: opID,
		AssumedRole:      "operator",
		AuthorDisplay:    "Operator",
		Trust:            model.TrustOperator,
		Source:           "web",
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != model.ClarificationAnswered || updated.AnswerSource != "web" || updated.AnswerMessageID != answerMsg.ID || updated.AnsweredByDisplay != "Operator" {
		t.Fatalf("answered clarification = %+v", updated)
	}
	if len(updated.Answers) != 2 || updated.Answers[0].Answer != "greennet" || updated.Answers[1].Answer != "it routes home" {
		t.Fatalf("normalised answers = %+v", updated.Answers)
	}
	if answerMsg.OwnerType != model.OwnerTicket || answerMsg.OwnerID != ticket.ID || answerMsg.Source != "web" ||
		answerMsg.TrustTier != model.TrustOperator || !strings.Contains(answerMsg.Content, "greennet") || !strings.Contains(answerMsg.Content, "it routes home") {
		t.Fatalf("answer message = %+v", answerMsg)
	}
	sub, _ = st.GetSubscription(ctx, subID)
	if sub.Status != subscriptions.StatusFired || sub.FiredSeq == nil {
		t.Fatalf("wait subscription after answer = %+v", sub)
	}
	got, _ = st.GetRun(ctx, run.ID)
	if got.Status != model.RunWaking {
		t.Fatalf("run after answer = %s, want waking", got.Status)
	}
	steering, err := st.ListRunSteering(ctx, run.ID)
	if err != nil || len(steering) != 1 || steering[0].Kind != model.SteeringKindWake ||
		!strings.Contains(steering[0].Message, events.TypeClarificationAnswered) ||
		!strings.Contains(steering[0].Message, "greennet") || !strings.Contains(steering[0].Message, "it routes home") {
		t.Fatalf("wake steering = %+v %v", steering, err)
	}
	var clarEvent int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE type = $1 AND ticket_id = $2`, events.TypeClarificationAnswered, ticket.ID).Scan(&clarEvent); err != nil {
		t.Fatal(err)
	}
	if clarEvent != 1 {
		t.Fatalf("clarification.answered events = %d, want 1", clarEvent)
	}

	// The matcher scans the emitted answer event but the wait is already
	// fired, so the run is not woken twice.
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	steering, _ = st.ListRunSteering(ctx, run.ID)
	if len(steering) != 1 {
		t.Fatalf("duplicate wake after matcher scan: %+v", steering)
	}
	// A second answer is refused without adding a message.
	before, _ := st.ListMessages(ctx, model.OwnerTicket, ticket.ID, 50)
	if _, _, err := st.CompleteClarificationAnswer(ctx, store.CompleteClarificationParams{
		ClarificationID:  cl.ID,
		Answers:          []model.ClarificationAnswer{{QuestionID: "q1", Answer: "x"}, {QuestionID: "q2", Answer: "y"}},
		ActorPrincipalID: opID, Trust: model.TrustOperator, Source: "web",
	}); err != store.ErrConflict {
		t.Fatalf("second answer error = %v, want ErrConflict", err)
	}
	after, _ := st.ListMessages(ctx, model.OwnerTicket, ticket.ID, 50)
	if len(after) != len(before) {
		t.Fatalf("second answer added messages: %d -> %d", len(before), len(after))
	}

	// The original plain-string question shape still works through the MCP
	// schema and parks on a clarification wait with no options.
	ticket2, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "Legacy question", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	run2, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &ticket2.ID, AssumedRole: "worker",
		Backend: "qwen:high", Prompt: "x", Status: model.RunWorking,
	})
	if err != nil {
		t.Fatal(err)
	}
	caller2 := auth.Caller{
		Principal: workerPrincipal, Role: workerRole,
		ProjectScope: []string{proj.Slug}, SessionRef: model.RunSessionRef(run2.ID),
	}
	isErr, text, parked2 := callTool(caller2, "request_clarification", map[string]any{
		"key": ticket2.Key, "questions": []any{"Plain question?"},
	})
	if isErr || parked2["parked"] != true {
		t.Fatalf("plain-string clarification: err=%v %s", isErr, text)
	}
	clar2, err := st.GetClarification(ctx, parked2["clarification_id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if len(clar2.Questions) != 1 || clar2.Questions[0].Question != "Plain question?" || len(clar2.Questions[0].Options) != 0 || clar2.RunID != run2.ID {
		t.Fatalf("plain-string clarification = %+v", clar2)
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
