package ci

// The CI reducer against a real PostgreSQL when PROJECTS_TEST_DATABASE_URL is
// set (INFRA-134). Each test builds its own throwaway database when it may
// (CREATE DATABASE), like the other *_db_test.go suites. The fixtures are
// the event shapes recorded from the live webhook (2026-12-18): nixbot's
// check runs, merge-queue head branches and main pushes. Nothing here, or
// in the package, calls GitHub: the reducer has no HTTP client at all.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

const (
	testAppID = int64(6092523)
	testRepo  = "ShamrockSystems/infrastructure"
	attrFoo   = "nixbot/nix-build github:ShamrockSystems/infrastructure#checks.x86_64-linux.foo"
	attrBar   = "nixbot/nix-build github:ShamrockSystems/infrastructure#checks.x86_64-linux.bar"
	effGreen  = "nixbot/effect github:ShamrockSystems/infrastructure#default.deploy-greennet"
	effRender = "nixbot/effect github:ShamrockSystems/infrastructure#default.k8s-render-hellebore"
)

func ownCITestDatabase(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	shared, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("projects_test_ci_%d", time.Now().UnixNano())
	var pool *pgxpool.Pool
	if _, err := shared.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Logf("sharing the test database (CREATE DATABASE: %v)", err)
		t.Cleanup(shared.Close)
		pool = shared
	} else {
		cfg, err := pgxpool.ParseConfig(url)
		if err != nil {
			t.Fatal(err)
		}
		cfg.ConnConfig.Database = name
		pool, err = pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			pool.Close()
			_, _ = shared.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name)
			shared.Close()
		})
	}
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool, ctx
}

// harness drives the reducer the way the webhook does: one transaction per
// delivery (store.EmitEventOnceWith), deduped on the delivery GUID.
type harness struct {
	t       *testing.T
	ctx     context.Context
	pool    *pgxpool.Pool
	st      *store.Store
	proj    model.Project
	r       *Reducer
	now     time.Time
	nextID  int
	guidSeq int
}

func newHarness(t *testing.T) *harness {
	pool, ctx := ownCITestDatabase(t)
	st := store.New(pool)
	slug := fmt.Sprintf("ci%d", time.Now().UnixNano()%1_000_000_000)
	proj, err := st.CreateProject(ctx, slug, "CI"+strings.ToUpper(slug[len(slug)-3:]), "CI test", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repoURL := "https://github.com/" + testRepo + ".git"
	if proj, err = st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repoURL}); err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, ctx: ctx, pool: pool, st: st, proj: proj,
		now: time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)}
	h.r = h.reducer()
	return h
}

func (h *harness) reducer() *Reducer {
	r := New(Config{AppID: testAppID})
	r.Now = func() time.Time { return h.now }
	return r
}

func (h *harness) advance(d time.Duration) { h.now = h.now.Add(d) }

func (h *harness) ts(offset time.Duration) string {
	return h.now.Add(offset).Format(time.RFC3339)
}

// deliver records one github.* event under guid (a fresh one when empty)
// and applies the reducer in the same transaction.
func (h *harness) deliver(typ, guid string, data any) (Result, bool) {
	h.t.Helper()
	if guid == "" {
		h.guidSeq++
		guid = fmt.Sprintf("guid-%d-%d", time.Now().UnixNano(), h.guidSeq)
	}
	var res Result
	_, inserted, err := h.st.EmitEventOnceWith(h.ctx, events.Event{
		Type: typ, Source: events.SourceGitHub, ProjectID: h.proj.ID, Subject: testRepo,
		TrustTier: model.TrustInternal, Data: data, DedupeKey: guid,
	}, func(ctx context.Context, tx pgx.Tx, ev events.Event) error {
		var err error
		res, err = h.r.ApplyEvent(ctx, tx, EventInput{Project: h.proj, Repo: testRepo, Event: ev, Data: data})
		return err
	})
	if err != nil {
		h.t.Fatalf("deliver %s: %v", typ, err)
	}
	return res, inserted
}

func (h *harness) push(sha string) Result {
	h.t.Helper()
	res, _ := h.deliver(events.TypeGithubPush, "", events.PushData{Ref: "refs/heads/main", After: sha})
	return res
}

