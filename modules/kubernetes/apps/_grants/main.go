// grants: agents ask for elevated access, the operator approves it in a
// browser, and OpenBao signs it as the operator. See ../grants.nix for the
// design; this file is the service.
//
// Two listeners:
//
//	UI  (GRANTS_UI_LISTEN, public through the ingress Gateway and Access)
//	    /            pending requests
//	    /r/<id>      one request: approve (with a TTL no longer than asked) or deny
//	    /auth/callback
//	API (GRANTS_API_LISTEN, in-cluster only: herdr reaches it by its Service)
//	    POST /v1/requests        {kind, target, ttl, reason} -> {id, url, ...}
//	    GET  /v1/requests/<id>   status; the credential once, when approved
//
// Agents authenticate with a Keycloak access token whose aud includes the
// client id and whose azp is one of GRANTS_REQUESTERS. The operator logs in
// with the authorization code flow (PKCE, max_age), and approving logs into
// OpenBao with the operator's own access token: the service holds no
// signing power of its own, and OpenBao's role admits only the operator's
// `sub`. Everything is in memory: a restart forgets pending requests, and
// agents ask again.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	pendingFor    = time.Hour        // an unanswered request expires
	collectFor    = 30 * time.Minute // an approved credential waits this long for its agent
	forgetAfter   = 24 * time.Hour   // finished requests stay listed this long
	loginFor      = 10 * time.Minute // a login must come back within this
	freshFor      = 15 * time.Minute // approving needs a passkey login this recent
	maxPending    = 10               // per requester
	maxReason     = 500
	sessionCookie = "__Host-grants"
	loginCookie   = "__Host-grants-login"
)

type config struct {
	uiListen, apiListen string
	publicURL           string
	issuer              string // public; `iss` and the browser's authorize endpoint
	keycloakInternal    string // in-cluster base URL: token endpoint and JWKS
	clientID            string
	operatorSub         string
	requesters          []string
	maxAge              int // seconds, sent as max_age
	baoAddr             string
	baoRole             string // keycloak jwt role the operator's token logs into
	baoAuthPath         string
	sshMount, sshRole   string
	sshHosts            []string
	sshPublicKey        string
	k8sCluster          string
	k8sMount, k8sRole   string
	k8sNamespace        string
	discordFile         string // optional: a file holding a Discord webhook URL
}

func env(name string) string {
	v := os.Getenv(name)
	if v == "" {
		fmt.Fprintf(os.Stderr, "grants: %s is not set\n", name)
		os.Exit(2)
	}
	return v
}

