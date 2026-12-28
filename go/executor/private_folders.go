package main

// The owner's private macOS folders (docs/designs/fleet-code-mode.md#authority-per-harness): reading one raises a TCC
// dialog on the owner's screen. One list feeds every launch surface, and each surface denies it at the OS or the tool
// permission, so the read fails (EPERM) and no dialog appears.

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// privateHomeDirs are the home subfolders TCC guards or the owner keeps personal: documents, media, photo libraries and
// iCloud Drive.
var privateHomeDirs = []string{"Desktop", "Documents", "Downloads", "Pictures", "Music", "Movies",
	"Library/Photos", "Library/Mobile Documents", "Library/Application Support/AddressBook", "Library/Messages"}

// privateFoldersFor is the list for one home: its private folders, /Volumes (network volumes and external disks) and
// the autofs maps /home and /net, which macOS counts as network volumes (a read raises the "network volume" dialog).
func privateFoldersFor(home string) []string {
	var out []string
	if home != "" {
		for _, d := range privateHomeDirs {
			out = append(out, filepath.Join(home, d))
		}
	}
	return append(out, "/Volumes", "/home", "/net")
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

// codeSpecPath is the spec file this process's Code Mode server read ("" elsewhere).
var codeSpecPath string

// exceptionWriteDeny refuses writes, renames and unlinks on the two files the Claude shell prefix's one exception runs,
// Fleet's executable and Code Mode's spec, and on every folder above each (a release folder, its parents, any link
// on the way), at the given and the resolved path. So the exact launch line always runs Fleet's own binary with the
// spec Fleet wrote. Empty without a spec, since there is no exception then.
func exceptionWriteDeny(executor, spec string) string {
	if spec == "" {
		return ""
	}
	var paths []string
	for _, f := range []string{executor, spec} {
		if f == "" {
			continue
		}
		for _, p := range []string{f, resolvedPath(f)} {
			for q := filepath.Clean(p); ; q = filepath.Dir(q) {
				if !slices.Contains(paths, q) {
					paths = append(paths, q)
				}
				if q == filepath.Dir(q) {
					break
				}
			}
		}
	}
	var b strings.Builder
	for _, p := range paths {
		b.WriteString(`(deny file-write* (literal "` + sbplQuote(p) + `"))`)
	}
	return b.String()
}

// resolvedPath is p with its links resolved; for a file that does not exist yet, its folder's.
func resolvedPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if d, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(d, filepath.Base(p))
	}
	return p
}

// gitignoreEscape escapes the characters a gitignore pattern reads specially, so a home path with one of them names
// that folder only: \ [ ] * ? ! # and a leading or trailing space.
func gitignoreEscape(p string) string {
	var b strings.Builder
	for i, r := range p {
		b.WriteString(gitignoreRune(r, i == 0 || i == len(p)-1))
	}
	return b.String()
}

