package contract

import (
	_ "embed"
	"regexp"
	"strings"
)

// The credential shapes shared with the capture guest (vm-guest-worker.py).
// deploy/design-verifier/secret-patterns.txt is the only copy to edit;
// scripts/check.sh fails when this generated copy differs from it.
//
//go:generate cp ../../deploy/design-verifier/secret-patterns.txt secret_patterns.txt
//go:embed secret_patterns.txt
var secretPatternsText string

var secretPatterns = compileSecretPatterns(secretPatternsText)

func compileSecretPatterns(text string) []*regexp.Regexp {
	var patterns []*regexp.Regexp
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		patterns = append(patterns, regexp.MustCompile(line))
	}
	return patterns
}

// RedactSecrets replaces every shared credential shape with [redacted],
// keeping each pattern's group 1 before it and group 2 after it.
func RedactSecrets(text string) string {
	for _, pattern := range secretPatterns {
		text = pattern.ReplaceAllString(text, "${1}[redacted]${2}")
	}
	return text
}
