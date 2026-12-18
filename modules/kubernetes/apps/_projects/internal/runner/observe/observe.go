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
// HCLayer is the shared layer every backend gets from day one: the 7501 root
// status (state, msg, blocked kind), extra records, turn, hc children by
// parent, and the foreground process's newest leaf as the current command.
// Per-CLI adapters run after it (see Compose) and add transcript detail; they
// leave the hc layer in place as the fallback. opencode is not a runner
// backend and is not special-cased here.
package observe

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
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

// HCClient is the slice of the runner's hc client the hc layer needs to list
// terminals (for children by parent). The runner's full client satisfies it.
type HCClient interface {
	List(ctx context.Context) ([]Terminal, error)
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
// hc layer underneath and the top-level CLI's adapter on top. claude-bridge
// runs map to pi, so only the pi transcript is followed; the bridge's claude
// process and its ~/.claude files are ignored. Plain claude runs get the
// Claude Code adapter (transcript, subagent metadata and the live session
// file), which leaves the hc layer in place as its status fallback. agy runs
// get the statusLine JSON adapter, which never reads agy's conversation
// databases and leaves the hc layer in place as fallback.
func ForBackend(run model.AgentRun, hc HCClient) Observer {
	cli := CLIForBackend(run.Backend)
	base := NewHCLayer(cli, hc)
	switch cli {
	case "pi":
		return Compose(base, NewPiLayer(run))
	case "claude":
		return Compose(base, NewClaudeLayer(run))
	case "agy":
		return Compose(base, NewAgyLayer(run))
	default:
		return base
	}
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

// finishedChildTTL is how long a finished helper stays in children[] after it
// is first seen finished (hc's compact ls has no finished_ms, so the layer
// remembers the first observation).
const finishedChildTTL = 10 * time.Minute

// HCLayer is the shared hc/OSC-7501 observer. It is safe for one run's
// sequential Poll calls; the runner polls a run from its single step loop.
type HCLayer struct {
	CLI  string
	HC   HCClient
	Proc ProcTree
	Now  func() time.Time

	mu       sync.Mutex
	finished map[string]time.Time
}

func NewHCLayer(cli string, hc HCClient) *HCLayer {
	return &HCLayer{CLI: cli, HC: hc, Proc: ProcFS{}}
}

// Prepare adds nothing: the hc layer works for every CLI from launch.
func (l *HCLayer) Prepare(model.AgentRun, workspace.Workspace) ([]string, map[string]string) {
	return nil, nil
}

// Poll folds the hc terminal's 7501 status, records, turn, children and
// current foreground leaf command into snap. It updates only the fields it
// owns, leaving transcript-derived fields (counters, recent, last_text, and
// an adapter's higher-confidence source) alone.
func (l *HCLayer) Poll(ctx context.Context, t Terminal, snap *model.RunActivity) error {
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

	// Children: hc terminals parented to this one plus 7501 extra records
	// (Claude Code reports background commands/monitors/MCP tasks there).
	children := make([]model.ActivityChild, 0)
	activeChildren := 0
	var listErr error
	if l.HC != nil {
		terms, err := l.HC.List(ctx)
		if err != nil {
			listErr = err
		} else {
			hcKids, active := l.hcChildren(t, terms, now)
			children = append(children, hcKids...)
			activeChildren += active
		}
	}
	recKids, active := recordChildren(t)
	children = append(children, recKids...)
	activeChildren += active
	sort.SliceStable(children, func(i, j int) bool {
		if children[i].ID != children[j].ID {
			return children[i].ID < children[j].ID
		}
		if children[i].Kind != children[j].Kind {
			return children[i].Kind < children[j].Kind
		}
		return children[i].Name < children[j].Name
	})
	snap.Children = children

	l.applyCurrent(snap, t, activeChildren)
	return listErr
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

func (l *HCLayer) hcChildren(t Terminal, terms []Terminal, now time.Time) ([]model.ActivityChild, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.finished == nil {
		l.finished = map[string]time.Time{}
	}
	seenFinished := map[string]bool{}
	out := make([]model.ActivityChild, 0)
	active := 0
	for _, c := range terms {
		if c.Address == "" || c.Address == t.Address || c.Parent != t.Address {
			continue
		}
		st := childState(c)
		if c.State == "finished" {
			doneAt := l.finished[c.Address]
			if c.FinishedMS > 0 {
				doneAt = time.UnixMilli(c.FinishedMS).UTC()
			} else if doneAt.IsZero() {
				doneAt = now
				l.finished[c.Address] = now
			}
			seenFinished[c.Address] = true
			if now.Sub(doneAt) > finishedChildTTL {
				continue
			}
		} else {
			delete(l.finished, c.Address)
		}
		agent := c.Agent
		if agent == "" {
			agent = c.Status.App
		}
		ch := model.ActivityChild{
			Kind:    model.ChildHC,
			ID:      c.Address,
			Name:    c.Name,
			Agent:   agent,
			State:   st,
			Summary: c.Status.Msg,
		}
		if c.CreatedMS > 0 {
			ts := time.UnixMilli(c.CreatedMS).UTC()
			ch.StartedAt = &ts
		}
		out = append(out, ch)
		if childActive(st) {
			active++
		}
	}
	// Drop remembered entries for terminals no longer listed.
	for id := range l.finished {
		if !seenFinished[id] {
			delete(l.finished, id)
		}
	}
	return out, active
}

func childState(c Terminal) string {
	if c.State == "finished" {
		if c.Status.State != "" {
			return c.Status.State
		}
		return "finished"
	}
	if c.Status.State != "" {
		return c.Status.State
	}
	if c.State != "" {
		return c.State
	}
	return "live"
}

func childActive(state string) bool {
	switch state {
	case "", "done", "finished", "exited", "error", "failed", "abandoned":
		return false
	default:
		return true
	}
}

func recordChildren(t Terminal) ([]model.ActivityChild, int) {
	if len(t.Records) == 0 {
		return nil, 0
	}
	ids := make([]string, 0, len(t.Records))
	for id := range t.Records {
		if id != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	out := make([]model.ActivityChild, 0, len(ids))
	active := 0
	for _, id := range ids {
		rec := t.Records[id]
		name := rec.Title
		if name == "" {
			name = id
		}
		ch := model.ActivityChild{
			Kind:    model.ChildBackground,
			ID:      id,
			Name:    name,
			Agent:   rec.App,
			State:   rec.State,
			Summary: rec.Msg,
		}
		out = append(out, ch)
		if childActive(ch.State) {
			active++
		}
	}
	return out, active
}

func (l *HCLayer) applyCurrent(snap *model.RunActivity, t Terminal, activeChildren int) {
	snap.Current = model.ActivityCurrent{}
	switch snap.State {
	case model.ActivityWorking:
		if t.Foreground != nil && t.Foreground.PID > 0 {
			proc, ok := l.newestLeaf(t.Foreground.PID)
			// The foreground process itself is the agent CLI; a child is the
			// command it is running (a shell tool call, nix build, ...).
			if ok && proc.PID != t.Foreground.PID {
				snap.Current.Kind = model.CurrentTool
				snap.Current.Tool = proc.Name
				snap.Current.Summary = processSummary(proc)
				if !proc.StartedAt.IsZero() {
					ts := proc.StartedAt.UTC()
					snap.Current.StartedAt = &ts
				}
				return
			}
		}
		if activeChildren > 0 {
			snap.Current.Kind = model.CurrentWaitingChildren
			return
		}
		snap.Current.Kind = model.CurrentResponding
	case model.ActivityBlocked:
		snap.Current.Kind = model.CurrentBlocked
	default:
		snap.Current.Kind = model.CurrentIdle
	}
}

func (l *HCLayer) newestLeaf(pid int) (Process, bool) {
	proc := l.Proc
	if proc == nil {
		proc = ProcFS{}
	}
	return proc.NewestLeaf(pid)
}

// processSummary turns a leaf's argv into a short derived command summary.
// A shell's -c script is unwrapped to its first line; anything else drops the
// executable name (the Current.Tool field carries that). Never call this on
// a transcript: argv only, capped at 160 runes.
func processSummary(p Process) string {
	var s string
	if len(p.Argv) > 0 {
		args := p.Argv
		first := args[0]
		if i := strings.LastIndexByte(first, '/'); i >= 0 {
			first = first[i+1:]
		}
		if (first == "bash" || first == "sh" || first == "zsh" || first == "dash") && len(args) >= 3 && args[1] == "-c" {
			s = args[2]
		} else if len(args) > 1 {
			s = strings.Join(args[1:], " ")
		}
	}
	if s == "" {
		s = p.Name
	}
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	return truncateRunes(s, 160)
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
