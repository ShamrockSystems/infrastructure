package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// DefaultAttemptTimeout bounds one HTTP attempt of an MCP call. The old
	// 60s client timeout let a single hung request eat the whole retry window.
	DefaultAttemptTimeout = 10 * time.Second
	// DefaultRetryBudget bounds all attempts of one call, including backoff,
	// from the first dial to the last failure.
	DefaultRetryBudget = 25 * time.Second

	defaultRetryBase = 500 * time.Millisecond
	defaultRetryMax  = 8 * time.Second
)

type StdioBridge struct {
	ProjectsAPIURL    string
	KeycloakTokenURL  string
	KeycloakTokenPath string
	DefaultRole       string
	HTTPClient        *http.Client

	// RetryBudget caps one call's total retry window; zero uses
	// DefaultRetryBudget.
	RetryBudget time.Duration
	// AttemptTimeout caps one HTTP attempt; zero uses DefaultAttemptTimeout.
	AttemptTimeout time.Duration

	// retryBase and retryMax are package-internal so tests can shorten the
	// backoff without waiting through the production 0.5s..8s schedule.
	retryBase time.Duration
	retryMax  time.Duration

	mu        sync.Mutex
	cachedTok string
	expiresAt time.Time
	sessionID string
}

type httpStatusError struct {
	Code   int
	Body   string
	Prefix string
}

func (e *httpStatusError) Error() string {
	if e.Prefix != "" {
		return fmt.Sprintf("%s %d: %s", e.Prefix, e.Code, e.Body)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Code, e.Body)
}

// tokenAcquireError marks a failure to obtain a token, before the MCP tool
// request itself was sent; Run uses it to keep the -32001 error code.
type tokenAcquireError struct{ err error }

func (e *tokenAcquireError) Error() string { return e.err.Error() }
func (e *tokenAcquireError) Unwrap() error { return e.err }

type mcpHTTPResult struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// retryDisposition is why an attempt failed. Only retryPreSend and retryStatus
// are retried for every tool: both mean the tool request was never sent
// (retryStatus is a gateway status while fetching the run's token). An
// ambiguous failure after the tool request went out, a gateway status
// included, is retried only for tools whose repeat is safe.
type retryDisposition int

const (
	retryFinal retryDisposition = iota
	retryPreSend
	retryStatus
	retryAmbiguous
)

type attemptOutcome struct {
	result *mcpHTTPResult
	err    error
	kind   retryDisposition
}

var readOnlyMCPTools = map[string]bool{
	"whoami":                  true,
	"list_projects":           true,
	"get_board":               true,
	"search_tickets":          true,
	"get_ticket":              true,
	"read_messages":           true,
	"get_capacity":            true,
	"get_run":                 true,
	"get_orchestration_brief": true,
	"list_events":             true,
	"list_subscriptions":      true,
}

// idempotentMCPTools are the mutating tools whose repeat is safe after an
// ambiguous post-send failure (a dropped connection or a gateway 502/503/504
// after the request went out). finish_run becomes idempotent in INFRA-18-A;
// a server response saying the run is already closed is still final and must
// not be retried or allowed to overwrite the watchdog's outcome.
var idempotentMCPTools = map[string]bool{
	"finish_run":     true,
	"claim_ticket":   true,
	"release_ticket": true,
	"cancel_wait":    true,
	"add_dependency": true,
	"set_parent":     true,
}

func toolAllowsAmbiguousRetry(name string) bool {
	return readOnlyMCPTools[name] || idempotentMCPTools[name]
}