func (h *harness) created(sha, branch, name, status string) Result {
	h.t.Helper()
	res, _ := h.deliver(events.TypeGithubCheckRunCreated, "", events.CheckData{
		Name: name, HeadSHA: sha, HeadBranch: branch, AppID: testAppID, Status: status,
		StartedAt: h.ts(0), DetailsURL: "https://nixbot.shamrock.systems/builds/1",
	})
	return res
}

// completed reports a run completed with conclusion; started is its start
// relative to now (a rerun starts later than the run it replaces).
func (h *harness) completed(sha, branch, name, conclusion string, started time.Duration) Result {
	h.t.Helper()
	res, _ := h.deliver(events.TypeGithubCheckRunCompleted, "", events.CheckData{
		Name: name, HeadSHA: sha, HeadBranch: branch, AppID: testAppID, Status: "completed",
		Conclusion: conclusion, StartedAt: h.ts(started), CompletedAt: h.ts(0),
		DetailsURL: "https://nixbot.shamrock.systems/builds/1",
	})
	return res
}

func (h *harness) suite(sha, branch, conclusion string) Result {
	h.t.Helper()
	res, _ := h.deliver(events.TypeGithubCheckSuiteCompleted, "", events.CheckData{
		Name: "Shamrock CI", HeadSHA: sha, HeadBranch: branch, AppID: testAppID, Status: "completed",
		Conclusion: conclusion,
	})
	return res
}

func (h *harness) buildGreen(sha, branch string) {
	h.t.Helper()
	h.completed(sha, branch, "nixbot/nix-eval", "success", 0)
	h.completed(sha, branch, "nixbot/nix-build", "success", 0)
}

func (h *harness) effectsGreen(sha string) {
	h.t.Helper()
	h.created(sha, "main", "nixbot/effects", "in_progress")
	h.completed(sha, "main", effGreen, "success", 0)
	h.completed(sha, "main", effRender, "success", 0)
	h.completed(sha, "main", "nixbot/effects", "success", 0)
}

func (h *harness) tick() int {
	h.t.Helper()
	n, err := (&Reconciler{Pool: h.pool, Reducer: h.r}).Tick(h.ctx)
	if err != nil {
		h.t.Fatalf("tick: %v", err)
	}
	return n
}

func (h *harness) status() Snapshot {
	h.t.Helper()
	snap, ok, err := Load(h.ctx, h.pool, h.proj.ID, "main")
	if err != nil {
		h.t.Fatal(err)
	}
	if !ok {
		h.t.Fatal("no ci_status row")
	}
	return snap
}

func (h *harness) wantState(state string) Snapshot {
	h.t.Helper()
	snap := h.status()
	if snap.Status.State != state {
		h.t.Fatalf("state = %s (%s), want %s", snap.Status.State, snap.Status.Why, state)
	}
	return snap
}

