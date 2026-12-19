// Package observe derives a run's activity snapshot (model.RunActivity) from
// what the agent's CLI and hc expose: the shared hc/OSC 7501 layer for every
// backend, plus per-CLI transcript adapters where they add detail.
//
// The Observer interface is the per-CLI adapter boundary. Prepare runs before
// launch and can add argv or env that pin a session (a session id, a statusLine
// writer). Poll reads only what changed since the last call and folds it into
// the snapshot; it must be tolerant: an unknown record or header version
// degrades to the hc layer (source.confidence = "status") and never fails a
// run. The first Poll after a runner restart is also the adoption point — an
// adapter whose session id was pinned at launch can find its file again and
// rebuild the snapshot from its tail (last 256 KiB), then tail only appended
// bytes (stat + offset, capped at 1 MiB per tick).
//
// HCLayer is the shared layer every backend gets: the 7501 root status
// (state, msg, blocked kind) and turn. Only pi has a transcript adapter on top
// (see Compose); claude and agy runs get the hc layer alone. Their adapters,
// the children[] list of helper terminals and the /proc scan for the current
// command were removed 2026-12-18: no run had used them.
package observe

import (
	"context"
	"errors"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/workspace"
)

// Observer is one CLI adapter (or the shared hc layer). Prepare runs before
// launch; Poll reads only what changed since the last call and folds it into
// the snapshot.
type Observer interface {
	Prepare(run model.AgentRun, ws workspace.Workspace) (extraArgv []string, env map[string]string)
	Poll(ctx context.Context, t Terminal, snap *model.RunActivity) error
}

// Resumer is implemented by an Observer whose CLI has a distinct resume flag
// that reopens an existing session instead of creating one (plans pi uses
// `--session <id>` on cold wake, where the session file must already exist).
// Observers without it fall back to Prepare on wake.
type Resumer interface {
	PrepareResume(run model.AgentRun, ws workspace.Workspace) (extraArgv []string, env map[string]string)
}

// PrepareArgs runs a launch or cold-wake resume through the observer chain.
// resume is true only when relaunching a cold-parked session.
func PrepareArgs(obs Observer, run model.AgentRun, ws workspace.Workspace, resume bool) ([]string, map[string]string) {
	if resume {
		if r, ok := obs.(Resumer); ok {
			return r.PrepareResume(run, ws)
		}
	}
	return obs.Prepare(run, ws)
}

// CLIForBackend maps a runner backend spec to the top-level CLI ResolveBackend
// knows how to launch. Empty means unknown, in which case the hc layer falls
// back to the CLI's own 7501 status.app.
func CLIForBackend(backend string) string {
	kind, _, _ := strings.Cut(strings.TrimSpace(backend), ":")
	switch kind {
	case "", "qwen", "local", "qwen4", "qwen9b", "go", "pi":
		return "pi"
	case "claude":
		return "claude"
	case "agy":
		return "agy"
	default:
		return ""
	}
}

// ForBackend returns the observer chain for a run's backend spec: the shared
// hc layer, with the pi transcript adapter on top for pi runs. claude-bridge
// runs map to pi, so only the pi transcript is followed.
func ForBackend(run model.AgentRun) Observer {
	cli := CLIForBackend(run.Backend)
	base := NewHCLayer(cli)
	if cli == "pi" {
		return Compose(base, NewPiLayer(run))
	}
	return base
}

// Compose runs several Observer layers in order: Prepare combines their argv
// and env (later layers win on env keys), Poll applies each layer in turn to
// the same snapshot, collecting errors without skipping later layers.
type chain struct {
	layers []Observer
}

func Compose(layers ...Observer) Observer {
	return chain{layers: layers}
}

func (c chain) Prepare(run model.AgentRun, ws workspace.Workspace) ([]string, map[string]string) {
	var extra []string
	var env map[string]string
	for _, l := range c.layers {
		if l == nil {
			continue
		}
		argv, e := l.Prepare(run, ws)
		extra = append(extra, argv...)
		for k, v := range e {
			if env == nil {
				env = map[string]string{}
			}
			env[k] = v
		}
	}
	return extra, env
}

