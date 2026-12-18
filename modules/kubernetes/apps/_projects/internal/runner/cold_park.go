package runner

// Cold parking for long waits (INFRA-37-J / INFRA-60).
//
// Warm parking keeps one pi process per waiting run (capped at 6). Cold
// parking applies to the same waiting/waking runs once they have waited at
// least ColdParkAfter (default 30m, past the longest catalog cache_ttl) or
// when there are more warm parked runs than the warm cap:
//
//  1. `/pi-vcc keep:1` compacts the pi session without a model call and the
//     runner waits for pi to go idle (WakeCompactTimeout).
//  2. pi is exited and its hc terminal removed; the worktree, token file,
//     agent dir and pi session stay on disk.
//  3. The server records cold_parked_at/cold_compacted so the run keeps its
//     waiting status, open waits, lease and lane exemption across a runner
//     or herdr restart. Reconcile adopts cold runs without a terminal, and
//     converts a warm waiting run whose terminal vanished to cold rather
//     than abandoning it.
//
// On wake the claim loop serves the waking cold run like any other wake; the
// runner relaunches `pi --session <run id>` in the kept worktree (PiLayer's
// PrepareResume), reports the new hc_addr (which clears cold_parked_at on the
// server) and delivers the pending wake steering row. If pi-vcc compacted at
// cold park, the first wake skips a second /pi-vcc and appends the vcc_recall
// note instead.
//
// Only pi backends are cold parked: compaction uses pi-vcc and resume was
// verified on its providers (claude-bridge, antigravity, opencode-go,
// dandelion0). claude/agy CLI backends stay warm as before.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/runner/observe"
	"shamrock.systems/projects/internal/workspace"
)

const defaultColdParkAfter = 30 * time.Minute

func (r *Runner) coldParkAfter() time.Duration {
	if r.cfg.ColdParkAfter > 0 {
		return r.cfg.ColdParkAfter
	}
	return defaultColdParkAfter
}

func coldParkEligible(backend string) bool {
	return observe.CLIForBackend(backend) == "pi"
}

func hcNameFor(runID string) string {
	short := runID
	if len(short) > 8 {
		short = short[:8]
	}
	return "proj-" + short
}

func runWorkspaceSpec(run model.AgentRun) workspace.Spec {
	return workspace.Spec{
		Project:    run.ProjectSlug,
		RepoURL:    run.RepoURL,
		BaseBranch: run.BaseBranch,
		TicketKey:  run.TicketKey,
		RunID:      run.ID,
		Role:       run.AssumedRole,
		PRURL:      run.TicketPRURL,
	}
}

// markColdParked tells the server that a run is cold parked. It is best
// effort: the runner keeps coldNotified=false and retries on later ticks so
// a brief server outage right after the terminal is removed cannot leave the
// server believing a terminal still exists.
func (r *Runner) markColdParked(ctx context.Context, runID string, compacted bool) error {
	var out struct {
		RunStatus model.RunStatus `json:"run_status"`
	}
	code, err := r.apiPost(ctx, "/v1/runner/runs/"+runID+"/cold", map[string]any{"compacted": compacted}, &out)
	if err != nil {
		return err
	}
	if code != 0 && (code < 200 || code >= 300) {
		return fmt.Errorf("cold-park report: HTTP %d", code)
	}
	return nil
}

