// Package redact scrubs credentials from text that leaves the runner or is
// stored by the server (terminal tails, abandon messages, and RunActivity
// snapshots). Best effort: it catches the shapes agents tend to print
// (bearer tokens, GitHub and API keys, JWTs, age and PEM private keys,
// key=value secrets, Vault/OpenBao tokens, AWS access keys, URL userinfo,
// Authorization/Cookie headers, exported env secrets, Cloudflare tokens) and
// falls back to redacting unbroken high-entropy base64-ish tokens. The runner
// runs it before anything leaves herdr; the server runs it again on ingest.
package redact

import (
	"regexp"
	"strings"

	"shamrock.systems/projects/internal/model"
)

var patterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?(-----END [A-Z ]*PRIVATE KEY-----|$)`), "[redacted private key]"},
	{regexp.MustCompile(`AGE-SECRET-KEY-1[0-9A-Z]+`), "[redacted age key]"},
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), "[redacted jwt]"},
	{regexp.MustCompile(`\b(gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`), "[redacted github token]"},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`), "[redacted api key]"},
	{regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{12,}`), "${1}[redacted]"},
	{regexp.MustCompile(`(?i)\b((?:password|passwd|secret|token|api[_-]?key|access[_-]?key)["']?\s*[:=]\s*["']?)[^\s"']{6,}`), "${1}[redacted]"},
	// OpenBao and Vault tokens: hvs./hvb. service and batch tokens, and
	// legacy s.<24+ chars> service tokens.
	{regexp.MustCompile(`\b(?:hvs\.|hvb\.)[A-Za-z0-9_-]{16,}`), "[redacted vault token]"},
	{regexp.MustCompile(`\bs\.[A-Za-z0-9]{24,}`), "[redacted vault token]"},
	// AWS access key IDs.
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), "[redacted aws key]"},
	// Credentials in URLs (https://user:pass@host).
	{regexp.MustCompile(`(https?://)[^/\s:@]+:[^/\s@]+@`), "${1}[redacted]@"},
	// Git's x-access-token credential, standalone (URLs are caught above).
	{regexp.MustCompile(`(?i)(\bx-access-token\s*[:=]\s*)[^\s"']+`), "${1}[redacted]"},
	// Authorization and Cookie headers, quoted or bare.
	{regexp.MustCompile(`(?i)\b((?:proxy-)?authorization\s*:\s*)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\r\n]+)`), "${1}[redacted]"},
	{regexp.MustCompile(`(?i)\b((?:set-)?cookie\s*:\s*)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\r\n]+)`), "${1}[redacted]"},
	// Env-style secret assignments: export FOO_TOKEN=... or FOO_TOKEN=...
	{regexp.MustCompile(`(?im)^(\s*(?:export\s+)?[A-Za-z0-9_]*(?:TOKEN|SECRET|PASSWORD|PASSWD|PASSPHRASE|CREDENTIAL|AUTH|KEY)[A-Za-z0-9_]*\s*=\s*["']?)[^\s"']+`), "${1}[redacted]"},
	// Cloudflare-style 40-char tokens, after CF_/CLOUDFLARE.
	{regexp.MustCompile(`(?i)\b((?:CF|CLOUDFLARE)[A-Z0-9_]*\s*[:=]\s*["']?)[A-Za-z0-9_-]{40,}`), "${1}[redacted]"},
}

// highEntropyRe matches an unbroken run of base64/base64url characters. It is
// applied last, after the shaped patterns above, and only rewrites tokens
// that look random enough (and are not nix store hashes or plain hex).
var highEntropyRe = regexp.MustCompile(`[A-Za-z0-9+/=_-]{32,}`)

const redactedSecret = "[redacted secret]"

// Redact scrubs credentials from s.
func Redact(s string) string {
	for _, p := range patterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return redactHighEntropy(s)
}

// RedactActivity scrubs credentials from the free-text fields of a run
// activity snapshot in place. Structured fields (counters, timestamps, enum
// kinds, model/session ids) are left alone.
func RedactActivity(a *model.RunActivity) {
	if a == nil {
		return
	}
	a.StatusMsg = Redact(a.StatusMsg)
	a.LastText = Redact(a.LastText)
	a.Current.Tool = Redact(a.Current.Tool)
	a.Current.Summary = Redact(a.Current.Summary)
	for i := range a.Recent {
		a.Recent[i].Tool = Redact(a.Recent[i].Tool)
		a.Recent[i].Summary = Redact(a.Recent[i].Summary)
	}
}

func redactHighEntropy(s string) string {
	locs := highEntropyRe.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		tok := s[loc[0]:loc[1]]
		repl := tok
		if !skipHighEntropy(s, loc[0], tok) {
			repl = redactedSecret
		}
		b.WriteString(s[last:loc[0]])
		b.WriteString(repl)
		last = loc[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

// skipHighEntropy reports whether a long base64-ish run should be kept: a
// nix store hash (the part right after /nix/store/), plain hex of 40 or 64
// chars (git and nix hashes), or something that doesn't look random enough
// (identifiers, and each part of a path, lack one of upper/lower/digit).
func skipHighEntropy(s string, start int, tok string) bool {
	// The regexp includes '/', so it swallows the whole store path (or the
	// hash after a quote-broken /nix/store/). Neither is a secret.
	if strings.Contains(tok, "/nix/store/") || strings.HasSuffix(s[:start], "/nix/store/") {
		return true
	}
	if (len(tok) == 40 || len(tok) == 64) && isPlainHex(tok) {
		return true
	}
	// A path (projects/infrastructure/wt/INFRA-87) is a run of words, each
	// missing a character class; judged whole it has all three and was
	// redacted, which hid the most common command in every activity
	// summary. Judge each '/'-separated part instead: a random token's
	// parts of 8 or more characters almost always mix all three.
	if strings.Contains(tok, "/") {
		for _, part := range strings.Split(tok, "/") {
			if len(part) >= 8 && mixedClasses(part) {
				return false
			}
		}
		return true
	}
	return !mixedClasses(tok)
}

// mixedClasses reports whether s has a lower-case letter, an upper-case
// letter and a digit.
func mixedClasses(s string) bool {
	var lower, upper, digit bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= '0' && c <= '9':
			digit = true
		}
	}
	return lower && upper && digit
}

func isPlainHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return len(s) > 0
}
