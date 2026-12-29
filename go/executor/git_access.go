package main

// Git identity and credentials per execution: GIT_AUTHOR_*/GIT_COMMITTER_* from the project identity; the SSH key of the
// repo connection under FLEET_CONNECTIONS_DIR (<dir>/<connection>/id_ed25519, <dir>/known_hosts). The ambient ssh agent
// and ~/.ssh config are never used. Errors are reason codes; key contents never leave the host.

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"fleet/contract"
)

// projectContext: a payload's project (an open object on the wire) as contract.ProjectContext; absent or null is the
// zero value. Decode it once per command and pass the value on.
func projectContext(v any) (contract.ProjectContext, error) {
	var out contract.ProjectContext
	if v == nil {
		return out, nil
	}
	out, err := contractOf[contract.ProjectContext](v)
	if err != nil {
		return out, errors.New("invalid project context: " + err.Error())
	}
	return out, nil
}

func connectionsDir() string {
	d := os.Getenv("FLEET_CONNECTIONS_DIR")
	if !filepath.IsAbs(d) {
		return ""
	}
	return d
}

// gitRepo: repo by id; a nil id means the project's first repo. An unknown id resolves to nil.
func gitRepo(project contract.ProjectContext, id *string) *contract.ProjectRepo {
	if id == nil {
		if len(project.Repos) > 0 {
			return &project.Repos[0]
		}
		return nil
	}
	for i, r := range project.Repos {
		if r.Id != nil && *r.Id == *id {
			return &project.Repos[i]
		}
	}
	return nil
}

// primaryRemote: the remote of the project's first repository ("" when none).
func primaryRemote(project contract.ProjectContext) string {
	if r := gitRepo(project, nil); r != nil {
		return str0(r.Remote)
	}
	return ""
}

func isFile(p string) bool { s, err := os.Stat(p); return err == nil && s.Mode().IsRegular() }

func onlyBytes(s string, ok func(byte) bool) bool {
	for i := 0; i < len(s); i++ {
		if !ok(s[i]) {
			return false
		}
	}
	return true
}

func alnum(b byte) bool { return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' }

// gitConnections: the names of the git connections this host holds (a directory with an id_ed25519 under the
// connections dir), sent with each poll so dispatch places a run only where its repository's connection exists.
// Names only: no key bytes and no paths leave the host.
func gitConnections(dir string) []string {
	out := []string{}
	if dir == "" {
		return out
	}
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if e.IsDir() && isFile(filepath.Join(dir, e.Name(), "id_ed25519")) {
			out = append(out, e.Name())
		}
	}
	return out
}

func gitEnv(project contract.ProjectContext, repo *contract.ProjectRepo, dir string) ([]string, error) {
	var v []string
	if id := project.Identity; id != nil && id.Name != nil && id.Email != nil {
		for _, who := range []string{"AUTHOR", "COMMITTER"} {
			v = append(v, "GIT_"+who+"_NAME="+*id.Name, "GIT_"+who+"_EMAIL="+*id.Email)
		}
	}
	// ponytail: repos without `connection` keep host ssh; fail closed once all projects declare one.
	if repo == nil || repo.Connection == nil {
		return v, nil
	}
	name := *repo.Connection
	if name == contract.FleetGitConnection {
		read, err := gitReadAccess(project, str0(repo.Remote))
		return append(v, read), err
	}
	if name == "" || !onlyBytes(name, func(b byte) bool { return alnum(b) || b == '-' || b == '_' }) {
		return nil, errors.New("connection-invalid")
	}
	if dir == "" {
		return nil, errors.New("connections-unconfigured")
	}
	key, known := filepath.Join(dir, name, "id_ed25519"), filepath.Join(dir, "known_hosts")
	if !isFile(key) {
		return nil, errors.New("connection-missing")
	}
	if !isFile(known) {
		return nil, errors.New("known-hosts-missing")
	}
	// GIT_SSH_COMMAND is shell-parsed: refuse paths that would need quoting.
	for _, s := range []string{key, known} {
		if !onlyBytes(s, func(b byte) bool { return alnum(b) || b == '/' || b == '.' || b == '_' || b == '-' }) {
			return nil, errors.New("connection-path-invalid")
		}
	}
	v = append(v, "GIT_SSH_COMMAND=ssh -F /dev/null -i "+key+" -o IdentitiesOnly=yes -o IdentityAgent=none -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile="+known)
	return v, nil
}

