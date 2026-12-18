package ci

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
)

// Canonical CI states (ci_status.state). There is no awaiting_operator in
// v1: check output stays out of events, so a grants-denied effect cannot be
// told from any other effect failure and every one is effects_failing.
const (
	StateRunning        = "running"
	StateGreen          = "green"
	StateFailing        = "failing"
	StateEffectsFailing = "effects_failing"
	StateStuck          = "stuck"
	StateUnknown        = "unknown"
)

// Stuck phases, carried in the stuck fingerprint name.
const (
	StuckNoChecks = "no_checks"
	StuckBuild    = "build"
	StuckEffects  = "effects"
)

// Run is one recorded check run (Source "run") or check suite (Source
// "suite") on a head: the latest state by GitHub's timestamps.
type Run struct {
	Source      string
	Name        string
	Kind        CheckKind
	Status      string
	Conclusion  string
	StartedAt   *time.Time
	CompletedAt *time.Time
	DetailsURL  string
	EventSeq    int64
	ObservedAt  time.Time
}

func (r Run) completed() bool { return r.Status == "completed" && r.Conclusion != "" }
func (r Run) failed() bool    { return r.completed() && conclusionFailed(r.Conclusion) }
func (r Run) succeeded() bool { return r.completed() && conclusionSucceeded(r.Conclusion) }

// finished: completed with a result that counts (a cancelled or
// action_required run is not finished).
func (r Run) finished() bool { return r.failed() || r.succeeded() }

// doneAt is when the run finished, by GitHub's completed_at, else when the
// server saw it.
func (r Run) doneAt() time.Time {
	if r.CompletedAt != nil {
		return *r.CompletedAt
	}
	return r.ObservedAt
}

// Item is one failing check on a head.
type Item struct {
	Kind       string // fingerprint kind: eval|build|effect|suite
	Name       string
	Conclusion string
	DetailsURL string
}

// Evaluation is what one head's recorded runs say.
type Evaluation struct {
	HasChecks bool
	// BuildDone: eval and build have a result (or eval failed, so build
	// will not run). BuildGreen: both succeeded with no failing attribute.
	BuildDone   bool
	BuildGreen  bool
	BuildDoneAt time.Time
	// EffectsDone: nixbot/effects has a result. EffectsGreen: it succeeded
	// with no failing effect.
	EffectsDone  bool
	EffectsGreen bool
	// Items are the failing checks on this head (confirmation is the
	// reducer's business, not this function's).
	Items []Item
	// Unknown lists recorded Shamrock CI run names outside the table.
	Unknown []string
}

// stale reports whether a failed item run is superseded by its aggregate
// succeeding later (a rerun that went green leaves the old per-attribute or
// per-effect failure run behind).
func staleAgainst(item, agg *Run) bool {
	return agg != nil && agg.succeeded() && agg.doneAt().After(item.doneAt())
}

