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

func TestLoadServerArmAutoMerge(t *testing.T) {
	cases := []struct {
		env  string
		want bool
	}{
		{"", false},
		{"off", false},
		{"on", true},
		{"true", true},
		{"1", true},
		{"nonsense", false},
	}
	for _, tc := range cases {
		t.Setenv("PROJECTS_ARM_AUTO_MERGE", tc.env)
		if got := LoadServer().ArmAutoMerge; got != tc.want {
			t.Errorf("PROJECTS_ARM_AUTO_MERGE=%q: ArmAutoMerge = %v, want %v", tc.env, got, tc.want)
		}
	}
}

func TestLoadRunnerWebhookRecovery(t *testing.T) {
	t.Setenv("PROJECTS_WEBHOOK_RECOVERY", "")
	t.Setenv("PROJECTS_WEBHOOK_RECOVERY_INTERVAL", "")
	cfg := LoadRunner()
	if !cfg.WebhookRecovery {
		t.Error("WebhookRecovery default = false, want true")
	}
	if cfg.WebhookRecoveryInterval != 5*time.Minute {
		t.Errorf("WebhookRecoveryInterval default = %v, want 5m", cfg.WebhookRecoveryInterval)
	}

	t.Setenv("PROJECTS_WEBHOOK_RECOVERY", "off")
	t.Setenv("PROJECTS_WEBHOOK_RECOVERY_INTERVAL", "90s")
	cfg = LoadRunner()
	if cfg.WebhookRecovery {
		t.Error("PROJECTS_WEBHOOK_RECOVERY=off: WebhookRecovery = true, want false")
	}
	if cfg.WebhookRecoveryInterval != 90*time.Second {
		t.Errorf("WebhookRecoveryInterval override = %v, want 90s", cfg.WebhookRecoveryInterval)
	}

	t.Setenv("PROJECTS_WEBHOOK_RECOVERY", "on")
	t.Setenv("PROJECTS_WEBHOOK_RECOVERY_INTERVAL", "nonsense")
	cfg = LoadRunner()
	if !cfg.WebhookRecovery {
		t.Error("PROJECTS_WEBHOOK_RECOVERY=on: WebhookRecovery = false, want true")
	}
	if cfg.WebhookRecoveryInterval != 5*time.Minute {
		t.Errorf("invalid WebhookRecoveryInterval = %v, want default 5m", cfg.WebhookRecoveryInterval)
	}

	for _, invalid := range []string{"0", "-3m", "5"} {
		t.Setenv("PROJECTS_WEBHOOK_RECOVERY_INTERVAL", invalid)
		if got := LoadRunner().WebhookRecoveryInterval; got != 5*time.Minute {
			t.Errorf("PROJECTS_WEBHOOK_RECOVERY_INTERVAL=%q: got %v, want 5m", invalid, got)
		}
	}
}

func TestLoadRunnerMaxRuntime(t *testing.T) {
	t.Setenv("PROJECTS_RUN_WORKER_MAX", "")
	t.Setenv("PROJECTS_RUN_ORCHESTRATOR_MAX", "")
	cfg := LoadRunner()
	if cfg.WorkerMaxRuntime != 24*time.Hour {
		t.Errorf("WorkerMaxRuntime default = %v, want 24h", cfg.WorkerMaxRuntime)
	}
	if cfg.OrchestratorMaxRuntime != 30*time.Minute {
		t.Errorf("OrchestratorMaxRuntime default = %v, want 30m", cfg.OrchestratorMaxRuntime)
	}

	t.Setenv("PROJECTS_RUN_WORKER_MAX", "3h")
	t.Setenv("PROJECTS_RUN_ORCHESTRATOR_MAX", "45m")
	cfg = LoadRunner()
	if cfg.WorkerMaxRuntime != 3*time.Hour {
		t.Errorf("WorkerMaxRuntime override = %v, want 3h", cfg.WorkerMaxRuntime)
	}
	if cfg.OrchestratorMaxRuntime != 45*time.Minute {
		t.Errorf("OrchestratorMaxRuntime override = %v, want 45m", cfg.OrchestratorMaxRuntime)
	}

	for _, invalid := range []string{"0", "-1h", "nonsense"} {
		t.Setenv("PROJECTS_RUN_WORKER_MAX", invalid)
		if got := LoadRunner().WorkerMaxRuntime; got != 24*time.Hour {
			t.Errorf("PROJECTS_RUN_WORKER_MAX=%q: got %v, want 24h", invalid, got)
		}
	}
}

func TestLoadRunnerWakeCompact(t *testing.T) {
	t.Setenv("PROJECTS_WAKE_COMPACT_MIN_TOKENS", "")
	t.Setenv("PROJECTS_WAKE_COMPACT_TIMEOUT", "")
	cfg := LoadRunner()
	if cfg.WakeCompactMinTokens != 20000 || cfg.WakeCompactTimeout != time.Minute {
		t.Fatalf("defaults: min tokens %d, timeout %v", cfg.WakeCompactMinTokens, cfg.WakeCompactTimeout)
	}
	t.Setenv("PROJECTS_WAKE_COMPACT_MIN_TOKENS", "50000")
	t.Setenv("PROJECTS_WAKE_COMPACT_TIMEOUT", "90s")
	cfg = LoadRunner()
	if cfg.WakeCompactMinTokens != 50000 || cfg.WakeCompactTimeout != 90*time.Second {
		t.Fatalf("overrides: min tokens %d, timeout %v", cfg.WakeCompactMinTokens, cfg.WakeCompactTimeout)
	}
}
