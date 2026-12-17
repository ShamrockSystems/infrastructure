package observe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/redact"
	"shamrock.systems/projects/internal/workspace"
)

// AgyLayer is the agy statusLine observer. It reads only the per-run JSON file
// written by `projects agy-statusline <run>` from agy's custom statusLine stdin
// payload ($XDG_RUNTIME_DIR/projects-runner/<run>.agy.json). It never opens
// agy's SQLite conversation databases (~/.gemini/antigravity-cli/conversations/
// *.db, whose blobs are undocumented protobuf): the statusLine JSON is the
// only structured source, and the hc/OSC 7501 layer stays underneath as both
// the state fallback and the source of hc/background children.
//
// Observed in a scratch agy 1.5.13 session (2026-12-17): the payload carries
// version, session_id/conversation_id, model{id, display_name, effort},
// workspace, context_window{total_input_tokens, total_output_tokens,
// context_window_size, used_percentage, remaining_percentage, current_usage},
// agent_state (idle, working, tool_use, authenticating), optional
// conversation_title, subagents[]{name, role, model, status} (status "running",
// "waiting", ...), tool_confirmation_pending, quota and cosmetic fields.
// agy invokes the command about every 300 ms while a turn is active (the TUI
// animation tick) and on render events when idle, so the file's mtime is used
// to detect staleness rather than assuming a fixed cadence. A payload older
// than StaleAfter (30 s), missing, malformed or from an unknown version
// degrades to the hc layer.
//
// Only derived data enters the snapshot: subagents become ChildSubagent rows
// (name, model, status; the role field is a prompt and is deliberately never
// copied), tool_confirmation_pending marks the run blocked on permission,
// context counters/model/session id are folded in, and the confidence remains
// "status" (this is a structured status source, not a transcript). The writer
// throttles writes and keeps the default status line via stack_with_default;
// Prepare also sets AGY_CLI_OSC7501_MESSAGES=brief so the 7501 msg never
// carries a pending command or question's text.
type AgyLayer struct {
	RunID string
	// Path overrides the statusLine JSON path; production leaves it empty and
	// derives $XDG_RUNTIME_DIR/projects-runner/<run>.agy.json from RunID.
	Path string
	// Now overrides the clock (tests).
	Now func() time.Time
	// StaleAfter is how old the statusLine file may be before the adapter
	// degrades to hc. Zero means the default agyStaleAfter.
	StaleAfter time.Duration
	// Executable overrides the command path embedded in --settings (tests).
	Executable string
}

const (
	// agyStaleAfter: agy redraws the status line every ~300 ms while working
	// and on events when idle (an 8–11 s quiet gap was observed waiting on a
	// subagent), so 30 s safely distinguishes quiet from a dead writer.
	agyStaleAfter = 30 * time.Second
	// agyStatusLineThrottle is the writer's minimum rewrite interval for an
	// unchanged structured payload; state changes and a changed signature
	// always write immediately.
	agyStatusLineThrottle = time.Second
	// AgyStatusLineMaxBytes bounds the payload file the writer accepts and
	// the adapter reads.
	AgyStatusLineMaxBytes = 1 << 20
	agySubagentMax        = 64
)

// NewAgyLayer builds an agy adapter for a run. The run ID names the statusLine
// JSON file, so a restarted runner adopting the run finds the same file.
func NewAgyLayer(run model.AgentRun) *AgyLayer {
	return &AgyLayer{RunID: strings.TrimSpace(run.ID)}
}

func (l *AgyLayer) now() time.Time {
	if l.Now != nil {
		return l.Now().UTC()
	}
	return time.Now().UTC()
}

func (l *AgyLayer) staleAfter() time.Duration {
	if l.StaleAfter > 0 {
		return l.StaleAfter
	}
	return agyStaleAfter
}

// RuntimeDir is the runner's per-user runtime directory. It matches
// runner.runtimeDir (which calls this) so the statusLine writer and the
// observer agree on the file path without configuration.
func RuntimeDir() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = fmt.Sprintf("/tmp/projects-runner-%d", os.Getuid())
	}
	return filepath.Join(dir, "projects-runner")
}