func (b *StdioBridge) getToken(ctx context.Context) (string, error) {
	// Spawned sessions get a run-scoped STS token from herdr-runner: in a
	// file the runner renews while the run lives (PROJECT_MCP_TOKEN_FILE,
	// read on every call), or, from runners before renewal, in the
	// environment.
	if f := strings.TrimSpace(os.Getenv("PROJECT_MCP_TOKEN_FILE")); f != "" {
		raw, err := os.ReadFile(f)
		if err != nil {
			return "", fmt.Errorf("read run token %s: %w (the run has ended, or the runner removed it)", f, err)
		}
		if tok := strings.TrimSpace(string(raw)); tok != "" {
			return tok, nil
		}
	}
	if envTok := strings.TrimSpace(os.Getenv("PROJECT_MCP_TOKEN")); envTok != "" {
		return envTok, nil
	}

	b.mu.Lock()
	if b.cachedTok != "" && time.Until(b.expiresAt) > 2*time.Minute {
		tok := b.cachedTok
		b.mu.Unlock()
		return tok, nil
	}
	b.mu.Unlock()

	assertion, err := os.ReadFile(b.KeycloakTokenPath)
	if err != nil {
		return "", fmt.Errorf("read keycloak workload token %s: %w", b.KeycloakTokenPath, err)
	}
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
	form.Set("client_assertion", strings.TrimSpace(string(assertion)))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.KeycloakTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := b.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", &httpStatusError{Code: resp.StatusCode, Body: strings.TrimSpace(string(body)), Prefix: "keycloak token error"}
	}
	var kc struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&kc); err != nil {
		return "", err
	}

	role := strings.TrimSpace(os.Getenv("PROJECT_ASSUME_ROLE"))
	if role == "" {
		role = b.DefaultRole
	}
	if role == "" {
		role = "worker"
	}
	stsReqBody, _ := json.Marshal(map[string]any{
		"role":        role,
		"session_ref": os.Getenv("HC_TERMINAL_ID"),
	})
	stsReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(b.ProjectsAPIURL, "/")+"/v1/sts/assume", bytes.NewReader(stsReqBody))
	if err != nil {
		return "", err
	}
	stsReq.Header.Set("Authorization", "Bearer "+kc.AccessToken)
	stsReq.Header.Set("Content-Type", "application/json")
	stsResp, err := b.HTTPClient.Do(stsReq)
	if err != nil {
		return "", err
	}
	defer stsResp.Body.Close()
	if stsResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(stsResp.Body, 4096))
		return "", &httpStatusError{Code: stsResp.StatusCode, Body: strings.TrimSpace(string(body)), Prefix: "sts assume failed"}
	}
	var stsOut struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.NewDecoder(stsResp.Body).Decode(&stsOut); err != nil {
		return "", err
	}
	exp := time.Now().Add(30 * time.Minute)
	if parsed, err := time.Parse(time.RFC3339, stsOut.ExpiresAt); err == nil {
		exp = parsed
	}
	b.mu.Lock()
	b.cachedTok = stsOut.Token
	b.expiresAt = exp
	b.mu.Unlock()
	return stsOut.Token, nil
}

func (b *StdioBridge) Run(ctx context.Context, in io.Reader, out io.Writer) error {
	if b.HTTPClient == nil {
		b.HTTPClient = &http.Client{Timeout: DefaultAttemptTimeout}
	}
	endpoint := strings.TrimRight(b.ProjectsAPIURL, "/") + "/mcp"
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	var outMu sync.Mutex

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		res, err := b.postMCP(ctx, endpoint, line, requestAllowsAmbiguousRetry(line))
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			b.writeJSONRPCError(&outMu, out, line, jsonRPCErrorCode(err), err.Error())
			continue
		}
		if res.StatusCode == http.StatusAccepted || len(bytes.TrimSpace(res.Body)) == 0 {
			continue
		}
		if res.StatusCode >= 400 {
			b.writeJSONRPCError(&outMu, out, line, -32000, fmt.Sprintf("HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(res.Body))))
			continue
		}
		payload := extractJSONPayload(res.Header.Get("Content-Type"), res.Body)
		if len(payload) > 0 {
			outMu.Lock()
			_, _ = out.Write(append(payload, '\n'))
			outMu.Unlock()
		}
	}
	return scanner.Err()
}

func requestAllowsAmbiguousRetry(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(trimmed, &batch); err != nil || len(batch) == 0 {
			return false
		}
		for _, item := range batch {
			if !singleRequestAllowsAmbiguousRetry(item) {
				return false
			}
		}
		return true
	}
	return singleRequestAllowsAmbiguousRetry(trimmed)
}

func singleRequestAllowsAmbiguousRetry(raw []byte) bool {
	var msg struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return false
	}
	if msg.Method == "tools/call" {
		return toolAllowsAmbiguousRetry(msg.Params.Name)
	}
	switch msg.Method {
	case "initialize", "ping", "tools/list", "resources/list", "resources/templates/list", "prompts/list", "notifications/initialized":
		return true
	default:
		return false
	}
}

