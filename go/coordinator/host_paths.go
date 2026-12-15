package main

import (
	"path"
	"slices"
	"strings"
	"unicode"

	"fleet/contract"
)

// Host-only paths in task text (docs/work-allocation.md#placement-and-selection): a task that names an absolute path
// of one platform's layout runs only on a host of that platform, unless the data ships in FLEET_INPUT_DIR.

// taskNamedPaths is the one tokenizer: the text splits on every Unicode whitespace character, each token loses the
// quoting and brackets around it and the punctuation after it, and every token that starts a host-only path is returned
// once, in order.
func taskNamedPaths(text string) []string {
	var out []string
	for _, tok := range strings.FieldsFunc(text, unicode.IsSpace) {
		tok = strings.TrimLeft(tok, "\"'`([{<")
		tok = strings.TrimRight(tok, "\"'`)]}>.,;:!?")
		if p, ok := hostOnlyPlatform(tok); ok && p != "" && !slices.Contains(out, tok) {
			out = append(out, tok)
		}
	}
	return out
}

// hostOnlyPlatform is the platform a path exists on: /home/ and /root are Linux layout, /Users/ is macOS, X:\ and X:/
// are Windows.
func hostOnlyPlatform(p string) (contract.Platform, bool) {
	switch {
	case strings.HasPrefix(p, "/home/") || p == "/root" || strings.HasPrefix(p, "/root/"):
		return contract.PlatformLinux, true
	case strings.HasPrefix(p, "/Users/"):
		return contract.PlatformDarwin, true
	case len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
		(p[0] >= 'a' && p[0] <= 'z' || p[0] >= 'A' && p[0] <= 'Z'):
		return contract.PlatformWin32, true
	}
	return "", false
}

func pathBase(p string) string {
	return path.Base(strings.ReplaceAll(p, `\`, "/"))
}

// hostPathSkip names the first task path the host's platform lacks. An attachment whose file name is the path's last
// component ships that path's data in FLEET_INPUT_DIR and waives it; each attachment waives one path, and any other
// attachment waives nothing.
func hostPathSkip(paths []string, attachmentNames []string, platform string) (string, bool) {
	left := slices.Clone(attachmentNames)
	for _, p := range paths {
		want, _ := hostOnlyPlatform(p)
		if string(want) == platform {
			continue
		}
		if i := slices.Index(left, pathBase(p)); i >= 0 {
			left = slices.Delete(left, i, i+1)
			continue
		}
		return p, true
	}
	return "", false
}