func agyRunFileID(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

// AgyStatusLinePath is $XDG_RUNTIME_DIR/projects-runner/<run>.agy.json (with
// the runner's /tmp fallback when XDG_RUNTIME_DIR is unset). Empty when runID
// is not a safe filename component.
func AgyStatusLinePath(runID string) string {
	id := strings.TrimSpace(runID)
	if !agyRunFileID(id) {
		return ""
	}
	return filepath.Join(RuntimeDir(), id+".agy.json")
}

// statusLinePath returns the only file this adapter may read. It rejects
// conversation database paths defensively; production never points at them.
func (l *AgyLayer) statusLinePath() string {
	p := l.Path
	if p == "" {
		p = AgyStatusLinePath(l.RunID)
	}
	if p == "" {
		return ""
	}
	lower := strings.ToLower(filepath.ToSlash(p))
	if strings.HasSuffix(lower, ".db") || strings.Contains(lower, "/conversations/") {
		return ""
	}
	return p
}

func agyShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Prepare wire two per-session settings: a statusLine command that writes the
// payload for this run (stacked over agy's default status line, which stays
// visible) and AGY_CLI_OSC7501_MESSAGES=brief. brief drops the pending
// command/question details from the 7501 message; the structured statusLine
// payload already tells the observer that a confirmation is pending without
// copying that untrusted text into RunActivity. Nothing is written to agy's
// settings.json (--settings is session-only).
func (l *AgyLayer) Prepare(run model.AgentRun, ws workspace.Workspace) ([]string, map[string]string) {
	if id := strings.TrimSpace(run.ID); id != "" {
		l.RunID = id
	}
	if !agyRunFileID(l.RunID) {
		return nil, nil
	}
	exe := l.Executable
	if exe == "" {
		if resolved, err := os.Executable(); err == nil {
			exe = resolved
		}
	}
	if exe == "" {
		return nil, nil
	}
	cmd := agyShellQuote(exe) + " agy-statusline " + agyShellQuote(l.RunID)
	settings := struct {
		StatusLine struct {
			Command          string `json:"command"`
			StackWithDefault bool   `json:"stack_with_default"`
		} `json:"statusLine"`
	}{}
	settings.StatusLine.Command = cmd
	settings.StatusLine.StackWithDefault = true
	raw, err := json.Marshal(settings)
	if err != nil {
		return nil, nil
	}
	return []string{"--settings", string(raw)}, map[string]string{"AGY_CLI_OSC7501_MESSAGES": "brief"}
}

// ── payload schema ─────────────────────────────────────────────────────────

type agyModel struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Effort      string `json:"effort"`
}

type agyCurrentUsage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

type agyContextWindow struct {
	TotalInputTokens  int64            `json:"total_input_tokens"`
	TotalOutputTokens int64            `json:"total_output_tokens"`
	ContextWindowSize int64            `json:"context_window_size"`
	UsedPercentage    float64          `json:"used_percentage"`
	RemainingPercent  float64          `json:"remaining_percentage"`
	CurrentUsage      *agyCurrentUsage `json:"current_usage"`
}

type agySubagent struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Role   string `json:"role"` // prompt text: never copied into the snapshot
	Model  string `json:"model"`
	Status string `json:"status"`
}

type agyPayload struct {
	Cwd                     string           `json:"cwd"`
	SessionID               string           `json:"session_id"`
	ConversationID          string           `json:"conversation_id"`
	ConversationTitle       string           `json:"conversation_title"`
	Version                 string           `json:"version"`
	Product                 string           `json:"product"`
	Model                   agyModel         `json:"model"`
	Workspace               json.RawMessage  `json:"workspace"`
	ContextWindow           agyContextWindow `json:"context_window"`
	AgentState              string           `json:"agent_state"`
	CycleMode               string           `json:"cycle_mode"`
	ToolConfirmationPending bool             `json:"tool_confirmation_pending"`
	Subagents               []agySubagent    `json:"subagents"`
}

func parseAgyPayload(raw []byte) (agyPayload, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > AgyStatusLineMaxBytes || trimmed[0] != '{' {
		return agyPayload{}, false
	}
	var p agyPayload
	if err := json.Unmarshal(trimmed, &p); err != nil {
		return agyPayload{}, false
	}
	return p, true
}

