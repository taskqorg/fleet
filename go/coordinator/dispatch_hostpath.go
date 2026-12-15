package main

import (
	"regexp"

	"fleet/contract"
)

// A task text that names an absolute path of one operating system names data that exists only on a host of that system
// (e.g. /home/fleet-agent/... on the Linux server, never on the owner's Mac). Placement skips every other platform,
// unless the run ships inputs or attachments, which carry the data to any host.
var hostPathRE = regexp.MustCompile("(?:^|[\\s\"'`(=:])(/home/[^/\\s\"'`)]+|/root|/Users/[^/\\s\"'`)]+|[A-Za-z]:\\\\[^\\s\"'`)]+)(?:[/\\\\]|$|[\\s\"'`).,;])")

// hostPathPlatform is the platform a path in text is bound to, or "" when the text names none.
func hostPathPlatform(text string) contract.Platform {
	m := hostPathRE.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	switch p := m[1]; {
	case p[0] == '/' && len(p) > 5 && p[:6] == "/Users":
		return contract.PlatformDarwin
	case p[0] == '/':
		return contract.PlatformLinux
	}
	return contract.PlatformWin32
}

// hostPathRefused: the text names a host-only path of another platform than hostPlatform and no input carries the data.
func hostPathRefused(text string, shipped bool, hostPlatform string) bool {
	want := hostPathPlatform(text)
	return want != "" && !shipped && hostPlatform != "" && hostPlatform != string(want)
}
