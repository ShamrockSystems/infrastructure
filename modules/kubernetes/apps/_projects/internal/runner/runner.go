package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/redact"
	"shamrock.systems/projects/internal/runner/observe"
	"shamrock.systems/projects/internal/usage"
	"shamrock.systems/projects/internal/workspace"
)

type Lane string

const (
	LaneStrata Lane = "strata"
	LaneP4000  Lane = "p4000"
	LaneCloud  Lane = "cloud"
)

func ClassifyLane(backend string) Lane {
	b := strings.ToLower(strings.TrimSpace(backend))
	switch {
	case strings.HasPrefix(b, "qwen4"), strings.HasPrefix(b, "qwen9b"):
		return LaneP4000
	case strings.HasPrefix(b, "qwen"), strings.HasPrefix(b, "local"), b == "":
		return LaneStrata
	default:
		return LaneCloud
	}
}

func PrefixesForLane(l Lane) []string {
	switch l {
	case LaneStrata:
		return []string{"qwen", "local"}
	case LaneP4000:
		return []string{"qwen4", "qwen9b"}
	case LaneCloud:
		return []string{"go:", "pi:", "claude", "agy"}
	default:
		return nil
	}
}

// commandCodeDeepSeekModel is the only Command Code model the pi: branch
// allows (matching herdr's spawn.sh allowlist): the subscription's API plan
// entitles DeepSeek V4.1 Flash, not the rest of Command Code's catalog.
const commandCodeDeepSeekModel = "commandcode/deepseek/deepseek-v4.1-flash"

// ResolveBackendCommand turns a backend spec (e.g. "qwen:low", "qwen4:low",
// "go:muse-ember-1.1-free:high", "pi:commandcode/deepseek/deepseek-v4.1-flash:high")
// into argv for hc run without matching hc templates.
func ResolveBackendCommand(backend string, lookup func(string) (string, error)) ([]string, error) {
	parts := strings.SplitN(backend, ":", 3)
	kind := parts[0]
	arg1 := ""
	arg2 := ""
	if len(parts) > 1 {
		arg1 = parts[1]
	}
	if len(parts) > 2 {
		arg2 = parts[2]
	}

	piBin := func() (string, error) {
		return lookup("pi")
	}

	switch kind {
	case "qwen", "local", "":
		bin, err := piBin()
		if err != nil {
			return nil, err
		}
		lvl := arg1
		if lvl == "" {
			lvl = "low"
		}
		return []string{bin, "--model", "dandelion0/Qwen3.8-Flash-Next-UD-IQ4_XS-Strata", "--thinking", lvl}, nil
	case "qwen4":
		bin, err := piBin()
		if err != nil {
			return nil, err
		}
		lvl := arg1
		if lvl == "" {
			lvl = "low"
		}
		return []string{bin, "--model", "dandelion0/Qwen4-35B-A3B-UD-Q4_K_XL", "--thinking", lvl}, nil
	case "qwen9b":
		bin, err := piBin()
		if err != nil {
			return nil, err
		}
		lvl := arg1
		if lvl == "" {
			lvl = "low"
		}
		return []string{bin, "--model", "dandelion0/Qwen3.5-9B-UD-Q4_K_XL", "--thinking", lvl}, nil
	case "go":
		if arg1 != "muse-ember-1.1-free" && arg1 != "deepseek-v4.1-flash" {
			return nil, fmt.Errorf("disallowed opencode-go model %q", arg1)
		}
		bin, err := piBin()
		if err != nil {
			return nil, err
		}
		lvl := arg2
		if lvl == "" {
			lvl = "high"
		}
		return []string{bin, "--model", "opencode-go/" + arg1, "--thinking", lvl}, nil
	case "pi":
		if arg1 == "" {
			return nil, errors.New("pi:MODEL required")
		}
		m := arg1
		if !strings.Contains(m, "/") {
			m = "claude-bridge/" + m
		}
		if strings.HasPrefix(m, "opencode/") {
			return nil, fmt.Errorf("disallowed provider in %q", m)
		}
		if strings.HasPrefix(strings.ToLower(m), "commandcode/") && m != commandCodeDeepSeekModel {
			return nil, fmt.Errorf("disallowed commandcode model %q", m)
		}
		bin, err := piBin()
		if err != nil {
			return nil, err
		}
		lvl := arg2
		if lvl == "" {
			lvl = "medium"
			// Command Code DeepSeek supports off|low|high|max, not medium;
			// default to high when the spec omits the thinking level.
			if m == commandCodeDeepSeekModel {
				lvl = "high"
			}
		}
		return []string{bin, "--model", m, "--thinking", lvl}, nil
	case "claude":
		bin, err := lookup("claude")
		if err != nil {
			return nil, err
		}
		argv := []string{bin}
		if arg1 != "" {
			argv = append(argv, "--model", arg1)
		}
		return argv, nil
	case "agy":
		bin, err := lookup("agy")
		if err != nil {
			return nil, err
		}
		argv := []string{bin}
		if arg1 != "" {
			argv = append(argv, "--model", arg1)
		}
		return argv, nil
	default:
		return nil, fmt.Errorf("unknown backend %q", backend)
	}
}

// PrefixesWithCapacity drops the prefixes of lanes that are already full,
// counting the launched runs' backends.
func PrefixesWithCapacity(prefixes, launchedBackends []string, limits map[Lane]int) []string {
	counts := map[Lane]int{}
	for _, b := range launchedBackends {
		counts[ClassifyLane(b)]++
	}
	var out []string
	for _, p := range prefixes {
		l := ClassifyLane(p)
		if lim, ok := limits[l]; ok && counts[l] >= lim {
			continue
		}
		out = append(out, p)
	}
	return out
}

// BackendAllowed reports whether a queued run's backend may be claimed with
// these prefixes. A prefix only admits backends of its own lane: "qwen" is
// a prefix of "qwen4:low" too, which runs on the P4000.
func BackendAllowed(backend string, prefixes []string) bool {
	lane := ClassifyLane(backend)
	for _, p := range prefixes {
		if strings.HasPrefix(backend, p) && ClassifyLane(p) == lane {
			return true
		}
	}
	return false
}

// ── Run lifecycle ────────────────────────────────────────────────────────
//
// The runner owns each run's hc terminal from launch to removal. The
// database owns the run's status: the runner reconciles with it at start
// (adopting the runs a restart left behind, killing orphaned terminals) and
// every heartbeat (dropping runs that ended server-side, e.g. by
// finish_run). Its own view only drives the watchdog, which nudges an agent
// that went idle without calling finish_run and, failing that, closes the
// run as unreported with the tail of its terminal.

// heartbeatEvery is how often the runner reports its runs. The server marks
// a run lost after lifecycle.StaleAfter without one.
const heartbeatEvery = 10 * time.Second

// endGrace is how long a run that ended server-side may keep working (its
// agent wrapping up after finish_run) before its terminal is killed.
const endGrace = 2 * time.Minute

// defaultStatusRetryEvery is how often a failed status POST is retried while
// the Projects server is unreachable.
const defaultStatusRetryEvery = 2 * time.Second

// lostAfter consecutive failed `hc get`s mark a terminal lost.
const lostAfter = 3

// tokenRenewBefore: renew a run's STS token when less than this is left.
const tokenRenewBefore = 20 * time.Minute

type activeRun struct {
	run    model.AgentRun
	lane   Lane
	hcAddr string
	hcName string

	launched bool // prompt delivered (or adopted): the watchdog applies
	state    model.RunStatus
	turns    int
	// addrPosted and ackedNudges track what the server last acked on
	// /status; state and turns only advance on a successful POST so a
	// failed send is retried on the next tick.
	addrPosted  bool
	ackedNudges int

	lostStreak int
	idleSince  time.Time
	lastNudge  time.Time
	nudges     int
	overtimeAt time.Time
	adopted    bool // re-adopted after a restart, not yet evaluated

	ended   bool // ended server-side; kill once quiet or after endGrace
	endedAt time.Time

	// waiting/waking mirror the server's parked status: the run has an open
	// wait (waiting) or a pending wake row (waking). Parked runs are exempt
	// from nudges/overtime/StaleAdoptIdle and hold no lane slot.
	waiting bool
	waking  bool
	// parkedAt is when the current wait began, kept until the wake claim
	// turns it into wakeWaited, which the wake's delivery reads to decide
	// on compaction (wake_compact.go). wakeClaimed marks a wake served by
	// the claim loop, i.e. one that ended a real wait.
	parkedAt    time.Time
	wakeWaited  time.Duration
	wakeClaimed bool

	// Cold parking (INFRA-37-J): cold marks a waiting/waking run whose pi
	// process was compacted, exited and hc terminal removed; its worktree and
	// pi session stay for `pi --session <run id>` on wake. coldCompacted
	// makes the first wake skip a second /pi-vcc and append the vcc_recall
	// note; coldNotified means the server has cold_parked_at; coldResuming
	// serialises a resume launch.
	cold          bool
	coldCompacted bool
	coldNotified  bool
	coldResuming  bool

	tokenFile string
	tokenExp  time.Time

	ws      workspace.Workspace
	workDir string // the terminal's cwd: the sweep leaves it alone

	observer     observe.Observer
	activity     model.RunActivity
	activityGate activityGate
	app          string // last hc status.app, selects the screen-chrome filter

	// progressKey summarises the activity counters that move only when the
	// agent gets somewhere (a reply, a tool call, output tokens);
	// progressAt is when it last changed. Provider errors and retries do
	// not move it.
	progressKey string
	progressAt  time.Time
}

