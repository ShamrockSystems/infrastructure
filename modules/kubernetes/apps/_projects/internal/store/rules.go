package store

// Server-side event rule support (INFRA-62, sub-ticket L of INFRA-37).
//
// Rules are recurring event subscriptions whose Action dispatches work without
// an orchestrator model. The Action runs in the matcher transaction, so the
// checks and the run insert share one transaction: a rolled-back delivery
// rolls back the queued run, and an event delivery is recorded only once.
// The checks here are deliberately repeated under the ticket row lock because
// the event could have been queued behind another run or a ticket move.

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/workspace"
)

// RuleReviewCandidate is the locked ticket state a review rule dispatches
// from, plus its recorded PR probe row when one exists.
type RuleReviewCandidate struct {
	Ticket model.Ticket
	PR     *model.PullRequest
}

// ProjectHasEventRuleTx reports whether projectID is active (not archived)
// and has rule enabled in projects.event_rules. It re-checks the project in
// the matcher transaction so a rule cancelled/disabled between event emission
// and matching cannot dispatch.
func (s *Store) ProjectHasEventRuleTx(ctx context.Context, tx pgx.Tx, projectID, rule string) (bool, error) {
	var active bool
	var rules []string
	err := tx.QueryRow(ctx, `
		SELECT archived_at IS NULL, event_rules FROM projects WHERE id = $1
	`, projectID).Scan(&active, &rules)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !active {
		return false, nil
	}
	for _, r := range rules {
		if r == rule {
			return true, nil
		}
	}
	return false, nil
}

// LockRuleReviewCandidateTx locks the ticket and checks the server-side
// review rule invariants inside the matcher transaction: it belongs to
// projectID, is still in_review with a pull request, has no active run and no
// unfinished dependencies. ok=false returns a short skip reason and writes
// nothing.
func (s *Store) LockRuleReviewCandidateTx(ctx context.Context, tx pgx.Tx, projectID, ticketID string) (RuleReviewCandidate, bool, string, error) {
	var t model.Ticket
	err := tx.QueryRow(ctx, `
		SELECT id, project_id, key, title, status, pr_url
		FROM tickets WHERE id = $1 FOR UPDATE
	`, ticketID).Scan(&t.ID, &t.ProjectID, &t.Key, &t.Title, &t.Status, &t.PRURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return RuleReviewCandidate{}, false, "ticket not found", nil
	}
	if err != nil {
		return RuleReviewCandidate{}, false, "", err
	}
	if t.ProjectID != projectID {
		return RuleReviewCandidate{}, false, "ticket is in another project", nil
	}
	if t.Status != model.StatusInReview {
		return RuleReviewCandidate{}, false, fmt.Sprintf("ticket is %s, not in_review", t.Status), nil
	}
	if workspace.PRNumber(t.PRURL) == "" {
		return RuleReviewCandidate{}, false, "ticket has no pull request", nil
	}
	var active int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM agent_runs WHERE ticket_id = $1 AND status IN `+activeRunStatusesSQL,
		t.ID).Scan(&active); err != nil {
		return RuleReviewCandidate{}, false, "", err
	}
	if active > 0 {
		return RuleReviewCandidate{}, false, fmt.Sprintf("ticket already has %d active run(s)", active), nil
	}
	blockers, err := unresolvedBlockers(ctx, tx, t.ID)
	if err != nil {
		return RuleReviewCandidate{}, false, "", err
	}
	if len(blockers) > 0 {
		return RuleReviewCandidate{}, false, fmt.Sprintf("ticket is blocked by %d unfinished dependencies", len(blockers)), nil
	}
	cand := RuleReviewCandidate{Ticket: t}
	pr, ok, err := getPullRequestTx(ctx, tx, model.CanonicalPRURL(t.PRURL))
	if err != nil {
		return RuleReviewCandidate{}, false, "", err
	}
	if ok && pr.TicketID == t.ID {
		cand.PR = &pr
	}
	return cand, true, "", nil
}
