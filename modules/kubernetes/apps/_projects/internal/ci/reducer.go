package ci

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

// Defaults (operator decisions 2026-12-18, after measuring main's builds:
// eval/build done within 1 minute and effects within 6 minutes of the
// push on all 48 main heads in the event log).
const (
	DefaultFailureConfirm    = 10 * time.Minute
	DefaultNoChecksAfter     = 15 * time.Minute
	DefaultBuildStuckAfter   = 30 * time.Minute
	DefaultEffectsStuckAfter = time.Hour
	DefaultReconcileInterval = 60 * time.Second
	DefaultHistoryRetention  = 7 * 24 * time.Hour
	// DefaultMaxRunsPerHead bounds the rows one head can hold: nixbot
	// posts at most 47 failing attributes plus ~20 effects, so 300 only
	// stops a runaway or hostile flood.
	DefaultMaxRunsPerHead = 300
)

// maxFieldRunes clips names and URLs taken from webhook data.
const maxFieldRunes = 512

// Config is the reducer's configuration (internal/config, projects.nix).
// AppID 0 disables CI derivation: no check event can match.
type Config struct {
	AppID             int64
	FailureConfirm    time.Duration
	NoChecksAfter     time.Duration
	BuildStuckAfter   time.Duration
	EffectsStuckAfter time.Duration
	ReconcileInterval time.Duration
	HistoryRetention  time.Duration
	MaxRunsPerHead    int
}

func (c Config) withDefaults() Config {
	if c.FailureConfirm <= 0 {
		c.FailureConfirm = DefaultFailureConfirm
	}
	if c.NoChecksAfter <= 0 {
		c.NoChecksAfter = DefaultNoChecksAfter
	}
	if c.BuildStuckAfter <= 0 {
		c.BuildStuckAfter = DefaultBuildStuckAfter
	}
	if c.EffectsStuckAfter <= 0 {
		c.EffectsStuckAfter = DefaultEffectsStuckAfter
	}
	if c.ReconcileInterval <= 0 {
		c.ReconcileInterval = DefaultReconcileInterval
	}
	if c.HistoryRetention <= 0 {
		c.HistoryRetention = DefaultHistoryRetention
	}
	if c.MaxRunsPerHead <= 0 {
		c.MaxRunsPerHead = DefaultMaxRunsPerHead
	}
	return c
}

func (c Config) thresholds() Thresholds {
	return Thresholds{
		FailureConfirm:    c.FailureConfirm,
		NoChecksAfter:     c.NoChecksAfter,
		BuildStuckAfter:   c.BuildStuckAfter,
		EffectsStuckAfter: c.EffectsStuckAfter,
	}
}

// Reducer applies push/check events and clock ticks to ci_* rows.
type Reducer struct {
	cfg Config
	// Now is the clock (tests inject one).
	Now func() time.Time
}

// New returns a reducer with defaults filled in.
func New(cfg Config) *Reducer {
	return &Reducer{cfg: cfg.withDefaults(), Now: func() time.Time { return time.Now().UTC() }}
}

// Config returns the effective configuration.
func (r *Reducer) Config() Config { return r.cfg }

// Enabled reports whether a CI app id is configured.
func (r *Reducer) Enabled() bool { return r != nil && r.cfg.AppID > 0 }

// Handles reports whether events of type typ feed the reducer.
func Handles(typ string) bool {
	switch typ {
	case events.TypeGithubPush,
		events.TypeGithubCheckRunCreated, events.TypeGithubCheckRunCompleted,
		events.TypeGithubCheckSuiteRequested, events.TypeGithubCheckSuiteCompleted:
		return true
	}
	return false
}

// EventInput is one recorded github.* event for the reducer.
type EventInput struct {
	Project model.Project
	// Repo is owner/repo as GitHub names it (fingerprints and subject).
	Repo string
	// Event is the recorded event (seq and time filled in).
	Event events.Event
	// Data is the typed normalized payload (events.PushData or
	// events.CheckData).
	Data any
}

// Result says what ApplyEvent did.
type Result struct {
	Ignored string        // why the event did not apply, or ""
	Changed bool          // ci.main.changed emitted
	Emitted *events.Event // the derived event
}