// setEnv replaces or adds KEY=VALUE entries in a command environment (nil Env means the parent's).
func setEnvKV(c *exec.Cmd, kv ...string) {
	if c.Env == nil {
		c.Env = os.Environ()
	}
	for _, e := range kv {
		k := e[:len(e)-len(e[indexByte(e, '=')+1:])]
		out := c.Env[:0]
		for _, x := range c.Env {
			if len(x) < len(k) || x[:len(k)] != k {
				out = append(out, x)
			}
		}
		c.Env = append(out, e)
	}
}

func unsetEnv(c *exec.Cmd, key string) {
	if c.Env == nil {
		c.Env = os.Environ()
	}
	out := c.Env[:0]
	for _, x := range c.Env {
		if len(x) <= len(key) || x[:len(key)+1] != key+"=" {
			out = append(out, x)
		}
	}
	c.Env = out
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return len(s)
}

func gitApply(c *exec.Cmd, vars []string) {
	unsetEnv(c, "SSH_AUTH_SOCK")
	setEnvKV(c, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_COUNT=3", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=/dev/null",
		"GIT_CONFIG_KEY_1=core.fsmonitor", "GIT_CONFIG_VALUE_1=false",
		"GIT_CONFIG_KEY_2=core.fsync", "GIT_CONFIG_VALUE_2="+gitFsync)
	setEnvKV(c, vars...)
	if len(c.Args) == 0 || c.Args[0] != "git" {
		return // a run's process, not the executor's own Git
	}
	var at []string // the repository c works in
	for i, arg := range c.Args {
		if arg == "-C" && i+1 < len(c.Args) {
			at = append(at, arg, c.Args[i+1])
		} else if strings.HasPrefix(arg, "--git-dir=") {
			at = append(at, arg)
		}
	}
	settings := hardenedGit(append(at, gitTransportSettings...)...).Cmd
	settings.Dir = c.Dir
	if err := checkGitTransport(settings); err != nil {
		c.Err = err // c does not start
		return
	}
	for _, v := range vars {
		if key, ok := strings.CutPrefix(v, gitReadMark); ok {
			useGitRead(c, key)
			return
		}
	}
	limitGit(c)
}

// gitTransportSettings: the arguments that list the settings of a checkout which change how Git reaches a remote.
var gitTransportSettings = []string{"config", "--name-only", "--get-regexp",
	`^(url\.|https?\.|credential\.|hook\.|core\.(gitproxy|sshcommand|alternaterefscommand|askpass)$|gc\.recentobjectshook$|remote\.(https://|ssh://|git@|.*\.(proxy|vcs|uploadpack|receivepack)$))`}

// checkGitTransport runs c, a gitTransportSettings listing, and refuses a checkout that has any; the error names one.
func checkGitTransport(c *exec.Cmd) error {
	out, err := boundedOutput(c, probeWait)
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 { // none is set
		return nil
	}
	name, _, _ := strings.Cut(string(out), "\n")
	section, _, _ := strings.Cut(name, ".")
	if err != nil || section == "" {
		return errors.New("the Git configuration of the checkout could not be read")
	}
	code := contract.CheckoutSetting + section + "-" + name[strings.LastIndex(name, ".")+1:]
	return errors.New(code + ": " + contract.CheckoutSettingStep(code))
}

// gitProtocols: how the executor's own Git reaches a remote; the tests add file.
var gitProtocols = "https:ssh"

// limitGit: c, a Git process of the executor at a remote, uses gitProtocols and no submodules, and asks no other remote for a
// missing object; args are more Git options.
func limitGit(c *exec.Cmd, args ...string) {
	setEnvKV(c, "GIT_ALLOW_PROTOCOL="+gitProtocols, "GIT_NO_LAZY_FETCH=1")
	c.Args = slices.Insert(c.Args, 1, append([]string{"-c", "fetch.recurseSubmodules=false", "-c", "push.gpgSign=false"}, args...)...)
}

// removeConnection deletes <dir>/<name> (deploy key and its files) after the last project using it was archived. The
// name is one plain path segment; an absent directory counts as removed.
func removeConnection(dir, name string) bool {
	if dir == "" || name == "" || name == "." || name == ".." || !onlyBytes(name, func(b byte) bool { return alnum(b) || b == '-' || b == '_' || b == '.' }) {
		return false
	}
	return os.RemoveAll(filepath.Join(dir, name)) == nil
}
