// Package usage probes how much of each subscription the agents have left,
// on herdr, where the logins live. Only percentages and reset times leave
// herdr (the runner posts them to the server); no credential does.
//
// The sources, each checked live on 2026-12-16:
//
//   - claude: GET https://api.anthropic.com/api/oauth/usage with Claude
//     Code's OAuth token (~/.claude/.credentials.json); what Claude Code's
//     /usage shows. Undocumented. The token is only read: refreshing it here
//     would race Claude Code's own refresh and could log it out, so an
//     expired token reports an error until Claude Code next refreshes it.
//   - antigravity: `agy --print /usage --output-format json`, which spends no
//     quota (the antigravity bridge for pi reads it the same way).
//   - opencode-go: GET https://opencode.ai/zen/go/v1/usage with the Go key
//     from pi's auth.json; the rolling (5 h), weekly and monthly windows the
//     OpenCode console shows.
//   - commandcode: GET https://api.commandcode.ai/alpha/whoami for the org
//     id, then /alpha/billing/credits?orgId=..., with the Command Code key
//     from pi's auth.json (where pi-commandcode-provider's /login stores it)
//     or ~/.commandcode/auth.json; the credits response's windowLimits
//     {fiveHour,weekly} {used,cap,resetAt} are what the provider's
//     /commandcode-quota shows. Undocumented alpha endpoints, read the same
//     way that extension (0.8.10) reads them. The key is only read, never
//     refreshed or written. The response also carries monthly credit
//     balances, but no monthly cap, so no monthly window is reported: a
//     percentage would need a cap we would have to invent.
package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"shamrock.systems/projects/internal/catalog"
)

type Prober struct {
	ClaudeCredentials string // ~/.claude/.credentials.json
	PiAuth            string // ~/.pi/agent/auth.json
	AgyBinary         string // "agy"
	HTTP              *http.Client
	ClaudeURL         string
	OpencodeGoURL     string
	CommandCodeAuth   string // ~/.commandcode/auth.json, after PiAuth
	CommandCodeURL    string // API base, no trailing slash
}

func NewProber(home string) *Prober {
	return &Prober{
		ClaudeCredentials: home + "/.claude/.credentials.json",
		PiAuth:            home + "/.pi/agent/auth.json",
		AgyBinary:         "agy",
		HTTP:              &http.Client{Timeout: 20 * time.Second},
		ClaudeURL:         "https://api.anthropic.com/api/oauth/usage",
		OpencodeGoURL:     "https://opencode.ai/zen/go/v1/usage",
		CommandCodeAuth:   home + "/.commandcode/auth.json",
		CommandCodeURL:    "https://api.commandcode.ai",
	}
}

// All probes every provider; a failed probe reports its error.
func (p *Prober) All(ctx context.Context) []catalog.ProviderUsage {
	return []catalog.ProviderUsage{
		p.report("claude", p.Claude),
		p.report("antigravity", p.Antigravity),
		p.report("opencode-go", p.OpencodeGo),
		p.report("commandcode", p.CommandCode),
	}
}

func (p *Prober) report(name string, probe func() ([]catalog.Window, error)) catalog.ProviderUsage {
	ws, err := probe()
	u := catalog.ProviderUsage{Provider: name, Windows: ws, FetchedAt: time.Now().UTC()}
	if err != nil {
		u.Error = err.Error()
		u.Windows = nil
	}
	return u
}

func (p *Prober) getJSON(url, token string, extra map[string]string, dst any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "shamrock-projects-runner")
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(body, dst)
}

