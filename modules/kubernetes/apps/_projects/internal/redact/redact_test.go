package redact

import (
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
)

// testFixture is a synthetic transcript snippet with one synthetic secret in
// each shape the redactor must catch. None of these values is a real
// credential.
const testFixture = `Authorization: Bearer abcdefghijklmnopqrstuvwxyz123456
Cookie: session=deadbeefdeadbeefdeadbeef; other=1
export GH_TOKEN=ghp_abcdefghijklmnopqrstuvwxyz0123
export AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY
DB_PASSWORD=hunter2hunter2
token: eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4abcdefg
password=hunter2hunter2
AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ
-----BEGIN OPENSSH PRIVATE KEY-----
b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZW
-----END OPENSSH PRIVATE KEY-----
vault: hvs.CAESIJ8y0Qx7uZkJm1vLQ0kZ4jV6b1sB3xX9m2nP4qR6tU8w
batch: hvb.AAAAAQJTb2xvbmdlbm91Z2h2YXVsdGJhdGNodG9rZW5leGFtcGxl
legacy: s.1234567890abcdefghijklmnopqrstuv
aws: AKIAIOSFODNN7EXAMPLE
clone https://x-access-token:ghs_abcdefghijklmnopqrstuvwxyz012345@github.com/org/repo.git
db: https://user:sup3rs3cret@db.example.com/x
x-access-token: ghs_fedcba9876543210fedcba9876543210abcd
export CF_API_TOKEN=abcdef0123456789abcdef0123456789abcdef01
CLOUDFLARE_DNS_TOKEN=abcdef0123456789abcdef0123456789abcdef01
sk-abcdefghijklmnopqrstuvwx
github_pat_11ABCDEFG0abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789
high entropy: Zx9Qm2Lp7Rt4Vw8Yb3Nc6Kd1Hf5Jg0Ss+AbCdEfGhIjK=
urlsafe: dGhpcy1pcy1hLXNlY3JldC10b2tlbi0xMjM0NTY3ODkw
ordinary output: git push origin agent/INFRA-23`

func TestRedactFixture(t *testing.T) {
	out := Redact(testFixture)
	leaks := []string{
		"abcdefghijklmnopqrstuvwxyz123456",
		"deadbeefdeadbeefdeadbeef",
		"ghp_abcdefghijklmnopqrstuvwxyz0123",
		"wJalrXUtnFEMI",
		"eyJhbGci",
		"hunter2hunter2",
		"AGE-SECRET-KEY-1Q",
		"b3BlbnNzaC1rZXktdjEAAAAABG5vbmU",
		"CAESIJ8y0Qx7uZ",
		"AAAAAQJTb2xvbmdlbm91Z2g",
		"1234567890abcdefghijklmnopqrstuv",
		"AKIAIOSFODNN7EXAMPLE",
		"ghs_abcdefghijklmnopqrstuvwxyz012345",
		"sup3rs3cret",
		"ghs_fedcba9876543210fedcba",
		"abcdef0123456789abcdef0123456789abcdef01",
		"sk-abcdefghijklmnopqrstuvwx",
		"github_pat_11ABCDEFG0abcdef",
		"Zx9Qm2Lp7Rt4Vw8Yb3Nc6Kd1Hf5Jg0Ss",
		"dGhpcy1pcy1hLXNlY3JldC10b2tlbi0xMjM0NTY3ODkw",
	}
	for _, leak := range leaks {
		if strings.Contains(out, leak) {
			t.Fatalf("Redact leaked %q:\n%s", leak, out)
		}
	}
	if !strings.Contains(out, "git push origin agent/INFRA-23") {
		t.Fatalf("Redact ate ordinary output:\n%s", out)
	}
}

func TestRedactNegativeCases(t *testing.T) {
	// Things that must pass through untouched: ordinary prose and paths, nix
	// store paths (their 32-char store hash is not a secret), and plain git
	// (40-char) and sha256 (64-char) hex digests.
	keep := []string{
		"git push origin agent/INFRA-23",
		"modules/kubernetes/apps/_projects/internal/redact/redact.go",
		"/nix/store/AbCdEfGhIjKlMnOpQrStUvWxYz012345-hello/bin/hello",
		"commit 0123456789abcdef0123456789abcdef01234567",
		"sha256 E3B0C44298FC1C149AFBF4C8996FB92427AE41E4649B934CA495991B7852B855",
		"export FOO=bar",
		"nix build .#checks.x86_64-linux.k8s-hellebore",
	}
	in := strings.Join(keep, "\n")
	out := Redact(in)
	for _, want := range keep {
		if !strings.Contains(out, want) {
			t.Fatalf("Redact changed a non-secret %q:\n%s", want, out)
		}
	}
}

func TestRedactActivity(t *testing.T) {
	at := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	in := &model.RunActivity{
		V:          1,
		ObservedAt: at,
		State:      model.ActivityWorking,
		StatusMsg:  "token=ghp_abcdefghijklmnopqrstuvwxyz0123",
		Current: model.ActivityCurrent{
			Kind:    model.CurrentTool,
			Tool:    "bash",
			Summary: "export GH_TOKEN=ghp_abcdefghijklmnopqrstuvwxyz0123",
		},
		Counters: model.ActivityCounters{ToolCalls: 7, ToolErrors: 1},
		Children: []model.ActivityChild{{
			Kind:    model.ChildHC,
			ID:      "t2c",
			Name:    "helper Zx9Qm2Lp7Rt4Vw8Yb3Nc6Kd1Hf5Jg0Ss+",
			Agent:   "pi",
			State:   "working",
			Summary: "password=hunter2hunter2",
		}},
		Recent: []model.ActivityRecent{{
			At:      at,
			Kind:    model.RecentTool,
			Tool:    "bash",
			Summary: "https://user:sup3rs3cret@db.example.com/x",
			OK:      true,
			MS:      41,
		}},
		LastText: "saw hvs.CAESIJ8y0Qx7uZkJm1vLQ0kZ4jV6b1sB3xX9m2nP4qR6tU8w",
	}
	RedactActivity(in)
	flat := strings.Join([]string{
		in.StatusMsg, in.Current.Summary, in.Children[0].Name,
		in.Children[0].Summary, in.Recent[0].Summary, in.LastText,
	}, "\n")
	for _, leak := range []string{
		"ghp_abcdefghijklmnopqrstuvwxyz0123",
		"Zx9Qm2Lp7Rt4Vw8Yb3Nc6Kd1Hf5Jg0Ss",
		"hunter2hunter2",
		"sup3rs3cret",
		"CAESIJ8y0Qx7uZ",
	} {
		if strings.Contains(flat, leak) {
			t.Fatalf("RedactActivity leaked %q:\n%s", leak, flat)
		}
	}
	if in.Counters.ToolCalls != 7 || in.Counters.ToolErrors != 1 || in.Turn != 0 || in.Children[0].ID != "t2c" {
		t.Fatalf("RedactActivity changed structured fields: %+v", in)
	}
}
