package store

// Runner stack linking (INFRA-151, sub-ticket 4 of INFRA-143).
//
// The orchestrator opts a dependency edge into stacking with
// SetDependencyStacked; the worker then opens its PR against the blocker's
// head branch; the runner links the two PRs into a native GitHub stack via
// `gh stack link` (REST `POST /repos/{owner}/{repo}/stacks` or `/add`
// fallback) and reports the outcome here. The server never calls GitHub:
// ListStackLinkTargets returns the stacked edges whose PRs are ready to
// link (gated by PROJECTS_STACKED_DISPATCH), and RecordStackLink records a
// successful link or counts failed attempts, marking the edge failed and
// posting a thread note after MaxStackLinkAttempts. The PR probe and
// pull_request.stacked webhooks then refresh pull_requests.stack_*.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/redact"
)

// ListStackLinkTargets returns every active project with a repository and
// the stacked dependency edges the runner may link on GitHub: status "" or
// "pending", both PRs stored (open, non-draft, agent-authored, same repo),
// dependent PR base == blocker PR head, and blocker in_review without
// changes-requested. Targets are ordered bottom-up within a project so a
// lower edge links before the edge stacked on it. Projects with no target
// are omitted. Dormant (empty) while PROJECTS_STACKED_DISPATCH is off.
func (s *Store) ListStackLinkTargets(ctx context.Context) ([]model.StackLinkTargetProject, error) {
	if !s.StackedDispatch {
		return []model.StackLinkTargetProject{}, nil
	}
	rows, err := s.pool.Query(ctx, `
		WITH RECURSIVE chain_depth(ticket_id, blocker_id, depth) AS (
			SELECT d.ticket_id, d.blocker_id, 0
			FROM ticket_dependencies d
			WHERE d.stacked
			  AND NOT EXISTS (
				SELECT 1 FROM ticket_dependencies lower
				WHERE lower.ticket_id = d.blocker_id AND lower.stacked
			  )
			UNION ALL
			SELECT d.ticket_id, d.blocker_id, cd.depth + 1
			FROM ticket_dependencies d
			JOIN chain_depth cd ON d.blocker_id = cd.ticket_id
			WHERE d.stacked
		)
		SELECT p.slug, p.repo_url, COALESCE(NULLIF(p.base_branch, ''), 'main'),
		       t.key, b.key, dp.pr_url, dp.number, bp.pr_url, bp.number,
		       d.stack_base_ref, dp.head_ref, bp.stack_number,
		       d.stack_link_status, d.stack_link_attempts
		FROM ticket_dependencies d
		JOIN chain_depth cd ON cd.ticket_id = d.ticket_id AND cd.blocker_id = d.blocker_id
		JOIN tickets t ON t.id = d.ticket_id
		JOIN tickets b ON b.id = d.blocker_id
		JOIN projects p ON p.id = t.project_id
		JOIN pull_requests bp ON bp.ticket_id = b.id AND bp.pr_url = d.stack_base_pr_url
		JOIN pull_requests dp ON dp.ticket_id = t.id AND dp.pr_url = `+canonicalPRURLSQL("t.pr_url")+`
		WHERE p.archived_at IS NULL AND p.repo_url <> ''
		  AND b.project_id = p.id
		  AND d.stacked
		  AND d.stack_link_status IN ('', 'pending')
		  AND t.status NOT IN ('done', 'wontfix')
		  AND b.status = 'in_review'
		  AND NOT (b.labels @> '["changes-requested"]'::jsonb)
		  AND `+canonicalPRURLSQL("b.pr_url")+` = d.stack_base_pr_url
		  AND d.stack_base_ref <> ''
		  AND bp.head_ref = d.stack_base_ref
		  AND dp.base_ref = bp.head_ref
		  AND dp.number > 0 AND bp.number > 0
		  AND NOT bp.draft AND NOT bp.cross_repo
		  AND lower(bp.author) = 'app/shamrock-agents'
		  AND NOT dp.draft AND NOT dp.cross_repo
		  AND lower(dp.author) = 'app/shamrock-agents'
		ORDER BY p.created_at ASC, cd.depth ASC, t.number ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.StackLinkTargetProject{}
	index := map[string]int{}
	for rows.Next() {
		var (
			slug, repoURL, baseBranch string
			tg                        model.StackLinkTarget
		)
		if err := rows.Scan(&slug, &repoURL, &baseBranch,
			&tg.Key, &tg.BlockerKey, &tg.PRURL, &tg.Number, &tg.BasePRURL, &tg.BaseNumber,
			&tg.BaseRef, &tg.HeadRef, &tg.StackNumber, &tg.StackLinkStatus, &tg.Attempts); err != nil {
			return nil, err
		}
		i, ok := index[slug]
		if !ok {
			index[slug] = len(out)
			out = append(out, model.StackLinkTargetProject{
				Slug: slug, RepoURL: repoURL, BaseBranch: baseBranch,
				Targets: []model.StackLinkTarget{},
			})
			i = len(out) - 1
		}
		out[i].Targets = append(out[i].Targets, tg)
	}
	return out, rows.Err()
}

func stackLinkErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrStackValidation, fmt.Sprintf(format, args...))
}

// RecordStackLink records one runner stack-link outcome for a stacked
// dependency edge. A successful link stores stack_link_status=linked with
// the stack number and method ("gh-stack" or "rest"), idempotently. A failed
// attempt increments stack_link_attempts and stores pending until
// model.MaxStackLinkAttempts, then stores failed and returns a notice to
// post once on the ticket's thread. It returns ErrNotFound for an unknown
// project/ticket/stacked edge and ErrStackValidation for a mismatched edge.
func (s *Store) RecordStackLink(ctx context.Context, r model.StackLinkReport) (model.StackLinkResult, error) {
	projectSlug := strings.TrimSpace(r.Project)
	ticketKey := strings.TrimSpace(r.TicketKey)
	prURL := model.CanonicalPRURL(r.PRURL)
	basePRURL := model.CanonicalPRURL(r.BasePRURL)
	if projectSlug == "" || ticketKey == "" || prURL == "" {
		return model.StackLinkResult{}, errors.New("project, ticket_key and pr_url are required")
	}
	if r.BasePRURL != "" && basePRURL == "" {
		return model.StackLinkResult{}, stackLinkErr("invalid base_pr_url %q", r.BasePRURL)
	}
	linked := r.Linked || strings.EqualFold(strings.TrimSpace(r.Status), "linked")
	method := strings.ToLower(strings.TrimSpace(r.Method))
	if linked {
		if method == "" {
			method = model.StackLinkMethodGhStack
		}
		if method != model.StackLinkMethodGhStack && method != model.StackLinkMethodREST {
			return model.StackLinkResult{}, stackLinkErr("invalid stack link method %q", r.Method)
		}
	}
	if r.StackNumber < 0 {
		return model.StackLinkResult{}, stackLinkErr("invalid stack number %d", r.StackNumber)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.StackLinkResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var projectID string
	err = tx.QueryRow(ctx, `
		SELECT id FROM projects WHERE slug = $1 AND archived_at IS NULL
	`, projectSlug).Scan(&projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.StackLinkResult{}, ErrNotFound
	}
	if err != nil {
		return model.StackLinkResult{}, err
	}
	t, err := lockTicket(ctx, tx, "upper(key) = upper($1) AND project_id = $2", ticketKey, projectID)
	if err != nil {
		return model.StackLinkResult{}, err
	}
	if model.CanonicalPRURL(t.PRURL) != prURL {
		return model.StackLinkResult{}, stackLinkErr("%s's pr_url is another PR", t.Key)
	}

	var (
		blockerID, blockerKey                      string
		curStatus, curError, curBasePRURL, curMeth string
		curNumber, curAttempts                     int
	)
	err = tx.QueryRow(ctx, `
		SELECT d.blocker_id, b.key, d.stack_base_pr_url, d.stack_link_status,
		       d.stack_link_error, d.stack_link_attempts, d.stack_link_number, d.stack_link_method
		FROM ticket_dependencies d
		JOIN tickets b ON b.id = d.blocker_id
		WHERE d.ticket_id = $1 AND d.stacked
		FOR UPDATE OF d
	`, t.ID).Scan(&blockerID, &blockerKey, &curBasePRURL, &curStatus, &curError, &curAttempts, &curNumber, &curMeth)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.StackLinkResult{}, fmt.Errorf("%w: %s has no stacked dependency edge", ErrNotFound, t.Key)
	}
	if err != nil {
		return model.StackLinkResult{}, err
	}
	if r.BlockerKey != "" && !strings.EqualFold(strings.TrimSpace(r.BlockerKey), blockerKey) {
		return model.StackLinkResult{}, stackLinkErr("%s is stacked on %s, not %s", t.Key, blockerKey, r.BlockerKey)
	}
	if basePRURL != "" && basePRURL != curBasePRURL {
		return model.StackLinkResult{}, stackLinkErr("%s's stacked base PR is %s, not %s", t.Key, curBasePRURL, basePRURL)
	}

	result := model.StackLinkResult{}
	if linked {
		if curStatus == StackLinkStatusLinked {
			result.Linked = true
			result.Status = StackLinkStatusLinked
			result.Attempts = curAttempts
			result.StackNumber = curNumber
			result.Method = curMeth
			if err := tx.Commit(ctx); err != nil {
				return model.StackLinkResult{}, err
			}
			return result, nil
		}
		if r.StackNumber > 0 {
			curNumber = r.StackNumber
		}
		if _, err := tx.Exec(ctx, `
			UPDATE ticket_dependencies
			SET stack_link_status = $2,
			    stack_link_error = '',
			    stack_link_number = $3,
			    stack_link_method = $4
			WHERE ticket_id = $1 AND blocker_id = $5
		`, t.ID, StackLinkStatusLinked, curNumber, method, blockerID); err != nil {
			return model.StackLinkResult{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE tickets SET updated_at = now() WHERE id = $1`, t.ID); err != nil {
			return model.StackLinkResult{}, err
		}
		changes := map[string]any{
			"stacked_dependency": map[string]any{
				"blocker":      blockerKey,
				"link_status":  map[string]any{"from": curStatus, "to": StackLinkStatusLinked},
				"stack_number": curNumber,
				"method":       method,
			},
		}
		if err := recordTicketLinkChange(ctx, tx, linkChangeTarget{
			ID: t.ID, ProjectID: t.ProjectID, Key: t.Key, PRURL: t.PRURL,
		}, nil, "runner", changes); err != nil {
			return model.StackLinkResult{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return model.StackLinkResult{}, err
		}
		s.notifyTicketsChanged(t.ID)
		result.Linked = true
		result.Changed = true
		result.Status = StackLinkStatusLinked
		result.Attempts = curAttempts
		result.StackNumber = curNumber
		result.Method = method
		return result, nil
	}

	// Failure report. Never downgrade an already linked edge, and keep a
	// terminal failed edge idempotent.
	if curStatus == StackLinkStatusLinked {
		result.Linked = true
		result.Status = StackLinkStatusLinked
		result.Attempts = curAttempts
		result.StackNumber = curNumber
		result.Method = curMeth
		if err := tx.Commit(ctx); err != nil {
			return model.StackLinkResult{}, err
		}
		return result, nil
	}
	if curStatus == StackLinkStatusFailed {
		result.Status = StackLinkStatusFailed
		result.Attempts = curAttempts
		if err := tx.Commit(ctx); err != nil {
			return model.StackLinkResult{}, err
		}
		return result, nil
	}
	errText := strings.TrimSpace(r.Error)
	if errText == "" {
		errText = "stack link failed"
	}
	errText = truncateStackLinkError(redact.Redact(errText))
	attempts := curAttempts + 1
	status := StackLinkStatusPending
	if attempts >= model.MaxStackLinkAttempts {
		status = StackLinkStatusFailed
	}
	if _, err := tx.Exec(ctx, `
		UPDATE ticket_dependencies
		SET stack_link_status = $2, stack_link_error = $3, stack_link_attempts = $4
		WHERE ticket_id = $1 AND blocker_id = $5
	`, t.ID, status, errText, attempts, blockerID); err != nil {
		return model.StackLinkResult{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE tickets SET updated_at = now() WHERE id = $1`, t.ID); err != nil {
		return model.StackLinkResult{}, err
	}
	changes := map[string]any{
		"stacked_dependency": map[string]any{
			"blocker":     blockerKey,
			"link_status": map[string]any{"from": curStatus, "to": status},
			"attempts":    attempts,
			"error":       errText,
		},
	}
	if err := recordTicketLinkChange(ctx, tx, linkChangeTarget{
		ID: t.ID, ProjectID: t.ProjectID, Key: t.Key, PRURL: t.PRURL,
	}, nil, "runner", changes); err != nil {
		return model.StackLinkResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.StackLinkResult{}, err
	}
	s.notifyTicketsChanged(t.ID)
	if status == StackLinkStatusFailed {
		msg := fmt.Sprintf("Stack link failed for %s -> %s (%s) after %d attempts: %s. The dependency stays stacked in Projects; fix the error and re-link, or unstack with stack_dependency(stacked=false).", t.Key, blockerKey, prURL, attempts, errText)
		s.postStackedDepNotices(ctx, []StackedDepNotice{{
			ProjectID: t.ProjectID, DependentID: t.ID, DependentKey: t.Key, BlockerKey: blockerKey, Content: msg,
		}})
	}
	result.Status = status
	result.Attempts = attempts
	result.Changed = true
	return result, nil
}

func truncateStackLinkError(s string) string {
	const max = 1000
	if len(s) <= max {
		return s
	}
	return strings.TrimSpace(s[:max]) + "…"
}