// agyVersionSupported accepts the statusLine schema this adapter was built
// against: agy 1.5.x (1.5.13 is current). An unknown or missing version
// degrades to the hc layer instead of guessing at fields.
func agyVersionSupported(v string) bool {
	parts := strings.SplitN(strings.TrimSpace(v), ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, err1 := parseAgyInt(parts[0])
	minor, err2 := parseAgyInt(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return major == 1 && minor == 5
}

func parseAgyInt(s string) (int, error) {
	var n int
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("not a number")
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, nil
}

// ── Poll ───────────────────────────────────────────────────────────────────

// Poll folds a fresh statusLine payload into snap. A missing, stale, malformed
// or unknown-version file leaves the hc layer's state, status, children and
// current in place (with confidence "status") and always returns nil, so
// observation can never fail a run.
func (l *AgyLayer) Poll(_ context.Context, _ Terminal, snap *model.RunActivity) error {
	if snap.V == 0 {
		snap.V = model.RunActivityVersion
	}
	path := l.statusLinePath()
	if path == "" {
		l.degrade(snap)
		return nil
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > AgyStatusLineMaxBytes {
		l.degrade(snap)
		return nil
	}
	now := l.now()
	age := now.Sub(info.ModTime().UTC())
	if age > l.staleAfter() {
		l.degrade(snap)
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		l.degrade(snap)
		return nil
	}
	payload, ok := parseAgyPayload(raw)
	if !ok || !agyVersionSupported(payload.Version) {
		l.degrade(snap)
		return nil
	}
	l.apply(payload, snap, now)
	return nil
}

func agyModelName(m agyModel) string {
	name := strings.TrimSpace(m.DisplayName)
	if name == "" {
		name = strings.TrimSpace(m.ID)
	}
	if name == "" {
		return ""
	}
	return truncateRunes(redact.Redact(name), 80)
}

func agyNormalizeStatus(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return "running"
	}
	return truncateRunes(redact.Redact(s), 40)
}

func agySubagentChildren(subagents []agySubagent) []model.ActivityChild {
	if len(subagents) == 0 {
		return nil
	}
	if len(subagents) > agySubagentMax {
		subagents = subagents[:agySubagentMax]
	}
	out := make([]model.ActivityChild, 0, len(subagents))
	seen := map[string]bool{}
	for i, s := range subagents {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			name = "subagent"
		}
		name = truncateRunes(redact.Redact(name), 160)
		id := strings.TrimSpace(s.ID)
		if id == "" {
			id = name
		}
		if seen[id] {
			id = fmt.Sprintf("%s-%d", id, i)
		}
		seen[id] = true
		agent := strings.TrimSpace(s.Model)
		if agent != "" {
			agent = truncateRunes(redact.Redact(agent), 80)
		}
		out = append(out, model.ActivityChild{
			Kind:  model.ChildSubagent,
			ID:    truncateRunes(redact.Redact(id), 120),
			Name:  name,
			Agent: agent,
			State: agyNormalizeStatus(s.Status),
		})
	}
	return out
}

// applySubagentChildren replaces this adapter's subagent rows while keeping
// the hc terminals and 7501 record children the shared layer produced.
func applySubagentChildren(snap *model.RunActivity, kids []model.ActivityChild) {
	merged := make([]model.ActivityChild, 0, len(snap.Children)+len(kids))
	for _, c := range snap.Children {
		if c.Kind == model.ChildSubagent {
			continue
		}
		merged = append(merged, c)
	}
	merged = append(merged, kids...)
	sortChildren(merged)
	snap.Children = merged
}

func removeSubagentChildren(snap *model.RunActivity) {
	if len(snap.Children) == 0 {
		return
	}
	kept := make([]model.ActivityChild, 0, len(snap.Children))
	for _, c := range snap.Children {
		if c.Kind != model.ChildSubagent {
			kept = append(kept, c)
		}
	}
	snap.Children = kept
}

func sortChildren(children []model.ActivityChild) {
	// Same deterministic order as normalizeActivity/applyClaudeChildren.
	for i := 1; i < len(children); i++ {
		for j := i; j > 0 && childLess(children[j], children[j-1]); j-- {
			children[j], children[j-1] = children[j-1], children[j]
		}
	}
}

func childLess(a, b model.ActivityChild) bool {
	if a.ID != b.ID {
		return a.ID < b.ID
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	return a.Name < b.Name
}

func (l *AgyLayer) apply(p agyPayload, snap *model.RunActivity, now time.Time) {
	snap.Source.CLI = "agy"
	if v := strings.TrimSpace(p.Version); v != "" {
		snap.Source.Version = truncateRunes(redact.Redact(v), 40)
	}
	sid := strings.TrimSpace(p.ConversationID)
	if sid == "" {
		sid = strings.TrimSpace(p.SessionID)
	}
	if sid != "" {
		snap.Source.SessionID = truncateRunes(redact.Redact(sid), 80)
	}
	// Structured status, not a transcript: the UI should still call this
	// "from status", and staleness falls back to hc without pretending.
	snap.Source.Confidence = model.ConfidenceStatus
	snap.Model = agyModelName(p.Model)

	c := snap.Counters
	if p.ContextWindow.TotalInputTokens > 0 {
		c.InputTokens = p.ContextWindow.TotalInputTokens
	} else {
		c.InputTokens = 0
	}
	if p.ContextWindow.TotalOutputTokens > 0 {
		c.OutputTokens = p.ContextWindow.TotalOutputTokens
	} else {
		c.OutputTokens = 0
	}
	if p.ContextWindow.UsedPercentage > 0 {
		pct := math.Round(p.ContextWindow.UsedPercentage*10) / 10
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}
		c.ContextPct = pct
	} else {
		c.ContextPct = 0
	}
	snap.Counters = c

	kids := agySubagentChildren(p.Subagents)
	applySubagentChildren(snap, kids)
	active := 0
	for _, k := range kids {
		if childActive(k.State) {
			active++
		}
	}

	if p.ToolConfirmationPending {
		if snap.State != model.ActivityBlocked || snap.StateSince == nil {
			ts := now
			snap.StateSince = &ts
		}
		snap.State = model.ActivityBlocked
		snap.BlockedKind = model.BlockedPermission
		snap.Current = model.ActivityCurrent{Kind: model.CurrentBlocked}
		return
	}
	if snap.State == model.ActivityWorking && active > 0 {
		switch snap.Current.Kind {
		case "", model.CurrentResponding, model.CurrentWaitingChildren:
			snap.Current = model.ActivityCurrent{Kind: model.CurrentWaitingChildren}
		}
	}
}

// degrade withdraws everything the statusLine adapter contributed, leaving
// the hc layer's state, status, children and current in place.
func (l *AgyLayer) degrade(snap *model.RunActivity) {
	snap.Source.Confidence = model.ConfidenceStatus
	snap.Model = ""
	snap.Counters = model.ActivityCounters{}
	removeSubagentChildren(snap)
}

// ── statusLine writer ──────────────────────────────────────────────────────

type agySignature struct {
	Version           string
	SessionID         string
	ConversationID    string
	ConversationTitle string
	Model             agyModel
	ContextWindow     agyContextWindow
	AgentState        string
	Pending           bool
	Subagents         []agySubagent
}

func agyPayloadSignature(p agyPayload) string {
	subs := make([]agySubagent, 0, len(p.Subagents))
	for _, s := range p.Subagents {
		// role is a prompt; it does not affect what the observer derives.
		s.Role = ""
		subs = append(subs, s)
	}
	sig := agySignature{
		Version:           p.Version,
		SessionID:         p.SessionID,
		ConversationID:    p.ConversationID,
		ConversationTitle: p.ConversationTitle,
		Model:             p.Model,
		ContextWindow:     p.ContextWindow,
		AgentState:        p.AgentState,
		Pending:           p.ToolConfirmationPending,
		Subagents:         subs,
	}
	raw, _ := json.Marshal(sig)
	return string(raw)
}

// WriteAgyStatusLine implements `projects agy-statusline <run>`: it validates
// the statusLine stdin payload, throttles rewrites to at most one per
// agyStatusLineThrottle when the structured signature is unchanged, and
// atomically replaces $XDG_RUNTIME_DIR/projects-runner/<run>.agy.json (0600).
// It returns whether the file was written.
func WriteAgyStatusLine(runID string, raw []byte, now time.Time) (bool, error) {
	path := AgyStatusLinePath(runID)
	if path == "" {
		return false, fmt.Errorf("invalid run id")
	}
	payload, ok := parseAgyPayload(raw)
	if !ok {
		return false, fmt.Errorf("invalid statusLine payload")
	}
	trimmed := bytes.TrimSpace(raw)

	if fi, err := os.Stat(path); err == nil {
		if now.Sub(fi.ModTime()) < agyStatusLineThrottle {
			if prevRaw, err := os.ReadFile(path); err == nil {
				if prev, ok := parseAgyPayload(prevRaw); ok && agyPayloadSignature(prev) == agyPayloadSignature(payload) {
					return false, nil
				}
			}
		}
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return false, err
	}
	body := append(append([]byte(nil), trimmed...), '\n')
	if _, err := tmp.Write(body); err != nil {
		cleanup()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return false, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return false, err
	}
	return true, nil
}
