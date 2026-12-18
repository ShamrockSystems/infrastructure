package store

// Opt-in stacked dependencies (INFRA-148, sub-ticket 1 of INFRA-143):
// validation, linearity enforcement, stack-satisfied gating, run base
// snapshotting, and blocker/PR lifecycle handling.
//
// Hard depends_on edges (ticket_dependencies.stacked = false) remain
// strictly blocking until the blocker is done/wontfix. Opting an existing
// edge into stacking via SetDependencyStacked requires
// PROJECTS_STACKED_DISPATCH (Store.StackedDispatch = true); unstacking is
// always allowed so rollback works cleanly even with the flag turned off.
//
// Validation serializes on the chain's ticket rows (locked in sorted ID
// order via lockLinkTickets) and is backed by Postgres partial unique
// indexes enforcing at most one outgoing stacked edge per ticket and one
// incoming stacked edge per blocker (no forks, no fan-in).
//
// Blocker lifecycle changes never kill in-flight runs and never silently
// rebase or retarget branches: done/wontfix clear stacked = false with an
// explanatory note on each dependent's thread; blocked/triage/backlog,
// changes_requested, PR replacement/close/draft, and unexpected retargets
// leave the edge unsatisfied so new dispatches and forward transitions
// re-block automatically, and emit a clear thread note.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/workspace"
)

const (
	// MaxStackChainLength caps the open stacked-PR chain depth (INFRA-140 /
	// INFRA-143). Counted from stacked edges and open pull_requests rows,
	// never from pull_requests.stack_size (which includes merged layers).
	MaxStackChainLength = model.MaxStackChainLength

	StackLinkStatusNone    = ""
	StackLinkStatusPending = "pending"
	StackLinkStatusLinked  = "linked"
	StackLinkStatusFailed  = "failed"

	labelChangesRequested = "changes-requested"
	labelSwarmEligible    = "swarm-eligible"
)

var (
	// ErrStackedDispatchDisabled rejects enabling stacked dependencies while
	// PROJECTS_STACKED_DISPATCH is off.
	ErrStackedDispatchDisabled = errors.New("stacked dependency dispatch is disabled")
	// ErrStackValidation rejects stacked dependency opt-in that violates
	// linearity, blocker state/PR, trust, repo, or chain-length rules.
	ErrStackValidation = errors.New("stacked dependency validation failed")
)

// canonicalPRURLSQL normalizes a GitHub PR URL column to match
// model.CanonicalPRURL (https, lowercase host/owner/repo, no .git or trailing
// slash/subpath), so tickets.pr_url (which may preserve original case) matches
// canonical pull_requests.pr_url and ticket_dependencies.stack_base_pr_url.
func canonicalPRURLSQL(expr string) string {
	return `regexp_replace(regexp_replace(lower(btrim(` + expr + `)), '^https?://([^/]+/[^/]+)/([^/]+?)(?:\.git)?/pull/([0-9]+).*$', 'https://\1/\2/pull/\3'), '/+$', '')`
}

// stackSatisfiedSQL evaluates whether a ticket_dependencies row `d` is
// currently stack-satisfied. Callers must alias:
//   - d   : ticket_dependencies
//   - b   : tickets (d.blocker_id)
//   - bp  : projects (b.project_id)
//   - bpr : LEFT JOIN pull_requests ON bpr.ticket_id = b.id AND bpr.pr_url = d.stack_base_pr_url
//   - bd  : LEFT JOIN ticket_dependencies ON bd.ticket_id = b.id AND bd.stacked
//
// Because idx_ticket_dependencies_stacked_ticket guarantees at most one
// outgoing stacked edge per ticket, joining bd never multiplies rows.
var stackSatisfiedSQL = `(
	d.stacked
	AND b.status = 'in_review'
	AND NOT (b.labels @> '["changes-requested"]'::jsonb)
	AND d.stack_base_pr_url <> ''
	AND d.stack_base_ref <> ''
	AND ` + canonicalPRURLSQL("b.pr_url") + ` = d.stack_base_pr_url
	AND bpr.pr_url IS NOT NULL
	AND NOT bpr.draft
	AND NOT bpr.cross_repo
	AND lower(bpr.author) = 'app/shamrock-agents'
	AND bpr.head_ref = d.stack_base_ref
	AND bpr.mergeable <> 'CONFLICTING'
	AND (
		bpr.base_ref = COALESCE(NULLIF(bd.stack_base_ref, ''), NULLIF(bp.base_branch, ''), 'main')
		OR (bd.stack_base_ref IS NULL AND bpr.stack_number > 0 AND bpr.stack_position > 1 AND bpr.base_ref <> '')
	)
	AND (bpr.stack_number = 0 OR bpr.stack_base_ref = '' OR bpr.stack_base_ref = COALESCE(NULLIF(bp.base_branch, ''), 'main'))
)`

