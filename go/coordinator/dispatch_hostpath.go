package main

import (
	"regexp"
	"strings"
	"unicode"

	"fleet/contract"
)

// A task text that names an absolute path of one operating system names data that exists only on a host of that system
// (e.g. /home/fleet-agent/... on the Linux server, never on the owner's Mac). Placement skips every host of another
// platform than any named path, unless the text says the data is shipped as run inputs (FLEET_INPUT_DIR).
var hostPathRE = regexp.MustCompile("(?:^|[\\s\"'`(=:])(/home/[^/\\s\"'`)]+|/root|/Users/[^/\\s\"'`)]+|[A-Za-z]:[\\\\/][^\\s\"'`)]*)")

// hostPathPlatforms are the platforms the paths in text are bound to.
func hostPathPlatforms(text string) map[contract.Platform]bool {
	out := map[contract.Platform]bool{}
	for _, m := range hostPathRE.FindAllStringSubmatchIndex(text, -1) {
		if e := m[3]; e < len(text) && !strings.ContainsRune("/\\\"'`).,;", rune(text[e])) && !unicode.IsSpace(rune(text[e])) {
			continue // /rootfs, /home/x.d: not the path itself
		}
		switch p := text[m[2]:m[3]]; {
		case strings.HasPrefix(p, "/Users"):
			out[contract.PlatformDarwin] = true
		case p[0] == '/':
			out[contract.PlatformLinux] = true
		default:
			out[contract.PlatformWin32] = true
		}
	}
	return out
}

// hostPathRefused: some path in the text lives on another platform than hostPlatform and the text ships no inputs.
func hostPathRefused(text string, shipped bool, hostPlatform string) bool {
	if shipped || strings.Contains(text, "FLEET_INPUT_DIR") || hostPlatform == "" {
		return false
	}
	for p := range hostPathPlatforms(text) {
		if string(p) != hostPlatform {
			return true
		}
	}
	return false
}