// coldParkDue enforces the two triggers: a waiting pi run past ColdParkAfter,
// and excess warm parked runs above MaxWarmParkedRuns (oldest first). It also
// retries a server cold report that failed earlier.
func (r *Runner) coldParkDue(ctx context.Context) {
	now := r.now()

	// Retry pending server reports for runs already cold locally.
	r.mu.Lock()
	type pendingReport struct {
		a         *activeRun
		id        string
		compacted bool
	}
	var reports []pendingReport
	for _, a := range r.active {
		if a.cold && !a.coldNotified && !a.ended && !a.coldResuming {
			reports = append(reports, pendingReport{a: a, id: a.run.ID, compacted: a.coldCompacted})
		}
	}
	r.mu.Unlock()
	for _, p := range reports {
		if err := r.markColdParked(ctx, p.id, p.compacted); err != nil {
			slog.Warn("runner: cold-park report failed; retrying later", "run_id", p.id, "err", err)
		} else {
			r.mu.Lock()
			p.a.coldNotified = true
			r.mu.Unlock()
		}
	}

	type warmInfo struct {
		a        *activeRun
		id       string
		at       time.Time
		waiting  bool
		waking   bool
		eligible bool
	}
	r.mu.Lock()
	var warm []warmInfo
	for _, a := range r.active {
		if a.ended || a.cold || a.coldResuming || !a.launched || a.hcAddr == "" {
			continue
		}
		waiting := a.waiting || a.run.Status == model.RunWaiting
		waking := a.waking || a.run.Status == model.RunWaking
		if !waiting && !waking {
			continue
		}
		at := a.parkedAt
		if at.IsZero() && a.run.WaitStartedAt != nil {
			at = *a.run.WaitStartedAt
		}
		if at.IsZero() {
			at = now
		}
		warm = append(warm, warmInfo{
			a: a, id: a.run.ID, at: at, waiting: waiting && !waking, waking: waking,
			eligible: coldParkEligible(a.run.Backend),
		})
	}
	r.mu.Unlock()
	if len(warm) == 0 {
		return
	}

	sort.SliceStable(warm, func(i, j int) bool {
		if !warm[i].at.Equal(warm[j].at) {
			return warm[i].at.Before(warm[j].at)
		}
		if warm[i].waiting != warm[j].waiting {
			return warm[i].waiting
		}
		return warm[i].id < warm[j].id
	})
	after := r.coldParkAfter()
	chosen := map[string]string{}
	remaining := len(warm)
	for _, w := range warm {
		if !w.eligible || !w.waiting || now.Sub(w.at) < after {
			continue
		}
		chosen[w.id] = fmt.Sprintf("waited %s (limit %s)", now.Sub(w.at).Round(time.Second), after)
		remaining--
	}
	if remaining > model.MaxWarmParkedRuns {
		candidates := make([]warmInfo, 0, len(warm))
		for _, w := range warm {
			if w.eligible {
				if _, ok := chosen[w.id]; !ok {
					candidates = append(candidates, w)
				}
			}
		}
		sort.SliceStable(candidates, func(i, j int) bool {
			if !candidates[i].at.Equal(candidates[j].at) {
				return candidates[i].at.Before(candidates[j].at)
			}
			if candidates[i].waiting != candidates[j].waiting {
				return candidates[i].waiting
			}
			return candidates[i].id < candidates[j].id
		})
		for _, w := range candidates {
			if remaining <= model.MaxWarmParkedRuns {
				break
			}
			chosen[w.id] = fmt.Sprintf("above the warm cap (%d parked, cap %d)", remaining, model.MaxWarmParkedRuns)
			remaining--
		}
	}
	if len(chosen) == 0 {
		return
	}

	// Stable order: oldest first, then id (warm is already sorted).
	for _, w := range warm {
		reason, ok := chosen[w.id]
		if !ok {
			continue
		}
		if r.coldPark(ctx, w.a, reason) {
			slog.Info("runner: cold-parked run", "run_id", w.id, "backend", w.a.run.Backend, "reason", reason)
		}
	}
}

// coldPark compacts a warm parked pi run, exits pi, removes its hc terminal
// and records it cold, keeping the worktree and session. It returns true
// once the terminal is gone and the local run is cold (the server report may
// still be retrying).
func (r *Runner) coldPark(ctx context.Context, a *activeRun, reason string) bool {
	r.mu.Lock()
	if a.cold || a.ended || a.coldResuming || a.hcAddr == "" {
		r.mu.Unlock()
		return false
	}
	addr := a.hcAddr
	backend := a.run.Backend
	runID := a.run.ID
	a.coldResuming = true // serialise against sync/steering while the terminal changes
	r.mu.Unlock()

	unlockFailed := func() {
		r.mu.Lock()
		a.coldResuming = false
		r.mu.Unlock()
	}
	if !coldParkEligible(backend) {
		unlockFailed()
		return false
	}

	slog.Info("runner: cold-parking run", "run_id", runID, "reason", reason)
	compacted := true
	if err := r.hc.Send(ctx, addr, piVCCCommand); err != nil {
		compacted = false
		slog.Warn("runner: cold-park compaction send failed", "run_id", runID, "err", err)
	} else if err := r.hc.Wait(ctx, addr, int(r.wakeCompactTimeout()/time.Second)); err != nil {
		compacted = false
		slog.Warn("runner: cold-park compaction wait failed", "run_id", runID, "err", err)
	}

	killErr := r.hc.Kill(ctx, addr)
	if killErr != nil {
		slog.Warn("runner: cold-park kill failed", "run_id", runID, "err", killErr)
	}
	if err := r.hc.Rm(ctx, addr); err != nil {
		slog.Warn("runner: cold-park remove terminal failed", "run_id", runID, "err", err)
		unlockFailed()
		return false
	}

	r.mu.Lock()
	a.cold = true
	a.coldCompacted = compacted
	a.coldNotified = false
	a.coldResuming = false
	a.hcAddr = ""
	a.hcName = ""
	a.observer = nil
	r.mu.Unlock()

	if err := r.markColdParked(ctx, runID, compacted); err != nil {
		slog.Warn("runner: cold-park report failed; will retry", "run_id", runID, "err", err)
	} else {
		r.mu.Lock()
		a.coldNotified = true
		r.mu.Unlock()
	}
	return true
}

