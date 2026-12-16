package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// hcClient is the slice of the hc CLI the runner uses, behind an interface
// so the watchdog can be tested without herdr.
type hcClient interface {
	RunBG(ctx context.Context, args []string) ([]byte, error)
	Get(ctx context.Context, addr string) (hcStatus, error)
	List(ctx context.Context) ([]hcTerminal, error)
	Send(ctx context.Context, addr, text string) error
	Keys(ctx context.Context, addr string, keys ...string) error
	Interrupt(ctx context.Context, addr string) error
	Wait(ctx context.Context, addr string, timeoutSec int) error
	Read(ctx context.Context, addr string, lines int) (string, error)
	Kill(ctx context.Context, addr string) error
	Rm(ctx context.Context, addr string) error
}

// hcStatus is one `hc get --json` reading. State is the terminal's
// "finished" when its program exited, otherwise the agent's own status
// (working, idle, done, blocked, error).
type hcStatus struct {
	State    string
	Msg      string
	Turn     int
	StatusAt time.Time
	Name     string
	Cwd      string
}

type hcTerminal struct {
	Address string `json:"address"`
	Name    string `json:"name"`
	State   string `json:"state"`
}

// parseHCGet reads `hc get --json`.
func parseHCGet(out []byte) (hcStatus, error) {
	var res struct {
		State    string `json:"state"`
		Turn     int    `json:"turn"`
		Name     string `json:"name"`
		Cwd      string `json:"cwd"`
		Status   any    `json:"status"`
		StatusMS int64  `json:"status_ms"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return hcStatus{}, err
	}
	hs := hcStatus{Turn: res.Turn, Name: res.Name, Cwd: res.Cwd}
	if res.StatusMS > 0 {
		hs.StatusAt = time.UnixMilli(res.StatusMS)
	}
	if res.State == "finished" {
		hs.State = "finished"
		return hs, nil
	}
	switch v := res.Status.(type) {
	case map[string]any:
		hs.State, _ = v["state"].(string)
		hs.Msg, _ = v["msg"].(string)
	case string:
		hs.State = v
	}
	if hs.State == "" {
		hs.State = "idle"
	}
	return hs, nil
}

type execHC struct{}

func (execHC) run(ctx context.Context, args ...string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return exec.CommandContext(cctx, "hc", args...).Output()
}

func (h execHC) RunBG(ctx context.Context, args []string) ([]byte, error) {
	return exec.CommandContext(ctx, "hc", args...).CombinedOutput()
}

func (h execHC) Get(ctx context.Context, addr string) (hcStatus, error) {
	out, err := h.run(ctx, "get", "--json", addr)
	if err != nil {
		return hcStatus{}, err
	}
	return parseHCGet(out)
}

func (h execHC) List(ctx context.Context) ([]hcTerminal, error) {
	out, err := h.run(ctx, "ls", "--all", "--json")
	if err != nil {
		return nil, err
	}
	var res struct {
		Terminals []hcTerminal `json:"terminals"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, fmt.Errorf("hc ls: %w", err)
	}
	return res.Terminals, nil
}

func (h execHC) Send(ctx context.Context, addr, text string) error {
	_, err := h.run(ctx, "send", addr, text)
	return err
}

func (h execHC) Keys(ctx context.Context, addr string, keys ...string) error {
	_, err := h.run(ctx, append([]string{"keys", addr}, keys...)...)
	return err
}

func (h execHC) Interrupt(ctx context.Context, addr string) error {
	_, err := h.run(ctx, "interrupt", addr)
	return err
}

func (h execHC) Wait(ctx context.Context, addr string, timeoutSec int) error {
	_, err := h.run(ctx, "wait", addr, "--timeout", strconv.Itoa(timeoutSec))
	return err
}

func (h execHC) Read(ctx context.Context, addr string, lines int) (string, error) {
	out, err := h.run(ctx, "read", "--lines", strconv.Itoa(lines), addr)
	return string(out), err
}

func (h execHC) Kill(ctx context.Context, addr string) error {
	_, err := h.run(ctx, "kill", addr)
	return err
}

func (h execHC) Rm(ctx context.Context, addr string) error {
	_, err := h.run(ctx, "rm", addr)
	return err
}

// lastLines keeps the last n non-blank-trailing lines of s.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n "), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