func gitignoreRune(r rune, edge bool) string {
	if strings.ContainsRune(`\[]*?!#`, r) || r == ' ' && edge {
		return `\` + string(r)
	}
	return string(r)
}

// gitignoreAnyCase is gitignoreEscape with each cased letter as a class ([Dd]), so the rule matches the folder in any
// case, as the macOS file system does.
func gitignoreAnyCase(p string) string {
	var b strings.Builder
	for i, r := range p {
		lo, up := unicode.ToLower(r), unicode.ToUpper(r)
		if lo != up {
			b.WriteString("[" + string(lo) + string(up) + "]")
			continue
		}
		b.WriteString(gitignoreRune(r, i == 0 || i == len(p)-1))
	}
	return b.String()
}

// claudePrivateRules are the permission deny rules for Claude's native tools: Read (which Claude applies to Grep and
// Glob) and Edit (Write too) on each folder and everything in it, in its own case and in any case, at its path and at
// its /System/Volumes/Data firmlink path. `//` anchors a pattern at the file system root. Edit is refused on each
// protected file too (Code Mode's spec and Fleet's executable).
func claudePrivateRules(folders []string, protect ...string) []string {
	var deny []string
	for _, f := range folders {
		rel := strings.TrimPrefix(f, "/")
		forms := []string{rel}
		if !strings.HasPrefix(f, "/Volumes") {
			forms = append(forms, "System/Volumes/Data/"+rel)
		}
		for _, form := range forms {
			for _, pat := range []string{gitignoreEscape(form), gitignoreAnyCase(form)} {
				for _, rule := range []string{"//" + pat, "//" + pat + "/**"} {
					if !slices.Contains(deny, "Read("+rule+")") {
						deny = append(deny, "Read("+rule+")", "Edit("+rule+")")
					}
				}
			}
		}
	}
	for _, p := range protect {
		if p != "" {
			deny = append(deny, "Edit(//"+gitignoreEscape(strings.TrimPrefix(p, "/"))+")")
		}
	}
	return deny
}

// claudePrivateSettings is the --settings JSON carrying claudePrivateRules. Tools without Read (the value of --tools) also
// deny Read on every path: Claude applies the rule to the files that it adds to a message by itself.
func claudePrivateSettings(tools string, folders []string, protect ...string) string {
	deny := append(claudePrivateRules(folders, protect...), claudeInstallRules()...)
	if !slices.Contains(strings.Split(tools, ","), "Read") {
		deny = append(deny, "Read(//**)")
	}
	return enc(M{"permissions": M{"deny": deny}})
}

// shellWords are the ways a shell quoting library may write one word: bare, single-quoted, double-quoted and with
// backslash escapes.
func shellWords(v string) []string {
	bs := regexp.MustCompile(`([^A-Za-z0-9_\-./:=@%+,])`).ReplaceAllString(v, `\$1`)
	dq := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(v)
	out := []string{v, "'" + strings.ReplaceAll(v, "'", `'\''`) + "'", `"` + dq + `"`, bs}
	slices.Sort(out)
	return slices.Compact(out)
}

// privateShellScript is the Claude shell prefix. Claude passes the command line as one argument, so the script runs it
// through bash under the profile. One line runs as it is: Code Mode's server launch for this run, Fleet's executable,
// "mcp code" and the spec path Fleet wrote (spec), each word bare or quoted, and nothing else. That server starts its
// own sandboxes, and a sandbox cannot nest in another. The profile keeps the executable and the spec unwritable (exceptionWriteDeny), so the
// exception never runs another spec. Without a spec there is no exception. launches are codeLaunch's and browserLaunch's
// lines: Claude runs a run's server through the MCP wrapper, so codeLaunch's line is the one that matches.
func privateShellScript(profile, executor, spec, sandbox string, launches ...string) string {
	return privateShellScriptExec(executor, spec, "exec "+shQuote(sandbox)+" -f "+shQuote(profile)+" /bin/bash -c \"$cmd\"\n", launches...)
}

// claudeLine is a command and its arguments as Claude Code passes a stdio MCP server to the prefix (recorded with
// 2.1.357): a word of safe characters bare, every other word single-quoted, a single quote in it written '"'"'.
func claudeLine(words ...string) string {
	out := make([]string, len(words))
	for i, w := range words {
		if !claudeBareWord.MatchString(w) {
			w = "'" + strings.ReplaceAll(w, "'", `'"'"'`) + "'"
		}
		out[i] = w
	}
	return strings.Join(out, " ")
}

var claudeBareWord = regexp.MustCompile(`^[A-Za-z0-9_\-./:=@%+,]+$`)

// installed is whether p, as written and as resolved, lies in a trusted install path, which no shell of a run can
// write. The launch uses p as written, so a link elsewhere that leads there today does not count.
func installed(p string) bool {
	under := func(p string) bool {
		return slices.ContainsFunc(installPaths(), func(root string) bool { return p == root || strings.HasPrefix(p, root+"/") })
	}
	return filepath.IsAbs(p) && p == filepath.Clean(p) && under(p) && under(canonPath(p))
}

// browserLaunch is the prefix line for project-browser's launch as Fleet wrote it for this run (servers, after
// wrapMCPServers): Chromium sandboxes its own processes, which fails inside another sandbox. Outside the guard the
// launch takes nothing a run can write. The line runs Fleet's own words, never the caller's, in an environment Fleet
// wrote: PATH keeps only trusted folders; HOME, TMPDIR, the working folder and the wrapper's private folders are host,
// a folder in the install paths; and the wrapper answers only to the MCP owner process ownerPID (the owner's socket
// lies in a temporary folder that shells can write). "" when there is no such launch, or Fleet's executable, Node,
// Playwright or the browser is not in an install path: the launch then stays guarded.
func browserLaunch(servers M, env []string, host string, ownerPID int) string {
	command, _ := jAt(servers, "project-browser", "command").(string)
	args := jStrings(jAt(servers, "project-browser", "args"))
	if len(args) != 5 || args[0] != "mcp" || args[1] != "stdio" {
		return ""
	}
	spec, _ := dec(args[3])
	files := jStrings(jAt(spec, "hostFiles")) // projectBrowserServer: Node, Playwright, browser, optional zoom browser
	if (len(files) != 3 && len(files) != 4) || slices.ContainsFunc(append(files, command), func(f string) bool { return !installed(f) }) {
		return ""
	}
	var path []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = slices.DeleteFunc(filepath.SplitList(v), func(d string) bool { return !installed(d) })
		}
	}
	path = append(path, "/usr/bin", "/bin")
	run := []string{"/usr/bin/env", "-i"}
	for _, kv := range []string{"HOME=" + host, "TMPDIR=" + host, "PATH=" + strings.Join(path, ":"),
		mcpOwnerPIDKey + "=" + strconv.Itoa(ownerPID), mcpHostDirKey + "=" + host} {
		run = append(run, shQuote(kv))
	}
	for _, key := range []string{"LANG", runMarkerKey, runOwnerKey} { // cleanup finds the run's processes by its markers
		run = append(run, key+`="$`+key+`"`)
	}
	for _, w := range []string{command, "mcp", "stdio", args[2], args[3], host} {
		run = append(run, shQuote(w))
	}
	line := claudeLine(append([]string{command}, args...)...)
	return "[ \"$cmd\" = " + shQuote(line) + " ] && cd " + shQuote(host) + " && exec " + strings.Join(run, " ") + "\n"
}