// changes returns every ci.main.changed payload so far, in order.
func (h *harness) changes() []events.CIMainChangedData {
	h.t.Helper()
	rows, err := h.pool.Query(h.ctx, `
		SELECT data, source, subject, COALESCE(dedupe_key, '') FROM events
		WHERE project_id = $1 AND type = $2 ORDER BY seq`, h.proj.ID, events.TypeCIMainChanged)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out []events.CIMainChangedData
	for rows.Next() {
		var raw []byte
		var source, subject, dedupe string
		if err := rows.Scan(&raw, &source, &subject, &dedupe); err != nil {
			h.t.Fatal(err)
		}
		if source != events.SourceProjects || subject != testRepo || dedupe != "" {
			h.t.Fatalf("ci.main.changed envelope: source=%s subject=%s dedupe=%q", source, subject, dedupe)
		}
		var d events.CIMainChangedData
		if err := json.Unmarshal(raw, &d); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func (h *harness) transitions() string {
	var parts []string
	for _, c := range h.changes() {
		parts = append(parts, c.From+">"+c.To)
	}
	return strings.Join(parts, " ")
}

func fp(kind, name string) string { return Fingerprint(testRepo, "main", kind, name) }

func TestCIReducerCleanBuildAndEffectsGreen(t *testing.T) {
	h := newHarness(t)
	const sha = "aaaa000000000000000000000000000000000001"

	// Before any push: a check event creates the row as unknown.
	h.completed("zzzz", "agent/infra-1", "nixbot/nix-build", "failure", 0) // PR branch: ignored
	if _, ok, _ := Load(h.ctx, h.pool, h.proj.ID, "main"); ok {
		t.Fatal("a PR-branch check created ci_status")
	}

	h.push(sha)
	h.wantState(StateRunning)
	h.created(sha, "main", "nixbot/nix-eval", "in_progress")
	h.buildGreen(sha, "main")
	snap := h.wantState(StateRunning)
	if snap.Status.LastFinishedSHA != sha || !strings.Contains(snap.Status.Why, "effects running") {
		t.Fatalf("after build: %+v", snap.Status)
	}
	h.effectsGreen(sha)
	snap = h.wantState(StateGreen)
	if snap.Status.LastGreenSHA != sha || snap.Status.RedSince != nil || len(snap.Status.Fingerprints) != 0 {
		t.Fatalf("green status: %+v", snap.Status)
	}
	if got := h.transitions(); got != "unknown>running running>green" {
		t.Fatalf("transitions = %q", got)
	}
	// Ticks with nothing new emit nothing.
	h.advance(2 * time.Hour)
	if n := h.tick(); n != 0 {
		t.Fatalf("idle tick emitted %d", n)
	}
	c := h.changes()[1]
	if c.HeadSHA != sha || c.LastGreenSHA != sha || c.Trigger != "check_run" || c.Reconciled || len(c.Fingerprints) != 0 {
		t.Fatalf("green event: %+v", c)
	}
}

func TestCIReducerMergeQueueHeadAndFilters(t *testing.T) {
	h := newHarness(t)
	const sha = "bbbb000000000000000000000000000000000002"
	queue := "gh-readonly-queue/main/pr-222-c3c020898f8d97cd4122fa9f0a644229eac25aad"

	// The queue build finishes before main is fast-forwarded (as on
	// 2026-12-18): recorded as a candidate, no state yet.
	h.created(sha, queue, "nixbot/nix-eval", "completed")
	h.buildGreen(sha, queue)
	h.suite(sha, queue, "success")
	// Another app, another repo's branch and an unrelated PR are ignored.
	h.deliver(events.TypeGithubCheckRunCompleted, "", events.CheckData{Name: "nixbot/nix-build", HeadSHA: sha,
		HeadBranch: "main", AppID: 1234, Status: "completed", Conclusion: "failure"})
	if res := h.completed(sha, "agent/infra-9", "nixbot/nix-build", "failure", time.Minute); res.Ignored == "" {
		t.Fatal("PR-branch check for an unknown sha was applied")
	}
	h.push(sha)
	snap := h.wantState(StateRunning)
	if !strings.Contains(snap.Status.Why, "effects running") {
		t.Fatalf("queue head after push should be waiting on effects: %s", snap.Status.Why)
	}
	// Effects after the push carry the queue branch on their suite, or no
	// branch at all; the known head ties them to main.
	h.created(sha, queue, "nixbot/effects", "in_progress")
	h.completed(sha, "", effGreen, "success", 0)
	h.completed(sha, queue, "nixbot/effects", "success", 0)
	h.wantState(StateGreen)
	if got := h.transitions(); got != "unknown>running running>green" {
		t.Fatalf("transitions = %q", got)
	}
	var n int
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*) FROM ci_check_runs WHERE app_id <> $1`, testAppID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("foreign-app rows = %d (%v)", n, err)
	}
}

func TestCIReducerBuildFailureAttributesConfirmAndCulprit(t *testing.T) {
	h := newHarness(t)
	const good, bad = "cccc000000000000000000000000000000000001", "cccc000000000000000000000000000000000002"
	h.push(good)
	h.buildGreen(good, "main")
	h.effectsGreen(good)
	h.wantState(StateGreen)

	// The merged PR whose merge commit is the bad head, with its ticket.
	tk, err := h.st.CreateTicket(h.ctx, store.CreateTicketParams{ProjectID: h.proj.ID, Title: "culprit", Status: model.StatusReady, SourceTrust: model.TrustInternal})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.st.EmitEventOnce(h.ctx, events.Event{Type: events.TypeGithubPullRequestClosed, Source: events.SourceGitHub,
		ProjectID: h.proj.ID, TicketID: tk.ID, Subject: testRepo + "#240",
		Data: events.PullRequestData{Number: 240, Merged: true, MergeCommitSHA: bad, MergeSHA: bad}}); err != nil {
		t.Fatal(err)
	}

	h.push(bad)
	h.completed(bad, "main", "nixbot/nix-eval", "success", 0)
	h.completed(bad, "main", attrFoo, "failure", 0)
	h.completed(bad, "main", attrBar, "failure", 0)
	h.completed(bad, "main", "nixbot/nix-build", "failure", 0)
	snap := h.wantState(StateRunning)
	if !strings.Contains(snap.Status.Why, "confirming") || len(snap.Status.Fingerprints) != 0 {
		t.Fatalf("provisional: %+v", snap.Status)
	}
	h.advance(5 * time.Minute)
	if n := h.tick(); n != 0 {
		t.Fatal("confirmed before the grace")
	}
	h.advance(5 * time.Minute)
	if n := h.tick(); n != 1 {
		t.Fatalf("tick at 10m emitted %d, want 1", n)
	}
	snap = h.wantState(StateFailing)
	want := []string{fp("build", attrBar), fp("build", attrFoo)}
	if strings.Join(snap.Status.Fingerprints, ",") != strings.Join(want, ",") {
		t.Fatalf("fingerprints = %v, want %v", snap.Status.Fingerprints, want)
	}
	for _, f := range snap.Status.Fingerprints {
		if _, err := model.ParseCIFingerprint(f); err != nil {
			t.Fatalf("fingerprint %q does not parse: %v", f, err)
		}
	}
	if snap.Status.FirstBadSHA != bad || snap.Status.LastGreenSHA != good || snap.Status.RedSince == nil ||
		snap.Status.CulpritPR != 240 || snap.Status.CulpritTicket != tk.Key {
		t.Fatalf("failing status: %+v", snap.Status)
	}
	last := h.changes()[len(h.changes())-1]
	if last.From != StateRunning || last.To != StateFailing || last.Trigger != "tick" || last.CulpritTicket != tk.Key ||
		len(last.Added) != 2 || last.FirstBadSHA != bad {
		t.Fatalf("failing event: %+v", last)
	}

	// Eval failure on the next head: one eval item; the attributes of the
	// previous head clear once this head's build phase is done.
	const evalBad = "cccc000000000000000000000000000000000003"
	h.push(evalBad)
	snap = h.wantState(StateRunning)
	if len(snap.Status.Fingerprints) != 2 || snap.Status.RedSince == nil {
		t.Fatalf("new head while red keeps the open items: %+v", snap.Status)
	}
	h.completed(evalBad, "main", "nixbot/nix-eval", "failure", 0)
	snap = h.wantState(StateFailing)
	if strings.Join(snap.Status.Fingerprints, ",") != fp("eval", "nixbot/nix-eval") || snap.Status.FirstBadSHA != bad {
		t.Fatalf("eval failure on a red branch: %+v", snap.Status)
	}
	last = h.changes()[len(h.changes())-1]
	if last.From != StateRunning || last.To != StateFailing || len(last.Removed) != 2 || len(last.Added) != 1 {
		t.Fatalf("eval failure event: %+v", last)
	}
}

func TestCIReducerTimedOutAndCancelled(t *testing.T) {
	h := newHarness(t)
	const sha = "dddd000000000000000000000000000000000001"
	h.push(sha)
	h.completed(sha, "main", "nixbot/nix-eval", "success", 0)
	// cancelled: ignored outright, not stored, not a failure.
	if res := h.completed(sha, "main", "nixbot/nix-build", "cancelled", 0); res.Ignored != "cancelled" {
		t.Fatalf("cancelled result = %+v", res)
	}
	h.suite(sha, "main", "cancelled")
	snap := h.wantState(StateRunning)
	if !strings.Contains(snap.Status.Why, "eval/build running") {
		t.Fatalf("after cancelled: %s", snap.Status.Why)
	}
	h.completed(sha, "main", "nixbot/nix-build", "timed_out", time.Second)
	h.advance(10 * time.Minute)
	h.tick()
	snap = h.wantState(StateFailing)
	if len(snap.Status.Fingerprints) != 1 || snap.Status.Fingerprints[0] != fp("build", "nixbot/nix-build") ||
		snap.Failures[0].Conclusion != "timed_out" {
		t.Fatalf("timed_out: %+v %+v", snap.Status, snap.Failures)
	}
}

func TestCIReducerRerunSuccessBeforeConfirmation(t *testing.T) {
	h := newHarness(t)
	const sha = "eeee000000000000000000000000000000000001"
	h.push(sha)
	h.completed(sha, "main", "nixbot/nix-eval", "success", 0)
	h.completed(sha, "main", "nixbot/nix-build", "failure", -time.Minute)
	h.wantState(StateRunning)
	h.advance(4 * time.Minute)
	h.tick()
	// The rerun: a new run of the same name, started later.
	h.created(sha, "main", "nixbot/nix-build", "in_progress")
	h.advance(3 * time.Minute)
	h.completed(sha, "main", "nixbot/nix-build", "success", -3*time.Minute)
	h.effectsGreen(sha)
	h.wantState(StateGreen)
	h.advance(20 * time.Minute)
	h.tick()
	for _, c := range h.changes() {
		if c.To == StateFailing || len(c.Fingerprints) > 0 {
			t.Fatalf("a failure fixed before confirmation was reported: %+v", c)
		}
	}
	var open int
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*) FROM ci_failures WHERE cleared_at IS NULL`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("open failures = %d (%v)", open, err)
	}
}

