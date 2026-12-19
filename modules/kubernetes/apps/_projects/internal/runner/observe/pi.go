package observe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/redact"
	"shamrock.systems/projects/internal/workspace"
)

// PiLayer is the pi transcript observer. It reads pi's documented session
// JSONL (~/.pi/agent/sessions/--<encoded cwd>--/<ts>_<session-id>.jsonl, v3)
// and derives the snapshot's transcript fields from it; the hc layer stays
// underneath as the status fallback.
//
// Prepare pins `--session-id <run id>` at launch so the file is found by name
// for the whole run, including after a runner restart. It also asks for
// `--tui-mode regular` (operator decision, INFRA-4): the non-fullscreen TUI
// gives hc read real scrollback as a fallback. pi writes each message when it
// completes, so the running tool is the first `toolCall` without a matching
// `toolResult`; while hc reports working with no unmatched call, pi is
// thinking or streaming text that is not in the file yet, reported as
// responding since the last entry's timestamp.
//
// Only derived data is kept: prompts, system messages, thinking and tool
// results are never copied into the snapshot. Tool summaries follow the plan
// (bash's first line, read/edit/write's path, MCP's safe keys, otherwise the
// tool name), sensitive commands collapse to `[sensitive command]`, and
// last_text and recent summaries are redacted and capped here as well as by
// the runner and server.
//
// claude-bridge runs are pi runs: the top-level CLI is pi and its transcript
// is authoritative. The bridge's `claude` process and its
// ~/.claude/projects/<cwd> and ~/.claude/sessions/<pid>.json files are
// ignored, so nothing is counted twice.
//
// Tailing reads only appended bytes (`stat` + offset), at most 1 MiB per
// tick, and on first sight of the file (adoption) rebuilds from at most the
// last 256 KiB. Unknown record types are skipped; an unknown header version
// degrades to the hc layer (`source.confidence = "status"`) and Poll never
// returns an error, so a malformed transcript can never fail a run.
type PiLayer struct {
	// SessionID is the pinned pi session id (derived from the run id).
	SessionID string
	// Cwd is the run's working directory, set by Prepare. Poll prefers the
	// terminal's cwd when hc reports it.
	Cwd string
	// AgentDir and SessionDir override pi's agent directory (~/.pi/agent) and
	// the session directory directly; tests use them, production leaves them
	// empty and follows PI_CODING_AGENT_DIR / PI_CODING_AGENT_SESSION_DIR.
	AgentDir   string
	SessionDir string
	// ContextWindow returns a model's context window in tokens (0 if unknown).
	// It defaults to pi's own model catalog; tests inject a fixed value.
	ContextWindow func(provider, model string) int

	resolved   bool
	path       string
	headerDone bool
	degraded   bool
	headerLen  int64

	offset      int64
	skipPartial bool
	discardLine bool
	linebuf     []byte

	provider      string
	model         string
	thinking      string
	lastText      string
	lastEntryAt   time.Time
	contextTokens int64
	counters      model.ActivityCounters
	pending       []*piToolCall
	recent        []model.ActivityRecent
}

const (
	// piAdoptionTail is the most the adapter re-reads when it first sees a
	// session file (a runner restart adopts the run with a fresh observer).
	piAdoptionTail = 256 << 10
	// piMaxReadPerTick caps one Poll's appended-byte read.
	piMaxReadPerTick = 1 << 20
	// piMaxLineBytes bounds a single unterminated line held across ticks.
	piMaxLineBytes = 4 << 20
	// piMaxHeaderBytes bounds the first-line header read.
	piMaxHeaderBytes = 1 << 20
	piRecentMax      = 20
	piSummaryMax     = 160
	piLastTextMax    = 400
	piToolNameMax    = 80
)

// NewPiLayer builds a pi adapter for a run. The run ID is the pinned session
// id, so the same value is available again when the runner adopts the run
// after a restart.
func NewPiLayer(run model.AgentRun) *PiLayer {
	return &PiLayer{SessionID: piSessionID(run.ID)}
}