// fleetLaunches are the Linux prefix lines for the MCP servers Fleet put into this run's configuration (servers, after
// wrapMCPServers): each runs outside the guard, only as its whole command, and answers only to the MCP owner process
// ownerPID. Inside bwrap Ubuntu's AppArmor refuses Chromium the user namespace of its own sandbox.
func fleetLaunches(servers M, ownerPID int) (lines []string) {
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		command, _ := jAt(servers, name, "command").(string)
		args := jStrings(jAt(servers, name, "args"))
		if command == exe() && len(args) == 5 && args[0] == "mcp" && args[1] == "stdio" {
			launch := claudeLine(append([]string{command}, args...)...)
			lines = append(lines, "[ \"$cmd\" = "+shQuote(launch)+" ] && "+mcpOwnerPIDKey+"="+strconv.Itoa(ownerPID)+" exec /bin/bash -c \"$cmd\"\n")
		}
	}
	return lines
}

// codeLaunch reads Code Mode's server from the run's servers as wrapMCPServers wrote them ("mcp stdio <socket> <server
// spec> <root>"): Fleet's executable, the code spec path and the macOS prefix line that runs exactly that launch outside
// the guard, because the server starts its own sandbox-exec and a sandbox cannot nest in another. As for the browser,
// the wrapper answers only to the MCP owner process ownerPID. Empty without a code server.
func codeLaunch(servers M, ownerPID int) (executor, spec, line string) {
	command, _ := jAt(servers, "code", "command").(string)
	args := jStrings(jAt(servers, "code", "args"))
	if command == "" || len(args) != 5 || args[0] != "mcp" || args[1] != "stdio" {
		return "", "", ""
	}
	server, _ := dec(args[3])
	inner := jStrings(jAt(server, "args"))
	if jAt(server, "command") != command || len(inner) != 3 || inner[0] != "mcp" || inner[1] != "code" {
		return "", "", ""
	}
	launch := claudeLine(append([]string{command}, args...)...)
	return command, inner[2], "[ \"$cmd\" = " + shQuote(launch) + " ] && " + mcpOwnerPIDKey + "=" + strconv.Itoa(ownerPID) + " exec /bin/bash -c \"$cmd\"\n"
}

func shQuote(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }

// privateShellScriptExec is the prefix script with its final line (what runs every other command).
func privateShellScriptExec(executor, spec, last string, launches ...string) string {
	sq := shQuote
	var b strings.Builder
	b.WriteString("#!/bin/sh\ncmd=$*\n")
	if spec != "" {
		for _, e := range shellWords(executor) {
			for _, s := range shellWords(spec) {
				b.WriteString("[ \"$cmd\" = " + sq(e+" mcp code "+s) + " ] && exec /bin/bash -c \"$cmd\"\n")
			}
		}
	}
	b.WriteString(strings.Join(launches, "") + last)
	return b.String()
}

