package model

import (
	"strings"
	"testing"
	"time"
)

func TestGroupWebhookDeliveries(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	obs := []WebhookDeliveryObservation{
		{GUID: "g1", DeliveryID: 10, DeliveredAt: now.Add(-3 * time.Hour), Status: "failed", StatusCode: 500, Event: "push"},
		{GUID: "g1", DeliveryID: 11, DeliveredAt: now.Add(-2 * time.Hour), Status: "timeout", StatusCode: 0, Event: "push"},
		{GUID: "g2", DeliveryID: 20, DeliveredAt: now.Add(-3 * time.Hour), Status: "failed", StatusCode: 502, Event: "pull_request", Action: "opened"},
		{GUID: "g2", DeliveryID: 21, DeliveredAt: now.Add(-1 * time.Hour), Status: "OK", StatusCode: 202, Event: "pull_request", Action: "opened"},
		{GUID: "g3", DeliveryID: 30, DeliveredAt: now.Add(-4 * time.Hour), Status: "OK", StatusCode: 202, Event: "check_run"},
		{GUID: " g4 ", DeliveryID: 40, Status: "failed", StatusCode: 500},
		{GUID: "", DeliveryID: 50, Status: "failed"},
	}
	got := GroupWebhookDeliveries(obs)
	if len(got) != 4 {
		t.Fatalf("groups = %d (%+v), want 4", len(got), got)
	}
	byGUID := map[string]WebhookDeliveryGroup{}
	for _, g := range got {
		byGUID[g.GUID] = g
	}
	g1 := byGUID["g1"]
	if g1.Recovered || g1.Observation.DeliveryID != 11 || g1.Observation.Status != "timeout" ||
		!g1.EarliestDeliveredAt.Equal(now.Add(-3*time.Hour)) {
		t.Fatalf("g1 = %+v", g1)
	}
	g2 := byGUID["g2"]
	if !g2.Recovered || g2.Observation.DeliveryID != 21 || g2.Observation.Status != "OK" {
		t.Fatalf("g2 = %+v", g2)
	}
	if g3 := byGUID["g3"]; !g3.Recovered || g3.Observation.DeliveryID != 30 {
		t.Fatalf("g3 = %+v", g3)
	}
	if g4, ok := byGUID["g4"]; !ok || g4.Recovered || g4.Observation.DeliveryID != 40 {
		t.Fatalf("trimmed g4 = %+v (present %v)", g4, ok)
	}

	// Any OK entry recovers, even if a failed entry has a higher id.
	mixed := GroupWebhookDeliveries([]WebhookDeliveryObservation{
		{GUID: "m", DeliveryID: 99, Status: "failed"},
		{GUID: "m", DeliveryID: 5, Status: "OK"},
	})
	if len(mixed) != 1 || !mixed[0].Recovered || mixed[0].Observation.DeliveryID != 5 {
		t.Fatalf("mixed = %+v", mixed)
	}
}

func TestWebhookRecoveryBackoff(t *testing.T) {
	cases := []struct {
		attempts int
		want     time.Duration
	}{
		{0, 2 * time.Minute},
		{1, 2 * time.Minute},
		{2, 4 * time.Minute},
		{3, 8 * time.Minute},
		{4, 16 * time.Minute},
		{5, 30 * time.Minute},
		{6, 30 * time.Minute},
		{100, 30 * time.Minute},
	}
	for _, tc := range cases {
		if got := WebhookRecoveryBackoff(tc.attempts); got != tc.want {
			t.Errorf("WebhookRecoveryBackoff(%d) = %v, want %v", tc.attempts, got, tc.want)
		}
	}
}

func TestWebhookDeliveryNotBefore(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	watermark := now.Add(-2 * time.Hour)
	oldest := now.Add(-5 * time.Hour)

	if got := WebhookDeliveryNotBefore(now, &watermark, &oldest); !got.Equal(oldest) {
		t.Fatalf("oldest unresolved = %v, want %v", got, oldest)
	}
	if got := WebhookDeliveryNotBefore(now, &watermark, nil); !got.Equal(watermark.Add(-WebhookRecoveryOverlap)) {
		t.Fatalf("watermark-overlap = %v, want %v", got, watermark.Add(-WebhookRecoveryOverlap))
	}
	if got := WebhookDeliveryNotBefore(now, nil, nil); !got.Equal(now.Add(-WebhookRecoveryLookback)) {
		t.Fatalf("first-run lookback = %v, want %v", got, now.Add(-WebhookRecoveryLookback))
	}
}