func jsonRPCErrorCode(err error) int {
	var te *tokenAcquireError
	if errors.As(err, &te) {
		return -32001
	}
	var se *httpStatusError
	if errors.As(err, &se) {
		return -32000
	}
	return -32002
}

func (b *StdioBridge) postMCP(ctx context.Context, endpoint string, payload []byte, allowAmbiguous bool) (*mcpHTTPResult, error) {
	if b.HTTPClient == nil {
		b.HTTPClient = &http.Client{Timeout: DefaultAttemptTimeout}
	}
	return b.withRetry(ctx, allowAmbiguous, func(attemptCtx context.Context) attemptOutcome {
		tok, err := b.getToken(attemptCtx)
		if err != nil {
			return attemptOutcome{err: &tokenAcquireError{err: err}, kind: classifyPreRequestError(err)}
		}
		req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return attemptOutcome{err: err, kind: retryFinal}
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		b.mu.Lock()
		if b.sessionID != "" {
			req.Header.Set("Mcp-Session-Id", b.sessionID)
		}
		b.mu.Unlock()

		resp, err := b.HTTPClient.Do(req)
		if err != nil {
			return attemptOutcome{err: err, kind: classifyTransportError(err)}
		}
		if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
			b.mu.Lock()
			b.sessionID = sid
			b.mu.Unlock()
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
		resp.Body.Close()
		if isRetryableStatus(resp.StatusCode) {
			msg := strings.TrimSpace(string(body))
			if isRunAlreadyClosedMessage(msg) {
				// Even from a gateway status, a response that says the run is
				// already closed is the server's final answer, not a retry.
				return attemptOutcome{
					result: &mcpHTTPResult{StatusCode: resp.StatusCode, Header: resp.Header, Body: body},
					kind:   retryFinal,
				}
			}
			if msg == "" && readErr != nil {
				msg = readErr.Error()
			}
			// A gateway status does not say whether the server ran the
			// call: a proxy answers 502/504 (or 503 while the pod goes
			// away) after the handler may have committed. So it is
			// ambiguous, retried only for read-only and idempotent tools;
			// retrying create_ticket or dispatch_run made duplicates.
			return attemptOutcome{
				err:  &httpStatusError{Code: resp.StatusCode, Body: msg},
				kind: retryAmbiguous,
			}
		}
		if readErr != nil {
			kind := retryFinal
			if isAmbiguousTransportError(readErr) {
				kind = retryAmbiguous
			}
			return attemptOutcome{err: readErr, kind: kind}
		}
		return attemptOutcome{
			result: &mcpHTTPResult{StatusCode: resp.StatusCode, Header: resp.Header, Body: body},
			kind:   retryFinal,
		}
	})
}