// PrepareResume combines the layers' resume preparation, falling back to
// Prepare for a layer without Resumer (the shared hc layer contributes
// nothing either way).
func (c chain) PrepareResume(run model.AgentRun, ws workspace.Workspace) ([]string, map[string]string) {
	var extra []string
	var env map[string]string
	for _, l := range c.layers {
		if l == nil {
			continue
		}
		argv, e := PrepareArgs(l, run, ws, true)
		extra = append(extra, argv...)
		for k, v := range e {
			if env == nil {
				env = map[string]string{}
			}
			env[k] = v
		}
	}
	return extra, env
}

func (c chain) Poll(ctx context.Context, t Terminal, snap *model.RunActivity) error {
	var errs []error
	for _, l := range c.layers {
		if l == nil {
			continue
		}
		if err := l.Poll(ctx, t, snap); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// HCLayer is the shared hc/OSC-7501 observer.
type HCLayer struct {
	CLI string
	Now func() time.Time
}

func NewHCLayer(cli string) *HCLayer {
	return &HCLayer{CLI: cli}
}

// Prepare adds nothing: the hc layer works for every CLI from launch.
func (l *HCLayer) Prepare(model.AgentRun, workspace.Workspace) ([]string, map[string]string) {
	return nil, nil
}

// Poll folds the hc terminal's 7501 status and turn into snap. It updates
// only the fields it owns, leaving transcript-derived fields (current tool,
// counters, recent, last_text, and an adapter's higher-confidence source)
// to the adapter that runs after it.
func (l *HCLayer) Poll(_ context.Context, t Terminal, snap *model.RunActivity) error {
	now := l.now()
	if snap.V == 0 {
		snap.V = model.RunActivityVersion
	}
	prevState := snap.State
	prevSince := snap.StateSince
	snap.ObservedAt = now

	// 7501 root status.
	state := activityState(t)
	snap.State = state
	snap.StatusMsg = t.Status.Msg
	snap.Turn = t.Turn
	snap.BlockedKind = ""
	if state == model.ActivityBlocked {
		switch t.Status.Kind {
		case string(model.BlockedPermission), string(model.BlockedQuestion), string(model.BlockedAuth):
			snap.BlockedKind = model.BlockedKind(t.Status.Kind)
		}
	}
	switch {
	case t.StatusMS > 0:
		ts := time.UnixMilli(t.StatusMS).UTC()
		snap.StateSince = &ts
	case prevState != state || prevSince == nil:
		ts := now
		snap.StateSince = &ts
	}

	// Source: backend spec first, hc's status.app as the fallback.
	cli := l.CLI
	if cli == "" {
		cli = t.Status.App
	}
	if cli != "" {
		snap.Source.CLI = cli
	}
	if snap.Source.Confidence == "" {
		snap.Source.Confidence = model.ConfidenceStatus
	}
	applyCurrent(snap)
	return nil
}

func (l *HCLayer) now() time.Time {
	if l.Now != nil {
		return l.Now().UTC()
	}
	return time.Now().UTC()
}

func activityState(t Terminal) model.ActivityState {
	if t.State == "finished" {
		return model.ActivityExited
	}
	switch t.Status.State {
	case "working":
		return model.ActivityWorking
	case "idle":
		return model.ActivityIdle
	case "done":
		return model.ActivityDone
	case "blocked":
		return model.ActivityBlocked
	case "error":
		return model.ActivityError
	}
	return model.ActivityIdle
}

// applyCurrent sets the coarse current activity from the state; a
// transcript adapter running after the hc layer refines it (the tool in
// flight, compaction).
func applyCurrent(snap *model.RunActivity) {
	snap.Current = model.ActivityCurrent{}
	switch snap.State {
	case model.ActivityWorking:
		snap.Current.Kind = model.CurrentResponding
	case model.ActivityBlocked:
		snap.Current.Kind = model.CurrentBlocked
	default:
		snap.Current.Kind = model.CurrentIdle
	}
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
