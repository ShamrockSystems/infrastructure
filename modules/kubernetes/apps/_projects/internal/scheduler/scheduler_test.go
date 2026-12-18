package scheduler

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

type fakeSchedulerStore struct {
	events *[]string

	schedules []model.Schedule
	listErr   error

	active      bool
	activeErr   error
	activeRuns  []model.AgentRun
	listRunsErr error
	project     model.Project

	createErr error
	created   model.AgentRun
	updateErr error

	createCalls int
	updateCalls int
	updateID    string
	lastRun     *time.Time
	nextRun     *time.Time

	emitErr        error
	firedSchedules []string
	timerNow       time.Time
	timerNext      store.TimerNext
}

func (f *fakeSchedulerStore) record(event string) {
	if f.events != nil {
		*f.events = append(*f.events, event)
	}
}

func (f *fakeSchedulerStore) ListSchedules(context.Context, string) ([]model.Schedule, error) {
	f.record("list_schedules")
	return f.schedules, f.listErr
}

func (f *fakeSchedulerStore) UpdateScheduleTimes(_ context.Context, id string, lastRun, nextRun *time.Time) error {
	f.record("update_schedule_times")
	f.updateCalls++
	f.updateID = id
	f.lastRun, f.nextRun = lastRun, nextRun
	return f.updateErr
}

func (f *fakeSchedulerStore) CreateRun(_ context.Context, r model.AgentRun) (model.AgentRun, error) {
	f.record("create_run")
	f.createCalls++
	f.created = r
	if f.createErr != nil {
		return model.AgentRun{}, f.createErr
	}
	r.ID = "run-1"
	return r, nil
}

func (f *fakeSchedulerStore) HasActiveRunForSchedule(context.Context, string) (bool, error) {
	f.record("has_active_run")
	return f.active, f.activeErr
}

func (f *fakeSchedulerStore) ListRuns(context.Context, string, bool, int) ([]model.AgentRun, error) {
	f.record("list_runs")
	return f.activeRuns, f.listRunsErr
}

func (f *fakeSchedulerStore) GetProjectBySlug(context.Context, string) (model.Project, error) {
	f.record("get_project")
	return f.project, nil
}

func (f *fakeSchedulerStore) PruneEvents(context.Context, time.Time) (int64, error) {
	return 0, nil
}

func (f *fakeSchedulerStore) FireDueTimers(_ context.Context, now time.Time, next store.TimerNext) (int, error) {
	f.record("fire_timers")
	f.timerNow, f.timerNext = now, next
	return 0, nil
}

func (f *fakeSchedulerStore) EmitScheduleFired(_ context.Context, sc model.Schedule, scheduledAt, _ time.Time) (bool, error) {
	f.record("emit_schedule_fired")
	f.firedSchedules = append(f.firedSchedules, sc.ID+"@"+scheduledAt.UTC().Format(time.RFC3339))
	return true, f.emitErr
}

type fakeLockConn struct {
	events *[]string

	acquired    bool
	tryErr      error
	unlockErr   error
	tryKey      int64
	unlockKey   int64
	unlockCalls int
	releases    int
}

func (c *fakeLockConn) record(event string) {
	if c.events != nil {
		*c.events = append(*c.events, event)
	}
}

func (c *fakeLockConn) tryLock(_ context.Context, key int64) (bool, error) {
	c.record("try_lock")
	c.tryKey = key
	return c.acquired, c.tryErr
}

func (c *fakeLockConn) unlock(_ context.Context, key int64) error {
	c.record("unlock")
	c.unlockCalls++
	c.unlockKey = key
	return c.unlockErr
}

func (c *fakeLockConn) Release() {
	c.record("release")
	c.releases++
}

func testTriggerSchedule() model.Schedule {
	return model.Schedule{
		ID:             "sch-1",
		ProjectID:      "proj-1",
		Name:           "daily",
		CronExpr:       "0 9 * * *",
		Timezone:       "UTC",
		AssumedRole:    "worker",
		Backend:        "qwen:high",
		PromptTemplate: "do the thing",
		OverlapPolicy:  "forbid",
	}
}

func TestTriggerCreatesRunBeforeStampingSchedule(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	var events []string
	st := &fakeSchedulerStore{events: &events}
	s := &Scheduler{
		store:    st,
		dispatch: dispatch.New(nil, nil),
		now:      func() time.Time { return now },
	}
	sc := testTriggerSchedule()

	run, err := s.Trigger(context.Background(), sc, nil)
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if run.ID != "run-1" {
		t.Fatalf("run = %+v, want created run", run)
	}
	if run.ScheduleID == nil || *run.ScheduleID != sc.ID {
		t.Fatalf("run schedule id = %v, want %q", run.ScheduleID, sc.ID)
	}
	createAt := slices.Index(events, "create_run")
	stampAt := slices.Index(events, "update_schedule_times")
	if createAt < 0 || stampAt < 0 || createAt > stampAt {
		t.Fatalf("call order = %v, want create_run before update_schedule_times", events)
	}
	if st.createCalls != 1 || st.updateCalls != 1 {
		t.Fatalf("create calls = %d, update calls = %d, want 1 each", st.createCalls, st.updateCalls)
	}
	if st.updateID != sc.ID {
		t.Fatalf("stamped schedule = %q, want %q", st.updateID, sc.ID)
	}
	if st.lastRun == nil || !st.lastRun.Equal(now) {
		t.Fatalf("last_run_at = %v, want %v", st.lastRun, now)
	}
	wantNext := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	if st.nextRun == nil || !st.nextRun.Equal(wantNext) {
		t.Fatalf("next_run_at = %v, want %v", st.nextRun, wantNext)
	}
}