// noteProgress records the time the run's progress counters last moved.
func (a *activeRun) noteProgress(now time.Time) {
	c := a.activity.Counters
	key := fmt.Sprintf("%d/%d/%d/%d", a.activity.Turn, c.AssistantMessages, c.ToolCalls, c.OutputTokens)
	if key != a.progressKey || a.progressAt.IsZero() {
		a.progressKey, a.progressAt = key, now
	}
}

// providerErrorRe matches the provider failures that retrying in the same
// session does not fix: quota and rate limits, and auth.
var providerErrorRe = regexp.MustCompile(`(?i)\b(429|quota|rate.?limit|too many requests|insufficient|credit|billing|usage limit|401|403|unauthori[sz]ed|forbidden|invalid api key|authentication)`)

// providerErrorStreak is how many provider errors in a row, as the newest
// activity entries, close a run.
const providerErrorStreak = 3

// providerFailure returns the newest error's summary when the run's last
// providerErrorStreak activity entries (nudges aside) are all assistant
// errors from the provider, or "".
func providerFailure(recent []model.ActivityRecent) string {
	n := 0
	newest := ""
	for i := len(recent) - 1; i >= 0 && n < providerErrorStreak; i-- {
		e := recent[i]
		if e.Kind == model.RecentNudge {
			continue
		}
		if e.Kind != model.RecentError || e.Tool != "" || !providerErrorRe.MatchString(e.Summary) {
			return ""
		}
		if newest == "" {
			newest = e.Summary
		}
		n++
	}
	if n < providerErrorStreak {
		return ""
	}
	return newest
}

type Runner struct {
	cfg        config.Config
	httpClient *http.Client
	hc         hcClient
	ws         *workspace.Manager
	now        func() time.Time

	tokMu     sync.Mutex
	kcToken   string
	kcTokenAt time.Time

	// apiPostFn lets tests intercept runner API calls; nil uses the real one.
	apiPostFn func(ctx context.Context, path string, payload any, dst any) (int, error)
	// ghFn lets tests replace the gh CLI; nil runs gh.
	ghFn func(ctx context.Context, args ...string) ([]byte, error)
	// statusRetryEvery overrides the status retry interval in tests.
	statusRetryEvery time.Duration

	mu     sync.Mutex
	active map[string]*activeRun
	// unacked holds steering rows that were delivered but whose ack did
	// not reach the server (id -> the delivery error, "" for none). The
	// next poll returns them still pending; they are acked again instead
	// of being sent a second time, which cost a full model turn each.
	unacked       map[string]string
	reconciled    bool
	lastHeartbeat time.Time
	lastSweep     time.Time

	// Probe now (INFRA-77, prs.go): probeWant is the projects to probe at
	// once and probeKick wakes the probe loop; pushSeq is the heartbeat's
	// github.push cursor, valid once pushPrimed.
	probeMu    sync.Mutex
	probeWant  map[string]bool
	probeKick  chan struct{}
	pushSeq    int64
	pushPrimed bool
}

// sweepEvery is how often the runner sweeps worktrees.
const sweepEvery = 10 * time.Minute

func New(cfg config.Config) *Runner {
	return &Runner{
		cfg:        cfg,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		hc:         execHC{},
		ws:         workspace.NewManager(cfg.WorkspaceRoot),
		now:        time.Now,
		active:     make(map[string]*activeRun),
		probeKick:  make(chan struct{}, 1),
	}
}

func (r *Runner) getKeycloakToken(ctx context.Context) (string, error) {
	r.tokMu.Lock()
	if r.kcToken != "" && time.Since(r.kcTokenAt) < 3*time.Minute {
		tok := r.kcToken
		r.tokMu.Unlock()
		return tok, nil
	}
	r.tokMu.Unlock()

	assertion, err := os.ReadFile(r.cfg.KeycloakTokenPath)
	if err != nil {
		return "", err
	}
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
	form.Set("client_assertion", strings.TrimSpace(string(assertion)))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.KeycloakTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("keycloak %d: %s", resp.StatusCode, string(b))
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	r.tokMu.Lock()
	r.kcToken = out.AccessToken
	r.kcTokenAt = time.Now()
	r.tokMu.Unlock()
	return out.AccessToken, nil
}

func (r *Runner) apiPost(ctx context.Context, path string, payload any, dst any) (int, error) {
	if r.apiPostFn != nil {
		return r.apiPostFn(ctx, path, payload, dst)
	}
	tok, err := r.getKeycloakToken(ctx)
	if err != nil {
		return 0, err
	}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.ProjectsAPIURL+path, bytes.NewReader(b))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && dst != nil && len(body) > 0 {
		if err := json.Unmarshal(body, dst); err != nil {
			return resp.StatusCode, err
		}
	}
	if resp.StatusCode >= 400 {
		return resp.StatusCode, fmt.Errorf("%s: HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return resp.StatusCode, nil
}

func (r *Runner) statusRetryInterval() time.Duration {
	if r.statusRetryEvery > 0 {
		return r.statusRetryEvery
	}
	return defaultStatusRetryEvery
}

// postRunStatus posts one status update, always carrying hc_addr and hc_name
// so a boot report lost to a server restart is repaired by any later status
// update. The fields already existed on /status, so the payload is additive
// and an older server keeps accepting it. It reports true only when the
// server acknowledged the POST.
func (r *Runner) postRunStatus(ctx context.Context, a *activeRun, status model.RunStatus, turnCount, nudges int, lastErr string) bool {
	r.mu.Lock()
	hcAddr, hcName := a.hcAddr, a.hcName
	r.mu.Unlock()
	payload := map[string]any{
		"status":      status,
		"hc_addr":     hcAddr,
		"hc_name":     hcName,
		"turn_count":  turnCount,
		"nudge_count": nudges,
	}
	if lastErr != "" {
		payload["last_error"] = lastErr
	}
	var out struct {
		RunStatus model.RunStatus `json:"run_status"`
	}
	code, err := r.apiPost(ctx, "/v1/runner/runs/"+a.run.ID+"/status", payload, &out)
	if err != nil {
		slog.Warn("runner: status post failed", "run_id", a.run.ID, "status", status, "err", err)
		return false
	}
	if code != 0 && (code < 200 || code >= 300) {
		slog.Warn("runner: status post failed", "run_id", a.run.ID, "status", status, "http", code)
		return false
	}
	if out.RunStatus != "" {
		r.mu.Lock()
		a.run.Status = out.RunStatus
		a.waiting = out.RunStatus == model.RunWaiting
		a.waking = out.RunStatus == model.RunWaking
		if a.waiting && a.parkedAt.IsZero() {
			// The status reply carries no wait_started_at; the next
			// heartbeat replaces this with the server's.
			a.parkedAt = r.now()
		}
		r.mu.Unlock()
	}
	return true
}

// postStatusUntilAcked retries a status update until the server acknowledges
// it or ctx ends.
func (r *Runner) postStatusUntilAcked(ctx context.Context, a *activeRun, status model.RunStatus, turnCount, nudges int, lastErr string) bool {
	for {
		if r.postRunStatus(ctx, a, status, turnCount, nudges, lastErr) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(r.statusRetryInterval()):
		}
	}
}

// abandonUntilAcked closes a run through /abandon, retrying until the
// server acknowledges it or ctx ends. A run already closed counts as acked.
func (r *Runner) abandonUntilAcked(ctx context.Context, runID string, status model.RunStatus, reason string) bool {
	for {
		code, err := r.apiPost(ctx, "/v1/runner/runs/"+runID+"/abandon", map[string]any{"status": status, "reason": reason}, nil)
		if code == http.StatusNotFound || (err == nil && (code == 0 || (code >= 200 && code < 300))) {
			return true
		}
		slog.Warn("runner: abandon post failed", "run_id", runID, "http", code, "err", err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(r.statusRetryInterval()):
		}
	}
}