// Evaluate derives one head's phases and failing items from its runs.
func Evaluate(runs []Run) Evaluation {
	var ev Evaluation
	var eval, build, effects, suite *Run
	var attrs, effectRuns, unknown []*Run
	for i := range runs {
		r := &runs[i]
		ev.HasChecks = true
		if r.Source == "suite" {
			if suite == nil || r.EventSeq > suite.EventSeq {
				suite = r
			}
			continue
		}
		switch r.Kind {
		case KindEval:
			eval = r
		case KindBuild:
			build = r
		case KindBuildAttr:
			attrs = append(attrs, r)
		case KindEffects:
			effects = r
		case KindEffect:
			effectRuns = append(effectRuns, r)
		default:
			unknown = append(unknown, r)
		}
	}

	var buildItems, effectItems, otherItems []Item
	evalFailed := eval != nil && eval.failed()
	if evalFailed {
		buildItems = append(buildItems, itemOf(eval))
	}
	for _, a := range attrs {
		if a.failed() && !staleAgainst(a, build) {
			buildItems = append(buildItems, itemOf(a))
		}
	}
	if build != nil && build.failed() && !evalFailed && len(buildItems) == 0 {
		buildItems = append(buildItems, itemOf(build))
	}
	switch {
	case evalFailed:
		ev.BuildDone = true
		ev.BuildDoneAt = eval.doneAt()
	case build != nil && build.finished():
		ev.BuildDone = true
		ev.BuildDoneAt = build.doneAt()
		if eval != nil && eval.finished() && eval.doneAt().After(ev.BuildDoneAt) {
			ev.BuildDoneAt = eval.doneAt()
		}
		ev.BuildGreen = build.succeeded() && len(buildItems) == 0 && (eval == nil || eval.succeeded())
	case eval == nil && build == nil && suite != nil && suite.succeeded():
		// Suite fallback: the run events were missed but the suite says
		// every run passed.
		ev.BuildDone, ev.BuildGreen, ev.BuildDoneAt = true, true, suite.doneAt()
	}

	for _, e := range effectRuns {
		if e.failed() && !staleAgainst(e, effects) {
			effectItems = append(effectItems, itemOf(e))
		}
	}
	if effects != nil && effects.failed() && len(effectItems) == 0 {
		effectItems = append(effectItems, itemOf(effects))
	}
	if effects != nil && effects.finished() {
		ev.EffectsDone = true
		ev.EffectsGreen = effects.succeeded() && len(effectItems) == 0
	}

	for _, u := range unknown {
		ev.Unknown = append(ev.Unknown, u.Name)
		if u.failed() {
			otherItems = append(otherItems, itemOf(u))
		}
	}
	if suite != nil && suite.failed() && len(buildItems)+len(effectItems)+len(otherItems) == 0 {
		otherItems = append(otherItems, itemOf(suite))
	}

	ev.Items = append(append(append(ev.Items, buildItems...), effectItems...), otherItems...)
	sort.SliceStable(ev.Items, func(i, j int) bool {
		if ev.Items[i].Kind != ev.Items[j].Kind {
			return ev.Items[i].Kind < ev.Items[j].Kind
		}
		return ev.Items[i].Name < ev.Items[j].Name
	})
	sort.Strings(ev.Unknown)
	return ev
}

func itemOf(r *Run) Item {
	k := FingerprintKind(r.Kind)
	if r.Source == "suite" {
		k = "suite"
	}
	return Item{Kind: k, Name: r.Name, Conclusion: r.Conclusion, DetailsURL: r.DetailsURL}
}

// Failure is an open ci_failures row as the decision sees it.
type Failure struct {
	Fingerprint string
	Kind        string
	Name        string
	Conclusion  string
	HeadSHA     string
	FirstBadSHA string
	DetailsURL  string
	FirstSeenAt time.Time
	ConfirmedAt *time.Time
}

// Thresholds are the reducer's timing rules.
type Thresholds struct {
	FailureConfirm    time.Duration
	NoChecksAfter     time.Duration
	BuildStuckAfter   time.Duration
	EffectsStuckAfter time.Duration
}

// Status is the canonical part of a ci_status row.
type Status struct {
	projectID       string
	Repo            string
	Branch          string
	HeadSHA         string
	HeadAt          *time.Time
	State           string
	Why             string
	UnknownReason   string
	StuckPhase      string
	RedSince        *time.Time
	StuckSince      *time.Time
	FirstBadSHA     string
	CulpritPR       int
	CulpritTicket   string
	LastGreenSHA    string
	LastGreenAt     *time.Time
	LastFinishedSHA string
	Fingerprints    []string
	LastEventSeq    int64
	ChangedAt       *time.Time
	UpdatedAt       time.Time
	// WebhookMissingEvents is the base-branch hook-health observation kept
	// from the recovery scan (INFRA-137): while non-empty, unknown_reason is
	// the hook-health text instead of the no-push reason / cleared.
	WebhookMissingEvents []string
}