func (b *StdioBridge) withRetry(ctx context.Context, allowAmbiguous bool, attempt func(context.Context) attemptOutcome) (*mcpHTTPResult, error) {
	budget := b.RetryBudget
	if budget <= 0 {
		budget = DefaultRetryBudget
	}
	attemptTimeout := b.AttemptTimeout
	if attemptTimeout <= 0 {
		attemptTimeout = DefaultAttemptTimeout
	}
	backoff := b.retryBase
	if backoff <= 0 {
		backoff = defaultRetryBase
	}
	maxBackoff := b.retryMax
	if maxBackoff <= 0 {
		maxBackoff = defaultRetryMax
	}

	deadline := time.Now().Add(budget)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}

	var lastErr error
	attempts := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if lastErr == nil {
				lastErr = context.DeadlineExceeded
			}
			return nil, fmt.Errorf("retry budget exhausted after %d attempt(s): %w", attempts, lastErr)
		}
		timeout := attemptTimeout
		if timeout > remaining {
			timeout = remaining
		}
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		out := attempt(attemptCtx)
		cancel()
		attempts++

		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if out.err == nil && out.result != nil {
			return out.result, nil
		}
		if out.err == nil {
			out.err = errors.New("empty response from projects MCP server")
			out.kind = retryFinal
		}
		lastErr = out.err

		retry := false
		switch out.kind {
		case retryPreSend, retryStatus:
			retry = true
		case retryAmbiguous:
			retry = allowAmbiguous
		}
		if !retry {
			return nil, out.err
		}

		remaining = time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("retry budget exhausted after %d attempt(s): %w", attempts, lastErr)
		}
		if backoff >= remaining {
			if err := waitRetry(ctx, remaining); err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("retry budget exhausted after %d attempt(s): %w", attempts, lastErr)
		}
		if err := waitRetry(ctx, backoff); err != nil {
			return nil, err
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

func waitRetry(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func classifyPreRequestError(err error) retryDisposition {
	if isDialLevelError(err) {
		return retryPreSend
	}
	if isRetryableHTTPError(err) {
		return retryStatus
	}
	if isAmbiguousTransportError(err) {
		// The tool request itself was never sent, so retrying cannot repeat
		// the tool's effect even for a non-idempotent tool.
		return retryPreSend
	}
	return retryFinal
}

func classifyTransportError(err error) retryDisposition {
	if isDialLevelError(err) {
		return retryPreSend
	}
	if isAmbiguousTransportError(err) {
		return retryAmbiguous
	}
	return retryFinal
}

func isRetryableStatus(code int) bool {
	return code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

func isRetryableHTTPError(err error) bool {
	var se *httpStatusError
	return errors.As(err, &se) && isRetryableStatus(se.Code)
}

func isDialLevelError(err error) bool {
	if err == nil {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "dial tcp") || strings.Contains(msg, "dial unix")
}

func isAmbiguousTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op != "dial" {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "unexpected eof") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "i/o timeout") ||
		strings.Contains(msg, "deadline exceeded")
}

func extractJSONPayload(ct string, body []byte) []byte {
	if !strings.Contains(ct, "text/event-stream") {
		return bytes.TrimSpace(body)
	}
	var lastData []byte
	for _, ln := range bytes.Split(body, []byte("\n")) {
		ln = bytes.TrimSpace(ln)
		if after, ok := bytes.CutPrefix(ln, []byte("data:")); ok {
			lastData = bytes.TrimSpace(after)
		}
	}
	return lastData
}

func (b *StdioBridge) writeJSONRPCError(mu *sync.Mutex, out io.Writer, rawReq []byte, code int, msg string) {
	var parsed struct {
		ID any `json:"id"`
	}
	if json.Unmarshal(rawReq, &parsed) != nil || parsed.ID == nil {
		return
	}
	resp, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      parsed.ID,
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	})
	mu.Lock()
	_, _ = out.Write(append(resp, '\n'))
	mu.Unlock()
}

// CallTool makes one tools/call outside an MCP client: the fallback for an
// agent whose harness can't reach the MCP tools (`project-mcp call ...`).
// It prints the tool's text output and fails if the tool reported an error.
// Transient failures are retried within the bridge's budget; an ambiguous
// post-send failure or gateway status is retried only for read-only tools
// and the idempotent ones (idempotentMCPTools).
func (b *StdioBridge) CallTool(ctx context.Context, name string, args json.RawMessage, out io.Writer) error {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`{}`)
	}
	if !json.Valid(args) {
		return fmt.Errorf("arguments are not valid JSON")
	}
	reqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": args},
	})
	res, err := b.postMCP(ctx, strings.TrimRight(b.ProjectsAPIURL, "/")+"/mcp", reqBody, toolAllowsAmbiguousRetry(name))
	if err != nil {
		return err
	}
	body := res.Body
	if res.StatusCode >= 400 {
		return &httpStatusError{Code: res.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	var rpc struct {
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(extractJSONPayload(res.Header.Get("Content-Type"), body), &rpc); err != nil {
		return fmt.Errorf("unexpected reply: %s", strings.TrimSpace(string(body)))
	}
	if rpc.Error != nil {
		return errors.New(rpc.Error.Message)
	}
	if rpc.Result == nil {
		return fmt.Errorf("no result in reply")
	}
	var text []string
	for _, c := range rpc.Result.Content {
		if c.Text != "" {
			text = append(text, c.Text)
		}
	}
	msg := strings.Join(text, "\n")
	if rpc.Result.IsError {
		// Server responses, including "run ... already ended/closed", are
		// final: postMCP retries only transport failures, so a late
		// finish_run stays refused rather than overwriting the watchdog's
		// outcome.
		return errors.New(msg)
	}
	_, _ = fmt.Fprintln(out, msg)
	return nil
}

func isRunAlreadyClosedMessage(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "already ended") || strings.Contains(m, "already closed")
}
