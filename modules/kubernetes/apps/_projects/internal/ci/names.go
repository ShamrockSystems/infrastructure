// Package ci derives a project's base-branch CI state from GitHub webhook
// events alone (INFRA-134, INFRA-71-B).
//
// Why webhook-only: the Projects server holds no GitHub credential, and the
// operator chose not to grant Checks: read or run a probe (2026-12-18). So
// the push and check_run/check_suite events the repository webhook already
// delivers are the only input, and nothing here calls GitHub.
//
// The reducer runs inside the webhook's event-insert transaction (so the
// github.* event, the CI rows and any derived ci.main.changed event commit
// or roll back together), and again from a 60s ticker that confirms
// failures and applies the stuck rules with only the clock changing. Both
// paths take the events advisory lock and then the ci_status row lock, in
// that order, so replicas serialize and never deadlock. ci.main.changed is
// emitted only when the canonical state or the fingerprint set changes; the
// row lock plus that comparison is the dedupe (no static dedupe key, so the
// same state on a later episode is still reported).
//
// What was learnt from the live event log (2026-12-18, 48 main pushes since
// INFRA-55): main merges arrive through the merge queue, so main's head is
// the queue commit and nixbot's eval/build check runs on it finish about
// 30s *before* the push to main; only the effects run after the push. Their
// check_suite names the queue branch (gh-readonly-queue/main/pr-N-<sha>),
// not main, so the head_branch filter also accepts queue branches of the
// base and any sha already pushed to it. Eval/build finished within 1 minute
// of the push and effects within 6 minutes on every main head seen, which
// is why the stuck thresholds are 30m (build) and 1h (effects, a grants
// approval wait can last most of an hour) rather than the 3h/2h first
// proposed.
package ci

import "strings"

// CheckKind is what a Shamrock CI check run reports.
type CheckKind string

const (
	// KindEval is nixbot/nix-eval: evaluating the flake's checks.
	KindEval CheckKind = "eval"
	// KindBuild is nixbot/nix-build: the aggregate of every check build.
	KindBuild CheckKind = "build"
	// KindBuildAttr is one failing attribute,
	// nixbot/nix-build github:<repo>#checks.<attr> (nixbot posts these
	// only for failures, capped at 47).
	KindBuildAttr CheckKind = "build_attr"
	// KindEffects is nixbot/effects: the summary of the main-only effects.
	KindEffects CheckKind = "effects"
	// KindEffect is one effect, nixbot/effect github:<repo>#<name>.
	KindEffect CheckKind = "effect"
	// KindSuite is the app's check suite (source 'suite').
	KindSuite CheckKind = "suite"
	// KindUnknown is a Shamrock CI check run whose name is not in the table:
	// recorded and logged, and never treated as green.
	KindUnknown CheckKind = "unknown"
)

// checkNameTable is the one place the Shamrock CI check names live. Exact
// entries are tried before prefixes, so nixbot/effects never matches the
// nixbot/effect prefix (which carries a trailing space).
var checkNameTable = []struct {
	exact  string
	prefix string
	kind   CheckKind
}{
	{exact: "nixbot/nix-eval", kind: KindEval},
	{exact: "nixbot/nix-build", kind: KindBuild},
	{exact: "nixbot/effects", kind: KindEffects},
	{prefix: "nixbot/nix-build ", kind: KindBuildAttr},
	{prefix: "nixbot/effect ", kind: KindEffect},
}

// ClassifyCheckRun maps a Shamrock CI check run name to its kind.
func ClassifyCheckRun(name string) CheckKind {
	name = strings.TrimSpace(name)
	for _, e := range checkNameTable {
		if e.exact != "" && name == e.exact {
			return e.kind
		}
	}
	for _, e := range checkNameTable {
		if e.prefix != "" && strings.HasPrefix(name, e.prefix) && len(name) > len(e.prefix) {
			return e.kind
		}
	}
	return KindUnknown
}

// FingerprintKind is the fingerprint kind (model.CIFingerprintKinds) a
// failing check of kind k is reported under.
func FingerprintKind(k CheckKind) string {
	switch k {
	case KindEval:
		return "eval"
	case KindBuild, KindBuildAttr:
		return "build"
	case KindEffects, KindEffect:
		return "effect"
	default:
		return "suite"
	}
}

// Fingerprint is the stable item key ci:<owner/repo>:<branch>:<kind>:<name>
// (model.ParseCIFingerprint's format). name is the full check name (or the
// stuck phase for kind stuck).
func Fingerprint(repo, branch, kind, name string) string {
	return "ci:" + repo + ":" + branch + ":" + kind + ":" + name
}

// Conclusion classes. cancelled is ignored outright (a newer push or an
// operator superseded the run; it is neither a failure nor a success).
func conclusionFailed(c string) bool {
	switch c {
	case "failure", "timed_out", "startup_failure":
		return true
	}
	return false
}

func conclusionSucceeded(c string) bool {
	switch c {
	case "success", "neutral", "skipped":
		return true
	}
	return false
}

func conclusionCancelled(c string) bool { return c == "cancelled" }