// ApplyEvent applies one recorded github.* event inside tx, the
// transaction that inserted it. The caller has already deduped the
// delivery GUID, so a replay never gets here. The events advisory lock is
// held (events.Emit took it), and this then locks the ci_status row.
func (r *Reducer) ApplyEvent(ctx context.Context, tx pgx.Tx, in EventInput) (Result, error) {
	if !r.Enabled() {
		return Result{Ignored: "ci app id not configured"}, nil
	}
	branch := strings.TrimSpace(in.Project.BaseBranch)
	if branch == "" {
		branch = "main"
	}
	now := r.Now()
	reconciled := false

	switch d := in.Data.(type) {
	case events.PushData:
		reconciled = d.Reconciled
		if strings.TrimPrefix(d.Ref, "refs/heads/") != branch || !strings.HasPrefix(d.Ref, "refs/heads/") {
			return Result{Ignored: "push to another ref"}, nil
		}
		sha := strings.TrimSpace(d.After)
		if sha == "" || strings.Trim(sha, "0") == "" {
			return Result{Ignored: "branch deletion"}, nil
		}
		st, err := lockStatus(ctx, tx, in.Project.ID, branch, in.Repo, now)
		if err != nil {
			return Result{}, err
		}
		moved, err := r.recordPush(ctx, tx, &st, sha, in.Event, reconciled, now)
		if err != nil {
			return Result{}, err
		}
		if !moved {
			// An older or repeated head: history only.
			if err := r.refreshHistory(ctx, tx, &st, sha); err != nil {
				return Result{}, err
			}
		}
		return r.finish(ctx, tx, in.Project.ID, st, in.Event.Seq, reconciled, "push")

	case events.CheckData:
		reconciled = d.Reconciled
		if d.AppID != r.cfg.AppID {
			return Result{Ignored: "not the CI app"}, nil
		}
		sha := strings.TrimSpace(d.HeadSHA)
		if sha == "" {
			return Result{Ignored: "no head sha"}, nil
		}
		if conclusionCancelled(d.Conclusion) {
			return Result{Ignored: "cancelled"}, nil
		}
		hb := strings.TrimSpace(d.HeadBranch)
		onBase := hb == branch || strings.HasPrefix(hb, "gh-readonly-queue/"+branch+"/")
		if !onBase {
			known, err := knownHead(ctx, tx, in.Project.ID, branch, sha)
			if err != nil {
				return Result{}, err
			}
			if !known {
				return Result{Ignored: "not the base branch"}, nil
			}
		}
		st, err := lockStatus(ctx, tx, in.Project.ID, branch, in.Repo, now)
		if err != nil {
			return Result{}, err
		}
		run := runFromCheck(in.Event, d, now)
		if run.Kind == KindUnknown {
			slog.Warn("ci: unrecognized Shamrock CI check name recorded (never treated as green)",
				"project", in.Project.Slug, "branch", branch, "name", run.Name, "head", short(sha))
		}
		if err := r.upsertRun(ctx, tx, in.Project.ID, branch, sha, d.AppID, run); err != nil {
			return Result{}, err
		}
		if sha != st.HeadSHA {
			if err := r.refreshHistory(ctx, tx, &st, sha); err != nil {
				return Result{}, err
			}
			if err := saveStatus(ctx, tx, in.Project.ID, st, in.Event.Seq); err != nil {
				return Result{}, err
			}
			return Result{Ignored: "not the current head (history only)"}, nil
		}
		trigger := "check_run"
		if run.Source == "suite" {
			trigger = "check_suite"
		}
		return r.finish(ctx, tx, in.Project.ID, st, in.Event.Seq, reconciled, trigger)
	}
	return Result{Ignored: "not a CI event"}, nil
}

// Reconcile re-derives one project's base-branch row with only the clock
// changing (the ticker's work), inside tx. It takes the events advisory lock
// first and then the row lock with SKIP LOCKED: a row another replica or a
// webhook is updating is left to the next tick.
func (r *Reducer) Reconcile(ctx context.Context, tx pgx.Tx, projectID, branch string) (Result, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, events.AdvisoryLockID); err != nil {
		return Result{}, err
	}
	st, err := scanStatus(tx.QueryRow(ctx, statusSelect+` WHERE project_id = $1 AND branch = $2 FOR UPDATE SKIP LOCKED`, projectID, branch))
	if errors.Is(err, pgx.ErrNoRows) {
		return Result{Ignored: "locked or absent"}, nil
	}
	if err != nil {
		return Result{}, err
	}
	return r.finish(ctx, tx, projectID, st, 0, false, "tick")
}

