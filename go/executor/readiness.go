package main

// Project readiness: read-only checks for this host's environments. Each check is ok|failed with a reason; no raw stderr
// or secrets leave the host.

import (
	"context"
	"errors"
	"fleet/contract"
	"fleet/projectpublisher"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

func check(name, target string, failed string) contract.ReadinessCheck {
	switch {
	case failed == "":
		return contract.ReadinessCheck{Check: name, Target: target, Status: contract.CheckStatusOk}
	case noAnswer(failed): // a test that got no answer refuses nothing
		return contract.ReadinessCheck{Check: name, Target: target, Status: contract.CheckStatusUnknown, Reason: &failed}
	}
	return contract.ReadinessCheck{Check: name, Target: target, Status: contract.CheckStatusFailed, Reason: &failed}
}

func noAnswer(reason string) bool {
	return anyIn(reason, "network-unreachable", "-deadline", "forge-unreachable")
}

// networkFailed: git, gh or glab says it did not get through; lowercase signs of their messages.
func networkFailed(stderr string) bool {
	return anyIn(strings.ToLower(stderr), "could not resolve host", "network is unreachable", "connection timed out", "connection refused",
		"operation timed out", "temporary failure in name resolution", "failed to connect to", "error connecting to",
		"dial tcp", "i/o timeout", "returned error: 5", "connection reset")
}

// sharedAnswerTTL: the answer of one service, credential and host is shared between projects this long.
const sharedAnswerTTL = 5 * time.Minute

type sharedAnswer struct {
	at    time.Time
	value any
}

var sharedAnswers = struct {
	sync.Mutex
	m map[string]sharedAnswer
}{m: map[string]sharedAnswer{}}

// answerShared runs test, or answers what it answered under key within sharedAnswerTTL.
func answerShared[T any](ctx context.Context, key string, test func() T) T {
	sharedAnswers.Lock()
	a, ok := sharedAnswers.m[key]
	sharedAnswers.Unlock()
	if ok && time.Since(a.at) < sharedAnswerTTL {
		return a.value.(T)
	}
	value := test()
	if ctx.Err() == nil {
		sharedAnswers.Lock()
		sharedAnswers.m[key] = sharedAnswer{at: time.Now(), value: value}
		sharedAnswers.Unlock()
	}
	return value
}

// notOffered: a role's harness this host does not offer on purpose (no account of it in the registry, or Claude with no
// placement set: PDS18 runs no Claude). It is no failure: dispatch never sends that harness here. The check stays ok and
// names the harness, so readiness still says what the host would not run.
func notOffered(harness, target string) contract.ReadinessCheck {
	r := "not-offered"
	return contract.ReadinessCheck{Check: "harness:" + harness, Target: target, Status: contract.CheckStatusOk, Reason: &r}
}

// readinessFailure: the reason a failed readiness records, naming each failed check and its reason
// ("readiness-check-failed: checkout checkout-missing, remote connection-missing"), so the run's cause says which check
// failed and the plain sentence can be specific (contracts/vocabulary.json causes).
func readinessFailure(r contract.Readiness) string {
	var failed []string
	for _, c := range r.Checks {
		if c.Status == contract.CheckStatusOk || c.ProjectPolicy() {
			continue
		}
		f := c.Check
		if c.Reason != nil && *c.Reason != "" {
			f += " " + *c.Reason
		}
		failed = append(failed, f)
	}
	if len(failed) == 0 {
		return "readiness-check-failed"
	}
	return "readiness-check-failed: " + strings.Join(failed, ", ")
}

// projectCheck runs the short command the project declares (scripts.check) in its checkout on this host, with the
// environment of its setup script. No output leaves the host: the reason is the exit code.
func projectCheck(ctx context.Context, command, dir string) string {
	c := cleanCmd("sh", "-c", command)
	c.Dir = dir
	err := boundedRunContext(ctx, c, probeWait)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &exit):
		return "project-check-exit-" + itoa(exit.ExitCode())
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "project-check-deadline"
	}
	return "project-check-not-run"
}

func validRemote(r string) bool {
	if strings.HasPrefix(r, "-") {
		return false
	}
	for _, p := range []string{"https://", "ssh://", "git@"} {
		if strings.HasPrefix(r, p) {
			return true
		}
	}
	return false
}

