// Package scrub provides child-process environment sanitization and log/trace
// secret redaction with zero external dependencies.
package scrub

import (
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
)

var allowedExactEnvKeys = map[string]struct{}{
	"PATH":                {},
	"HOME":                {},
	"USER":                {},
	"LOGNAME":             {},
	"SHELL":               {},
	"TERM":                {},
	"COLORTERM":           {},
	"LANG":                {},
	"TMPDIR":              {},
	"TEMP":                {},
	"TMP":                 {},
	"SSH_AUTH_SOCK":       {},
	"DISPLAY":             {},
	"NO_COLOR":            {},
	"FORCE_COLOR":         {},
	"TZ":                  {},
	"PWD":                 {},
	"SHLVL":               {},
	"EDITOR":              {},
	"VISUAL":              {},
	"GOPATH":              {},
	"GOMODCACHE":          {},
	"GOCACHE":             {},
	"RUSTUP_HOME":         {},
	"CARGO_HOME":          {},
	"NODE_EXTRA_CA_CERTS": {},
	"SSL_CERT_FILE":       {},
	"SSL_CERT_DIR":        {},
	"HTTP_PROXY":          {},
	"HTTPS_PROXY":         {},
	"ALL_PROXY":           {},
	"NO_PROXY":            {},
}

var allowedEnvPrefixes = []string{
	"XDG_",
	"LC_",
}

var deniedExactEnvKeys = map[string]struct{}{
	"GITHUB_TOKEN":         {},
	"GH_TOKEN":             {},
	"DEVIN_API_KEY":        {},
	"ANTHROPIC_API_KEY":    {},
	"OPENAI_API_KEY":       {},
	"GEMINI_API_KEY":       {},
	"ION_PAIRING_TOKEN":    {},
	"ION_ACP_API_KEY":      {},
	"ION_VAULT_PASSPHRASE": {},
	"DATABASE_URL":         {},
}

var (
	bearerSecretRe   = regexp.MustCompile(`\b(?i:bearer)[ \t]+[A-Za-z0-9._~+/=-]{6,}`)
	prefixedSecretRe = regexp.MustCompile(`(^|[^A-Za-z0-9_-])(?:sk-ant-[A-Za-z0-9_-]{6,}|sk-[A-Za-z0-9_-]{6,}|gh[pousr]_[A-Za-z0-9_]{6,}|github_pat_[A-Za-z0-9_]{6,}|wk-[A-Za-z0-9_-]{6,}|ion_pt_[A-Za-z0-9_-]{6,}|ion_mcp_[A-Za-z0-9_-]{6,}|hbr_[0-9a-fA-F]{16,}|AIza[0-9A-Za-z_-]{20,}|xox[baprs]-[A-Za-z0-9-]{10,})`)
)

type customPattern struct {
	re          *regexp.Regexp
	replacement string
}

var (
	customMu       sync.RWMutex
	customPatterns []customPattern
)

// RegisterPattern registers an additional secret-redaction pattern applied by
// ScrubText after built-in redaction rules. Nil regular expressions are ignored.
func RegisterPattern(re *regexp.Regexp, replacement string) {
	if re == nil {
		return
	}
	customMu.Lock()
	customPatterns = append(customPatterns, customPattern{
		re:          re,
		replacement: replacement,
	})
	customMu.Unlock()
}

// ScrubChildEnv filters hostEnv through a strict denylist + safe base allowlist,
// then appends extra entries (overriding matching keys) in deterministic order.
func ScrubChildEnv(hostEnv, extra []string) []string {
	out := make([]string, 0, len(allowedExactEnvKeys)+len(extra))
	pos := make(map[string]int, len(allowedExactEnvKeys)+len(extra))

	appendDedup := func(entry string) {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			return
		}
		dedupKey := key
		if runtime.GOOS == "windows" {
			dedupKey = strings.ToUpper(key)
		}
		if idx, exists := pos[dedupKey]; exists {
			out[idx] = entry
			return
		}
		pos[dedupKey] = len(out)
		out = append(out, entry)
	}

	for _, entry := range hostEnv {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		if isDeniedEnvKey(key) || !isAllowedEnvKey(key) {
			continue
		}
		appendDedup(entry)
	}

	for _, entry := range extra {
		appendDedup(entry)
	}
	return out
}

func isAllowedEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	if _, ok := allowedExactEnvKeys[upper]; ok {
		return true
	}
	for _, prefix := range allowedEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

func isDeniedEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	if _, ok := deniedExactEnvKeys[upper]; ok {
		return true
	}
	if strings.HasPrefix(upper, "AWS_") {
		return true
	}
	for _, suffix := range []string{"_API_KEY", "_SECRET", "_TOKEN", "_PASSWORD", "_PASSWD"} {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	return strings.Contains(upper, "_SECRET_") || strings.Contains(upper, "_CREDENTIAL")
}

// ScrubText redacts common API keys, step/pairing/MCP/Slack tokens, Bearer credentials,
// and any caller-registered custom patterns from logs or diagnostic strings.
func ScrubText(s string) string {
	if s == "" {
		return ""
	}
	s = bearerSecretRe.ReplaceAllString(s, "Bearer [REDACTED]")
	s = prefixedSecretRe.ReplaceAllString(s, "${1}[REDACTED]")

	customMu.RLock()
	patterns := slices.Clone(customPatterns)
	customMu.RUnlock()

	for _, pat := range patterns {
		s = pat.re.ReplaceAllString(s, pat.replacement)
	}
	return s
}
