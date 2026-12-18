package ci

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
)

func TestClassifyCheckRun(t *testing.T) {
	cases := map[string]CheckKind{
		"nixbot/nix-eval":  KindEval,
		"nixbot/nix-build": KindBuild,
		"nixbot/nix-build github:ShamrockSystems/infrastructure#checks.x86_64-linux.nixfmt": KindBuildAttr,
		"nixbot/effects": KindEffects,
		"nixbot/effect github:ShamrockSystems/infrastructure#default.deploy-greennet": KindEffect,
		"nixbot/effect":     KindUnknown,
		"nixbot/nix-build ": KindBuild, // trimmed
		"nixbot/other":      KindUnknown,
		"Shamrock CI":       KindUnknown,
		"":                  KindUnknown,
	}
	for name, want := range cases {
		if got := ClassifyCheckRun(name); got != want {
			t.Errorf("ClassifyCheckRun(%q) = %s, want %s", name, got, want)
		}
	}
	for k, want := range map[CheckKind]string{KindEval: "eval", KindBuild: "build", KindBuildAttr: "build",
		KindEffects: "effect", KindEffect: "effect", KindSuite: "suite", KindUnknown: "suite"} {
		if got := FingerprintKind(k); got != want {
			t.Errorf("FingerprintKind(%s) = %s, want %s", k, got, want)
		}
	}
}

func TestFingerprintsParse(t *testing.T) {
	for _, f := range []string{
		Fingerprint("ShamrockSystems/infrastructure", "main", "build", "nixbot/nix-build github:ShamrockSystems/infrastructure#checks.x86_64-linux.foo"),
		Fingerprint("ShamrockSystems/infrastructure", "main", "effect", "nixbot/effect github:ShamrockSystems/infrastructure#default.deploy-greennet"),
		Fingerprint("ShamrockSystems/infrastructure", "main", "stuck", StuckEffects),
		Fingerprint("ShamrockSystems/infrastructure", "main", "suite", "Shamrock CI"),
	} {
		got, err := model.ParseCIFingerprint(f)
		if err != nil || got.Raw != f {
			t.Errorf("%q: %v", f, err)
		}
	}
}

func at(t time.Time) *time.Time { return &t }