// piSessionID turns a run id into a valid pi session id: pi accepts
// alphanumerics, '-', '_' and '.', starting and ending alphanumeric.
func piSessionID(runID string) string {
	id := strings.TrimSpace(runID)
	if id != "" && validPiSessionID(id) {
		return id
	}
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	id = strings.Trim(b.String(), "-.")
	if id != "" && validPiSessionID(id) {
		return id
	}
	return ""
}

func validPiSessionID(id string) bool {
	if id == "" {
		return false
	}
	first, last := id[0], id[len(id)-1]
	alnum := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
	}
	if !alnum(first) || !alnum(last) {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !alnum(c) && c != '-' && c != '_' && c != '.' {
			return false
		}
	}
	return true
}

// Prepare pins the session id and selects regular TUI mode. Preparation runs
// before launch; on adoption the layer already has the same session id from
// the run.
func (l *PiLayer) Prepare(run model.AgentRun, ws workspace.Workspace) ([]string, map[string]string) {
	if id := piSessionID(run.ID); id != "" {
		l.SessionID = id
	}
	if ws.Dir != "" {
		l.Cwd = ws.Dir
	}
	if l.SessionID == "" {
		return nil, nil
	}
	return []string{"--session-id", l.SessionID, "--tui-mode", "regular"}, nil
}

// PrepareResume reopens the existing session by exact id on a cold-wake
// relaunch (INFRA-37-J). Unlike --session-id, pi's `--session <id>` fails
// closed if the session file is missing instead of silently creating an
// empty session that lost the conversation.
func (l *PiLayer) PrepareResume(run model.AgentRun, ws workspace.Workspace) ([]string, map[string]string) {
	if id := piSessionID(run.ID); id != "" {
		l.SessionID = id
	}
	if ws.Dir != "" {
		l.Cwd = ws.Dir
	}
	if l.SessionID == "" {
		return nil, nil
	}
	return []string{"--session", l.SessionID, "--tui-mode", "regular"}, nil
}

// Poll tails the session JSONL and folds the transcript fields into snap.
// Missing files, partial lines, malformed JSON and unknown record types are
// ignored; an unsupported header version degrades to the hc layer. It always
// returns nil so observation can never fail a run.
func (l *PiLayer) Poll(_ context.Context, t Terminal, snap *model.RunActivity) error {
	if snap.V == 0 {
		snap.V = model.RunActivityVersion
	}
	if l.SessionID == "" {
		return nil
	}
	if snap.Source.SessionID == "" {
		snap.Source.SessionID = l.SessionID
	}
	if snap.Source.CLI == "" {
		snap.Source.CLI = "pi"
	}
	if l.degraded {
		l.degrade(snap)
		return nil
	}
	cwd := t.Cwd
	if cwd == "" {
		cwd = l.Cwd
	}
	if cwd == "" {
		return nil
	}
	if !l.resolved {
		path, err := l.findSessionFile(cwd)
		if err != nil || path == "" {
			return nil
		}
		l.path = path
		l.resolved = true
	}
	if !l.headerDone {
		switch l.readHeaderAndInit() {
		case piHeaderWait:
			return nil
		case piHeaderDegraded:
			l.degraded = true
			slog.Warn("observe: pi transcript unreadable; activity falls back to hc status",
				"session", l.SessionID, "path", l.path)
			l.degrade(snap)
			return nil
		}
	}
	l.tail()
	l.apply(snap)
	return nil
}

func (l *PiLayer) degrade(snap *model.RunActivity) {
	// Leave the hc layer's state, current and turn in place; only
	// transcript-derived fields are withdrawn.
	snap.Source.Confidence = model.ConfidenceStatus
	snap.Counters = model.ActivityCounters{}
	snap.LastText = ""
	snap.Model = ""
	snap.Thinking = ""
}

// sessionDir derives pi's session directory for cwd the same way pi does:
// --<cwd without leading slash, with / \ : replaced by ->- under the agent
// dir's sessions/, unless a session directory override is set.
func (l *PiLayer) sessionDir(cwd string) string {
	if l.SessionDir != "" {
		return l.SessionDir
	}
	if l.AgentDir != "" {
		return filepath.Join(l.AgentDir, "sessions", piEncodeCwd(cwd))
	}
	if v := os.Getenv("PI_CODING_AGENT_SESSION_DIR"); v != "" {
		return expandHome(v)
	}
	if v := os.Getenv("PI_CODING_AGENT_DIR"); v != "" {
		return filepath.Join(expandHome(v), "sessions", piEncodeCwd(cwd))
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".pi", "agent", "sessions", piEncodeCwd(cwd))
}

