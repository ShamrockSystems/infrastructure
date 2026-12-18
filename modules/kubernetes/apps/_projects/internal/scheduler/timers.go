package scheduler

// Timers (INFRA-37-F): one-shot and cron timers that emit timer.fired into
// the event log, for waits and (later) orchestration triggers. Cron timers
// reuse this package's cron evaluation (cron.go), with the same timezone and
// nth_weekday semantics as schedules. The store does the firing
// transactionally (store.FireDueTimers); this file validates specs and
// computes firings, and the scheduler's timer tick (every TimerTick) drives
// it, independently of the 20 s schedule tick so a short sleep wakes close to
// its deadline.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
)

// TimerTick is how often due timers are fired. Together with the
// subscriptions matcher's 5 s poll (it is also woken by NOTIFY at once), a
// timer reaches a waiting run within about 5 s of its time.
const TimerTick = 5 * time.Second

// MinTimerAfter is the shortest relative timer accepted: below one tick it
// would only be rounded up anyway.
const MinTimerAfter = time.Second

// TimerSpec is a requested timer: exactly one of At (absolute), After
// (relative to now) or Cron (recurring, with optional NthWeekday and
// Timezone).
type TimerSpec struct {
	At         *time.Time
	After      time.Duration
	Cron       string
	NthWeekday *model.NthWeekday
	Timezone   string
}

// PlanTimer validates spec and returns the timer to store, with Kind,
// CronExpr, Timezone and NextFireAt set; the caller fills ownership fields.
func PlanTimer(spec TimerSpec, now time.Time) (model.Timer, error) {
	now = now.UTC()
	cron := strings.TrimSpace(spec.Cron)
	set := 0
	if spec.At != nil {
		set++
	}
	if spec.After != 0 {
		set++
	}
	if cron != "" {
		set++
	}
	if set != 1 {
		return model.Timer{}, errors.New("timer: give exactly one of at, after or cron")
	}
	if cron == "" && (spec.NthWeekday != nil || strings.TrimSpace(spec.Timezone) != "") {
		return model.Timer{}, errors.New("timer: nth_weekday and timezone apply to cron timers only")
	}
	switch {
	case spec.At != nil:
		at := spec.At.UTC()
		return model.Timer{Kind: model.TimerOnce, Timezone: "UTC", NextFireAt: &at}, nil
	case spec.After != 0:
		if spec.After < MinTimerAfter {
			return model.Timer{}, fmt.Errorf("timer: after must be at least %s", MinTimerAfter)
		}
		at := now.Add(spec.After)
		return model.Timer{Kind: model.TimerOnce, Timezone: "UTC", NextFireAt: &at}, nil
	}
	tz := strings.TrimSpace(spec.Timezone)
	if tz == "" {
		tz = "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return model.Timer{}, fmt.Errorf("timer: unknown timezone %q", tz)
	}
	if n := spec.NthWeekday; n != nil {
		if n.Nth < 1 || n.Nth > 5 || n.Weekday < 0 || n.Weekday > 6 {
			return model.Timer{}, errors.New("timer: nth_weekday needs nth 1..5 and weekday 0..6 (0 = Sunday)")
		}
	}
	if _, err := ParseCron(cron); err != nil {
		return model.Timer{}, fmt.Errorf("timer: %w", err)
	}
	next, err := NextAfter(cron, spec.NthWeekday, tz, now)
	if err != nil {
		return model.Timer{}, fmt.Errorf("timer: %w", err)
	}
	return model.Timer{Kind: model.TimerCron, CronExpr: cron, NthWeekday: spec.NthWeekday, Timezone: tz, NextFireAt: &next}, nil
}

// NextTimerFiring is store.TimerNext: a one-shot timer ends after firing; a
// cron timer's next firing is computed from now, so firings missed while
// the server was down collapse into the one that just fired (as schedules
// do).
func NextTimerFiring(t model.Timer, now time.Time) (*time.Time, error) {
	if t.Kind != model.TimerCron {
		return nil, nil
	}
	next, err := NextAfter(t.CronExpr, t.NthWeekday, t.Timezone, now)
	if err != nil {
		return nil, err
	}
	return &next, nil
}

// fireTimers fires due timers. Concurrent callers (a second replica) are
// safe: each firing locks its row with SKIP LOCKED and is deduped.
func (s *Scheduler) fireTimers(ctx context.Context) {
	if s.store == nil {
		return
	}
	n, err := s.store.FireDueTimers(ctx, s.currentTime().UTC(), NextTimerFiring)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("scheduler: firing timers failed", "err", err)
		}
		return
	}
	if n > 0 {
		slog.Info("scheduler: fired timers", "count", n)
	}
}