// finish evaluates the current head, writes the failure rows and status,
// and emits ci.main.changed when the canonical state or fingerprint set
// changed.
func (r *Reducer) finish(ctx context.Context, tx pgx.Tx, projectID string, st Status, seq int64, reconciled bool, trigger string) (Result, error) {
	now := r.Now()
	var ev Evaluation
	if st.HeadSHA != "" {
		runs, err := loadRuns(ctx, tx, projectID, st.Branch, st.HeadSHA)
		if err != nil {
			return Result{}, err
		}
		ev = Evaluate(runs)
	}
	open, err := loadOpenFailures(ctx, tx, projectID, st.Branch)
	if err != nil {
		return Result{}, err
	}
	d := Decide(st, ev, open, now, r.cfg.thresholds())
	next := d.Status
	if err := writeFailures(ctx, tx, projectID, st.Branch, d, now); err != nil {
		return Result{}, err
	}
	if next.FirstBadSHA != "" && next.CulpritPR == 0 {
		pr, key, err := culprit(ctx, tx, projectID, next.FirstBadSHA)
		if err != nil {
			return Result{}, err
		}
		next.CulpritPR, next.CulpritTicket = pr, key
	}
	if err := saveStatus(ctx, tx, projectID, next, seq); err != nil {
		return Result{}, err
	}
	if !d.Changed {
		return Result{}, nil
	}
	uncovered, err := countUncovered(ctx, tx, projectID, next.Fingerprints, now)
	if err != nil {
		return Result{}, err
	}
	out, err := events.Emit(ctx, tx, events.Event{
		Type:      events.TypeCIMainChanged,
		Source:    events.SourceProjects,
		ProjectID: projectID,
		Subject:   next.Repo,
		TrustTier: model.TrustInternal,
		Data:      changedData(d.Previous, next, uncovered, reconciled, trigger),
	})
	if err != nil {
		return Result{}, err
	}
	slog.Info("ci: state changed", "project", projectID, "branch", next.Branch,
		"from", d.Previous.State, "to", next.State, "head", short(next.HeadSHA),
		"fingerprints", len(next.Fingerprints), "trigger", trigger, "reconciled", reconciled)
	return Result{Changed: true, Emitted: &out}, nil
}

func changedData(prev, next Status, uncovered int, reconciled bool, trigger string) events.CIMainChangedData {
	added, removed := diffStrings(prev.Fingerprints, next.Fingerprints)
	fps := append([]string{}, next.Fingerprints...)
	return events.CIMainChangedData{
		Repo:            next.Repo,
		Branch:          next.Branch,
		From:            prev.State,
		To:              next.State,
		State:           next.State,
		Why:             next.Why,
		UnknownReason:   next.UnknownReason,
		HeadSHA:         next.HeadSHA,
		StuckPhase:      next.StuckPhase,
		RedSince:        next.RedSince,
		StuckSince:      next.StuckSince,
		LastGreenSHA:    next.LastGreenSHA,
		LastFinishedSHA: next.LastFinishedSHA,
		FirstBadSHA:     next.FirstBadSHA,
		Uncovered:       uncovered,
		CulpritPR:       next.CulpritPR,
		CulpritTicket:   next.CulpritTicket,
		Fingerprints:    fps,
		Added:           added,
		Removed:         removed,
		Trigger:         trigger,
		Reconciled:      reconciled,
		RedEnded:        next.State == StateGreen && prev.RedSince != nil,
	}
}

