package runner

import (
	"context"
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/redact"
	"shamrock.systems/projects/internal/runner/observe"
)

// activityEvery is the minimum spacing between activity POSTs for one run.
// State changes, nudges and abandon bypass it (see activityGate.shouldPost).
const activityEvery = 5 * time.Second

// activityGate decides when a run's snapshot is worth posting: only on a
// meaningful change, at most once per activityEvery, plus forced posts for
// state changes, nudges and abandon. last holds the already-redacted copy
// that was posted, so a secret changing in place doesn't defeat the throttle.
type activityGate struct {
	posted bool
	last   model.RunActivity
	lastAt time.Time
}

func (g *activityGate) shouldPost(a model.RunActivity, now time.Time, force bool) bool {
	if force {
		return true
	}
	if !g.posted {
		return true
	}
	if !activityEqual(g.last, a) {
		if a.State != g.last.State {
			return true
		}
		return now.Sub(g.lastAt) >= activityEvery
	}
	return false
}

func (g *activityGate) postedActivity(a model.RunActivity, now time.Time) {
	g.posted = true
	g.last = cloneActivity(a)
	g.lastAt = now
}

func newRunActivity(backend string) model.RunActivity {
	return model.RunActivity{
		V:        model.RunActivityVersion,
		Source:   model.ActivitySource{CLI: observe.CLIForBackend(backend), Confidence: model.ConfidenceStatus},
		Children: []model.ActivityChild{},
		Recent:   []model.ActivityRecent{},
	}
}

func cloneActivity(a model.RunActivity) model.RunActivity {
	b := a
	if a.Children != nil {
		b.Children = make([]model.ActivityChild, len(a.Children))
		copy(b.Children, a.Children)
		for i := range b.Children {
			if b.Children[i].StartedAt != nil {
				t := *b.Children[i].StartedAt
				b.Children[i].StartedAt = &t
			}
		}
	}
	if a.Recent != nil {
		b.Recent = make([]model.ActivityRecent, len(a.Recent))
		copy(b.Recent, a.Recent)
	}
	if a.StateSince != nil {
		t := *a.StateSince
		b.StateSince = &t
	}
	if a.Current.StartedAt != nil {
		t := *a.Current.StartedAt
		b.Current.StartedAt = &t
	}
	return b
}

// normalizeActivity prepares a snapshot for comparison and posting: schema
// version, deterministic child order, non-null arrays, then the same caps the
// server's prepareActivity applies (redaction runs first so a capped string
// can't leave half a token). The runner redacts here and the server redacts
// again on ingest.
func normalizeActivity(a *model.RunActivity) {
	a.V = model.RunActivityVersion
	if a.Children == nil {
		a.Children = []model.ActivityChild{}
	}
	if a.Recent == nil {
		a.Recent = []model.ActivityRecent{}
	}
	sort.SliceStable(a.Children, func(i, j int) bool {
		if a.Children[i].ID != a.Children[j].ID {
			return a.Children[i].ID < a.Children[j].ID
		}
		if a.Children[i].Kind != a.Children[j].Kind {
			return a.Children[i].Kind < a.Children[j].Kind
		}
		return a.Children[i].Name < a.Children[j].Name
	})
	redact.RedactActivity(a)
	a.StatusMsg = truncateRunes(a.StatusMsg, 200)
	a.LastText = truncateRunes(a.LastText, 400)
	sort.SliceStable(a.Recent, func(i, j int) bool { return a.Recent[i].At.Before(a.Recent[j].At) })
	if len(a.Recent) > 20 {
		a.Recent = a.Recent[len(a.Recent)-20:]
	}
}

func activityEqual(a, b model.RunActivity) bool {
	// ObservedAt changes every poll by design; everything else must match.
	a.ObservedAt = time.Time{}
	b.ObservedAt = time.Time{}
	return reflect.DeepEqual(a, b)
}

func truncateRunes(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// sortedEnvKeys returns the observer's extra env keys in a stable order,
// keeping only names that are safe shell assignments.
func sortedEnvKeys(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		if validEnvKey(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

func validEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

// pollActivity folds one hc reading into the run's snapshot via its observer.
// A Poll error is logged and never interrupts the watchdog; the hc layer
// still updates the fields it could read before returning an error.
func (r *Runner) pollActivity(ctx context.Context, a *activeRun, t observe.Terminal) {
	if a.observer == nil {
		a.observer = observe.ForBackend(a.run, r.hc)
	}
	snap := a.activity
	if snap.V == 0 {
		snap = newRunActivity(a.run.Backend)
	} else {
		snap = cloneActivity(snap)
	}
	if err := a.observer.Poll(ctx, t, &snap); err != nil {
		slog.Warn("runner: activity poll failed", "run_id", a.run.ID, "err", err)
	}
	a.activity = snap
}

// snapshot copies the run's activity for posting: schema version, caps and
// redaction applied, observed_at set to now. The abandon payload carries the
// same normalized copy.
func (r *Runner) snapshot(a *activeRun, now time.Time) model.RunActivity {
	snap := a.activity
	if snap.V == 0 {
		snap = newRunActivity(a.run.Backend)
	} else {
		snap = cloneActivity(snap)
	}
	normalizeActivity(&snap)
	snap.ObservedAt = now.UTC()
	return snap
}

// postActivity posts the run's snapshot on change (at most every 5 s), or
// when force is set (state changes, nudges and abandon). Redaction and the
// schema caps happen before comparison so the gate compares what the server
// would actually store.
func (r *Runner) postActivity(ctx context.Context, a *activeRun, force bool) {
	now := r.now()
	r.postSnapshot(ctx, a, r.snapshot(a, now), now, force)
}

func (r *Runner) postSnapshot(ctx context.Context, a *activeRun, snap model.RunActivity, now time.Time, force bool) {
	if !a.activityGate.shouldPost(snap, now, force) {
		return
	}
	if _, err := r.apiPost(ctx, "/v1/runner/runs/"+a.run.ID+"/activity", snap, nil); err != nil {
		slog.Warn("runner: posting activity failed", "run_id", a.run.ID, "err", err)
		return
	}
	a.activityGate.postedActivity(snap, now)
}

// addRecentEntry appends a watchdog entry (a nudge or overtime reminder) to
// the run's recent-activity ring, keeping it in time order and within the
// schema's 20-entry cap. Observers keep nudge/steer rows across polls, so
// the entry survives the next Poll and reaches the abandon block.
func addRecentEntry(a *activeRun, e model.ActivityRecent) {
	if a.activity.V == 0 {
		a.activity = newRunActivity(a.run.Backend)
	}
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	a.activity.Recent = append(a.activity.Recent, e)
	sort.SliceStable(a.activity.Recent, func(i, j int) bool {
		return a.activity.Recent[i].At.Before(a.activity.Recent[j].At)
	})
	if len(a.activity.Recent) > 20 {
		a.activity.Recent = append([]model.ActivityRecent(nil), a.activity.Recent[len(a.activity.Recent)-20:]...)
	}
}

// shellQuote quotes a value for assignment in the bash env file launchRun
// sources (single quotes, escaping embedded single quotes).
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
