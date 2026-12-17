package runner

import (
	"regexp"
	"strings"
	"unicode"
)

// hc read returns a terminal's screen and scrollback, which for a coding
// agent's TUI is mostly redrawn chrome: rules, spinner rules, the input box
// and the footer (cwd/branch, token counters, TPS). The abandon message used
// to show the last 60 lines of that as-is, which on a working pi or Claude
// Code run was noise. The runner cleans the tail per CLI (keyed off the
// terminal's OSC 7501 status.app) before sending it; the server renders it
// only as a fallback when there is no activity snapshot or the snapshot's
// confidence is "screen".
//
// Cleaning is deliberately lossless for content: a line is dropped only when
// it is box-drawing/rule chrome, a spinner rule, or a known footer/hint line
// of that CLI. Everything else is kept verbatim (trailing whitespace trimmed),
// runs of blank lines collapse to one, and the last screenTailLines lines are
// kept.

const screenTailLines = 30

// ruleRunes are the box-drawing and rule characters the TUIs draw chrome with.
const ruleRunes = "─━═│╭╮╰╯┌┐└┘├┤┬┴┼▔▁"

var (
	// pi's footer, both the fullscreen TUI and --tui-mode regular:
	//   ~/work/infrastructure (main)
	//   ↑140k ↓18k R2.4M CH98.8% $0.039 14.3%/1.0M (auto)  (opencode-go) model • high
	//   ⚡ TPS: 23.1 tok/s (5014 tok in 205.7s · TTFT: 2956 ms)
	// Regular mode wraps the model line and its thinking level onto two
	// lines; the bare level continuation is dropped after a footer line.
	piCwdFooterRe     = regexp.MustCompile(`^\s*(?:~|/)\S+\s+\([^()\s]+\)\s*$`)
	piCountersRe      = regexp.MustCompile(`^\s*↑\S*\s+↓\S*`)
	piContextFooterRe = regexp.MustCompile(`^\s*(?:↑\S*\s+↓\S*\s+.*)?\d+(?:\.\d+)?%/\d+(?:\.\d+)?[kKmM]\b`)
	piTPSRe           = regexp.MustCompile(`^\s*⚡\s*TPS:`)
	piThinkingTailRe  = regexp.MustCompile(`^\s*(?:off|minimal|low|medium|high|xhigh)\s*$`)

	// Claude Code's input box and hint/status lines.
	claudePromptOnlyRe = regexp.MustCompile(`^\s*[❯›]\s*(?:Try\s+"[^"]*")?\s*$`)
	claudeHintsRe      = regexp.MustCompile(`(?i)^\s*(?:\?\s+for shortcuts\b|⏵⏵|(?:esc to interrupt|press ctrl-c again to exit)\b|←/→ to switch\b|●\s*[\w.-]+\s+·\s+/effort\s*$)`)
	claudeEscRe        = regexp.MustCompile(`(?i)\(esc to interrupt\)\s*$`)
)

// cleanScreenTail strips the CLI's TUI chrome from a raw hc screen reading.
// app is the terminal's status.app ("pi", "claude-code", ...); an unknown app
// gets only the generic box-drawing/spinner-rule filter.
func cleanScreenTail(raw, app string) string {
	if raw == "" {
		return ""
	}
	app = strings.ToLower(strings.TrimSpace(app))
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	prevPiFooter := false
	for _, line := range lines {
		line = strings.TrimRight(line, " \t\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			prevPiFooter = false
			// Collapse runs of blank lines and never start with one.
			if len(out) > 0 && out[len(out)-1] != "" {
				out = append(out, "")
			}
			continue
		}
		if isRuleChrome(trimmed) || isSpinnerRule(trimmed) {
			prevPiFooter = false
			continue
		}
		switch {
		case app == "pi":
			if isPiFooter(trimmed) {
				prevPiFooter = true
				continue
			}
			// A wrapped footer's bare thinking level belongs to the footer.
			if prevPiFooter && piThinkingTailRe.MatchString(trimmed) {
				prevPiFooter = false
				continue
			}
		case app == "claude-code" || app == "claude":
			if isClaudeChrome(trimmed) {
				continue
			}
		}
		prevPiFooter = false
		out = append(out, line)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	if len(out) > screenTailLines {
		out = out[len(out)-screenTailLines:]
	}
	return strings.Join(out, "\n")
}

// isRuleChrome reports a line made mostly of box-drawing/rule characters
// (a horizontal rule, a box border, a nearly empty box row).
func isRuleChrome(s string) bool {
	var nonSpace, rule int
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		nonSpace++
		if isRuleRune(r) {
			rule++
		}
	}
	return nonSpace > 0 && rule*3 >= nonSpace*2
}

// isSpinnerRule reports a rule line with a spinner glyph in it, e.g.
// "── ⠏ Working ──────────" (pi draws one while a turn is active).
func isSpinnerRule(s string) bool {
	var braille, rule bool
	for _, r := range s {
		switch {
		case r >= 0x2800 && r <= 0x28FF:
			braille = true
		case isRuleRune(r):
			rule = true
		}
	}
	return braille && rule
}

func isRuleRune(r rune) bool {
	return strings.ContainsRune(ruleRunes, r)
}

func isPiFooter(s string) bool {
	return piCwdFooterRe.MatchString(s) ||
		piCountersRe.MatchString(s) ||
		piContextFooterRe.MatchString(s) ||
		piTPSRe.MatchString(s)
}

func isClaudeChrome(s string) bool {
	// Top/bottom of a box (input box, welcome box).
	if r := []rune(s); len(r) > 0 && strings.ContainsRune("╭╰┌└", r[0]) && strings.ContainsAny(s, ruleRunes) {
		return true
	}
	if claudePromptOnlyRe.MatchString(s) || claudeHintsRe.MatchString(s) || claudeEscRe.MatchString(s) {
		return true
	}
	return false
}
