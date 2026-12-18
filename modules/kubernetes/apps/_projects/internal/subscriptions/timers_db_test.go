package subscriptions_test

// Timers (INFRA-37-F) against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set: one-shot and cron timers emit
// timer.fired once per firing, schedule firings emit timer.fired
// {schedule_id} once, and wait_for_event with only `after` sleeps until its
// timer fires and wakes the run.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/mcp"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/scheduler"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

func TestTimersAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/test", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	lc := lifecycle.New(st, nil)
	principal, err := st.CreatePrincipal(ctx, model.Principal{
		Kind: model.PrincipalWorkload, Issuer: "https://id.example/realms/test",
		Subject: "workload:timer-test", Azp: "timer-test", DisplayName: "Timer Test Agent",
		TrustTier: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, "timer-test", "TIM", "Timer test", "", &principal.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}

	type firing struct {
		seq       int64
		subject   string
		projectID string
		runID     string
		dedupe    string
		data      events.TimerFiredData
	}
	firings := func(subject string) []firing {
		t.Helper()
		rows, err := pool.Query(ctx, `
			SELECT seq, subject, COALESCE(project_id, ''), COALESCE(run_id, ''), COALESCE(dedupe_key, ''), data
			FROM events WHERE type = $1 AND source = $2 AND subject = $3 ORDER BY seq
		`, events.TypeTimerFired, events.SourceTimer, subject)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []firing
		for rows.Next() {
			var f firing
			var raw []byte
			if err := rows.Scan(&f.seq, &f.subject, &f.projectID, &f.runID, &f.dedupe, &raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &f.data); err != nil {
				t.Fatal(err)
			}
			out = append(out, f)
		}
		return out
	}
	fire := func(now time.Time) int {
		t.Helper()
		n, err := st.FireDueTimers(ctx, now, scheduler.NextTimerFiring)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	create := func(spec scheduler.TimerSpec, now time.Time) model.Timer {
		t.Helper()
		planned, err := scheduler.PlanTimer(spec, now)
		if err != nil {
			t.Fatal(err)
		}
		planned.ProjectID = proj.ID
		tm, err := st.CreateTimer(ctx, planned)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}

	// ── one-shot: fires once, then is done ──
	now := time.Now().UTC().Truncate(time.Second)
	once := create(scheduler.TimerSpec{After: 30 * time.Second}, now)
	if once.Status != model.TimerActive || once.Kind != model.TimerOnce {
		t.Fatalf("created timer: %+v", once)
	}
	if n := fire(now); n != 0 {
		t.Fatalf("fired %d before the timer was due", n)
	}
	if n := fire(now.Add(31 * time.Second)); n != 1 {
		t.Fatalf("due one-shot fired %d", n)
	}
	if n := fire(now.Add(time.Hour)); n != 0 {
		t.Fatalf("one-shot fired again: %d", n)
	}
	fs := firings(events.TimerSubject(once.ID))
	if len(fs) != 1 || fs[0].projectID != proj.ID || fs[0].data.TimerID != once.ID || fs[0].data.Kind != model.TimerOnce ||
		!fs[0].data.ScheduledAt.Equal(*once.NextFireAt) || fs[0].dedupe != events.TimerDedupeKey(once.ID, *once.NextFireAt) {
		t.Fatalf("one-shot timer.fired: %+v", fs)
	}
	if got, _ := st.GetTimer(ctx, once.ID); got.Status != model.TimerDone || got.NextFireAt != nil || got.FireCount != 1 || got.LastFiredAt == nil {
		t.Fatalf("one-shot after firing: %+v", got)
	}

	// ── cron with timezone: fires, advances, dedupes a replayed firing ──
	base := time.Date(2026, 12, 17, 13, 58, 0, 0, time.UTC) // 08:58 New York
	cron := create(scheduler.TimerSpec{Cron: "0 9 * * *", Timezone: "America/New_York"}, base)
	first := *cron.NextFireAt
	if !first.Equal(time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC)) {
		t.Fatalf("cron first firing %v", first)
	}
	if n := fire(first.Add(10 * time.Second)); n != 1 {
		t.Fatalf("cron fired %d", n)
	}
	got, _ := st.GetTimer(ctx, cron.ID)
	if got.Status != model.TimerActive || got.NextFireAt == nil || !got.NextFireAt.Equal(first.Add(24*time.Hour)) || got.FireCount != 1 {
		t.Fatalf("cron after firing: %+v", got)
	}
	// Replaying the same firing (as if the update were lost) must not emit
	// a second event: the dedupe key is per (timer, scheduled time).
	if _, err := pool.Exec(ctx, `UPDATE timers SET next_fire_at = $2 WHERE id = $1`, cron.ID, first); err != nil {
		t.Fatal(err)
	}
	if n := fire(first.Add(20 * time.Second)); n != 0 {
		t.Fatalf("replayed cron firing emitted %d", n)
	}
	if fs := firings(events.TimerSubject(cron.ID)); len(fs) != 1 || fs[0].data.Kind != model.TimerCron {
		t.Fatalf("cron timer.fired after replay: %+v", fs)
	}
	got, _ = st.GetTimer(ctx, cron.ID)
	if got.Status != model.TimerActive || !got.NextFireAt.After(first) {
		t.Fatalf("cron did not advance after a replay: %+v", got)
	}
	// Downtime: three days of missed firings fire once and resume.
	if n := fire(first.Add(72*time.Hour + time.Minute)); n != 1 {
		t.Fatalf("catch-up fired %d, want 1", n)
	}
	got, _ = st.GetTimer(ctx, cron.ID)
	if !got.NextFireAt.Equal(first.Add(96 * time.Hour)) {
		t.Fatalf("cron after catch-up: next %v", got.NextFireAt)
	}
	// Cancelled timers never fire.
	if err := st.CancelTimer(ctx, cron.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.CancelTimer(ctx, cron.ID); err != store.ErrConflict {
		t.Fatalf("second cancel: %v", err)
	}
	if n := fire(first.Add(30 * 24 * time.Hour)); n != 0 {
		t.Fatalf("cancelled cron fired %d", n)
	}
	if list, err := st.ListTimers(ctx, proj.ID, true); err != nil || len(list) != 0 {
		t.Fatalf("active timers: %+v %v", list, err)
	}
	if list, err := st.ListTimers(ctx, proj.ID, false); err != nil || len(list) != 2 {
		t.Fatalf("all timers: %+v %v", list, err)
	}
	// A stored cron that no longer parses is cancelled after firing rather
	// than retried every tick.
	broken := create(scheduler.TimerSpec{Cron: "*/5 * * * *"}, base)
	if _, err := pool.Exec(ctx, `UPDATE timers SET cron_expr = 'nonsense' WHERE id = $1`, broken.ID); err != nil {
		t.Fatal(err)
	}
	if n := fire(broken.NextFireAt.Add(time.Second)); n != 1 {
		t.Fatalf("broken cron fired %d", n)
	}
	if got, _ := st.GetTimer(ctx, broken.ID); got.Status != model.TimerCancelled {
		t.Fatalf("broken cron: %+v", got)
	}

	// ── schedules: timer.fired {schedule_id}, once per firing ──
	sc, err := st.CreateSchedule(ctx, model.Schedule{
		ProjectID: proj.ID, Name: "daily", CronExpr: "0 9 * * *", Timezone: "UTC",
		AssumedRole: "worker", Backend: "qwen:high", PromptTemplate: "x", OverlapPolicy: "forbid", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	for i := 0; i < 2; i++ {
		inserted, err := st.EmitScheduleFired(ctx, sc, at, at.Add(5*time.Second))
		if err != nil || inserted != (i == 0) {
			t.Fatalf("EmitScheduleFired #%d: inserted=%v err=%v", i, inserted, err)
		}
	}
	sfs := firings(events.ScheduleSubject(sc.ID))
	if len(sfs) != 1 || sfs[0].data.ScheduleID != sc.ID || sfs[0].data.TimerID != "" || !sfs[0].data.ScheduledAt.Equal(at) || sfs[0].projectID != proj.ID {
		t.Fatalf("schedule timer.fired: %+v", sfs)
	}

	// ── wait_for_event with only `after` is a sleep ──
	matcher := subscriptions.NewMatcher(pool, subscriptions.WakeAction{})
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: proj.ID, Title: "sleeps", Status: model.StatusReady, SourceTrust: model.TrustInternal})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &tk.ID, AssumedRole: "worker", Backend: "qwen:high", Prompt: "x", Status: model.RunWorking})
	if err != nil {
		t.Fatal(err)
	}
	caller := auth.Caller{
		Principal: principal, Role: model.VirtualRole{Name: "worker"},
		ProjectScope: []string{proj.Slug}, SessionRef: model.RunSessionRef(run.ID),
	}
	mcpSrv := mcp.NewServer(st, nil, lc, nil, "https://project.example")
	callTool := func(name string, args map[string]any) (bool, string, map[string]any) {
		t.Helper()
		rawArgs, _ := json.Marshal(args)
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, rawArgs)
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		mcpSrv.HTTPHandler().ServeHTTP(rec, req.WithContext(auth.WithCaller(req.Context(), caller)))
		var rpc struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &rpc); err != nil {
			t.Fatalf("MCP response: %v (%s)", err, rec.Body.String())
		}
		text := ""
		if len(rpc.Result.Content) > 0 {
			text = rpc.Result.Content[0].Text
		}
		var out map[string]any
		if !rpc.Result.IsError {
			_ = json.Unmarshal([]byte(text), &out)
		}
		return rpc.Result.IsError, text, out
	}

	// Only after is not "no filter": it parks.
	isErr, text, parked := callTool("wait_for_event", map[string]any{"after": "10m"})
	if isErr || parked["parked"] != true {
		t.Fatalf("sleep did not park: err=%v %s", isErr, text)
	}
	subID, _ := parked["subscription_id"].(string)
	timerID, _ := parked["timer_id"].(string)
	if subID == "" || timerID == "" || parked["sleep_until"] == nil {
		t.Fatalf("sleep response: %s", text)
	}
	sleepTimer, err := st.GetTimer(ctx, timerID)
	if err != nil || sleepTimer.RunID != run.ID || sleepTimer.TicketID != tk.ID || sleepTimer.Kind != model.TimerOnce {
		t.Fatalf("sleep timer: %+v %v", sleepTimer, err)
	}
	if d := time.Until(*sleepTimer.NextFireAt); d < 9*time.Minute || d > 11*time.Minute {
		t.Fatalf("sleep timer fires in %v, want ~10m", d)
	}
	sub, err := st.GetSubscription(ctx, subID)
	if err != nil || sub.Filter.Subject != events.TimerSubject(timerID) || sub.ExpiresAt.Before(*sleepTimer.NextFireAt) {
		t.Fatalf("sleep subscription: %+v %v", sub, err)
	}
	if err := st.UpdateRunStatus(ctx, run.ID, model.RunIdle, "t", "proj-sleep", 1, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetRun(ctx, run.ID); got.Status != model.RunWaiting || !strings.HasPrefix(got.WaitingOn, "sleep until ") {
		t.Fatalf("sleeping run: status=%s waiting_on=%q", got.Status, got.WaitingOn)
	}
	// Not due yet: nothing fires and the run keeps sleeping.
	fire(time.Now())
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetRun(ctx, run.ID); got.Status != model.RunWaiting {
		t.Fatalf("run woke early: %s", got.Status)
	}
	// The timer comes due: timer.fired wakes the run.
	if n := fire(sleepTimer.NextFireAt.Add(time.Second)); n != 1 {
		t.Fatalf("sleep timer fired %d", n)
	}
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	if sub, _ := st.GetSubscription(ctx, subID); sub.Status != subscriptions.StatusFired {
		t.Fatalf("sleep subscription after timer: %+v", sub)
	}
	if got, _ := st.GetRun(ctx, run.ID); got.Status != model.RunWaking {
		t.Fatalf("sleep did not wake the run: %s", got.Status)
	}
	steer, err := st.ListRunSteering(ctx, run.ID)
	if err != nil || len(steer) != 1 || steer[0].Kind != model.SteeringKindWake || !strings.Contains(steer[0].Message, events.TypeTimerFired) {
		t.Fatalf("sleep wake: %+v %v", steer, err)
	}
	if fs := firings(events.TimerSubject(timerID)); len(fs) != 1 || fs[0].runID != run.ID {
		t.Fatalf("sleep timer.fired: %+v", fs)
	}

	// A sleep with an event filter is refused; cancel_wait stops the timer.
	if isErr, text, _ := callTool("wait_for_event", map[string]any{"after": "5m", "types": []string{"github.push"}}); !isErr || !strings.Contains(text, "timeout") {
		t.Fatalf("after with a filter: err=%v %s", isErr, text)
	}
	if isErr, text, _ := callTool("wait_for_event", map[string]any{}); !isErr || !strings.Contains(text, "after") {
		t.Fatalf("empty wait: err=%v %s", isErr, text)
	}
	isErr, text, parked = callTool("wait_for_event", map[string]any{"after": "1h", "note": "nap"})
	if isErr || parked["parked"] != true {
		t.Fatalf("second sleep: err=%v %s", isErr, text)
	}
	timer2, _ := parked["timer_id"].(string)
	if isErr, text, _ := callTool("cancel_wait", map[string]any{}); isErr {
		t.Fatalf("cancel_wait: %s", text)
	}
	if got, _ := st.GetTimer(ctx, timer2); got.Status != model.TimerCancelled {
		t.Fatalf("cancelled sleep's timer: %+v", got)
	}
}
