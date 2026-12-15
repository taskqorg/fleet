package main

import (
	"regexp"
	"strings"

	"fleet/contract"
)

// A task text that names an absolute path of one operating system names data that exists only on a host of that system
// (e.g. /home/fleet-agent/... on the Linux server, never on the owner's Mac). Placement skips every host of another
// platform than any named path, unless the text says the data is shipped as run inputs (FLEET_INPUT_DIR).
var hostPathRE = regexp.MustCompile("(?:^|[\\s\"'`(=:])(/home/[^/\\s\"'`)]+|/root|/Users/[^/\\s\"'`)]+|[A-Za-z]:[\\\\/][^\\s\"'`)]*)(?:[/\\\\]|$|[\\s\"'`).,;])")

// hostPathPlatforms are the platforms the paths in text are bound to.
func hostPathPlatforms(text string) map[contract.Platform]bool {
	out := map[contract.Platform]bool{}
	for _, m := range hostPathRE.FindAllStringSubmatch(text, -1) {
		switch p := m[1]; {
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