func TestSelectDueWebhookDeliveries(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Minute)
	future := now.Add(time.Minute)
	recoveredAt := now.Add(-time.Hour)
	abandonedAt := now.Add(-time.Hour)

	rows := []WebhookDelivery{
		{GUID: "future", Attempts: 0, FirstSeenAt: now.Add(-time.Hour), NextAttemptAt: &future},
		{GUID: "exhausted", Attempts: 5, FirstSeenAt: now.Add(-time.Hour), NextAttemptAt: &past},
		{GUID: "recovered", Attempts: 0, FirstSeenAt: now.Add(-time.Hour), NextAttemptAt: &past, RecoveredAt: &recoveredAt},
		{GUID: "abandoned", Attempts: 0, FirstSeenAt: now.Add(-time.Hour), NextAttemptAt: &past, AbandonedAt: &abandonedAt},
		{GUID: "newer", Attempts: 0, FirstSeenAt: now.Add(-30 * time.Minute), NextAttemptAt: &past},
		{GUID: "older", Attempts: 0, FirstSeenAt: now.Add(-2 * time.Hour), NextAttemptAt: &past},
		{GUID: "nil-next", Attempts: 0, FirstSeenAt: now.Add(-3 * time.Hour)},
	}
	due, exhausted := SelectDueWebhookDeliveries(rows, now, 5, 10)
	if len(exhausted) != 1 || exhausted[0].GUID != "exhausted" {
		t.Fatalf("exhausted = %+v", exhausted)
	}
	if len(due) != 2 || due[0].GUID != "older" || due[1].GUID != "newer" {
		t.Fatalf("due = %+v, want [older newer]", due)
	}

	// Default max attempts (5) and per-scan cap, oldest failed first.
	var many []WebhookDelivery
	for i := 0; i < 25; i++ {
		ts := now.Add(-time.Duration(100-i) * time.Minute)
		many = append(many, WebhookDelivery{
			GUID:          "g-" + string(rune('a'+i%26)),
			FirstSeenAt:   ts,
			NextAttemptAt: &past,
		})
	}
	many = append(many, WebhookDelivery{GUID: "at-cap", Attempts: DefaultWebhookRecoveryMaxAttempts, FirstSeenAt: now.Add(-4 * time.Hour), NextAttemptAt: &past})
	due, exhausted = SelectDueWebhookDeliveries(many, now, 0, 0)
	if len(due) != WebhookRecoveryActionCap {
		t.Fatalf("capped due = %d, want %d", len(due), WebhookRecoveryActionCap)
	}
	if !due[0].FirstSeenAt.Equal(now.Add(-100*time.Minute)) ||
		!due[len(due)-1].FirstSeenAt.Equal(now.Add(-(100-WebhookRecoveryActionCap+1)*time.Minute)) {
		t.Fatalf("selection order not oldest first: first %v last %v", due[0].FirstSeenAt, due[len(due)-1].FirstSeenAt)
	}
	if len(exhausted) != 1 || exhausted[0].GUID != "at-cap" {
		t.Fatalf("default cap exhaustion = %+v", exhausted)
	}
}

func TestWebhookDeliveryExpired(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		firstSeen time.Time
		retention time.Duration
		want      bool
	}{
		{"zero", time.Time{}, WebhookRecoveryRetention, false},
		{"29 days", now.Add(-29 * 24 * time.Hour), WebhookRecoveryRetention, false},
		{"31 days", now.Add(-31 * 24 * time.Hour), WebhookRecoveryRetention, true},
		{"custom retention", now.Add(-2 * time.Hour), time.Hour, true},
	}
	for _, tc := range cases {
		if got := WebhookDeliveryExpired(tc.firstSeen, now, tc.retention); got != tc.want {
			t.Errorf("%s: expired = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestWebhookRecoveryOutcomeHelpers(t *testing.T) {
	if !WebhookRecoveryRateLimited(429, "") || !WebhookRecoveryRateLimited(403, "") ||
		!WebhookRecoveryRateLimited(500, "secondary rate limit") {
		t.Fatal("rate limit statuses not recognized")
	}
	if WebhookRecoveryRateLimited(500, "boom") {
		t.Fatal("ordinary 500 treated as rate limit")
	}
	if got := WebhookRecoveryAbandonHTTP(404); got != WebhookAbandonHTTP404 {
		t.Fatalf("404 reason = %q", got)
	}
	if got := WebhookRecoveryAbandonHTTP(422); got != WebhookAbandonHTTP422 {
		t.Fatalf("422 reason = %q", got)
	}
	if got := WebhookRecoveryAbandonHTTP(429); got != "" {
		t.Fatalf("429 abandon reason = %q", got)
	}
	if !WebhookRecoveryAccepted(202, "") || WebhookRecoveryAccepted(202, "timeout") ||
		WebhookRecoveryAccepted(500, "") {
		t.Fatal("accepted helper wrong")
	}
}

func TestWebhookHookHealthHelpers(t *testing.T) {
	if got := MissingWebhookEvents([]string{"push", "check_run", "check_suite", "pull_request"}); len(got) != 0 {
		t.Fatalf("complete hook missing = %v", got)
	}
	if got := MissingWebhookEvents([]string{" Push ", "CHECK_RUN"}); len(got) != 1 || got[0] != "check_suite" {
		t.Fatalf("trimmed/case-insensitive missing = %v, want [check_suite]", got)
	}
	if got := MissingWebhookEvents([]string{"push", "check_run"}); len(got) != 1 || got[0] != "check_suite" {
		t.Fatalf("missing = %v, want [check_suite]", got)
	}
	if got := MissingWebhookEvents([]string{"*"}); len(got) != 0 {
		t.Fatalf("wildcard missing = %v", got)
	}
	if got := MissingWebhookEvents(nil); len(got) != len(WebhookRequiredEvents) {
		t.Fatalf("nil events missing = %v, want all required", got)
	}

	reason := WebhookMissingEventsReason([]string{"check_run", "check_suite"})
	if !strings.HasPrefix(reason, WebhookHealthReasonPrefix) ||
		!strings.Contains(reason, "check_run, check_suite") {
		t.Fatalf("reason = %q", reason)
	}
	if got := WebhookMissingEventsReason(nil); got != "" {
		t.Fatalf("healthy reason = %q, want empty", got)
	}
	note := WebhookMissingEventsNote([]string{"push", "check_suite"})
	if !strings.Contains(note, "missing required events: push, check_suite") ||
		strings.Contains(note, "secret") || strings.Contains(note, "payload") {
		t.Fatalf("note = %q", note)
	}
	if got := WebhookMissingEventsNote(nil); got != "" {
		t.Fatalf("healthy note = %q, want empty", got)
	}
	if got := UnknownNoPushReason("main"); !strings.Contains(got, "no push to main") || !strings.Contains(got, "no backfill") {
		t.Fatalf("UnknownNoPushReason = %q", got)
	}
}