// writePrivateShell writes Claude's shell prefix and its profile (everything allowed but the folders, and writes to
// the spec) into dir and returns the prefix's path.
func writePrivateShell(dir, executor, spec string, folders []string, launches ...string) (string, error) {
	if err := requireInstallSet(); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	profile := filepath.Join(dir, "private-folders.sb")
	if err := os.WriteFile(profile, []byte("(version 1)(allow default)"+privateDenyProfile(folders)+exceptionWriteDeny(executor, spec)+installWriteDeny()), 0o600); err != nil {
		return "", err
	}
	wrapper := filepath.Join(dir, "private-shell.sh")
	if runtime.GOOS == "linux" && !bwrapGuardOK() { // fail closed: no shell runs unguarded
		return wrapper, os.WriteFile(wrapper, []byte("#!/bin/sh\necho 'Bash refused: bwrap cannot start, so the trusted install paths cannot be guarded' >&2\nexit 126\n"), 0o700)
	}
	if runtime.GOOS == "linux" { // bwrap: read-only binds over the install paths, the executable and the spec
		if err := ensureInstallPaths(); err != nil {
			return "", err
		}
		// Every command re-checks the set (shell-guard) and never recreates a folder: a path that became a link or vanished
		// since this prefix was written refuses the command.
		setFile := filepath.Join(dir, "install-set.json")
		os.Remove(setFile)
		if err := os.WriteFile(setFile, []byte(enc(installSetNow())), 0o400); err != nil {
			return "", err
		}
		argv := []string{selfPath, "shell-guard", setFile, executor, spec}
		for i, a := range argv {
			argv[i] = shQuote(a)
		}
		// Only launches (fleetLaunches) leave this guard.
		return wrapper, os.WriteFile(wrapper, []byte(privateShellScriptExec("", "", "exec "+strings.Join(argv, " ")+" "+shQuote(shellPath())+" -c \"$cmd\"\n", launches...)), 0o700)
	}
	return wrapper, os.WriteFile(wrapper, []byte(privateShellScript(profile, executor, spec, "/usr/bin/sandbox-exec", launches...)), 0o700)
}

// freshHostDir empties and makes browserLaunch's folder: what a killed wrapper left goes here.
func freshHostDir(host string) error {
	filepath.WalkDir(host, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(p, 0o700) // mcpPrivatePath leaves its folder read-only
		}
		return nil
	})
	if err := os.RemoveAll(host); err != nil {
		return err
	}
	return os.MkdirAll(host, 0o700)
}

// claudePrivateLaunches binds Claude's private-folder guards to the run's MCP servers once they are known: the shell
// prefix lets Code Mode's and, on macOS, project-browser's launch through, and the profile and the Edit rules keep
// Code Mode's spec unwritable.
func claudePrivateLaunches(c *exec.Cmd, servers M) error {
	return claudeBindLaunches(c, servers, privateFolders())
}

// claudeBindLaunches is claudePrivateLaunches for a given folder list (none: no guards, nothing to bind). The MCP
// owner is this process (the worker).
func claudeBindLaunches(c *exec.Cmd, servers M, folders []string) error {
	wrapper := ""
	for _, kv := range c.Env {
		if v, ok := strings.CutPrefix(kv, "CLAUDE_CODE_SHELL_PREFIX="); ok {
			wrapper = v
		}
	}
	if wrapper == "" {
		return nil
	}
	executor, spec, code := codeLaunch(servers, os.Getpid())
	browser := ""
	if runtime.GOOS == "darwin" && len(folders) > 0 {
		host := filepath.Join(filepath.Dir(wrapper), "host")
		if browser = browserLaunch(servers, c.Env, host, os.Getpid()); browser != "" {
			if err := freshHostDir(host); err != nil {
				return err
			}
		} else if has(servers, "project-browser") {
			return errors.New("project-browser cannot leave the shell guard, where Chromium does not start: Fleet's executable, Node, Playwright or Chromium is not in a trusted install path")
		}
	}
	launches := []string{code, browser}
	if runtime.GOOS == "linux" {
		launches = fleetLaunches(servers, os.Getpid())
	}
	if spec == "" && strings.Join(launches, "") == "" {
		return nil
	}
	if spec != "" {
		if i := slices.Index(c.Args, "--settings"); i >= 0 && i+1 < len(c.Args) {
			tools := ""
			if t := slices.Index(c.Args, "--tools"); t >= 0 && t+1 < len(c.Args) {
				tools = c.Args[t+1]
			}
			c.Args[i+1] = claudePrivateSettings(tools, folders, spec, executor)
		}
		_ = os.Chmod(spec, 0o400)
	}
	_, err := writePrivateShell(filepath.Dir(wrapper), executor, spec, folders, launches...)
	return err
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
	for _, p := range installPaths() { // read-only, even for full access: the trusted install paths
		fs[p] = "read"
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

// shellPath is the interpreter of a shell command, as an absolute path (never found through PATH).
func shellPath() string {
	if isFile("/bin/bash") {
		return "/bin/bash"
	}
	return "/bin/sh"
}