func (r *Runner) laneLimits() map[Lane]int {
	return map[Lane]int{
		LaneStrata: r.cfg.StrataMaxConcurrent,
		LaneP4000:  r.cfg.P4000MaxConcurrent,
		LaneCloud:  r.cfg.CloudMaxConcurrent,
	}
}

func (r *Runner) availablePrefixes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	counts := map[Lane]int{}
	for _, a := range r.active {
		// Waiting and waking runs hold no lane slot: waiting freed it when
		// parked, waking is waiting to be claimed back onto a slot.
		if a.waiting || a.waking || a.state == model.RunWaiting || a.state == model.RunWaking ||
			a.run.Status == model.RunWaiting || a.run.Status == model.RunWaking {
			continue
		}
		counts[a.lane]++
	}
	var prefixes []string
	for _, l := range []Lane{LaneStrata, LaneP4000, LaneCloud} {
		if counts[l] < r.laneLimits()[l] {
			prefixes = append(prefixes, PrefixesForLane(l)...)
		}
	}
	return prefixes
}

func (r *Runner) Run(ctx context.Context) error {
	interval := time.Duration(r.cfg.RunnerPollIntervalMs) * time.Millisecond
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	slog.Info("herdr-runner started", "api", r.cfg.ProjectsAPIURL, "workspaces", r.cfg.WorkspaceRoot, "lane_limits", r.laneLimits())
	if r.cfg.UsageProbes {
		go r.probeUsage(ctx)
	}
	if r.cfg.PRProbes {
		go r.prProbeLoop(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			r.step(ctx)
		}
	}
}

func (r *Runner) step(ctx context.Context) {
	// 0. After a start, take back the runs a previous runner left, before
	//    claiming anything (lane counts depend on them).
	if !r.reconciled {
		if err := r.reconcile(ctx); err != nil {
			slog.Warn("runner: reconcile failed", "err", err)
			return
		}
		r.reconciled = true
	}

	// 1. Poll the terminals and run the watchdog, then cold-park due warm
	//    runs and resume any cold run the server already moved to working.
	r.syncActiveRuns(ctx)
	r.coldParkDue(ctx)
	r.resumeColdDue(ctx)

	// 2. Report to the server and learn which runs ended there.
	if r.now().Sub(r.lastHeartbeat) >= heartbeatEvery {
		if err := r.heartbeat(ctx); err != nil {
			slog.Warn("runner: heartbeat failed", "err", err)
		}
	}

	// 3. Deliver pending steering messages; keep run tokens fresh; remove
	//    worktrees whose tickets are finished.
	r.processSteering(ctx)
	r.renewTokens(ctx)
	if r.now().Sub(r.lastSweep) >= sweepEvery {
		r.lastSweep = r.now()
		r.sweepWorkspaces(ctx)
	}

	// 4. Claim a new queued run if a GPU/cloud lane has capacity.
	prefixes := r.availablePrefixes()
	if len(prefixes) == 0 {
		return
	}
	var run model.AgentRun
	code, err := r.apiPost(ctx, "/v1/runner/claim", map[string]any{
		"allowed_prefixes": prefixes,
		"lane_limits":      r.laneLimits(),
	}, &run)
	if err != nil {
		slog.Warn("runner: claim failed", "err", err)
		return
	}
	if code == http.StatusNoContent || run.ID == "" {
		return
	}
	// launchRun's failure path and cleanup delete from r.active in their
	// own goroutines; an unlocked read beside them is a fatal map race.
	r.mu.Lock()
	existing := r.active[run.ID]
	r.mu.Unlock()
	if existing != nil {
		// A waking run already tracked here was served by the claim loop:
		// it got its lane slot back, so deliver its pending wake steering
		// row instead of launching a second terminal. A cold-parked run has
		// no terminal: relaunch `pi --session` first, then deliver the wake.
		r.mu.Lock()
		cold := existing.cold || run.ColdParkedAt != nil
		takeWaited(existing, run, r.now())
		existing.waiting = false
		existing.waking = false
		existing.run.Status = run.Status
		existing.run.CacheTTLSeconds = run.CacheTTLSeconds
		existing.run.WaitedSeconds = run.WaitedSeconds
		existing.run.WaitStartedAt = run.WaitStartedAt
		existing.run.WaitingOn = run.WaitingOn
		existing.run.WaitUntil = run.WaitUntil
		existing.run.ColdParkedAt = run.ColdParkedAt
		existing.run.ColdCompacted = run.ColdCompacted
		if run.ColdCompacted {
			existing.coldCompacted = true
		}
		if cold {
			existing.cold = true
			if existing.coldResuming {
				r.mu.Unlock()
				return
			}
			existing.coldResuming = true
			r.mu.Unlock()
			slog.Info("runner: claimed cold wake", "run_id", run.ID, "backend", run.Backend, "ticket", run.TicketKey)
			go r.resumeCold(ctx, existing)
			return
		}
		// Local state stays idle until the woken terminal reports working,
		// so the next poll doesn't POST idle and re-park the run mid-turn.
		existing.state = model.RunIdle
		existing.idleSince = r.now()
		r.mu.Unlock()
		slog.Info("runner: claimed wake", "run_id", run.ID, "backend", run.Backend, "ticket", run.TicketKey)
		r.processSteering(ctx)
		return
	}
	ar := &activeRun{
		run:       run,
		lane:      ClassifyLane(run.Backend),
		state:     model.RunBooting,
		tokenFile: r.tokenPath(run.ID),
		observer:  observe.ForBackend(run),
		activity:  newRunActivity(run.Backend),
	}
	r.mu.Lock()
	r.active[run.ID] = ar
	r.mu.Unlock()
	slog.Info("runner: claimed run", "run_id", run.ID, "backend", run.Backend, "role", run.AssumedRole, "ticket", run.TicketKey)

	go r.launchRun(ctx, ar)
}

// runtimeDir holds the runner's per-run files (STS tokens, pi agent dirs):
// $XDG_RUNTIME_DIR/projects-runner, or a per-user /tmp directory without one.
func (r *Runner) runtimeDir() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = fmt.Sprintf("/tmp/projects-runner-%d", os.Getuid())
	}
	return filepath.Join(dir, "projects-runner")
}

func (r *Runner) tokenPath(runID string) string {
	return filepath.Join(r.runtimeDir(), runID+".token")
}

// assumeRunToken mints the run's STS token and writes it to its token file
// (atomically: the agent's MCP bridge reads it on every call).
func (r *Runner) assumeRunToken(ctx context.Context, ar *activeRun) error {
	var out struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	code, err := r.apiPost(ctx, "/v1/sts/assume", map[string]any{
		"role":        ar.run.AssumedRole,
		"projects":    []string{ar.run.ProjectSlug},
		"session_ref": model.RunSessionRef(ar.run.ID),
		"ttl":         "4h",
	}, &out)
	if err != nil || code != http.StatusOK || out.Token == "" {
		return fmt.Errorf("sts assume failed (http %d, err=%v)", code, err)
	}
	if err := os.MkdirAll(r.runtimeDir(), 0o700); err != nil {
		return err
	}
	// A temp file of its own: renewTokens (in step) and resumeCold (in its
	// goroutine) can both renew one run's token, and a shared ".tmp" path
	// let one rename the other's half-written file into place.
	f, err := os.CreateTemp(filepath.Dir(ar.tokenFile), filepath.Base(ar.tokenFile)+".*.tmp")
	if err != nil {
		return err
	}
	_, werr := f.WriteString(out.Token + "\n")
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(f.Name(), ar.tokenFile)
	}
	if werr != nil {
		_ = os.Remove(f.Name())
		return werr
	}
	exp, err := time.Parse(time.RFC3339, out.ExpiresAt)
	if err != nil {
		exp = r.now().Add(30 * time.Minute)
	}
	r.mu.Lock()
	ar.tokenExp = exp
	r.mu.Unlock()
	return nil
}

func (r *Runner) renewTokens(ctx context.Context) {
	r.mu.Lock()
	var due []*activeRun
	for _, a := range r.active {
		if a.launched && !a.ended && (a.tokenExp.IsZero() || a.tokenExp.Sub(r.now()) < tokenRenewBefore) {
			due = append(due, a)
		}
	}
	r.mu.Unlock()
	for _, a := range due {
		if err := r.assumeRunToken(ctx, a); err != nil {
			slog.Warn("runner: token renewal failed", "run_id", a.run.ID, "err", err)
		}
	}
}

