package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

type StdioBridge struct {
	ProjectsAPIURL    string
	KeycloakTokenURL  string
	KeycloakTokenPath string
	DefaultRole       string
	HTTPClient        *http.Client

	mu        sync.Mutex
	cachedTok string
	expiresAt time.Time
	sessionID string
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
		return "", fmt.Errorf("keycloak token error %d: %s", resp.StatusCode, string(body))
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
		return "", fmt.Errorf("sts assume failed %d: %s", stsResp.StatusCode, string(body))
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
		b.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
	endpoint := strings.TrimRight(b.ProjectsAPIURL, "/") + "/mcp"
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	var outMu sync.Mutex

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		tok, err := b.getToken(ctx)
		if err != nil {
			b.writeJSONRPCError(&outMu, out, line, -32001, err.Error())
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(line))
		if err != nil {
			b.writeJSONRPCError(&outMu, out, line, -32603, err.Error())
			continue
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
			b.writeJSONRPCError(&outMu, out, line, -32002, err.Error())
			continue
		}
		if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
			b.mu.Lock()
			b.sessionID = sid
			b.mu.Unlock()
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
		resp.Body.Close()
		if readErr != nil {
			b.writeJSONRPCError(&outMu, out, line, -32002, readErr.Error())
			continue
		}
		if resp.StatusCode == http.StatusAccepted || len(bytes.TrimSpace(body)) == 0 {
			continue
		}
		if resp.StatusCode >= 400 {
			b.writeJSONRPCError(&outMu, out, line, -32000, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
			continue
		}
		payload := extractJSONPayload(resp.Header.Get("Content-Type"), body)
		if len(payload) > 0 {
			outMu.Lock()
			_, _ = out.Write(append(payload, '\n'))
			outMu.Unlock()
		}
	}
	return scanner.Err()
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
func (b *StdioBridge) CallTool(ctx context.Context, name string, args json.RawMessage, out io.Writer) error {
	if b.HTTPClient == nil {
		b.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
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
	tok, err := b.getToken(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(b.ProjectsAPIURL, "/")+"/mcp", bytes.NewReader(reqBody))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := b.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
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
	if err := json.Unmarshal(extractJSONPayload(resp.Header.Get("Content-Type"), body), &rpc); err != nil {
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
		return errors.New(msg)
	}
	_, _ = fmt.Fprintln(out, msg)
	return nil
}
