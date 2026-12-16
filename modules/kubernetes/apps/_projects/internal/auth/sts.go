package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

type STSTokenClaims struct {
	STSID       string   `json:"sts_id"`
	PrincipalID string   `json:"sub"`
	AssumedRole string   `json:"role"`
	Projects    []string `json:"projects,omitempty"`
	SessionRef  string   `json:"session_ref,omitempty"`
	Exp         int64    `json:"exp"`
	Iat         int64    `json:"iat"`
}

type WorkloadVerifier interface {
	VerifyWorkload(ctx context.Context, rawJWT string) (issuer, subject, azp string, err error)
}

type MultiOIDCVerifier struct {
	verifiers map[string]*oidc.IDTokenVerifier
}

func NewMultiOIDCVerifier(verifiers map[string]*oidc.IDTokenVerifier) *MultiOIDCVerifier {
	return &MultiOIDCVerifier{verifiers: verifiers}
}

func UnverifiedIssuer(raw string) string {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return ""
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var p struct {
		Iss string `json:"iss"`
	}
	if json.Unmarshal(b, &p) != nil {
		return ""
	}
	return strings.TrimRight(p.Iss, "/")
}

func (m *MultiOIDCVerifier) VerifyWorkload(ctx context.Context, rawJWT string) (string, string, string, error) {
	iss := UnverifiedIssuer(rawJWT)
	v, ok := m.verifiers[iss]
	if !ok {
		return "", "", "", fmt.Errorf("untrusted token issuer %q", iss)
	}
	tok, err := v.Verify(ctx, rawJWT)
	if err != nil {
		return "", "", "", err
	}
	var c struct {
		Sub string `json:"sub"`
		Azp string `json:"azp"`
		Typ string `json:"typ"`
	}
	if err := tok.Claims(&c); err != nil {
		return "", "", "", err
	}
	if c.Typ != "" && c.Typ != "Bearer" {
		return "", "", "", fmt.Errorf("unexpected token typ %q", c.Typ)
	}
	return iss, c.Sub, c.Azp, nil
}

type TokenSigner struct {
	key []byte
}

func NewTokenSigner(key []byte) *TokenSigner {
	return &TokenSigner{key: key}
}

func (s *TokenSigner) SignSTS(claims STSTokenClaims) (string, error) {
	return s.signJSON("sts1", claims)
}

func (s *TokenSigner) VerifySTS(tok string, now time.Time) (STSTokenClaims, error) {
	var claims STSTokenClaims
	if err := s.verifyJSON("sts1", tok, &claims); err != nil {
		return STSTokenClaims{}, err
	}
	if now.Unix() >= claims.Exp {
		return STSTokenClaims{}, errors.New("sts token expired")
	}
	return claims, nil
}

func (s *TokenSigner) signJSON(prefix string, v any) (string, error) {
	if len(s.key) < 16 {
		return "", errors.New("signing key not initialized")
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(b)
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(prefix))
	mac.Write([]byte{'.'})
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return prefix + "." + payload + "." + sig, nil
}

func (s *TokenSigner) verifyJSON(prefix, tok string, dst any) error {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] != prefix {
		return errors.New("malformed token")
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return errors.New("malformed signature")
	}
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(parts[0]))
	mac.Write([]byte{'.'})
	mac.Write([]byte(parts[1]))
	wantSig := mac.Sum(nil)
	if !hmac.Equal(gotSig, wantSig) {
		return errors.New("invalid token signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return errors.New("malformed payload")
	}
	return json.Unmarshal(raw, dst)
}
