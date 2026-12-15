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

// privateDenyProfile is the sandbox-exec rule text that refuses every read and write in the folders (empty without
// folders). It names file-read* and file-write*: under (deny default) a (deny file* ...) rule does not override an
// earlier (allow file-read*), so the folder stayed readable to the runtime and sh profiles.
func privateDenyProfile(folders []string) string {
	var b strings.Builder
	for _, f := range folders {
		b.WriteString(`(deny file-read* file-write* (subpath "` + sbplQuote(f) + `"))`)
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

// privateShellScript is the Claude shell prefix. Claude passes the command line as one argument, so the script runs it
// through bash under the profile. Only Code Mode's server launch runs as it is, since that server starts its own
// sandboxes and a sandbox cannot nest in another: Fleet's executable (bare, single- or double-quoted), then "mcp code",
// then one spec path made of letters, digits, / . _ + - space and quotes. Any shell metacharacter after the prefix
// (; & | $ ` ( ) < > * ? ~ # newline and others) sends the whole line through the sandbox, so a chained command cannot
// ride on the exception.
func privateShellScript(profile, executor, sandbox string) string {
	sq := func(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }
	return "#!/bin/sh\n" +
		"cmd=$*\n" +
		"exe=" + sq(executor) + "\n" +
		"for q in '' \"'\" '\"'; do\n" +
		"  rest=${cmd#\"$q$exe$q mcp code \"}\n" +
		"  if [ \"$rest\" != \"$cmd\" ]; then\n" +
		"    case $rest in\n" +
		"      ''|*[!-[:alnum:]/._+\\ \\'\\\"]*) ;;\n" +
		"      *) exec /bin/bash -c \"$cmd\" ;;\n" +
		"    esac\n" +
		"  fi\n" +
		"done\n" +
		"exec " + sq(sandbox) + " -f " + sq(profile) + " /bin/bash -c \"$cmd\"\n"
}

// codexPrivate is the folder list for Codex launches; a test replaces it.
var codexPrivate = privateFolders

// codexPrivatePermissions is the permission profile table for a thread's config. The profile replaces the legacy
// sandbox selector, so it restates what the mode grants: read of everything (write of everything for full access), write
// of the working directory, the writable roots and the temporary directories for workspace-write, network when git
// needs it; then each private folder is none.
func codexPrivatePermissions(folders []string, mode, root string, writable []string, network bool) M {
	fs := M{"/": "read"}
	switch mode {
	case "danger-full-access":
		fs["/"] = "write"
	case "workspace-write":
		for _, w := range append([]string{root, os.Getenv("TMPDIR"), "/private/tmp"}, writable...) {
			if w != "" {
				fs[w] = "write"
			}
		}
	}
	for _, f := range folders {
		fs[f] = "none"
	}
	return M{"fleet-private": M{"filesystem": fs, "network": M{"enabled": network || mode == "danger-full-access"}}}
}

// jStrings is the string items of a JSON array value.
func jStrings(v any) []string {
	var out []string
	a, _ := v.([]any)
	for _, x := range a {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
