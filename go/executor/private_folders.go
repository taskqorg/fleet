package main

// The owner's private macOS folders (docs/designs/fleet-code-mode.md#authority-per-harness): reading one raises a TCC
// dialog on the owner's screen. One list feeds every launch surface, and each surface denies it at the OS or the tool
// permission, so the read fails (EPERM) and no dialog appears.

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// privateHomeDirs are the home subfolders TCC guards or the owner keeps personal: documents, media, photo libraries and
// iCloud Drive.
var privateHomeDirs = []string{"Desktop", "Documents", "Downloads", "Pictures", "Music", "Movies",
	"Library/Photos", "Library/Mobile Documents", "Library/Application Support/AddressBook", "Library/Messages"}

// privateFoldersFor is the list for one home: its private folders and /Volumes (network volumes and external disks).
func privateFoldersFor(home string) []string {
	var out []string
	if home != "" {
		for _, d := range privateHomeDirs {
			out = append(out, filepath.Join(home, d))
		}
	}
	return append(out, "/Volumes")
}

// privateFolders is the list that applies on this host: macOS only, for the executor user's home.
func privateFolders() []string {
	if runtime.GOOS != "darwin" {
		return nil
	}
	home := os.Getenv("FLEET_USER_HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return privateFoldersFor(home)
}

// sbplQuote quotes a path for a sandbox-exec profile string.
func sbplQuote(p string) string { return strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(p) }

// privateDenyProfile is the sandbox-exec rule text that refuses every access to the folders (empty without folders).
func privateDenyProfile(folders []string) string {
	var b strings.Builder
	for _, f := range folders {
		b.WriteString(`(deny file* (subpath "` + sbplQuote(f) + `"))`)
	}
	return b.String()
}

// gitignoreEscape escapes the characters a gitignore pattern reads specially, so a home path with one of them names
// that folder only: \ [ ] * ? ! # and a leading or trailing space.
func gitignoreEscape(p string) string {
	var b strings.Builder
	for i, r := range p {
		if strings.ContainsRune(`\[]*?!#`, r) || r == ' ' && (i == 0 || i == len(p)-1) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// claudePrivateSettings is the --settings JSON for Claude's native tools: deny rules for Read (which Claude applies to
// Grep and Glob) and Edit (Write too) on each folder. `//` anchors the pattern at the file system root.
func claudePrivateSettings(folders []string) string {
	var deny []string
	for _, f := range folders {
		rule := "//" + gitignoreEscape(strings.TrimPrefix(f, "/")) + "/**"
		deny = append(deny, "Read("+rule+")", "Edit("+rule+")")
	}
	return enc(M{"permissions": M{"deny": deny}})
}

// codexPrivateConfig is the -c pairs for Codex's native tools: a permission profile whose filesystem entries are none.
func codexPrivateConfig(folders []string) []string {
	if len(folders) == 0 {
		return nil
	}
	out := []string{"-c", `default_permissions="fleet-private"`}
	for _, f := range folders {
		out = append(out, "-c", `permissions.fleet-private.filesystem.`+enc(f)+`="none"`)
	}
	return out
}

// privateShellScript is the Claude shell prefix. Claude passes the command line as one argument, so the script runs it
// through bash under the profile. A command that starts Fleet's own MCP server (Code Mode) runs as it is: that server
// starts its own sandboxes, and a sandbox cannot nest in another.
func privateShellScript(profile, executor string) string {
	q := func(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }
	return "#!/bin/sh\ncase \"$*\" in\n  *" + executor + " mcp *) exec /bin/bash -c \"$*\" ;;\nesac\n" +
		"exec /usr/bin/sandbox-exec -f " + q(profile) + " /bin/bash -c \"$*\"\n"
}

// codexPrivate is the folder list for Codex launches; a test replaces it.
var codexPrivate = privateFolders

// codexPrivatePermissions is the permission profile table for a thread's config: each folder is none.
func codexPrivatePermissions(folders []string) M {
	fs := M{}
	for _, f := range folders {
		fs[f] = "none"
	}
	return M{"fleet-private": M{"filesystem": fs}}
}
