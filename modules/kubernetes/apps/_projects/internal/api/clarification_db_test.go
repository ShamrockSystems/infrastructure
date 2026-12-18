package api

// Clarification answering API (INFRA-61) against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set: GET /api/v1/tickets/{key} exposes the
// structured question/options for the interactive card, and
// POST /api/v1/clarifications/{id}/answer records the operator's answer as a
// ticket message, marks the clarification answered and wakes the parked run.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

func openClarificationAPIDatabase(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	return ownSpecialRolesTestDatabase(t, ctx, url)
}

func TestClarificationAnswerAPIAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := openClarificationAPIDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)

	var opID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE subject = 'op'`).Scan(&opID); err != nil {
		t.Fatal(err)
	}
	opPrincipal, err := st.GetPrincipalByID(ctx, opID)
	if err != nil {
		t.Fatal(err)
	}
	opRole, err := st.GetVirtualRole(ctx, "operator")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, "clarify-api", "CLAPI", "Clarify API", "", &opID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "Ask on the web", Status: model.StatusReady, SourceTrust: model.TrustInternal,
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
	cl, err := st.CreateClarification(ctx, model.Clarification{
		ProjectID: proj.ID, TicketID: ticket.ID, RunID: run.ID, CreatedBy: opID,
		Questions: []model.ClarificationQuestion{
			{Question: "Which host?", Options: []string{"greennet", "hellebore0"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: proj.ID, OwnerKind: subscriptions.OwnerRun, RunID: run.ID, TicketID: ticket.ID,
		Filter:    subscriptions.Filter{Types: []string{events.TypeClarificationAnswered}, Project: proj.Slug, Ticket: ticket.Key, Source: events.SourceProjects, MinTrust: model.TrustOperator},
		ExpiresAt: time.Now().Add(time.Hour), Note: "operator answer on " + ticket.Key,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AttachClarificationSubscription(ctx, cl.ID, sub.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRunStatus(ctx, run.ID, model.RunIdle, "t1", "p1", 1, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetRun(ctx, run.ID); got.Status != model.RunWaiting {
		t.Fatalf("run did not park: %s", got.Status)
	}

	operator := auth.Caller{Principal: opPrincipal, Role: opRole, SessionRef: "web"}
	srv := &UIServer{store: st}

	// The ticket detail read carries the open clarification with options.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/tickets/"+ticket.Key, nil)
	getReq.SetPathValue("key", ticket.Key)
	getRec := httptest.NewRecorder()
	srv.handleGetTicket(getRec, getReq, operator)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET ticket = %d %s", getRec.Code, getRec.Body.String())
	}
	var detail struct {
		Clarifications []model.Clarification `json:"clarifications"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode ticket detail: %v (%s)", err, getRec.Body.String())
	}
	if len(detail.Clarifications) != 1 || detail.Clarifications[0].ID != cl.ID ||
		detail.Clarifications[0].Status != model.ClarificationOpen ||
		len(detail.Clarifications[0].Questions) != 1 ||
		len(detail.Clarifications[0].Questions[0].Options) != 2 || detail.Clarifications[0].Questions[0].Options[0] != "greennet" {
		t.Fatalf("ticket clarifications = %+v", detail.Clarifications)
	}

	postAnswer := func(c auth.Caller, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/clarifications/"+cl.ID+"/answer", bytes.NewBufferString(body))
		req.SetPathValue("id", cl.ID)
		rec := httptest.NewRecorder()
		srv.handleAnswerClarification(rec, req, c)
		return rec
	}

	// A read-only caller without discord:post_message is refused.
	viewer := auth.Caller{Principal: model.Principal{ID: "viewer", DisplayName: "Viewer"}, Role: model.VirtualRole{Name: "viewer"}, SessionRef: "web"}
	if rec := postAnswer(viewer, `{"answers":[{"question_id":"q1","answer":"greennet"}]}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer answer = %d %s", rec.Code, rec.Body.String())
	}
	// Missing answers are a 400.
	if rec := postAnswer(operator, `{"answers":[]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty answer = %d %s", rec.Code, rec.Body.String())
	}

	rec := postAnswer(operator, `{"answers":[{"question_id":"q1","answer":"GreenNet"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body.String())
	}
	var answerRes struct {
		Clarification model.Clarification  `json:"clarification"`
		Message       model.ChannelMessage `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answerRes); err != nil {
		t.Fatalf("decode answer response: %v (%s)", err, rec.Body.String())
	}
	if answerRes.Clarification.Status != model.ClarificationAnswered ||
		len(answerRes.Clarification.Answers) != 1 || answerRes.Clarification.Answers[0].Answer != "greennet" ||
		answerRes.Clarification.AnswerMessageID != answerRes.Message.ID {
		t.Fatalf("answer response clarification = %+v message = %+v", answerRes.Clarification, answerRes.Message)
	}
	if answerRes.Message.OwnerType != model.OwnerTicket || answerRes.Message.OwnerID != ticket.ID ||
		answerRes.Message.Source != "web" || answerRes.Message.TrustTier != model.TrustOperator ||
		!strings.Contains(answerRes.Message.Content, "Which host?") || !strings.Contains(answerRes.Message.Content, "greennet") {
		t.Fatalf("answer message = %+v", answerRes.Message)
	}
	msgs, _ := st.ListMessages(ctx, model.OwnerTicket, ticket.ID, 20)
	if len(msgs) != 1 || msgs[0].ID != answerRes.Message.ID {
		t.Fatalf("ticket messages = %+v", msgs)
	}
	if got, _ := st.GetRun(ctx, run.ID); got.Status != model.RunWaking {
		t.Fatalf("run after web answer = %s, want waking", got.Status)
	}
	steering, _ := st.ListRunSteering(ctx, run.ID)
	if len(steering) != 1 || steering[0].Kind != model.SteeringKindWake || !strings.Contains(steering[0].Message, "greennet") {
		t.Fatalf("wake steering = %+v", steering)
	}
	// Answering again is a 409 and posts nothing.
	if rec := postAnswer(operator, `{"answers":[{"question_id":"q1","answer":"hellebore0"}]}`); rec.Code != http.StatusConflict {
		t.Fatalf("second answer = %d %s", rec.Code, rec.Body.String())
	}
	msgs, _ = st.ListMessages(ctx, model.OwnerTicket, ticket.ID, 20)
	if len(msgs) != 1 {
		t.Fatalf("second answer added a message: %+v", msgs)
	}
}