func TestCIReducerSupersededHeadAndOutOfOrder(t *testing.T) {
	h := newHarness(t)
	const a, b = "ffff000000000000000000000000000000000001", "ffff000000000000000000000000000000000002"
	h.push(a)
	h.completed(a, "main", "nixbot/nix-eval", "success", 0)
	h.completed(a, "main", "nixbot/nix-build", "failure", 0)
	h.advance(10 * time.Minute)
	h.tick()
	h.wantState(StateFailing)

	// A newer push supersedes a: running with a's confirmed failure still
	// listed until b's build finishes.
	h.advance(time.Minute)
	h.push(b)
	snap := h.wantState(StateRunning)
	if len(snap.Status.Fingerprints) != 1 || snap.Status.RedSince == nil {
		t.Fatalf("superseding head: %+v", snap.Status)
	}
	// Out of order: b's completion arrives before its created event; the
	// late created (in_progress) must not roll it back.
	h.completed(b, "main", "nixbot/nix-eval", "success", 0)
	h.completed(b, "main", "nixbot/nix-build", "success", 0)
	h.created(b, "main", "nixbot/nix-build", "in_progress")
	h.created(b, "main", "nixbot/nix-eval", "queued")
	snap = h.wantState(StateRunning)
	if len(snap.Status.Fingerprints) != 0 || !strings.Contains(snap.Status.Why, "effects running") {
		t.Fatalf("b build green: %+v", snap.Status)
	}
	// A late event for the superseded head: history only.
	if res := h.completed(a, "main", "nixbot/effects", "success", 0); res.Changed || !strings.Contains(res.Ignored, "history") {
		t.Fatalf("old-head event: %+v", res)
	}
	h.effectsGreen(b)
	h.wantState(StateGreen)
	// A late duplicate push of a (redelivery) never moves the head back.
	h.deliver(events.TypeGithubPush, "", events.PushData{Ref: "refs/heads/main", After: a, Reconciled: true})
	snap = h.wantState(StateGreen)
	if snap.Status.HeadSHA != b {
		t.Fatalf("head moved back to %s", snap.Status.HeadSHA)
	}
	if got := h.transitions(); got != "unknown>running running>failing failing>running running>running running>green" {
		t.Fatalf("transitions = %q", got)
	}
}

