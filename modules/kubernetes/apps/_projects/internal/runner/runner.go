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
	"strings"
	"sync"
	"time"

	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/model"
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

// ResolveBackendCommand turns a backend spec (e.g. "qwen:low", "qwen4:low",
// "go:muse-ember-1.1-free:high") into argv for hc run without matching hc templates.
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
		bin, err := piBin()
		if err != nil {
			return nil, err
		}
		lvl := arg2
		if lvl == "" {
			lvl = "medium"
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

type activeRun struct {
	run    model.AgentRun
	lane   Lane
	hcAddr string
	state  model.RunStatus
	turns  int
}

type Runner struct {
	cfg        config.Config
	httpClient *http.Client

	tokMu     sync.Mutex
	kcToken   string
	kcTokenAt time.Time

	mu     sync.Mutex
	active map[string]*activeRun
}

func New(cfg config.Config) *Runner {
	return &Runner{
		cfg:        cfg,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		active:     make(map[string]*activeRun),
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
	return resp.StatusCode, nil
}

func (r *Runner) availablePrefixes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	counts := map[Lane]int{}
	for _, a := range r.active {
		counts[a.lane]++
	}
	var prefixes []string
	if counts[LaneStrata] < r.cfg.StrataMaxConcurrent {
		prefixes = append(prefixes, PrefixesForLane(LaneStrata)...)
	}
	if counts[LaneP4000] < r.cfg.P4000MaxConcurrent {
		prefixes = append(prefixes, PrefixesForLane(LaneP4000)...)
	}
	if counts[LaneCloud] < r.cfg.CloudMaxConcurrent {
		prefixes = append(prefixes, PrefixesForLane(LaneCloud)...)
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

	slog.Info("herdr-runner started", "api", r.cfg.ProjectsAPIURL, "workdir", r.cfg.HerdrWorkdir)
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
	// 1. Poll status of active hc terminals.
	r.syncActiveRuns(ctx)

	// 2. Deliver pending steering messages.
	r.processSteering(ctx)

	// 3. Claim a new queued run if a GPU/cloud lane has capacity.
	prefixes := r.availablePrefixes()
	if len(prefixes) == 0 {
		return
	}
	var run model.AgentRun
	code, err := r.apiPost(ctx, "/v1/runner/claim", map[string]any{"allowed_prefixes": prefixes}, &run)
	if err != nil {
		slog.Warn("runner: claim failed", "err", err)
		return
	}
	if code == http.StatusNoContent || run.ID == "" {
		return
	}
	lane := ClassifyLane(run.Backend)
	ar := &activeRun{run: run, lane: lane, state: model.RunBooting}
	r.mu.Lock()
	r.active[run.ID] = ar
	r.mu.Unlock()

	go r.launchRun(ctx, ar)
}

func (r *Runner) launchRun(ctx context.Context, ar *activeRun) {
	run := ar.run
	fail := func(msg string) {
		slog.Error("runner: launch failed", "run_id", run.ID, "err", msg)
		_, _ = r.apiPost(ctx, "/v1/runner/runs/"+run.ID+"/status", map[string]any{
			"status":     model.RunFailed,
			"last_error": msg,
		}, nil)
		r.mu.Lock()
		delete(r.active, run.ID)
		r.mu.Unlock()
	}

	var stsOut struct {
		Token string `json:"token"`
	}
	code, err := r.apiPost(ctx, "/v1/sts/assume", map[string]any{
		"role":        run.AssumedRole,
		"projects":    []string{run.ProjectSlug},
		"session_ref": "run:" + run.ID[:8],
		"ttl":         "4h",
	}, &stsOut)
	if err != nil || code != http.StatusOK || stsOut.Token == "" {
		fail(fmt.Sprintf("sts assume failed (http %d, err=%v)", code, err))
		return
	}

	argv, err := ResolveBackendCommand(run.Backend, exec.LookPath)
	if err != nil {
		fail(err.Error())
		return
	}

	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = fmt.Sprintf("/tmp/projects-runner-%d", os.Getuid())
	}
	envDir := filepath.Join(runtimeDir, "projects-runner")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		fail(err.Error())
		return
	}
	envFile := filepath.Join(envDir, run.ID+".env")
	envBody := fmt.Sprintf("PROJECT_MCP_TOKEN=%q\nPROJECT_RUN_ID=%q\nPROJECT_TICKET_KEY=%q\nPROJECT_ASSUME_ROLE=%q\n",
		stsOut.Token, run.ID, run.TicketKey, run.AssumedRole)
	if err := os.WriteFile(envFile, []byte(envBody), 0o600); err != nil {
		fail(err.Error())
		return
	}

	hcName := "proj-" + run.ID[:8]
	hcArgs := []string{
		"run", "--bg", "--json", "--no-parent", "--no-notify",
		"--name", hcName,
		"--cwd", r.cfg.HerdrWorkdir,
		"--",
		"bash", "-c", `set -a; . "$1"; set +a; rm -f "$1"; shift; exec "$@"`, "_", envFile,
	}
	hcArgs = append(hcArgs, argv...)

	out, err := exec.CommandContext(ctx, "hc", hcArgs...).CombinedOutput()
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
	ar.hcAddr = hcRes.Address
	_, _ = r.apiPost(ctx, "/v1/runner/runs/"+run.ID+"/status", map[string]any{
		"status":  model.RunBooting,
		"hc_addr": hcRes.Address,
		"hc_name": hcName,
	}, nil)

	// Wait for agent readiness (mirrors spawn.sh).
	_ = exec.CommandContext(ctx, "hc", "wait", hcRes.Address, "--timeout", "90").Run()
	st, _, turn0 := queryHCStatus(ctx, hcRes.Address)
	if st == "blocked" {
		_, _ = r.apiPost(ctx, "/v1/runner/runs/"+run.ID+"/status", map[string]any{
			"status":     model.RunBlocked,
			"last_error": "agent blocked on interactive dialog",
		}, nil)
		return
	}

	taskPrompt := fmt.Sprintf("Project: %s\nAssumed virtual role: %s (via PROJECT_MCP_TOKEN)\nRun ID: %s\n", run.ProjectSlug, run.AssumedRole, run.ID)
	if run.TicketKey != "" {
		taskPrompt += fmt.Sprintf("Assigned Ticket: %s\n", run.TicketKey)
	}
	taskPrompt += "\n" + run.Prompt + "\n\nUse the shamrock-projects MCP tools (`whoami`, `get_board`, `get_ticket`, `claim_ticket`, `post_message`, `page_operator`, `transition_ticket`) to coordinate and record outcomes."

	if err := exec.CommandContext(ctx, "hc", "send", hcRes.Address, taskPrompt).Run(); err != nil {
		fail("hc send failed: " + err.Error())
		return
	}

	for i := 1; i <= 15; i++ {
		curSt, _, curTurn := queryHCStatus(ctx, hcRes.Address)
		if curSt == "working" || curSt == "error" || curTurn > turn0 {
			break
		}
		if i == 5 || i == 10 {
			_ = exec.CommandContext(ctx, "hc", "keys", hcRes.Address, "enter").Run()
		}
		time.Sleep(1 * time.Second)
	}
}