// StackedDepNotice is a server-generated lifecycle note for a stacked
// dependent ticket's thread. Delivered after transaction commit via the
// store's TicketNoteHook (Discord in production) or directly into
// channel_messages when no hook is installed.
type StackedDepNotice struct {
	ProjectID    string
	DependentID  string
	DependentKey string
	BlockerKey   string
	Content      string
}

func (s *Store) postStackedDepNotices(ctx context.Context, notices []StackedDepNotice) {
	if len(notices) == 0 {
		return
	}
	s.ticketNoteMu.RLock()
	hook := s.ticketNote
	s.ticketNoteMu.RUnlock()
	for _, n := range notices {
		if hook != nil {
			hook(ctx, n.DependentID, n.DependentKey, n.Content)
			continue
		}
		_, _ = s.AppendMessage(ctx, model.ChannelMessage{
			OwnerType:     model.OwnerTicket,
			OwnerID:       n.DependentID,
			Source:        "system",
			AssumedRole:   "system",
			AuthorDisplay: "Projects",
			TrustTier:     model.TrustInternal,
			Content:       n.Content,
		})
	}
}

func stackValidationErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrStackValidation, fmt.Sprintf(format, args...))
}

func isStackUniqueViolation(err error) (string, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		return "", false
	}
	switch pgErr.ConstraintName {
	case "idx_ticket_dependencies_stacked_ticket", "idx_ticket_dependencies_stacked_blocker":
		return pgErr.ConstraintName, true
	}
	return "", false
}