// resumeColdDue starts a cold resume for a cold run the server has already
// moved to working (a claim that crashed before launch, or an adopted cold
// run left working). Waking cold runs wait for the claim loop to grant a
// lane first.
func (r *Runner) resumeColdDue(ctx context.Context) {
	r.mu.Lock()
	var due []*activeRun
	for _, a := range r.active {
		if a.ended || !a.cold || a.coldResuming || a.hcAddr != "" {
			continue
		}
		if a.run.Status == model.RunWorking {
			a.coldResuming = true
			due = append(due, a)
		}
	}
	r.mu.Unlock()
	for _, a := range due {
		go r.resumeCold(ctx, a)
	}
}

// startColdResume launches a cold run's resume in the background from the
// claim loop or resumeColdDue. Callers may already hold coldResuming.
func (r *Runner) startColdResume(ctx context.Context, a *activeRun) {
	r.mu.Lock()
	if a.coldResuming || a.ended {
		r.mu.Unlock()
		return
	}
	a.coldResuming = true
	r.mu.Unlock()
	go r.resumeCold(ctx, a)
}

func (r *Runner) failColdResume(ctx context.Context, a *activeRun, reason string) {
	slog.Warn("runner: cold resume failed", "run_id", a.run.ID, "reason", reason)
	r.mu.Lock()
	a.coldResuming = false
	if a.hcAddr != "" {
		// A new terminal was launched before the failure; abandon it as a
		// failed run (cleanup kills it) rather than treating it as a lost
		// terminal that should be left running.
		a.cold = false
	}
	r.mu.Unlock()
	if err := r.abandon(ctx, a, model.RunFailed, "could not resume its cold-parked session: "+reason); err != nil {
		slog.Warn("runner: abandoning unresumed cold run failed", "run_id", a.run.ID, "err", err)
	}
}