func envList(name string) []string {
	var out []string
	for _, s := range strings.Split(env(name), ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func loadConfig() config {
	maxAge, err := strconv.Atoi(env("GRANTS_MAX_AGE"))
	if err != nil || maxAge <= 0 {
		fmt.Fprintln(os.Stderr, "grants: GRANTS_MAX_AGE must be a positive number of seconds")
		os.Exit(2)
	}
	return config{
		uiListen:         env("GRANTS_UI_LISTEN"),
		apiListen:        env("GRANTS_API_LISTEN"),
		publicURL:        strings.TrimRight(env("GRANTS_PUBLIC_URL"), "/"),
		issuer:           env("GRANTS_ISSUER"),
		keycloakInternal: strings.TrimRight(env("GRANTS_KEYCLOAK_INTERNAL"), "/"),
		clientID:         env("GRANTS_CLIENT_ID"),
		operatorSub:      env("GRANTS_OPERATOR_SUB"),
		requesters:       envList("GRANTS_REQUESTERS"),
		maxAge:           maxAge,
		baoAddr:          strings.TrimRight(env("GRANTS_BAO_ADDR"), "/"),
		baoRole:          env("GRANTS_BAO_ROLE"),
		baoAuthPath:      env("GRANTS_BAO_AUTH_PATH"),
		sshMount:         env("GRANTS_SSH_MOUNT"),
		sshRole:          env("GRANTS_SSH_ROLE"),
		sshHosts:         envList("GRANTS_SSH_HOSTS"),
		sshPublicKey:     env("GRANTS_SSH_PUBLIC_KEY"),
		k8sCluster:       env("GRANTS_K8S_CLUSTER"),
		k8sMount:         env("GRANTS_K8S_MOUNT"),
		k8sRole:          env("GRANTS_K8S_ROLE"),
		k8sNamespace:     env("GRANTS_K8S_NAMESPACE"),
		discordFile:      os.Getenv("GRANTS_DISCORD_WEBHOOK_FILE"),
	}
}

// ── State

type request struct {
	ID        string
	Requester string
	Kind      string // "ssh" or "k8s"
	Target    string // host or cluster
	TTL       time.Duration
	Reason    string
	Created   time.Time
	Status    string // pending, approved, delivered, denied, expired
	Decider   string
	Decided   time.Time
	Granted   time.Duration
	Until     time.Time // when the credential stops working
	cred      string    // never rendered; handed to the requester once
}

type session struct {
	sub, name   string
	accessToken string
	accessUntil time.Time
	authTime    time.Time
	csrf        string
}

type pendingLogin struct {
	verifier, nonce, returnTo string
	created                   time.Time
}

type server struct {
	cfg        config
	oauth      oauth2.Config
	idVerify   *oidc.IDTokenVerifier
	tokVerify  *oidc.IDTokenVerifier // agents' access tokens: same checks, then typ and azp
	httpClient *http.Client
	discord    *discord

	mu       sync.Mutex
	requests map[string]*request
	sessions map[string]*session
	logins   map[string]*pendingLogin
}

func randomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

func (s *server) janitor() {
	for range time.Tick(time.Minute) {
		now := time.Now()
		s.mu.Lock()
		for id, r := range s.requests {
			switch {
			case r.Status == "pending" && now.Sub(r.Created) > pendingFor:
				r.Status, r.Decided = "expired", now
				slog.Info("request expired", "id", id)
				s.discord.notify(r, "Expired unanswered.")
			case r.Status == "approved" && now.Sub(r.Decided) > collectFor:
				r.Status, r.cred, r.Decided = "expired", "", now
				slog.Info("approved credential never collected", "id", id)
				s.discord.notify(r, "Approved but never collected; dropped.")
			case (r.Status == "denied" || r.Status == "delivered" || r.Status == "expired") && now.Sub(r.Decided) > forgetAfter:
				delete(s.requests, id)
			}
		}
		for id, se := range s.sessions {
			if now.After(se.accessUntil) {
				delete(s.sessions, id)
			}
		}
		for st, l := range s.logins {
			if now.Sub(l.created) > loginFor {
				delete(s.logins, st)
			}
		}
		s.mu.Unlock()
	}
}

// ── Policy: what may be asked for

func (s *server) checkAsk(kind, target string, ttl time.Duration) error {
	switch kind {
	case "ssh":
		if !slices.Contains(s.cfg.sshHosts, target) {
			return fmt.Errorf("no grants for host %q (hosts: %s)", target, strings.Join(s.cfg.sshHosts, ", "))
		}
		if ttl < time.Minute {
			return errors.New("ttl is at least 1m")
		}
	case "k8s":
		if target != s.cfg.k8sCluster {
			return fmt.Errorf("no grants for cluster %q (clusters: %s)", target, s.cfg.k8sCluster)
		}
		// The API server issues no service-account token for less.
		if ttl < 10*time.Minute {
			return errors.New("ttl is at least 10m for a cluster")
		}
	default:
		return errors.New(`kind is "ssh" or "k8s"`)
	}
	if ttl > 12*time.Hour {
		return errors.New("ttl is at most 12h")
	}
	return nil
}

func describe(r *request) string {
	if r.Kind == "ssh" {
		return fmt.Sprintf("SSH as shamrock (wheel, passwordless sudo) on %s", r.Target)
	}
	return fmt.Sprintf("cluster-admin on the %s cluster", r.Target)
}

// ── API (agents)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// agent returns the requester (azp) of a valid agent token, or "".
func (s *server) agent(r *http.Request) (string, error) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return "", errors.New("no bearer token")
	}
	tok, err := s.tokVerify.Verify(r.Context(), raw)
	if err != nil {
		return "", err
	}
	var c struct {
		Azp string `json:"azp"`
		Typ string `json:"typ"`
	}
	if err := tok.Claims(&c); err != nil {
		return "", err
	}
	if c.Typ != "Bearer" {
		return "", errors.New("not an access token")
	}
	if !slices.Contains(s.cfg.requesters, c.Azp) {
		return "", fmt.Errorf("client %q may not ask for grants", c.Azp)
	}
	return c.Azp, nil
}

