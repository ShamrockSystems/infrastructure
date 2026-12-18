package store_test

// DB-gated tests for opt-in stacked dependencies (INFRA-148, sub-ticket 1 of
// INFRA-143). Runs against PostgreSQL when PROJECTS_TEST_DATABASE_URL is set,
// creating a throwaway database beside that URL like ticket_links_db_test.go.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/workspace"
)

func newStackedDepsStore(t *testing.T) (context.Context, *store.Store, *pgxpool.Pool, model.Project) {
	t.Helper()
	ctx, st, pool := newTicketLinksStore(t)
	st.StackedDispatch = true
	proj, err := st.CreateProject(ctx, "stacked-test", "STK", "Stacked deps test", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE projects SET repo_url = $2, base_branch = 'main' WHERE id = $1`, proj.ID, "https://github.com/ShamrockSystems/infrastructure"); err != nil {
		t.Fatal(err)
	}
	proj.RepoURL = "https://github.com/ShamrockSystems/infrastructure"
	proj.BaseBranch = "main"
	return ctx, st, pool, proj
}

func mkStackedTicket(t *testing.T, ctx context.Context, st *store.Store, projectID, title string, status model.TicketStatus) model.Ticket {
	t.Helper()
	return mkTestTicket(t, ctx, st, projectID, title, status)
}

func probeOpenPR(t *testing.T, ctx context.Context, st *store.Store, proj model.Project, tk model.Ticket, number int, baseRef string, opts ...func(*model.PRObservation)) string {
	t.Helper()
	prURL := fmt.Sprintf("https://github.com/ShamrockSystems/infrastructure/pull/%d", number)
	if tk.PRURL != prURL {
		if _, err := st.UpdateTicket(ctx, tk.ID, store.UpdateTicketParams{PRURL: &prURL}, nil, "test"); err != nil {
			t.Fatal(err)
		}
	}
	obs := model.PRObservation{
		TicketKey: tk.Key,
		URL:       prURL,
		Number:    number,
		HeadRef:   workspace.BranchFor(tk.Key, ""),
		HeadSHA:   fmt.Sprintf("deadbeef%04d", number),
		BaseRef:   baseRef,
		BaseSHA:   "0123456789ab",
		Author:    "app/shamrock-agents",
		Mergeable: model.MergeableMergeable,
	}
	for _, fn := range opts {
		fn(&obs)
	}
	if _, err := st.RecordPullRequests(ctx, model.PRReport{Project: proj.Slug, PRs: []model.PRObservation{obs}}); err != nil {
		t.Fatal(err)
	}
	return prURL
}

func getTicketMsgs(t *testing.T, ctx context.Context, st *store.Store, ticketID string) []string {
	t.Helper()
	msgs, err := st.ListMessages(ctx, model.OwnerTicket, ticketID, 50)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Content)
	}
	return out
}

func hasMsgContaining(msgs []string, substr string) bool {
	for _, m := range msgs {
		if strings.Contains(m, substr) {
			return true
		}
	}
	return false
}

func auditStackedCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ticketID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM ticket_events
		WHERE ticket_id = $1 AND kind = 'updated' AND payload->'changes' ? 'stacked_dependency'
	`, ticketID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestStackedDepsSchemaAndIndexes(t *testing.T) {
	ctx, st, pool, proj := newStackedDepsStore(t)

	for _, col := range []struct{ table, name string }{
		{"ticket_dependencies", "stacked"},
		{"ticket_dependencies", "stack_base_pr_url"},
		{"ticket_dependencies", "stack_base_ref"},
		{"ticket_dependencies", "stack_link_status"},
		{"ticket_dependencies", "stack_link_error"},
		{"ticket_dependencies", "stack_link_attempts"},
		{"ticket_dependencies", "stack_created_by"},
		{"ticket_dependencies", "stack_created_at"},
		{"agent_runs", "base_branch"},
		{"agent_runs", "stack_blocker_key"},
		{"agent_runs", "stack_blocker_pr_url"},
	} {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_name = $1 AND column_name = $2)
		`, col.table, col.name).Scan(&exists); err != nil || !exists {
			t.Fatalf("column %s.%s missing: exists=%v err=%v", col.table, col.name, exists, err)
		}
	}

	for _, idx := range []string{
		"idx_ticket_dependencies_stacked_ticket",
		"idx_ticket_dependencies_stacked_blocker",
	} {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM pg_indexes WHERE tablename = 'ticket_dependencies' AND indexname = $1 AND indexdef ILIKE '%WHERE stacked%')
		`, idx).Scan(&exists); err != nil || !exists {
			t.Fatalf("partial unique index %s missing: exists=%v err=%v", idx, exists, err)
		}
	}

	// Direct SQL linearity enforcement: duplicate outgoing or incoming stacked
	// edges fail with unique_violation (23505).
	a := mkStackedTicket(t, ctx, st, proj.ID, "a", model.StatusInReview)
	b := mkStackedTicket(t, ctx, st, proj.ID, "b", model.StatusReady)
	c := mkStackedTicket(t, ctx, st, proj.ID, "c", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, b.ID, a.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddTicketDependency(ctx, c.ID, a.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddTicketDependency(ctx, c.ID, b.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE ticket_dependencies SET stacked = true WHERE ticket_id = $1 AND blocker_id = $2`, b.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	_, forkErr := pool.Exec(ctx, `UPDATE ticket_dependencies SET stacked = true WHERE ticket_id = $1 AND blocker_id = $2`, c.ID, a.ID)
	var pgErr *pgconn.PgError
	if !errors.As(forkErr, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("expected 23505 fork violation, got %v", forkErr)
	}
	if _, err := pool.Exec(ctx, `UPDATE ticket_dependencies SET stacked = true WHERE ticket_id = $1 AND blocker_id = $2`, c.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	_, fanInErr := pool.Exec(ctx, `UPDATE ticket_dependencies SET stacked = true WHERE ticket_id = $1 AND blocker_id = $2`, c.ID, a.ID)
	if !errors.As(fanInErr, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("expected 23505 fan-in violation, got %v", fanInErr)
	}
}

func TestSetDependencyStackedValidationMatrix(t *testing.T) {
	ctx, st, pool, proj := newStackedDepsStore(t)
	otherProj, err := st.CreateProject(ctx, "stacked-other", "STO", "Other", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE projects SET repo_url = $2, base_branch = 'main' WHERE id = $1`, otherProj.ID, "https://github.com/ShamrockSystems/other"); err != nil {
		t.Fatal(err)
	}
	noRepoProj, err := st.CreateProject(ctx, "stacked-norepo", "SNR", "No repo", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	// Feature flag off blocks enabling, allows disabling.
	st.StackedDispatch = false
	a := mkStackedTicket(t, ctx, st, proj.ID, "blocker-a", model.StatusInReview)
	b := mkStackedTicket(t, ctx, st, proj.ID, "dep-b", model.StatusReady)
	probeOpenPR(t, ctx, st, proj, a, 10, "main")
	if _, err := st.AddTicketDependency(ctx, b.ID, a.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, b.ID, a.Key, true, nil, "orchestrator"); !errors.Is(err, store.ErrStackedDispatchDisabled) {
		t.Fatalf("expected ErrStackedDispatchDisabled, got %v", err)
	}
	st.StackedDispatch = true

	// Missing edge, self-edge, cross-project.
	unlinked := mkStackedTicket(t, ctx, st, proj.ID, "unlinked", model.StatusReady)
	if _, err := st.SetDependencyStacked(ctx, unlinked.ID, a.Key, true, nil, "orchestrator"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing edge = %v, want ErrNotFound", err)
	}
	if _, err := st.SetDependencyStacked(ctx, a.ID, a.Key, true, nil, "orchestrator"); !errors.Is(err, store.ErrSelfRelation) {
		t.Fatalf("self edge = %v, want ErrSelfRelation", err)
	}
	otherTk := mkStackedTicket(t, ctx, st, otherProj.ID, "other", model.StatusInReview)
	if _, err := st.SetDependencyStacked(ctx, b.ID, otherTk.Key, true, nil, "orchestrator"); !errors.Is(err, store.ErrCrossProject) {
		t.Fatalf("cross project = %v, want ErrCrossProject", err)
	}

	// Project without repo_url.
	nrA := mkStackedTicket(t, ctx, st, noRepoProj.ID, "nr-a", model.StatusInReview)
	nrB := mkStackedTicket(t, ctx, st, noRepoProj.ID, "nr-b", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, nrB.ID, nrA.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, nrB.ID, nrA.Key, true, nil, "orchestrator"); !errors.Is(err, store.ErrStackValidation) {
		t.Fatalf("no repo_url = %v, want ErrStackValidation", err)
	}

	// Closed tickets rejected.
	doneA := mkStackedTicket(t, ctx, st, proj.ID, "done-a", model.StatusReady)
	doneB := mkStackedTicket(t, ctx, st, proj.ID, "done-b", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, doneB.ID, doneA.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTicketSystem(ctx, doneA.ID, model.StatusReady, model.StatusDone, "", nil, "system"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, doneB.ID, doneA.Key, true, nil, "orchestrator"); !errors.Is(err, store.ErrTicketClosed) {
		t.Fatalf("closed blocker = %v, want ErrTicketClosed", err)
	}

	// Blocker not in_review.
	readyBlk := mkStackedTicket(t, ctx, st, proj.ID, "ready-blk", model.StatusReady)
	depR := mkStackedTicket(t, ctx, st, proj.ID, "dep-r", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, depR.ID, readyBlk.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, depR.ID, readyBlk.Key, true, nil, "orchestrator"); !errors.Is(err, store.ErrStackValidation) {
		t.Fatalf("blocker ready = %v, want ErrStackValidation", err)
	}

	// Blocker PR failure modes: missing URL, unprobed, draft, cross-repo, wrong author, wrong head, conflicting, wrong base, wrong stack trunk.
	cases := []struct {
		name string
		mod  func(blk model.Ticket, num int)
		want string
	}{
		{"no pr url", func(blk model.Ticket, _ int) {}, "no pull request"},
		{"unprobed pr", func(blk model.Ticket, num int) {
			u := fmt.Sprintf("https://github.com/ShamrockSystems/infrastructure/pull/%d", num)
			if _, err := st.UpdateTicket(ctx, blk.ID, store.UpdateTicketParams{PRURL: &u}, nil, "test"); err != nil {
				t.Fatal(err)
			}
		}, "not been probed"},
		{"draft pr", func(blk model.Ticket, num int) {
			probeOpenPR(t, ctx, st, proj, blk, num, "main", func(o *model.PRObservation) { o.Draft = true })
		}, "draft"},
		{"cross-repo pr", func(blk model.Ticket, num int) {
			probeOpenPR(t, ctx, st, proj, blk, num, "main", func(o *model.PRObservation) { o.CrossRepo = true })
		}, "another repository"},
		{"wrong author", func(blk model.Ticket, num int) {
			probeOpenPR(t, ctx, st, proj, blk, num, "main", func(o *model.PRObservation) { o.Author = "operator" })
		}, "app/shamrock-agents"},
		{"wrong head branch", func(blk model.Ticket, num int) {
			probeOpenPR(t, ctx, st, proj, blk, num, "main", func(o *model.PRObservation) { o.HeadRef = "feature/nope" })
		}, "head branch"},
		{"conflicting pr", func(blk model.Ticket, num int) {
			probeOpenPR(t, ctx, st, proj, blk, num, "main", func(o *model.PRObservation) {
				o.Mergeable = model.MergeableConflicting
				o.ConflictFiles = []string{"a.nix"}
			})
		}, "conflicting"},
		{"wrong base branch", func(blk model.Ticket, num int) {
			probeOpenPR(t, ctx, st, proj, blk, num, "release/1")
		}, "expected \"main\""},
		{"wrong github stack trunk", func(blk model.Ticket, num int) {
			probeOpenPR(t, ctx, st, proj, blk, num, "main", func(o *model.PRObservation) {
				o.StackKnown = true
				o.Stack = &model.PRStack{Number: 55, Position: 1, Size: 1, BaseRef: "release/1"}
			})
		}, "GitHub stack #55"},
		{"changes-requested label", func(blk model.Ticket, num int) {
			probeOpenPR(t, ctx, st, proj, blk, num, "main")
			if _, err := st.UpdateTicket(ctx, blk.ID, store.UpdateTicketParams{Labels: []string{"changes-requested"}, HasLabels: true}, nil, "test"); err != nil {
				t.Fatal(err)
			}
		}, "changes-requested"},
	}
	for i, tc := range cases {
		blk := mkStackedTicket(t, ctx, st, proj.ID, "blk-"+tc.name, model.StatusInReview)
		dep := mkStackedTicket(t, ctx, st, proj.ID, "dep-"+tc.name, model.StatusReady)
		if _, err := st.AddTicketDependency(ctx, dep.ID, blk.Key, nil, "orchestrator"); err != nil {
			t.Fatal(err)
		}
		tc.mod(blk, 100+i)
		_, err := st.SetDependencyStacked(ctx, dep.ID, blk.Key, true, nil, "orchestrator")
		if !errors.Is(err, store.ErrStackValidation) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("case %s: err=%v, want ErrStackValidation containing %q", tc.name, err, tc.want)
		}
	}

	// Foreign trust check: without swarm-eligible refused; with swarm-eligible allowed.
	fBlk := mkStackedTicket(t, ctx, st, proj.ID, "foreign-blk", model.StatusInReview)
	probeOpenPR(t, ctx, st, proj, fBlk, 200, "main")
	fDep, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "foreign-dep", Status: model.StatusReady, SourceTrust: model.TrustForeign,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddTicketDependency(ctx, fDep.ID, fBlk.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, fDep.ID, fBlk.Key, true, nil, "orchestrator"); !errors.Is(err, store.ErrStackValidation) || !strings.Contains(err.Error(), "swarm-eligible") {
		t.Fatalf("foreign without swarm-eligible: err=%v", err)
	}
	if _, err := st.UpdateTicket(ctx, fDep.ID, store.UpdateTicketParams{Labels: []string{"swarm-eligible"}, HasLabels: true}, nil, "operator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, fDep.ID, fBlk.Key, true, nil, "orchestrator"); err != nil {
		t.Fatalf("foreign with swarm-eligible refused: %v", err)
	}

	// Dependent already has open PR targeting main.
	pDep := mkStackedTicket(t, ctx, st, proj.ID, "dep-has-pr", model.StatusReady)
	probeOpenPR(t, ctx, st, proj, pDep, 201, "main")
	if _, err := st.AddTicketDependency(ctx, pDep.ID, a.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, pDep.ID, a.Key, true, nil, "orchestrator"); !errors.Is(err, store.ErrStackValidation) || !strings.Contains(err.Error(), "already has an open PR") {
		t.Fatalf("dependent with open PR on main: err=%v", err)
	}

	// Happy path + idempotency.
	got, err := st.SetDependencyStacked(ctx, b.ID, a.Key, true, nil, "orchestrator")
	if err != nil {
		t.Fatalf("valid SetDependencyStacked failed: %v", err)
	}
	if got.DependencyBlocked {
		t.Fatalf("expected satisfied stacked dependent not to be dependency_blocked: %+v", got)
	}
	if len(got.BlockedBy) != 1 || !got.BlockedBy[0].Stacked || !got.BlockedBy[0].StackSatisfied || got.BlockedBy[0].Resolved {
		t.Fatalf("unexpected blocked_by metadata: %+v", got.BlockedBy)
	}
	if _, err := st.SetDependencyStacked(ctx, b.ID, a.Key, true, nil, "orchestrator"); err != nil {
		t.Fatalf("idempotent SetDependencyStacked failed: %v", err)
	}
	if n := auditStackedCount(t, ctx, pool, b.ID); n != 1 {
		t.Fatalf("audit count after idempotent call = %d, want 1", n)
	}

	// Fork & fan-in refused at store layer.
	c := mkStackedTicket(t, ctx, st, proj.ID, "dep-c", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, c.ID, a.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, c.ID, a.Key, true, nil, "orchestrator"); !errors.Is(err, store.ErrStackValidation) || !strings.Contains(err.Error(), "no forks") {
		t.Fatalf("fork = %v, want ErrStackValidation no forks", err)
	}
	otherBlk := mkStackedTicket(t, ctx, st, proj.ID, "other-blk", model.StatusInReview)
	probeOpenPR(t, ctx, st, proj, otherBlk, 202, "main")
	if _, err := st.AddTicketDependency(ctx, b.ID, otherBlk.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, b.ID, otherBlk.Key, true, nil, "orchestrator"); !errors.Is(err, store.ErrStackValidation) || !strings.Contains(err.Error(), "no fan-in") {
		t.Fatalf("fan-in = %v, want ErrStackValidation no fan-in", err)
	}
	// Non-stacked hard dependency still blocks!
	if _, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &b.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "x"}); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("hard dep alongside stacked edge should block CreateRun, got %v", err)
	}
	if _, err := st.RemoveTicketDependency(ctx, b.ID, otherBlk.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}

	// Unstack works even when StackedDispatch is turned off (rollback).
	if _, err := pool.Exec(ctx, `UPDATE ticket_dependencies SET stack_link_status = 'linked' WHERE ticket_id = $1 AND blocker_id = $2`, b.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	st.StackedDispatch = false
	detached, err := st.SetDependencyStacked(ctx, b.ID, a.Key, false, nil, "orchestrator")
	if err != nil {
		t.Fatalf("unstack with flag off failed: %v", err)
	}
	if !detached.DependencyBlocked || detached.BlockedBy[0].Stacked || detached.BlockedBy[0].StackSatisfied {
		t.Fatalf("expected hard blocking restored after unstack: %+v", detached)
	}
	msgs := getTicketMsgs(t, ctx, st, b.ID)
	if !hasMsgContaining(msgs, "gh stack unstack") {
		t.Fatalf("expected unstack note mentioning gh stack unstack, got %v", msgs)
	}
	// Idempotent unstack.
	if _, err := st.SetDependencyStacked(ctx, b.ID, a.Key, false, nil, "orchestrator"); err != nil {
		t.Fatalf("second unstack failed: %v", err)
	}
}

func TestStackChainCapIgnoresMergedStackSize(t *testing.T) {
	ctx, st, _, proj := newStackedDepsStore(t)

	// Layer 1 -> Layer 2 -> Layer 3 allowed (even with stack_size=5 from merged layers!).
	l1 := mkStackedTicket(t, ctx, st, proj.ID, "layer-1", model.StatusInReview)
	probeOpenPR(t, ctx, st, proj, l1, 301, "main", func(o *model.PRObservation) {
		o.StackKnown = true
		o.Stack = &model.PRStack{Number: 77, Position: 4, Size: 5, BaseRef: "main"}
	})
	l2 := mkStackedTicket(t, ctx, st, proj.ID, "layer-2", model.StatusInReview)
	probeOpenPR(t, ctx, st, proj, l2, 302, workspace.BranchFor(l1.Key, ""), func(o *model.PRObservation) {
		o.StackKnown = true
		o.Stack = &model.PRStack{Number: 77, Position: 5, Size: 5, BaseRef: "main"}
	})
	if _, err := st.AddTicketDependency(ctx, l2.ID, l1.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, l2.ID, l1.Key, true, nil, "orchestrator"); err != nil {
		t.Fatalf("stacking l2 on l1 (size=5, open=2) failed: %v", err)
	}

	l3 := mkStackedTicket(t, ctx, st, proj.ID, "layer-3", model.StatusInReview)
	probeOpenPR(t, ctx, st, proj, l3, 303, workspace.BranchFor(l2.Key, ""))
	if _, err := st.AddTicketDependency(ctx, l3.ID, l2.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, l3.ID, l2.Key, true, nil, "orchestrator"); err != nil {
		t.Fatalf("stacking l3 on l2 (total open=3, stack_size=5) should succeed: %v", err)
	}

	// Layer 4 refused (> MaxStackChainLength).
	l4 := mkStackedTicket(t, ctx, st, proj.ID, "layer-4", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, l4.ID, l3.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, l4.ID, l3.Key, true, nil, "orchestrator"); !errors.Is(err, store.ErrStackValidation) || !strings.Contains(err.Error(), "max 3") {
		t.Fatalf("layer 4 should be refused with max 3, got %v", err)
	}

	// Open GitHub stack rows count toward the cap even without ticket_dependencies edges.
	s1 := mkStackedTicket(t, ctx, st, proj.ID, "gh-1", model.StatusInReview)
	s2 := mkStackedTicket(t, ctx, st, proj.ID, "gh-2", model.StatusInReview)
	s3 := mkStackedTicket(t, ctx, st, proj.ID, "gh-3", model.StatusInReview)
	probeOpenPR(t, ctx, st, proj, s1, 311, "main", func(o *model.PRObservation) {
		o.StackKnown = true
		o.Stack = &model.PRStack{Number: 88, Position: 1, Size: 3, BaseRef: "main"}
	})
	probeOpenPR(t, ctx, st, proj, s2, 312, workspace.BranchFor(s1.Key, ""), func(o *model.PRObservation) {
		o.StackKnown = true
		o.Stack = &model.PRStack{Number: 88, Position: 2, Size: 3, BaseRef: "main"}
	})
	probeOpenPR(t, ctx, st, proj, s3, 313, workspace.BranchFor(s2.Key, ""), func(o *model.PRObservation) {
		o.StackKnown = true
		o.Stack = &model.PRStack{Number: 88, Position: 3, Size: 3, BaseRef: "main"}
	})
	s4 := mkStackedTicket(t, ctx, st, proj.ID, "gh-4", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, s4.ID, s3.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, s4.ID, s3.Key, true, nil, "orchestrator"); !errors.Is(err, store.ErrStackValidation) || !strings.Contains(err.Error(), "4 layers") {
		t.Fatalf("stacking onto 3 open GH stack layers should fail with 4 layers, got %v", err)
	}
}

func TestStackedGatingAndRunSnapshot(t *testing.T) {
	ctx, st, _, proj := newStackedDepsStore(t)

	blk := mkStackedTicket(t, ctx, st, proj.ID, "blk", model.StatusInReview)
	blkPR := probeOpenPR(t, ctx, st, proj, blk, 401, "main")
	dep := mkStackedTicket(t, ctx, st, proj.ID, "dep", model.StatusTriage)
	if _, err := st.AddTicketDependency(ctx, dep.ID, blk.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, dep.ID, blk.Key, true, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}

	// ready / in_progress / in_review relaxed; done stays blocked.
	if _, err := st.TransitionTicket(ctx, dep.ID, model.StatusTriage, model.StatusReady, "", nil, "orchestrator"); err != nil {
		t.Fatalf("triage -> ready failed: %v", err)
	}
	if _, err := st.TransitionTicket(ctx, dep.ID, model.StatusReady, model.StatusInProgress, "", nil, "worker"); err != nil {
		t.Fatalf("ready -> in_progress failed: %v", err)
	}
	if _, err := st.TransitionTicket(ctx, dep.ID, model.StatusInProgress, model.StatusInReview, "", nil, "worker"); err != nil {
		t.Fatalf("in_progress -> in_review failed: %v", err)
	}
	if _, err := st.TransitionTicket(ctx, dep.ID, model.StatusInReview, model.StatusDone, "", nil, "operator"); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("expected in_review -> done to stay blocked, got %v", err)
	}

	// CreateRun snapshots base_branch / stack_blocker_*.
	run, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &dep.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "x",
	})
	if err != nil {
		t.Fatalf("CreateRun on satisfied stacked edge failed: %v", err)
	}
	wantBase := workspace.BranchFor(blk.Key, "")
	wantPR := model.CanonicalPRURL(blkPR)
	if run.BaseBranch != wantBase || run.StackBlockerKey != blk.Key || run.StackBlockerPRURL != wantPR {
		t.Fatalf("run snapshot = (%q, %q, %q), want (%q, %q, %q)", run.BaseBranch, run.StackBlockerKey, run.StackBlockerPRURL, wantBase, blk.Key, wantPR)
	}
	loaded, err := st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.BaseBranch != wantBase || loaded.StackBlockerKey != blk.Key || loaded.StackBlockerPRURL != wantPR {
		t.Fatalf("GetRun snapshot = (%q, %q, %q), want (%q, %q, %q)", loaded.BaseBranch, loaded.StackBlockerKey, loaded.StackBlockerPRURL, wantBase, blk.Key, wantPR)
	}

	// Non-stacked run falls back to project base_branch via COALESCE.
	plainRun, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &blk.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "x",
	})
	if err != nil {
		t.Fatal(err)
	}
	plainLoaded, err := st.GetRun(ctx, plainRun.ID)
	if err != nil {
		t.Fatal(err)
	}
	if plainLoaded.BaseBranch != "main" || plainLoaded.StackBlockerKey != "" || plainLoaded.StackBlockerPRURL != "" {
		t.Fatalf("non-stacked run = (%q, %q, %q), want (main, '', '')", plainLoaded.BaseBranch, plainLoaded.StackBlockerKey, plainLoaded.StackBlockerPRURL)
	}

	// If dependent PR is retargeted to main, next run uses main instead of stale stack_base_ref.
	probeOpenPR(t, ctx, st, proj, dep, 402, "main")
	retargetedRun, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &dep.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "x",
	})
	if err != nil {
		t.Fatal(err)
	}
	if retargetedRun.BaseBranch != "main" || retargetedRun.StackBlockerKey != "" || retargetedRun.StackBlockerPRURL != "" {
		t.Fatalf("retargeted run = (%q, %q, %q), want (main, '', '')", retargetedRun.BaseBranch, retargetedRun.StackBlockerKey, retargetedRun.StackBlockerPRURL)
	}

	// CheckArmTarget still refuses stacked PRs (bottom layer included).
	blkLoaded, _ := st.GetTicketByKey(ctx, blk.Key)
	blkPRRow, _ := st.GetPullRequest(ctx, blkPR)
	blkPRRow.Stack = &model.PRStack{Number: 91, Position: 1, Size: 2, BaseRef: "main"}
	blkLoaded.Labels = []string{"review-approved"}
	if err := store.CheckArmTarget(blkLoaded, "main", &blkPRRow, blkPRRow.HeadSHA); err == nil {
		t.Fatal("expected CheckArmTarget to refuse stacked PR")
	}

	// TransitionTicketSystem (used by MarkMerged) still closes to done.
	if _, err := st.TransitionTicketSystem(ctx, dep.ID, model.StatusInReview, model.StatusDone, "", nil, "system"); err != nil {
		t.Fatalf("TransitionTicketSystem to done failed: %v", err)
	}
}