// countUncovered counts the fingerprints without an open or recent-wontfix
// ci-main ticket covering them, using the same model.CoversAt semantics as
// store.FingerprintCoverage. It runs inside the reducer's transaction so the
// derived event and the coverage it reports agree with the state change.
func countUncovered(ctx context.Context, tx pgx.Tx, projectID string, fps []string, now time.Time) (int, error) {
	if len(fps) == 0 {
		return 0, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT body_md, status, closed_at, updated_at, created_at
		FROM tickets
		WHERE project_id = $1
		  AND labels @> '["ci-main"]'::jsonb
		  AND status <> 'done'
		ORDER BY CASE WHEN status = 'wontfix' THEN 1 ELSE 0 END, created_at, key
	`, projectID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	covered := map[string]bool{}
	for rows.Next() {
		var body string
		var status model.TicketStatus
		var closedAt *time.Time
		var updatedAt, createdAt time.Time
		if err := rows.Scan(&body, &status, &closedAt, &updatedAt, &createdAt); err != nil {
			return 0, err
		}
		for _, fp := range model.ExtractCIFingerprints(body) {
			if covered[fp.Raw] {
				continue
			}
			cov := model.FingerprintCoverage{
				Fingerprint: fp.Raw,
				Status:      status,
				ClosedAt:    closedAt,
				UpdatedAt:   updatedAt,
				CreatedAt:   createdAt,
			}
			if cov.CoversAt(now, model.DefaultCIFingerprintWontfixWindow) {
				covered[fp.Raw] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, fp := range fps {
		if !covered[fp] {
			n++
		}
	}
	return n, nil
}

func diffStrings(a, b []string) (added, removed []string) {
	in := func(list []string, s string) bool {
		for _, v := range list {
			if v == s {
				return true
			}
		}
		return false
	}
	for _, s := range b {
		if !in(a, s) {
			added = append(added, s)
		}
	}
	for _, s := range a {
		if !in(b, s) {
			removed = append(removed, s)
		}
	}
	return added, removed
}

// recordPush records sha as pushed to the branch and decides whether it is
// the new current head. A sha already seen never moves the head (a
// redelivery or an out-of-order duplicate). A recovered (reconciled) push
// for an unseen sha moves the head only if it is not older than the
// current head by its check evidence: a sha whose earliest check run
// started before the current head was pushed is an older commit whose push
// delivery failed, not the newer one.
func (r *Reducer) recordPush(ctx context.Context, tx pgx.Tx, st *Status, sha string, ev events.Event, reconciled bool, now time.Time) (bool, error) {
	tag, err := tx.Exec(ctx, `
		INSERT INTO ci_heads (project_id, branch, head_sha, head_at, event_seq, reconciled)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT DO NOTHING
	`, st.projectID, st.Branch, sha, now, ev.Seq, reconciled)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 || sha == st.HeadSHA {
		return false, nil
	}
	if reconciled && st.HeadSHA != "" && st.HeadAt != nil {
		var earliest *time.Time
		if err := tx.QueryRow(ctx, `
			SELECT min(COALESCE(started_at, observed_at)) FROM ci_check_runs
			WHERE project_id = $1 AND branch = $2 AND head_sha = $3
		`, st.projectID, st.Branch, sha).Scan(&earliest); err != nil {
			return false, err
		}
		if earliest != nil && earliest.Before(*st.HeadAt) {
			slog.Info("ci: recovered push is older than the current head; history only",
				"branch", st.Branch, "sha", short(sha), "head", short(st.HeadSHA))
			return false, nil
		}
	}
	at := now
	st.HeadSHA, st.HeadAt = sha, &at
	return true, nil
}

// refreshHistory updates last_finished_sha / last_green_sha from a head
// that is not the current one, when it is newer than the recorded ones (by
// push time). It never changes the canonical state.
func (r *Reducer) refreshHistory(ctx context.Context, tx pgx.Tx, st *Status, sha string) error {
	var headAt time.Time
	err := tx.QueryRow(ctx, `SELECT head_at FROM ci_heads WHERE project_id = $1 AND branch = $2 AND head_sha = $3`,
		st.projectID, st.Branch, sha).Scan(&headAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // a merge-queue candidate not (yet) on the branch
	}
	if err != nil {
		return err
	}
	runs, err := loadRuns(ctx, tx, st.projectID, st.Branch, sha)
	if err != nil {
		return err
	}
	ev := Evaluate(runs)
	newer := func(cur string) (bool, error) {
		if cur == "" {
			return true, nil
		}
		if cur == sha {
			return false, nil
		}
		var curAt time.Time
		err := tx.QueryRow(ctx, `SELECT head_at FROM ci_heads WHERE project_id = $1 AND branch = $2 AND head_sha = $3`,
			st.projectID, st.Branch, cur).Scan(&curAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		return headAt.After(curAt), nil
	}
	if ev.BuildDone {
		ok, err := newer(st.LastFinishedSHA)
		if err != nil {
			return err
		}
		if ok {
			st.LastFinishedSHA = sha
		}
	}
	if ev.BuildGreen && ev.EffectsGreen && len(ev.Items) == 0 {
		ok, err := newer(st.LastGreenSHA)
		if err != nil {
			return err
		}
		if ok {
			t := r.Now()
			st.LastGreenSHA, st.LastGreenAt = sha, &t
		}
	}
	return nil
}

func runFromCheck(ev events.Event, d events.CheckData, now time.Time) Run {
	run := Run{
		Source:      "run",
		Name:        clip(strings.TrimSpace(d.Name)),
		Status:      strings.ToLower(strings.TrimSpace(d.Status)),
		Conclusion:  strings.ToLower(strings.TrimSpace(d.Conclusion)),
		StartedAt:   parseTime(d.StartedAt),
		CompletedAt: parseTime(d.CompletedAt),
		DetailsURL:  clip(strings.TrimSpace(d.DetailsURL)),
		EventSeq:    ev.Seq,
		ObservedAt:  now,
	}
	switch ev.Type {
	case events.TypeGithubCheckSuiteRequested, events.TypeGithubCheckSuiteCompleted:
		run.Source = "suite"
		run.Kind = KindSuite
		if run.Name == "" {
			run.Name = "Shamrock CI"
		}
	default:
		run.Kind = ClassifyCheckRun(run.Name)
	}
	if run.Status == "" {
		if run.Conclusion != "" || ev.Type == events.TypeGithubCheckRunCompleted || ev.Type == events.TypeGithubCheckSuiteCompleted {
			run.Status = "completed"
		} else {
			run.Status = "queued"
		}
	}
	return run
}

func parseTime(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}

func clip(s string) string {
	rs := []rune(s)
	if len(rs) > maxFieldRunes {
		return string(rs[:maxFieldRunes])
	}
	return s
}

func statusRank(s string) int {
	switch s {
	case "completed":
		return 2
	case "in_progress":
		return 1
	}
	return 0
}

// supersedes reports whether incoming is a newer state of the same check
// than stored, so out-of-order and redelivered events never roll a check
// back: a later started_at is a rerun and wins; otherwise completed beats
// in_progress beats queued; between two completions the later completed_at
// wins, then the later event.
func supersedes(in, old Run) bool {
	if in.StartedAt != nil && old.StartedAt != nil && !in.StartedAt.Equal(*old.StartedAt) {
		return in.StartedAt.After(*old.StartedAt)
	}
	ri, ro := statusRank(in.Status), statusRank(old.Status)
	if ri != ro {
		return ri > ro
	}
	if ri == 2 && in.CompletedAt != nil && old.CompletedAt != nil && !in.CompletedAt.Equal(*old.CompletedAt) {
		return in.CompletedAt.After(*old.CompletedAt)
	}
	return in.EventSeq >= old.EventSeq
}

func (r *Reducer) upsertRun(ctx context.Context, tx pgx.Tx, projectID, branch, sha string, appID int64, run Run) error {
	var old Run
	err := tx.QueryRow(ctx, `
		SELECT status, conclusion, started_at, completed_at, event_seq
		FROM ci_check_runs
		WHERE project_id = $1 AND branch = $2 AND head_sha = $3 AND app_id = $4 AND source = $5 AND name = $6
		FOR UPDATE
	`, projectID, branch, sha, appID, run.Source, run.Name).Scan(&old.Status, &old.Conclusion, &old.StartedAt, &old.CompletedAt, &old.EventSeq)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		var n int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM ci_check_runs WHERE project_id = $1 AND branch = $2 AND head_sha = $3
		`, projectID, branch, sha).Scan(&n); err != nil {
			return err
		}
		if n >= r.cfg.MaxRunsPerHead {
			slog.Warn("ci: per-head check run cap reached; run not recorded",
				"branch", branch, "head", short(sha), "cap", r.cfg.MaxRunsPerHead, "name", run.Name)
			return nil
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO ci_check_runs (project_id, branch, head_sha, app_id, source, name, kind,
				status, conclusion, started_at, completed_at, details_url, event_seq, observed_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14)
		`, projectID, branch, sha, appID, run.Source, run.Name, string(run.Kind),
			run.Status, run.Conclusion, run.StartedAt, run.CompletedAt, run.DetailsURL, run.EventSeq, run.ObservedAt)
		return err
	case err != nil:
		return err
	}
	if !supersedes(run, old) {
		return nil
	}
	_, err = tx.Exec(ctx, `
		UPDATE ci_check_runs SET kind = $7, status = $8, conclusion = $9, started_at = $10,
			completed_at = $11, details_url = CASE WHEN $12 = '' THEN details_url ELSE $12 END,
			event_seq = $13, observed_at = $14, updated_at = $14
		WHERE project_id = $1 AND branch = $2 AND head_sha = $3 AND app_id = $4 AND source = $5 AND name = $6
	`, projectID, branch, sha, appID, run.Source, run.Name, string(run.Kind),
		run.Status, run.Conclusion, run.StartedAt, run.CompletedAt, run.DetailsURL, run.EventSeq, run.ObservedAt)
	return err
}

func knownHead(ctx context.Context, tx pgx.Tx, projectID, branch, sha string) (bool, error) {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM ci_heads WHERE project_id = $1 AND branch = $2 AND head_sha = $3`,
		projectID, branch, sha).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func loadRuns(ctx context.Context, q pgx.Tx, projectID, branch, sha string) ([]Run, error) {
	rows, err := q.Query(ctx, `
		SELECT source, name, kind, status, conclusion, started_at, completed_at, details_url, event_seq, observed_at
		FROM ci_check_runs
		WHERE project_id = $1 AND branch = $2 AND head_sha = $3
		ORDER BY source, name
	`, projectID, branch, sha)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		var kind string
		if err := rows.Scan(&r.Source, &r.Name, &kind, &r.Status, &r.Conclusion, &r.StartedAt, &r.CompletedAt,
			&r.DetailsURL, &r.EventSeq, &r.ObservedAt); err != nil {
			return nil, err
		}
		r.Kind = CheckKind(kind)
		out = append(out, r)
	}
	return out, rows.Err()
}

