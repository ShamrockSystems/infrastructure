package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The shamrock-projects MCP server name in ~/.pi/agent/mcp.json.
const shamrockProjectsMCPServer = "shamrock-projects"

// shamrock-projects tools a dispatched pi run of each role may call
// directly. The user-level mcp.json leaves the server `deferred`, so an
// interactive session declares none of its tools; the runner gives each pi
// run its own PI_CODING_AGENT_DIR with an mcp.json that masks the server and
// declares only its role's tools directly (INFRA-34-D / INFRA-49).
//
// The worker and orchestrator lists are the ticket's; the reviewer's is the
// subset its prompt uses: read the ticket and its thread, talk to the
// ticket or operator, report the verdict.
var (
	workerPiTools = []string{
		"whoami",
		"get_ticket",
		"claim_ticket",
		"post_message",
		"read_messages",
		"page_operator",
		"request_clarification",
		"transition_ticket",
		"finish_run",
		"wait_for_event",
		"cancel_wait",
	}
	reviewerPiTools = []string{
		"whoami",
		"get_ticket",
		"read_messages",
		"post_message",
		"page_operator",
		"finish_run",
		"wait_for_event",
		"cancel_wait",
	}
	orchestratorPiTools = []string{
		"whoami",
		"get_board",
		"get_ticket",
		"claim_ticket",
		"post_message",
		"read_messages",
		"transition_ticket",
		"page_operator",
		"finish_run",
		"get_capacity",
		"get_orchestration_brief",
		"request_clarification",
		"update_ticket",
		"dispatch_run",
		"dispatch_review",
		"dispatch_conflict_fix",
		"create_ticket",
		"wait_for_event",
		"cancel_wait",
	}
)

// piRoleTools is the direct shamrock-projects tool set for an assumed role.
// Unknown roles get the worker set: worker is the default role, and every
// dispatched run needs finish_run to report.
func piRoleTools(role string) []string {
	switch strings.TrimSpace(role) {
	case "orchestrator":
		return orchestratorPiTools
	case "reviewer":
		return reviewerPiTools
	default:
		return workerPiTools
	}
}

// piRunMCPConfig rewrites the user-level pi mcp.json for one dispatched run:
// the shamrock-projects server is masked (`hidden`, so it adds no
// mcp_servers line and does not activate tool_search) and only the role's
// tools are declared directly via toolExposure. Every other server and key
// is preserved.
func piRunMCPConfig(base []byte, role string) ([]byte, error) {
	var root map[string]any
	if err := json.Unmarshal(base, &root); err != nil {
		return nil, fmt.Errorf("parse mcp.json: %w", err)
	}
	servers, ok := root["mcpServers"].(map[string]any)
	if !ok {
		return nil, errors.New("mcp.json has no mcpServers object")
	}
	projects, ok := servers[shamrockProjectsMCPServer].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("mcp.json has no %s server", shamrockProjectsMCPServer)
	}
	tools := make(map[string]any, len(piRoleTools(role)))
	for _, name := range piRoleTools(role) {
		tools[name] = "direct"
	}
	projects["exposure"] = "hidden"
	projects["toolExposure"] = tools
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// piBaseAgentDir is the user-level pi agent directory mirrored by a run's
// agent directory.
func piBaseAgentDir() string {
	if v := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".pi", "agent")
}

// piAgentDir is a run's per-run pi agent directory, under the runner's
// runtime directory so it goes with the run's token and env files.
func (r *Runner) piAgentDir(runID string) string {
	return filepath.Join(r.runtimeDir(), runID+".pi-agent")
}

// preparePiAgentDir builds the per-run PI_CODING_AGENT_DIR: a fresh directory
// whose mcp.json carries the role's tool exposure and whose other entries are
// symlinks to the user's pi agent dir (settings, models, auth, packages,
// extensions, skills, sessions), so credentials and session transcripts stay
// shared.
//
// A separate agent dir instead of a workspace .pi/mcp.json override: project
// MCP config loads only after project trust, and --approve would also load
// project settings and extensions from a worker's branch or a reviewer's PR
// checkout, executing PR-controlled code in the runner's environment.
func (r *Runner) preparePiAgentDir(runID, role string) (string, error) {
	base := piBaseAgentDir()
	if base == "" {
		return "", errors.New("cannot determine pi agent directory")
	}
	raw, err := os.ReadFile(filepath.Join(base, "mcp.json"))
	if err != nil {
		return "", fmt.Errorf("read %s/mcp.json: %w", base, err)
	}
	cfg, err := piRunMCPConfig(raw, role)
	if err != nil {
		return "", err
	}
	dir := r.piAgentDir(runID)
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	cleanup := func(err error) (string, error) {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "mcp.json"), cfg, 0o600); err != nil {
		return cleanup(err)
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return cleanup(err)
	}
	for _, e := range entries {
		name := e.Name()
		if name == "mcp.json" {
			continue
		}
		target := filepath.Join(base, name)
		if name == "sessions" {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return cleanup(err)
			}
		}
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			return cleanup(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "sessions")); os.IsNotExist(err) {
		sessions := filepath.Join(base, "sessions")
		if err := os.MkdirAll(sessions, 0o755); err != nil {
			return cleanup(err)
		}
		if err := os.Symlink(sessions, filepath.Join(dir, "sessions")); err != nil {
			return cleanup(err)
		}
	}
	return dir, nil
}