// piEncodeCwd mirrors pi's directory encoding for a cwd.
func piEncodeCwd(cwd string) string {
	c := filepath.Clean(cwd)
	c = strings.TrimPrefix(c, string(filepath.Separator))
	c = strings.NewReplacer("/", "-", `\`, "-", ":", "-").Replace(c)
	return "--" + c + "--"
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// findSessionFile looks for <timestamp>_<session-id>.jsonl in the session
// directory. pi gives the file that name at creation, so the lookup is
// deterministic and never reads another run's session.
func (l *PiLayer) findSessionFile(cwd string) (string, error) {
	dir := l.sessionDir(cwd)
	if dir == "" {
		return "", nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	suffix := "_" + l.SessionID + ".jsonl"
	best := ""
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), suffix) {
			continue
		}
		// ReadDir is sorted by name; the ISO timestamp prefix makes the last
		// match the newest.
		best = filepath.Join(dir, e.Name())
	}
	return best, nil
}

type piHeaderStatus int

const (
	piHeaderReady piHeaderStatus = iota
	piHeaderWait
	piHeaderDegraded
)

type piHeader struct {
	Type      string `json:"type"`
	Version   *int   `json:"version"`
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Cwd       string `json:"cwd"`
}

// readHeaderAndInit reads the first line, checks the session header version
// (v1-v3 are known; v3 is current) and positions the tail. A fresh file starts
// right after the header; a file that was already large is adopted from at
// most its last 256 KiB.
func (l *PiLayer) readHeaderAndInit() piHeaderStatus {
	f, err := os.Open(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			l.resolved = false
			l.path = ""
		}
		return piHeaderWait
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return piHeaderWait
	}
	size := fi.Size()
	if size <= 0 {
		return piHeaderWait
	}
	n := size
	if n > piMaxHeaderBytes {
		n = piMaxHeaderBytes
	}
	buf := make([]byte, n)
	r, err := f.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return piHeaderWait
	}
	buf = buf[:r]
	nl := bytes.IndexByte(buf, '\n')
	if nl < 0 {
		if size > piMaxHeaderBytes {
			return piHeaderDegraded
		}
		// pi writes the header and the first entry together; wait for the
		// newline rather than treating a partial line as corruption.
		return piHeaderWait
	}
	line := bytes.TrimSpace(buf[:nl])
	if len(line) == 0 {
		return piHeaderWait
	}
	var h piHeader
	if err := json.Unmarshal(line, &h); err != nil || h.Type != "session" {
		return piHeaderDegraded
	}
	version := 1 // documented default for sessions without the field
	if h.Version != nil {
		version = *h.Version
	}
	if version < 1 || version > 3 {
		return piHeaderDegraded
	}
	if h.ID != "" && h.ID != l.SessionID {
		// A file with our name but another id is not our transcript.
		return piHeaderDegraded
	}
	l.headerLen = int64(nl + 1)
	l.headerDone = true
	if ts := parsePiTime(h.Timestamp); !ts.IsZero() && l.lastEntryAt.IsZero() {
		l.lastEntryAt = ts
	}

	start := l.headerLen
	skip := false
	if size-start > piAdoptionTail {
		start = size - piAdoptionTail
		skip = true
		if start > 0 {
			var b [1]byte
			if _, err := f.ReadAt(b[:], start-1); err == nil && b[0] == '\n' {
				skip = false
			}
		}
	}
	l.offset = start
	l.skipPartial = skip
	return piHeaderReady
}

// tail reads at most 1 MiB of appended bytes and feeds complete lines to the
// parser. Bytes after the last newline stay buffered for the next poll.
func (l *PiLayer) tail() {
	f, err := os.Open(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			l.resolved = false
			l.path = ""
			l.headerDone = false
		}
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return
	}
	size := fi.Size()
	if size < l.offset {
		// Truncated or replaced: restart just after the header.
		l.offset = l.headerLen
		l.linebuf = nil
		l.skipPartial = false
		l.discardLine = false
	}
	if size <= l.offset {
		return
	}
	n := size - l.offset
	if n > piMaxReadPerTick {
		n = piMaxReadPerTick
	}
	buf := make([]byte, n)
	r, err := f.ReadAt(buf, l.offset)
	if r <= 0 {
		return
	}
	l.offset += int64(r)
	l.consume(buf[:r])
}

func (l *PiLayer) consume(data []byte) {
	if l.skipPartial {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			return
		}
		data = data[i+1:]
		l.skipPartial = false
		if len(data) == 0 {
			return
		}
	}
	if l.discardLine {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			return
		}
		data = data[i+1:]
		l.discardLine = false
		if len(data) == 0 {
			return
		}
	}
	l.linebuf = append(l.linebuf, data...)
	for {
		i := bytes.IndexByte(l.linebuf, '\n')
		if i < 0 {
			break
		}
		l.parseLine(l.linebuf[:i])
		l.linebuf = append(l.linebuf[:0], l.linebuf[i+1:]...)
		if len(l.linebuf) == 0 {
			l.linebuf = nil
			break
		}
	}
	if len(l.linebuf) > piMaxLineBytes {
		// A pathological unbroken line: drop it rather than retain unbounded
		// memory, and skip to its newline.
		l.linebuf = nil
		l.discardLine = true
	}
}

// ── transcript schema and parsing ──────────────────────────────────────────

// piEntry decodes only the fields the observer derives from. Prompts,
// summaries, thinking, tool content and other free text are deliberately not
// part of the struct, so they are never copied into the adapter's state.
type piEntry struct {
	Type          string     `json:"type"`
	Timestamp     string     `json:"timestamp"`
	Provider      string     `json:"provider"`
	ModelID       string     `json:"modelId"`
	ThinkingLevel string     `json:"thinkingLevel"`
	Usage         *piUsage   `json:"usage"`
	TokensBefore  int64      `json:"tokensBefore"`
	Message       *piMessage `json:"message"`
}

type piMessage struct {
	Role          string          `json:"role"`
	Content       json.RawMessage `json:"content"`
	ToolCallID    string          `json:"toolCallId"`
	ToolName      string          `json:"toolName"`
	IsError       bool            `json:"isError"`
	DurationMS    int64           `json:"durationMs"`
	Usage         *piUsage        `json:"usage"`
	StopReason    string          `json:"stopReason"`
	ErrorMessage  string          `json:"errorMessage"`
	Model         string          `json:"model"`
	Provider      string          `json:"provider"`
	ThinkingLevel string          `json:"thinkingLevel"`
	Timestamp     int64           `json:"timestamp"`
}

type piUsage struct {
	Input       int64   `json:"input"`
	Output      int64   `json:"output"`
	CacheRead   int64   `json:"cacheRead"`
	CacheWrite  int64   `json:"cacheWrite"`
	TotalTokens int64   `json:"totalTokens"`
	Cost        *piCost `json:"cost"`
}

type piCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	Total      float64 `json:"total"`
}

type piBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type piToolCall struct {
	ID        string
	Name      string
	Summary   string
	StartedAt time.Time
}

var sensitiveCommandRE = regexp.MustCompile(`(?i)(\bsops\s+-d\b|secrets-show|\bcat\s+/run/secrets\b|\bbao\s+(read|kv\s+get)\b|\bprintenv\b|(^|[;&|]\s*)env(\s|$))`)

func parsePiTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func entryTime(e *piEntry) time.Time {
	if t := parsePiTime(e.Timestamp); !t.IsZero() {
		return t
	}
	if e.Message != nil && e.Message.Timestamp > 0 {
		return time.UnixMilli(e.Message.Timestamp).UTC()
	}
	return time.Time{}
}

func (l *PiLayer) parseLine(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var e piEntry
	if err := json.Unmarshal(line, &e); err != nil {
		// Tolerant parser: a malformed or unknown-format line must not stop
		// the tail or fail the run.
		return
	}
	ts := entryTime(&e)
	if !ts.IsZero() {
		l.lastEntryAt = ts
	}
	switch e.Type {
	case "session":
		// Header; consumed before tailing starts.
	case "model_change":
		if e.Provider != "" {
			l.provider = e.Provider
		}
		if e.ModelID != "" {
			l.model = e.ModelID
		}
	case "thinking_level_change":
		if e.ThinkingLevel != "" {
			l.thinking = e.ThinkingLevel
		}
	case "usage":
		l.addUsage(e.Usage)
	case "compaction":
		l.addUsage(e.Usage)
		// After compaction the previous assistant's usage no longer reflects
		// the context; pi itself reports unknown until the next response.
		l.contextTokens = 0
		summary := "compacted context"
		if e.TokensBefore > 0 {
			summary = fmt.Sprintf("compacted context (%d tokens)", e.TokensBefore)
		}
		l.addRecent(model.ActivityRecent{At: ts, Kind: model.RecentCompaction, Summary: truncateRunes(redact.Redact(summary), piSummaryMax), OK: true})
	case "branch_summary":
		l.addUsage(e.Usage)
	case "message":
		l.parseMessage(&e, ts)
	default:
		// Custom, label, context_edit, session_info and any future record
		// types are ignored; the timestamp above still keeps last-entry
		// freshness honest.
	}
}

func (l *PiLayer) parseMessage(e *piEntry, ts time.Time) {
	m := e.Message
	if m == nil {
		return
	}
	if ts.IsZero() && m.Timestamp > 0 {
		ts = time.UnixMilli(m.Timestamp).UTC()
		if l.lastEntryAt.IsZero() || ts.After(l.lastEntryAt) {
			l.lastEntryAt = ts
		}
	}
	switch m.Role {
	case "assistant":
		l.expirePending()
		l.parseAssistant(m, ts)
	case "toolResult":
		l.parseToolResult(m, ts)
	case "user":
		// A user message (a steer, a nudge, the next prompt) after an
		// aborted turn: nothing still pending will get its result.
		l.expirePending()
	default:
		// System, custom and other roles carry prompts or extension
		// context and are never read into the snapshot.
	}
}

func (l *PiLayer) parseAssistant(m *piMessage, ts time.Time) {
	l.counters.AssistantMessages++
	if m.Provider != "" {
		l.provider = m.Provider
	}
	if m.Model != "" {
		l.model = m.Model
	}
	if m.ThinkingLevel != "" {
		l.thinking = m.ThinkingLevel
	}
	if m.Usage != nil {
		l.addUsage(m.Usage)
		if m.StopReason != "aborted" && m.StopReason != "error" {
			if n := piContextTokens(m.Usage); n > 0 {
				l.contextTokens = n
			}
		}
	}

	var lastText string
	hasText := false
	for _, b := range decodePiBlocks(m.Content) {
		switch b.Type {
		case "text":
			if b.Text != "" {
				lastText = b.Text
				hasText = true
			}
		case "thinking":
			// Thinking is never read into the snapshot.
		case "toolCall":
			name := displayToolName(b.Name)
			summary := piToolSummary(name, decodePiArgs(b.Arguments))
			l.counters.ToolCalls++
			l.pending = append(l.pending, &piToolCall{ID: b.ID, Name: name, Summary: summary, StartedAt: ts})
		}
	}
	if hasText {
		l.lastText = lastText
		l.addRecent(model.ActivityRecent{At: ts, Kind: model.RecentText, Summary: derivedExcerpt(lastText), OK: true})
	}
	if m.StopReason == "error" || m.ErrorMessage != "" {
		summary := "assistant error"
		if line := firstLine(m.ErrorMessage); line != "" {
			summary = line
		}
		l.addRecent(model.ActivityRecent{At: ts, Kind: model.RecentError, Summary: truncateRunes(redact.Redact(summary), piSummaryMax), OK: false})
	}
}

func (l *PiLayer) parseToolResult(m *piMessage, ts time.Time) {
	if m.IsError {
		l.counters.ToolErrors++
	}
	name := displayToolName(m.ToolName)
	summary := ""
	if call := l.resolvePending(m.ToolCallID); call != nil {
		if name == "" {
			name = call.Name
		}
		summary = call.Summary
	}
	if name == "" {
		name = "tool"
	}
	kind := model.RecentTool
	if m.IsError {
		kind = model.RecentError
	}
	l.addRecent(model.ActivityRecent{At: ts, Kind: kind, Tool: name, Summary: summary, OK: !m.IsError, MS: m.DurationMS})
	// Tool results can carry nested model usage; pi includes it in totals.
	l.addUsage(m.Usage)
}

func (l *PiLayer) resolvePending(id string) *piToolCall {
	if id == "" {
		return nil
	}
	for i, p := range l.pending {
		if p != nil && p.ID == id {
			l.pending = append(l.pending[:i], l.pending[i+1:]...)
			return p
		}
	}
	return nil
}

// expirePending drops tool calls still waiting for a result. pi writes every
// result of an assistant message before the next assistant or user message,
// so a call still pending then lost its result (an aborted turn, a crash
// mid-tool); left in place it would show as the current tool forever.
func (l *PiLayer) expirePending() {
	l.pending = l.pending[:0]
}

func (l *PiLayer) currentPending() *piToolCall {
	for _, p := range l.pending {
		if p != nil {
			return p
		}
	}
	return nil
}

func decodePiBlocks(raw json.RawMessage) []piBlock {
	if len(raw) == 0 {
		return nil
	}
	var blocks []piBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}
	return blocks
}

// decodePiArgs keeps each argument as raw JSON and callers decode only the
// few safe keys a summary needs, so write content, edit bodies and MCP
// prompts/body_md are never materialized as strings.
func decodePiArgs(raw json.RawMessage) map[string]json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

func (l *PiLayer) addUsage(u *piUsage) {
	if u == nil {
		return
	}
	l.counters.InputTokens += u.Input
	l.counters.OutputTokens += u.Output
	l.counters.CacheReadTokens += u.CacheRead
	// ActivityCounters v1 has no cache-write counter; cacheWrite still counts
	// in the context token total below.
	l.counters.CostUSD += u.costTotal()
}

func (u *piUsage) costTotal() float64 {
	if u.Cost != nil {
		if u.Cost.Total != 0 {
			return u.Cost.Total
		}
		return u.Cost.Input + u.Cost.Output + u.Cost.CacheRead + u.Cost.CacheWrite
	}
	return 0
}

// piContextTokens mirrors pi's calculateContextTokens: native totalTokens,
// otherwise the sum of the usage components.
func piContextTokens(u *piUsage) int64 {
	if u.TotalTokens > 0 {
		return u.TotalTokens
	}
	return u.Input + u.Output + u.CacheRead + u.CacheWrite
}

// ── derived summaries ──────────────────────────────────────────────────────

func displayToolName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	name = redact.Redact(name)
	return truncateRunes(name, piToolNameMax)
}

// piToolSummary derives a short, non-sensitive summary of a tool call's
// arguments; it never copies free-text arguments (content, body, prompts,
// file contents) into the snapshot.
func piToolSummary(name string, args map[string]json.RawMessage) string {
	var s string
	switch name {
	case "bash":
		cmd := stringArg(args, "command")
		if sensitiveCommandRE.MatchString(cmd) {
			s = "[sensitive command]"
		} else {
			s = firstLine(cmd)
		}
	case "read", "edit", "write":
		s = stringArg(args, "path")
	default:
		if strings.HasPrefix(name, "mcp__") {
			var parts []string
			for _, k := range []string{"key", "target_id", "outcome"} {
				if v := scalarArg(args, k); v != "" {
					// "key: value", not "key=value": the redactor treats a
					// KEY=value assignment as a secret and would scrub the
					// ticket key.
					parts = append(parts, k+": "+v)
				}
			}
			s = strings.Join(parts, " ")
		}
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = redact.Redact(s)
	return truncateRunes(s, piSummaryMax)
}

func derivedExcerpt(text string) string {
	s := strings.TrimSpace(firstLine(text))
	if s == "" {
		return ""
	}
	return truncateRunes(redact.Redact(s), piSummaryMax)
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func stringArg(args map[string]json.RawMessage, key string) string {
	if args == nil {
		return ""
	}
	raw, ok := args[key]
	if !ok || len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

func scalarArg(args map[string]json.RawMessage, key string) string {
	if args == nil {
		return ""
	}
	raw, ok := args[key]
	if !ok || len(raw) == 0 {
		return ""
	}
	var s string
	switch raw[0] {
	case '"':
		if err := json.Unmarshal(raw, &s); err != nil {
			return ""
		}
	case 't', 'f':
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return ""
		}
		s = fmt.Sprintf("%t", b)
	default:
		var n float64
		if err := json.Unmarshal(raw, &n); err != nil {
			return ""
		}
		if n == math.Trunc(n) {
			s = fmt.Sprintf("%d", int64(n))
		} else {
			s = fmt.Sprintf("%g", n)
		}
	}
	s = strings.TrimSpace(s)
	s = redact.Redact(s)
	return truncateRunes(s, 64)
}

func (l *PiLayer) addRecent(r model.ActivityRecent) {
	if r.At.IsZero() {
		if l.lastEntryAt.IsZero() {
			return
		}
		r.At = l.lastEntryAt
	}
	l.recent = append(l.recent, r)
	if len(l.recent) > piRecentMax {
		l.recent = append([]model.ActivityRecent(nil), l.recent[len(l.recent)-piRecentMax:]...)
	}
}

// ── snapshot application ───────────────────────────────────────────────────

func (l *PiLayer) apply(snap *model.RunActivity) {
	snap.Source.CLI = "pi"
	snap.Source.SessionID = l.SessionID
	snap.Source.Confidence = model.ConfidenceTranscript
	if l.model != "" {
		snap.Model = l.model
	}
	if l.thinking != "" {
		snap.Thinking = l.thinking
	}
	c := l.counters
	c.ContextPct = l.contextPct()
	c.ContextTokens = l.contextTokens
	snap.Counters = c
	if l.lastText != "" {
		snap.LastText = truncateRunes(redact.Redact(l.lastText), piLastTextMax)
	} else {
		snap.LastText = ""
	}
	l.applyRecent(snap)
	l.applyCurrent(snap)
}

func (l *PiLayer) contextPct() float64 {
	if l.contextTokens <= 0 || l.model == "" {
		return 0
	}
	lookup := l.ContextWindow
	if lookup == nil {
		lookup = piContextWindow
	}
	window := lookup(l.provider, l.model)
	if window <= 0 {
		return 0
	}
	return math.Round(1000*float64(l.contextTokens)/float64(window)) / 10
}

func (l *PiLayer) applyRecent(snap *model.RunActivity) {
	if len(l.recent) == 0 && len(snap.Recent) == 0 {
		return
	}
	merged := make([]model.ActivityRecent, 0, len(l.recent)+len(snap.Recent))
	merged = append(merged, l.recent...)
	// Preserve nudge/steer rows other layers (the watchdog) may have added.
	for _, r := range snap.Recent {
		if r.Kind == model.RecentNudge || r.Kind == model.RecentSteer {
			merged = append(merged, r)
		}
	}
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].At.Before(merged[j].At) })
	if len(merged) > piRecentMax {
		merged = merged[len(merged)-piRecentMax:]
	}
	snap.Recent = merged
}

func (l *PiLayer) applyCurrent(snap *model.RunActivity) {
	// Only the working state is transcript-driven; blocked, idle, done and
	// exited keep the hc layer's answer. An unset state means the adapter is
	// being polled on its own (tests), where transcript truth is still right.
	if snap.State != "" && snap.State != model.ActivityWorking {
		return
	}
	if call := l.currentPending(); call != nil {
		cur := model.ActivityCurrent{Kind: model.CurrentTool, Tool: call.Name, Summary: call.Summary}
		if !call.StartedAt.IsZero() {
			ts := call.StartedAt
			cur.StartedAt = &ts
		}
		snap.Current = cur
		return
	}
	// No unmatched toolCall: pi is thinking or streaming text that has not
	// been written yet. The last entry's timestamp says since when.
	cur := model.ActivityCurrent{Kind: model.CurrentResponding}
	if !l.lastEntryAt.IsZero() {
		ts := l.lastEntryAt
		cur.StartedAt = &ts
	}
	snap.Current = cur
}
