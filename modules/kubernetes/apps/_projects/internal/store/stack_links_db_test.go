package store_test

// DB-gated tests for runner stack-link targets and outcomes (INFRA-151,
// sub-ticket 4 of INFRA-143). Runs against PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set, creating a throwaway database like
// stacked_deps_db_test.go.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/workspace"
)

func setupStackLinkPair(t *testing.T, ctx context.Context, st *store.Store, proj model.Project) (blocker, dep model.Ticket, blockerPR, depPR string) {
	t.Helper()
	blocker = mkStackedTicket(t, ctx, st, proj.ID, "blocker", model.StatusInReview)
	blockerPR = probeOpenPR(t, ctx, st, proj, blocker, 301, "main")
	dep = mkStackedTicket(t, ctx, st, proj.ID, "dependent", model.StatusReady)
	// The dependent's PR targets the blocker's agent branch (stacked base).
	depPR = probeOpenPR(t, ctx, st, proj, dep, 302, workspace.BranchFor(blocker.Key, ""))
	if _, err := st.AddTicketDependency(ctx, dep.ID, blocker.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, dep.ID, blocker.Key, true, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	return blocker, dep, blockerPR, depPR
}

func TestStackLinkTargetsAndRecordAgainstPostgres(t *testing.T) {
	ctx, st, pool, proj := newStackedDepsStore(t)
	blocker, dep, blockerPR, depPR := setupStackLinkPair(t, ctx, st, proj)

	// Dormant while PROJECTS_STACKED_DISPATCH is off.
	st.StackedDispatch = false
	if got, err := st.ListStackLinkTargets(ctx); err != nil || len(got) != 0 {
		t.Fatalf("dormant link targets = %+v err=%v, want none", got, err)
	}
	st.StackedDispatch = true

	projects, err := st.ListStackLinkTargets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 1 || projects[0].Slug != proj.Slug || projects[0].RepoURL != proj.RepoURL ||
		projects[0].BaseBranch != "main" || len(projects[0].Targets) != 1 {
		t.Fatalf("link targets = %+v", projects)
	}
	tg := projects[0].Targets[0]
	wantBasePR := model.CanonicalPRURL(blockerPR)
	wantPR := model.CanonicalPRURL(depPR)
	if tg.Key != dep.Key || tg.BlockerKey != blocker.Key ||
		tg.PRURL != wantPR || tg.Number != 302 ||
		tg.BasePRURL != wantBasePR || tg.BaseNumber != 301 ||
		tg.BaseRef != workspace.BranchFor(blocker.Key, "") || tg.HeadRef != workspace.BranchFor(dep.Key, "") ||
		tg.StackNumber != 0 || tg.StackLinkStatus != "" || tg.Attempts != 0 {
		t.Fatalf("target = %+v", tg)
	}

	// A draft dependent PR (or wrong base) drops out of the targets.
	probeOpenPR(t, ctx, st, proj, dep, 302, workspace.BranchFor(blocker.Key, ""), func(o *model.PRObservation) {
		o.Draft = true
	})
	if got, err := st.ListStackLinkTargets(ctx); err != nil || len(got) != 0 {
		t.Fatalf("draft PR still targeted: %+v err=%v", got, err)
	}
	probeOpenPR(t, ctx, st, proj, dep, 302, workspace.BranchFor(blocker.Key, ""))

	// Failure reports increment attempts, stay pending for retries, then
	// mark failed and post one thread note.
	report := model.StackLinkReport{
		Project: proj.Slug, TicketKey: dep.Key, BlockerKey: blocker.Key,
		PRURL: depPR, BasePRURL: blockerPR, Linked: false, Error: "Another stack operation is in progress",
	}
	for i := 1; i <= model.MaxStackLinkAttempts; i++ {
		res, err := st.RecordStackLink(ctx, report)
		if err != nil {
			t.Fatalf("failure %d: %v", i, err)
		}
		wantStatus := store.StackLinkStatusPending
		if i == model.MaxStackLinkAttempts {
			wantStatus = store.StackLinkStatusFailed
		}
		if res.Linked || !res.Changed || res.Status != wantStatus || res.Attempts != i {
			t.Fatalf("failure %d result = %+v", i, res)
		}
	}
	var status, errText string
	var attempts, number int
	var method string
	if err := pool.QueryRow(ctx, `
		SELECT stack_link_status, stack_link_error, stack_link_attempts, stack_link_number, stack_link_method
		FROM ticket_dependencies WHERE ticket_id = $1 AND blocker_id = $2
	`, dep.ID, blocker.ID).Scan(&status, &errText, &attempts, &number, &method); err != nil {
		t.Fatal(err)
	}
	if status != store.StackLinkStatusFailed || attempts != model.MaxStackLinkAttempts ||
		!strings.Contains(errText, "Another stack operation is in progress") || number != 0 || method != "" {
		t.Fatalf("stored failed link = %q %q %d %d %q", status, errText, attempts, number, method)
	}
	msgs := getTicketMsgs(t, ctx, st, dep.ID)
	if n := len(msgs); n != 1 || !strings.Contains(msgs[0], "Stack link failed") ||
		!strings.Contains(msgs[0], "Another stack operation is in progress") {
		t.Fatalf("failure notes = %v, want one clear note", msgs)
	}
	// Terminal failed edge is no longer targeted and repeated failure is
	// idempotent (no second note).
	if got, err := st.ListStackLinkTargets(ctx); err != nil || len(got) != 0 {
		t.Fatalf("failed edge still targeted: %+v err=%v", got, err)
	}
	again, err := st.RecordStackLink(ctx, report)
	if err != nil || again.Changed || again.Attempts != model.MaxStackLinkAttempts {
		t.Fatalf("repeat failed report = %+v err=%v", again, err)
	}
	if n := len(getTicketMsgs(t, ctx, st, dep.ID)); n != 1 {
		t.Fatalf("repeat failure posted a second note: %d", n)
	}

	// Re-stacking with a fresh edge resets the outcome, then a linked
	// report stores linked + stack number + method and is idempotent.
	if _, err := st.SetDependencyStacked(ctx, dep.ID, blocker.Key, false, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, dep.ID, blocker.Key, true, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordStackLink(ctx, model.StackLinkReport{
		Project: proj.Slug, TicketKey: dep.Key, BlockerKey: blocker.Key, PRURL: depPR, BasePRURL: blockerPR,
		Linked: true, StackNumber: 42, Method: "gh-stack",
	}); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT stack_link_status, stack_link_error, stack_link_attempts, stack_link_number, stack_link_method
		FROM ticket_dependencies WHERE ticket_id = $1 AND blocker_id = $2
	`, dep.ID, blocker.ID).Scan(&status, &errText, &attempts, &number, &method); err != nil {
		t.Fatal(err)
	}
	if status != store.StackLinkStatusLinked || errText != "" || attempts != 0 || number != 42 || method != "gh-stack" {
		t.Fatalf("stored linked link = %q %q %d %d %q", status, errText, attempts, number, method)
	}
	if got, err := st.ListStackLinkTargets(ctx); err != nil || len(got) != 0 {
		t.Fatalf("linked edge still targeted: %+v err=%v", got, err)
	}
	repeat, err := st.RecordStackLink(ctx, model.StackLinkReport{
		Project: proj.Slug, TicketKey: dep.Key, BlockerKey: blocker.Key, PRURL: depPR, BasePRURL: blockerPR,
		Linked: true, StackNumber: 42, Method: "gh-stack",
	})
	if err != nil || repeat.Changed || !repeat.Linked || repeat.Status != store.StackLinkStatusLinked || repeat.StackNumber != 42 {
		t.Fatalf("repeat linked report = %+v err=%v", repeat, err)
	}
	// Unstacking clears the link outcome.
	if _, err := st.SetDependencyStacked(ctx, dep.ID, blocker.Key, false, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT stack_link_status, stack_link_number, stack_link_method
		FROM ticket_dependencies WHERE ticket_id = $1 AND blocker_id = $2
	`, dep.ID, blocker.ID).Scan(&status, &number, &method); err != nil {
		t.Fatal(err)
	}
	if status != "" || number != 0 || method != "" {
		t.Fatalf("unstack did not clear link outcome: %q %d %q", status, number, method)
	}

	// Bad reports are refused: unknown ticket, invalid method, wrong blocker.
	if _, err := st.RecordStackLink(ctx, model.StackLinkReport{
		Project: proj.Slug, TicketKey: "INFRA-404", PRURL: depPR, Linked: true, StackNumber: 1, Method: "rest",
	}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown ticket err = %v, want ErrNotFound", err)
	}
	if _, err := st.SetDependencyStacked(ctx, dep.ID, blocker.Key, true, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordStackLink(ctx, model.StackLinkReport{
		Project: proj.Slug, TicketKey: dep.Key, BlockerKey: blocker.Key, PRURL: depPR, Linked: true, StackNumber: 1, Method: "merge",
	}); !errors.Is(err, store.ErrStackValidation) {
		t.Fatalf("invalid method err = %v, want ErrStackValidation", err)
	}
	if _, err := st.RecordStackLink(ctx, model.StackLinkReport{
		Project: proj.Slug, TicketKey: dep.Key, BlockerKey: "INFRA-999", PRURL: depPR, Linked: true, StackNumber: 1, Method: "rest",
	}); !errors.Is(err, store.ErrStackValidation) {
		t.Fatalf("wrong blocker err = %v, want ErrStackValidation", err)
	}
}

func TestStackLinkTargetsOrderedBottomUp(t *testing.T) {
	ctx, st, _, proj := newStackedDepsStore(t)
	// A <- B <- C stacked edges; both B's edge to A and C's edge to B are
	// ready, and targets must come out bottom edge first.
	a := mkStackedTicket(t, ctx, st, proj.ID, "a", model.StatusInReview)
	probeOpenPR(t, ctx, st, proj, a, 401, "main")
	b := mkStackedTicket(t, ctx, st, proj.ID, "b", model.StatusInReview)
	probeOpenPR(t, ctx, st, proj, b, 402, workspace.BranchFor(a.Key, ""))
	if _, err := st.AddTicketDependency(ctx, b.ID, a.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, b.ID, a.Key, true, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	c := mkStackedTicket(t, ctx, st, proj.ID, "c", model.StatusInReview)
	probeOpenPR(t, ctx, st, proj, c, 403, workspace.BranchFor(b.Key, ""))
	if _, err := st.AddTicketDependency(ctx, c.ID, b.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, c.ID, b.Key, true, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	projects, err := st.ListStackLinkTargets(ctx)
	if err != nil || len(projects) != 1 || len(projects[0].Targets) != 2 {
		t.Fatalf("targets = %+v err=%v", projects, err)
	}
	if projects[0].Targets[0].Key != b.Key || projects[0].Targets[0].BlockerKey != a.Key ||
		projects[0].Targets[1].Key != c.Key || projects[0].Targets[1].BlockerKey != b.Key {
		t.Fatalf("target order = %+v, want bottom edge first", projects[0].Targets)
	}
}
