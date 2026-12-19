package api

// PR mergeability (INFRA-73) end to end through the runner endpoints, against
// a real PostgreSQL when PROJECTS_TEST_DATABASE_URL is set: the targets
// list, the store upsert, UNKNOWN keeping the previous state, the
// server-managed merge-conflict label and the
// github.pull_request.mergeability event.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/testdb"

	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

func TestPullRequestsAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	var changedTickets []string
	st.SetTicketsChangedHook(func(id string) { changedTickets = append(changedTickets, id) })

	proj, err := st.CreateProject(ctx, "prs", "PRS", "PRs", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repo := "https://github.com/Example/Repo.git"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repo}); err != nil {
		t.Fatal(err)
	}
	// A project without a repository is never probed.
	if _, err := st.CreateProject(ctx, "norepo", "NOR", "No repo", "", nil, "", ""); err != nil {
		t.Fatal(err)
	}

	mkTicket := func(title string, status model.TicketStatus, prURL string, labels ...string) model.Ticket {
		t.Helper()
		tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: title, Status: status, Labels: labels, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		if prURL != "" {
			if tk, err = st.UpdateTicket(ctx, tk.ID, store.UpdateTicketParams{PRURL: &prURL}, nil, "test"); err != nil {
				t.Fatal(err)
			}
		}
		return tk
	}
	pr1 := "https://github.com/Example/Repo/pull/1"
	review := mkTicket("in review", model.StatusInReview, pr1)
	sentBack := mkTicket("sent back", model.StatusReady, "https://github.com/example/repo/pull/2", "changes-requested")
	mkTicket("ready, no review", model.StatusReady, "https://github.com/example/repo/pull/3")
	mkTicket("in review, no PR", model.StatusInReview, "")
	// An agent can't create a ticket with the server-managed label.
	stripped := mkTicket("created with the label", model.StatusBacklog, "", model.LabelMergeConflict, "x")
	if slices.Contains(stripped.Labels, model.LabelMergeConflict) || !slices.Contains(stripped.Labels, "x") {
		t.Fatalf("create kept server label: %v", stripped.Labels)
	}

	srv := NewInternalServer(st, fakeWorkloadVerifier{}, nil, nil, nil, nil).Handler()
	post := func(path string, body any, dst any) int {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer fake")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if dst != nil && rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
				t.Fatalf("%s: %v: %s", path, err, rec.Body.String())
			}
		}
		return rec.Code
	}

	// Runner auth: no bearer, no access.
	{
		req := httptest.NewRequest(http.MethodPost, "/v1/runner/prs/targets", strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("targets without auth = %d", rec.Code)
		}
	}

	// Targets: in_review with a PR, and ready + changes-requested.
	var targets struct {
		Projects []model.PRProbeProject `json:"projects"`
	}
	if code := post("/v1/runner/prs/targets", map[string]any{}, &targets); code != http.StatusOK {
		t.Fatalf("targets = %d", code)
	}
	var keys []string
	for _, p := range targets.Projects {
		if p.Slug == "norepo" {
			t.Fatalf("project without a repo listed")
		}
		for _, tg := range p.Targets {
			keys = append(keys, tg.Key)
		}
	}
	if want := []string{review.Key, sentBack.Key}; !slices.Equal(keys, want) {
		t.Fatalf("targets %v, want %v", keys, want)
	}

	mergeEvents := func() []events.PullRequestMergeabilityData {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT data FROM events WHERE type = $1 ORDER BY seq`, events.TypeGithubPullRequestMergeability)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []events.PullRequestMergeabilityData
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var d events.PullRequestMergeabilityData
			if err := json.Unmarshal(raw, &d); err != nil {
				t.Fatal(err)
			}
			out = append(out, d)
		}
		return out
	}
	labels := func(id string) []string {
		t.Helper()
		tk, err := st.GetTicketByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return tk.Labels
	}
	report := func(rep model.PRReport) store.PRReportResult {
		t.Helper()
		var res store.PRReportResult
		if code := post("/v1/runner/prs", rep, &res); code != http.StatusOK {
			t.Fatalf("report = %d", code)
		}
		return res
	}
	obs := func(m model.Mergeable, files ...string) model.PRObservation {
		return model.PRObservation{
			TicketKey: review.Key, URL: pr1, Number: 1,
			HeadRef: "agent/" + strings.ToLower(review.Key), HeadSHA: "h1", BaseRef: "main", BaseSHA: "b1",
			Author: "app/shamrock-agents", Mergeable: m, ConflictFiles: files,
			GitHubLabels: []string{"ci:ready", "ci:ready", " "},
		}
	}

	// 1. UNKNOWN on first sight: the PR is known, nothing else.
	res := report(model.PRReport{Project: "prs", PRs: []model.PRObservation{obs(model.MergeableUnknown)}})
	if res.Recorded != 1 || len(res.Changes) != 0 {
		t.Fatalf("first unknown: %+v", res)
	}
	got, err := st.GetPullRequest(ctx, pr1)
	if err != nil || got.Mergeable != model.MergeableUnknown || got.CheckedAt != nil || got.TicketID != review.ID ||
		!slices.Equal(got.GitHubLabels, []string{"ci:ready"}) {
		t.Fatalf("first unknown row: %+v %v", got, err)
	}

	// 2. CONFLICTING: files sorted and deduplicated, the label added, one
	// event with reconciled:true.
	changedTickets = nil
	res = report(model.PRReport{Project: "prs", PRs: []model.PRObservation{obs(model.MergeableConflicting, "b.go", "AGENTS.md", "b.go")}})
	if len(res.Changes) != 1 || !res.Changes[0].Event || !res.Changes[0].LabelAdded || res.Changes[0].FilesCount != 2 {
		t.Fatalf("conflicting: %+v", res)
	}
	got, _ = st.GetPullRequest(ctx, "https://GITHUB.com/example/repo/pull/1/files")
	if got.Mergeable != model.MergeableConflicting || !slices.Equal(got.ConflictFiles, []string{"AGENTS.md", "b.go"}) ||
		!slices.Equal(got.GitHubLabels, []string{"ci:ready"}) ||
		got.ConflictSince == nil || got.CheckedAt == nil || got.HeadRef != "agent/"+strings.ToLower(review.Key) || got.Author != "app/shamrock-agents" {
		t.Fatalf("conflicting row: %+v", got)
	}
	// The project's stored PR rows are listed in one query for get_board.
	prs, err := st.ListPullRequestsForProject(ctx, "prs")
	if err != nil || len(prs) != 1 {
		t.Fatalf("ListPullRequestsForProject = %+v, %v", prs, err)
	}
	if listed, ok := prs[review.ID]; !ok || listed.Number != 1 || listed.GitHubLabels == nil ||
		!slices.Equal(listed.Summary().GitHubLabels, []string{"ci:ready"}) {
		t.Fatalf("listed PR row = %+v ok=%v", listed, ok)
	}
	since, checked := *got.ConflictSince, *got.CheckedAt
	if !slices.Contains(labels(review.ID), model.LabelMergeConflict) {
		t.Fatalf("label not added: %v", labels(review.ID))
	}
	if !slices.Contains(changedTickets, review.ID) {
		t.Fatalf("tickets-changed hook not called")
	}
	evs := mergeEvents()
	if len(evs) != 1 || evs[0] != (events.PullRequestMergeabilityData{
		Number: 1, Mergeable: "CONFLICTING", Previous: "UNKNOWN", HeadSHA: "h1", BaseSHA: "b1", FilesCount: 2, Reconciled: true,
	}) {
		t.Fatalf("events: %+v", evs)
	}
	var subject, ticketID, source string
	if err := pool.QueryRow(ctx, `SELECT subject, ticket_id, source FROM events WHERE type = $1`, events.TypeGithubPullRequestMergeability).
		Scan(&subject, &ticketID, &source); err != nil || subject != review.Key || ticketID != review.ID || source != events.SourceGitHub {
		t.Fatalf("event envelope: %q %q %q %v", subject, ticketID, source, err)
	}

	// 3. The same state again: no event, no label change, conflict_since kept.
	time.Sleep(10 * time.Millisecond)
	res = report(model.PRReport{Project: "prs", PRs: []model.PRObservation{obs(model.MergeableConflicting, "AGENTS.md", "b.go")}})
	if len(res.Changes) != 0 || len(mergeEvents()) != 1 {
		t.Fatalf("unchanged: %+v", res)
	}
	got, _ = st.GetPullRequest(ctx, pr1)
	if !got.ConflictSince.Equal(since) || !got.CheckedAt.After(checked) {
		t.Fatalf("unchanged row times: since %v/%v checked %v/%v", got.ConflictSince, since, got.CheckedAt, checked)
	}
	checked = *got.CheckedAt

	// 4. UNKNOWN keeps the previous state (and its check time), while the
	// GitHub labels still follow the probe (sorted and deduplicated).
	unknownObs := obs(model.MergeableUnknown)
	unknownObs.GitHubLabels = []string{"needs-rebase", "ci:ready", "needs-rebase"}
	res = report(model.PRReport{Project: "prs", PRs: []model.PRObservation{unknownObs}})
	got, _ = st.GetPullRequest(ctx, pr1)
	if len(res.Changes) != 0 || got.Mergeable != model.MergeableConflicting || len(got.ConflictFiles) != 2 ||
		!slices.Equal(got.GitHubLabels, []string{"ci:ready", "needs-rebase"}) ||
		!got.CheckedAt.Equal(checked) || !slices.Contains(labels(review.ID), model.LabelMergeConflict) || len(mergeEvents()) != 1 {
		t.Fatalf("unknown changed state: %+v %+v", res, got)
	}

	// 5. Other files: an event, conflict_since kept.
	res = report(model.PRReport{Project: "prs", PRs: []model.PRObservation{obs(model.MergeableConflicting, "AGENTS.md")}})
	got, _ = st.GetPullRequest(ctx, pr1)
	if len(res.Changes) != 1 || !res.Changes[0].Event || res.Changes[0].LabelAdded || len(mergeEvents()) != 2 || !got.ConflictSince.Equal(since) {
		t.Fatalf("files changed: %+v %+v", res, got)
	}

	// 6. Agents' label edits keep the server-managed label as it is.
	if _, err := st.UpdateTicket(ctx, review.ID, store.UpdateTicketParams{Labels: []string{"review-approved"}, HasLabels: true}, nil, "worker"); err != nil {
		t.Fatal(err)
	}
	if l := labels(review.ID); !slices.Equal(l, []string{"review-approved", model.LabelMergeConflict}) {
		t.Fatalf("agent edit dropped the server label: %v", l)
	}
	if _, err := st.UpdateTicket(ctx, sentBack.ID, store.UpdateTicketParams{Labels: []string{"changes-requested", model.LabelMergeConflict}, HasLabels: true}, nil, "worker"); err != nil {
		t.Fatal(err)
	}
	if l := labels(sentBack.ID); slices.Contains(l, model.LabelMergeConflict) {
		t.Fatalf("agent edit added the server label: %v", l)
	}

	// 7. MERGEABLE: the label goes, an event, conflict_since cleared, attempts
	// reset, and merge-conflict-manual cleared with its manual reason.
	if _, err := pool.Exec(ctx, `
		UPDATE pull_requests SET attempts=2, last_attempt_head='oldhead', last_attempt_base='oldbase',
		  last_attempt_run_id='oldrun', manual_reason='fix failed' WHERE pr_url=$1
	`, model.CanonicalPRURL(pr1)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTicket(ctx, review.ID, store.UpdateTicketParams{Labels: []string{"review-approved", model.LabelMergeConflictManual}, HasLabels: true}, nil, "worker"); err != nil {
		t.Fatal(err)
	}
	res = report(model.PRReport{Project: "prs", PRs: []model.PRObservation{obs(model.MergeableMergeable)}})
	got, _ = st.GetPullRequest(ctx, pr1)
	evs = mergeEvents()
	if len(res.Changes) != 1 || !res.Changes[0].LabelRemoved || !res.Changes[0].ManualLabelRemoved ||
		got.ConflictSince != nil || len(got.ConflictFiles) != 0 ||
		got.Attempts != 0 || got.LastAttemptHead != "" || got.LastAttemptBase != "" || got.LastAttemptRunID != "" || got.ManualReason != "" ||
		len(evs) != 3 || evs[2].Mergeable != "MERGEABLE" || evs[2].Previous != "CONFLICTING" || evs[2].FilesCount != 0 {
		t.Fatalf("mergeable: %+v %+v %+v", res, got, evs)
	}
	if l := labels(review.ID); !slices.Equal(l, []string{"review-approved"}) {
		t.Fatalf("label not removed: %v", l)
	}

	// 8. Skips: a ticket whose pr_url is another PR, a ticket of another
	// project, a missing ticket. Nothing is stored for them.
	res = report(model.PRReport{Project: "prs", PRs: []model.PRObservation{
		{TicketKey: sentBack.Key, URL: "https://github.com/example/repo/pull/9", Number: 9, Mergeable: model.MergeableConflicting, ConflictFiles: []string{"x"}},
		{TicketKey: "NOR-1", URL: "https://github.com/example/repo/pull/10", Number: 10, Mergeable: model.MergeableConflicting},
		{TicketKey: "PRS-99", URL: "https://github.com/example/repo/pull/11", Number: 11, Mergeable: model.MergeableConflicting},
	}})
	if res.Recorded != 0 || len(res.Skipped) != 3 {
		t.Fatalf("skips: %+v", res)
	}
	if _, err := st.GetPullRequest(ctx, "https://github.com/example/repo/pull/9"); err != store.ErrNotFound {
		t.Fatalf("skipped PR stored: %v", err)
	}

	// 9. A closed PR is forgotten and its labels removed, queue-failed
	// included: a closed PR is out of the queue, merged or not.
	pr2 := "https://github.com/example/repo/pull/2"
	report(model.PRReport{Project: "prs", PRs: []model.PRObservation{{
		TicketKey: sentBack.Key, URL: pr2, Number: 2, Mergeable: model.MergeableConflicting, ConflictFiles: []string{"x"},
	}}})
	if !slices.Contains(labels(sentBack.ID), model.LabelMergeConflict) {
		t.Fatalf("sent-back ticket not labelled")
	}
	if _, _, err := st.SetQueueFailedLabel(ctx, sentBack.ID, true); err != nil {
		t.Fatal(err)
	}
	res = report(model.PRReport{Project: "prs", PRs: []model.PRObservation{}, Closed: []string{pr2 + "/"}})
	if len(res.Changes) != 1 || !res.Changes[0].LabelRemoved || !res.Changes[0].QueueLabelRemoved ||
		slices.Contains(labels(sentBack.ID), model.LabelMergeConflict) || slices.Contains(labels(sentBack.ID), model.LabelQueueFailed) {
		t.Fatalf("closed: %+v %v", res, labels(sentBack.ID))
	}
	if _, err := st.GetPullRequest(ctx, pr2); err != store.ErrNotFound {
		t.Fatalf("closed PR kept: %v", err)
	}

	// 10. A ticket that closes while conflicting loses the label on the next
	// report, even an empty one.
	report(model.PRReport{Project: "prs", PRs: []model.PRObservation{obs(model.MergeableConflicting, "AGENTS.md")}})
	if !slices.Contains(labels(review.ID), model.LabelMergeConflict) {
		t.Fatalf("relabel failed")
	}
	if _, err := st.TransitionTicket(ctx, review.ID, model.StatusInReview, model.StatusDone, "", nil, "system"); err != nil {
		t.Fatal(err)
	}
	res = report(model.PRReport{Project: "prs", PRs: []model.PRObservation{}})
	if len(res.Changes) != 1 || !res.Changes[0].LabelRemoved || slices.Contains(labels(review.ID), model.LabelMergeConflict) {
		t.Fatalf("done ticket kept label: %+v %v", res, labels(review.ID))
	}
	if pr, err := st.GetPullRequestForTicket(ctx, review.ID); err != nil || pr.PRURL != model.CanonicalPRURL(pr1) {
		t.Fatalf("pr for ticket: %+v %v", pr, err)
	}

	// Unknown project.
	if code := post("/v1/runner/prs", model.PRReport{Project: "nope"}, nil); code != http.StatusNotFound {
		t.Fatalf("unknown project = %d", code)
	}
}
