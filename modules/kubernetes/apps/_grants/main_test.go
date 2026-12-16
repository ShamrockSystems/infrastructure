package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

type testJWKS struct {
	key *rsa.PrivateKey
	kid string
	srv *httptest.Server
}

func newTestJWKS(t *testing.T) *testJWKS {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	j := &testJWKS{key: key, kid: "test-key-1"}
	j.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA",
				"kid": j.kid,
				"use": "sig",
				"alg": "RS256",
				"n":   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
			}},
		})
	}))
	t.Cleanup(j.srv.Close)
	return j
}

func (j *testJWKS) sign(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdrBytes, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": j.kid, "typ": "JWT"})
	payBytes, _ := json.Marshal(claims)
	msg := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(payBytes)
	sum := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, j.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return msg + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func newTestServer(t *testing.T) (*server, *testJWKS, *testJWKS, *[]string) {
	t.Helper()
	kcJWKS := newTestJWKS(t)
	nbJWKS := newTestJWKS(t)

	var baoMu sync.Mutex
	var baoCalls []string
	baoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		baoMu.Lock()
		baoCalls = append(baoCalls, r.Method+" "+r.URL.Path+" "+strings.TrimSpace(string(b)))
		baoMu.Unlock()
		switch r.URL.Path {
		case "/v1/auth/keycloak/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": "op-tok"}})
		case "/v1/auth/token/revoke-self":
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case "/v1/auth/token/create/approved-tofu-cloudflare":
			_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": "cf-full-tok"}})
		case "/v1/auth/token/create/approved-host-greennet":
			_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": "gn-tok"}})
		case "/v1/auth/token/create/approved-switch-easysmart":
			_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": "es-tok"}})
		case "/v1/ssh-agent/sign/agent-ops":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"signed_key": "ssh-ed25519-cert-v01@openssh.com TEST"}})
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(baoSrv.Close)

	kcIssuer := "https://id.example/realms/shamrock"
	nbIssuer := "https://nixbot.example"
	ctx := context.Background()
	kcProvider := (&oidc.ProviderConfig{
		IssuerURL:  kcIssuer,
		JWKSURL:    kcJWKS.srv.URL,
		Algorithms: []string{oidc.RS256},
	}).NewProvider(ctx)
	nbProvider := (&oidc.ProviderConfig{
		IssuerURL:  nbIssuer,
		JWKSURL:    nbJWKS.srv.URL,
		Algorithms: []string{oidc.RS256},
	}).NewProvider(ctx)

	cfg := config{
		publicURL:    "https://grants.example",
		repoURL:      "https://github.com/ShamrockSystems/infrastructure",
		issuer:       kcIssuer,
		nixbotIssuer: nbIssuer,
		nixbotSubs:   []string{"repo:github:ShamrockSystems/infrastructure:ref:refs/heads/main", "repo:github:ShamrockSystems/infrastructure:schedule:manual"},
		approvalRules: map[string]approvalRule{
			"tofu-apply/cloudflare":   {Role: "approved-tofu-cloudflare", Effects: []string{"default.tofu-apply-cloudflare", "tofu-apply-cloudflare"}},
			"switch-deploy/easysmart": {Role: "approved-switch-easysmart", Effects: []string{"default.deploy-easysmart", "deploy-easysmart"}},
			"host-deploy/greennet":    {Role: "approved-host-greennet", Effects: []string{"default.deploy-greennet", "deploy-greennet"}, TTL: 3600},
		},
		clientID:     "grants",
		operatorSub:  "op-sub",
		requesters:   []string{"herdr"},
		maxAge:       300,
		baoAddr:      baoSrv.URL,
		baoAuthPath:  "keycloak",
		baoRole:      "operator-grants",
		sshMount:     "ssh-agent",
		sshRole:      "agent-ops",
		sshHosts:     []string{"greennet"},
		sshPublicKey: "ssh-ed25519 AAAATEST",
		k8sCluster:   "hellebore",
		k8sMount:     "kubernetes",
		k8sRole:      "agents-admin",
		k8sNamespace: "grants",
	}

	s := &server{
		cfg:          cfg,
		idVerify:     kcProvider.Verifier(&oidc.Config{ClientID: cfg.clientID}),
		tokVerify:    kcProvider.Verifier(&oidc.Config{ClientID: cfg.clientID}),
		nixbotVerify: nbProvider.Verifier(&oidc.Config{ClientID: cfg.clientID}),
		httpClient:   baoSrv.Client(),
		requests:     map[string]*request{},
		sessions:     map[string]*session{},
		logins:       map[string]*pendingLogin{},
	}
	return s, kcJWKS, nbJWKS, &baoCalls
}

