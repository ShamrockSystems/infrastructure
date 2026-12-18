package scheduler

import (
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
)

func TestPlanTimerOneShot(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	at := time.Date(2026, 12, 18, 3, 0, 0, 0, time.FixedZone("x", 3600))

	got, err := PlanTimer(TimerSpec{At: &at}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != model.TimerOnce || !got.NextFireAt.Equal(at) || got.NextFireAt.Location() != time.UTC {
		t.Fatalf("at: %+v", got)
	}

	got, err = PlanTimer(TimerSpec{After: 90 * time.Second}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != model.TimerOnce || !got.NextFireAt.Equal(now.Add(90*time.Second)) {
		t.Fatalf("after: %+v", got)
	}
	if next, err := NextTimerFiring(got, now.Add(2*time.Minute)); err != nil || next != nil {
		t.Fatalf("a one-shot timer ends after firing: next=%v err=%v", next, err)
	}
}

func TestPlanTimerCronWithTimezoneAndNthWeekday(t *testing.T) {
	// Thursday 2026-12-17 09:00 UTC = 04:00 in New York.
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	ny, _ := time.LoadLocation("America/New_York")

	got, err := PlanTimer(TimerSpec{Cron: "0 10 * * *", Timezone: "America/New_York"}, now)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 17, 10, 0, 0, 0, ny)
	if got.Kind != model.TimerCron || got.CronExpr != "0 10 * * *" || got.Timezone != "America/New_York" || !got.NextFireAt.Equal(want) {
		t.Fatalf("cron: %+v want %v", got, want)
	}

	// Second Tuesday of the month at 10:00 New York: 2027-01-12.
	nth := &model.NthWeekday{Weekday: 2, Nth: 2}
	got, err = PlanTimer(TimerSpec{Cron: "0 10 * * 2", NthWeekday: nth, Timezone: "America/New_York"}, now)
	if err != nil {
		t.Fatal(err)
	}
	want = time.Date(2027, 1, 12, 10, 0, 0, 0, ny)
	if !got.NextFireAt.Equal(want) {
		t.Fatalf("nth weekday: next %v want %v", got.NextFireAt, want)
	}
	next, err := NextTimerFiring(got, want)
	if err != nil {
		t.Fatal(err)
	}
	if want2 := time.Date(2027, 2, 9, 10, 0, 0, 0, ny); !next.Equal(want2) {
		t.Fatalf("following nth weekday: %v want %v", next, want2)
	}

	// Empty timezone means UTC for timers (schedules default to New York in
	// their table; a timer is explicit).
	got, err = PlanTimer(TimerSpec{Cron: "30 9 * * *"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Timezone != "UTC" || !got.NextFireAt.Equal(time.Date(2026, 12, 17, 9, 30, 0, 0, time.UTC)) {
		t.Fatalf("utc default: %+v", got)
	}
}

func TestPlanTimerRejects(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	at := now.Add(time.Hour)
	cases := map[string]struct {
		spec TimerSpec
		want string
	}{
		"nothing":        {TimerSpec{}, "exactly one"},
		"two":            {TimerSpec{At: &at, After: time.Minute}, "exactly one"},
		"after and cron": {TimerSpec{After: time.Minute, Cron: "* * * * *"}, "exactly one"},
		"tiny after":     {TimerSpec{After: time.Millisecond}, "at least"},
		"negative":       {TimerSpec{After: -time.Minute}, "at least"},
		"bad cron":       {TimerSpec{Cron: "61 * * * *"}, "minute"},
		"bad tz":         {TimerSpec{Cron: "* * * * *", Timezone: "Mars/Olympus"}, "timezone"},
		"bad nth":        {TimerSpec{Cron: "* * * * *", NthWeekday: &model.NthWeekday{Weekday: 2, Nth: 6}}, "nth_weekday"},
		"tz on once":     {TimerSpec{After: time.Minute, Timezone: "UTC"}, "cron timers only"},
	}
	for name, tc := range cases {
		_, err := PlanTimer(tc.spec, now)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tc.want)
		}
	}
}
