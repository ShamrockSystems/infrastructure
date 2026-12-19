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

func TestLoadServerStackedDispatch(t *testing.T) {
	cases := []struct {
		env  string
		want bool
	}{
		{"", false},
		{"off", false},
		{"false", false},
		{"on", true},
		{"true", true},
		{"1", true},
		{"nonsense", false},
	}
	for _, tc := range cases {
		t.Setenv("PROJECTS_STACKED_DISPATCH", tc.env)
		if got := LoadServer().StackedDispatch; got != tc.want {
			t.Errorf("PROJECTS_STACKED_DISPATCH=%q: StackedDispatch = %v, want %v", tc.env, got, tc.want)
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

func TestLoadRunnerColdParkAfter(t *testing.T) {
	t.Setenv("PROJECTS_COLD_PARK_AFTER", "")
	if got := LoadRunner().ColdParkAfter; got != 30*time.Minute {
		t.Errorf("ColdParkAfter default = %v, want 30m", got)
	}
	t.Setenv("PROJECTS_COLD_PARK_AFTER", "12m")
	if got := LoadRunner().ColdParkAfter; got != 12*time.Minute {
		t.Errorf("ColdParkAfter override = %v, want 12m", got)
	}
	for _, bad := range []string{"0", "-1m", "soon"} {
		t.Setenv("PROJECTS_COLD_PARK_AFTER", bad)
		if got := LoadRunner().ColdParkAfter; got != 30*time.Minute {
			t.Errorf("ColdParkAfter(%q) = %v, want default 30m", bad, got)
		}
	}
}

func TestLoadServerCIDefaults(t *testing.T) {
	for _, k := range []string{
		"PROJECTS_CI_APP_ID", "PROJECTS_CI_FAILURE_CONFIRM", "PROJECTS_CI_NO_CHECKS_AFTER",
		"PROJECTS_CI_BUILD_STUCK_AFTER", "PROJECTS_CI_EFFECTS_STUCK_AFTER",
		"PROJECTS_CI_RECONCILE_INTERVAL", "PROJECTS_CI_HISTORY_RETENTION", "PROJECTS_CI_MAX_RUNS_PER_HEAD",
		"PROJECTS_CI_EVENT_STALE_AFTER",
	} {
		t.Setenv(k, "")
	}
	c := LoadServer()
	if c.CIAppID != 0 {
		t.Errorf("CIAppID = %d, want 0 (disabled) when unset", c.CIAppID)
	}
	if c.CIFailureConfirm != 10*time.Minute || c.CINoChecksAfter != 15*time.Minute ||
		c.CIBuildStuckAfter != 30*time.Minute || c.CIEffectsStuckAfter != time.Hour ||
		c.CIReconcileInterval != time.Minute || c.CIHistoryRetention != 7*24*time.Hour ||
		c.CIMaxRunsPerHead != 300 || c.CIEventStaleAfter != 24*time.Hour {
		t.Errorf("CI defaults = %+v", c)
	}
}

func TestLoadServerCIOverrides(t *testing.T) {
	t.Setenv("PROJECTS_CI_APP_ID", "6092523")
	t.Setenv("PROJECTS_CI_FAILURE_CONFIRM", "5m")
	t.Setenv("PROJECTS_CI_NO_CHECKS_AFTER", "20m")
	t.Setenv("PROJECTS_CI_BUILD_STUCK_AFTER", "45m")
	t.Setenv("PROJECTS_CI_EFFECTS_STUCK_AFTER", "90m")
	t.Setenv("PROJECTS_CI_RECONCILE_INTERVAL", "30s")
	t.Setenv("PROJECTS_CI_HISTORY_RETENTION", "72h")
	t.Setenv("PROJECTS_CI_MAX_RUNS_PER_HEAD", "120")
	t.Setenv("PROJECTS_CI_EVENT_STALE_AFTER", "6h")
	c := LoadServer()
	if c.CIAppID != 6092523 || c.CIFailureConfirm != 5*time.Minute || c.CINoChecksAfter != 20*time.Minute ||
		c.CIBuildStuckAfter != 45*time.Minute || c.CIEffectsStuckAfter != 90*time.Minute ||
		c.CIReconcileInterval != 30*time.Second || c.CIHistoryRetention != 72*time.Hour || c.CIMaxRunsPerHead != 120 ||
		c.CIEventStaleAfter != 6*time.Hour {
		t.Errorf("CI overrides = %+v", c)
	}
	// Invalid values fall back to the defaults.
	t.Setenv("PROJECTS_CI_APP_ID", "not-a-number")
	t.Setenv("PROJECTS_CI_BUILD_STUCK_AFTER", "-5m")
	t.Setenv("PROJECTS_CI_MAX_RUNS_PER_HEAD", "0")
	c = LoadServer()
	if c.CIAppID != 0 || c.CIBuildStuckAfter != 30*time.Minute || c.CIMaxRunsPerHead != 300 {
		t.Errorf("CI invalid fallbacks = app %d build %s cap %d", c.CIAppID, c.CIBuildStuckAfter, c.CIMaxRunsPerHead)
	}
}