func (r *Runner) launchRun(ctx context.Context, ar *activeRun) {
	run := ar.run
	fail := func(msg string) {
		slog.Error("runner: launch failed", "run_id", run.ID, "err", msg)
		// Close it the way the watchdog closes any run that won't report:
		// the server records an outcome, emits the run's end, releases the
		// lease and moves the ticket on. A bare failed status did none of
		// that, which left the ticket leased and in progress.
		r.abandonUntilAcked(ctx, run.ID, model.RunFailed, "it could not be launched: "+msg)
		_ = os.Remove(ar.tokenFile)
		_ = os.RemoveAll(r.piAgentDir(run.ID))
		_ = r.ws.Release(ctx, ar.ws)
		r.mu.Lock()
		delete(r.active, run.ID)
		r.mu.Unlock()
	}

	argv, err := ResolveBackendCommand(run.Backend, exec.LookPath)
	if err != nil {
		fail(err.Error())
		return
	}
	if err := r.assumeRunToken(ctx, ar); err != nil {
		fail(err.Error())
		return
	}
	ws, err := r.ws.Prepare(ctx, workspace.Spec{
		Project:    run.ProjectSlug,
		RepoURL:    run.RepoURL,
		BaseBranch: run.BaseBranch,
		TicketKey:  run.TicketKey,
		RunID:      run.ID,
		Role:       run.AssumedRole,
		PRURL:      run.TicketPRURL,
	})
	if err != nil {
		fail("workspace: " + err.Error())
		return
	}
	r.mu.Lock()
	ar.ws = ws
	ar.workDir = ws.Dir
	observer := ar.observer
	r.mu.Unlock()
	if observer == nil {
		observer = observe.ForBackend(run)
		r.mu.Lock()
		ar.observer = observer
		r.mu.Unlock()
	}
	// Prepare runs before launch: extra argv/env pin the CLI session so the
	// observer can find it again on adoption after a runner restart.
	extraArgv, extraEnv := observer.Prepare(run, ws)
	argv = append(argv, extraArgv...)
	// pi declares only the run role's shamrock-projects tools directly: the
	// user-level mcp.json leaves the server deferred for interactive sessions,
	// so each pi run gets its own agent dir with a role-specific mcp.json.
	if observe.CLIForBackend(run.Backend) == "pi" {
		agentDir, err := r.preparePiAgentDir(run.ID, run.AssumedRole)
		if err != nil {
			fail("pi agent dir: " + err.Error())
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
		shellQuote(ar.tokenFile), shellQuote(run.ID), shellQuote(run.TicketKey), shellQuote(run.AssumedRole))
	for _, k := range sortedEnvKeys(extraEnv) {
		fmt.Fprintf(&envBody, "%s=%s\n", k, shellQuote(extraEnv[k]))
	}
	if err := os.WriteFile(envFile, []byte(envBody.String()), 0o600); err != nil {
		fail(err.Error())
		return
	}

	hcName := "proj-" + run.ID[:8]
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
		fail(fmt.Sprintf("hc run: %v (%s)", err, strings.TrimSpace(string(out))))
		return
	}
	var hcRes struct {
		Address string `json:"address"`
	}
	if err := json.Unmarshal(out, &hcRes); err != nil || hcRes.Address == "" {
		fail("hc run returned unexpected json: " + string(out))
		return
	}
	r.mu.Lock()
	ar.hcAddr = hcRes.Address
	ar.hcName = hcName
	r.mu.Unlock()
	// Retry until the server has the hc terminal recorded: a Projects restart
	// during launch must not leave hc_addr empty (a later runner restart
	// would then abandon a live run).
	if !r.postStatusUntilAcked(ctx, ar, model.RunBooting, 0, 0, "") {
		return
	}
	r.mu.Lock()
	ar.state = model.RunBooting
	ar.addrPosted = true
	r.mu.Unlock()

	// Wait for agent readiness (mirrors spawn.sh).
	_ = r.hc.Wait(ctx, hcRes.Address, 90)
	st0, _ := r.hc.Get(ctx, hcRes.Address)
	if st0.RunState() == "blocked" {
		// Leave it to the watchdog: blocked past BlockedTimeout is closed.
		slog.Warn("runner: agent blocked on a dialog at start", "run_id", run.ID)
	}

	if err := r.hc.Send(ctx, hcRes.Address, TaskPrompt(run, ws)); err != nil {
		fail("hc send failed: " + err.Error())
		_ = r.hc.Kill(ctx, hcRes.Address)
		return
	}

	for i := 1; i <= 15; i++ {
		cur, _ := r.hc.Get(ctx, hcRes.Address)
		if cur.RunState() == "working" || cur.RunState() == "error" || cur.Turn > st0.Turn {
			break
		}
		if i == 5 || i == 10 {
			_ = r.hc.Keys(ctx, hcRes.Address, "enter")
		}
		time.Sleep(1 * time.Second)
	}
	r.mu.Lock()
	ar.launched = true
	r.mu.Unlock()
}

// TaskPrompt is the first message a run's agent gets: who it is, its task,
// where it works, and the reporting contract the watchdog enforces.
func TaskPrompt(run model.AgentRun, ws workspace.Workspace) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Project: %s\nAssumed virtual role: %s\nRun ID: %s\n", run.ProjectSlug, run.AssumedRole, run.ID)
	if run.TicketKey != "" {
		fmt.Fprintf(&b, "Assigned ticket: %s\n", run.TicketKey)
	}
	b.WriteString("\n")
	b.WriteString(strings.TrimSpace(run.Prompt))
	b.WriteString("\n\n" + workspaceSection(ws))
	b.WriteString("\n\n" + reportingContract)
	return b.String()
}

func workspaceSection(ws workspace.Workspace) string {
	var b strings.Builder
	b.WriteString("## Workspace\n")
	switch {
	case ws.Review:
		fmt.Fprintf(&b, "- Your working directory, %s, is a detached checkout of pull request #%s's head in %s, removed when the run ends. Read it, build it, test it; don't commit, push or edit files there.", ws.Dir, ws.PR, ws.Repo)
	case ws.Main:
		fmt.Fprintf(&b, "- Your working directory, %s, is a detached checkout of origin/%s of %s, fetched just now and removed when the run ends. Read the repository here (rg, read, git log) rather than through gh api; don't commit, push or edit files, and don't touch other checkouts under ~/work.", ws.Dir, ws.Base, ws.Repo)
	case ws.Scratch && ws.Repo != "":
		fmt.Fprintf(&b, "- Your working directory, %s, is an empty scratch directory, removed when the run ends. You don't get a checkout: read the repository through the board, the tickets and `gh`, and don't edit any checkout under ~/work.", ws.Dir)
	case ws.Scratch:
		fmt.Fprintf(&b, "- Your working directory, %s, is an empty scratch directory, removed when the run ends. This project has no repository configured; don't edit any checkout under ~/work.", ws.Dir)
	default:
		fmt.Fprintf(&b, "- Your working directory, %s, is a git worktree of %s of your own, on branch `%s`. ", ws.Dir, ws.Repo, ws.Branch)
		if ws.Reused {
			b.WriteString("An earlier run on this ticket worked here: read `git status` and `git log` first and continue from where it stopped.")
		} else {
			fmt.Fprintf(&b, "It starts from origin/%s, fetched just now.", ws.Base)
		}
		fmt.Fprintf(&b, "\n- Commit on `%s` and push it (`git push -u origin %s`); open the pull request against `%s` with `gh pr create`. Never push to `%s`, and don't touch other checkouts under ~/work: other agents and the operator work there.", ws.Branch, ws.Branch, ws.Base, ws.Base)
		b.WriteString("\n- The worktree stays until the ticket closes or its PR merges, so a later run on this ticket (a fix-up after review) continues from it.")
	}
	return b.String()
}

