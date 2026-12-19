package store

// Conflict-fix runs (INFRA-74, part B of INFRA-70): queueing a resolver and
// recording the attempt against the PR in one transaction.
//
// dispatch_conflict_fix checks the rules (orchestration.CheckConflictFix) on
// what it read, then calls CreateConflictFixRun with the PR state it
// checked. Here, with the ticket and PR rows locked (ticket first, the order
// the PR probe and lifecycle's run close use), the parts that can race are
// checked again: no active run on the ticket, and the PR row unchanged
// (same pr_url, still CONFLICTING, same head, base and attempt count). Two
// orchestrator passes, or a pass and the probe, can't then queue two
// resolvers or spend one attempt twice. If anything moved, nothing is
// written and the caller is told to look again.
//
// The attempt is recorded when the run is queued, not when it ends: a run
// that dies without reporting has still used its (head, base) pair, and the
// brief must not offer the pair again while the run is in flight.

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/model"
)

// ConflictFixExpect is the PR state a conflict fix was checked against.
type ConflictFixExpect struct {
	PRURL    string
	HeadSHA  string
	BaseSHA  string
	Attempts int
}

// CreateConflictFixRun queues r (a worker run on the PR's ticket) with
// purpose conflict_fix and records the attempt in pull_requests: attempts+1
// and last_attempt_{head,base,run_id}. It returns ErrConflict (wrapped, with
// the reason) when the ticket has an active run or the PR row no longer
// matches want; nothing is written then.
func (s *Store) CreateConflictFixRun(ctx context.Context, r model.AgentRun, want ConflictFixExpect) (model.AgentRun, model.PullRequest, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.AgentRun{}, model.PullRequest{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	run, pr, err := s.CreateConflictFixRunTx(ctx, tx, r, want)
	if err != nil {
		return model.AgentRun{}, model.PullRequest{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.AgentRun{}, model.PullRequest{}, err
	}
	s.notifyRunsChanged()
	return run, pr, nil
}

// CreateConflictFixRunTx is CreateConflictFixRun inside the caller's
// transaction (the conflict-fix event rule runs in the matcher's). The
// caller commits and notifies the runner.
func (s *Store) CreateConflictFixRunTx(ctx context.Context, tx pgx.Tx, r model.AgentRun, want ConflictFixExpect) (model.AgentRun, model.PullRequest, error) {
	if r.TicketID == nil || *r.TicketID == "" {
		return model.AgentRun{}, model.PullRequest{}, errors.New("a conflict fix needs a ticket")
	}
	url := model.CanonicalPRURL(want.PRURL)
	if url == "" {
		return model.AgentRun{}, model.PullRequest{}, fmt.Errorf("not a pull request URL: %q", want.PRURL)
	}
	t, err := lockTicket(ctx, tx, "id = $1", *r.TicketID)
	if err != nil {
		return model.AgentRun{}, model.PullRequest{}, err
	}
	if model.CanonicalPRURL(t.PRURL) != url {
		return model.AgentRun{}, model.PullRequest{}, fmt.Errorf("%w: %s's pr_url changed since the check", ErrConflict, t.Key)
	}
	var active int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM agent_runs WHERE ticket_id = $1 AND status IN `+activeRunStatusesSQL,
		t.ID).Scan(&active); err != nil {
		return model.AgentRun{}, model.PullRequest{}, err
	}
	if active > 0 {
		return model.AgentRun{}, model.PullRequest{}, fmt.Errorf("%w: %s already has %d active run(s)", ErrConflict, t.Key, active)
	}
	pr, ok, err := getPullRequestTx(ctx, tx, url)
	if err != nil {
		return model.AgentRun{}, model.PullRequest{}, err
	}
	switch {
	case !ok || pr.TicketID != t.ID:
		return model.AgentRun{}, model.PullRequest{}, fmt.Errorf("%w: %s's PR is no longer recorded", ErrConflict, t.Key)
	case pr.Mergeable != model.MergeableConflicting:
		return model.AgentRun{}, model.PullRequest{}, fmt.Errorf("%w: %s's PR is %s now", ErrConflict, t.Key, pr.Mergeable)
	case pr.HeadSHA != want.HeadSHA || pr.BaseSHA != want.BaseSHA || pr.Attempts != want.Attempts:
		return model.AgentRun{}, model.PullRequest{}, fmt.Errorf("%w: %s's PR changed since the check (a new probe or another attempt)", ErrConflict, t.Key)
	}

	r.Purpose = model.PurposeConflictFix
	run, err := createRunTx(ctx, tx, r)
	if err != nil {
		return model.AgentRun{}, model.PullRequest{}, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE pull_requests
		SET attempts = attempts + 1, last_attempt_head = head_sha, last_attempt_base = base_sha,
		    last_attempt_run_id = $2, updated_at = now()
		WHERE pr_url = $1
	`, url, run.ID); err != nil {
		return model.AgentRun{}, model.PullRequest{}, err
	}
	pr.Attempts++
	pr.LastAttemptHead, pr.LastAttemptBase, pr.LastAttemptRunID = pr.HeadSHA, pr.BaseSHA, run.ID
	return run, pr, nil
}