func TestCIReducerRecoveredOlderPushStaysHistory(t *testing.T) {
	h := newHarness(t)
	const old, cur = "abab000000000000000000000000000000000001", "abab000000000000000000000000000000000002"
	// old's push delivery failed; its checks arrived on main normally.
	h.created(old, "main", "nixbot/nix-eval", "in_progress")
	h.advance(time.Minute)
	h.push(cur)
	h.advance(5 * time.Minute)
	// The recovered (redelivered) push of old arrives later.
	h.deliver(events.TypeGithubPush, "", events.PushData{Ref: "refs/heads/main", After: old, Reconciled: true})
	if snap := h.status(); snap.Status.HeadSHA != cur {
		t.Fatalf("recovered older push moved the head to %s", snap.Status.HeadSHA)
	}
	// A recovered push for a sha with no earlier evidence is the newer one.
	const newer = "abab000000000000000000000000000000000003"
	h.advance(time.Minute)
	h.deliver(events.TypeGithubPush, "", events.PushData{Ref: "refs/heads/main", After: newer, Reconciled: true})
	if snap := h.status(); snap.Status.HeadSHA != newer {
		t.Fatalf("recovered newer push did not move the head (head %s)", snap.Status.HeadSHA)
	}
}

func TestCIReducerEffectsFailing(t *testing.T) {
	h := newHarness(t)
	const sha = "1111000000000000000000000000000000000001"
	h.push(sha)
	h.buildGreen(sha, "main")
	h.created(sha, "main", "nixbot/effects", "in_progress")
	h.completed(sha, "main", effGreen, "failure", 0)
	h.completed(sha, "main", effRender, "success", 0)
	h.completed(sha, "main", "nixbot/effects", "failure", 0)
	h.wantState(StateRunning)
	h.advance(10 * time.Minute)
	h.tick()
	snap := h.wantState(StateEffectsFailing)
	if len(snap.Status.Fingerprints) != 1 || snap.Status.Fingerprints[0] != fp("effect", effGreen) ||
		!strings.Contains(snap.Status.Why, "grants") {
		t.Fatalf("effects failing: %+v", snap.Status)
	}
	// "Run now" in nixbot re-runs effects green: cleared.
	h.created(sha, "main", "nixbot/effects", "in_progress")
	h.advance(time.Minute)
	h.completed(sha, "main", effGreen, "success", 0)
	h.completed(sha, "main", "nixbot/effects", "success", 0)
	h.wantState(StateGreen)
	if got := h.transitions(); got != "unknown>running running>effects_failing effects_failing>running running>green" &&
		got != "unknown>running running>effects_failing effects_failing>green" {
		t.Fatalf("transitions = %q", got)
	}
}

