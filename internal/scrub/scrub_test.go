package scrub

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func TestScrubTextBuiltInTokens(t *testing.T) {
	if got := ScrubText(""); got != "" {
		t.Fatalf("ScrubText(\"\") = %q, want empty", got)
	}

	cases := []struct {
		name      string
		input     string
		mustNot   []string
		mustHave  string
		preserved string
	}{
		{
			name:      "host_bridge_step_token",
			input:     `bridge auth failed: token="hbr_0123456789abcdef0123456789ABCDEF" in step 2`,
			mustNot:   []string{"hbr_0123456789abcdef0123456789ABCDEF"},
			mustHave:  `token="[REDACTED]"`,
			preserved: "in step 2",
		},
		{
			name:      "google_api_key",
			input:     "url=https://generativelanguage.googleapis.com/v1beta?key=AIzaSyD-9876543210_abcdefghijKLMN&alt=json",
			mustNot:   []string{"AIzaSyD-9876543210_abcdefghijKLMN"},
			mustHave:  "key=[REDACTED]&alt=json",
			preserved: "generativelanguage.googleapis.com",
		},
		{
			name:     "slack_tokens_all_variants",
			input:    "bot=xoxb-1234567890-abcdef app=xoxa-9876543210-zyxwvu user=xoxp-1122334455-aabbcc refresh=xoxr-5566778899-ddeeff session=xoxs-9988776655-112233",
			mustNot:  []string{"xoxb-", "xoxa-", "xoxp-", "xoxr-", "xoxs-"},
			mustHave: "bot=[REDACTED] app=[REDACTED] user=[REDACTED] refresh=[REDACTED] session=[REDACTED]",
		},
		{
			name:      "anthropic_openai_github_and_bearer",
			input:     "Authorization: bearer secret_jwt.payload-sig123 key1=sk-ant-api03-abcdef123456 key2=sk-proj-1234567890 gh=ghp_1234567890abcdef pat=github_pat_123456_abcdef",
			mustNot:   []string{"secret_jwt", "sk-ant-", "sk-proj-", "ghp_", "github_pat_"},
			mustHave:  "Bearer [REDACTED]",
			preserved: "Authorization:",
		},
		{
			name:      "short_or_hyphen_embedded_non_secrets_untouched",
			input:     "identifier my-hbr_0123456789abcdef0123 and short hbr_1234abcd and AIzaShort123 and xoxz-123456789012",
			mustNot:   nil,
			mustHave:  "my-hbr_0123456789abcdef0123",
			preserved: "xoxz-123456789012",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ScrubText(tc.input)
			for _, secret := range tc.mustNot {
				if strings.Contains(got, secret) {
					t.Fatalf("secret %q leaked in %q", secret, got)
				}
			}
			if tc.mustHave != "" && !strings.Contains(got, tc.mustHave) {
				t.Fatalf("ScrubText(%q) = %q, missing %q", tc.input, got, tc.mustHave)
			}
			if tc.preserved != "" && !strings.Contains(got, tc.preserved) {
				t.Fatalf("ScrubText(%q) = %q, clobbered %q", tc.input, got, tc.preserved)
			}
		})
	}
}

func TestRegisterPatternAndConcurrency(t *testing.T) {
	t.Cleanup(func() {
		customMu.Lock()
		customPatterns = nil
		customMu.Unlock()
	})

	// Nil pattern registration must be a safe no-op.
	RegisterPattern(nil, "[IGNORED]")
	RegisterPattern(regexp.MustCompile(`\bacme_live_[0-9a-zA-Z]{8,}\b`), "[ACME_REDACTED]")

	got := ScrubText("connecting with acme_live_99887766abcd and hbr_abcdef0123456789")
	if strings.Contains(got, "acme_live_99887766abcd") || strings.Contains(got, "hbr_abcdef0123456789") {
		t.Fatalf("expected both custom and built-in tokens scrubbed, got %q", got)
	}
	if !strings.Contains(got, "[ACME_REDACTED]") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("unexpected redaction markers in %q", got)
	}

	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(2)
		go func(id int) {
			defer wg.Done()
			re := regexp.MustCompile(fmt.Sprintf(`\borg%d_[0-9]{6,}\b`, id))
			RegisterPattern(re, "[ORG_REDACTED]")
		}(worker)
		go func(id int) {
			defer wg.Done()
			for iter := 0; iter < 50; iter++ {
				sample := fmt.Sprintf("org%d_123456 AIzaSyA01234567890123456789 xoxb-123456789012", id)
				out := ScrubText(sample)
				if strings.Contains(out, "AIzaSyA01234567890123456789") || strings.Contains(out, "xoxb-123456789012") {
					t.Errorf("built-in secret leaked under concurrency: %q", out)
				}
			}
		}(worker)
	}
	wg.Wait()
}

func TestScrubChildEnvAllowlistDenylistAndExtraOverride(t *testing.T) {
	hostEnv := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/Users/tester",
		"XDG_CONFIG_HOME=/Users/tester/.config",
		"LC_ALL=en_US.UTF-8",
		"XDG_SECRET_TOKEN=must-not-pass",
		"OPENAI_API_KEY=sk-secret-12345678",
		"AWS_SECRET_ACCESS_KEY=aws-secret",
		"CUSTOM_DB_PASSWORD=top-secret",
		"UNLISTED_RANDOM_VAR=dropped",
		"MALFORMED_ENTRY",
		"=EMPTY_KEY",
		"PATH=/usr/local/bin:/usr/bin",
	}
	extra := []string{
		"HYPERION_BRIDGE_ADDR=http://127.0.0.1:9999/rpc",
		"HOME=/tmp/sandbox-home",
	}

	got := ScrubChildEnv(hostEnv, extra)
	want := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"HOME=/tmp/sandbox-home",
		"XDG_CONFIG_HOME=/Users/tester/.config",
		"LC_ALL=en_US.UTF-8",
		"HYPERION_BRIDGE_ADDR=http://127.0.0.1:9999/rpc",
	}
	if len(got) != len(want) {
		t.Fatalf("ScrubChildEnv len = %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ScrubChildEnv[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}
