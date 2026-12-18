package orchestration

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/redact"
	"shamrock.systems/projects/internal/store"
)

// DefaultAgendaText fills {{agenda}} for passes without trigger events: a
// scheduled safety sweep, the manual Orchestrate button, or a project using
// scheduled mode.
const DefaultAgendaText = "No events queued for this pass; work the brief."

// MaxAgendaLines caps how many events a prompt lists; older entries stay in
// the event log and the count says how many were folded away.
const MaxAgendaLines = 50

// AgendaEntryFromEvent captures the structured fields of ev for a pending
// orchestration agenda (no raw message or webhook text).
func AgendaEntryFromEvent(ev events.Event) store.AgendaEntry {
	return store.AgendaEntryFromEvent(ev)
}

// RenderAgenda turns pending agenda entries into the {{agenda}} block and
// the text stored on the run. Only normalized structured fields are shown:
// free-text fields (ticket titles, abandon reasons) and message bodies are
// omitted, so an untrusted event cannot inject instructions into the prompt.
func RenderAgenda(entries []store.AgendaEntry) string {
	if len(entries) == 0 {
		return DefaultAgendaText
	}
	sorted := append([]store.AgendaEntry(nil), entries...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Seq != sorted[j].Seq {
			return sorted[i].Seq < sorted[j].Seq
		}
		return sorted[i].Type < sorted[j].Type
	})

	var b strings.Builder
	b.WriteString("Events since the last pass; handle these first, then work the brief:")
	shown := 0
	for _, e := range sorted {
		if shown >= MaxAgendaLines {
			fmt.Fprintf(&b, "\n- … and %d more event(s) in the log", len(sorted)-shown)
			break
		}
		shown++
		fmt.Fprintf(&b, "\n- [seq %d] %s", e.Seq, e.Type)
		if e.Subject != "" {
			fmt.Fprintf(&b, " on %s", e.Subject)
		}
		if e.Type == events.TypeCIMainChanged {
			if line := formatCIMainChanged(e.Data); line != "" {
				fmt.Fprintf(&b, ": %s", line)
			}
			continue
		}
		if fields := summarizeAgendaData(e.Data); fields != "" {
			fmt.Fprintf(&b, ": %s", fields)
		}
	}
	return b.String()
}

// formatCIMainChanged renders a ci.main.changed event as the compact agenda
// line (for example "main: green -> failing at abc1234, 3 uncovered") rather
// than a JSON dump. Only canonical state tokens, a sanitized branch, a short
// hex head sha and the numeric uncovered count are used; why, unknown_reason,
// fingerprints and every other free-text field stay out so event data cannot
// inject instructions into the prompt.
func formatCIMainChanged(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var d events.CIMainChangedData
	if err := json.Unmarshal(raw, &d); err != nil {
		return ""
	}
	from := agendaCIState(d.From)
	to := agendaCIState(d.To)
	if to == "" {
		to = agendaCIState(d.State)
	}
	if to == "" {
		return ""
	}
	if from == "" {
		from = "unknown"
	}
	branch := sanitizeAgendaValue(d.Branch)
	if branch == "" {
		branch = "main"
	}
	if len([]rune(branch)) > 40 {
		branch = string([]rune(branch)[:40]) + "…"
	}
	sha := agendaShortSHA(d.HeadSHA)
	line := fmt.Sprintf("%s: %s -> %s at %s", branch, from, to, sha)
	if d.Uncovered > 0 {
		line += fmt.Sprintf(", %d uncovered", d.Uncovered)
	}
	return line
}

func agendaCIState(s string) string {
	switch s {
	case "running", "green", "failing", "effects_failing", "stuck", "unknown":
		return s
	}
	return ""
}

func agendaShortSHA(sha string) string {
	var b strings.Builder
	for _, r := range sha {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			b.WriteRune(r)
			if b.Len() == 7 {
				break
			}
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// summarizeAgendaData renders the normalized data fields as sorted k=v
// pairs. Free-text keys are skipped; every value is clipped, stripped of
// control characters and redacted.
func summarizeAgendaData(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var data map[string]any
	if err := dec.Decode(&data); err != nil {
		return ""
	}
	keys := make([]string, 0, len(data))
	for k := range data {
		switch k {
		case "title", "reason", "why", "unknown_reason", "message_id", "owner_id", "reconciled":
			// Free text can carry prompt injection; ids already have a home.
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		v := data[k]
		if v == nil {
			continue
		}
		var s string
		switch x := v.(type) {
		case string:
			s = x
		case bool, json.Number, float64, int, int64:
			s = fmt.Sprint(x)
		default:
			b, err := json.Marshal(x)
			if err != nil {
				continue
			}
			s = string(b)
		}
		if s == "" || s == "false" {
			continue
		}
		s = sanitizeAgendaValue(s)
		parts = append(parts, k+"="+s)
	}
	return strings.Join(parts, ", ")
}

func sanitizeAgendaValue(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = redact.Redact(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "`", "'")
	if len([]rune(s)) > 120 {
		r := []rune(s)
		s = string(r[:120]) + "…"
	}
	return s
}