// Decision is the reducer's verdict for the current head.
type Decision struct {
	Status   Status
	Open     []Failure // open rows to write (inserted or updated)
	Cleared  []string  // fingerprints whose open row closes
	Changed  bool      // canonical state or fingerprint set changed
	Previous Status
}

// Decide derives the canonical status of the current head from its
// evaluation, the open failures and the clock. prev is the stored row.
func Decide(prev Status, ev Evaluation, open []Failure, now time.Time, th Thresholds) Decision {
	next := prev
	next.UpdatedAt = now
	d := Decision{Previous: prev}
	healthReason := ""
	if len(prev.WebhookMissingEvents) > 0 {
		healthReason = model.WebhookMissingEventsReason(prev.WebhookMissingEvents)
	}
	if prev.HeadSHA == "" || prev.HeadAt == nil {
		next.State = StateUnknown
		next.Why = ""
		switch {
		case healthReason != "":
			next.UnknownReason = healthReason
		case next.UnknownReason == "" || strings.HasPrefix(next.UnknownReason, model.WebhookHealthReasonPrefix):
			next.UnknownReason = UnknownNoPush(prev.Branch)
		}
		next.StuckPhase, next.StuckSince = "", nil
		next.Fingerprints = []string{}
		d.Status = next
		d.Changed = prev.State != next.State
		return d
	}
	if healthReason != "" {
		next.UnknownReason = healthReason
	} else {
		next.UnknownReason = ""
	}
	head := prev.HeadSHA
	headAt := *prev.HeadAt

	// Failure rows: open, refresh or clear each fingerprint.
	current := map[string]Item{}
	for _, it := range ev.Items {
		current[Fingerprint(prev.Repo, prev.Branch, it.Kind, it.Name)] = it
	}
	openBy := map[string]Failure{}
	for _, f := range open {
		openBy[f.Fingerprint] = f
	}
	phaseDone := func(kind string) bool {
		switch kind {
		case "eval", "build":
			return ev.BuildDone
		case "effect":
			return ev.EffectsDone
		default:
			return ev.BuildDone && ev.EffectsDone
		}
	}
	var keep []Failure
	for _, f := range open {
		if _, still := current[f.Fingerprint]; still {
			continue
		}
		if phaseDone(f.Kind) {
			d.Cleared = append(d.Cleared, f.Fingerprint)
			continue
		}
		keep = append(keep, f)
	}
	fps := make([]string, 0, len(current))
	for fp := range current {
		fps = append(fps, fp)
	}
	sort.Strings(fps)
	var buildConfirmed, effectConfirmed, provisional int
	for _, fp := range fps {
		it := current[fp]
		f, ok := openBy[fp]
		if !ok {
			f = Failure{Fingerprint: fp, Kind: it.Kind, Name: it.Name, FirstSeenAt: now, FirstBadSHA: head}
		}
		f.Conclusion, f.HeadSHA, f.DetailsURL = it.Conclusion, head, it.DetailsURL
		// Confirmed after the grace, or at once while the branch is already
		// in a confirmed red episode (a failure on the next commit of a red
		// branch is not a flake to wait out; this keeps failing from
		// dipping to running and back when the failure set changes).
		if f.ConfirmedAt == nil && (now.Sub(f.FirstSeenAt) >= th.FailureConfirm || prev.RedSince != nil) {
			t := now
			f.ConfirmedAt = &t
		}
		if f.ConfirmedAt == nil {
			provisional++
		} else if it.Kind == "effect" {
			effectConfirmed++
		} else {
			buildConfirmed++
		}
		keep = append(keep, f)
	}
	d.Open = keep

	// Stuck rules, on the current head only.
	stuck := ""
	switch {
	case !ev.HasChecks:
		if now.Sub(headAt) >= th.NoChecksAfter {
			stuck = StuckNoChecks
		}
	case !ev.BuildDone:
		if now.Sub(headAt) >= th.BuildStuckAfter {
			stuck = StuckBuild
		}
	case ev.BuildGreen && !ev.EffectsDone && effectConfirmed == 0:
		since := headAt
		if ev.BuildDoneAt.After(since) {
			since = ev.BuildDoneAt
		}
		if now.Sub(since) >= th.EffectsStuckAfter {
			stuck = StuckEffects
		}
	}

	sha := short(head)
	switch {
	case buildConfirmed > 0:
		next.State = StateFailing
		next.Why = fmt.Sprintf("eval/build failing on %s (%d item(s))", sha, buildConfirmed)
	case stuck == StuckNoChecks:
		next.State = StateStuck
		next.Why = fmt.Sprintf("no Shamrock CI check on %s %s after the push", sha, th.NoChecksAfter)
	case stuck == StuckBuild:
		next.State = StateStuck
		next.Why = fmt.Sprintf("eval/build on %s not finished %s after the push", sha, th.BuildStuckAfter)
	case stuck == StuckEffects:
		next.State = StateStuck
		next.Why = fmt.Sprintf("effects on %s not finished %s after the build went green", sha, th.EffectsStuckAfter)
	case ev.BuildGreen && effectConfirmed > 0:
		next.State = StateEffectsFailing
		next.Why = fmt.Sprintf("build green but %d effect(s) failed on %s (a denied or expired grants approval looks the same)", effectConfirmed, sha)
	case provisional > 0:
		next.State = StateRunning
		next.Why = fmt.Sprintf("failure seen on %s, confirming", sha)
	case !ev.HasChecks:
		next.State = StateRunning
		next.Why = fmt.Sprintf("waiting for Shamrock CI on %s", sha)
	case !ev.BuildDone:
		next.State = StateRunning
		next.Why = fmt.Sprintf("eval/build running on %s", sha)
	case ev.BuildGreen && ev.EffectsGreen:
		next.State = StateGreen
		next.Why = fmt.Sprintf("eval, build and effects green on %s", sha)
	default:
		next.State = StateRunning
		next.Why = fmt.Sprintf("build green, effects running on %s", sha)
	}

	if next.State == StateStuck {
		if prev.State != StateStuck || prev.StuckPhase != stuck || prev.StuckSince == nil {
			t := now
			next.StuckSince = &t
		}
		next.StuckPhase = stuck
	} else {
		next.StuckPhase, next.StuckSince = "", nil
	}

	switch next.State {
	case StateFailing, StateEffectsFailing, StateStuck:
		if prev.RedSince == nil {
			t := now
			next.RedSince = &t
			next.FirstBadSHA = head
			next.CulpritPR, next.CulpritTicket = 0, ""
		}
	case StateGreen:
		next.RedSince = nil
		next.FirstBadSHA = ""
		next.CulpritPR, next.CulpritTicket = 0, ""
		next.LastGreenSHA = head
		if prev.LastGreenSHA != head || prev.LastGreenAt == nil {
			t := now
			next.LastGreenAt = &t
		}
	}
	if ev.BuildDone {
		next.LastFinishedSHA = head
	}

	set := []string{}
	for _, f := range d.Open {
		if f.ConfirmedAt != nil {
			set = append(set, f.Fingerprint)
		}
	}
	if stuck != "" {
		set = append(set, Fingerprint(prev.Repo, prev.Branch, "stuck", stuck))
	}
	sort.Strings(set)
	next.Fingerprints = set

	d.Changed = prev.State != next.State || !sameStrings(prev.Fingerprints, next.Fingerprints)
	if d.Changed {
		t := now
		next.ChangedAt = &t
	}
	d.Status = next
	return d
}

// UnknownNoPush is the unknown_reason of a row that has seen no push yet.
func UnknownNoPush(branch string) string {
	return model.UnknownNoPushReason(branch)
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
