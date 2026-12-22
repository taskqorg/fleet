package contract

import (
	_ "embed"
	"regexp"
	"strings"
)

// The credential shapes shared with the capture service (host-capture-output.py).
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
// keeping each pattern's group 1 before it and group 2 after it. A match in
// which the group named keep took part stays as it is.
func RedactSecrets(text string) string {
	for _, pattern := range secretPatterns {
		keep := pattern.SubexpIndex("keep")
		var b strings.Builder
		last := 0
		for _, m := range pattern.FindAllStringSubmatchIndex(text, -1) {
			b.WriteString(text[last:m[0]])
			if keep > 0 && m[2*keep] >= 0 {
				b.WriteString(text[m[0]:m[1]])
			} else {
				b.Write(pattern.ExpandString(nil, "${1}[redacted]${2}", text, m))
			}
			last = m[1]
		}
		b.WriteString(text[last:])
		text = b.String()
	}
	return text
}