func TestCIReducerStuckRules(t *testing.T) {
	t.Run("no_checks", func(t *testing.T) {
		h := newHarness(t)
		const sha = "2222000000000000000000000000000000000001"
		h.push(sha)
		h.advance(14 * time.Minute)
		h.tick()
		h.wantState(StateRunning)
		h.advance(time.Minute)
		h.tick()
		snap := h.wantState(StateStuck)
		if snap.Status.StuckPhase != StuckNoChecks || snap.Status.StuckSince == nil || snap.Status.RedSince == nil ||
			snap.Status.Fingerprints[0] != fp("stuck", StuckNoChecks) {
			t.Fatalf("stuck no_checks: %+v", snap.Status)
		}
		// The late check event clears it (the build rule needs 30m).
		h.created(sha, "main", "nixbot/nix-eval", "in_progress")
		snap = h.wantState(StateRunning)
		if snap.Status.StuckPhase != "" || snap.Status.StuckSince != nil || len(snap.Status.Fingerprints) != 0 {
			t.Fatalf("stuck not cleared: %+v", snap.Status)
		}
		if got := h.transitions(); got != "unknown>running running>stuck stuck>running" {
			t.Fatalf("transitions = %q", got)
		}
	})
	t.Run("no_checks_clears", func(t *testing.T) {
		h := newHarness(t)
		const sha = "2222000000000000000000000000000000000002"
		h.push(sha)
		h.advance(16 * time.Minute)
		h.tick()
		h.wantState(StateStuck)
		h.buildGreen(sha, "main")
		h.effectsGreen(sha)
		h.wantState(StateGreen)
		if got := h.transitions(); got != "unknown>running running>stuck stuck>running running>green" {
			t.Fatalf("transitions = %q", got)
		}
	})
	t.Run("build", func(t *testing.T) {
		h := newHarness(t)
		const sha = "2222000000000000000000000000000000000003"
		h.push(sha)
		h.created(sha, "main", "nixbot/nix-eval", "in_progress")
		h.advance(29 * time.Minute)
		h.tick()
		h.wantState(StateRunning)
		h.advance(time.Minute)
		h.tick()
		snap := h.wantState(StateStuck)
		if snap.Status.StuckPhase != StuckBuild || snap.Status.Fingerprints[0] != fp("stuck", StuckBuild) {
			t.Fatalf("stuck build: %+v", snap.Status)
		}
		h.buildGreen(sha, "main")
		h.wantState(StateRunning)
	})
	t.Run("effects", func(t *testing.T) {
		h := newHarness(t)
		const sha = "2222000000000000000000000000000000000004"
		h.push(sha)
		h.buildGreen(sha, "main")
		h.created(sha, "main", "nixbot/effects", "in_progress")
		h.advance(59 * time.Minute)
		h.tick()
		h.wantState(StateRunning)
		h.advance(time.Minute)
		h.tick()
		snap := h.wantState(StateStuck)
		if snap.Status.StuckPhase != StuckEffects {
			t.Fatalf("stuck effects: %+v", snap.Status)
		}
		h.advance(10 * time.Minute)
		if n := h.tick(); n != 0 {
			t.Fatal("a persisting stuck state re-emitted")
		}
		h.effectsGreen(sha)
		h.wantState(StateGreen)
	})
}