func loadOpenFailures(ctx context.Context, tx pgx.Tx, projectID, branch string) ([]Failure, error) {
	rows, err := tx.Query(ctx, `
		SELECT fingerprint, kind, name, conclusion, head_sha, first_bad_sha, details_url, first_seen_at, confirmed_at
		FROM ci_failures
		WHERE project_id = $1 AND branch = $2 AND cleared_at IS NULL
		ORDER BY fingerprint
		FOR UPDATE
	`, projectID, branch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Failure
	for rows.Next() {
		var f Failure
		if err := rows.Scan(&f.Fingerprint, &f.Kind, &f.Name, &f.Conclusion, &f.HeadSHA, &f.FirstBadSHA,
			&f.DetailsURL, &f.FirstSeenAt, &f.ConfirmedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func writeFailures(ctx context.Context, tx pgx.Tx, projectID, branch string, d Decision, now time.Time) error {
	for _, fp := range d.Cleared {
		if _, err := tx.Exec(ctx, `
			UPDATE ci_failures SET cleared_at = $4, updated_at = $4
			WHERE project_id = $1 AND branch = $2 AND fingerprint = $3 AND cleared_at IS NULL
		`, projectID, branch, fp, now); err != nil {
			return err
		}
	}
	for _, f := range d.Open {
		if _, err := tx.Exec(ctx, `
			INSERT INTO ci_failures (project_id, branch, fingerprint, kind, name, conclusion, head_sha,
				first_bad_sha, details_url, first_seen_at, confirmed_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT (project_id, branch, fingerprint) WHERE cleared_at IS NULL DO UPDATE SET
				conclusion = EXCLUDED.conclusion, head_sha = EXCLUDED.head_sha,
				details_url = EXCLUDED.details_url,
				confirmed_at = COALESCE(ci_failures.confirmed_at, EXCLUDED.confirmed_at),
				updated_at = EXCLUDED.updated_at
		`, projectID, branch, f.Fingerprint, f.Kind, f.Name, f.Conclusion, f.HeadSHA,
			f.FirstBadSHA, f.DetailsURL, f.FirstSeenAt, f.ConfirmedAt, now); err != nil {
			return err
		}
	}
	return nil
}

// culprit maps the first bad sha to the merged PR whose merge commit it is
// (github.pull_request.closed carries merge_commit_sha since INFRA-133) and
// that PR's ticket. Best effort: no match leaves both empty.
func culprit(ctx context.Context, tx pgx.Tx, projectID, sha string) (int, string, error) {
	var number int
	var key string
	err := tx.QueryRow(ctx, `
		SELECT COALESCE((e.data->>'number')::int, 0), COALESCE(t.key, '')
		FROM events e LEFT JOIN tickets t ON t.id = e.ticket_id
		WHERE e.project_id = $1 AND e.type = $2
		  AND (e.data->>'merged')::boolean IS TRUE
		  AND (e.data->>'merge_commit_sha' = $3 OR e.data->>'merge_sha' = $3)
		ORDER BY e.seq DESC
		LIMIT 1
	`, projectID, events.TypeGithubPullRequestClosed, sha).Scan(&number, &key)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("ci: culprit lookup: %w", err)
	}
	return number, key, nil
}
