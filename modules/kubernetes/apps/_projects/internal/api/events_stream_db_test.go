package api

// The Events page's API (INFRA-37-I) against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set: latest/older pages of the log, the SSE
// live tail fed by the events.Hub's LISTEN, the board's waiting projection,
// and the operator's subscription cancel (project:manage, conflict, and
// waking a parked run whose last wait it was).

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

func TestEventsUIAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownGitHubWebhookTestDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)

	human, err := st.CreatePrincipal(ctx, model.Principal{
		Kind: model.PrincipalHuman, Issuer: "https://id.example/realms/test", Subject: "op-events",
		DisplayName: "Operator", TrustTier: model.TrustOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, "events-ui", "EVUI", "Events UI", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: proj.ID, Title: "waits", Status: model.StatusReady, SourceTrust: model.TrustInternal})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: proj.ID, Title: "second", Status: model.StatusBacklog, SourceTrust: model.TrustInternal}); err != nil {
		t.Fatal(err)
	}
	operator := auth.Caller{Principal: human, Role: model.VirtualRole{Name: "operator", Capabilities: []string{model.CapProjectManage}}, SessionRef: "web"}
	viewer := auth.Caller{Principal: human, Role: model.VirtualRole{Name: "viewer"}, SessionRef: "web"}

	hub := events.NewHub(pool)
	hubCtx, stopHub := context.WithCancel(ctx)
	defer stopHub()
	go hub.Run(hubCtx)
	ui := &UIServer{store: st}
	ui.SetEventHub(hub)

	// Latest page and the older page before it, both in seq order.
	all, _, err := st.ListEvents(ctx, store.EventFilter{Project: proj.Slug, Limit: 100})
	if err != nil || len(all) < 2 {
		t.Fatalf("seed events: %d %v", len(all), err)
	}
	latest, cursor, err := st.ListEvents(ctx, store.EventFilter{Project: proj.Slug, Latest: true, Limit: 1})
	if err != nil || len(latest) != 1 || latest[0].Seq != all[len(all)-1].Seq || cursor != latest[0].Seq {
		t.Fatalf("latest page: %+v cursor=%d %v", latest, cursor, err)
	}
	older, _, err := st.ListEvents(ctx, store.EventFilter{Project: proj.Slug, BeforeSeq: latest[0].Seq, Limit: 100})
	if err != nil || len(older) != len(all)-1 {
		t.Fatalf("older page: %d of %d %v", len(older), len(all), err)
	}
	for i := 1; i < len(older); i++ {
		if older[i].Seq <= older[i-1].Seq {
			t.Fatalf("older page out of order: %d then %d", older[i-1].Seq, older[i].Seq)
		}
	}

	// latest=1 with nothing matching answers the head as the cursor.
	rec := httptest.NewRecorder()
	ui.handleListEvents(rec, httptest.NewRequest(http.MethodGet, "/api/v1/events?latest=1&type=nothing.matches", nil), operator)
	var page struct {
		Events []events.Event `json:"events"`
		Cursor int64          `json:"cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Events) != 0 || page.Cursor < all[len(all)-1].Seq {
		t.Fatalf("empty latest page: %s", rec.Body.String())
	}

	// The live tail: connect at the head, then a ticket update arrives.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ui.handleEventStream(w, r, operator)
	}))
	defer srv.Close()
	reqCtx, cancelReq := context.WithTimeout(ctx, 15*time.Second)
	defer cancelReq()
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, srv.URL+"/?project="+proj.Slug+"&type=ticket.*", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	lines := bufio.NewScanner(resp.Body)
	// Wait for the preamble so the stream has subscribed before we write.
	for lines.Scan() && lines.Text() != "" {
	}
	title := "renamed while tailing"
	if _, err := st.UpdateTicket(ctx, tk.ID, store.UpdateTicketParams{Title: &title}, &human.ID, "operator"); err != nil {
		t.Fatal(err)
	}
	var gotID, gotData string
	for lines.Scan() {
		l := lines.Text()
		if v, ok := strings.CutPrefix(l, "id: "); ok {
			gotID = v
		}
		if v, ok := strings.CutPrefix(l, "data: "); ok {
			gotData = v
			break
		}
	}
	var streamed events.Event
	if err := json.Unmarshal([]byte(gotData), &streamed); err != nil || streamed.Type != events.TypeTicketUpdated || gotID == "" {
		t.Fatalf("streamed event: id=%q data=%q err=%v", gotID, gotData, err)
	}
	cancelReq()

	// A parked run: its wait shows on the board and on the run.
	run, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &tk.ID, AssumedRole: "worker", Backend: "pi:test", Prompt: "x", Status: model.RunWorking})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: proj.ID, OwnerKind: subscriptions.OwnerRun, RunID: run.ID,
		Filter:    subscriptions.Filter{Types: []string{"github.check_suite.completed"}, Ticket: tk.Key},
		ExpiresAt: time.Now().Add(time.Hour), Note: "CI on my PR",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyRunnerStatus(ctx, run.ID, model.RunWaiting, "", "", 1, ""); err != nil {
		t.Fatal(err)
	}
	board, err := st.ListTickets(ctx, proj.Slug, "", "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	var onBoard model.Ticket
	for _, b := range board {
		if b.ID == tk.ID {
			onBoard = b
		}
	}
	if onBoard.WaitingOn != "CI on my PR" || onBoard.WaitUntil == nil {
		t.Fatalf("board ticket wait: %q %v", onBoard.WaitingOn, onBoard.WaitUntil)
	}

	// Cancel: a viewer may not, the operator may, a second cancel conflicts.
	cancel := func(c auth.Caller) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/subscriptions/"+sub.ID+"/cancel", nil)
		r.SetPathValue("id", sub.ID)
		w := httptest.NewRecorder()
		ui.handleCancelSubscription(w, r, c)
		return w
	}
	if w := cancel(viewer); w.Code != http.StatusForbidden {
		t.Fatalf("viewer cancel: %d %s", w.Code, w.Body.String())
	}
	if w := cancel(operator); w.Code != http.StatusOK {
		t.Fatalf("operator cancel: %d %s", w.Code, w.Body.String())
	}
	if w := cancel(operator); w.Code != http.StatusConflict {
		t.Fatalf("second cancel: %d %s", w.Code, w.Body.String())
	}
	got, err := st.GetSubscription(ctx, sub.ID)
	if err != nil || got.Status != subscriptions.StatusCancelled {
		t.Fatalf("subscription after cancel: %+v %v", got, err)
	}
	woken, err := st.GetRun(ctx, run.ID)
	if err != nil || woken.Status != model.RunWaking || woken.WaitingOn != "" {
		t.Fatalf("run after cancel: %s %q %v", woken.Status, woken.WaitingOn, err)
	}
	steer, err := st.ListRunSteering(ctx, run.ID)
	if err != nil || len(steer) != 1 || steer[0].Kind != "wake" || !strings.Contains(steer[0].Message, events.TypeWaitCancelled) {
		t.Fatalf("wake steering: %+v %v", steer, err)
	}
	cancelled, _, err := st.ListEvents(ctx, store.EventFilter{TicketKey: tk.Key, Types: []string{"wait.cancelled"}})
	if err != nil || len(cancelled) != 1 || cancelled[0].RunID != run.ID || cancelled[0].ActorPrincipalID != human.ID {
		t.Fatalf("wait.cancelled event: %+v %v", cancelled, err)
	}

	// Cancelling a rule subscription also disables the rule for the project,
	// so the reconciler does not recreate it.
	rules := []string{model.EventRuleReviewOnInReview}
	proj, err = st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{EventRules: &rules})
	if err != nil {
		t.Fatal(err)
	}
	if err := orchestration.SyncProjectRules(ctx, st, proj, time.Now()); err != nil {
		t.Fatal(err)
	}
	open, err := st.ListSubscriptions(ctx, store.ListSubscriptionsFilter{Project: proj.Slug, Status: subscriptions.StatusOpen, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var ruleSub subscriptions.Subscription
	for _, s := range open {
		if s.OwnerKind == subscriptions.OwnerRule {
			ruleSub = s
		}
	}
	if ruleSub.ID == "" {
		t.Fatal("sync created no rule subscription")
	}
	rr := httptest.NewRequest(http.MethodPost, "/api/v1/subscriptions/"+ruleSub.ID+"/cancel", nil)
	rr.SetPathValue("id", ruleSub.ID)
	rw := httptest.NewRecorder()
	ui.handleCancelSubscription(rw, rr, operator)
	if rw.Code != http.StatusOK {
		t.Fatalf("operator cancel rule: %d %s", rw.Code, rw.Body.String())
	}
	projAfter, err := st.GetProjectBySlug(ctx, proj.Slug)
	if err != nil || len(projAfter.EventRules) != 0 {
		t.Fatalf("project event_rules after rule cancel = %#v, %v", projAfter.EventRules, err)
	}
	ruleAfter, err := st.GetSubscription(ctx, ruleSub.ID)
	if err != nil || ruleAfter.Status != subscriptions.StatusCancelled {
		t.Fatalf("rule subscription after cancel = %+v, %v", ruleAfter, err)
	}
}