func TestCIReducerSuiteFallbackAndUnknownNames(t *testing.T) {
	h := newHarness(t)
	const sha = "3333000000000000000000000000000000000001"
	h.push(sha)
	// Run events lost; the suite says success: the build counts as done.
	h.suite(sha, "main", "success")
	snap := h.wantState(StateRunning)
	if !strings.Contains(snap.Status.Why, "effects running") {
		t.Fatalf("suite success fallback: %s", snap.Status.Why)
	}
	// An unknown Shamrock CI name is recorded and never makes it green.
	h.completed(sha, "main", "nixbot/something-new", "success", 0)
	h.wantState(StateRunning)
	var kind string
	if err := h.pool.QueryRow(h.ctx, `SELECT kind FROM ci_check_runs WHERE name = 'nixbot/something-new'`).Scan(&kind); err != nil || kind != string(KindUnknown) {
		t.Fatalf("unknown name row kind = %q (%v)", kind, err)
	}
	// The suite then fails with no recognized failing run: one suite item.
	h.suite(sha, "main", "failure")
	h.advance(10 * time.Minute)
	h.tick()
	snap = h.wantState(StateFailing)
	if len(snap.Status.Fingerprints) != 1 || snap.Status.Fingerprints[0] != fp("suite", "Shamrock CI") {
		t.Fatalf("suite fallback: %+v", snap.Status)
	}
}