const reportingContract = `## Reporting (required)
- Nobody reads this terminal. Anything you only say here is lost: record progress, questions and results with the shamrock-projects MCP tools (whoami, get_ticket, claim_ticket, post_message, transition_ticket, page_operator, finish_run).
- End the run by calling finish_run exactly once, as your last action, whatever happened. outcome: pr_opened (give pr_url) | done (deliverable posted without a PR) | no_change (nothing needed doing) | needs_info (numbered questions for the operator in the summary) | blocked (an external blocker) | failed (say what you tried). summary: what you did, what is left, and what the operator must decide.
- finish_run moves the ticket and releases your lease; you don't need transition_ticket or release_ticket at the end.
- Waiting: if you need to wait for an event (CI, another run, an operator reply) without polling or sitting idle, call wait_for_event with a filter (types/ticket/subject/source, optional CEL where) and a timeout (default 2h; max 24h for workers/reviewers, 7d for the orchestrator; at most 3 open waits). If it returns parked: true, END YOUR TURN immediately: do not call finish_run and do not reply with a message; your run is marked waiting, frees its model lane and keeps its ticket lease, and you will be woken in this session with the matching event (or wait.timeout when the deadline passes). A long wait, or one above herdr's warm cap, may be cold-parked: the runner compacts the context with pi-vcc, exits pi and removes the terminal while keeping your worktree, then relaunches the same pi session on wake (use vcc_recall if it says the context was compacted). Use cancel_wait to drop a wait you no longer need.
- If the MCP tools aren't available in this session, use the shell: ` + "`project-mcp call <tool> '<json arguments>'`" + `, and to finish: ` + "`project-mcp finish --outcome <outcome> [--pr-url <url>] <<'EOF'`" + ` with the summary on the following lines and EOF on the last.
- A session that goes idle without finish_run (and without an open wait) is reminded, then closed as unreported and its ticket set aside for triage.`

// nudgeMessage is the watchdog's reminder, sent into the agent's session.
func nudgeMessage(n, max int, interval time.Duration) string {
	if n < max {
		return "[herdr-runner] Your session went idle without calling finish_run. If your work is done, call finish_run now with an outcome and a summary of what you did and what is left. If you need the operator, call finish_run with outcome needs_info and your questions in the summary. If you are not done, carry on working. Don't answer with a plain message: nobody reads this terminal. (If the MCP tools aren't available: `project-mcp finish --outcome <outcome> [--pr-url <url>] <<'EOF'` ... `EOF`.)"
	}
	return fmt.Sprintf("[herdr-runner] Last reminder: this run will be closed as unreported in %s. Call finish_run now (outcome pr_opened, done, no_change, needs_info, blocked or failed, with a summary), or `project-mcp finish --outcome <outcome> <<'EOF'` ... `EOF` from the shell.", interval.Round(time.Minute))
}

func overtimeMessage(limit, interval time.Duration) string {
	return fmt.Sprintf("[herdr-runner] This run has reached its %s time limit. Stop here: commit and push what is worth keeping, then call finish_run within %s (failed or blocked if it isn't finished, with what is left in the summary).", limit, interval.Round(time.Minute))
}

// ── hc status and the watchdog ───────────────────────────────────────────

// mapHCState maps an hc status to a run status. pi reports "done" at the
// end of a turn: that is idle, waiting for input that no one will send.
func mapHCState(s string) model.RunStatus {
	switch s {
	case "working":
		return model.RunWorking
	case "blocked":
		return model.RunBlocked
	case "error":
		return model.RunFailed
	case "finished":
		return model.RunFinished
	case "lost":
		return model.RunLost
	default: // idle, done, ""
		return model.RunIdle
	}
}

type action int

const (
	actNone action = iota
	actNudge
	actOvertime
	actAbandon
)

type decision struct {
	act    action
	status model.RunStatus // for actAbandon
	reason string          // for actAbandon
}