type requestView struct {
	ID         string `json:"id"`
	URL        string `json:"url"`
	Status     string `json:"status"`
	Kind       string `json:"kind"`
	Target     string `json:"target"`
	TTL        string `json:"ttl"`
	Granted    string `json:"granted_ttl,omitempty"`
	Reason     string `json:"reason"`
	ExpiresAt  string `json:"pending_until,omitempty"`
	ValidUntil string `json:"valid_until,omitempty"`
	Credential string `json:"credential,omitempty"`
}

func (s *server) view(r *request) requestView {
	v := requestView{
		ID: r.ID, URL: s.cfg.publicURL + "/r/" + r.ID, Status: r.Status,
		Kind: r.Kind, Target: r.Target, TTL: r.TTL.String(), Reason: r.Reason,
	}
	if r.Status == "pending" {
		v.ExpiresAt = r.Created.Add(pendingFor).UTC().Format(time.RFC3339)
	}
	if r.Granted > 0 {
		v.Granted = r.Granted.String()
		v.ValidUntil = r.Until.UTC().Format(time.RFC3339)
	}
	return v
}

func (s *server) apiCreate(w http.ResponseWriter, r *http.Request) {
	who, err := s.agent(r)
	if err != nil {
		slog.Warn("api: refused", "err", err, "remote", r.RemoteAddr)
		apiError(w, http.StatusUnauthorized, err.Error())
		return
	}
	var body struct {
		Kind, Target, TTL, Reason string
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		apiError(w, http.StatusBadRequest, "body: "+err.Error())
		return
	}
	ttl, err := time.ParseDuration(body.TTL)
	if err != nil {
		apiError(w, http.StatusBadRequest, "ttl: "+err.Error())
		return
	}
	body.Reason = strings.TrimSpace(body.Reason)
	if body.Reason == "" || len(body.Reason) > maxReason {
		apiError(w, http.StatusBadRequest, fmt.Sprintf("reason: say why, in at most %d bytes", maxReason))
		return
	}
	if err := s.checkAsk(body.Kind, body.Target, ttl); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	n := 0
	for _, q := range s.requests {
		if q.Requester == who && q.Status == "pending" {
			n++
		}
	}
	if n >= maxPending {
		s.mu.Unlock()
		apiError(w, http.StatusTooManyRequests, "too many pending requests")
		return
	}
	q := &request{
		ID: randomID(15), Requester: who, Kind: body.Kind, Target: body.Target,
		TTL: ttl, Reason: body.Reason, Created: time.Now(), Status: "pending",
	}
	s.requests[q.ID] = q
	v := s.view(q)
	s.discord.notify(q, "")
	s.mu.Unlock()
	slog.Info("request", "id", q.ID, "requester", who, "kind", q.Kind, "target", q.Target, "ttl", ttl.String(), "reason", q.Reason)
	writeJSON(w, http.StatusCreated, v)
}

func (s *server) apiGet(w http.ResponseWriter, r *http.Request) {
	who, err := s.agent(r)
	if err != nil {
		apiError(w, http.StatusUnauthorized, err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.requests[r.PathValue("id")]
	if !ok || q.Requester != who {
		apiError(w, http.StatusNotFound, "no such request")
		return
	}
	cred := ""
	if q.Status == "approved" {
		// Handed over once, then forgotten.
		cred, q.cred, q.Status = q.cred, "", "delivered"
		slog.Info("delivered", "id", q.ID, "requester", who)
		s.discord.notify(q, "")
	}
	v := s.view(q)
	v.Credential = cred
	writeJSON(w, http.StatusOK, v)
}

// ── UI (the operator)

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		// same-origin, not no-referrer: under no-referrer browsers send
		// `Origin: null` with a form POST (Fetch spec), which the approve
		// check below refused (2026-12-15, the first real approval).
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		h.ServeHTTP(w, r)
	})
}

