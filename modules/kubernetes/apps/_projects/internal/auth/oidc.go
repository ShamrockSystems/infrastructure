package auth

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const SessionCookieName = "shamrock_projects_session"

type WebSessionClaims struct {
	PrincipalID string `json:"pid"`
	Issuer      string `json:"iss"`
	Subject     string `json:"sub"`
	DisplayName string `json:"name"`
	CSRF        string `json:"csrf"`
	Exp         int64  `json:"exp"`
}

type pendingLogin struct {
	verifier string
	nonce    string
	returnTo string
	created  time.Time
}

type OIDCWeb struct {
	publicURL        string
	clientID         string
	clientSecretFile string
	authURL          string
	tokenURL         string
	idVerify         *oidc.IDTokenVerifier
	signer           *TokenSigner

	mu     sync.Mutex
	logins map[string]pendingLogin
}

func NewOIDCWeb(publicURL, clientID, clientSecretFile, authURL, tokenURL string, idVerify *oidc.IDTokenVerifier, signer *TokenSigner) *OIDCWeb {
	return &OIDCWeb{
		publicURL:        strings.TrimRight(publicURL, "/"),
		clientID:         clientID,
		clientSecretFile: clientSecretFile,
		authURL:          authURL,
		tokenURL:         tokenURL,
		idVerify:         idVerify,
		signer:           signer,
		logins:           make(map[string]pendingLogin),
	}
}

func (o *OIDCWeb) oauthConfig() (oauth2.Config, error) {
	secret := ""
	if o.clientSecretFile != "" {
		b, err := os.ReadFile(o.clientSecretFile)
		if err != nil {
			return oauth2.Config{}, err
		}
		secret = strings.TrimSpace(string(b))
	}
	return oauth2.Config{
		ClientID:     o.clientID,
		ClientSecret: secret,
		Endpoint: oauth2.Endpoint{
			AuthURL:   o.authURL,
			TokenURL:  o.tokenURL,
			AuthStyle: oauth2.AuthStyleInParams,
		},
		RedirectURL: o.publicURL + "/auth/callback",
		Scopes:      []string{oidc.ScopeOpenID, "profile", "email"},
	}, nil
}

func randToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (o *OIDCWeb) StartLogin(w http.ResponseWriter, r *http.Request) {
	cfg, err := o.oauthConfig()
	if err != nil {
		http.Error(w, "OIDC client secret not ready yet; retry in a few seconds", http.StatusServiceUnavailable)
		return
	}
	state := randToken(24)
	nonce := randToken(24)
	verifier := oauth2.GenerateVerifier()
	returnTo := r.URL.Query().Get("return_to")
	if !strings.HasPrefix(returnTo, "/") || strings.HasPrefix(returnTo, "//") {
		returnTo = "/"
	}

	now := time.Now()
	o.mu.Lock()
	for k, v := range o.logins {
		if now.Sub(v.created) > 15*time.Minute {
			delete(o.logins, k)
		}
	}
	o.logins[state] = pendingLogin{
		verifier: verifier,
		nonce:    nonce,
		returnTo: returnTo,
		created:  now,
	}
	o.mu.Unlock()

	url := cfg.AuthCodeURL(
		state,
		oauth2.AccessTypeOnline,
		oauth2.S256ChallengeOption(verifier),
		oidc.Nonce(nonce),
	)
	http.Redirect(w, r, url, http.StatusFound)
}

type CallbackResult struct {
	Subject     string
	DisplayName string
	ReturnTo    string
}

func (o *OIDCWeb) HandleCallback(r *http.Request) (CallbackResult, error) {
	if errMsg := r.URL.Query().Get("error"); errMsg != "" {
		return CallbackResult{}, errors.New(errMsg)
	}
	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	if state == "" || code == "" {
		return CallbackResult{}, errors.New("missing state or code")
	}
	o.mu.Lock()
	pending, ok := o.logins[state]
	delete(o.logins, state)
	o.mu.Unlock()
	if !ok || time.Since(pending.created) > 15*time.Minute {
		return CallbackResult{}, errors.New("login state expired")
	}

	cfg, err := o.oauthConfig()
	if err != nil {
		return CallbackResult{}, err
	}
	tok, err := cfg.Exchange(r.Context(), code, oauth2.VerifierOption(pending.verifier))
	if err != nil {
		return CallbackResult{}, err
	}
	rawID, _ := tok.Extra("id_token").(string)
	if rawID == "" {
		return CallbackResult{}, errors.New("missing id_token")
	}
	idTok, err := o.idVerify.Verify(r.Context(), rawID)
	if err != nil {
		return CallbackResult{}, err
	}
	if idTok.Nonce != pending.nonce {
		return CallbackResult{}, errors.New("nonce mismatch")
	}
	var claims struct {
		Name              string `json:"name"`
		PreferredUsername string `json:"preferred_username"`
		Email             string `json:"email"`
	}
	_ = idTok.Claims(&claims)
	display := claims.PreferredUsername
	if display == "" {
		display = claims.Name
	}
	if display == "" {
		display = claims.Email
	}
	if display == "" {
		display = idTok.Subject
	}
	return CallbackResult{
		Subject:     idTok.Subject,
		DisplayName: display,
		ReturnTo:    pending.returnTo,
	}, nil
}

func (o *OIDCWeb) IssueCookie(w http.ResponseWriter, r *http.Request, principalID, issuer, subject, displayName string) error {
	claims := WebSessionClaims{
		PrincipalID: principalID,
		Issuer:      issuer,
		Subject:     subject,
		DisplayName: displayName,
		CSRF:        randToken(18),
		Exp:         time.Now().Add(12 * time.Hour).Unix(),
	}
	signed, err := o.signer.signJSON("web1", claims)
	if err != nil {
		return err
	}
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || strings.HasPrefix(o.publicURL, "https://")
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    signed,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int((12 * time.Hour).Seconds()),
	})
	return nil
}

func (o *OIDCWeb) ClearCookie(w http.ResponseWriter, r *http.Request) {
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || strings.HasPrefix(o.publicURL, "https://")
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

func (o *OIDCWeb) ReadCookie(r *http.Request) (WebSessionClaims, error) {
	c, err := r.Cookie(SessionCookieName)
	if err != nil || c.Value == "" {
		return WebSessionClaims{}, errors.New("no session cookie")
	}
	var claims WebSessionClaims
	if err := o.signer.verifyJSON("web1", c.Value, &claims); err != nil {
		return WebSessionClaims{}, err
	}
	if time.Now().Unix() >= claims.Exp {
		return WebSessionClaims{}, errors.New("session expired")
	}
	return claims, nil
}
