package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"shamrock.systems/projects/internal/runner/observe"
)

// hcClient is the slice of the hc CLI the runner uses, behind an interface
// so the watchdog can be tested without herdr. Its Get/List readings are the
// shared observe.Terminal payloads, which also satisfy observe.HCClient.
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

// hcStatus and hcTerminal are the shared observe.Terminal readings. Use
// RunState() for the effective watchdog state (terminal "finished" or the
// program's 7501 status word).
type hcStatus = observe.Terminal
type hcTerminal = observe.Terminal

// parseHCGet reads `hc get --json`.
func parseHCGet(out []byte) (hcStatus, error) {
	return observe.ParseTerminal(out)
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
	return observe.ParseTerminal(out)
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
