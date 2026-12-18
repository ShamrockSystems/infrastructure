package store

// Auto-merge arming for reviewed agent PRs (INFRA-126, part C of INFRA-122).
//
// The server never calls GitHub: it lists the PRs the herdr runner may arm
// (POST /v1/runner/prs/arm-targets), records the head the runner armed after
// checking the mutation succeeded (POST /v1/runner/prs/armed), and keeps the
// probe's queue_state=ejected backstop. The rules live here and in
// CheckArmTarget, mirroring the conflict-fix guardrails:
//
//   - the ticket is in_review, has a pr_url and review-approved, and carries
//     none of merge-conflict, merge-conflict-manual or queue-failed;
//   - its PR is open (a pull_requests row exists only while it is open), not
//     a draft, not cross-repo, authored by shamrock-agents, based on the
//     project's base branch, and not a layer of a native GitHub stack (no
//     stacked PRs, as in orchestration/conflicts.go; INFRA-142 refuses the
//     bottom layer too, whose base is the base branch);
//   - its head is the head the latest approving reviewer run saw
//     (agent_runs.review_head_sha, which lifecycle fills at finish if the run
//     was queued without one); and
//   - that head was not ejected from the merge queue (queue_state=ejected or
//     the queue-failed label).
//
// Arming requires no run in flight: the ticket is only labelled
// review-approved after its reviewer finished, and an approved PR stays
// in_review until merged or sent back.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

const (
	labelReviewApproved = "review-approved"
	queueStateEjected   = "ejected"
	// QueueMissedWebhookReason is the backstop's dequeue reason when the
	// probe saw an armed head with no autoMergeRequest and no queue-failed
	// label (the dequeue webhook was missed).
	QueueMissedWebhookReason = "unknown (missed webhook)"
	// agentPRAuthor is the author gh reports for PRs the Shamrock Agents app
	// opened (orchestration.AgentPRAuthor has the same value; store must not
	// import orchestration).
	agentPRAuthor = "app/shamrock-agents"
)