func TestTriggerCreateRunFailureLeavesScheduleDue(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	var events []string
	st := &fakeSchedulerStore{events: &events, createErr: errors.New("insert failed")}
	s := &Scheduler{
		store:    st,
		dispatch: dispatch.New(nil, nil),
		now:      func() time.Time { return now },
	}

	if _, err := s.Trigger(context.Background(), testTriggerSchedule(), nil); err == nil {
		t.Fatal("Trigger succeeded despite create failure")
	}
	if st.createCalls != 1 || st.updateCalls != 0 {
		t.Fatalf("create calls = %d, update calls = %d, want 1 and 0", st.createCalls, st.updateCalls)
	}
	if slices.Contains(events, "update_schedule_times") {
		t.Fatalf("schedule stamped after failed run create: %v", events)
	}
}

func TestTriggerSkippedOverlapAdvancesSchedule(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	var events []string
	st := &fakeSchedulerStore{events: &events, active: true}
	s := &Scheduler{
		store:    st,
		dispatch: dispatch.New(nil, nil),
		now:      func() time.Time { return now },
	}

	run, err := s.Trigger(context.Background(), testTriggerSchedule(), nil)
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if run.ID != "" {
		t.Fatalf("skipped trigger returned run %+v", run)
	}
	if st.createCalls != 0 {
		t.Fatalf("create calls = %d, want 0", st.createCalls)
	}
	if st.updateCalls != 1 || st.lastRun == nil || !st.lastRun.Equal(now) {
		t.Fatalf("skipped trigger did not advance schedule: calls=%d last=%v", st.updateCalls, st.lastRun)
	}
}

func TestTickAdvisoryLockLifecycle(t *testing.T) {
	tests := []struct {
		name       string
		acquired   bool
		tryErr     error
		listErr    error
		unlockErr  error
		wantEvents []string
		wantUnlock bool
	}{
		{
			name:       "held through work and released on same connection",
			acquired:   true,
			wantEvents: []string{"acquire", "try_lock", "list_schedules", "unlock", "release"},
			wantUnlock: true,
		},
		{
			name:       "held lock released when work errors",
			acquired:   true,
			listErr:    errors.New("list failed"),
			unlockErr:  errors.New("unlock failed"),
			wantEvents: []string{"acquire", "try_lock", "list_schedules", "unlock", "release"},
			wantUnlock: true,
		},
		{
			name:       "busy lock releases connection without unlocking",
			acquired:   false,
			wantEvents: []string{"acquire", "try_lock", "release"},
		},
		{
			name:       "lock query error releases connection",
			tryErr:     errors.New("lock query failed"),
			wantEvents: []string{"acquire", "try_lock", "release"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var events []string
			st := &fakeSchedulerStore{events: &events, listErr: tt.listErr}
			conn := &fakeLockConn{
				events:    &events,
				acquired:  tt.acquired,
				tryErr:    tt.tryErr,
				unlockErr: tt.unlockErr,
			}
			s := &Scheduler{
				store: st,
				acquire: func(context.Context) (lockConn, error) {
					events = append(events, "acquire")
					return conn, nil
				},
			}

			s.tick(context.Background())

			if !slices.Equal(events, tt.wantEvents) {
				t.Fatalf("events = %v, want %v", events, tt.wantEvents)
			}
			if conn.releases != 1 {
				t.Fatalf("connection releases = %d, want 1", conn.releases)
			}
			if conn.tryKey != advisoryLockID {
				t.Fatalf("try lock key = %d, want %d", conn.tryKey, advisoryLockID)
			}
			if tt.wantUnlock {
				if conn.unlockCalls != 1 || conn.unlockKey != advisoryLockID {
					t.Fatalf("unlock calls = %d key = %d, want 1 and %d", conn.unlockCalls, conn.unlockKey, advisoryLockID)
				}
			} else if conn.unlockCalls != 0 {
				t.Fatalf("unlock calls = %d, want 0", conn.unlockCalls)
			}
		})
	}
}

func TestTickAcquireErrorSkipsLock(t *testing.T) {
	var events []string
	s := &Scheduler{
		store: &fakeSchedulerStore{events: &events},
		acquire: func(context.Context) (lockConn, error) {
			events = append(events, "acquire")
			return nil, errors.New("pool closed")
		},
	}
	s.tick(context.Background())
	if !slices.Equal(events, []string{"acquire"}) {
		t.Fatalf("events = %v, want only acquire", events)
	}
}

