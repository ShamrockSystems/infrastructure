package scheduler

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
)

type CronSpec struct {
	minutes  [60]bool
	hours    [24]bool
	dom      [32]bool // 1..31
	months   [13]bool // 1..12
	dow      [7]bool  // 0..6 (Sunday=0)
	domWild  bool
	dowWild  bool
}

func ParseCron(expr string) (CronSpec, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return CronSpec{}, fmt.Errorf("expected 5 cron fields, got %d", len(fields))
	}
	var spec CronSpec
	if err := parseField(fields[0], 0, 59, spec.minutes[:]); err != nil {
		return CronSpec{}, fmt.Errorf("minute: %w", err)
	}
	if err := parseField(fields[1], 0, 23, spec.hours[:]); err != nil {
		return CronSpec{}, fmt.Errorf("hour: %w", err)
	}
	spec.domWild = fields[2] == "*"
	if err := parseField(fields[2], 1, 31, spec.dom[:]); err != nil {
		return CronSpec{}, fmt.Errorf("day-of-month: %w", err)
	}
	if err := parseField(fields[3], 1, 12, spec.months[:]); err != nil {
		return CronSpec{}, fmt.Errorf("month: %w", err)
	}
	spec.dowWild = fields[4] == "*"
	if err := parseDOW(fields[4], spec.dow[:]); err != nil {
		return CronSpec{}, fmt.Errorf("day-of-week: %w", err)
	}
	return spec, nil
}

func parseField(f string, min, max int, out []bool) error {
	for _, part := range strings.Split(f, ",") {
		step := 1
		if s, st, ok := strings.Cut(part, "/"); ok {
			n, err := strconv.Atoi(st)
			if err != nil || n <= 0 {
				return fmt.Errorf("bad step %q", part)
			}
			step = n
			part = s
		}
		lo, hi := min, max
		if part != "*" {
			if a, b, ok := strings.Cut(part, "-"); ok {
				var err error
				lo, err = strconv.Atoi(a)
				if err != nil {
					return err
				}
				hi, err = strconv.Atoi(b)
				if err != nil {
					return err
				}
			} else {
				v, err := strconv.Atoi(part)
				if err != nil {
					return err
				}
				lo, hi = v, v
			}
		}
		if lo < min || hi > max || lo > hi {
			return fmt.Errorf("range out of bounds [%d..%d]: %q", min, max, part)
		}
		for i := lo; i <= hi; i += step {
			out[i] = true
		}
	}
	return nil
}

func parseDOW(f string, out []bool) error {
	var raw [8]bool
	if err := parseField(f, 0, 7, raw[:]); err != nil {
		return err
	}
	for i := 0; i < 7; i++ {
		out[i] = raw[i]
	}
	if raw[7] {
		out[0] = true
	}
	return nil
}

func (c CronSpec) Matches(t time.Time, nth *model.NthWeekday) bool {
	if !c.minutes[t.Minute()] || !c.hours[t.Hour()] || !c.months[int(t.Month())] {
		return false
	}
	domMatch := c.dom[t.Day()]
	dowMatch := c.dow[int(t.Weekday())]
	var dayOK bool
	switch {
	case c.domWild && c.dowWild:
		dayOK = true
	case c.domWild:
		dayOK = dowMatch
	case c.dowWild:
		dayOK = domMatch
	default:
		// Standard cron ORs dom and dow when both are restricted.
		dayOK = domMatch || dowMatch
	}
	if !dayOK {
		return false
	}
	if nth != nil && nth.Nth > 0 {
		if int(t.Weekday()) != nth.Weekday {
			return false
		}
		nthOfMonth := (t.Day()-1)/7 + 1
		if nthOfMonth != nth.Nth {
			return false
		}
	}
	return true
}

// NextAfter computes the next run strictly after `from` (minute precision), bounded to 400 days.
func NextAfter(expr string, nth *model.NthWeekday, tz string, from time.Time) (time.Time, error) {
	spec, err := ParseCron(expr)
	if err != nil {
		return time.Time{}, err
	}
	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "" {
		loc = time.UTC
	}
	t := from.In(loc).Truncate(time.Minute).Add(time.Minute)
	limit := t.Add(400 * 24 * time.Hour)
	for !t.After(limit) {
		if spec.Matches(t, nth) {
			return t.UTC(), nil
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}, fmt.Errorf("no matching run within 400 days for %q", expr)
}
