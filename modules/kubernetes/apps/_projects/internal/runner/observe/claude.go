package observe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/redact"
	"shamrock.systems/projects/internal/workspace"
)

// ClaudeLayer is the Claude Code transcript observer. It follows the session
// JSONL Claude Code writes under ~/.claude/projects/<encoded cwd>/<session
// uuid>.jsonl, plus the sibling subagent metadata and the live process file
// ~/.claude/sessions/<pid>.json; the hc/OSC 7501 layer stays underneath as the
// status fallback.
//
// Prepare pins `--session-id <uuid>` at launch (operator decision, INFRA-4)
// so the transcript is found deterministically, including after a runner
// restart: the UUID is derived from the run id, so reverting to the same run
// gives the same file name. Claude Code 2.1.329 writes one JSONL line per
// content block (an assistant message with thinking + two tool_use blocks is
// three lines sharing message.id and usage), has no header line, and stamps
// each assistant/user record with its own version ("2.1.329"). Lines are only
// read for their structural fields: prompts, thinking, tool inputs (except the
// few safe keys a derived summary needs) and tool results are never copied
// into the snapshot.
//
// The transcript schema is undocumented and changes weekly. The parser is
// tolerant: unknown record and block types are skipped, malformed or partial
// lines are ignored, and an unknown record version (anything outside 2.1.x, or
// a missing version on an assistant/user record) degrades to the hc layer
// (source.confidence = "status") without ever failing Poll. Tailing reads only
// appended bytes (stat + offset), at most 1 MiB per tick, and adoption after a
// restart rebuilds from at most the last 256 KiB, line-aligned.
//
// Subagents are read from <project dir>/<session uuid>/subagents/*.meta.json
// ({agentType, description, model, toolUseId, spawnDepth, finished}), one
// ActivityChild each; `finished: false` is a running child. Background
// commands, monitors and MCP tasks reported over OSC 7501 are already turned
// into children by HCLayer, which runs before this layer. The live process
// file `<pid>.json` (status busy|idle|waiting, statusUpdatedAt) supplies the
// run's working/idle state while the transcript is between turns.
type ClaudeLayer struct {
	// SessionID is the pinned Claude Code session UUID, derived from the run
	// id. Prepare sets it before launch; adoption derives it again from the
	// run.
	SessionID string
	// Cwd is the run's working directory, set by Prepare. Poll prefers the
	// terminal's cwd when hc reports it.
	Cwd string
	// ClaudeDir overrides ~/.claude (and CLAUDE_CONFIG_DIR). ProjectsDir and
	// SessionsDir override <ClaudeDir>/projects and <ClaudeDir>/sessions
	// directly; tests use them.
	ClaudeDir   string
	ProjectsDir string
	SessionsDir string
	// ContextWindow returns a model's context window in tokens (0 if
	// unknown). Claude Code's transcript does not record the window, so the
	// default reports unknown and ContextPct stays 0 unless tests inject one.
	ContextWindow func(model string) int

	degraded bool
	ready    bool
	version  string

	opened      bool
	offset      int64
	skipPartial bool
	discardLine bool
	linebuf     []byte

	model              string
	thinking           string
	lastText           string
	lastEntryAt        time.Time
	lastAssistantMsgID string
	contextTokens      int64
	counters           model.ActivityCounters
	pending            []*claudeToolCall
	recent             []model.ActivityRecent
	sessionState       model.ActivityState
}

const (
	// claudeAdoptionTail is the most the adapter re-reads when it first sees a
	// transcript (a runner restart adopts the run with a fresh observer).
	claudeAdoptionTail = 256 << 10
	// claudeMaxReadPerTick caps one Poll's appended-byte read.
	claudeMaxReadPerTick = 1 << 20
	// claudeMaxLineBytes bounds a single unterminated line held across ticks.
	claudeMaxLineBytes = 4 << 20
	claudeRecentMax    = 20
	claudeSummaryMax   = 160
	claudeLastTextMax  = 400
	claudeToolNameMax  = 80
)

// NewClaudeLayer builds a Claude Code adapter for a run. The run ID yields a
// deterministic session UUID, so the same name is available again when the
// runner adopts the run after a restart.
func NewClaudeLayer(run model.AgentRun) *ClaudeLayer {
	return &ClaudeLayer{SessionID: claudeSessionID(run.ID)}
}

