package lifecycle

import (
	"fmt"
	"sort"
	"strings"

	"shamrock.systems/projects/internal/model"
)

// The watchdog's abandon message used to end with the last 1500 characters of
// the terminal's screen, which on a working pi or Claude Code run was almost
// all TUI chrome. Now the runner sends the run's final activity snapshot
// (RunActivity v1) with the abandon request, and the message renders a "Last
// activity" block from it: the state (since when, turn), the last tool call,
// the recent activity ring (including the watchdog's own nudge/overtime
// reminders), a redacted last_text excerpt (<=400 chars, operator decision)
// and the helpers still running. The block is capped at 1500 chars (operator
// decision); the cleaned screen tail is only a fallback, when there is no
// activity or its confidence is "screen".
const (
	abandonBlockMax  = 1500
	abandonTextMax   = 400
	abandonRecentMax = 5
)

// activityBlock renders a run's final activity snapshot as the "Last
// activity" block body, at most abandonBlockMax characters.
func activityBlock(a *model.RunActivity) string {
	if a == nil {
		return ""
	}
	var b strings.Builder
	head := "State: " + activityStateLabel(a.State)
	if a.StateSince != nil && !a.StateSince.IsZero() {
		head += " since " + a.StateSince.UTC().Format("15:04")
	}
	if a.Turn > 0 {
		head += fmt.Sprintf(" (turn %d)", a.Turn)
	}
	if tool := lastToolSummary(a); tool != "" {
		head += " · last tool: " + tool
	}
	b.WriteString(head)

	if recent := recentSummary(a.Recent); recent != "" {
		b.WriteString("\nRecent: " + recent)
	}
	if text := inlineText(a.LastText); text != "" {
		text = truncateRunes(text, abandonTextMax)
		b.WriteString("\nLast text: \"" + strings.ReplaceAll(text, "\"", "'") + "\"")
	}
	if helpers := helpersSummary(a.Children); helpers != "" {
		b.WriteString("\nHelpers still running: " + helpers)
	}
	return truncateRunes(b.String(), abandonBlockMax)
}

func activityStateLabel(s model.ActivityState) string {
	if s == "" {
		return "unknown"
	}
	return string(s)
}

// lastToolSummary is the tool the snapshot names as current when it is
// running one, otherwise the newest tool entry in recent[].
func lastToolSummary(a *model.RunActivity) string {
	if a.Current.Kind == model.CurrentTool && a.Current.Tool != "" {
		s := displayTool(a.Current.Tool)
		if sum := inlineText(a.Current.Summary); sum != "" {
			s += " `" + strings.ReplaceAll(sum, "`", "'") + "`"
		}
		return s
	}
	for i := len(a.Recent) - 1; i >= 0; i-- {
		r := a.Recent[i]
		if r.Tool == "" {
			continue
		}
		s := displayTool(r.Tool)
		if sum := inlineText(r.Summary); sum != "" {
			s += " `" + strings.ReplaceAll(sum, "`", "'") + "`"
		}
		return s + okMark(r.OK)
	}
	return ""
}

// recentSummary renders the newest entries of the recent-activity ring in
// time order: tool calls with their success mark, the watchdog's nudges and
// overtime reminders, and other kinds by name.
func recentSummary(recent []model.ActivityRecent) string {
	if len(recent) == 0 {
		return ""
	}
	items := make([]model.ActivityRecent, len(recent))
	copy(items, recent)
	sort.SliceStable(items, func(i, j int) bool { return items[i].At.Before(items[j].At) })
	if len(items) > abandonRecentMax {
		items = items[len(items)-abandonRecentMax:]
	}
	parts := make([]string, 0, len(items))
	for _, r := range items {
		if s := recentEntry(r); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " · ")
}

func recentEntry(r model.ActivityRecent) string {
	switch r.Kind {
	case model.RecentTool, model.RecentError:
		s := displayTool(r.Tool)
		if sum := inlineText(r.Summary); sum != "" {
			if s == "" {
				s = sum
			} else {
				s += " " + sum
			}
		}
		if s == "" {
			if r.Kind == model.RecentError {
				s = "error"
			} else {
				s = "tool"
			}
		}
		return s + okMark(r.OK)
	case model.RecentNudge:
		s := inlineText(r.Summary)
		switch {
		case s == "":
			return "nudge"
		case strings.HasPrefix(s, "nudge") || strings.HasPrefix(s, "overtime"):
			return s
		default:
			return "nudge: " + s
		}
	case model.RecentSteer:
		return withDetail("steer", r.Summary)
	case model.RecentCompaction:
		return withDetail("compaction", r.Summary)
	case model.RecentText:
		if sum := inlineText(r.Summary); sum != "" {
			return "text \"" + strings.ReplaceAll(sum, "\"", "'") + "\""
		}
		return ""
	default:
		if sum := inlineText(r.Summary); sum != "" {
			if r.Tool != "" {
				return displayTool(r.Tool) + " " + sum
			}
			return sum
		}
		return displayTool(r.Tool)
	}
}

func withDetail(kind, detail string) string {
	if d := inlineText(detail); d != "" {
		return kind + ": " + d
	}
	return kind
}

func okMark(ok bool) string {
	if ok {
		return " ✓"
	}
	return " ✗"
}

// displayTool shortens MCP tool names (mcp__server__tool -> "mcp tool"),
// matching how the plan writes them.
func displayTool(tool string) string {
	tool = inlineText(tool)
	if strings.HasPrefix(tool, "mcp__") {
		if i := strings.LastIndex(tool, "__"); i >= 0 && i+2 < len(tool) {
			return "mcp " + tool[i+2:]
		}
	}
	return tool
}

// helpersSummary lists the helpers (child terminals, subagents, background
// tasks) that were still running when the run was closed.
func helpersSummary(children []model.ActivityChild) string {
	var parts []string
	for _, c := range children {
		if !helperRunning(c.State) {
			continue
		}
		label := inlineText(c.ID)
		if label == "" {
			label = inlineText(c.Name)
		}
		if label == "" {
			label = "helper"
		}
		var meta []string
		if a := inlineText(c.Agent); a != "" {
			meta = append(meta, a)
		}
		if n := inlineText(c.Name); n != "" && n != label {
			meta = append(meta, n)
		}
		s := label
		if len(meta) > 0 {
			s += " (" + strings.Join(meta, ", ") + ")"
		}
		if st := inlineText(c.State); st != "" {
			s += " " + st
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " · ")
}

// helperRunning matches the observers' childActive rule: done, finished,
// exited, error, failed, abandoned and unknown children are not running.
func helperRunning(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "", "done", "finished", "exited", "error", "failed", "abandoned":
		return false
	}
	return true
}

// inlineText collapses a free-text value to one whitespace-normalised line,
// so a summary or excerpt can never break the block's line layout.
func inlineText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}