func (s *server) currentSession(r *http.Request) *session {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	se := s.sessions[c.Value]
	if se == nil || time.Now().After(se.accessUntil) {
		return nil
	}
	return se
}

// login sends the browser to Keycloak, to come back to returnTo.
func (s *server) login(w http.ResponseWriter, r *http.Request, returnTo string) {
	state, nonce, verifier := randomID(20), randomID(20), oauth2.GenerateVerifier()
	s.mu.Lock()
	s.logins[state] = &pendingLogin{verifier: verifier, nonce: nonce, returnTo: returnTo, created: time.Now()}
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name: loginCookie, Value: state, Path: "/", MaxAge: int(loginFor.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, s.oauth.AuthCodeURL(state,
		oauth2.S256ChallengeOption(verifier),
		oidc.Nonce(nonce),
		oauth2.SetAuthURLParam("max_age", strconv.Itoa(s.cfg.maxAge)),
	), http.StatusFound)
}

func (s *server) callback(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	c, err := r.Cookie(loginCookie)
	if err != nil || state == "" || subtle.ConstantTimeCompare([]byte(c.Value), []byte(state)) != 1 {
		http.Error(w, "login state mismatch: start again from the request's link", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: loginCookie, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true})
	s.mu.Lock()
	l := s.logins[state]
	delete(s.logins, state)
	s.mu.Unlock()
	if l == nil || time.Since(l.created) > loginFor {
		http.Error(w, "login expired: start again from the request's link", http.StatusBadRequest)
		return
	}
	if e := r.URL.Query().Get("error"); e != "" {
		http.Error(w, "Keycloak: "+e+": "+r.URL.Query().Get("error_description"), http.StatusForbidden)
		return
	}
	ctx := oidc.ClientContext(r.Context(), s.httpClient)
	tok, err := s.oauth.Exchange(ctx, r.URL.Query().Get("code"), oauth2.VerifierOption(l.verifier))
	if err != nil {
		slog.Warn("code exchange failed", "err", err)
		http.Error(w, "login failed", http.StatusForbidden)
		return
	}
	rawID, _ := tok.Extra("id_token").(string)
	id, err := s.idVerify.Verify(ctx, rawID)
	if err != nil {
		slog.Warn("bad id token", "err", err)
		http.Error(w, "login failed", http.StatusForbidden)
		return
	}
	var claims struct {
		Nonce    string `json:"nonce"`
		AuthTime int64  `json:"auth_time"`
		Name     string `json:"preferred_username"`
	}
	if err := id.Claims(&claims); err != nil || claims.Nonce != l.nonce {
		http.Error(w, "login failed (nonce)", http.StatusForbidden)
		return
	}
	authTime := time.Unix(claims.AuthTime, 0)
	if time.Since(authTime) > time.Duration(s.cfg.maxAge+60)*time.Second {
		http.Error(w, "login is not fresh enough", http.StatusForbidden)
		return
	}
	if id.Subject != s.cfg.operatorSub {
		slog.Warn("login by someone other than the operator", "sub", id.Subject, "name", claims.Name)
		http.Error(w, "only the operator approves grants", http.StatusForbidden)
		return
	}
	sid := randomID(32)
	s.mu.Lock()
	s.sessions[sid] = &session{
		sub: id.Subject, name: claims.Name, accessToken: tok.AccessToken,
		accessUntil: tok.Expiry, authTime: authTime, csrf: randomID(20),
	}
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: sid, Path: "/", Expires: tok.Expiry,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	slog.Info("operator logged in", "name", claims.Name)
	http.Redirect(w, r, l.returnTo, http.StatusFound)
}