func apiCall(t *testing.T, handler http.Handler, method, path, tok string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestApprovalLifecycleAndSupersede(t *testing.T) {
	s, kcJWKS, nbJWKS, baoCalls := newTestServer(t)
	api := s.apiHandler()
	ui := s.uiHandler()
	now := time.Now()
	sha1 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sha2 := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	nbTok := func(sub, effect, sha string) string {
		claims := map[string]any{
			"iss":    s.cfg.nixbotIssuer,
			"aud":    "grants",
			"sub":    sub,
			"effect": effect,
			"iat":    now.Unix(),
			"exp":    now.Add(5 * time.Minute).Unix(),
		}
		if sha != "" {
			claims["sha"] = sha
		}
		return nbJWKS.sign(t, claims)
	}

	// Pull request token must be rejected.
	prTok := nbTok("repo:github:ShamrockSystems/infrastructure:pull_request", "default.tofu-apply-cloudflare", sha1)
	rec := apiCall(t, api, http.MethodPost, "/v1/requests", prTok, map[string]any{
		"kind": "tofu-apply", "target": "cloudflare", "commit": sha1, "summary": "s", "details": "d",
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("PR token got %d: %s", rec.Code, rec.Body.String())
	}

	// Wrong effect for target must be forbidden.
	cfTok1 := nbTok("repo:github:ShamrockSystems/infrastructure:ref:refs/heads/main", "default.tofu-apply-cloudflare", sha1)
	rec = apiCall(t, api, http.MethodPost, "/v1/requests", cfTok1, map[string]any{
		"kind": "switch-deploy", "target": "easysmart", "commit": sha1, "summary": "s", "details": "d",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-target got %d: %s", rec.Code, rec.Body.String())
	}

	// Agent token cannot request CI approval.
	agentTok := kcJWKS.sign(t, map[string]any{
		"iss": s.cfg.issuer, "aud": "grants", "azp": "herdr", "typ": "Bearer",
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
	})
	rec = apiCall(t, api, http.MethodPost, "/v1/requests", agentTok, map[string]any{
		"kind": "tofu-apply", "target": "cloudflare", "commit": sha1, "summary": "s", "details": "d",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent tofu-apply got %d: %s", rec.Code, rec.Body.String())
	}

	// Create first pending approval request.
	rec = apiCall(t, api, http.MethodPost, "/v1/requests", cfTok1, map[string]any{
		"kind": "tofu-apply", "target": "cloudflare", "commit": sha1, "pr_number": 91,
		"summary": "-1 destroy DNS record", "details": "- resource \"cloudflare_dns_record\" \"old\" {}",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create 1 got %d: %s", rec.Code, rec.Body.String())
	}
	var v1 requestView
	_ = json.Unmarshal(rec.Body.Bytes(), &v1)

	// Second request from same effect supersedes first.
	cfTok2 := nbTok("repo:github:ShamrockSystems/infrastructure:ref:refs/heads/main", "default.tofu-apply-cloudflare", sha2)
	rec = apiCall(t, api, http.MethodPost, "/v1/requests", cfTok2, map[string]any{
		"kind": "tofu-apply", "target": "cloudflare", "commit": sha2, "pr_number": 92,
		"summary": "-1 destroy, +1 create", "details": "<script>alert(1)</script>\n- old\n+ new",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create 2 got %d: %s", rec.Code, rec.Body.String())
	}
	var v2 requestView
	_ = json.Unmarshal(rec.Body.Bytes(), &v2)

	// First request reports superseded when polled.
	rec = apiCall(t, api, http.MethodGet, "/v1/requests/"+v1.ID, cfTok1, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get 1 got %d", rec.Code)
	}
	var v1After requestView
	_ = json.Unmarshal(rec.Body.Bytes(), &v1After)
	if v1After.Status != "superseded" || v1After.Credential != "" {
		t.Fatalf("expected superseded without cred, got %+v", v1After)
	}

	// Operator views v2 in UI: checks commit link, PR link, escaped plan details, no TTL dropdown.
	s.mu.Lock()
	s.sessions["sid1"] = &session{
		sub: "op-sub", name: "shamrock", accessToken: "op-jwt",
		accessUntil: now.Add(time.Hour), authTime: now, csrf: "csrf1",
	}
	s.mu.Unlock()

	uiReq := httptest.NewRequest(http.MethodGet, "/r/"+v2.ID, nil)
	uiReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: "sid1"})
	uiRec := httptest.NewRecorder()
	ui.ServeHTTP(uiRec, uiReq)
	if uiRec.Code != http.StatusOK {
		t.Fatalf("show got %d", uiRec.Code)
	}
	html := uiRec.Body.String()
	if !strings.Contains(html, "/commit/"+sha2) || !strings.Contains(html, "/pull/92") {
		t.Fatalf("missing commit/PR links in UI:\n%s", html)
	}
	if strings.Contains(html, "<script>alert(1)</script>") || !strings.Contains(html, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("plan details not HTML-escaped:\n%s", html)
	}
	if strings.Contains(html, "<select name=\"ttl\">") {
		t.Fatalf("unexpected TTL selector on approval page:\n%s", html)
	}

	// Operator approves v2.
	form := url.Values{"csrf": {"csrf1"}, "action": {"approve"}}
	postReq := httptest.NewRequest(http.MethodPost, "/r/"+v2.ID, strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.Header.Set("Origin", "https://grants.example")
	postReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: "sid1"})
	postRec := httptest.NewRecorder()
	ui.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusSeeOther {
		t.Fatalf("approve got %d: %s", postRec.Code, postRec.Body.String())
	}

	// Another effect cannot collect v2's token.
	esTok := nbTok("repo:github:ShamrockSystems/infrastructure:ref:refs/heads/main", "default.deploy-easysmart", sha2)
	rec = apiCall(t, api, http.MethodGet, "/v1/requests/"+v2.ID, esTok, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("wrong effect collect got %d", rec.Code)
	}

	// Original effect collects v2's token once; second poll gets empty credential.
	rec = apiCall(t, api, http.MethodGet, "/v1/requests/"+v2.ID, cfTok2, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("collect got %d", rec.Code)
	}
	var v2Cred requestView
	_ = json.Unmarshal(rec.Body.Bytes(), &v2Cred)
	if v2Cred.Status != "delivered" || v2Cred.Credential != "cf-full-tok" {
		t.Fatalf("unexpected collected view: %+v", v2Cred)
	}
	rec = apiCall(t, api, http.MethodGet, "/v1/requests/"+v2.ID, cfTok2, nil)
	var v2Second requestView
	_ = json.Unmarshal(rec.Body.Bytes(), &v2Second)
	if v2Second.Credential != "" {
		t.Fatalf("credential delivered twice!")
	}

	// host-deploy: greennet's effect may ask for it (with its rule's longer
	// token TTL), and nobody else's may.
	gnTok := nbTok("repo:github:ShamrockSystems/infrastructure:schedule:manual", "deploy-greennet", sha2)
	rec = apiCall(t, api, http.MethodPost, "/v1/requests", gnTok, map[string]any{
		"kind": "host-deploy", "target": "greennet", "commit": sha2, "summary": "greennet: 3 package changes", "details": "d",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("host-deploy got %d: %s", rec.Code, rec.Body.String())
	}
	var gv requestView
	_ = json.Unmarshal(rec.Body.Bytes(), &gv)
	s.mu.Lock()
	gotTTL := s.requests[gv.ID].TTL
	s.mu.Unlock()
	if gotTTL != time.Hour {
		t.Fatalf("host-deploy TTL = %s, want 1h", gotTTL)
	}
	rec = apiCall(t, api, http.MethodPost, "/v1/requests", esTok, map[string]any{
		"kind": "host-deploy", "target": "greennet", "commit": sha2, "summary": "s", "details": "d",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("host-deploy by easysmart's effect got %d: %s", rec.Code, rec.Body.String())
	}

	// Unknown kinds such as "notice" are rejected: grants only models OpenBao-backed approvals.
	rec = apiCall(t, api, http.MethodPost, "/v1/requests", cfTok2, map[string]any{
		"kind": "notice", "target": "cloudflare", "commit": sha2, "pr_number": 92,
		"summary": "auto-applied +1 DNS record",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("notice got %d: %s", rec.Code, rec.Body.String())
	}

	// Check OpenBao saw login -> token/create/approved-tofu-cloudflare -> revoke-self.
	joined := strings.Join(*baoCalls, "\n")
	if !strings.Contains(joined, "POST /v1/auth/token/create/approved-tofu-cloudflare") || !strings.Contains(joined, "POST /v1/auth/token/revoke-self") {
		t.Fatalf("unexpected OpenBao calls:\n%s", joined)
	}
}