func TestCIReducerDuplicateDeliveryAndReconciled(t *testing.T) {
	h := newHarness(t)
	const sha = "4444000000000000000000000000000000000001"
	data := events.PushData{Ref: "refs/heads/main", After: sha}
	if _, inserted := h.deliver(events.TypeGithubPush, "dup-guid", data); !inserted {
		t.Fatal("first delivery not inserted")
	}
	if res, inserted := h.deliver(events.TypeGithubPush, "dup-guid", data); inserted || res.Changed {
		t.Fatalf("duplicate GUID reapplied: inserted=%v res=%+v", inserted, res)
	}
	var heads int
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*) FROM ci_heads`).Scan(&heads); err != nil || heads != 1 {
		t.Fatalf("heads = %d (%v)", heads, err)
	}
	h.buildGreen(sha, "main")
	h.created(sha, "main", "nixbot/effects", "in_progress")
	// The final effects completion arrives as a recovered redelivery.
	h.deliver(events.TypeGithubCheckRunCompleted, "", events.CheckData{Name: "nixbot/effects", HeadSHA: sha,
		HeadBranch: "main", AppID: testAppID, Status: "completed", Conclusion: "success",
		StartedAt: h.ts(0), CompletedAt: h.ts(0), Reconciled: true})
	h.wantState(StateGreen)
	c := h.changes()
	if len(c) != 2 || !c[1].Reconciled || c[0].Reconciled {
		t.Fatalf("reconciled flags: %+v", c)
	}
}

func TestCIReducerRestartAndReplicas(t *testing.T) {
	h := newHarness(t)
	const sha = "5555000000000000000000000000000000000001"
	h.push(sha)
	h.completed(sha, "main", "nixbot/nix-eval", "failure", 0)
	h.advance(11 * time.Minute)

	// "Restart": two fresh reducers (two replicas) tick concurrently; the
	// state lives in Postgres and exactly one emits the confirmation.
	var wg sync.WaitGroup
	counts := make([]int, 4)
	errs := make([]error, 4)
	for i := range counts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			counts[i], errs[i] = (&Reconciler{Pool: h.pool, Reducer: h.reducer()}).Tick(h.ctx)
		}(i)
	}
	wg.Wait()
	total := 0
	for i := range counts {
		if errs[i] != nil {
			t.Fatalf("replica %d: %v", i, errs[i])
		}
		total += counts[i]
	}
	// SKIP LOCKED may leave the row to the next tick; run one more.
	total += h.tick()
	if total != 1 {
		t.Fatalf("replicas emitted %d changes, want exactly 1", total)
	}
	snap := h.wantState(StateFailing)
	if snap.Status.Fingerprints[0] != fp("eval", "nixbot/nix-eval") {
		t.Fatalf("eval failure fingerprint: %v", snap.Status.Fingerprints)
	}
	// Recovery on a later episode: green, then the same failure again is a
	// new transition (no static dedupe key suppresses it).
	const next, again = "5555000000000000000000000000000000000002", "5555000000000000000000000000000000000003"
	h.push(next)
	h.buildGreen(next, "main")
	h.effectsGreen(next)
	h.wantState(StateGreen)
	h.push(again)
	h.completed(again, "main", "nixbot/nix-eval", "failure", 0)
	h.advance(10 * time.Minute)
	h.tick()
	h.wantState(StateFailing)
	if got := h.transitions(); got != "unknown>running running>failing failing>running running>running running>green green>running running>failing" {
		t.Fatalf("transitions = %q", got)
	}
}

func TestCIReducerPrunesOldHeads(t *testing.T) {
	h := newHarness(t)
	shas := []string{"6666000000000000000000000000000000000001", "6666000000000000000000000000000000000002", "6666000000000000000000000000000000000003"}
	for _, s := range shas {
		h.push(s)
		h.buildGreen(s, "main")
		h.effectsGreen(s)
		h.advance(time.Hour)
	}
	h.completed("candidate0000", "gh-readonly-queue/main/pr-1-x", "nixbot/nix-eval", "success", 0)
	h.advance(8 * 24 * time.Hour)
	h.tick()
	var heads, runs int
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*) FROM ci_heads`).Scan(&heads); err != nil {
		t.Fatal(err)
	}
	if err := h.pool.QueryRow(h.ctx, `SELECT count(DISTINCT head_sha) FROM ci_check_runs`).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if heads != 1 || runs != 1 {
		t.Fatalf("after prune: heads=%d run heads=%d, want only the current head", heads, runs)
	}
}

func TestCIReducerUncoveredCount(t *testing.T) {
	h := newHarness(t)
	const sha = "7777000000000000000000000000000000000001"
	covered := fp("build", attrFoo)
	uncovered := fp("build", attrBar)
	// An open ci-main ticket covers attrFoo only.
	if _, err := h.st.CreateTicket(h.ctx, store.CreateTicketParams{
		ProjectID: h.proj.ID, Title: "main red", Status: model.StatusReady,
		SourceTrust: model.TrustInternal, Labels: []string{model.LabelCIMain},
		BodyMD: "## Goal\nmain red\n\nCI-Fingerprint: " + covered + "\n",
	}); err != nil {
		t.Fatal(err)
	}
	h.push(sha)
	h.completed(sha, "main", "nixbot/nix-eval", "success", 0)
	h.completed(sha, "main", attrFoo, "failure", 0)
	h.completed(sha, "main", attrBar, "failure", 0)
	h.completed(sha, "main", "nixbot/nix-build", "failure", 0)
	h.advance(10 * time.Minute)
	if n := h.tick(); n != 1 {
		t.Fatalf("tick emitted %d, want 1", n)
	}
	last := h.changes()[len(h.changes())-1]
	if last.To != StateFailing || last.Uncovered != 1 {
		t.Fatalf("failing event uncovered = %d (%+v), want 1 uncovered (%s)", last.Uncovered, last, uncovered)
	}
}
