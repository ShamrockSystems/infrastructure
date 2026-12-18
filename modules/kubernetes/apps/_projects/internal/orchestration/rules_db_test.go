package orchestration

// Server-side event rules (INFRA-62) against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set: per-project rule enablement creates a
// visible, recurring rule subscription; a ticket with a PR entering in_review
// queues one reviewer run; no-PR, active-run, dependency-blocked, disabled and
// no-capacity cases skip safely without stalling the matcher cursor.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

type ruleTestResolver struct {
	available bool
}

func (r *ruleTestResolver) TiersWithBudget(context.Context) ([]int, error) {
	if !r.available {
		return []int{}, nil
	}
	return []int{1, 2, 3, 4}, nil
}

func (r *ruleTestResolver) Resolve(ctx context.Context, req catalog.Request) (catalog.Choice, error) {
	if !r.available {
		return catalog.Choice{}, catalog.ErrNoCapacity
	}
	if req.Role != "reviewer" {
		return catalog.Choice{}, fmt.Errorf("unexpected role %q", req.Role)
	}
	return catalog.Choice{Backend: "test:reviewer", ModelID: "test-reviewer", Tier: 4, Note: "rule test resolver"}, nil
}

func TestEventRulesAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownReactiveDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	resolver := &ruleTestResolver{available: true}
	action := &TriggerAction{
		Store: st,
		Wake:  subscriptions.WakeAction{},
		Rules: NewRuleAction(st, resolver),
	}
	matcher := subscriptions.NewMatcher(pool, action)
	process := func() {
		t.Helper()
		if _, err := matcher.ProcessPending(ctx); err != nil {
			t.Fatalf("ProcessPending: %v", err)
		}
	}
	newTicket := func(projectID, title string, dependsOn ...string) model.Ticket {
		t.Helper()
		tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: projectID, Title: title, Status: model.StatusReady,
			SourceTrust: model.TrustInternal, DependsOn: dependsOn,
		})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	setPR := func(tk model.Ticket, prURL string) model.Ticket {
		t.Helper()
		updated, err := st.UpdateTicket(ctx, tk.ID, store.UpdateTicketParams{PRURL: &prURL}, nil, "operator")
		if err != nil {
			t.Fatal(err)
		}
		return updated
	}
	enterInReview := func(tk model.Ticket) model.Ticket {
		t.Helper()
		updated, err := st.TransitionTicket(ctx, tk.ID, model.StatusReady, model.StatusInReview, "", nil, "operator")
		if err != nil {
			t.Fatal(err)
		}
		return updated
	}
	reviewRuns := func(project model.Project, ticketID string) []model.AgentRun {
		t.Helper()
		runs, err := st.ListRuns(ctx, project.Slug, false, 200)
		if err != nil {
			t.Fatal(err)
		}
		var out []model.AgentRun
		for _, r := range runs {
			if r.AssumedRole == "reviewer" && r.TicketID != nil && *r.TicketID == ticketID {
				out = append(out, r)
			}
		}
		return out
	}
	ruleSubs := func(project model.Project, status string) []subscriptions.Subscription {
		t.Helper()
		subs, err := st.ListSubscriptions(ctx, store.ListSubscriptionsFilter{
			Project: project.Slug, Status: status, Limit: store.MaxSubscriptionLimit,
		})
		if err != nil {
			t.Fatal(err)
		}
		var out []subscriptions.Subscription
		for _, s := range subs {
			if s.OwnerKind == subscriptions.OwnerRule {
				out = append(out, s)
			}
		}
		return out
	}

	proj, err := st.CreateProject(ctx, "rules-test", "RT", "Rules test", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	enabled := []string{model.EventRuleReviewOnInReview}
	proj, err = st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{EventRules: &enabled})
	if err != nil {
		t.Fatal(err)
	}
	if len(proj.EventRules) != 1 || proj.EventRules[0] != model.EventRuleReviewOnInReview {
		t.Fatalf("project event_rules = %#v", proj.EventRules)
	}
	if err := SyncProjectRules(ctx, st, proj, time.Now()); err != nil {
		t.Fatalf("SyncProjectRules: %v", err)
	}
	process()

	// The enabled rule is a recurring owner_kind=rule subscription visible in
	// ListSubscriptions with its filter, where and note.
	subs := ruleSubs(proj, subscriptions.StatusOpen)
	if len(subs) != 1 {
		t.Fatalf("open rule subscriptions = %d, want 1", len(subs))
	}
	sub := subs[0]
	if sub.Note != RuleNote(RuleReviewOnInReview) || !sub.Recurring {
		t.Fatalf("rule subscription = %+v", sub)
	}
	if sub.WhereExpr == "" || sub.Filter.Project != proj.Slug || len(sub.Filter.Types) != 1 {
		t.Fatalf("rule subscription filter = %+v where=%q", sub.Filter, sub.WhereExpr)
	}
	// Syncing again is idempotent and keeps the same subscription id.
	if err := SyncProjectRules(ctx, st, proj, time.Now()); err != nil {
		t.Fatal(err)
	}
	if again := ruleSubs(proj, subscriptions.StatusOpen); len(again) != 1 || again[0].ID != sub.ID {
		t.Fatalf("second sync changed rule subscriptions: %+v", again)
	}

	// A ticket with a PR entering in_review queues one reviewer run.
	tk := newTicket(proj.ID, "Needs review")
	prURL := "https://github.com/ShamrockSystems/infrastructure/pull/123"
	tk = setPR(tk, prURL)
	enterInReview(tk)
	process()
	runs := reviewRuns(proj, tk.ID)
	if len(runs) != 1 {
		t.Fatalf("review runs = %d, want 1", len(runs))
	}
	run := runs[0]
	if run.Status != model.RunQueued || run.Backend != "test:reviewer" || run.ModelNote != "rule test resolver" {
		t.Fatalf("queued review run = %+v", run)
	}
	if !strings.Contains(run.Prompt, tk.Key) || !strings.Contains(run.Prompt, "123") {
		t.Fatalf("review prompt lacks ticket/PR:\n%s", run.Prompt)
	}
	if run.RequestedByPrincipalID != nil || run.ParentRunID != nil {
		t.Fatalf("rule run should be server-requested with no parent: %+v", run)
	}
	if got := ruleSubs(proj, subscriptions.StatusOpen)[0].MatchCount; got != 1 {
		t.Fatalf("match_count = %d, want 1", got)
	}

	// Re-entering in_review while the review run is active does not queue a
	// duplicate.
	if _, err := st.TransitionTicket(ctx, tk.ID, model.StatusInReview, model.StatusReady, "", nil, "operator"); err != nil {
		t.Fatal(err)
	}
	enterInReview(tk)
	process()
	if got := len(reviewRuns(proj, tk.ID)); got != 1 {
		t.Fatalf("review runs after re-entry = %d, want 1 (active run guard)", got)
	}
	if got := ruleSubs(proj, subscriptions.StatusOpen)[0].MatchCount; got != 2 {
		t.Fatalf("match_count after re-entry = %d, want 2", got)
	}

	// A ticket without a PR never reaches the rule action.
	noPR := newTicket(proj.ID, "No PR yet")
	enterInReview(noPR)
	process()
	if got := len(reviewRuns(proj, noPR.ID)); got != 0 {
		t.Fatalf("no-PR ticket queued %d review runs", got)
	}

	// Dependency-blocked tickets skip even if a system transition moves them
	// into in_review with a PR.
	blocker := newTicket(proj.ID, "Blocker")
	blocked := newTicket(proj.ID, "Blocked", blocker.Key)
	blocked = setPR(blocked, "https://github.com/ShamrockSystems/infrastructure/pull/124")
	if _, err := st.TransitionTicketSystem(ctx, blocked.ID, model.StatusReady, model.StatusInReview, "", nil, "system"); err != nil {
		t.Fatal(err)
	}
	process()
	if got := len(reviewRuns(proj, blocked.ID)); got != 0 {
		t.Fatalf("dependency-blocked ticket queued %d review runs", got)
	}

	// Disabling the rule cancels its subscription; new entries queue nothing,
	// and the cancelled row stays observable in the subscriptions table.
	none := []string{}
	proj, err = st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{EventRules: &none})
	if err != nil {
		t.Fatal(err)
	}
	if err := SyncProjectRules(ctx, st, proj, time.Now()); err != nil {
		t.Fatal(err)
	}
	if open := ruleSubs(proj, subscriptions.StatusOpen); len(open) != 0 {
		t.Fatalf("disabled rule left %d open subscriptions", len(open))
	}
	if cancelled := ruleSubs(proj, subscriptions.StatusCancelled); len(cancelled) != 1 {
		t.Fatalf("cancelled rule subscriptions = %d, want 1", len(cancelled))
	}
	afterDisable := newTicket(proj.ID, "Disabled rule")
	afterDisable = setPR(afterDisable, "https://github.com/ShamrockSystems/infrastructure/pull/125")
	enterInReview(afterDisable)
	process()
	if got := len(reviewRuns(proj, afterDisable.ID)); got != 0 {
		t.Fatalf("disabled rule queued %d review runs", got)
	}

	// Re-enable, then prove no capacity skips without stalling the cursor.
	proj, err = st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{EventRules: &enabled})
	if err != nil {
		t.Fatal(err)
	}
	if err := SyncProjectRules(ctx, st, proj, time.Now()); err != nil {
		t.Fatal(err)
	}
	process()
	resolver.available = false
	noCapacity := newTicket(proj.ID, "No capacity")
	noCapacity = setPR(noCapacity, "https://github.com/ShamrockSystems/infrastructure/pull/126")
	enterInReview(noCapacity)
	process()
	if got := len(reviewRuns(proj, noCapacity.ID)); got != 0 {
		t.Fatalf("no-capacity ticket queued %d review runs", got)
	}
	// The cursor advanced past the skipped event: processing again succeeds
	// and nothing is retried.
	process()
	resolver.available = true
	afterCapacity := newTicket(proj.ID, "Capacity back")
	afterCapacity = setPR(afterCapacity, "https://github.com/ShamrockSystems/infrastructure/pull/127")
	enterInReview(afterCapacity)
	process()
	if got := len(reviewRuns(proj, afterCapacity.ID)); got != 1 {
		t.Fatalf("review runs after capacity returned = %d, want 1", got)
	}
}