func TestStackedBlockerLifecycleHandlers(t *testing.T) {
	ctx, st, _, proj := newStackedDepsStore(t)
	lc := lifecycle.New(st, nil)

	// Helper to set up a fresh stacked pair with an in-flight worker run on dep.
	nextPR := 500
	setup := func(tag string) (blk, dep model.Ticket, blkPR string, blkPRNum int, inFlight model.AgentRun) {
		nextPR++
		blkPRNum = nextPR
		blk = mkStackedTicket(t, ctx, st, proj.ID, "blk-"+tag, model.StatusInReview)
		blkPR = probeOpenPR(t, ctx, st, proj, blk, blkPRNum, "main")
		dep = mkStackedTicket(t, ctx, st, proj.ID, "dep-"+tag, model.StatusReady)
		if _, err := st.AddTicketDependency(ctx, dep.ID, blk.Key, nil, "orchestrator"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.SetDependencyStacked(ctx, dep.ID, blk.Key, true, nil, "orchestrator"); err != nil {
			t.Fatal(err)
		}
		var err error
		inFlight, err = st.CreateRun(ctx, model.AgentRun{
			ProjectID: proj.ID, TicketID: &dep.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "x",
		})
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	assertInFlightAlive := func(runID string) {
		r, err := st.GetRun(ctx, runID)
		if err != nil {
			t.Fatal(err)
		}
		if !r.Status.IsActive() {
			t.Fatalf("in-flight run %s unexpectedly ended: %s", runID, r.Status)
		}
	}

	// 1. Blocker merges (done via MarkMerged): clears stacked=false, posts note.
	blk1, dep1, blk1PR, _, run1 := setup("merge")
	if ok, err := lc.MarkMerged(ctx, blk1.Key, blk1PR); err != nil || !ok {
		t.Fatalf("MarkMerged = %v, %v", ok, err)
	}
	got1, _ := st.GetTicketByKey(ctx, dep1.Key)
	if got1.DependencyBlocked || got1.BlockedBy[0].Stacked || !got1.BlockedBy[0].Resolved {
		t.Fatalf("after blocker merge: %+v", got1.BlockedBy)
	}
	if !hasMsgContaining(getTicketMsgs(t, ctx, st, dep1.ID), "merged (done)") {
		t.Fatalf("missing merge note: %v", getTicketMsgs(t, ctx, st, dep1.ID))
	}
	assertInFlightAlive(run1.ID)

	// 2. Blocker wontfix: detaches stacked=false, warns about unmerged/stale branch.
	blk2, dep2, _, _, run2 := setup("wontfix")
	if _, err := st.TransitionTicketSystem(ctx, blk2.ID, model.StatusInReview, model.StatusWontFix, "", nil, "operator"); err != nil {
		t.Fatal(err)
	}
	got2, _ := st.GetTicketByKey(ctx, dep2.Key)
	if got2.DependencyBlocked || got2.BlockedBy[0].Stacked || !got2.BlockedBy[0].Resolved {
		t.Fatalf("after wontfix: %+v", got2.BlockedBy)
	}
	if !hasMsgContaining(getTicketMsgs(t, ctx, st, dep2.ID), "unmerged/stale") {
		t.Fatalf("missing wontfix note: %v", getTicketMsgs(t, ctx, st, dep2.ID))
	}
	assertInFlightAlive(run2.ID)

	// 3. Blocker moved to blocked / triage / backlog: re-blocks, keeps stacked=true, posts note.
	for _, stTo := range []model.TicketStatus{model.StatusBlocked, model.StatusTriage, model.StatusBacklog} {
		blk, dep, _, _, run := setup("mv-" + string(stTo))
		if _, err := st.TransitionTicket(ctx, blk.ID, model.StatusInReview, stTo, "", nil, "operator"); err != nil {
			t.Fatal(err)
		}
		got, _ := st.GetTicketByKey(ctx, dep.Key)
		if !got.DependencyBlocked || !got.BlockedBy[0].Stacked || got.BlockedBy[0].StackSatisfied {
			t.Fatalf("after blocker -> %s: %+v", stTo, got.BlockedBy)
		}
		if _, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &dep.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "x"}); !errors.Is(err, store.ErrDependencyBlocked) {
			t.Fatalf("expected re-blocked CreateRun after blocker -> %s, got %v", stTo, err)
		}
		if !hasMsgContaining(getTicketMsgs(t, ctx, st, dep.ID), string(stTo)) {
			t.Fatalf("missing %s note: %v", stTo, getTicketMsgs(t, ctx, st, dep.ID))
		}
		assertInFlightAlive(run.ID)
	}

	// 4. Blocker receives changes_requested via lifecycle.Finish: fail-closed for new dispatch, in-flight alive, single deduplicated note.
	blk4, dep4, _, _, run4 := setup("cr")
	revRun, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &blk4.ID, AssumedRole: "reviewer", Backend: "qwen9b:test", Prompt: "review",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := lc.Finish(ctx, revRun, lifecycle.Actor{Role: "reviewer", Display: "rev", Trust: model.TrustInternal}, model.OutcomeDone, "fix nit", "", model.VerdictChangesRequested); err != nil {
		t.Fatal(err)
	}
	got4, _ := st.GetTicketByKey(ctx, dep4.Key)
	if !got4.DependencyBlocked || got4.BlockedBy[0].StackSatisfied {
		t.Fatalf("expected dep re-blocked after changes_requested: %+v", got4.BlockedBy)
	}
	if _, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &dep4.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "x"}); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("expected CreateRun blocked after changes_requested, got %v", err)
	}
	msgs4 := getTicketMsgs(t, ctx, st, dep4.ID)
	if len(msgs4) != 1 || !hasMsgContaining(msgs4, "paused") {
		t.Fatalf("expected 1 deduplicated changes_requested note, got %v", msgs4)
	}
	assertInFlightAlive(run4.ID)

	// 5. Blocker PR URL replaced.
	blk5, dep5, blk5PR, _, run5 := setup("repl")
	newPR := "https://github.com/ShamrockSystems/infrastructure/pull/999"
	if _, err := st.UpdateTicket(ctx, blk5.ID, store.UpdateTicketParams{PRURL: &newPR}, nil, "operator"); err != nil {
		t.Fatal(err)
	}
	got5, _ := st.GetTicketByKey(ctx, dep5.Key)
	if !got5.DependencyBlocked || got5.BlockedBy[0].StackSatisfied {
		t.Fatalf("expected dep re-blocked after PR replacement: %+v", got5.BlockedBy)
	}
	if !hasMsgContaining(getTicketMsgs(t, ctx, st, dep5.ID), blk5PR) || !hasMsgContaining(getTicketMsgs(t, ctx, st, dep5.ID), newPR) {
		t.Fatalf("expected old/new PR URLs in note: %v", getTicketMsgs(t, ctx, st, dep5.ID))
	}
	assertInFlightAlive(run5.ID)

	// 6. Blocker PR becomes draft.
	blk6, dep6, blk6PR, blk6Num, run6 := setup("draft")
	probeOpenPR(t, ctx, st, proj, blk6, blk6Num, "main", func(o *model.PRObservation) { o.Draft = true })
	got6, _ := st.GetTicketByKey(ctx, dep6.Key)
	if !got6.DependencyBlocked || got6.BlockedBy[0].StackSatisfied {
		t.Fatalf("expected dep re-blocked after PR draft: %+v", got6.BlockedBy)
	}
	if !hasMsgContaining(getTicketMsgs(t, ctx, st, dep6.ID), "draft") {
		t.Fatalf("missing draft note for %s: %v", blk6PR, getTicketMsgs(t, ctx, st, dep6.ID))
	}
	assertInFlightAlive(run6.ID)

	// 7. Blocker PR retargeted via webhook.
	_, dep7, blk7PR, _, run7 := setup("retarget")
	if changed, err := st.RecordPullRequestWebhookState(ctx, proj.ID, blk7PR, "release/2", "feedface1234", nil); err != nil || !changed {
		t.Fatalf("RecordPullRequestWebhookState = %v, %v", changed, err)
	}
	got7, _ := st.GetTicketByKey(ctx, dep7.Key)
	if !got7.DependencyBlocked || got7.BlockedBy[0].StackSatisfied {
		t.Fatalf("expected dep re-blocked after retarget: %+v", got7.BlockedBy)
	}
	if !hasMsgContaining(getTicketMsgs(t, ctx, st, dep7.ID), "release/2") {
		t.Fatalf("missing retarget note: %v", getTicketMsgs(t, ctx, st, dep7.ID))
	}
	assertInFlightAlive(run7.ID)

	// 8. Blocker PR closed unmerged.
	_, dep8, blk8PR, _, run8 := setup("closed")
	if _, err := st.RecordPullRequests(ctx, model.PRReport{Project: proj.Slug, Closed: []string{blk8PR}}); err != nil {
		t.Fatal(err)
	}
	got8, _ := st.GetTicketByKey(ctx, dep8.Key)
	if !got8.DependencyBlocked || got8.BlockedBy[0].StackSatisfied {
		t.Fatalf("expected dep re-blocked after PR close: %+v", got8.BlockedBy)
	}
	if !hasMsgContaining(getTicketMsgs(t, ctx, st, dep8.ID), "closed") {
		t.Fatalf("missing closed PR note: %v", getTicketMsgs(t, ctx, st, dep8.ID))
	}
	assertInFlightAlive(run8.ID)
}