var page = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}}</title>
<style>
body{font:16px/1.45 system-ui,sans-serif;max-width:40em;margin:1.5em auto;padding:0 1em;color:#111}
dt{font-weight:600;margin-top:.6em}dd{margin:0}
.reason{white-space:pre-wrap;background:#f4f4f4;padding:.5em;border-radius:4px}
button{font-size:1.05em;padding:.5em 1.2em;margin:.8em .6em 0 0;border-radius:4px;border:1px solid #888}
.ok{background:#1a7f37;color:#fff;border-color:#1a7f37}.no{background:#fff}
.status{font-weight:600}.warn{color:#9a6700}
@media(prefers-color-scheme:dark){body{background:#111;color:#eee}.reason{background:#222}.no{background:#222;color:#eee}}
</style></head><body>
<h1>{{.Title}}</h1>
{{with .Message}}<p class="status">{{.}}</p>{{end}}
{{with .Request}}
<dl>
<dt>Grant</dt><dd>{{$.What}}</dd>
<dt>Asked by</dt><dd>{{.Requester}}, {{.Created.UTC.Format "2006-01-02 15:04:05"}} UTC</dd>
<dt>Duration asked</dt><dd>{{.TTL}}</dd>
<dt>Reason</dt><dd class="reason">{{.Reason}}</dd>
<dt>Status</dt><dd class="status">{{.Status}}{{if .Decider}} ({{.Decider}}, {{.Decided.UTC.Format "15:04:05"}} UTC){{end}}{{if .Granted}}, for {{.Granted}}, until {{.Until.UTC.Format "15:04"}} UTC{{end}}</dd>
</dl>
{{if eq .Status "pending"}}
<form method="post" action="/r/{{.ID}}">
<input type="hidden" name="csrf" value="{{$.CSRF}}">
<label>Grant for <select name="ttl">{{range $.TTLs}}<option>{{.}}</option>{{end}}</select></label><br>
<button class="ok" name="action" value="approve">Approve</button>
<button class="no" name="action" value="deny">Deny</button>
</form>
{{end}}
{{end}}
{{with .List}}<ul>{{range .}}<li><a href="/r/{{.ID}}">{{.Kind}} {{.Target}}, {{.TTL}}</a>: {{.Reason}}</li>{{end}}</ul>{{end}}
{{if .Empty}}<p>No pending requests.</p>{{end}}
</body></html>`))

type pageData struct {
	Title, Message, What, CSRF string
	Request                    *request
	TTLs                       []string
	List                       []*request
	Empty                      bool
}

func render(w http.ResponseWriter, code int, d pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_ = page.Execute(w, d)
}

func ttlChoices(r *request) []string {
	min := time.Minute
	if r.Kind == "k8s" {
		min = 10 * time.Minute
	}
	out := []string{r.TTL.String()}
	steps := []time.Duration{8 * time.Hour, 4 * time.Hour, 2 * time.Hour, time.Hour, 30 * time.Minute, 15 * time.Minute, 10 * time.Minute}
	for _, d := range steps {
		if d < r.TTL && d >= min {
			out = append(out, d.String())
		}
	}
	return out
}

func (s *server) index(w http.ResponseWriter, r *http.Request) {
	if s.currentSession(r) == nil {
		s.login(w, r, "/")
		return
	}
	s.mu.Lock()
	var list []*request
	for _, q := range s.requests {
		if q.Status == "pending" {
			c := *q
			list = append(list, &c)
		}
	}
	s.mu.Unlock()
	slices.SortFunc(list, func(a, b *request) int { return a.Created.Compare(b.Created) })
	render(w, http.StatusOK, pageData{Title: "Pending grants", List: list, Empty: len(list) == 0})
}

func (s *server) show(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	se := s.currentSession(r)
	if se == nil {
		s.login(w, r, "/r/"+url.PathEscape(id))
		return
	}
	s.mu.Lock()
	q, ok := s.requests[id]
	var c request
	if ok {
		c = *q
	}
	s.mu.Unlock()
	if !ok {
		render(w, http.StatusNotFound, pageData{Title: "No such request", Message: "It expired, or the service restarted since; the agent can ask again."})
		return
	}
	render(w, http.StatusOK, pageData{Title: "Grant request", What: describe(&c), Request: &c, CSRF: se.csrf, TTLs: ttlChoices(&c)})
}

func (s *server) decide(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	se := s.currentSession(r)
	if se == nil {
		s.login(w, r, "/r/"+url.PathEscape(id))
		return
	}
	if o := r.Header.Get("Origin"); o != "" && o != s.cfg.publicURL {
		slog.Warn("cross-origin form", "origin", o, "id", id)
		http.Error(w, "cross-origin form", http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(se.csrf)) != 1 {
		http.Error(w, "stale form: reload the page", http.StatusForbidden)
		return
	}
	action := r.PostForm.Get("action")

	s.mu.Lock()
	q, ok := s.requests[id]
	if !ok || q.Status != "pending" {
		s.mu.Unlock()
		http.Redirect(w, r, "/r/"+url.PathEscape(id), http.StatusSeeOther)
		return
	}
	if action == "deny" {
		q.Status, q.Decider, q.Decided = "denied", se.name, time.Now()
		s.discord.notify(q, "")
		s.mu.Unlock()
		slog.Info("denied", "id", id, "by", se.name)
		http.Redirect(w, r, "/r/"+url.PathEscape(id), http.StatusSeeOther)
		return
	}
	if action != "approve" {
		s.mu.Unlock()
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	ttl, err := time.ParseDuration(r.PostForm.Get("ttl"))
	if err != nil || ttl > q.TTL || s.checkAsk(q.Kind, q.Target, ttl) != nil {
		s.mu.Unlock()
		http.Error(w, "bad duration", http.StatusBadRequest)
		return
	}
	// Approving needs a recent passkey login, not only a live session.
	if time.Since(se.authTime) > freshFor || time.Until(se.accessUntil) < 20*time.Second {
		if c, err := r.Cookie(sessionCookie); err == nil {
			delete(s.sessions, c.Value)
		}
		s.mu.Unlock()
		s.login(w, r, "/r/"+url.PathEscape(id))
		return
	}
	q.Status = "signing" // no second approval while this one runs
	kind, target := q.Kind, q.Target
	s.mu.Unlock()

	cred, err := s.sign(r.Context(), se, kind, target, id, ttl)

	s.mu.Lock()
	if err != nil {
		q.Status = "pending"
		c := *q
		s.discord.notify(q, "Approval failed: OpenBao refused ("+err.Error()+").")
		s.mu.Unlock()
		slog.Error("signing failed", "id", id, "err", err)
		render(w, http.StatusBadGateway, pageData{Title: "Grant request", Message: "OpenBao refused: " + err.Error(), What: describe(&c), Request: &c, CSRF: se.csrf, TTLs: ttlChoices(&c)})
		return
	}
	now := time.Now()
	q.Status, q.Decider, q.Decided, q.Granted, q.Until, q.cred = "approved", se.name, now, ttl, now.Add(ttl), cred
	s.discord.notify(q, "")
	s.mu.Unlock()
	slog.Info("approved", "id", id, "by", se.name, "kind", kind, "target", target, "ttl", ttl.String())
	http.Redirect(w, r, "/r/"+url.PathEscape(id), http.StatusSeeOther)
}

// ── OpenBao, as the operator

func (s *server) bao(ctx context.Context, token, path string, body any, out any) error {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.baoAddr+"/v1/"+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		var e struct{ Errors []string }
		_ = json.Unmarshal(data, &e)
		return fmt.Errorf("%s: %d %s", path, resp.StatusCode, strings.Join(e.Errors, "; "))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (s *server) sign(ctx context.Context, se *session, kind, target, id string, ttl time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var login struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		}
	}
	err := s.bao(ctx, "", "auth/"+s.cfg.baoAuthPath+"/login", map[string]string{"role": s.cfg.baoRole, "jwt": se.accessToken}, &login)
	if err != nil {
		return "", err
	}
	tok := login.Auth.ClientToken
	defer func() {
		if err := s.bao(context.Background(), tok, "auth/token/revoke-self", map[string]string{}, nil); err != nil {
			slog.Warn("revoke-self failed", "err", err)
		}
	}()
	var out struct {
		Data map[string]any
	}
	switch kind {
	case "ssh":
		err = s.bao(ctx, tok, s.cfg.sshMount+"/sign/"+s.cfg.sshRole, map[string]string{
			"public_key":       s.cfg.sshPublicKey,
			"valid_principals": "agent-ops-" + target,
			"cert_type":        "user",
			"ttl":              ttl.String(),
			"key_id":           fmt.Sprintf("agent-grant:%s:%s:%s", target, id, se.name),
		}, &out)
		if err != nil {
			return "", err
		}
		cert, _ := out.Data["signed_key"].(string)
		if cert == "" {
			return "", errors.New("no signed_key in OpenBao's answer")
		}
		return strings.TrimSpace(cert), nil
	case "k8s":
		err = s.bao(ctx, tok, s.cfg.k8sMount+"/creds/"+s.cfg.k8sRole, map[string]string{
			"kubernetes_namespace": s.cfg.k8sNamespace,
			"ttl":                  ttl.String(),
		}, &out)
		if err != nil {
			return "", err
		}
		t, _ := out.Data["service_account_token"].(string)
		if t == "" {
			return "", errors.New("no service_account_token in OpenBao's answer")
		}
		return t, nil
	}
	return "", errors.New("unknown kind")
}

// ── main

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	cfg := loadConfig()
	httpClient := &http.Client{Timeout: 30 * time.Second}
	ctx := oidc.ClientContext(context.Background(), httpClient)
	// The same realm, by the in-cluster Service: `iss` stays the public URL.
	realm := cfg.keycloakInternal + "/realms/" + lastSegment(cfg.issuer)
	provider := (&oidc.ProviderConfig{
		IssuerURL:  cfg.issuer,
		AuthURL:    cfg.issuer + "/protocol/openid-connect/auth",
		TokenURL:   realm + "/protocol/openid-connect/token",
		JWKSURL:    realm + "/protocol/openid-connect/certs",
		Algorithms: []string{oidc.RS256},
	}).NewProvider(ctx)
	s := &server{
		cfg: cfg,
		oauth: oauth2.Config{
			ClientID:    cfg.clientID,
			Endpoint:    oauth2.Endpoint{AuthURL: provider.Endpoint().AuthURL, TokenURL: provider.Endpoint().TokenURL, AuthStyle: oauth2.AuthStyleInParams},
			RedirectURL: cfg.publicURL + "/auth/callback",
			Scopes:      []string{oidc.ScopeOpenID, "profile"},
		},
		idVerify:   provider.Verifier(&oidc.Config{ClientID: cfg.clientID}),
		tokVerify:  provider.Verifier(&oidc.Config{ClientID: cfg.clientID}),
		httpClient: httpClient,
		discord:    newDiscord(cfg.discordFile, cfg.publicURL),
		requests:   map[string]*request{},
		sessions:   map[string]*session{},
		logins:     map[string]*pendingLogin{},
	}
	go s.janitor()

	health := func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok\n") }

	ui := http.NewServeMux()
	ui.HandleFunc("GET /{$}", s.index)
	ui.HandleFunc("GET /r/{id}", s.show)
	ui.HandleFunc("POST /r/{id}", s.decide)
	ui.HandleFunc("GET /auth/callback", s.callback)
	ui.HandleFunc("GET /healthz", health)

	api := http.NewServeMux()
	api.HandleFunc("POST /v1/requests", s.apiCreate)
	api.HandleFunc("GET /v1/requests/{id}", s.apiGet)
	api.HandleFunc("GET /healthz", health)

	errs := make(chan error, 2)
	go func() {
		srv := &http.Server{Addr: cfg.uiListen, Handler: securityHeaders(ui), ReadHeaderTimeout: 10 * time.Second}
		errs <- srv.ListenAndServe()
	}()
	go func() {
		srv := &http.Server{Addr: cfg.apiListen, Handler: api, ReadHeaderTimeout: 10 * time.Second}
		errs <- srv.ListenAndServe()
	}()
	slog.Info("listening", "ui", cfg.uiListen, "api", cfg.apiListen, "public", cfg.publicURL)
	err := <-errs
	slog.Error("server stopped", "err", err)
	os.Exit(1)
}

func lastSegment(u string) string {
	i := strings.LastIndex(u, "/")
	return u[i+1:]
}
