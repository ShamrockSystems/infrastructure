package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/testdb"
)

// A merged PR whose pull_request.closed webhook was lost: the probe's report
// lists it under merged, and the server closes the ticket as the webhook
// would have.
func TestProbeClosesMergedTicketsAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	mkProject := func(slug, prefix string) model.Project {
		p, err := st.CreateProject(ctx, slug, prefix, slug, "", nil, "", "")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	proj, other := mkProject("merged", "MRG"), mkProject("other", "OTH")
	mkTicket := func(p model.Project, prURL string) model.Ticket {
		tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: p.ID, Title: "t", Status: model.StatusInReview, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		if tk, err = st.UpdateTicket(ctx, tk.ID, store.UpdateTicketParams{PRURL: &prURL}, nil, "test"); err != nil {
			t.Fatal(err)
		}
		return tk
	}
	merged := mkTicket(proj, "https://github.com/Example/Repo/pull/11")
	otherPR := mkTicket(proj, "https://github.com/Example/Repo/pull/12")
	foreign := mkTicket(other, "https://github.com/Example/Repo/pull/13")

	srv := NewInternalServer(st, fakeWorkloadVerifier{}, nil, nil, lifecycle.New(st, nil), nil).Handler()
	b, _ := json.Marshal(model.PRReport{
		Project: proj.Slug,
		PRs:     []model.PRObservation{},
		Closed:  []string{merged.PRURL},
		Merged: []model.PRMerged{
			{TicketKey: merged.Key, PRURL: merged.PRURL},
			// The ticket carries another PR: not this one's to close.
			{TicketKey: otherPR.Key, PRURL: "https://github.com/Example/Repo/pull/99"},
			// Another project's ticket: ignored.
			{TicketKey: foreign.Key, PRURL: foreign.PRURL},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/runner/prs", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer fake")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("report = %d: %s", rec.Code, rec.Body.String())
	}
	for _, c := range []struct {
		tk   model.Ticket
		want model.TicketStatus
	}{
		{merged, model.StatusDone},
		{otherPR, model.StatusInReview},
		{foreign, model.StatusInReview},
	} {
		got, err := st.GetTicketByID(ctx, c.tk.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != c.want {
			t.Fatalf("%s: status %s, want %s", c.tk.Key, got.Status, c.want)
		}
	}
}