// CheckArmTarget decides whether ticket t's PR, as the probe recorded it
// (pr, nil if never probed), may have merge-queue auto-merge enabled for the
// reviewed head. baseBranch "" means main. A nil error allows arming.
func CheckArmTarget(t model.Ticket, baseBranch string, pr *model.PullRequest, reviewedHead string) error {
	if baseBranch == "" {
		baseBranch = "main"
	}
	if t.Status != model.StatusInReview {
		return fmt.Errorf("%s is %s, not in_review: only a reviewed PR is armed", t.Key, t.Status)
	}
	url := model.CanonicalPRURL(t.PRURL)
	if url == "" {
		return fmt.Errorf("%s has no pull request", t.Key)
	}
	if !slices.Contains(t.Labels, labelReviewApproved) {
		return fmt.Errorf("%s is not labelled %s", t.Key, labelReviewApproved)
	}
	for _, l := range []string{model.LabelMergeConflict, model.LabelMergeConflictManual, model.LabelQueueFailed} {
		if slices.Contains(t.Labels, l) {
			return fmt.Errorf("%s carries %s: it is not armed", t.Key, l)
		}
	}
	if pr == nil {
		return fmt.Errorf("%s's PR has not been probed yet", t.Key)
	}
	if model.CanonicalPRURL(pr.PRURL) != url {
		return fmt.Errorf("%s's recorded PR is %s, not %s", t.Key, pr.PRURL, url)
	}
	if pr.Number <= 0 || pr.HeadSHA == "" {
		return fmt.Errorf("%s's PR has no number or head", t.Key)
	}
	if pr.Draft {
		return fmt.Errorf("%s's PR is a draft", t.Key)
	}
	if pr.CrossRepo {
		return fmt.Errorf("%s's PR comes from another repository", t.Key)
	}
	if !strings.EqualFold(pr.Author, agentPRAuthor) {
		return fmt.Errorf("%s's PR was opened by %q, not %s", t.Key, pr.Author, agentPRAuthor)
	}
	if pr.BaseRef != baseBranch {
		return fmt.Errorf("%s's PR targets %q, not the project's base branch %q", t.Key, pr.BaseRef, baseBranch)
	}
	// A native stack's bottom layer targets the base branch too, but
	// arming it alone merges only that layer (INFRA-141 pilot); stack
	// arming is INFRA-144's, so every stacked PR is refused here (INFRA-142).
	if pr.IsStacked() {
		return fmt.Errorf("%s's PR is layer %d of stack #%d: stacked PRs are not armed", t.Key, pr.Stack.Position, pr.Stack.Number)
	}
	if pr.QueueState == queueStateEjected {
		return fmt.Errorf("%s's PR head %s was ejected from the merge queue", t.Key, shortSHA(pr.HeadSHA))
	}
	if strings.TrimSpace(reviewedHead) == "" {
		return fmt.Errorf("%s has no recorded reviewed head", t.Key)
	}
	if pr.HeadSHA != reviewedHead {
		return fmt.Errorf("%s's PR head %s is not the reviewed head %s", t.Key, shortSHA(pr.HeadSHA), shortSHA(reviewedHead))
	}
	return nil
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// approvedReviewHeadTx returns the PR head the ticket's latest completed
// reviewer run approved (run.finished with verdict approve), or "" if none.
// A later comment review does not count as an approval, and the label
// review-approved must also still be present (CheckArmTarget checks it). If
// no verdict event has survived (old run, or a test fixture that records a
// finished reviewer run directly), it falls back to the latest completed
// reviewer run's review_head_sha, the head review_delta.go tracks; the label
// and head equality still gate arming.
func approvedReviewHeadTx(ctx context.Context, q querier, ticketID string) (string, error) {
	var head string
	err := q.QueryRow(ctx, `
		SELECT COALESCE((
			SELECT r.review_head_sha
			FROM agent_runs r
			JOIN events e ON e.run_id = r.id
			WHERE r.ticket_id = $1 AND r.assumed_role = 'reviewer'
			  AND r.status NOT IN `+activeRunStatusesSQL+`
			  AND e.type = 'run.finished'
			  AND e.data->>'verdict' = 'approve'
			  AND r.review_head_sha <> ''
			ORDER BY r.created_at DESC, e.seq DESC
			LIMIT 1
		), (
			SELECT r.review_head_sha
			FROM agent_runs r
			WHERE r.ticket_id = $1 AND r.assumed_role = 'reviewer'
			  AND r.status NOT IN `+activeRunStatusesSQL+`
			  AND r.review_head_sha <> ''
			ORDER BY r.created_at DESC
			LIMIT 1
		), '')
	`, ticketID).Scan(&head)
	return head, err
}

// ListArmTargets returns every active project with a repository and the
// reviewed PRs the runner may enable auto-merge for. Projects with no target
// are omitted, so the runner makes no GitHub calls for them.
func (s *Store) ListArmTargets(ctx context.Context) ([]model.ArmTargetProject, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT p.id, p.slug, p.repo_url, p.base_branch,
		       t.id, t.key, t.number, t.status, t.pr_url, t.source_trust, t.labels,
		       COALESCE(ar.review_head_sha, '')
		FROM projects p
		JOIN tickets t ON t.project_id = p.id
		LEFT JOIN LATERAL (
			SELECT COALESCE(
				(SELECT r.review_head_sha
				 FROM agent_runs r
				 JOIN events e ON e.run_id = r.id
				 WHERE r.ticket_id = t.id AND r.assumed_role = 'reviewer'
				   AND r.status NOT IN `+activeRunStatusesSQL+`
				   AND e.type = 'run.finished'
				   AND e.data->>'verdict' = 'approve'
				   AND r.review_head_sha <> ''
				 ORDER BY r.created_at DESC, e.seq DESC
				 LIMIT 1),
				(SELECT r.review_head_sha
				 FROM agent_runs r
				 WHERE r.ticket_id = t.id AND r.assumed_role = 'reviewer'
				   AND r.status NOT IN `+activeRunStatusesSQL+`
				   AND r.review_head_sha <> ''
				 ORDER BY r.created_at DESC
				 LIMIT 1),
				''
			) AS review_head_sha
		) ar ON true
		WHERE p.archived_at IS NULL AND p.repo_url <> ''
		  AND t.status = 'in_review' AND t.pr_url <> ''
		ORDER BY p.created_at ASC, t.number ASC
	`)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		project      model.ArmTargetProject
		ticket       model.Ticket
		reviewedHead string
	}
	var candidates []candidate
	for rows.Next() {
		var (
			c         candidate
			projectID string
			ticketID  string
			labels    []byte
		)
		c.project = model.ArmTargetProject{Targets: []model.ArmTarget{}}
		if err := rows.Scan(&projectID, &c.project.Slug, &c.project.RepoURL, &c.project.BaseBranch,
			&ticketID, &c.ticket.Key, &c.ticket.Number, &c.ticket.Status, &c.ticket.PRURL,
			&c.ticket.SourceTrust, &labels, &c.reviewedHead); err != nil {
			rows.Close()
			return nil, err
		}
		c.ticket.ID = ticketID
		c.ticket.ProjectID = projectID
		c.ticket.ProjectSlug = c.project.Slug
		_ = json.Unmarshal(labels, &c.ticket.Labels)
		if c.ticket.Labels == nil {
			c.ticket.Labels = []string{}
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := []model.ArmTargetProject{}
	index := map[string]int{}
	for _, c := range candidates {
		pr, err := s.GetPullRequestForTicket(ctx, c.ticket.ID)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := CheckArmTarget(c.ticket, c.project.BaseBranch, &pr, c.reviewedHead); err != nil {
			continue
		}
		i, ok := index[c.project.Slug]
		if !ok {
			index[c.project.Slug] = len(out)
			c.project.Targets = []model.ArmTarget{}
			out = append(out, c.project)
			i = len(out) - 1
		}
		out[i].Targets = append(out[i].Targets, model.ArmTarget{
			Key:     c.ticket.Key,
			PRURL:   pr.PRURL,
			Number:  pr.Number,
			HeadSHA: pr.HeadSHA,
		})
	}
	return out, nil
}

// RecordPullRequestArmed records that the runner enabled auto-merge for the
// ticket's PR head. It re-checks the arm rules against the locked ticket and
// PR row, stores armed_head_sha/armed_at, and emits the arm event. changed
// is false when that head was already recorded, so a retry is idempotent and
// posts no second ticket message.
func (s *Store) RecordPullRequestArmed(ctx context.Context, projectSlug, ticketKey, prURL, headSHA string) (model.Ticket, model.PullRequest, bool, error) {
	url := model.CanonicalPRURL(prURL)
	headSHA = strings.TrimSpace(headSHA)
	if url == "" || headSHA == "" || strings.TrimSpace(ticketKey) == "" {
		return model.Ticket{}, model.PullRequest{}, false, errors.New("ticket key, PR URL and head SHA are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Ticket{}, model.PullRequest{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var projectID, baseBranch string
	err = tx.QueryRow(ctx, `
		SELECT id, COALESCE(NULLIF(base_branch, ''), 'main')
		FROM projects WHERE slug = $1 AND archived_at IS NULL
	`, projectSlug).Scan(&projectID, &baseBranch)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, model.PullRequest{}, false, ErrNotFound
	}
	if err != nil {
		return model.Ticket{}, model.PullRequest{}, false, err
	}
	t, err := lockTicket(ctx, tx, "upper(key) = upper($1) AND project_id = $2", ticketKey, projectID)
	if errors.Is(err, ErrNotFound) {
		return model.Ticket{}, model.PullRequest{}, false, ErrNotFound
	}
	if err != nil {
		return model.Ticket{}, model.PullRequest{}, false, err
	}
	if model.CanonicalPRURL(t.PRURL) != url {
		return model.Ticket{}, model.PullRequest{}, false, fmt.Errorf("%s's pr_url is another PR", t.Key)
	}
	pr, hadRow, err := getPullRequestTx(ctx, tx, url)
	if err != nil {
		return model.Ticket{}, model.PullRequest{}, false, err
	}
	if !hadRow || pr.TicketID != t.ID {
		return model.Ticket{}, model.PullRequest{}, false, ErrNotFound
	}
	reviewedHead, err := approvedReviewHeadTx(ctx, tx, t.ID)
	if err != nil {
		return model.Ticket{}, model.PullRequest{}, false, err
	}
	if err := CheckArmTarget(ticketFromLocked(t), baseBranch, &pr, reviewedHead); err != nil {
		return model.Ticket{}, model.PullRequest{}, false, err
	}
	if headSHA != reviewedHead {
		return model.Ticket{}, model.PullRequest{}, false, fmt.Errorf("%s: head %s is not the reviewed head %s", t.Key, shortSHA(headSHA), shortSHA(reviewedHead))
	}
	if pr.ArmedHeadSHA == headSHA && pr.ArmedAt != nil {
		_ = tx.Rollback(ctx)
		return ticketFromLocked(t), pr, false, nil
	}

	if _, err := tx.Exec(ctx, `
		UPDATE pull_requests
		SET armed_head_sha = $2, armed_at = now(), queue_state = '', updated_at = now()
		WHERE pr_url = $1
	`, url, headSHA); err != nil {
		return model.Ticket{}, model.PullRequest{}, false, err
	}
	// Same type as INFRA-124's auto_merge_enabled webhook, marked
	// reconciled=true: the arm is visible here even if that delivery is
	// delayed or missed.
	if _, err := events.Emit(ctx, tx, events.Event{
		Type:      events.TypeGithubPullRequestAutoMergeEnabled,
		Source:    events.SourceGitHub,
		ProjectID: t.ProjectID,
		TicketID:  t.ID,
		Subject:   t.Key,
		TrustTier: model.TrustInternal,
		Data: events.PullRequestData{
			Number:     pr.Number,
			HeadSHA:    headSHA,
			Actor:      agentPRAuthor,
			Reconciled: true,
		},
	}); err != nil {
		return model.Ticket{}, model.PullRequest{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Ticket{}, model.PullRequest{}, false, err
	}
	pr.ArmedHeadSHA = headSHA
	pr.QueueState = ""
	return ticketFromLocked(t), pr, true, nil
}

// ticketFromLocked converts the reconciler's locked ticket row to the model
// CheckArmTarget reads, leaving fields it doesn't use empty.
func ticketFromLocked(t lockedTicket) model.Ticket {
	return model.Ticket{
		ID:        t.ID,
		ProjectID: t.ProjectID,
		Key:       t.Key,
		PRURL:     t.PRURL,
		Status:    t.Status,
		Labels:    t.Labels,
	}
}

// setQueueFailedLabelTx adds or removes queue-failed on the locked ticket t,
// keeping t.Labels in step so a later reconcileLabelTx in the same
// transaction doesn't drop the change. ServerLabels is set because the label
// is server-managed; returns whether the labels changed.
func setQueueFailedLabelTx(ctx context.Context, tx pgx.Tx, t *lockedTicket, want bool) (bool, error) {
	has := slices.Contains(t.Labels, model.LabelQueueFailed)
	if has == want {
		return false, nil
	}
	labels := make([]string, 0, len(t.Labels)+1)
	for _, l := range t.Labels {
		if l == model.LabelQueueFailed {
			continue
		}
		labels = append(labels, l)
	}
	if want {
		labels = append(labels, model.LabelQueueFailed)
	}
	updated, err := updateTicket(ctx, tx, t.ID, UpdateTicketParams{Labels: labels, HasLabels: true, ServerLabels: true}, nil, "system")
	if err != nil {
		return false, err
	}
	t.Labels = updated.Labels
	return true, nil
}