// resumeCold relaunches a cold-parked run's pi session in its kept worktree
// with `pi --session <run id>`, reports the new hc terminal (clearing the
// server's cold marker) and lets processSteering deliver the pending wake.
func (r *Runner) resumeCold(ctx context.Context, a *activeRun) {
	r.mu.Lock()
	if a.ended {
		a.coldResuming = false
		r.mu.Unlock()
		return
	}
	run := a.run
	ws := a.ws
	tokenFile := a.tokenFile
	if tokenFile == "" {
		tokenFile = r.tokenPath(run.ID)
		a.tokenFile = tokenFile
	}
	wasCompacted := a.coldCompacted || run.ColdCompacted
	a.coldCompacted = wasCompacted
	turns := a.turns
	nudges := a.nudges
	r.mu.Unlock()

	if err := r.assumeRunToken(ctx, a); err != nil {
		r.failColdResume(ctx, a, "token: "+err.Error())
		return
	}
	if ws.Dir == "" {
		spec := runWorkspaceSpec(run)
		if loc, ok := r.ws.Locate(spec); ok {
			ws = loc
		} else {
			var err error
			ws, err = r.ws.Prepare(ctx, spec)
			if err != nil {
				r.failColdResume(ctx, a, "workspace: "+err.Error())
				return
			}
		}
		r.mu.Lock()
		a.ws = ws
		a.workDir = ws.Dir
		r.mu.Unlock()
	}

	argv, err := ResolveBackendCommand(run.Backend, exec.LookPath)
	if err != nil {
		r.failColdResume(ctx, a, err.Error())
		return
	}
	observer := observe.ForBackend(run, r.hc)
	r.mu.Lock()
	a.observer = observer
	r.mu.Unlock()
	extraArgv, extraEnv := observe.PrepareArgs(observer, run, ws, true)
	argv = append(argv, extraArgv...)
	if observe.CLIForBackend(run.Backend) == "pi" {
		agentDir, err := r.preparePiAgentDir(run.ID, run.AssumedRole)
		if err != nil {
			r.failColdResume(ctx, a, "pi agent dir: "+err.Error())
			return
		}
		if extraEnv == nil {
			extraEnv = map[string]string{}
		}
		extraEnv["PI_CODING_AGENT_DIR"] = agentDir
	}

	envFile := filepath.Join(r.runtimeDir(), run.ID+".env")
	var envBody strings.Builder
	fmt.Fprintf(&envBody, "PROJECT_MCP_TOKEN_FILE=%s\nPROJECT_RUN_ID=%s\nPROJECT_TICKET_KEY=%s\nPROJECT_ASSUME_ROLE=%s\n",
		shellQuote(tokenFile), shellQuote(run.ID), shellQuote(run.TicketKey), shellQuote(run.AssumedRole))
	for _, k := range sortedEnvKeys(extraEnv) {
		fmt.Fprintf(&envBody, "%s=%s\n", k, shellQuote(extraEnv[k]))
	}
	if err := os.WriteFile(envFile, []byte(envBody.String()), 0o600); err != nil {
		r.failColdResume(ctx, a, err.Error())
		return
	}

	hcName := hcNameFor(run.ID)
	hcArgs := []string{
		"run", "--bg", "--json", "--no-parent", "--no-notify",
		"--name", hcName,
		"--cwd", ws.Dir,
		"--",
		"bash", "-c", `set -a; . "$1"; set +a; rm -f "$1"; shift; exec "$@"`, "_", envFile,
	}
	hcArgs = append(hcArgs, argv...)

	out, err := r.hc.RunBG(ctx, hcArgs)
	if err != nil {
		_ = os.Remove(envFile)
		r.failColdResume(ctx, a, fmt.Sprintf("hc run: %v (%s)", err, strings.TrimSpace(string(out))))
		return
	}
	var hcRes struct {
		Address string `json:"address"`
	}
	if err := json.Unmarshal(out, &hcRes); err != nil || hcRes.Address == "" {
		r.failColdResume(ctx, a, "hc run returned unexpected json: "+string(out))
		return
	}
	r.mu.Lock()
	a.hcAddr = hcRes.Address
	a.hcName = hcName
	r.mu.Unlock()

	_ = r.hc.Wait(ctx, hcRes.Address, 90)
	r.mu.Lock()
	ended := a.ended
	r.mu.Unlock()
	if ended {
		// The run ended server-side while the resume was launching; close the
		// fresh terminal instead of reviving a closed run.
		r.mu.Lock()
		a.coldResuming = false
		a.hcAddr = ""
		a.hcName = ""
		r.mu.Unlock()
		_ = r.hc.Kill(ctx, hcRes.Address)
		_ = r.hc.Rm(ctx, hcRes.Address)
		_ = os.RemoveAll(r.piAgentDir(run.ID))
		return
	}
	if st, err := r.hc.Get(ctx, hcRes.Address); err == nil && st.RunState() == "finished" {
		r.failColdResume(ctx, a, "the resumed pi session exited at launch")
		return
	}
	if !r.postStatusUntilAcked(ctx, a, model.RunWorking, turns, nudges, "") {
		r.failColdResume(ctx, a, "status report failed")
		return
	}

	r.mu.Lock()
	a.cold = false
	a.coldNotified = false
	a.coldResuming = false
	a.waiting = false
	a.waking = false
	a.launched = true
	a.addrPosted = true
	a.state = model.RunIdle
	a.idleSince = r.now()
	if !a.run.Status.IsActive() {
		a.ended = true
		a.endedAt = r.now()
	}
	a.run.ColdParkedAt = nil
	a.run.ColdCompacted = false
	runActive := !a.ended
	r.mu.Unlock()
	if !runActive {
		return
	}

	slog.Info("runner: resumed cold-parked run", "run_id", run.ID, "backend", run.Backend, "hc", hcRes.Address)
	r.processSteering(ctx)
}