func queryHCStatus(ctx context.Context, addr string) (string, string, int) {
	out, err := exec.CommandContext(ctx, "hc", "get", "--json", addr).Output()
	if err != nil {
		return "lost", "", 0
	}
	var res struct {
		State  string `json:"state"`
		Turn   int    `json:"turn"`
		Status any    `json:"status"`
	}
	if json.Unmarshal(out, &res) != nil {
		return "lost", "", 0
	}
	if res.State == "finished" {
		return "finished", "", res.Turn
	}
	if m, ok := res.Status.(map[string]any); ok {
		st, _ := m["state"].(string)
		msg, _ := m["msg"].(string)
		if st != "" {
			return st, msg, res.Turn
		}
	}
	if st, ok := res.Status.(string); ok && st != "" {
		return st, "", res.Turn
	}
	return "idle", "", res.Turn
}

func (r *Runner) syncActiveRuns(ctx context.Context) {
	r.mu.Lock()
	list := make([]*activeRun, 0, len(r.active))
	for _, a := range r.active {
		if a.hcAddr != "" {
			list = append(list, a)
		}
	}
	r.mu.Unlock()

	for _, a := range list {
		st, errMsg, turns := queryHCStatus(ctx, a.hcAddr)
		var mapped model.RunStatus
		switch st {
		case "working":
			mapped = model.RunWorking
		case "blocked":
			mapped = model.RunBlocked
		case "error":
			mapped = model.RunFailed
		case "finished":
			mapped = model.RunFinished
		case "lost":
			mapped = model.RunLost
		default:
			mapped = model.RunIdle
		}
		if mapped != a.state || turns != a.turns || (mapped == model.RunFailed && errMsg != "") {
			a.state = mapped
			a.turns = turns
			payload := map[string]any{
				"status":     mapped,
				"turn_count": turns,
			}
			if errMsg != "" {
				payload["last_error"] = errMsg
			}
			_, _ = r.apiPost(ctx, "/v1/runner/runs/"+a.run.ID+"/status", payload, nil)
		}
		if !mapped.IsActive() {
			if mapped == model.RunFailed {
				_ = exec.CommandContext(ctx, "hc", "kill", a.hcAddr).Run()
			}
			_ = exec.CommandContext(ctx, "hc", "rm", a.hcAddr).Run()
			r.mu.Lock()
			delete(r.active, a.run.ID)
			r.mu.Unlock()
		}
	}
}

func (r *Runner) processSteering(ctx context.Context) {
	r.mu.Lock()
	var runIDs []string
	byID := map[string]*activeRun{}
	for id, a := range r.active {
		if a.hcAddr != "" {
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
	for _, m := range msgs {
		ar := byID[m.RunID]
		if ar == nil {
			continue
		}
		switch m.Message {
		case "__interrupt__":
			err := exec.CommandContext(ctx, "hc", "interrupt", ar.hcAddr).Run()
			r.ackSteering(ctx, m.ID, err)
			continue
		case "__kill__":
			err := exec.CommandContext(ctx, "hc", "kill", ar.hcAddr).Run()
			r.ackSteering(ctx, m.ID, err)
			continue
		}

		switch m.Mode {
		case model.SteerQueue:
			if ar.state != model.RunIdle {
				// Leave pending until the current turn finishes.
				continue
			}
			err := exec.CommandContext(ctx, "hc", "send", ar.hcAddr, m.Message).Run()
			r.ackSteering(ctx, m.ID, err)
		case model.SteerInterrupt:
			_ = exec.CommandContext(ctx, "hc", "interrupt", ar.hcAddr).Run()
			_ = exec.CommandContext(ctx, "hc", "wait", ar.hcAddr, "--timeout", "15").Run()
			err := exec.CommandContext(ctx, "hc", "send", ar.hcAddr, m.Message).Run()
			r.ackSteering(ctx, m.ID, err)
		default:
			err := exec.CommandContext(ctx, "hc", "send", ar.hcAddr, m.Message).Run()
			r.ackSteering(ctx, m.ID, err)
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
	_, _ = r.apiPost(ctx, "/v1/runner/steering/"+id+"/ack", map[string]any{
		"status": status,
		"error":  errMsg,
	}, nil)
}
