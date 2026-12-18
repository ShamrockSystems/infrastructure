package ci

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const statusSelect = `
	SELECT project_id, branch, repo, head_sha, head_at, state, why, unknown_reason, stuck_phase,
	       red_since, stuck_since, first_bad_sha, culprit_pr, culprit_ticket, last_green_sha,
	       last_green_at, last_finished_sha, fingerprints, last_event_seq, changed_at, updated_at,
	       webhook_missing_events
	FROM ci_status`

func scanStatus(row pgx.Row) (Status, error) {
	var st Status
	err := row.Scan(&st.projectID, &st.Branch, &st.Repo, &st.HeadSHA, &st.HeadAt, &st.State, &st.Why,
		&st.UnknownReason, &st.StuckPhase, &st.RedSince, &st.StuckSince, &st.FirstBadSHA, &st.CulpritPR,
		&st.CulpritTicket, &st.LastGreenSHA, &st.LastGreenAt, &st.LastFinishedSHA, &st.Fingerprints,
		&st.LastEventSeq, &st.ChangedAt, &st.UpdatedAt, &st.WebhookMissingEvents)
	if st.Fingerprints == nil {
		st.Fingerprints = []string{}
	}
	if st.WebhookMissingEvents == nil {
		st.WebhookMissingEvents = []string{}
	}
	return st, err
}

// lockStatus returns the project's base-branch row, creating it as
// `unknown` (no backfill) when absent, locked for the transaction.
func lockStatus(ctx context.Context, tx pgx.Tx, projectID, branch, repo string, now time.Time) (Status, error) {
	if _, err := tx.Exec(ctx, `
		INSERT INTO ci_status (project_id, branch, repo, state, unknown_reason, updated_at)
		VALUES ($1, $2, $3, 'unknown', $4, $5)
		ON CONFLICT DO NOTHING
	`, projectID, branch, repo, UnknownNoPush(branch), now); err != nil {
		return Status{}, err
	}
	st, err := scanStatus(tx.QueryRow(ctx, statusSelect+` WHERE project_id = $1 AND branch = $2 FOR UPDATE`, projectID, branch))
	if err != nil {
		return Status{}, err
	}
	if repo != "" {
		st.Repo = repo
	}
	return st, nil
}

func saveStatus(ctx context.Context, tx pgx.Tx, projectID string, st Status, seq int64) error {
	fps := st.Fingerprints
	if fps == nil {
		fps = []string{}
	}
	missing := st.WebhookMissingEvents
	if missing == nil {
		missing = []string{}
	}
	_, err := tx.Exec(ctx, `
		UPDATE ci_status SET repo = $3, head_sha = $4, head_at = $5, state = $6, why = $7,
			unknown_reason = $8, stuck_phase = $9, red_since = $10, stuck_since = $11,
			first_bad_sha = $12, culprit_pr = $13, culprit_ticket = $14, last_green_sha = $15,
			last_green_at = $16, last_finished_sha = $17, fingerprints = $18,
			last_event_seq = GREATEST(last_event_seq, $19), changed_at = $20, updated_at = $21,
			webhook_missing_events = $22
		WHERE project_id = $1 AND branch = $2
	`, projectID, st.Branch, st.Repo, st.HeadSHA, st.HeadAt, st.State, st.Why, st.UnknownReason,
		st.StuckPhase, st.RedSince, st.StuckSince, st.FirstBadSHA, st.CulpritPR, st.CulpritTicket,
		st.LastGreenSHA, st.LastGreenAt, st.LastFinishedSHA, fps, seq, st.ChangedAt, st.UpdatedAt, missing)
	return err
}

// Snapshot is a read of one project's base-branch CI state for surfaces
// such as the orchestrator brief (INFRA-136): the status row and its open
// failures (confirmed or not; callers show only confirmed ones as items).
type Snapshot struct {
	Status   Status
	Failures []Failure
}

// Load reads the project's CI state for branch without locking. ok is
// false when no row exists yet (no CI event seen since deploy: unknown).
func Load(ctx context.Context, pool *pgxpool.Pool, projectID, branch string) (Snapshot, bool, error) {
	st, err := scanStatus(pool.QueryRow(ctx, statusSelect+` WHERE project_id = $1 AND branch = $2`, projectID, branch))
	if errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, false, nil
	}
	if err != nil {
		return Snapshot{}, false, err
	}
	rows, err := pool.Query(ctx, `
		SELECT fingerprint, kind, name, conclusion, head_sha, first_bad_sha, details_url, first_seen_at, confirmed_at
		FROM ci_failures
		WHERE project_id = $1 AND branch = $2 AND cleared_at IS NULL
		ORDER BY fingerprint
	`, projectID, branch)
	if err != nil {
		return Snapshot{}, false, err
	}
	defer rows.Close()
	snap := Snapshot{Status: st}
	for rows.Next() {
		var f Failure
		if err := rows.Scan(&f.Fingerprint, &f.Kind, &f.Name, &f.Conclusion, &f.HeadSHA, &f.FirstBadSHA,
			&f.DetailsURL, &f.FirstSeenAt, &f.ConfirmedAt); err != nil {
			return Snapshot{}, false, err
		}
		snap.Failures = append(snap.Failures, f)
	}
	return snap, true, rows.Err()
}

