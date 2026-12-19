package api

// A launching run's prompt carries the operator's latest messages on its
// ticket, against a real PostgreSQL when PROJECTS_TEST_DATABASE_URL is set.

import (
	"context"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/testdb"
)

func TestClaimPromptCarriesOperatorMessagesAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	proj, err := st.CreateProject(ctx, "opmsg", "OPM", "Operator messages", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: proj.ID, Title: "t", Status: model.StatusReady, SourceTrust: model.TrustInternal})
	if err != nil {
		t.Fatal(err)
	}
	post := func(trust model.TrustTier, text string) {
		t.Helper()
		if _, err := st.AppendMessage(ctx, model.ChannelMessage{
			OwnerType: model.OwnerTicket, OwnerID: tk.ID, Source: "web", AuthorDisplay: string(trust),
			TrustTier: trust, Content: text,
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond) // distinct created_at
	}
	srv := &InternalServer{store: st}
	run := model.AgentRun{ID: "r", TicketID: &tk.ID, Prompt: "the brief\n"}

	// No operator messages: the prompt is the brief.
	post(model.TrustInternal, "an agent's note")
	got := run
	srv.withOperatorMessages(ctx, &got)
	if got.Prompt != run.Prompt {
		t.Fatalf("prompt changed without operator messages: %q", got.Prompt)
	}

	post(model.TrustOperator, "first, oldest")
	post(model.TrustOperator, "second\nwith two lines")
	post(model.TrustInternal, "another agent note")
	post(model.TrustOperator, "third")
	post(model.TrustOperator, "fourth: use the ceph-block class, not ceph-rbd "+strings.Repeat("x", 2000))
	got = run
	srv.withOperatorMessages(ctx, &got)
	p := got.Prompt
	if !strings.HasPrefix(p, "the brief\n\n## The operator's latest messages") {
		t.Fatalf("section missing or misplaced: %q", p)
	}
	if strings.Contains(p, "first, oldest") || strings.Contains(p, "agent note") {
		t.Fatalf("older or non-operator messages included: %q", p)
	}
	i2, i3, i4 := strings.Index(p, "> second\n> with two lines"), strings.Index(p, "> third"), strings.Index(p, "> fourth: use the ceph-block")
	if i2 < 0 || i3 < i2 || i4 < i3 {
		t.Fatalf("want the last three, oldest first, quoted: %q", p)
	}
	if !strings.Contains(p, "[...] (full text: get_ticket)") || len(p) > 6000 {
		t.Fatalf("long message not clipped (len %d)", len(p))
	}
}