// Claude reads the Claude subscription's 5-hour and weekly windows.
func (p *Prober) Claude() ([]catalog.Window, error) {
	raw, err := os.ReadFile(p.ClaudeCredentials)
	if err != nil {
		return nil, errors.New("no Claude Code login on herdr")
	}
	var creds struct {
		OAuth struct {
			AccessToken string `json:"accessToken"`
			ExpiresAt   int64  `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(raw, &creds); err != nil || creds.OAuth.AccessToken == "" {
		return nil, errors.New("unreadable Claude Code credentials")
	}
	if creds.OAuth.ExpiresAt > 0 && time.UnixMilli(creds.OAuth.ExpiresAt).Before(time.Now()) {
		return nil, errors.New("Claude Code's token has expired; it refreshes on Claude Code's next use")
	}
	var out struct {
		FiveHour *claudeWindow `json:"five_hour"`
		SevenDay *claudeWindow `json:"seven_day"`
	}
	if err := p.getJSON(p.ClaudeURL, creds.OAuth.AccessToken, map[string]string{"anthropic-beta": "oauth-2025-04-20"}, &out); err != nil {
		return nil, fmt.Errorf("claude usage: %w", err)
	}
	return ParseClaude(out.FiveHour, out.SevenDay), nil
}

type claudeWindow struct {
	Utilization        float64 `json:"utilization"`
	UtilizationPrecise float64 `json:"utilization_precise"`
	ResetsAt           string  `json:"resets_at"`
	LockedReason       *string `json:"locked_reason"`
}

func ParseClaude(five, week *claudeWindow) []catalog.Window {
	var ws []catalog.Window
	for _, x := range []struct {
		name string
		w    *claudeWindow
	}{{"5h", five}, {"weekly", week}} {
		if x.w == nil {
			continue
		}
		used := x.w.UtilizationPrecise
		if used == 0 {
			used = x.w.Utilization
		}
		ws = append(ws, catalog.Window{Name: x.name, UsedPct: used, ResetsAt: parseTime(x.w.ResetsAt), Limited: x.w.LockedReason != nil && *x.w.LockedReason != ""})
	}
	return ws
}

// Antigravity reads Gemini's 5-hour and weekly windows from agy.
func (p *Prober) Antigravity() ([]catalog.Window, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.AgyBinary, "--print", "/usage", "--output-format", "json", "--print-timeout", "30s")
	cmd.Dir = os.TempDir() // not a workspace agy should trust or index
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("agy /usage: %w", err)
	}
	return ParseAgy(out.Bytes())
}

func ParseAgy(raw []byte) ([]catalog.Window, error) {
	var res struct {
		Status  string `json:"status"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						Window    string  `json:"window"`
						Remaining float64 `json:"remaining_fraction"`
						ResetTime string  `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, errors.New("agy /usage: not JSON")
	}
	if res.Command.Name != "usage" || len(res.Command.Data.Groups) == 0 {
		return nil, fmt.Errorf("agy /usage: no quota groups (status %s)", res.Status)
	}
	// Only Gemini models are in use; with several groups, the tightest wins.
	byWindow := map[string]catalog.Window{}
	for _, g := range res.Command.Data.Groups {
		for _, b := range g.Buckets {
			name := b.Window
			if name == "5h" || name == "weekly" {
				w := catalog.Window{Name: name, UsedPct: 100 * (1 - b.Remaining), ResetsAt: parseTime(b.ResetTime)}
				if cur, ok := byWindow[name]; !ok || w.UsedPct > cur.UsedPct {
					byWindow[name] = w
				}
			}
		}
	}
	var ws []catalog.Window
	for _, n := range []string{"5h", "weekly"} {
		if w, ok := byWindow[n]; ok {
			ws = append(ws, w)
		}
	}
	return ws, nil
}

// OpencodeGo reads the Go plan's rolling, weekly and monthly windows.
func (p *Prober) OpencodeGo() ([]catalog.Window, error) {
	raw, err := os.ReadFile(p.PiAuth)
	if err != nil {
		return nil, errors.New("no pi auth.json on herdr")
	}
	var auth map[string]struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &auth); err != nil || auth["opencode-go"].Key == "" {
		return nil, errors.New("no opencode-go key in pi's auth.json")
	}
	var out struct {
		Usage map[string]struct {
			Status   string  `json:"status"`
			Percent  float64 `json:"percent"`
			ResetsAt string  `json:"resetsAt"`
		} `json:"usage"`
	}
	if err := p.getJSON(p.OpencodeGoURL, auth["opencode-go"].Key, nil, &out); err != nil {
		return nil, fmt.Errorf("opencode-go usage: %w", err)
	}
	var ws []catalog.Window
	for _, x := range []struct{ src, name string }{{"rolling", "5h"}, {"weekly", "weekly"}, {"monthly", "monthly"}} {
		if u, ok := out.Usage[x.src]; ok {
			ws = append(ws, catalog.Window{Name: x.name, UsedPct: u.Percent, ResetsAt: parseTime(u.ResetsAt), Limited: strings.EqualFold(u.Status, "rate-limited")})
		}
	}
	if len(ws) == 0 {
		return nil, errors.New("opencode-go usage: no windows")
	}
	return ws, nil
}

// CommandCode reads the Command Code subscription's 5-hour and weekly
// windows. Errors name the step, never the key or the response body.
func (p *Prober) CommandCode() ([]catalog.Window, error) {
	key := commandCodeKey(p.PiAuth, p.CommandCodeAuth)
	if key == "" {
		return nil, errors.New("no Command Code key in pi's auth.json or ~/.commandcode/auth.json")
	}
	var who struct {
		Org *struct {
			ID string `json:"id"`
		} `json:"org"`
	}
	if err := p.getJSON(p.CommandCodeURL+"/alpha/whoami", key, nil, &who); err != nil {
		return nil, fmt.Errorf("commandcode whoami: %w", quietErr(err))
	}
	// Like the provider, an account without an org asks without orgId.
	creditsURL := p.CommandCodeURL + "/alpha/billing/credits"
	if who.Org != nil && who.Org.ID != "" {
		creditsURL += "?" + url.Values{"orgId": {who.Org.ID}}.Encode()
	}
	var raw json.RawMessage
	if err := p.getJSON(creditsURL, key, nil, &raw); err != nil {
		return nil, fmt.Errorf("commandcode credits: %w", quietErr(err))
	}
	return ParseCommandCode(raw)
}

// quietErr keeps a probe error to its kind: a decode error can quote a
// fragment of the body and a transport error the URL with the org id, and
// the error is posted to the server and shown on the Capacity page.
func quietErr(err error) error {
	var se *json.SyntaxError
	var te *json.UnmarshalTypeError
	if errors.As(err, &se) || errors.As(err, &te) {
		return errors.New("malformed response")
	}
	if ue, ok := err.(*url.Error); ok {
		return ue.Err
	}
	return err
}

// commandCodeKey finds the Command Code key the way pi-commandcode-provider
// does, minus the environment: pi stores {"commandcode": {"type": "oauth",
// "access": ...}} (or "api"/"key"); the Command Code CLI and older setups
// store "apiKey", a "commandcode"/"command-code" string, or the same object
// under "command-code". Literal env-var placeholders are not keys.
func commandCodeKey(paths ...string) string {
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var auth map[string]json.RawMessage
		if json.Unmarshal(raw, &auth) != nil {
			continue
		}
		if k := usableCommandCodeKey(jsonString(auth["apiKey"])); k != "" {
			return k
		}
		for _, field := range []string{"commandcode", "command-code"} {
			if k := usableCommandCodeKey(jsonString(auth[field])); k != "" {
				return k
			}
			var cred struct {
				Type   string `json:"type"`
				Access string `json:"access"`
				Key    string `json:"key"`
			}
			if json.Unmarshal(auth[field], &cred) != nil {
				continue
			}
			k := cred.Access
			switch cred.Type {
			case "oauth":
			case "api":
				k = cred.Key
			default:
				if k == "" {
					k = cred.Key
				}
			}
			if k = usableCommandCodeKey(k); k != "" {
				return k
			}
		}
	}
	return ""
}

func jsonString(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func usableCommandCodeKey(k string) string {
	k = strings.TrimSpace(k)
	switch k {
	case "$COMMAND_CODE_API_KEY", "COMMAND_CODE_API_KEY", "$COMMANDCODE_API_KEY", "COMMANDCODE_API_KEY":
		return ""
	}
	return k
}

// ParseCommandCode turns /alpha/billing/credits into windows. A window
// whose cap is missing or not positive is skipped (the provider reports 0/0
// for a plan without that limit); a response with neither window is an
// error, so the quota reads as unknown rather than as unused.
func ParseCommandCode(raw []byte) ([]catalog.Window, error) {
	type limit struct {
		Used    *float64        `json:"used"`
		Cap     *float64        `json:"cap"`
		ResetAt json.RawMessage `json:"resetAt"`
	}
	var res struct {
		WindowLimits *struct {
			FiveHour *limit `json:"fiveHour"`
			Weekly   *limit `json:"weekly"`
		} `json:"windowLimits"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, errors.New("commandcode credits: malformed response")
	}
	if res.WindowLimits == nil {
		return nil, errors.New("commandcode credits: no windowLimits")
	}
	var ws []catalog.Window
	for _, x := range []struct {
		name string
		l    *limit
	}{{"5h", res.WindowLimits.FiveHour}, {"weekly", res.WindowLimits.Weekly}} {
		if x.l == nil || x.l.Used == nil || x.l.Cap == nil || *x.l.Cap <= 0 || *x.l.Used < 0 {
			continue
		}
		used := 100 * *x.l.Used / *x.l.Cap
		ws = append(ws, catalog.Window{Name: x.name, UsedPct: used, ResetsAt: parseResetAt(x.l.ResetAt), Limited: used >= 100})
	}
	if len(ws) == 0 {
		return nil, errors.New("commandcode credits: no usable windows")
	}
	return ws, nil
}

// parseResetAt reads an epoch (seconds or milliseconds, as a number or a
// digit string) or an ISO 8601 time; anything else is no reset time.
func parseResetAt(raw json.RawMessage) *time.Time {
	var n float64
	if json.Unmarshal(raw, &n) != nil {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil
		}
		s = strings.TrimSpace(s)
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || strings.ContainsAny(s, "eE+-") {
			return parseTime(s)
		}
		n = f
	}
	if n <= 0 || math.IsInf(n, 0) || math.IsNaN(n) {
		return nil
	}
	var t time.Time
	if n >= 1e12 { // milliseconds; seconds pass 1e12 only in year 33658
		t = time.UnixMilli(int64(n)).UTC()
	} else {
		t = time.Unix(int64(n), 0).UTC()
	}
	return &t
}

func parseTime(s string) *time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			t = t.UTC()
			return &t
		}
	}
	return nil
}