// Reconciler runs the reducer's clock-driven work every ReconcileInterval:
// failure confirmation, the stuck rules, and pruning. Each row is handled
// in its own transaction under the events advisory lock and the row lock
// (SKIP LOCKED), so several replicas can run it at once: a change is
// emitted by whichever gets the row first, and the other sees no change.
// Notifier, when set, receives each canonical change after commit so the
// server can post minimal CI state notes to open ci-main ticket threads
// without tying Discord delivery into the reducer transaction.
type Reconciler struct {
	Pool     *pgxpool.Pool
	Reducer  *Reducer
	Notifier ChangeNotifier
}

// Run ticks until ctx ends. A disabled reducer (no app id) does nothing.
func (rc *Reconciler) Run(ctx context.Context) {
	if rc == nil || !rc.Reducer.Enabled() || rc.Pool == nil {
		return
	}
	t := time.NewTicker(rc.Reducer.cfg.ReconcileInterval)
	defer t.Stop()
	for {
		if _, err := rc.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("ci: reconcile tick failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick reconciles every active project's base-branch row once and prunes
// old history. It returns the number of ci.main.changed events emitted.
func (rc *Reconciler) Tick(ctx context.Context) (int, error) {
	rows, err := rc.Pool.Query(ctx, `
		SELECT s.project_id, s.branch
		FROM ci_status s JOIN projects p ON p.id = s.project_id
		WHERE p.archived_at IS NULL AND s.branch = p.base_branch
		ORDER BY s.project_id
	`)
	if err != nil {
		return 0, err
	}
	type key struct{ project, branch string }
	var keys []key
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.project, &k.branch); err != nil {
			rows.Close()
			return 0, err
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	emitted := 0
	var firstErr error
	for _, k := range keys {
		res, err := rc.reconcileOne(ctx, k.project, k.branch)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if res.Changed {
			emitted++
		}
	}
	if err := rc.Prune(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	return emitted, firstErr
}

func (rc *Reconciler) reconcileOne(ctx context.Context, projectID, branch string) (Result, error) {
	tx, err := rc.Pool.Begin(ctx)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	res, err := rc.Reducer.Reconcile(ctx, tx, projectID, branch)
	if err != nil {
		return Result{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Result{}, err
	}
	if res.Changed && res.Emitted != nil && rc.Notifier != nil {
		if data, ok := DecodeChangedData(*res.Emitted); ok {
			if err := rc.Notifier.CIChanged(ctx, projectID, data); err != nil {
				slog.Warn("ci: posting state notes failed", "project", projectID, "err", err)
			}
		}
	}
	return res, nil
}

// Prune drops history older than HistoryRetention: heads that are not the
// current, last green or last finished head (with their check runs), check
// runs of merge-queue candidates that never landed, and cleared failures.
func (rc *Reconciler) Prune(ctx context.Context) error {
	cutoff := rc.Reducer.Now().Add(-rc.Reducer.cfg.HistoryRetention)
	if _, err := rc.Pool.Exec(ctx, `
		DELETE FROM ci_heads h
		USING ci_status s
		WHERE s.project_id = h.project_id AND s.branch = h.branch
		  AND h.head_at < $1
		  AND h.head_sha NOT IN (s.head_sha, s.last_green_sha, s.last_finished_sha, s.first_bad_sha)
	`, cutoff); err != nil {
		return err
	}
	if _, err := rc.Pool.Exec(ctx, `
		DELETE FROM ci_check_runs r
		WHERE r.updated_at < $1
		  AND NOT EXISTS (
		    SELECT 1 FROM ci_heads h
		    WHERE h.project_id = r.project_id AND h.branch = r.branch AND h.head_sha = r.head_sha)
	`, cutoff); err != nil {
		return err
	}
	_, err := rc.Pool.Exec(ctx, `DELETE FROM ci_failures WHERE cleared_at IS NOT NULL AND cleared_at < $1`, cutoff)
	return err
}