func anyIn(s string, xs ...string) bool {
	for _, x := range xs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

// credentialStamp changes when a credential is replaced, so an old answer is not shared for the new one. A folder
// stands for the forge sign-in files inside it.
func credentialStamp(paths ...string) string {
	var out strings.Builder
	for _, path := range paths {
		for _, file := range []string{path, filepath.Join(path, "hosts.yml"), filepath.Join(resolveGlabStore(path), "config.yml")} {
			if st, err := os.Stat(file); err == nil {
				fmt.Fprintf(&out, "%d.", st.ModTime().UnixNano())
			}
		}
	}
	return out.String()
}

// gitReason classifies the stderr of a git call (verb: ls-remote for a read, push) without passing it on.
func gitReason(verb string, code int, stderr string) string {
	e := strings.ToLower(stderr)
	kind := "unclassified"
	switch {
	case networkFailed(e):
		kind = "network-unreachable"
	case anyIn(e, "could not be found or you don't have permission", "could not be found or you do not have permission"):
		// GitLab's one answer for a missing project and for a key not added to it: the two cannot be told apart.
		kind = "repo-missing-or-denied"
	case anyIn(e, "permission denied", "authentication failed", "could not read username", "host key verification failed", "invalid username or password"):
		kind = "auth-denied"
	case anyIn(e, "repository not found", "does not appear to be a git repository", "not found"):
		kind = "repo-missing"
	case code == 2:
		kind = "head-missing"
	}
	return verb + "-" + kind + "-exit-" + itoa(code)
}

// claudePlacement: FLEET_CLAUDE_PLACEMENT is mac or windows-wsl and must match the platform (WSL from the kernel release).
func claudePlacement(setting, goos, release string) (string, error) {
	wsl := goos == "linux" && strings.Contains(strings.ToLower(release), "microsoft")
	switch {
	case setting == "":
		return "", errors.New("claude-placement-unset")
	case setting == "mac" && goos == "darwin":
		return "mac", nil
	case setting == "windows-wsl" && wsl:
		return "windows-wsl", nil
	case setting == "mac" || setting == "windows-wsl":
		return "", errors.New("claude-placement-platform-mismatch")
	}
	return "", errors.New("claude-placement-invalid")
}

func claudePlacementHere() (string, error) {
	r, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	return claudePlacement(os.Getenv("FLEET_CLAUDE_PLACEMENT"), runtime.GOOS, string(r))
}

// accountView: the readiness fields of one FLEET_NATIVE_ACCOUNTS entry; a field of another type reads as absent and an
// entry that is not an object has none.
type accountView struct {
	Harness    jsonValue `json:"harness"`
	Readiness  jsonValue `json:"readiness"`
	Home       string    `json:"home"`
	NativeHome jsonValue `json:"nativeHome"`
}

func (e *executor) readiness(payload any, registry string, forbidden ...[]string) contract.Readiness {
	var denied []string
	if len(forbidden) > 0 {
		denied = forbidden[0]
	}
	return collectReadiness(context.Background(), payload, e.host, registry, denied, e.prepareBrowser)
}

type legacyReadinessBrowser func(any, string) (M, *browserAuthority, error)

// collectReadiness reads host prerequisites. Only legacy synchronous callers
// provide an executor-bound browser callback. Declared web uses its own probe.
func collectReadiness(ctx context.Context, payload any, host, registry string, denied []string, legacyBrowser legacyReadinessBrowser) contract.Readiness {
	pp, err := contractOf[contract.ProjectPayload](payload)
	project, perr := projectContext(pp.Project)
	if err != nil || perr != nil {
		reason := "invalid project payload"
		if perr != nil {
			reason = perr.Error()
		}
		return contract.Readiness{HostId: host, Ok: false, Checks: []contract.ReadinessCheck{check("project", host, reason)}}
	}
	checks := []contract.ReadinessCheck{}
	if _, err := resolveAttemptContextWithContext(ctx, project, host, projectRootsFor(project, host), denied, ""); err != nil {
		checks = append(checks, check("instruction-sources", host, err.Error()))
	} else if project.ContextSources != nil {
		checks = append(checks, check("instruction-sources", host, ""))
	}
	// Every repository is fetched as the work does, into its checkout here or else into a throwaway one. With pushWanted
	// the same repository asks for the write right with a dry-run push.
	checkRemote := func(r *contract.ProjectRepo, checkout string, pushWanted bool) []contract.ReadinessCheck {
		remote := str0(r.Remote)
		ref, parsed := contract.ParseRepoRemote(remote, str0(r.Forge), str0(r.Host))
		// No push check for a repository this host does not publish: no credential may be used for it.
		pushWanted = pushWanted && parsed && !projectpublisher.Required(ref) && forgeRepoGrantedRef(ref) &&
			project.Execution != nil && project.Execution.Forge != nil && *project.Execution.Forge
		access, aerr := gitEnv(project, r, connectionsDir())
		type gitAnswer struct{ read, push string }
		var got gitAnswer
		switch {
		case !validRemote(remote):
			got.read = "invalid-remote"
		case aerr != nil:
			got.read = aerr.Error()
		default:
			store := os.Getenv("FLEET_FORGE_CONFIG_DIR")
			key := strings.Join([]string{"git", remote, str0(r.Connection), connectionsDir(), store, strconv.FormatBool(pushWanted),
				credentialStamp(filepath.Join(connectionsDir(), str0(r.Connection), "id_ed25519"), store)}, "|")
			got = answerShared(ctx, key, func() (out gitAnswer) {
				dir, temp := checkout, checkout == ""
				args := []string{"--no-write-fetch-head"}
				if temp {
					tmp, err := os.MkdirTemp("", "fleet-readiness-git-")
					if err != nil {
						return gitAnswer{read: "git-unavailable"}
					}
					defer os.RemoveAll(tmp)
					if boundedRunContext(ctx, cleanCmd("git", "init", "--quiet", "--bare", tmp), probeWait) != nil {
						return gitAnswer{read: "git-unavailable"}
					}
					dir, args = tmp, []string{"--depth=1"}
				}
				g := cleanCmd("git", append(append([]string{"-c", "core.hooksPath=/dev/null", "-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "protocol.ssh.allow=always",
					"-C", dir, "fetch", "--quiet", "--no-tags", "--no-auto-maintenance", "--recurse-submodules=no"}, args...), "--", remote, "HEAD")...)
				gitApply(g, access)
				var stderr tailBuf
				g.Stderr = &stderr
				err := boundedRunContext(ctx, g, probeWait)
				var exit *exec.ExitError
				switch {
				case errors.As(err, &exit):
					return gitAnswer{read: gitReason("ls-remote", exit.ExitCode(), stderr.String())}
				case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
					return gitAnswer{read: "ls-remote-deadline"}
				case err != nil:
					return gitAnswer{read: "git-unavailable"}
				}
				if pushWanted {
					source := "" // the checkout's HEAD
					if temp {
						head, err := boundedOutput(cleanCmd("git", "-C", dir, "rev-parse", "FETCH_HEAD"), probeWait)
						if err != nil {
							return gitAnswer{push: "push-check-failed"}
						}
						source = strings.TrimSpace(string(head))
					}
					out.push = pushDryRun(ctx, *r, ref, dir, source)
				}
				return out
			})
		}
		target := remote
		if r.Id != nil {
			target = *r.Id
		}
		result := check("remote", target, got.read)
		if got.read != "" {
			return []contract.ReadinessCheck{result}
		}
		result.Reason = new(contract.CheckFetched)
		if !pushWanted {
			return []contract.ReadinessCheck{result}
		}
		return []contract.ReadinessCheck{result,
			check("push", contract.ForgeMergeTarget(remote, firstStr(str0(r.DefaultBranch), "main")), got.push)}
	}
	boundHere := false
	checkedRepos := map[int]bool{}
	for _, env := range project.Environments {
		if ctx.Err() != nil {
			return contract.Readiness{}
		}
		if str0(env.HostId) != host {
			continue
		}
		boundHere = true
		path := str0(env.CheckoutPath)
		f := ""
		if !exists(filepath.Join(path, ".git")) {
			f = "checkout-missing"
		}
		checks = append(checks, check("checkout", path, f))
		if f == "" && project.Scripts != nil && str0(project.Scripts.Check) != "" {
			checks = append(checks, check("project-check", path, projectCheck(ctx, *project.Scripts.Check, path)))
		}
		for i := range project.Repos {
			r := &project.Repos[i]
			if env.Repo != nil && (r.Id == nil || *r.Id != *env.Repo) {
				continue
			}
			checkedRepos[i] = true
			checkout := path
			if f != "" {
				checkout = ""
			}
			checks = append(checks, checkRemote(r, checkout, true)...)
		}
		if project.Scripts != nil && project.Scripts.Setup != nil {
			first := ""
			if fs := strings.Fields(*project.Scripts.Setup); len(fs) > 0 {
				first = fs[0]
			}
			f := ""
			if strings.Contains(first, "/") && !exists(filepath.Join(path, first)) {
				f = "setup-script-missing"
			}
			checks = append(checks, check("setup", first, f))
		}
	}
	if !boundHere && len(project.Repos) > 0 {
		checks = append(checks, check("checkout", host, "checkout-missing"))
	}
	for i := range project.Repos {
		if ctx.Err() != nil {
			return contract.Readiness{}
		}
		if !checkedRepos[i] {
			checks = append(checks, checkRemote(&project.Repos[i], "", boundHere)...)
		}
	}
	for i := range project.Repos {
		r := &project.Repos[i]
		ref, ok := contract.ParseRepoRemote(str0(r.Remote), str0(r.Forge), str0(r.Host))
		if !ok {
			continue
		}
		target := ref.Slug
		if ref.Provider == "gitlab" {
			target = ref.Host + "/" + ref.Slug
		}
		f := ""
		if !forgeRepoGrantedRef(ref) {
			f = "forge-repository-not-granted"
		}
		checks = append(checks, check("forge-repo", target, f))
	}
	var harnesses []string
	for _, v := range project.Roles {
		harnesses = append(harnesses, v)
	}
	var accounts map[string]accountView
	if registry != "" {
		if b, err := os.ReadFile(registry); err == nil {
			if all, err := dec(string(b)); err == nil {
				if entries, ok := all.(M); ok {
					accounts = map[string]accountView{}
					for name, raw := range entries {
						accounts[name] = typed[accountView](raw)
					}
				}
			}
		}
	}
	// A role's harness is offered here when the host's registry holds an account of it, and Claude also needs its
	// placement set; a harness left off on purpose is reported once as not offered and gets no checks of its own.
	offered := func(h string) bool {
		if accounts == nil {
			return true // unknown without the registry: its own failed check says so
		}
		if h == "claude" {
			if _, err := claudePlacementHere(); err != nil && err.Error() == "claude-placement-unset" {
				return false
			}
		}
		for _, a := range accounts {
			if ah, _ := valStr(a.Harness); ah == h {
				return true
			}
		}
		return false
	}
	var kept []string
	for _, h := range sortedUnique(harnesses) {
		if offered(h) {
			kept = append(kept, h)
		} else {
			checks = append(checks, notOffered(h, host))
		}
	}
	roleHarnesses := len(harnesses) > 0
	harnesses = kept
	has := func(h string, isStr bool) bool { return isStr && slices.Contains(harnesses, h) }
	if roleHarnesses {
		if accounts == nil {
			checks = append(checks, check("accounts", host, "registry-unavailable"))
		} else {
			for _, name := range sortedKeysOf(accounts) {
				a := accounts[name]
				if !has(valStr(a.Harness)) {
					continue
				}
				f := ""
				if r, isStr := valStr(a.Readiness); a.Readiness.Set && !(isStr && r == "ready") {
					f = "login-absent"
				}
				checks = append(checks, check("account", name, f))
			}
		}
	}
	if has("claude", true) {
		var homes []string
		for _, name := range sortedKeysOf(accounts) {
			a := accounts[name]
			if h, _ := valStr(a.Harness); h == "claude" {
				if home, ok := valStr(a.NativeHome); ok {
					homes = append(homes, home)
				}
			}
		}
		pl, perr := claudePlacementHere()
		checks = append(checks, claudeChecks(host, pl, perr, homes)...)
	}
	codingHarnesses := map[string]bool{}
	for role, profile := range project.ProfileIds {
		if projectRequirements(project, profile) != nil && has(project.Roles[role], true) {
			codingHarnesses[project.Roles[role]] = true
		}
	}
	execution := contract.ProjectExecution{}
	if project.Execution != nil {
		execution = *project.Execution
	}
	if len(execution.Profiles) == 0 {
		for _, h := range harnesses {
			codingHarnesses[h] = true
		}
	}
	if (len(execution.Profiles) == 0 || len(codingHarnesses) > 0) && len(execution.Tools) > 0 && len(accounts) == 0 {
		checks = append(checks, check("coding-tools", host, "managed-account-unavailable"))
	}
	if (len(execution.Profiles) == 0 || len(codingHarnesses) > 0) && execution.Forge != nil && *execution.Forge {
		var forgeErr string
		if repo := gitRepo(project, nil); repo != nil {
			forgeErr = publishingReadinessContext(ctx, ctx, str0(repo.Remote), str0(repo.Forge), str0(repo.Host))
		} else {
			forgeErr = "forge-repository-not-granted"
		}
		checks = append(checks, check("forge", host, forgeErr))
	}
	if execution.Forge != nil && *execution.Forge {
		for _, repo := range project.Repos {
			if ctx.Err() != nil {
				return contract.Readiness{}
			}
			store := os.Getenv("FLEET_FORGE_CONFIG_DIR")
			ref, ok := contract.ParseRepoRemote(str0(repo.Remote), str0(repo.Forge), str0(repo.Host))
			if ok && projectpublisher.Required(ref) && host == projectpublisher.Executor && forgeRepoGrantedRef(ref) {
				checks = append(checks, answerShared(ctx, "app-push", func() []contract.ReadinessCheck {
					// The synchronous path has no deadline of its own: a stalled GitHub must not hold the host's commands.
					bounded, cancel := context.WithTimeout(ctx, mergeProbeWait)
					defer cancel()
					v := projectpublisher.ProbePush(bounded)
					out := contract.ReadinessCheck{Check: "push", Target: contract.ForgeMergeTarget(str0(repo.Remote), firstStr(str0(repo.DefaultBranch), "main")), Status: contract.CheckStatusOk}
					switch {
					case v.PushAccepted == nil: // the publisher is away or older: nothing was tested
						return nil
					case !*v.PushAccepted:
						// git's answer is not passed on: a refusal shows in the merge check, which reads the token's right.
						out.Status, out.Reason = contract.CheckStatusUnknown, new("push-unconfirmed")
					}
					return []contract.ReadinessCheck{out}
				})...)
			}
			key := strings.Join([]string{"merge", host, str0(repo.Remote), str0(repo.DefaultBranch), store, credentialStamp(store)}, "|")
			checks = append(checks, answerShared(ctx, key, func() []contract.ReadinessCheck { return forgeReadinessChecksContext(ctx, repo, host) })...)
		}
	}
	for _, name := range sortedKeysOf(accounts) {
		a := accounts[name]
		harness, _ := valStr(a.Harness)
		if r, isStr := valStr(a.Readiness); !codingHarnesses[harness] || (isStr && r != "ready") {
			continue
		}
		home := a.Home
		for _, tool := range execution.Tools {
			if ctx.Err() != nil {
				return contract.Readiness{}
			}
			failed := ""
			var err error
			if tool == "browser" {
				// Without a callback the start is the host's shared one (requiresBrowserLaunch).
				if project.AgentSiteAccess != nil || legacyBrowser == nil {
					if !browserRuntime() {
						failed = "coding-tool-unready: browser-runtime-unready"
					}
					checks = append(checks, check("tool:"+tool, name, failed))
					continue
				}
				if _, _, err = legacyBrowser(payload, home); err != nil {
					failed = "coding-tool-unready: " + err.Error()
				}
			} else if err = codingToolContext(ctx, tool, home); err != nil {
				failed = "coding-tool-unready: " + err.Error()
			}
			result := check("tool:"+tool, name, failed)
			if tool == "browser" && failed == "" {
				result.Reason = new(contract.CheckStarted) // legacyBrowser's probe starts it
			}
			checks = append(checks, result)
		}
	}
	result := contract.Readiness{HostId: host, Checks: checks}
	result.Ok = result.HostPasses()
	return result
}

// claudeChecks: the placement, and on WSL the login (.credentials.json) of each Claude account home; presence only.
func claudeChecks(host, placement string, perr error, homes []string) []contract.ReadinessCheck {
	f := ""
	if perr != nil {
		f = perr.Error()
	}
	out := []contract.ReadinessCheck{check("claude-placement", host, f)}
	if perr == nil && placement == "windows-wsl" {
		if len(homes) == 0 {
			out = append(out, check("claude-login", host, "claude-account-absent"))
		}
		for _, h := range homes {
			f := ""
			if !isFile(filepath.Join(h, ".credentials.json")) {
				f = "claude-login-absent"
			}
			out = append(out, check("claude-login", h, f))
		}
	}
	return out
}

// projectRequirements uses the execution's frozen project and profile.
func projectRequirements(project contract.ProjectContext, profile string) *contract.ProjectExecution {
	if project.Execution == nil {
		return nil
	}
	ids := project.Execution.Profiles
	if len(ids) == 0 || slices.Contains(ids, profile) {
		return project.Execution
	}
	return nil
}

// sortedUnique: xs without repeats, sorted.
func sortedUnique(xs []string) []string {
	out := slices.Clone(xs)
	slices.Sort(out)
	return slices.Compact(out)
}