func TestSetDependencyStackedConcurrencyNoFork(t *testing.T) {
	ctx, st, pool, proj := newStackedDepsStore(t)

	blk := mkStackedTicket(t, ctx, st, proj.ID, "race-blk", model.StatusInReview)
	probeOpenPR(t, ctx, st, proj, blk, 701, "main")
	dep1 := mkStackedTicket(t, ctx, st, proj.ID, "race-dep1", model.StatusReady)
	dep2 := mkStackedTicket(t, ctx, st, proj.ID, "race-dep2", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, dep1.ID, blk.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddTicketDependency(ctx, dep2.ID, blk.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, depID := range []string{dep1.ID, dep2.ID} {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			<-start
			_, errs[i] = st.SetDependencyStacked(ctx, id, blk.Key, true, nil, "orchestrator")
		}(i, depID)
	}
	close(start)
	wg.Wait()

	var okCount, valErrCount int
	for _, err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, store.ErrStackValidation):
			valErrCount++
		default:
			t.Fatalf("unexpected concurrent error: %v", err)
		}
	}
	if okCount != 1 || valErrCount != 1 {
		t.Fatalf("concurrent results: ok=%d validationErr=%d errs=%v", okCount, valErrCount, errs)
	}
	var stackedIncoming int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ticket_dependencies WHERE blocker_id = $1 AND stacked`, blk.ID).Scan(&stackedIncoming); err != nil {
		t.Fatal(err)
	}
	if stackedIncoming != 1 {
		t.Fatalf("incoming stacked count = %d, want 1", stackedIncoming)
	}
}