func TestSupersedes(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	done := Run{Status: "completed", Conclusion: "success", StartedAt: at(t0), CompletedAt: at(t0.Add(time.Minute)), EventSeq: 5}
	cases := []struct {
		name string
		in   Run
		want bool
	}{
		{"late created does not roll back", Run{Status: "in_progress", StartedAt: at(t0), EventSeq: 9}, false},
		{"rerun started later wins", Run{Status: "in_progress", StartedAt: at(t0.Add(2 * time.Minute)), EventSeq: 9}, true},
		{"old attempt completing late loses", Run{Status: "completed", Conclusion: "failure", StartedAt: at(t0.Add(-time.Minute)), EventSeq: 9}, false},
		{"same run redelivered", done, true},
		{"later completion wins", Run{Status: "completed", Conclusion: "failure", StartedAt: at(t0), CompletedAt: at(t0.Add(2 * time.Minute)), EventSeq: 1}, true},
		{"earlier completion loses", Run{Status: "completed", Conclusion: "failure", StartedAt: at(t0), CompletedAt: at(t0.Add(30 * time.Second)), EventSeq: 9}, false},
		{"suite requested after completed loses", Run{Status: "queued", EventSeq: 9}, false},
	}
	for _, tc := range cases {
		if got := supersedes(tc.in, done); got != tc.want {
			t.Errorf("%s: supersedes = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func run(kind CheckKind, name, status, conclusion string, done time.Time) Run {
	return Run{Source: "run", Kind: kind, Name: name, Status: status, Conclusion: conclusion, CompletedAt: at(done), ObservedAt: done}
}

func TestEvaluate(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	attr := "nixbot/nix-build github:o/r#checks.x86_64-linux.a"
	t.Run("green", func(t *testing.T) {
		ev := Evaluate([]Run{
			run(KindEval, "nixbot/nix-eval", "completed", "success", t0),
			run(KindBuild, "nixbot/nix-build", "completed", "success", t0),
			run(KindEffects, "nixbot/effects", "completed", "success", t0),
		})
		if !ev.BuildGreen || !ev.EffectsGreen || len(ev.Items) != 0 {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("attrs replace aggregate", func(t *testing.T) {
		ev := Evaluate([]Run{
			run(KindEval, "nixbot/nix-eval", "completed", "success", t0),
			run(KindBuildAttr, attr, "completed", "failure", t0),
			run(KindBuild, "nixbot/nix-build", "completed", "failure", t0),
		})
		if !ev.BuildDone || ev.BuildGreen || len(ev.Items) != 1 || ev.Items[0].Name != attr || ev.Items[0].Kind != "build" {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("stale attr after green rerun", func(t *testing.T) {
		ev := Evaluate([]Run{
			run(KindEval, "nixbot/nix-eval", "completed", "success", t0),
			run(KindBuildAttr, attr, "completed", "failure", t0),
			run(KindBuild, "nixbot/nix-build", "completed", "success", t0.Add(time.Minute)),
		})
		if !ev.BuildGreen || len(ev.Items) != 0 {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("eval failure ends build phase", func(t *testing.T) {
		ev := Evaluate([]Run{run(KindEval, "nixbot/nix-eval", "completed", "failure", t0)})
		if !ev.BuildDone || ev.BuildGreen || len(ev.Items) != 1 || ev.Items[0].Kind != "eval" {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("cancelled is not finished", func(t *testing.T) {
		ev := Evaluate([]Run{
			run(KindEval, "nixbot/nix-eval", "completed", "success", t0),
			run(KindBuild, "nixbot/nix-build", "completed", "cancelled", t0),
		})
		if ev.BuildDone || len(ev.Items) != 0 {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("unknown never green, failing unknown is a suite item", func(t *testing.T) {
		ev := Evaluate([]Run{run(KindUnknown, "nixbot/new", "completed", "success", t0)})
		if ev.BuildDone || ev.BuildGreen || len(ev.Unknown) != 1 {
			t.Fatalf("%+v", ev)
		}
		ev = Evaluate([]Run{run(KindUnknown, "nixbot/new", "completed", "failure", t0)})
		if len(ev.Items) != 1 || ev.Items[0].Kind != "suite" {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("suite fallback", func(t *testing.T) {
		s := run(KindSuite, "Shamrock CI", "completed", "failure", t0)
		s.Source = "suite"
		ev := Evaluate([]Run{s})
		if len(ev.Items) != 1 || ev.Items[0].Kind != "suite" || ev.Items[0].Name != "Shamrock CI" {
			t.Fatalf("%+v", ev)
		}
		// Not when a recognized run explains the failure.
		ev = Evaluate([]Run{s,
			run(KindEval, "nixbot/nix-eval", "completed", "success", t0),
			run(KindBuild, "nixbot/nix-build", "completed", "success", t0),
			run(KindEffect, "nixbot/effect github:o/r#x", "completed", "failure", t0)})
		if len(ev.Items) != 1 || ev.Items[0].Kind != "effect" {
			t.Fatalf("%+v", ev)
		}
	})
}

func TestDecideConfirmationAndStuck(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	th := Config{}.withDefaults().thresholds()
	prev := Status{Repo: "o/r", Branch: "main", HeadSHA: "abcdef0123", HeadAt: at(t0), State: StateRunning, Fingerprints: []string{}}
	failing := Evaluate([]Run{run(KindEval, "nixbot/nix-eval", "completed", "failure", t0)})

	d := Decide(prev, failing, nil, t0, th)
	if d.Status.State != StateRunning || d.Changed || len(d.Open) != 1 || d.Open[0].ConfirmedAt != nil {
		t.Fatalf("provisional: %+v", d)
	}
	d = Decide(d.Status, failing, d.Open, t0.Add(10*time.Minute), th)
	if d.Status.State != StateFailing || !d.Changed || d.Status.RedSince == nil || d.Status.FirstBadSHA != "abcdef0123" {
		t.Fatalf("confirmed: %+v", d.Status)
	}
	// Retry of the same input: no change.
	d2 := Decide(d.Status, failing, d.Open, t0.Add(11*time.Minute), th)
	if d2.Changed {
		t.Fatalf("idempotent decide changed: %+v", d2.Status)
	}

	// Unknown before any push.
	u := Decide(Status{Branch: "main", State: StateUnknown}, Evaluation{}, nil, t0, th)
	if u.Status.State != StateUnknown || u.Changed || !strings.Contains(u.Status.UnknownReason, "no backfill") {
		t.Fatalf("unknown: %+v", u.Status)
	}

	// Stuck: no checks.
	s := Decide(prev, Evaluation{}, nil, t0.Add(15*time.Minute), th)
	if s.Status.State != StateStuck || s.Status.StuckPhase != StuckNoChecks || s.Status.Fingerprints[0] != "ci:o/r:main:stuck:no_checks" {
		t.Fatalf("stuck: %+v", s.Status)
	}
	// stuck_since is kept across ticks in the same phase.
	s2 := Decide(s.Status, Evaluation{}, nil, t0.Add(20*time.Minute), th)
	if s2.Changed || !s2.Status.StuckSince.Equal(*s.Status.StuckSince) {
		t.Fatalf("stuck_since moved: %+v", s2.Status)
	}
}

// TestPackageMakesNoGitHubCalls guards the webhook-only constraint: the CI
// package has no HTTP client and names no GitHub API host.
func TestPackageMakesNoGitHubCalls(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{`"net/http"`, "api.github.com", "os/exec", "internal/github\""} {
			if strings.Contains(string(b), bad) {
				t.Errorf("%s mentions %s: the CI reducer must stay webhook-only", f, bad)
			}
		}
	}
}

func TestDecideWebhookHealthReason(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	th := Config{}.withDefaults().thresholds()
	missing := []string{"check_run", "check_suite"}

	prev := Status{Branch: "main", State: StateUnknown, WebhookMissingEvents: missing}
	d := Decide(prev, Evaluation{}, nil, t0, th)
	if got, want := d.Status.UnknownReason, model.WebhookMissingEventsReason(missing); got != want {
		t.Fatalf("unknown health reason = %q, want %q", got, want)
	}

	head := Status{
		Repo: "o/r", Branch: "main", HeadSHA: "abcdef0123", HeadAt: &t0,
		State: StateRunning, Fingerprints: []string{}, WebhookMissingEvents: missing,
	}
	d = Decide(head, Evaluation{}, nil, t0, th)
	if !strings.Contains(d.Status.UnknownReason, "check_run, check_suite") {
		t.Fatalf("head health reason was cleared: %q", d.Status.UnknownReason)
	}
	// Once the hook health is healthy the reason clears on the head.
	head.WebhookMissingEvents = []string{}
	d = Decide(head, Evaluation{}, nil, t0, th)
	if d.Status.UnknownReason != "" {
		t.Fatalf("healthy unknown_reason = %q, want empty", d.Status.UnknownReason)
	}
	// And an unknown row with a stale health reason falls back to no-push.
	prev.UnknownReason = model.WebhookMissingEventsReason(missing)
	prev.WebhookMissingEvents = []string{}
	d = Decide(prev, Evaluation{}, nil, t0, th)
	if !strings.Contains(d.Status.UnknownReason, "no push to main") {
		t.Fatalf("recovered unknown reason = %q, want no-push", d.Status.UnknownReason)
	}
}
