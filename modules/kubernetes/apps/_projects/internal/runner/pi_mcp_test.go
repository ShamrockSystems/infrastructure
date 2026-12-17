package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestPiRoleTools(t *testing.T) {
	cases := map[string]struct {
		role string
		want []string
	}{
		"worker": {
			"worker",
			[]string{
				"cancel_wait", "claim_ticket", "finish_run", "get_ticket",
				"page_operator", "post_message", "read_messages",
				"request_clarification", "transition_ticket", "wait_for_event",
				"whoami",
			},
		},
		"default": {
			"",
			[]string{
				"cancel_wait", "claim_ticket", "finish_run", "get_ticket",
				"page_operator", "post_message", "read_messages",
				"request_clarification", "transition_ticket", "wait_for_event",
				"whoami",
			},
		},
		"reviewer": {
			"reviewer",
			[]string{
				"cancel_wait", "finish_run", "get_ticket", "page_operator",
				"post_message", "read_messages", "wait_for_event", "whoami",
			},
		},
		"orchestrator": {
			"orchestrator",
			[]string{
				"cancel_wait", "claim_ticket", "create_ticket", "dispatch_conflict_fix",
				"dispatch_review", "dispatch_run", "finish_run", "get_board",
				"get_capacity", "get_orchestration_brief", "get_ticket", "page_operator",
				"post_message", "read_messages", "request_clarification",
				"transition_ticket", "update_ticket", "wait_for_event", "whoami",
			},
		},
	}
	for name, tc := range cases {
		got := append([]string(nil), piRoleTools(tc.role)...)
		sort.Strings(got)
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Fatalf("%s: piRoleTools(%q) = %v, want %v", name, tc.role, got, tc.want)
		}
	}
}

const samplePiMCP = `{
  "mcpServers": {
    "shamrock-projects": {
      "command": "project-mcp",
      "exposure": "deferred",
      "toolExposure": {
        "whoami": "direct",
        "finish_run": "direct",
        "dispatch_run": "direct"
      },
      "description": "Shamrock Projects"
    },
    "nanokvm-hellebore0": {
      "url": "http://172.27.67.1:8090/hellebore0/mcp",
      "exposure": "deferred",
      "enabled": false
    }
  }
}`

func TestPiRunMCPConfig(t *testing.T) {
	for role, wantTools := range map[string][]string{
		"worker":       workerPiTools,
		"reviewer":     reviewerPiTools,
		"orchestrator": orchestratorPiTools,
	} {
		out, err := piRunMCPConfig([]byte(samplePiMCP), role)
		if err != nil {
			t.Fatalf("%s: %v", role, err)
		}
		var root map[string]any
		if err := json.Unmarshal(out, &root); err != nil {
			t.Fatalf("%s: output is not JSON: %v", role, err)
		}
		servers := root["mcpServers"].(map[string]any)
		if _, ok := servers["nanokvm-hellebore0"]; !ok {
			t.Fatalf("%s: dropped unrelated server", role)
		}
		p := servers[shamrockProjectsMCPServer].(map[string]any)
		if p["exposure"] != "hidden" {
			t.Fatalf("%s: exposure = %v, want hidden", role, p["exposure"])
		}
		if p["description"] != "Shamrock Projects" || p["command"] != "project-mcp" {
			t.Fatalf("%s: dropped server fields: %v", role, p)
		}
		te := p["toolExposure"].(map[string]any)
		if len(te) != len(wantTools) {
			t.Fatalf("%s: toolExposure has %d entries, want %d: %v", role, len(te), len(wantTools), te)
		}
		for _, name := range wantTools {
			if te[name] != "direct" {
				t.Fatalf("%s: tool %s exposure = %v, want direct", role, name, te[name])
			}
		}
	}
}

func TestPiRunMCPConfigErrors(t *testing.T) {
	if _, err := piRunMCPConfig([]byte("not json"), "worker"); err == nil {
		t.Fatal("expected parse error")
	}
	if _, err := piRunMCPConfig([]byte(`{"mcpServers":{}}`), "worker"); err == nil {
		t.Fatal("expected missing-server error")
	}
}

func TestPreparePiAgentDir(t *testing.T) {
	tmp := t.TempDir()
	base := filepath.Join(tmp, "agent")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "mcp.json"), []byte(samplePiMCP), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "settings.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", base)
	t.Setenv("XDG_RUNTIME_DIR", tmp)

	r := &Runner{}
	dir, err := r.preparePiAgentDir("run-abc123", "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(tmp, "projects-runner", "run-abc123.pi-agent"); dir != want {
		t.Fatalf("dir = %q, want %q", dir, want)
	}
	fi, err := os.Lstat(filepath.Join(dir, "mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() {
		t.Fatalf("mcp.json is not a regular file: %v", fi.Mode())
	}
	out, err := os.ReadFile(filepath.Join(dir, "mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(out, &root); err != nil {
		t.Fatal(err)
	}
	te := root["mcpServers"].(map[string]any)[shamrockProjectsMCPServer].(map[string]any)["toolExposure"].(map[string]any)
	if len(te) != len(reviewerPiTools) {
		t.Fatalf("reviewer toolExposure = %v", te)
	}
	for _, link := range []string{"settings.json", "sessions"} {
		lfi, err := os.Lstat(filepath.Join(dir, link))
		if err != nil {
			t.Fatalf("%s: %v", link, err)
		}
		if lfi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s is not a symlink", link)
		}
	}
	if target, err := os.Readlink(filepath.Join(dir, "settings.json")); err != nil || target != filepath.Join(base, "settings.json") {
		t.Fatalf("settings symlink target = %q, err=%v", target, err)
	}
	if fi, err := os.Stat(filepath.Join(base, "sessions")); err != nil || !fi.IsDir() {
		t.Fatalf("base sessions dir missing: %v", err)
	}
}
