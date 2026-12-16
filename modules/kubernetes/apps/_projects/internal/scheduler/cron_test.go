package scheduler

import (
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
)

func TestPatchTuesdaySchedule(t *testing.T) {
	// 2nd Tuesday of each month at 09:00 America/New_York.
	nth := &model.NthWeekday{Weekday: 2, Nth: 2}
	// December 2026: Dec 1 is Tuesday (1st), Dec 8 is 2nd Tuesday.
	from := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	next, err := NextAfter("0 9 * * *", nth, "America/New_York", from)
	if err != nil {
		t.Fatalf("NextAfter: %v", err)
	}
	loc, _ := time.LoadLocation("America/New_York")
	local := next.In(loc)
	if local.Year() != 2026 || local.Month() != 12 || local.Day() != 8 || local.Hour() != 9 || local.Minute() != 0 {
		t.Fatalf("expected 2026-12-08 09:00 EST, got %v", local)
	}

	// After Dec 8 09:00, next Patch Tuesday is Jan 12, 2027 (Jan 5 is 1st Tue, Jan 12 is 2nd Tue).
	next2, err := NextAfter("0 9 * * *", nth, "America/New_York", next)
	if err != nil {
		t.Fatalf("NextAfter 2: %v", err)
	}
	local2 := next2.In(loc)
	if local2.Year() != 2027 || local2.Month() != 1 || local2.Day() != 12 {
		t.Fatalf("expected 2027-01-12, got %v", local2)
	}
}

func TestStepAndRangeCron(t *testing.T) {
	from := time.Date(2026, 12, 16, 3, 10, 0, 0, time.UTC)
	next, err := NextAfter("*/15 3 * * 3", nil, "UTC", from)
	if err != nil {
		t.Fatalf("NextAfter: %v", err)
	}
	if next.Hour() != 3 || next.Minute() != 15 {
		t.Fatalf("expected 03:15 UTC, got %v", next)
	}
}