// claudeSessionID derives the --session-id UUID for a run. A run id that is
// already a UUID is used as is; otherwise it is hashed into a deterministic
// RFC 4122 version-4-shaped UUID, which is what Claude Code requires for
// --session-id.
func claudeSessionID(runID string) string {
	id := strings.TrimSpace(runID)
	if id == "" {
		return ""
	}
	if validUUID(id) {
		return strings.ToLower(id)
	}
	sum := sha256.Sum256([]byte("shamrock-projects:claude-session:" + id))
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

// claudeEncodeCwd mirrors Claude Code's project directory name for a cwd: every
// character outside [A-Za-z0-9] becomes '-'. /home/shamrock/work/.projects/
// infrastructure/wt/INFRA-26 becomes -home-shamrock-work--projects-
// infrastructure-wt-INFRA-26.
func claudeEncodeCwd(cwd string) string {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(cwd))
	for _, r := range cwd {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// Prepare pins the session id before launch. On adoption the layer already
// has the same session id from the run.
func (l *ClaudeLayer) Prepare(run model.AgentRun, ws workspace.Workspace) ([]string, map[string]string) {
	if id := claudeSessionID(run.ID); id != "" {
		l.SessionID = id
	}
	if ws.Dir != "" {
		l.Cwd = ws.Dir
	}
	if l.SessionID == "" {
		return nil, nil
	}
	return []string{"--session-id", l.SessionID}, nil
}

// Poll folds the Claude session files into snap. Missing files, partial
// lines, malformed JSON and unknown records are ignored; an unsupported
// transcript version degrades to the hc layer. It always returns nil so
// observation can never fail a run.
func (l *ClaudeLayer) Poll(_ context.Context, t Terminal, snap *model.RunActivity) error {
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
		snap.Source.CLI = "claude"
	}

	// The live process file is independent of the transcript version: it
	// supplies busy/idle and the running Claude Code version even when the
	// transcript format is unknown.
	l.applySessionState(l.readSession(t), snap)

	if l.degraded {
		l.degrade(snap)
		return nil
	}

	cwd := t.Cwd
	if cwd == "" {
		cwd = l.Cwd
	}
	path := ""
	if cwd != "" {
		path = l.transcriptPath(cwd)
	}
	if path != "" {
		l.tail(path)
	}
	if l.degraded {
		l.degrade(snap)
		return nil
	}

	var kids []model.ActivityChild
	if path != "" {
		kids = l.scanSubagents(path)
	}
	if len(kids) > 0 || hasSubagentChild(snap.Children) {
		applyClaudeChildren(snap, kids)
	}
	if !l.ready {
		return nil
	}
	l.apply(snap, countRunningChildren(kids))
	return nil
}

func (l *ClaudeLayer) claudeDir() string {
	if l.ClaudeDir != "" {
		return expandHome(l.ClaudeDir)
	}
	if v := os.Getenv("CLAUDE_CONFIG_DIR"); v != "" {
		return expandHome(v)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".claude")
}

func (l *ClaudeLayer) projectsDir() string {
	if l.ProjectsDir != "" {
		return l.ProjectsDir
	}
	if dir := l.claudeDir(); dir != "" {
		return filepath.Join(dir, "projects")
	}
	return ""
}

func (l *ClaudeLayer) sessionsDir() string {
	if l.SessionsDir != "" {
		return l.SessionsDir
	}
	if dir := l.claudeDir(); dir != "" {
		return filepath.Join(dir, "sessions")
	}
	return ""
}

// transcriptPath is deterministic: ~/.claude/projects/<encoded cwd>/<uuid>.jsonl.
func (l *ClaudeLayer) transcriptPath(cwd string) string {
	if strings.ContainsAny(l.SessionID, `/\`) || l.SessionID == "." || l.SessionID == ".." {
		return ""
	}
	dir := l.projectsDir()
	enc := claudeEncodeCwd(cwd)
	if dir == "" || enc == "" {
		return ""
	}
	return filepath.Join(dir, enc, l.SessionID+".jsonl")
}

// ── live process file ──────────────────────────────────────────────────────

type claudeLiveSession struct {
	SessionID       string `json:"sessionId"`
	Status          string `json:"status"`
	StatusUpdatedAt int64  `json:"statusUpdatedAt"`
	Version         string `json:"version"`
}

// readSession finds this run's live process file. hc's foreground pid names it
// directly (<pid>.json); if that is missing or another session's file, the
// sessions directory is scanned for one whose sessionId matches.
func (l *ClaudeLayer) readSession(t Terminal) claudeLiveSession {
	dir := l.sessionsDir()
	if dir == "" {
		return claudeLiveSession{}
	}
	if t.Foreground != nil && t.Foreground.PID > 0 {
		s, ok := readClaudeSessionFile(filepath.Join(dir, strconv.Itoa(t.Foreground.PID)+".json"))
		if ok && (s.SessionID == "" || s.SessionID == l.SessionID) {
			if s.SessionID == "" {
				s.SessionID = l.SessionID
			}
			return s
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return claudeLiveSession{}
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		s, ok := readClaudeSessionFile(filepath.Join(dir, e.Name()))
		if ok && s.SessionID == l.SessionID {
			return s
		}
	}
	return claudeLiveSession{}
}

func readClaudeSessionFile(path string) (claudeLiveSession, bool) {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return claudeLiveSession{}, false
	}
	var s claudeLiveSession
	if err := json.Unmarshal(raw, &s); err != nil {
		return claudeLiveSession{}, false
	}
	s.SessionID = strings.TrimSpace(s.SessionID)
	s.Status = strings.TrimSpace(s.Status)
	s.Version = strings.TrimSpace(s.Version)
	return s, true
}

// claudeSessionActivity maps Claude Code's live process status to an activity
// state. 2.1.329 writes busy, idle and waiting (waiting is an interactive
// session sitting at the prompt, which hc also reports as idle); unknown
// values return "" so hc's 7501 state stands.
func claudeSessionActivity(status string) model.ActivityState {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "busy", "working", "running", "thinking", "compacting":
		return model.ActivityWorking
	case "idle", "waiting", "ready":
		return model.ActivityIdle
	}
	return ""
}

func (l *ClaudeLayer) applySessionState(sess claudeLiveSession, snap *model.RunActivity) {
	if sess.Version != "" && l.version == "" && snap.Source.Version == "" {
		snap.Source.Version = truncateRunes(redact.Redact(sess.Version), 40)
	}
	st := claudeSessionActivity(sess.Status)
	if st == "" {
		// No usable live status: forget the last one so a later session file
		// is treated as a fresh observation.
		l.sessionState = ""
		return
	}
	switch snap.State {
	case "", model.ActivityWorking, model.ActivityIdle:
	default:
		// Blocked, done, error and exited are hc's to report; remember the
		// session's own state so unblocking doesn't look like a transition.
		l.sessionState = st
		return
	}
	var updated time.Time
	if sess.StatusUpdatedAt > 0 {
		updated = time.UnixMilli(sess.StatusUpdatedAt).UTC()
	}
	prev := l.sessionState
	l.sessionState = st
	if st == snap.State {
		// Same state as hc reported: keep hc's state_since, unless this is
		// the session's own transition (hc may have caught up on the same
		// poll with a less precise timestamp) or it is unset.
		if !updated.IsZero() && (prev != st || snap.StateSince == nil) {
			ts := updated
			snap.StateSince = &ts
		}
		return
	}
	snap.State = st
	if !updated.IsZero() {
		ts := updated
		snap.StateSince = &ts
	}
	if st == model.ActivityIdle {
		snap.Current = model.ActivityCurrent{Kind: model.CurrentIdle}
		return
	}
	if snap.Current.Kind == "" || snap.Current.Kind == model.CurrentIdle {
		cur := model.ActivityCurrent{Kind: model.CurrentResponding}
		if !updated.IsZero() {
			ts := updated
			cur.StartedAt = &ts
		}
		snap.Current = cur
	}
}

// ── subagents ──────────────────────────────────────────────────────────────

type claudeSubagentMeta struct {
	AgentType   string `json:"agentType"`
	Description string `json:"description"`
	Model       string `json:"model"`
	ToolUseID   string `json:"toolUseId"`
	SpawnDepth  int    `json:"spawnDepth"`
	Finished    bool   `json:"finished"`
}

// scanSubagents reads <session dir>/subagents/agent-*.meta.json. A running
// child is one whose meta still says finished: false; malformed or partial
// metadata files are skipped.
func (l *ClaudeLayer) scanSubagents(transcriptPath string) []model.ActivityChild {
	dir := strings.TrimSuffix(transcriptPath, ".jsonl") + string(filepath.Separator) + "subagents"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]model.ActivityChild, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".meta.json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || len(raw) == 0 {
			continue
		}
		var m claudeSubagentMeta
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		id := strings.TrimSuffix(name, ".meta.json")
		if id == "" {
			continue
		}
		childName := strings.TrimSpace(m.Description)
		if childName == "" {
			childName = strings.TrimSpace(m.AgentType)
		}
		if childName == "" {
			childName = id
		}
		childName = truncateRunes(redact.Redact(childName), claudeSummaryMax)
		agent := truncateRunes(redact.Redact(strings.TrimSpace(m.AgentType)), claudeToolNameMax)
		state := "running"
		if m.Finished {
			state = "finished"
		}
		out = append(out, model.ActivityChild{
			Kind:  model.ChildSubagent,
			ID:    id,
			Name:  childName,
			Agent: agent,
			State: state,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func hasSubagentChild(children []model.ActivityChild) bool {
	for _, c := range children {
		if c.Kind == model.ChildSubagent {
			return true
		}
	}
	return false
}

func countRunningChildren(children []model.ActivityChild) int {
	n := 0
	for _, c := range children {
		if c.Kind == model.ChildSubagent && childActive(c.State) {
			n++
		}
	}
	return n
}

// applyClaudeChildren replaces this adapter's subagent rows while keeping the
// hc terminals and 7501 record children the shared layer produced.
func applyClaudeChildren(snap *model.RunActivity, kids []model.ActivityChild) {
	merged := make([]model.ActivityChild, 0, len(snap.Children)+len(kids))
	for _, c := range snap.Children {
		if c.Kind == model.ChildSubagent {
			continue
		}
		merged = append(merged, c)
	}
	merged = append(merged, kids...)
	sort.SliceStable(merged, func(i, j int) bool {
		if merged[i].ID != merged[j].ID {
			return merged[i].ID < merged[j].ID
		}
		if merged[i].Kind != merged[j].Kind {
			return merged[i].Kind < merged[j].Kind
		}
		return merged[i].Name < merged[j].Name
	})
	snap.Children = merged
}

// ── transcript tailing ─────────────────────────────────────────────────────

// tail reads at most 1 MiB of appended bytes and feeds complete lines to the
// parser. Bytes after the last newline stay buffered for the next poll. The
// first time the file is seen, a file already larger than 256 KiB is adopted
// from its tail, line-aligned.
func (l *ClaudeLayer) tail(path string) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			l.opened = false
			l.offset = 0
			l.linebuf = nil
			l.skipPartial = false
			l.discardLine = false
		}
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return
	}
	size := fi.Size()
	if !l.opened {
		l.opened = true
		l.offset = 0
		l.skipPartial = false
		l.discardLine = false
		l.linebuf = nil
		if size > claudeAdoptionTail {
			start := size - claudeAdoptionTail
			skip := true
			if start > 0 {
				var b [1]byte
				if _, err := f.ReadAt(b[:], start-1); err == nil && b[0] == '\n' {
					skip = false
				}
			}
			l.offset = start
			l.skipPartial = skip
		}
	}
	if size < l.offset {
		// Truncated or replaced: restart from the beginning.
		l.offset = 0
		l.linebuf = nil
		l.skipPartial = false
		l.discardLine = false
	}
	if size <= l.offset {
		return
	}
	n := size - l.offset
	if n > claudeMaxReadPerTick {
		n = claudeMaxReadPerTick
	}
	buf := make([]byte, n)
	r, err := f.ReadAt(buf, l.offset)
	if r <= 0 {
		return
	}
	l.offset += int64(r)
	l.consume(buf[:r])
}

func (l *ClaudeLayer) consume(data []byte) {
	if l.degraded {
		return
	}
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
		if l.degraded {
			return
		}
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
	if len(l.linebuf) > claudeMaxLineBytes {
		// A pathological unbroken line: drop it rather than retain unbounded
		// memory, and skip to its newline.
		l.linebuf = nil
		l.discardLine = true
	}
}

// ── transcript schema and parsing ──────────────────────────────────────────

// claudeEntry decodes only the fields the observer derives from. Prompts,
// thinking, tool inputs, attachment/system content and tool results are
// deliberately not part of the struct, so they are never copied into the
// adapter's state.
type claudeEntry struct {
	Type         string         `json:"type"`
	UUID         string         `json:"uuid"`
	SessionID    string         `json:"sessionId"`
	Version      string         `json:"version"`
	Effort       string         `json:"effort"`
	Message      *claudeMessage `json:"message"`
	TotalCostUSD *float64       `json:"totalCostUSD"`
}

type claudeMessage struct {
	ID      string          `json:"id"`
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
	Usage   *claudeUsage    `json:"usage"`
}

type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
}

type claudeToolCall struct {
	ID        string
	Name      string
	Summary   string
	StartedAt time.Time
}

// claudeVersionSupported accepts the transcript schema this adapter was built
// against: Claude Code 2.1.x (2.1.329 is current). Anything else — a future
// major/minor, a garbage string or a missing version on an assistant/user
// record — degrades to the hc layer.
func claudeVersionSupported(v string) bool {
	parts := strings.SplitN(strings.TrimSpace(v), ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return major == 2 && minor == 1
}

func (l *ClaudeLayer) acceptVersion(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || !claudeVersionSupported(v) {
		l.version = v
		return false
	}
	if l.version == "" {
		l.version = v
	}
	l.ready = true
	return true
}

func (l *ClaudeLayer) parseLine(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || l.degraded {
		return
	}
	// Decode only the type and timestamp first: metadata records (attachment
	// prompt snapshots, api-request blobs, queue operations, ...) carry large
	// content we never want to materialize even transiently.
	var head struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
	}
	if err := json.Unmarshal(line, &head); err != nil {
		// Tolerant parser: a malformed or unknown-format line must not stop
		// the tail or fail the run.
		return
	}
	ts := parsePiTime(head.Timestamp)
	if !ts.IsZero() {
		l.lastEntryAt = ts
	}
	switch head.Type {
	case "assistant", "user", "cost-state":
	default:
		// mode, permission-mode, attachment, queue-operation, last-prompt,
		// tools-used, session-owner, atis-latch, api-request, system, ai-title,
		// data-flow-records and any future record type are ignored; their
		// timestamp above still keeps last-entry freshness honest.
		return
	}
	var e claudeEntry
	if err := json.Unmarshal(line, &e); err != nil {
		return
	}
	if e.SessionID != "" && l.SessionID != "" && e.SessionID != l.SessionID {
		// A file with our name but another session id is not our transcript.
		l.degraded = true
		return
	}
	switch e.Type {
	case "assistant":
		if !l.acceptVersion(e.Version) {
			l.degraded = true
			return
		}
		l.parseAssistant(&e, ts)
	case "user":
		if !l.acceptVersion(e.Version) {
			l.degraded = true
			return
		}
		l.parseUser(&e, ts)
	case "cost-state":
		// A running snapshot of the session's cost: the newest one wins.
		if e.TotalCostUSD != nil && *e.TotalCostUSD >= 0 {
			l.counters.CostUSD = *e.TotalCostUSD
		}
	}
}

func (l *ClaudeLayer) parseAssistant(e *claudeEntry, ts time.Time) {
	m := e.Message
	if m == nil {
		return
	}
	// 2.1.329 writes one line per content block and repeats message.id and
	// usage on every line of the same message; count each message once.
	msgID := strings.TrimSpace(m.ID)
	if msgID == "" {
		msgID = strings.TrimSpace(e.UUID)
	}
	if msgID == "" || msgID != l.lastAssistantMsgID {
		l.lastAssistantMsgID = msgID
		l.counters.AssistantMessages++
		l.addUsage(m.Usage)
	}
	if model := strings.TrimSpace(m.Model); model != "" {
		l.model = truncateRunes(redact.Redact(model), claudeToolNameMax)
	}
	if effort := strings.TrimSpace(e.Effort); effort != "" {
		l.thinking = truncateRunes(redact.Redact(effort), 32)
	}
	for _, b := range decodeClaudeBlocks(m.Content) {
		switch b.Type {
		case "text":
			if b.Text != "" {
				l.lastText = b.Text
				l.addRecent(model.ActivityRecent{At: ts, Kind: model.RecentText, Summary: derivedExcerpt(b.Text), OK: true})
			}
		case "thinking":
			// Thinking is never read into the snapshot.
		case "tool_use":
			name := displayToolName(b.Name)
			summary := claudeToolSummary(name, decodePiArgs(b.Input))
			l.counters.ToolCalls++
			l.pending = append(l.pending, &claudeToolCall{ID: b.ID, Name: name, Summary: summary, StartedAt: ts})
		}
	}
}

func (l *ClaudeLayer) parseUser(e *claudeEntry, ts time.Time) {
	m := e.Message
	if m == nil {
		return
	}
	// A string content is a user prompt; decodeClaudeBlocks ignores it.
	for _, b := range decodeClaudeBlocks(m.Content) {
		if b.Type != "tool_result" {
			continue
		}
		if b.IsError {
			l.counters.ToolErrors++
		}
		name := ""
		summary := ""
		if call := l.resolvePending(b.ToolUseID); call != nil {
			name = call.Name
			summary = call.Summary
		}
		if name == "" {
			name = "tool"
		}
		kind := model.RecentTool
		if b.IsError {
			kind = model.RecentError
		}
		l.addRecent(model.ActivityRecent{At: ts, Kind: kind, Tool: name, Summary: summary, OK: !b.IsError})
	}
}

// decodeClaudeBlocks decodes a content array. A string content (a user prompt,
// or a plain tool_result body) is not a block array and is never inspected.
func decodeClaudeBlocks(raw json.RawMessage) []claudeBlock {
	if len(raw) == 0 {
		return nil
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil
	}
	var blocks []claudeBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}
	return blocks
}

func (l *ClaudeLayer) resolvePending(id string) *claudeToolCall {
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

func (l *ClaudeLayer) currentPending() *claudeToolCall {
	for _, p := range l.pending {
		if p != nil {
			return p
		}
	}
	return nil
}

func (l *ClaudeLayer) addUsage(u *claudeUsage) {
	if u == nil {
		return
	}
	l.counters.InputTokens += u.InputTokens
	l.counters.OutputTokens += u.OutputTokens
	l.counters.CacheReadTokens += u.CacheReadInputTokens
	// ActivityCounters v1 has no cache-write counter; cache creation still
	// counts in the context token total below.
	if n := u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens; n > 0 {
		l.contextTokens = n
	}
}

func (l *ClaudeLayer) contextPct() float64 {
	if l.contextTokens <= 0 || l.model == "" || l.ContextWindow == nil {
		return 0
	}
	window := l.ContextWindow(l.model)
	if window <= 0 {
		return 0
	}
	return math.Round(1000*float64(l.contextTokens)/float64(window)) / 10
}

// ── derived summaries ──────────────────────────────────────────────────────

// claudeToolSummary derives a short, non-sensitive summary of a tool call's
// arguments. It never copies free-text arguments (prompts, file contents,
// reply bodies, plans, questions) into the snapshot: shell commands collapse
// to their first line and sensitive ones to a placeholder, read/edit/write to
// their path, Agent to its description, MCP tools to a few safe keys.
func claudeToolSummary(name string, args map[string]json.RawMessage) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch {
	case lower == "bash" || lower == "shell" || strings.HasSuffix(lower, "__bash"):
		cmd := stringArg(args, "command")
		if sensitiveCommandRE.MatchString(cmd) {
			return "[sensitive command]"
		}
		return claudeCapSummary(firstLine(cmd))
	case isClaudePathTool(lower):
		p := stringArg(args, "file_path")
		if p == "" {
			p = stringArg(args, "path")
		}
		return claudeCapSummary(p)
	case lower == "agent" || lower == "task":
		d := stringArg(args, "description")
		if d == "" {
			d = stringArg(args, "subagent_type")
		}
		return claudeCapSummary(d)
	case lower == "monitor":
		if d := stringArg(args, "description"); d != "" {
			return claudeCapSummary(d)
		}
		cmd := stringArg(args, "command")
		if sensitiveCommandRE.MatchString(cmd) {
			return "[sensitive command]"
		}
		return claudeCapSummary(firstLine(cmd))
	case strings.HasPrefix(lower, "mcp__"):
		var parts []string
		for _, k := range []string{"key", "target_id", "outcome"} {
			if v := scalarArg(args, k); v != "" {
				// "key: value", not "key=value": the redactor treats a
				// KEY=value assignment as a secret and would scrub the
				// ticket key.
				parts = append(parts, k+": "+v)
			}
		}
		return claudeCapSummary(strings.Join(parts, " "))
	default:
		return ""
	}
}

func isClaudePathTool(lower string) bool {
	switch lower {
	case "read", "edit", "write", "multiedit", "notebookedit":
		return true
	}
	return strings.HasSuffix(lower, "__read") || strings.HasSuffix(lower, "__edit") || strings.HasSuffix(lower, "__write")
}

func claudeCapSummary(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return truncateRunes(redact.Redact(s), claudeSummaryMax)
}

func (l *ClaudeLayer) addRecent(r model.ActivityRecent) {
	if r.At.IsZero() {
		if l.lastEntryAt.IsZero() {
			return
		}
		r.At = l.lastEntryAt
	}
	l.recent = append(l.recent, r)
	if len(l.recent) > claudeRecentMax {
		l.recent = append([]model.ActivityRecent(nil), l.recent[len(l.recent)-claudeRecentMax:]...)
	}
}

// ── snapshot application ───────────────────────────────────────────────────

func (l *ClaudeLayer) apply(snap *model.RunActivity, activeSubagents int) {
	snap.Source.CLI = "claude"
	snap.Source.SessionID = l.SessionID
	snap.Source.Confidence = model.ConfidenceTranscript
	if l.version != "" {
		snap.Source.Version = l.version
	}
	if l.model != "" {
		snap.Model = l.model
	}
	if l.thinking != "" {
		snap.Thinking = l.thinking
	}
	c := l.counters
	c.ContextPct = l.contextPct()
	snap.Counters = c
	if l.lastText != "" {
		snap.LastText = truncateRunes(redact.Redact(l.lastText), claudeLastTextMax)
	} else {
		snap.LastText = ""
	}
	l.applyRecent(snap)
	l.applyCurrent(snap, activeSubagents)
}

// degrade withdraws everything transcript-derived and leaves the hc layer's
// state, status, children and current in place.
func (l *ClaudeLayer) degrade(snap *model.RunActivity) {
	snap.Source.Confidence = model.ConfidenceStatus
	if l.version != "" {
		snap.Source.Version = truncateRunes(redact.Redact(l.version), 40)
	}
	snap.Counters = model.ActivityCounters{}
	snap.LastText = ""
	snap.Model = ""
	snap.Thinking = ""
	if hasSubagentChild(snap.Children) {
		applyClaudeChildren(snap, nil)
	}
	// Withdraw transcript-derived recent rows from earlier polls while
	// keeping watchdog nudge/steer rows other layers may have added.
	if len(snap.Recent) > 0 {
		kept := make([]model.ActivityRecent, 0, len(snap.Recent))
		for _, r := range snap.Recent {
			if r.Kind == model.RecentNudge || r.Kind == model.RecentSteer {
				kept = append(kept, r)
			}
		}
		snap.Recent = kept
	}
}

func (l *ClaudeLayer) applyRecent(snap *model.RunActivity) {
	if len(l.recent) == 0 {
		if len(snap.Recent) == 0 {
			return
		}
		// Withdraw stale transcript rows from an earlier poll while keeping
		// nudge/steer rows other layers (the watchdog) may have added.
		kept := make([]model.ActivityRecent, 0, len(snap.Recent))
		for _, r := range snap.Recent {
			if r.Kind == model.RecentNudge || r.Kind == model.RecentSteer {
				kept = append(kept, r)
			}
		}
		snap.Recent = kept
		return
	}
	merged := make([]model.ActivityRecent, 0, len(l.recent)+len(snap.Recent))
	merged = append(merged, l.recent...)
	for _, r := range snap.Recent {
		if r.Kind == model.RecentNudge || r.Kind == model.RecentSteer {
			merged = append(merged, r)
		}
	}
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].At.Before(merged[j].At) })
	if len(merged) > claudeRecentMax {
		merged = merged[len(merged)-claudeRecentMax:]
	}
	snap.Recent = merged
}

func (l *ClaudeLayer) applyCurrent(snap *model.RunActivity, activeSubagents int) {
	// Only the working state is transcript-driven; blocked, idle, done and
	// exited keep the session/hc answer. An unset state means the adapter is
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
	if activeSubagents > 0 || snap.Current.Kind == model.CurrentWaitingChildren {
		snap.Current = model.ActivityCurrent{Kind: model.CurrentWaitingChildren}
		return
	}
	// No unmatched tool_use: Claude Code is thinking or streaming text that
	// has not been written yet. The last entry's timestamp says since when.
	cur := model.ActivityCurrent{Kind: model.CurrentResponding}
	if !l.lastEntryAt.IsZero() {
		ts := l.lastEntryAt
		cur.StartedAt = &ts
	}
	snap.Current = cur
}
