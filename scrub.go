// scrub.go exports secret-redaction and child-environment sanitization helpers
// backed by internal/scrub so external packages (such as hyperion/sdk and hyperion/rpc)
// share the exact same scrubbing registry without creating an import cycle with hyperion/model.
package hyperion

import (
	"regexp"

	"hyperion/internal/scrub"
)

// RegisterScrubPattern registers an additional secret-redaction pattern applied by
// ScrubText and trace/tool redaction after built-in rules. Nil regular expressions are ignored.
func RegisterScrubPattern(re *regexp.Regexp, replacement string) {
	scrub.RegisterPattern(re, replacement)
}

// ScrubText redacts common API keys, step/pairing/MCP/Slack tokens, Bearer credentials,
// and caller-registered custom patterns from logs, tool outputs, or diagnostic strings.
func ScrubText(s string) string {
	return scrub.ScrubText(s)
}

// ScrubChildEnv filters hostEnv through a strict denylist and safe base allowlist,
// then appends extra entries (overriding matching keys) in deterministic order.
func ScrubChildEnv(hostEnv, extra []string) []string {
	return scrub.ScrubChildEnv(hostEnv, extra)
}