// collectStackedChainIDs returns every ticket ID connected to startIDs via
// stacked edges in either direction (downward to blockers and upward to
// dependents). Used only to discover the full set of rows to lock before
// re-reading and validating under row locks.
func collectStackedChainIDs(ctx context.Context, q querier, startIDs ...string) ([]string, error) {
	rows, err := q.Query(ctx, `
		WITH RECURSIVE chain(id) AS (
			SELECT unnest($1::text[])
			UNION
			SELECT CASE WHEN d.ticket_id = c.id THEN d.blocker_id ELSE d.ticket_id END
			FROM ticket_dependencies d
			JOIN chain c ON (d.ticket_id = c.id OR d.blocker_id = c.id)
			WHERE d.stacked
		)
		SELECT DISTINCT id FROM chain
	`, startIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

type ticketMeta struct {
	SourceTrust model.TrustTier
	Labels      []string
}

func getTicketMetaTx(ctx context.Context, q querier, id string) (ticketMeta, error) {
	var m ticketMeta
	var labels []byte
	if err := q.QueryRow(ctx, `SELECT source_trust, labels FROM tickets WHERE id = $1`, id).Scan(&m.SourceTrust, &labels); err != nil {
		return m, err
	}
	_ = json.Unmarshal(labels, &m.Labels)
	return m, nil
}

func getProjectRepoAndBaseTx(ctx context.Context, q querier, projectID string) (repoURL, baseBranch string, err error) {
	err = q.QueryRow(ctx, `SELECT repo_url, COALESCE(NULLIF(base_branch, ''), 'main') FROM projects WHERE id = $1`, projectID).Scan(&repoURL, &baseBranch)
	return repoURL, baseBranch, err
}

func listStackOpenTicketIDsTx(ctx context.Context, q querier, projectID string, stackNumber int) ([]string, error) {
	if stackNumber <= 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, `
		SELECT DISTINCT pr.ticket_id
		FROM pull_requests pr
		JOIN tickets t ON t.id = pr.ticket_id
		WHERE t.project_id = $1 AND pr.stack_number = $2
		  AND t.status NOT IN ('done', 'wontfix')
	`, projectID, stackNumber)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SetDependencyStacked opts an existing ticket_dependencies edge
// (ticketID -> blockerKey) into or out of stacked dependency dispatch.
//
// Enabling (stacked == true) requires s.StackedDispatch (PROJECTS_STACKED_DISPATCH)
// and enforces all linearity, state, PR, trust, repo, cycle, and open-chain-cap
// rules under row locks on the chain. Disabling (stacked == false) is always
// allowed so unstacking and rollback work with the flag off; it restores hard
// depends_on blocking immediately and posts a note on the dependent's thread.
func (s *Store) SetDependencyStacked(ctx context.Context, ticketID, blockerKey string, stacked bool, actorID *string, assumedRole string) (model.Ticket, error) {
	blockerKey = strings.TrimSpace(blockerKey)
	if stacked && !s.StackedDispatch {
		return model.Ticket{}, fmt.Errorf("%w: set PROJECTS_STACKED_DISPATCH=on to enable stacked dependencies", ErrStackedDispatchDisabled)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Ticket{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	subjectLookup, err := lookupTicketByID(ctx, tx, ticketID)
	if err != nil {
		return model.Ticket{}, err
	}
	blockerLookup, err := lookupTicketByKey(ctx, tx, blockerKey)
	if err != nil {
		return model.Ticket{}, err
	}
	if blockerLookup.ID == subjectLookup.ID {
		return model.Ticket{}, fmt.Errorf("%w: %s", ErrSelfRelation, subjectLookup.Key)
	}
	if blockerLookup.ProjectID != subjectLookup.ProjectID {
		return model.Ticket{}, fmt.Errorf("%w: %s is in another project", ErrCrossProject, blockerLookup.Key)
	}

	// Lock the whole connected stacked chain plus both endpoints in sorted ID
	// order so concurrent stack edits serialize without deadlocking.
	chainIDs, err := collectStackedChainIDs(ctx, tx, subjectLookup.ID, blockerLookup.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	locked, err := lockLinkTickets(ctx, tx, chainIDs...)
	if err != nil {
		return model.Ticket{}, err
	}
	subject := locked[subjectLookup.ID]
	blocker := locked[blockerLookup.ID]
	if blocker.ProjectID != subject.ProjectID {
		return model.Ticket{}, fmt.Errorf("%w: %s is in another project", ErrCrossProject, blocker.Key)
	}

	// Rule 1: edge must already exist.
	var curStacked bool
	var curBasePRURL, curBaseRef, curLinkStatus string
	err = tx.QueryRow(ctx, `
		SELECT stacked, stack_base_pr_url, stack_base_ref, stack_link_status
		FROM ticket_dependencies
		WHERE ticket_id = $1 AND blocker_id = $2
		FOR UPDATE
	`, subject.ID, blocker.ID).Scan(&curStacked, &curBasePRURL, &curBaseRef, &curLinkStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, fmt.Errorf("%w: %s does not depend on %s; add the dependency first", ErrNotFound, subject.Key, blocker.Key)
	}
	if err != nil {
		return model.Ticket{}, err
	}

	var notices []StackedDepNotice
	if !stacked {
		if !curStacked {
			// Idempotent no-op.
			return getTicketBy(ctx, tx, "t.id = $1", subject.ID)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE ticket_dependencies
			SET stacked = false,
			    stack_base_pr_url = '',
			    stack_base_ref = '',
			    stack_link_status = '',
			    stack_link_error = '',
			    stack_link_attempts = 0,
			    stack_link_number = 0,
			    stack_link_method = '',
			    stack_created_by = NULL,
			    stack_created_at = NULL
			WHERE ticket_id = $1 AND blocker_id = $2
		`, subject.ID, blocker.ID); err != nil {
			return model.Ticket{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE tickets SET updated_at = now() WHERE id = $1`, subject.ID); err != nil {
			return model.Ticket{}, err
		}
		changes := map[string]any{
			"stacked_dependency": map[string]any{
				"blocker": blocker.Key,
				"from":    true,
				"to":      false,
			},
		}
		if err := recordTicketLinkChange(ctx, tx, linkChangeTarget{
			ID: subject.ID, ProjectID: subject.ProjectID, Key: subject.Key, PRURL: subject.PRURL,
		}, actorID, assumedRole, changes); err != nil {
			return model.Ticket{}, err
		}
		msg := fmt.Sprintf("Stacked dependency %s -> %s detached; hard depends_on blocking is restored.", subject.Key, blocker.Key)
		if curLinkStatus == StackLinkStatusLinked {
			msg += " Projects does not automatically run gh stack unstack on GitHub—unstack manually there if desired."
		}
		notices = append(notices, StackedDepNotice{
			ProjectID:    subject.ProjectID,
			DependentID:  subject.ID,
			DependentKey: subject.Key,
			BlockerKey:   blocker.Key,
			Content:      msg,
		})
		updated, err := getTicketBy(ctx, tx, "t.id = $1", subject.ID)
		if err != nil {
			return model.Ticket{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return model.Ticket{}, err
		}
		s.notifyTicketsChanged(updated.ID)
		s.postStackedDepNotices(ctx, notices)
		return updated, nil
	}

	// ── Enabling stacked = true ─────────────────────────────────────────────
	// Re-check cycle safety via recursive CTE (same as AddTicketDependency).
	var cycle bool
	if err := tx.QueryRow(ctx, `
		WITH RECURSIVE blockers(id) AS (
			SELECT blocker_id FROM ticket_dependencies WHERE ticket_id = $1
			UNION
			SELECT d.blocker_id
			FROM ticket_dependencies d
			JOIN blockers b ON d.ticket_id = b.id
		)
		SELECT EXISTS(SELECT 1 FROM blockers WHERE id = $2)
	`, blocker.ID, subject.ID).Scan(&cycle); err != nil {
		return model.Ticket{}, err
	}
	if cycle {
		return model.Ticket{}, fmt.Errorf("%w: %s already depends on %s", ErrRelationCycle, blocker.Key, subject.Key)
	}

	// Rule 2: neither ticket is closed.
	if subject.Status.SatisfiesDependency() {
		return model.Ticket{}, closedLinkError(subject)
	}
	if blocker.Status.SatisfiesDependency() {
		return model.Ticket{}, closedLinkError(blocker)
	}

	// Rule 3: project must have a repository configured (one repo_url per project).
	repoURL, projBaseBranch, err := getProjectRepoAndBaseTx(ctx, tx, subject.ProjectID)
	if err != nil {
		return model.Ticket{}, err
	}
	if strings.TrimSpace(repoURL) == "" {
		return model.Ticket{}, stackValidationErr("project has no repo_url configured")
	}

	// Rule 4: linearity — at most one outgoing stacked edge on subject and
	// at most one incoming stacked edge on blocker.
	var otherOutgoingKey string
	err = tx.QueryRow(ctx, `
		SELECT b.key
		FROM ticket_dependencies d
		JOIN tickets b ON b.id = d.blocker_id
		WHERE d.ticket_id = $1 AND d.stacked AND d.blocker_id <> $2
		LIMIT 1
	`, subject.ID, blocker.ID).Scan(&otherOutgoingKey)
	if err == nil {
		return model.Ticket{}, stackValidationErr("%s is already stacked on %s (no fan-in allowed)", subject.Key, otherOutgoingKey)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, err
	}

	var otherIncomingKey string
	err = tx.QueryRow(ctx, `
		SELECT t.key
		FROM ticket_dependencies d
		JOIN tickets t ON t.id = d.ticket_id
		WHERE d.blocker_id = $1 AND d.stacked AND d.ticket_id <> $2
		LIMIT 1
	`, blocker.ID, subject.ID).Scan(&otherIncomingKey)
	if err == nil {
		return model.Ticket{}, stackValidationErr("%s already has %s stacked on it (no forks allowed)", blocker.Key, otherIncomingKey)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, err
	}

	// Rule 6: trust — neither ticket may be foreign without swarm-eligible.
	subjectMeta, err := getTicketMetaTx(ctx, tx, subject.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	blockerMeta, err := getTicketMetaTx(ctx, tx, blocker.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	if subjectMeta.SourceTrust == model.TrustForeign && !slices.Contains(subjectMeta.Labels, labelSwarmEligible) {
		return model.Ticket{}, stackValidationErr("%s is a foreign ticket without %s", subject.Key, labelSwarmEligible)
	}
	if blockerMeta.SourceTrust == model.TrustForeign && !slices.Contains(blockerMeta.Labels, labelSwarmEligible) {
		return model.Ticket{}, stackValidationErr("%s is a foreign ticket without %s", blocker.Key, labelSwarmEligible)
	}

	// Rule 5: blocker state and probed PR.
	if blocker.Status != model.StatusInReview {
		return model.Ticket{}, stackValidationErr("blocker %s is %s, not in_review", blocker.Key, blocker.Status)
	}
	if slices.Contains(blockerMeta.Labels, labelChangesRequested) {
		return model.Ticket{}, stackValidationErr("blocker %s carries %s; wait for fixes to return to in_review", blocker.Key, labelChangesRequested)
	}
	blockerPRURL := model.CanonicalPRURL(blocker.PRURL)
	if blockerPRURL == "" {
		return model.Ticket{}, stackValidationErr("blocker %s has no pull request", blocker.Key)
	}
	blockerPR, hasBlockerPR, err := getPullRequestTx(ctx, tx, blockerPRURL)
	if err != nil {
		return model.Ticket{}, err
	}
	if !hasBlockerPR || blockerPR.TicketID != blocker.ID {
		return model.Ticket{}, stackValidationErr("blocker %s PR %s has not been probed yet", blocker.Key, blockerPRURL)
	}
	if blockerPR.Draft {
		return model.Ticket{}, stackValidationErr("blocker %s PR %s is a draft", blocker.Key, blockerPRURL)
	}
	if blockerPR.CrossRepo {
		return model.Ticket{}, stackValidationErr("blocker %s PR %s comes from another repository", blocker.Key, blockerPRURL)
	}
	if !strings.EqualFold(blockerPR.Author, agentPRAuthor) {
		return model.Ticket{}, stackValidationErr("blocker %s PR %s was opened by %q, not %s", blocker.Key, blockerPRURL, blockerPR.Author, agentPRAuthor)
	}
	wantBlockerRef := workspace.BranchFor(blocker.Key, "")
	if blockerPR.HeadRef != wantBlockerRef {
		return model.Ticket{}, stackValidationErr("blocker %s PR %s head branch is %q, not %q", blocker.Key, blockerPRURL, blockerPR.HeadRef, wantBlockerRef)
	}
	if blockerPR.Mergeable == model.MergeableConflicting {
		return model.Ticket{}, stackValidationErr("blocker %s PR %s is conflicting", blocker.Key, blockerPRURL)
	}
	// Blocker's direct base must match its declared parent stack base (when
	// itself stacked via ticket_dependencies) or the project's base branch,
	// unless it is already an upper layer of a native GitHub stack targeting
	// the project's base branch (checked below).
	var blockerParentBaseRef string
	err = tx.QueryRow(ctx, `
		SELECT stack_base_ref FROM ticket_dependencies WHERE ticket_id = $1 AND stacked
	`, blocker.ID).Scan(&blockerParentBaseRef)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, err
	}
	expectedBlockerBase := projBaseBranch
	if blockerParentBaseRef != "" {
		expectedBlockerBase = blockerParentBaseRef
	}
	isGHUpperLayer := blockerParentBaseRef == "" && blockerPR.IsStacked() && blockerPR.Stack.Position > 1 && blockerPR.BaseRef != ""
	if !isGHUpperLayer && blockerPR.BaseRef != expectedBlockerBase {
		return model.Ticket{}, stackValidationErr("blocker %s PR %s targets %q, expected %q", blocker.Key, blockerPRURL, blockerPR.BaseRef, expectedBlockerBase)
	}
	// If the blocker is already part of a native GitHub stack, that stack's
	// trunk (pull_requests.stack_base_ref) must match the project base branch.
	if blockerPR.IsStacked() && blockerPR.Stack.BaseRef != "" && blockerPR.Stack.BaseRef != projBaseBranch {
		return model.Ticket{}, stackValidationErr("blocker %s PR %s is in GitHub stack #%d targeting %q, not %q", blocker.Key, blockerPRURL, blockerPR.Stack.Number, blockerPR.Stack.BaseRef, projBaseBranch)
	}

	// Rule 8: dependent must not already have an open PR targeting proj.BaseBranch.
	if depPRURL := model.CanonicalPRURL(subject.PRURL); depPRURL != "" {
		depPR, hasDepPR, err := getPullRequestTx(ctx, tx, depPRURL)
		if err != nil {
			return model.Ticket{}, err
		}
		if hasDepPR && depPR.TicketID == subject.ID && (depPR.BaseRef == "" || depPR.BaseRef == projBaseBranch) {
			return model.Ticket{}, stackValidationErr("%s already has an open PR %s targeting %s; will not silently retarget", subject.Key, depPRURL, projBaseBranch)
		}
	}

	// Idempotent no-op if already stacked on this exact blocker PR and ref.
	if curStacked && curBasePRURL == blockerPRURL && curBaseRef == wantBlockerRef {
		return getTicketBy(ctx, tx, "t.id = $1", subject.ID)
	}

	// Rule 7: open chain cap MaxStackChainLength = 3. Count unique open
	// tickets across stacked edges plus any open pull_requests rows sharing a
	// stack_number with a chain member — never pull_requests.stack_size,
	// which counts merged layers too.
	fullChainIDs, err := collectStackedChainIDs(ctx, tx, subject.ID, blocker.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	members := make(map[string]bool, len(fullChainIDs))
	for _, id := range fullChainIDs {
		members[id] = true
	}
	stackRows, err := tx.Query(ctx, `
		SELECT DISTINCT pr.stack_number
		FROM pull_requests pr
		WHERE pr.ticket_id = ANY($1) AND pr.stack_number > 0
	`, fullChainIDs)
	if err != nil {
		return model.Ticket{}, err
	}
	var stackNumbers []int
	for stackRows.Next() {
		var n int
		if err := stackRows.Scan(&n); err != nil {
			stackRows.Close()
			return model.Ticket{}, err
		}
		stackNumbers = append(stackNumbers, n)
	}
	if err := stackRows.Err(); err != nil {
		stackRows.Close()
		return model.Ticket{}, err
	}
	stackRows.Close()
	for _, sn := range stackNumbers {
		openIDs, err := listStackOpenTicketIDsTx(ctx, tx, subject.ProjectID, sn)
		if err != nil {
			return model.Ticket{}, err
		}
		for _, id := range openIDs {
			members[id] = true
		}
	}
	if len(members) > MaxStackChainLength {
		return model.Ticket{}, stackValidationErr("open stack chain would have %d layers (max %d)", len(members), MaxStackChainLength)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE ticket_dependencies
		SET stacked = true,
		    stack_base_pr_url = $3,
		    stack_base_ref = $4,
		    stack_link_status = '',
		    stack_link_error = '',
		    stack_link_attempts = 0,
		    stack_link_number = 0,
		    stack_link_method = '',
		    stack_created_by = $5,
		    stack_created_at = now()
		WHERE ticket_id = $1 AND blocker_id = $2
	`, subject.ID, blocker.ID, blockerPRURL, wantBlockerRef, actorID); err != nil {
		if constraint, ok := isStackUniqueViolation(err); ok {
			return model.Ticket{}, stackValidationErr("stacked edge violates linearity (%s)", constraint)
		}
		return model.Ticket{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE tickets SET updated_at = now() WHERE id = $1`, subject.ID); err != nil {
		return model.Ticket{}, err
	}
	changes := map[string]any{
		"stacked_dependency": map[string]any{
			"blocker": blocker.Key,
			"from":    curStacked,
			"to":      true,
			"base":    wantBlockerRef,
			"pr_url":  blockerPRURL,
		},
	}
	if err := recordTicketLinkChange(ctx, tx, linkChangeTarget{
		ID: subject.ID, ProjectID: subject.ProjectID, Key: subject.Key, PRURL: subject.PRURL,
	}, actorID, assumedRole, changes); err != nil {
		return model.Ticket{}, err
	}
	updated, err := getTicketBy(ctx, tx, "t.id = $1", subject.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Ticket{}, err
	}
	s.notifyTicketsChanged(updated.ID)
	return updated, nil
}

// snapshotStackedRunTx fills a run's BaseBranch / StackBlockerKey /
// StackBlockerPRURL snapshot when its ticket has an outgoing stacked edge.
// If the dependent already has an open PR whose base_ref differs from the
// edge's stack_base_ref (e.g. retargeted to main after partial merge or
// manual unstack), the run uses that PR's base_ref instead of the stale ref.
func snapshotStackedRunTx(ctx context.Context, q querier, r *model.AgentRun) error {
	if r.TicketID == nil || *r.TicketID == "" {
		return nil
	}
	var blockerKey, basePRURL, baseRef, depPRBaseRef string
	err := q.QueryRow(ctx, `
		SELECT b.key, d.stack_base_pr_url, d.stack_base_ref,
		       COALESCE((SELECT pr.base_ref FROM pull_requests pr WHERE pr.ticket_id = t.id AND pr.pr_url = `+canonicalPRURLSQL("t.pr_url")+`), '')
		FROM ticket_dependencies d
		JOIN tickets t ON t.id = d.ticket_id
		JOIN tickets b ON b.id = d.blocker_id
		WHERE d.ticket_id = $1 AND d.stacked
	`, *r.TicketID).Scan(&blockerKey, &basePRURL, &baseRef, &depPRBaseRef)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if depPRBaseRef != "" && depPRBaseRef != baseRef {
		r.BaseBranch = depPRBaseRef
		r.StackBlockerKey = ""
		r.StackBlockerPRURL = ""
		return nil
	}
	r.BaseBranch = baseRef
	r.StackBlockerKey = blockerKey
	r.StackBlockerPRURL = basePRURL
	return nil
}

// ── Blocker lifecycle helpers ───────────────────────────────────────────────

type stackedDependentRow struct {
	ID          string
	ProjectID   string
	Key         string
	PRURL       string
	BasePRURL   string
	BaseRef     string
	LinkStatus  string
	ProjBaseRef string
}

func listStackedDependentsTx(ctx context.Context, q querier, blockerID string) ([]stackedDependentRow, error) {
	rows, err := q.Query(ctx, `
		SELECT t.id, t.project_id, t.key, t.pr_url, d.stack_base_pr_url, d.stack_base_ref, d.stack_link_status,
		       COALESCE(NULLIF(p.base_branch, ''), 'main')
		FROM ticket_dependencies d
		JOIN tickets t ON t.id = d.ticket_id
		JOIN projects p ON p.id = t.project_id
		WHERE d.blocker_id = $1 AND d.stacked
		ORDER BY t.key
	`, blockerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []stackedDependentRow
	for rows.Next() {
		var r stackedDependentRow
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.Key, &r.PRURL, &r.BasePRURL, &r.BaseRef, &r.LinkStatus, &r.ProjBaseRef); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func expectedBlockerBaseTx(ctx context.Context, q querier, blockerID string) (string, error) {
	var base string
	err := q.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(bd.stack_base_ref, ''), NULLIF(bp.base_branch, ''), 'main')
		FROM tickets b
		JOIN projects bp ON bp.id = b.project_id
		LEFT JOIN ticket_dependencies bd ON bd.ticket_id = b.id AND bd.stacked
		WHERE b.id = $1
	`, blockerID).Scan(&base)
	return base, err
}

func clearStackedEdgeTx(ctx context.Context, tx pgx.Tx, dependentID, blockerID string) error {
	_, err := tx.Exec(ctx, `
		UPDATE ticket_dependencies
		SET stacked = false,
		    stack_base_pr_url = '',
		    stack_base_ref = '',
		    stack_link_status = '',
		    stack_link_error = '',
		    stack_link_attempts = 0,
		    stack_link_number = 0,
		    stack_link_method = '',
		    stack_created_by = NULL,
		    stack_created_at = NULL
		WHERE ticket_id = $1 AND blocker_id = $2
	`, dependentID, blockerID)
	return err
}

func handleStackedBlockerTransitionTx(ctx context.Context, tx pgx.Tx, blocker model.Ticket, from, to model.TicketStatus, oldPRURL string, actorID *string, assumedRole string) ([]StackedDepNotice, []string, error) {
	deps, err := listStackedDependentsTx(ctx, tx, blocker.ID)
	if err != nil || len(deps) == 0 {
		return nil, nil, err
	}
	var notices []StackedDepNotice
	var touched []string
	switch {
	case to == model.StatusDone:
		for _, dep := range deps {
			if err := clearStackedEdgeTx(ctx, tx, dep.ID, blocker.ID); err != nil {
				return nil, nil, err
			}
			changes := map[string]any{
				"stacked_dependency": map[string]any{
					"blocker": blocker.Key,
					"from":    true,
					"to":      false,
					"reason":  "blocker_done",
				},
			}
			if err := recordTicketLinkChange(ctx, tx, linkChangeTarget{
				ID: dep.ID, ProjectID: dep.ProjectID, Key: dep.Key, PRURL: dep.PRURL,
			}, actorID, assumedRole, changes); err != nil {
				return nil, nil, err
			}
			var msg string
			if strings.TrimSpace(dep.PRURL) == "" {
				msg = fmt.Sprintf("Stacked blocker %s merged (done). Stacked edge cleared; future runs on %s will base on %s (not deleted origin/%s).", blocker.Key, dep.Key, dep.ProjBaseRef, dep.BaseRef)
			} else {
				msg = fmt.Sprintf("Stacked blocker %s merged (done). Stacked edge cleared; PR probe will confirm retarget/head on %s before delta review.", blocker.Key, dep.Key)
			}
			notices = append(notices, StackedDepNotice{
				ProjectID: dep.ProjectID, DependentID: dep.ID, DependentKey: dep.Key, BlockerKey: blocker.Key, Content: msg,
			})
			touched = append(touched, dep.ID)
		}
	case to == model.StatusWontFix:
		for _, dep := range deps {
			if err := clearStackedEdgeTx(ctx, tx, dep.ID, blocker.ID); err != nil {
				return nil, nil, err
			}
			changes := map[string]any{
				"stacked_dependency": map[string]any{
					"blocker": blocker.Key,
					"from":    true,
					"to":      false,
					"reason":  "blocker_wontfix",
				},
			}
			if err := recordTicketLinkChange(ctx, tx, linkChangeTarget{
				ID: dep.ID, ProjectID: dep.ProjectID, Key: dep.Key, PRURL: dep.PRURL,
			}, actorID, assumedRole, changes); err != nil {
				return nil, nil, err
			}
			msg := fmt.Sprintf("Stacked blocker %s closed as wontfix. Stacked edge detached and hard dependency satisfied; note that origin/%s may be unmerged/stale, so %s needs a manual/worker rebase onto %s before opening or merging a PR.", blocker.Key, dep.BaseRef, dep.Key, dep.ProjBaseRef)
			notices = append(notices, StackedDepNotice{
				ProjectID: dep.ProjectID, DependentID: dep.ID, DependentKey: dep.Key, BlockerKey: blocker.Key, Content: msg,
			})
			touched = append(touched, dep.ID)
		}
	default:
		prChanged := blocker.PRURL != "" && model.CanonicalPRURL(blocker.PRURL) != model.CanonicalPRURL(oldPRURL)
		for _, dep := range deps {
			if from == model.StatusInReview && to == model.StatusReady {
				msg := fmt.Sprintf("Stacked blocker %s moved from %s to %s. New stacked dispatches on %s are paused until %s returns to in_review without %s. In-flight runs continue.", blocker.Key, from, to, dep.Key, blocker.Key, labelChangesRequested)
				notices = append(notices, StackedDepNotice{
					ProjectID: dep.ProjectID, DependentID: dep.ID, DependentKey: dep.Key, BlockerKey: blocker.Key, Content: msg,
				})
				touched = append(touched, dep.ID)
			} else if from != to && (to == model.StatusBlocked || to == model.StatusTriage || to == model.StatusBacklog || (from == model.StatusInReview && to == model.StatusInProgress)) {
				msg := fmt.Sprintf("Stacked blocker %s moved from %s to %s. Dependent %s is re-blocked for new dispatches and forward transitions until %s returns to in_review with a valid PR (or is unstacked). In-flight runs continue.", blocker.Key, from, to, dep.Key, blocker.Key)
				notices = append(notices, StackedDepNotice{
					ProjectID: dep.ProjectID, DependentID: dep.ID, DependentKey: dep.Key, BlockerKey: blocker.Key, Content: msg,
				})
				touched = append(touched, dep.ID)
			} else if prChanged {
				msg := fmt.Sprintf("Stacked blocker %s PR changed from %s to %s. Dependent %s is re-blocked for new dispatches and forward transitions; re-stack with stack_dependency or unstack. In-flight runs continue.", blocker.Key, prOrNone(oldPRURL), prOrNone(blocker.PRURL), dep.Key)
				notices = append(notices, StackedDepNotice{
					ProjectID: dep.ProjectID, DependentID: dep.ID, DependentKey: dep.Key, BlockerKey: blocker.Key, Content: msg,
				})
				touched = append(touched, dep.ID)
			}
		}
	}
	return notices, touched, nil
}

func handleStackedBlockerUpdateTx(ctx context.Context, tx pgx.Tx, before, after model.Ticket) ([]StackedDepNotice, []string, error) {
	prChanged := model.CanonicalPRURL(before.PRURL) != model.CanonicalPRURL(after.PRURL)
	crAdded := !slices.Contains(before.Labels, labelChangesRequested) && slices.Contains(after.Labels, labelChangesRequested) && after.Status == model.StatusInReview
	if !prChanged && !crAdded {
		return nil, nil, nil
	}
	deps, err := listStackedDependentsTx(ctx, tx, after.ID)
	if err != nil || len(deps) == 0 {
		return nil, nil, err
	}
	var notices []StackedDepNotice
	var touched []string
	for _, dep := range deps {
		if prChanged {
			msg := fmt.Sprintf("Stacked blocker %s PR changed from %s to %s. Dependent %s is re-blocked for new dispatches and forward transitions; re-stack with stack_dependency or unstack. In-flight runs continue.", after.Key, prOrNone(before.PRURL), prOrNone(after.PRURL), dep.Key)
			notices = append(notices, StackedDepNotice{
				ProjectID: dep.ProjectID, DependentID: dep.ID, DependentKey: dep.Key, BlockerKey: after.Key, Content: msg,
			})
			touched = append(touched, dep.ID)
			continue
		}
		if crAdded {
			msg := fmt.Sprintf("Stacked blocker %s was marked %s. New stacked dispatches on %s are paused until %s returns to in_review without %s. In-flight runs continue.", after.Key, labelChangesRequested, dep.Key, after.Key, labelChangesRequested)
			notices = append(notices, StackedDepNotice{
				ProjectID: dep.ProjectID, DependentID: dep.ID, DependentKey: dep.Key, BlockerKey: after.Key, Content: msg,
			})
			touched = append(touched, dep.ID)
		}
	}
	return notices, touched, nil
}

func stackedBlockerPRNoticesTx(ctx context.Context, tx pgx.Tx, blockerID, blockerKey, prURL string, msgFn func(dep stackedDependentRow) string) ([]StackedDepNotice, []string, error) {
	deps, err := listStackedDependentsTx(ctx, tx, blockerID)
	if err != nil || len(deps) == 0 {
		return nil, nil, err
	}
	url := model.CanonicalPRURL(prURL)
	var notices []StackedDepNotice
	var touched []string
	for _, dep := range deps {
		if model.CanonicalPRURL(dep.BasePRURL) != url {
			continue
		}
		notices = append(notices, StackedDepNotice{
			ProjectID: dep.ProjectID, DependentID: dep.ID, DependentKey: dep.Key, BlockerKey: blockerKey, Content: msgFn(dep),
		})
		touched = append(touched, dep.ID)
	}
	return notices, touched, nil
}

func prOrNone(u string) string {
	u = strings.TrimSpace(u)
	if u == "" {
		return "(none)"
	}
	return u
}
