package config

import (
	"testing"
	"time"
)

func TestEventRetentionFromEnv(t *testing.T) {
	cases := []struct {
		env  string
		want time.Duration
	}{
		{"", 30 * 24 * time.Hour},
		{"12h", 12 * time.Hour},
		{"7d", 7 * 24 * time.Hour},
		{"14", 14 * 24 * time.Hour},
		{"nonsense", 30 * 24 * time.Hour},
		{"-1d", 30 * 24 * time.Hour},
	}
	for _, tc := range cases {
		t.Setenv("PROJECTS_EVENT_RETENTION", tc.env)
		if got := EventRetentionFromEnv(); got != tc.want {
			t.Errorf("EventRetentionFromEnv(%q) = %v, want %v", tc.env, got, tc.want)
		}
	}
}

func TestLoadServerWebhookRecoveryMaxAttempts(t *testing.T) {
	cases := []struct {
		env  string
		want int
	}{
		{"", 5},
		{"3", 3},
		{"0", 5},
		{"-2", 5},
		{"not-a-number", 5},
	}
	for _, tc := range cases {
		t.Setenv("PROJECTS_WEBHOOK_RECOVERY_MAX_ATTEMPTS", tc.env)
		if got := LoadServer().WebhookRecoveryMaxAttempts; got != tc.want {
			t.Errorf("PROJECTS_WEBHOOK_RECOVERY_MAX_ATTEMPTS=%q: got %d, want %d", tc.env, got, tc.want)
		}
	}
}

func TestLoadServerOrchestratorMaxDispatches(t *testing.T) {
	cases := []struct {
		env  string
		want int
	}{
		{"", 6},
		{"3", 3},
		{"8", 8},
		{"0", 6},
		{"-1", 6},
		{"not-a-number", 6},
	}
	for _, tc := range cases {
		t.Setenv("PROJECTS_ORCHESTRATOR_MAX_DISPATCHES", tc.env)
		if got := LoadServer().OrchestratorMaxDispatches; got != tc.want {
			t.Errorf("PROJECTS_ORCHESTRATOR_MAX_DISPATCHES=%q: got %d, want %d", tc.env, got, tc.want)
		}
	}
}

func TestLoadServerConflictDefaults(t *testing.T) {
	t.Setenv("PROJECTS_ORCHESTRATOR_MAX_CONFLICT_FIXES", "")
	t.Setenv("PROJECTS_CONFLICT_SETTLE_AFTER", "")
	cfg := LoadServer()
	if cfg.OrchestratorMaxConflictFixes != 2 {
		t.Errorf("OrchestratorMaxConflictFixes = %d, want 2", cfg.OrchestratorMaxConflictFixes)
	}
	if cfg.ConflictSettleAfter != 30*time.Minute {
		t.Errorf("ConflictSettleAfter = %v, want 30m", cfg.ConflictSettleAfter)
	}
	t.Setenv("PROJECTS_ORCHESTRATOR_MAX_CONFLICT_FIXES", "4")
	t.Setenv("PROJECTS_CONFLICT_SETTLE_AFTER", "10m")
	cfg = LoadServer()
	if cfg.OrchestratorMaxConflictFixes != 4 || cfg.ConflictSettleAfter != 10*time.Minute {
		t.Errorf("overrides: max=%d settle=%v", cfg.OrchestratorMaxConflictFixes, cfg.ConflictSettleAfter)
	}
}