func TestTickHoldsLockAcrossDueTrigger(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	due := now.Add(-time.Minute)
	sc := testTriggerSchedule()
	sc.Enabled = true
	sc.NextRunAt = &due

	var events []string
	conn := &fakeLockConn{events: &events, acquired: true}
	st := &fakeSchedulerStore{events: &events, schedules: []model.Schedule{sc}}
	s := &Scheduler{
		store:    st,
		dispatch: dispatch.New(nil, nil),
		now:      func() time.Time { return now },
		acquire: func(context.Context) (lockConn, error) {
			events = append(events, "acquire")
			return conn, nil
		},
	}

	s.tick(context.Background())

	want := []string{
		"acquire",
		"try_lock",
		"list_schedules",
		"emit_schedule_fired",
		"has_active_run",
		"create_run",
		"update_schedule_times",
		"unlock",
		"release",
	}
	if !slices.Equal(events, want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	if want := []string{"sch-1@2026-12-17T08:59:00Z"}; !slices.Equal(st.firedSchedules, want) {
		t.Fatalf("timer.fired schedule firings = %v, want %v", st.firedSchedules, want)
	}
}

// A failing timer.fired emit must not change how the schedule triggers.
func TestTickScheduleEmitFailureStillTriggers(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	due := now.Add(-time.Minute)
	sc := testTriggerSchedule()
	sc.Enabled = true
	sc.NextRunAt = &due

	conn := &fakeLockConn{acquired: true}
	st := &fakeSchedulerStore{schedules: []model.Schedule{sc}, emitErr: errors.New("events down")}
	s := &Scheduler{
		store:    st,
		dispatch: dispatch.New(nil, nil),
		now:      func() time.Time { return now },
		acquire:  func(context.Context) (lockConn, error) { return conn, nil },
	}
	s.tick(context.Background())
	if st.createCalls != 1 || st.updateCalls != 1 {
		t.Fatalf("create=%d update=%d, want the schedule to trigger as before", st.createCalls, st.updateCalls)
	}
}

// A schedule that is not due, or is disabled, emits no timer.fired; a manual
// Trigger (the UI's Run now) emits none either: only due firings are timer
// events.
func TestScheduleTimerFiredOnlyForDueFirings(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour)
	earlier := now.Add(-time.Minute)
	notDue := testTriggerSchedule()
	notDue.Enabled = true
	notDue.NextRunAt = &later
	disabled := testTriggerSchedule()
	disabled.ID = "sch-2"
	disabled.NextRunAt = &earlier

	conn := &fakeLockConn{acquired: true}
	st := &fakeSchedulerStore{schedules: []model.Schedule{notDue, disabled}}
	s := &Scheduler{
		store:    st,
		dispatch: dispatch.New(nil, nil),
		now:      func() time.Time { return now },
		acquire:  func(context.Context) (lockConn, error) { return conn, nil },
	}
	s.tick(context.Background())
	if len(st.firedSchedules) != 0 {
		t.Fatalf("fired = %v, want none", st.firedSchedules)
	}
	who := "op"
	if _, err := s.Trigger(context.Background(), notDue, &who); err != nil {
		t.Fatal(err)
	}
	if len(st.firedSchedules) != 0 {
		t.Fatalf("manual trigger fired = %v, want none", st.firedSchedules)
	}
}

func TestFireTimersPassesCronEvaluator(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 30, 0, time.UTC)
	st := &fakeSchedulerStore{}
	s := &Scheduler{store: st, now: func() time.Time { return now }}
	s.fireTimers(context.Background())
	if !st.timerNow.Equal(now) || st.timerNext == nil {
		t.Fatalf("FireDueTimers(now=%v, next set=%v)", st.timerNow, st.timerNext != nil)
	}
	next, err := st.timerNext(model.Timer{Kind: model.TimerCron, CronExpr: "*/15 * * * *", Timezone: "UTC"}, now)
	if err != nil || next == nil || !next.Equal(time.Date(2026, 12, 17, 9, 15, 0, 0, time.UTC)) {
		t.Fatalf("next = %v, %v", next, err)
	}
}

// A reactive project keeps its orchestrator cron as the safety sweep: the
// scheduler still queues the pass, with the default agenda line in the prompt
// (INFRA-37-G).
func TestOrchestratorScheduleStillWorksInReactiveMode(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	st := &fakeSchedulerStore{
		project: model.Project{
			ID: "proj-1", Slug: "infrastructure",
			OrchestrationMode: model.OrchestrationModeReactive,
		},
	}
	s := &Scheduler{
		store:    st,
		dispatch: dispatch.New(nil, nil),
		now:      func() time.Time { return now },
	}
	sc := testTriggerSchedule()
	sc.AssumedRole = "orchestrator"
	sc.PromptTemplate = ""
	run, err := s.Trigger(context.Background(), sc, nil)
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if run.ID == "" || st.createCalls != 1 {
		t.Fatalf("cron safety pass not queued: run=%+v creates=%d", run, st.createCalls)
	}
	if !strings.Contains(run.Prompt, "## 0. Agenda") || !strings.Contains(run.Prompt, "No events queued for this pass; work the brief.") {
		t.Fatalf("scheduled orchestrator prompt lacks the default agenda:\n%s", run.Prompt)
	}
}