func (r *Runner) maxRuntime(run model.AgentRun) time.Duration {
	if run.AssumedRole == "orchestrator" {
		return r.cfg.OrchestratorMaxRuntime
	}
	return r.cfg.WorkerMaxRuntime
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// decide is the watchdog: what to do about a launched run whose terminal
// is in state st (idleSince already updated), at now.
func (r *Runner) decide(ar *activeRun, st model.RunStatus, errMsg string, now time.Time) decision {
	abandon := func(status model.RunStatus, reason string) decision {
		return decision{act: actAbandon, status: status, reason: reason}
	}
	switch st {
	case model.RunFinished:
		return abandon(model.RunAbandoned, "the agent's process exited without calling finish_run")
	case model.RunFailed:
		if errMsg == "" {
			errMsg = "unknown error"
		}
		return abandon(model.RunFailed, "the agent's terminal reported an error: "+errMsg)
	case model.RunLost:
		if ar.lostStreak >= lostAfter {
			return abandon(model.RunLost, "its hc terminal disappeared")
		}
		return decision{}
	}

	// Parked runs (waiting on an event, or waking with a pending wake row)
	// are not nudged, are not over time and are never StaleAdoptIdle: the
	// watchdog leaves them alone until they are woken and working again.
	if ar.waiting || ar.waking || ar.state == model.RunWaiting || ar.state == model.RunWaking ||
		ar.run.Status == model.RunWaiting || ar.run.Status == model.RunWaking {
		return decision{}
	}

	if ar.adopted && st == model.RunIdle && !ar.idleSince.IsZero() && now.Sub(ar.idleSince) >= r.cfg.StaleAdoptIdle {
		return abandon(model.RunAbandoned, fmt.Sprintf("it had been idle for %s without calling finish_run when the runner restarted", now.Sub(ar.idleSince).Round(time.Minute)))
	}

	if limit := r.maxRuntime(ar.run); limit > 0 && ar.run.StartedAt != nil {
		elapsed := now.Sub(*ar.run.StartedAt) - time.Duration(ar.run.WaitedSeconds)*time.Second
		if ar.run.WaitStartedAt != nil {
			if d := now.Sub(*ar.run.WaitStartedAt); d > 0 {
				elapsed -= d
			}
		}
		if elapsed > limit {
			if ar.overtimeAt.IsZero() {
				return decision{act: actOvertime}
			}
			if now.Sub(ar.overtimeAt) >= r.cfg.NudgeInterval {
				return abandon(model.RunAbandoned, fmt.Sprintf("it ran past its %s time limit", limit))
			}
		}
	}

	switch st {
	case model.RunWorking:
		// A session the provider keeps refusing, or one that shows working
		// but gets nowhere, held its lane until the time limit (up to 1 h
		// 51 m before). A tool still running (a long build) is progress
		// enough; the time limit bounds it.
		if msg := providerFailure(ar.activity.Recent); msg != "" {
			return abandon(model.RunAbandoned, fmt.Sprintf("its model provider failed %d times in a row (%s)", providerErrorStreak, msg))
		}
		// Only pi's transcript observer counts progress; another CLI's
		// counters never move, so it would always look stalled.
		if r.cfg.StallAfter > 0 && observe.CLIForBackend(ar.run.Backend) == "pi" &&
			!ar.progressAt.IsZero() && now.Sub(ar.progressAt) >= r.cfg.StallAfter &&
			ar.activity.Current.Kind != model.CurrentTool && ar.activity.Current.Kind != model.CurrentCompacting {
			reason := fmt.Sprintf("it showed as working but made no progress (no reply, tool call or output) for %s", now.Sub(ar.progressAt).Round(time.Minute))
			if n := len(ar.activity.Recent); n > 0 && ar.activity.Recent[n-1].Kind == model.RecentError {
				reason += "; its last event was an error: " + ar.activity.Recent[n-1].Summary
			}
			return abandon(model.RunAbandoned, reason)
		}
	case model.RunIdle:
		if ar.idleSince.IsZero() {
			return decision{}
		}
		threshold := r.cfg.IdleNudgeAfter
		if ar.nudges > 0 {
			threshold = r.cfg.NudgeInterval
		}
		if now.Sub(later(ar.idleSince, ar.lastNudge)) < threshold {
			return decision{}
		}
		if ar.nudges < r.cfg.MaxNudges {
			return decision{act: actNudge}
		}
		return abandon(model.RunAbandoned, fmt.Sprintf("it went idle without calling finish_run, and %d reminders did not help", ar.nudges))
	case model.RunBlocked:
		if !ar.idleSince.IsZero() && now.Sub(ar.idleSince) >= r.cfg.BlockedTimeout {
			return abandon(model.RunAbandoned, fmt.Sprintf("it sat on an interactive dialog for %s", r.cfg.BlockedTimeout))
		}
	}
	return decision{}
}

func (r *Runner) syncActiveRuns(ctx context.Context) {
	r.mu.Lock()
	list := make([]*activeRun, 0, len(r.active))
	for _, a := range r.active {
		if a.launched && (a.hcAddr != "" || a.cold || a.ended) {
			list = append(list, a)
		}
	}
	r.mu.Unlock()

	for _, a := range list {
		now := r.now()
		if a.coldResuming {
			continue
		}
		if a.hcAddr == "" {
			if a.ended {
				r.cleanup(ctx, a, false)
			}
			continue
		}
		hs, err := r.hc.Get(ctx, a.hcAddr)
		var st model.RunStatus
		if err != nil {
			a.lostStreak++
			st = model.RunLost
		} else {
			a.lostStreak = 0
			st = mapHCState(hs.RunState())
			if hs.Status.App != "" {
				a.app = hs.Status.App
			}
			r.pollActivity(ctx, a, hs)
			a.noteProgress(now)
		}

		switch st {
		case model.RunIdle, model.RunBlocked:
			if a.idleSince.IsZero() || a.state != st {
				a.idleSince = now
			}
		case model.RunWorking:
			a.idleSince = time.Time{}
		}
		// The stall clock counts only continuous working time: idle,
		// blocked and parked spells (each handled on its own) restart it.
		if st != model.RunWorking || a.waiting || a.waking {
			a.progressAt = now
		}

		if a.ended {
			if st != model.RunWorking || now.Sub(a.endedAt) >= endGrace {
				r.cleanup(ctx, a, true)
			}
			continue
		}

		// Report live states; ended ones go through the abandon path. state
		// and turns advance only after the POST is acked, so a failed send is
		// retried on the next tick; every attempt carries hc_addr/hc_name.
		if (st == model.RunWorking || st == model.RunIdle || st == model.RunBlocked) &&
			(st != a.state || hs.Turn != a.turns || a.nudges != a.ackedNudges || !a.addrPosted) {
			if r.postRunStatus(ctx, a, st, hs.Turn, a.nudges, "") {
				a.state = st
				a.turns = hs.Turn
				a.ackedNudges = a.nudges
				a.addrPosted = true
			}
		}

		d := r.decide(a, st, hs.Status.Msg, now)
		a.adopted = false
		switch d.act {
		case actNudge:
			a.nudges++
			a.lastNudge = now
			addRecentEntry(a, model.ActivityRecent{
				At:      now,
				Kind:    model.RecentNudge,
				Summary: fmt.Sprintf("nudge %d/%d: idle without finish_run", a.nudges, r.cfg.MaxNudges),
				OK:      true,
			})
			slog.Info("runner: nudging idle run", "run_id", a.run.ID, "nudge", a.nudges)
			if err := r.hc.Send(ctx, a.hcAddr, nudgeMessage(a.nudges, r.cfg.MaxNudges, r.cfg.NudgeInterval)); err != nil {
				slog.Warn("runner: nudge failed", "run_id", a.run.ID, "err", err)
			}
			if r.postRunStatus(ctx, a, st, hs.Turn, a.nudges, "") {
				a.state = st
				a.turns = hs.Turn
				a.ackedNudges = a.nudges
				a.addrPosted = true
			}
			r.postActivity(ctx, a, true)
		case actOvertime:
			a.overtimeAt = now
			limit := r.maxRuntime(a.run)
			addRecentEntry(a, model.ActivityRecent{
				At:      now,
				Kind:    model.RecentNudge,
				Summary: fmt.Sprintf("overtime: past its %s limit", limit),
				OK:      true,
			})
			slog.Info("runner: run over time", "run_id", a.run.ID, "limit", limit)
			_ = r.hc.Interrupt(ctx, a.hcAddr)
			_ = r.hc.Wait(ctx, a.hcAddr, 15)
			_ = r.hc.Send(ctx, a.hcAddr, overtimeMessage(limit, r.cfg.NudgeInterval))
			r.postActivity(ctx, a, true)
		case actAbandon:
			r.abandon(ctx, a, d.status, d.reason)
		case actNone:
			r.postActivity(ctx, a, false)
		}
	}
}

// abandon closes a run its agent never reported on. It posts the final
// activity snapshot, then closes the run with that snapshot (which the
// server renders as the "Last activity" block) and a cleaned screen tail
// (only a fallback when there is no activity or it came from the screen),
// and removes the terminal.
func (r *Runner) abandon(ctx context.Context, a *activeRun, status model.RunStatus, reason string) error {
	slog.Info("runner: closing unreported run", "run_id", a.run.ID, "status", status, "reason", reason)
	if state := r.worktreeState(ctx, a.ws); state != "" {
		reason += ". " + state
	}
	// Post the final snapshot before closing the run: the activity endpoint
	// ignores snapshots for ended runs.
	if a.activity.V == 0 {
		a.activity = newRunActivity(a.run.Backend)
		a.activity.State = model.ActivityExited
	}
	now := r.now()
	snap := r.snapshot(a, now)
	r.postSnapshot(ctx, a, snap, now, true)
	tail := ""
	if a.hcAddr != "" && !a.cold {
		cli := a.app
		if cli == "" {
			if hs, err := r.hc.Get(ctx, a.hcAddr); err == nil {
				cli = hs.Status.App
			}
		}
		if cli == "" {
			cli = observe.CLIForBackend(a.run.Backend)
		}
		rawTail, _ := r.hc.Read(ctx, a.hcAddr, 80)
		tail = redact.Redact(cleanScreenTail(rawTail, cli))
	}
	_, err := r.apiPost(ctx, "/v1/runner/runs/"+a.run.ID+"/abandon", map[string]any{
		"status":          status,
		"reason":          reason,
		"transcript_tail": tail,
		"activity":        snap,
		"nudge_count":     a.nudges,
	}, nil)
	if err != nil {
		// Leave it tracked: the next pass tries again.
		slog.Warn("runner: abandon failed", "run_id", a.run.ID, "err", err)
		return err
	}
	r.probeAfterRun(a.run)
	r.cleanup(ctx, a, status != model.RunLost)
	return nil
}

// worktreeState says what an abandoned run left in its worktree, so the
// next run (and the operator) know whether work is waiting there: the
// branch, uncommitted files (pi's .pi/ aside) and commits on no remote
// branch. "" for review checkouts, scratch directories and git failures.
func (r *Runner) worktreeState(ctx context.Context, ws workspace.Workspace) string {
	if r.ws == nil || ws.Dir == "" || ws.Review || ws.Scratch {
		return ""
	}
	git := func(args ...string) (string, bool) {
		out, err := r.ws.Git(ctx, ws.Dir, args...)
		return strings.TrimSpace(out), err == nil
	}
	status, ok1 := git("status", "--porcelain", "--", ".", ":(exclude).pi")
	unpushed, ok2 := git("rev-list", "--count", "HEAD", "--not", "--remotes=origin")
	if !ok1 || !ok2 {
		return ""
	}
	dirty := 0
	if status != "" {
		dirty = len(strings.Split(status, "\n"))
	}
	if dirty == 0 && (unpushed == "0" || unpushed == "") {
		return fmt.Sprintf("Its worktree (branch `%s`) is clean and fully pushed.", ws.Branch)
	}
	return fmt.Sprintf("Its worktree %s (branch `%s`) has %d uncommitted file(s) and %s commit(s) not on any remote branch; the next run on this ticket continues there.", ws.Dir, ws.Branch, dirty, unpushed)
}

// cleanup kills and removes a run's terminal and forgets the run.
func (r *Runner) cleanup(ctx context.Context, a *activeRun, kill bool) {
	if a.hcAddr != "" {
		if kill {
			_ = r.hc.Kill(ctx, a.hcAddr)
		}
		_ = r.hc.Rm(ctx, a.hcAddr)
	}
	_ = os.Remove(a.tokenFile)
	_ = os.RemoveAll(r.piAgentDir(a.run.ID))
	_ = r.ws.Release(ctx, a.ws)
	r.mu.Lock()
	delete(r.active, a.run.ID)
	r.mu.Unlock()
}

// heartbeat reports the tracked runs and marks those that ended
// server-side.
func (r *Runner) heartbeat(ctx context.Context) error {
	r.mu.Lock()
	ids := make([]string, 0, len(r.active))
	for id := range r.active {
		ids = append(ids, id)
	}
	r.mu.Unlock()

	var out struct {
		Runs    []model.AgentRun      `json:"runs"`
		PRProbe *model.PRProbeRequest `json:"pr_probe"`
	}
	req := map[string]any{"run_ids": ids}
	if r.cfg.PRProbes {
		// The "probe now" flag (INFRA-77): -1 asks only for the cursor, as
		// the probe loop probes everything when it starts anyway.
		after := int64(-1)
		if r.pushPrimed {
			after = r.pushSeq
		}
		req["pr_probe_after_seq"] = after
	}
	if _, err := r.apiPost(ctx, "/v1/runner/heartbeat", req, &out); err != nil {
		return err
	}
	r.lastHeartbeat = r.now()
	if p := out.PRProbe; p != nil {
		if r.pushPrimed && len(p.Projects) > 0 {
			r.requestProbe("push to base branch", p.Projects...)
		}
		if !r.pushPrimed || p.Seq > r.pushSeq {
			r.pushSeq = p.Seq
		}
		r.pushPrimed = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, run := range out.Runs {
		a := r.active[run.ID]
		if a == nil || a.ended {
			continue
		}
		if run.Status.IsActive() {
			a.run.Status = run.Status
			a.waiting = run.Status == model.RunWaiting
			a.waking = run.Status == model.RunWaking
			if !a.waiting && !a.waking {
				// Back to work without a wake claim: no wait to measure.
				a.parkedAt = time.Time{}
			}
			noteWaitStart(a, run.WaitStartedAt)
			a.run.CacheTTLSeconds = run.CacheTTLSeconds
			a.run.WaitedSeconds = run.WaitedSeconds
			a.run.WaitStartedAt = run.WaitStartedAt
			a.run.WaitingOn = run.WaitingOn
			a.run.WaitUntil = run.WaitUntil
			a.run.ColdParkedAt = run.ColdParkedAt
			a.run.ColdCompacted = run.ColdCompacted
			if run.ColdParkedAt != nil {
				// The server knows the run is cold (it may have been reported
				// by this runner before a restart); keep the local marker and
				// never let a later miscount make it warm again.
				a.cold = true
				a.coldNotified = true
				if run.ColdCompacted {
					a.coldCompacted = true
				}
			}
			continue
		}
		a.ended = true
		a.endedAt = r.now()
		slog.Info("runner: run ended server-side", "run_id", run.ID, "status", run.Status, "outcome", run.Outcome)
		r.probeAfterRun(a.run)
	}
	return nil
}

// reconcile runs once at start: adopt the launched runs whose terminals are
// still alive, close those whose terminals are gone, and remove proj-*
// terminals no run owns.
func (r *Runner) reconcile(ctx context.Context) error {
	var out struct {
		Runs []model.AgentRun `json:"runs"`
	}
	if _, err := r.apiPost(ctx, "/v1/runner/heartbeat", map[string]any{"run_ids": []string{}}, &out); err != nil {
		return err
	}
	terms, err := r.hc.List(ctx)
	if err != nil {
		return fmt.Errorf("hc ls: %w", err)
	}
	byAddr := map[string]hcTerminal{}
	for _, t := range terms {
		byAddr[t.Address] = t
	}
	owned := map[string]bool{}
	now := r.now()

	for _, run := range out.Runs {
		if !run.Status.IsActive() {
			continue
		}
		a := &activeRun{
			run:       run,
			lane:      ClassifyLane(run.Backend),
			hcAddr:    run.HCAddr,
			hcName:    run.HCName,
			state:     run.Status,
			turns:     run.TurnCount,
			nudges:    run.NudgeCount,
			launched:  true,
			adopted:   true,
			tokenFile: r.tokenPath(run.ID),
			// Adoption starts with a fresh observer: session ids pinned at
			// launch let adapters find files again and rebuild; the hc layer
			// re-reads the terminal on the next sync tick.
			observer: observe.ForBackend(run),
			activity: newRunActivity(run.Backend),
			waiting:  run.Status == model.RunWaiting,
			waking:   run.Status == model.RunWaking,
		}
		noteWaitStart(a, run.WaitStartedAt)

		adoptCold := func(compacted bool, notified bool, why string) {
			a.cold = true
			a.coldCompacted = compacted
			a.coldNotified = notified
			a.hcAddr = ""
			a.hcName = ""
			runAt := now
			a.run.ColdParkedAt = &runAt
			a.run.ColdCompacted = compacted
			if ws, ok := r.ws.Locate(runWorkspaceSpec(run)); ok {
				a.ws = ws
				a.workDir = ws.Dir
			}
			r.mu.Lock()
			r.active[run.ID] = a
			r.mu.Unlock()
			slog.Info("runner: adopted cold run", "run_id", run.ID, "status", run.Status, "reason", why)
		}

		if run.ColdParkedAt != nil {
			adoptCold(run.ColdCompacted, true, "server marked it cold parked")
			continue
		}

		t, hasTerm := byAddr[run.HCAddr]
		usableTerm := run.HCAddr != "" && hasTerm && (run.HCName == "" || t.Name == run.HCName) && t.State != "finished"
		if !usableTerm {
			if (run.Status == model.RunWaiting || run.Status == model.RunWaking) && coldParkEligible(run.Backend) {
				// A herdr restart kills the warm terminal. The wait and its
				// session survive, so adopt it cold (without compaction; the
				// next wake's normal compaction rule applies) instead of
				// abandoning the waiting run as lost.
				if hasTerm && t.Address != "" {
					_ = r.hc.Rm(ctx, t.Address)
				}
				notified := true
				if err := r.markColdParked(ctx, run.ID, false); err != nil {
					notified = false
					slog.Warn("runner: cold report for terminal-less waiting run failed", "run_id", run.ID, "err", err)
				}
				adoptCold(false, notified, "its hc terminal vanished while waiting")
				continue
			}
			reason := "its hc terminal was gone when the runner restarted"
			if run.HCAddr == "" {
				reason = "the runner restarted while launching it"
			}
			if _, err := r.apiPost(ctx, "/v1/runner/runs/"+run.ID+"/abandon", map[string]any{
				"status": model.RunLost, "reason": reason,
			}, nil); err != nil {
				slog.Warn("runner: closing orphaned run failed", "run_id", run.ID, "err", err)
			}
			_ = os.RemoveAll(r.piAgentDir(run.ID))
			continue
		}
		owned[t.Address] = true
		if hs, err := r.hc.Get(ctx, t.Address); err == nil {
			a.workDir = hs.Cwd
			st := mapHCState(hs.RunState())
			if (st == model.RunIdle || st == model.RunBlocked) && !hs.StatusTime().IsZero() {
				a.idleSince = hs.StatusTime()
			} else if st == model.RunIdle || st == model.RunBlocked {
				a.idleSince = now
			}
		}
		r.mu.Lock()
		r.active[run.ID] = a
		r.mu.Unlock()
		slog.Info("runner: adopted run", "run_id", run.ID, "hc", t.Address, "status", run.Status)
	}

	for _, t := range terms {
		if !strings.HasPrefix(t.Name, "proj-") || owned[t.Address] {
			continue
		}
		slog.Info("runner: removing orphaned terminal", "hc", t.Address, "name", t.Name, "state", t.State)
		if t.State != "finished" {
			_ = r.hc.Kill(ctx, t.Address)
		}
		_ = r.hc.Rm(ctx, t.Address)
	}
	r.lastHeartbeat = now
	return nil
}

func (r *Runner) processSteering(ctx context.Context) {
	r.mu.Lock()
	var runIDs []string
	byID := map[string]*activeRun{}
	for id, a := range r.active {
		if !a.ended && (a.hcAddr != "" || a.cold || a.coldResuming) {
			runIDs = append(runIDs, id)
			byID[id] = a
		}
	}
	r.mu.Unlock()
	if len(runIDs) == 0 {
		return
	}

	var msgs []model.SteeringMessage
	code, err := r.apiPost(ctx, "/v1/runner/steering/poll", map[string]any{"run_ids": runIDs}, &msgs)
	if err != nil || code != http.StatusOK {
		return
	}
	// Forget unacked rows the server no longer returns as pending.
	r.mu.Lock()
	for id := range r.unacked {
		if !slices.ContainsFunc(msgs, func(m model.SteeringMessage) bool { return m.ID == id }) {
			delete(r.unacked, id)
		}
	}
	r.mu.Unlock()
	for _, m := range msgs {
		ar := byID[m.RunID]
		if ar == nil {
			continue
		}
		r.mu.Lock()
		resuming := ar.coldResuming
		prevErr, sent := r.unacked[m.ID]
		r.mu.Unlock()
		if sent {
			var err error
			if prevErr != "" {
				err = errors.New(prevErr)
			}
			r.ackSteering(ctx, m.ID, err)
			continue
		}
		if resuming && m.Message != "__kill__" {
			// Leave everything pending until the relaunched session exists;
			// the resume goroutine calls processSteering once it is ready.
			continue
		}
		switch m.Message {
		case "__interrupt__":
			if ar.hcAddr == "" {
				// Cold-parked runs have no process to interrupt; the wake path
				// resumes them. Ack so the stop row cannot stick.
				r.ackSteering(ctx, m.ID, nil)
				continue
			}
			r.ackSteering(ctx, m.ID, r.hc.Interrupt(ctx, ar.hcAddr))
			continue
		case "__kill__":
			if err := r.abandon(ctx, ar, model.RunAbandoned, "the operator stopped it"); err != nil {
				// Don't ack: leave the steering row pending so the stop is
				// retried on the next poll.
				continue
			}
			r.ackSteering(ctx, m.ID, nil)
			continue
		}

		if m.Kind == model.SteeringKindWake {
			r.mu.Lock()
			parked := ar.waiting || ar.waking || ar.state == model.RunWaiting || ar.state == model.RunWaking ||
				ar.run.Status == model.RunWaiting || ar.run.Status == model.RunWaking
			r.mu.Unlock()
			if parked {
				// Leave the wake pending until the claim loop grants a lane
				// and moves the run to working.
				continue
			}
			if ar.hcAddr == "" {
				// Cold run between claim and resume: the resume goroutine
				// calls processSteering once the terminal exists.
				continue
			}
			if m.Mode == model.SteerInterrupt {
				_ = r.hc.Interrupt(ctx, ar.hcAddr)
				_ = r.hc.Wait(ctx, ar.hcAddr, 15)
			}
			r.ackSteering(ctx, m.ID, r.deliverWake(ctx, ar, m.Message))
			continue
		}

		if ar.hcAddr == "" {
			// Cold-parked: leave ordinary steering pending for the resumed
			// session rather than sending it nowhere.
			continue
		}
		switch m.Mode {
		case model.SteerQueue:
			if ar.state != model.RunIdle {
				// Leave pending until the current turn finishes.
				continue
			}
			r.ackSteering(ctx, m.ID, r.hc.Send(ctx, ar.hcAddr, m.Message))
		case model.SteerInterrupt:
			_ = r.hc.Interrupt(ctx, ar.hcAddr)
			_ = r.hc.Wait(ctx, ar.hcAddr, 15)
			r.ackSteering(ctx, m.ID, r.hc.Send(ctx, ar.hcAddr, m.Message))
		default:
			r.ackSteering(ctx, m.ID, r.hc.Send(ctx, ar.hcAddr, m.Message))
		}
	}
}

func (r *Runner) ackSteering(ctx context.Context, id string, err error) {
	status := "delivered"
	errMsg := ""
	if err != nil {
		status = "failed"
		errMsg = err.Error()
	}
	code, ackErr := r.apiPost(ctx, "/v1/runner/steering/"+id+"/ack", map[string]any{
		"status": status,
		"error":  errMsg,
	}, nil)
	r.mu.Lock()
	defer r.mu.Unlock()
	if ackErr == nil && code >= 200 && code < 300 {
		delete(r.unacked, id)
		return
	}
	if r.unacked == nil {
		r.unacked = map[string]string{}
	}
	r.unacked[id] = errMsg
}

// sweepWorkspaces removes worktrees nobody needs any more: their ticket is
// done, wontfix or gone, their PR was closed without merging, or they sat
// untouched for workspace.StaleAfter. Scratch directories without a run go
// too. Worktrees with a run on them, or queued for one, stay.
//
// It no longer closes merged tickets or reconciles merged PRs: a merged PR's
// ticket is closed by the signed github.pull_request.closed webhook or the
// PR probe's reconciled close. The worktree goes on a later sweep once the
// ticket is done. The sweep only reads ticket and PR state and removes
// worktrees; the one API write it makes is the salvage note.
func (r *Runner) sweepWorkspaces(ctx context.Context) {
	worktrees, scratch := r.ws.List()
	busy := map[string]bool{}
	r.mu.Lock()
	for _, a := range r.active {
		if a.workDir != "" {
			busy[a.workDir] = true
		}
	}
	r.mu.Unlock()
	now := r.now()

	for _, dir := range scratch {
		if busy[dir] {
			continue
		}
		if fi, err := os.Stat(dir); err == nil && now.Sub(fi.ModTime()) > time.Hour {
			_ = os.RemoveAll(dir)
		}
	}
	r.ws.Prune(ctx)

	var keys []string
	for _, wt := range worktrees {
		if wt.TicketKey != "" && !busy[wt.Dir] {
			keys = append(keys, wt.TicketKey)
		}
	}
	states := map[string]sweepTicket{}
	if len(keys) > 0 {
		if _, err := r.apiPost(ctx, "/v1/runner/tickets/state", map[string]any{"keys": keys}, &states); err != nil {
			slog.Warn("runner: worktree sweep: ticket state failed", "err", err)
			return
		}
	}

	for _, wt := range worktrees {
		if busy[wt.Dir] {
			continue
		}
		st, known := states[wt.TicketKey]
		reason := sweepReason(wt, st, known, now, func(prURL string) string { return r.prState(ctx, prURL) })
		if reason == "" {
			continue
		}
		// A done ticket whose PR merged has its commits in the base branch
		// (the remote branch may be gone), so only uncommitted changes are
		// salvaged; otherwise any commit no remote branch holds is too.
		merged := st.Status == model.StatusDone && st.PRURL != "" && r.prState(ctx, st.PRURL) == "MERGED"
		salvage, err := r.ws.Remove(ctx, wt, merged)
		if err != nil {
			slog.Warn("runner: removing worktree failed", "dir", wt.Dir, "err", err)
			continue
		}
		slog.Info("runner: removed worktree", "dir", wt.Dir, "reason", reason, "salvage", salvage)
		if salvage != "" && wt.TicketKey != "" {
			_, _ = r.apiPost(ctx, "/v1/runner/tickets/"+wt.TicketKey+"/note", map[string]any{
				"content": fmt.Sprintf("Removed the worktree for %s (%s). It held work that was never pushed, saved on herdr as `%s` (also on the local branch `%s` in the project's clone).", wt.TicketKey, reason, salvage, workspace.BranchFor(wt.TicketKey, "")),
			}, nil)
		}
	}
}

// sweepTicket is a ticket's state as /v1/runner/tickets/state reports it.
type sweepTicket struct {
	Status     model.TicketStatus `json:"status"`
	PRURL      string             `json:"pr_url"`
	ActiveRuns int                `json:"active_runs"`
}

// sweepReason says why the sweep should remove a worktree, or "" to keep
// it. st is its ticket's state, known false if the server doesn't know the
// ticket. prState looks up an in_review ticket's PR (OPEN, MERGED, CLOSED);
// only CLOSED (closed without merging) removes the worktree: a MERGED PR's
// ticket is closed by MarkMerged (from the webhook or the PR probe), and its
// worktree goes once the ticket is done.
func sweepReason(wt workspace.Worktree, st sweepTicket, known bool, now time.Time, prState func(prURL string) string) string {
	stale := now.Sub(wt.Touched) > workspace.StaleAfter
	switch {
	case wt.TicketKey == "":
		if now.Sub(wt.Touched) > 24*time.Hour {
			return "its run ended a day ago"
		}
		return ""
	case !known:
		return "its ticket no longer exists"
	case st.ActiveRuns > 0:
		return ""
	}
	switch st.Status {
	case model.StatusDone, model.StatusWontFix:
		return "its ticket is " + string(st.Status)
	case model.StatusInReview:
		if st.PRURL != "" && prState(st.PRURL) == "CLOSED" {
			return "its PR was closed without merging"
		}
	}
	if stale {
		return fmt.Sprintf("it was untouched for %s", workspace.StaleAfter)
	}
	return ""
}

// prState asks GitHub for a PR's state (OPEN, MERGED, CLOSED), "" if gh
// can't tell.
func (r *Runner) prState(ctx context.Context, prURL string) string {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := r.gh(cctx, "pr", "view", prURL, "--json", "state", "--jq", ".state")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// probeUsage reports the subscriptions' quota windows to the server, for
// model selection, every UsageProbeInterval. Only percentages and reset
// times are sent.
func (r *Runner) probeUsage(ctx context.Context) {
	interval := r.cfg.UsageProbeInterval
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	p := usage.NewProber(os.Getenv("HOME"))
	p.CommandCodeModel = strings.TrimPrefix(commandCodeDeepSeekModel, "commandcode/")
	for {
		reports := p.All(ctx)
		for _, u := range reports {
			if u.Error != "" {
				slog.Warn("runner: usage probe failed", "provider", u.Provider, "err", u.Error)
			}
		}
		if _, err := r.apiPost(ctx, "/v1/runner/usage", map[string]any{"reports": reports}, nil); err != nil {
			slog.Warn("runner: posting usage failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
