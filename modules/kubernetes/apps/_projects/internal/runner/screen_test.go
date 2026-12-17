package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The screen fixtures are excerpts of real hc read screens (pi 1.6.0 in
// --tui-mode regular and fullscreen, and Claude Code 2.1.329 at its prompt),
// with conversation text replaced by placeholders. No transcript content or
// secret is committed.

func readScreenFixture(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(raw)
}

func TestCleanScreenTailPiRegularMode(t *testing.T) {
	raw := readScreenFixture(t, "pi-screen-regular.txt")
	got := cleanScreenTail(raw, "pi")
	for _, gone := range []string{"──", "Working", "~/work", "↑140k", "⚡ TPS"} {
		if strings.Contains(got, gone) {
			t.Fatalf("pi chrome %q kept in cleaned tail:\n%s", gone, got)
		}
	}
	for _, kept := range []string{
		`I'll check the runner's watchdog first.`,
		"$ go test ./internal/runner",
		"ok  \tshamrock.systems/projects/internal/runner\t0.24s",
		"Edited internal/runner/runner.go",
	} {
		if !strings.Contains(got, kept) {
			t.Fatalf("content %q dropped:\n%s", kept, got)
		}
	}
	if strings.Contains(got, "\n\n\n") {
		t.Fatalf("blank lines not collapsed:\n%q", got)
	}
}

// The t2b-style footer (the lines a working fullscreen pi leaves at the end
// of its screen) must clean down to nothing.
func TestCleanScreenTailPiFooterOnlyIsEmpty(t *testing.T) {
	for _, name := range []string{"pi-screen-footer-t2b.txt", "pi-screen-wrapped-footer.txt"} {
		if got := cleanScreenTail(readScreenFixture(t, name), "pi"); got != "" {
			t.Fatalf("%s: kept lines:\n%q", name, got)
		}
	}
}

func TestCleanScreenTailClaudeCode(t *testing.T) {
	raw := readScreenFixture(t, "claude-screen.txt")
	got := cleanScreenTail(raw, "claude-code")
	for _, gone := range []string{"● high", "──", "Try \"fix lint errors\"", "⏵⏵", "auto mode"} {
		if strings.Contains(got, gone) {
			t.Fatalf("claude chrome %q kept in cleaned tail:\n%s", gone, got)
		}
	}
	for _, kept := range []string{
		"Your login expires in 3 days",
		"> fix the failing test",
		"⏺ Bash(go test ./...)",
		"ok  shamrock.systems/projects/internal/runner",
	} {
		if !strings.Contains(got, kept) {
			t.Fatalf("content %q dropped:\n%s", kept, got)
		}
	}
}

func TestCleanScreenTailClaudeInputBox(t *testing.T) {
	if got := cleanScreenTail(readScreenFixture(t, "claude-screen-input-box.txt"), "claude-code"); got != "" {
		t.Fatalf("claude input box/hints kept lines:\n%q", got)
	}
}

// Unknown CLIs still lose rules and spinner rules, but keep their footer.
func TestCleanScreenTailUnknownApp(t *testing.T) {
	raw := "real output\n──────\n── ⠋ Working ──\nfooter: keep me\n"
	got := cleanScreenTail(raw, "bash")
	want := "real output\nfooter: keep me"
	if got != want {
		t.Fatalf("cleanScreenTail(bash) = %q, want %q", got, want)
	}
}

func TestCleanScreenTailKeepsLast30Lines(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 40; i++ {
		b.WriteString("line ")
		b.WriteByte(byte('a' + i%26))
		b.WriteByte('\n')
	}
	got := cleanScreenTail(b.String(), "pi")
	lines := strings.Split(got, "\n")
	if len(lines) != screenTailLines {
		t.Fatalf("kept %d lines, want %d", len(lines), screenTailLines)
	}
	if lines[0] != "line k" { // 40 - 30 = 10 -> 'a'+10 = 'k'
		t.Fatalf("first kept line = %q", lines[0])
	}
}
