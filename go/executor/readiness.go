package main

// Project readiness: read-only checks for this host's environments. Each check is ok|failed with a reason; no raw stderr
// or secrets leave the host.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fleet/contract"
	"fleet/obs"
	"fleet/projectpublisher"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

func check(name, target string, failed string) contract.ReadinessCheck {
	if failed == "" {
		return contract.ReadinessCheck{Check: name, Target: target, Status: contract.CheckStatusOk}
	}
	return contract.ReadinessCheck{Check: name, Target: target, Status: contract.CheckStatusFailed, Reason: &failed}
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
		if c.Status == contract.CheckStatusOk || c.ReportOnly() {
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
	text := "readiness-check-failed: " + strings.Join(failed, ", ")
	return cmp.Or(readCause(text), text)
}

// projectCheck runs the short command the project declares (scripts.check) in its checkout on this host, with the
// environment of its setup script. No output leaves the host: the reason is the exit code.
func projectCheck(ctx context.Context, command, dir string) string {
	c := cleanCmd("sh", "-c", command)
	c.Dir = dir
	err := boundedRunContext(ctx, c.Cmd, probeWait)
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

func cleanupReadiness(ctx context.Context, project contract.ProjectContext, host string) contract.ReadinessCheck {
	if project.Cleanup != nil {
		for _, raw := range project.Cleanup.KeepWhen {
			var reason string
			if json.Unmarshal(raw, &reason) != nil || !slices.Contains(worktreeKeepReasons, reason) {
				return check(contract.CheckHostCleanup, host, "invalid-cleanup-keep-reason")
			}
		}
	}
	result := check(contract.CheckHostCleanup, host, "")
	if project.Scripts == nil || project.Scripts.Teardown == nil {
		return result
	}
	command := cleanCmd("sh", "-n", "-c", *project.Scripts.Teardown)
	if err := boundedRunContext(ctx, command.Cmd, probeWait); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return check(contract.CheckHostCleanup, host, "invalid-teardown-script")
		}
		result.Status = contract.CheckStatusUnknown
	}
	return result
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

// gitReason classifies the stderr of a git call (verb: ls-remote, push) without passing it on.
func gitReason(verb string, code int, stderr string) string {
	e := strings.ToLower(stderr)
	kind := "unclassified"
	switch {
	case contract.GitNetworkFailure(e):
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

// claudePlacement: FLEET_CLAUDE_PLACEMENT is mac, windows-wsl or linux-server and must match the platform (WSL from the kernel release).
func claudePlacement(setting, goos, release string) (string, error) {
	wsl := goos == "linux" && strings.Contains(strings.ToLower(release), "microsoft")
	switch {
	case setting == "":
		return "", errors.New("claude-placement-unset")
	case setting == "mac" && goos == "darwin":
		return "mac", nil
	case setting == "windows-wsl" && wsl:
		return "windows-wsl", nil
	case setting == "linux-server" && goos == "linux" && !wsl:
		return "linux-server", nil
	case setting == "mac" || setting == "windows-wsl" || setting == "linux-server":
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
	project = gitReadsFor(project, obs.RunOf(ctx).ProjectID, obs.RunOf(ctx).ExecutionID)
	checks := []contract.ReadinessCheck{cleanupReadiness(ctx, project, host)}
	if _, err := resolveAttemptContextWithContext(ctx, project, host, projectRootsFor(project, host), denied, ""); err != nil {
		checks = append(checks, check("instruction-sources", host, err.Error()))
	} else if project.ContextSources != nil {
		checks = append(checks, check("instruction-sources", host, ""))
	}
	// A repository with a checkout here is fetched into it, as the work does; without one it can only be listed.
	checkRemote := func(r *contract.ProjectRepo, checkout string) contract.ReadinessCheck {
		_, span := obs.Start(ctx, "project.repo.read", obs.KindInternal)
		span.Set("fleet.repo", str0(r.Id))
		remote := str0(r.Remote)
		access, aerr := gitEnv(project, r, connectionsDir())
		failed := ""
		var probeErr error
		switch {
		case !validRemote(remote):
			failed = "invalid-remote"
		case aerr != nil:
			failed = aerr.Error()
		default:
			var stderr tailBuf
			var gitErr error
			run := func(g *exec.Cmd) error {
				if g.Stderr != nil {
					g.Stderr = io.MultiWriter(g.Stderr, &stderr)
				} else {
					g.Stderr = &stderr
				}
				gitErr = boundedRunContext(ctx, g, probeWait)
				return gitErr
			}
			var err error
			if checkout != "" {
				err = fetchApart(run, checkout, r, access, "HEAD")
			} else {
				g := cleanCmd("git", "-c", "core.hooksPath=/dev/null", "--git-dir=/dev/null", "ls-remote", "--exit-code", "--", remote, "HEAD")
				gitApply(g.Cmd, access)
				err = run(g.Cmd)
			}
			if err != nil {
				var exit *exec.ExitError
				switch {
				case gitErr == nil:
					failed = err.Error()
				case errors.As(gitErr, &exit):
					failed = gitReason("ls-remote", exit.ExitCode(), stderr.String())
					if refusedRead.MatchString(stderr.String()) {
						failed = contract.GitReadRefused + ": " + failed
					}
				case errors.Is(gitErr, context.DeadlineExceeded), errors.Is(gitErr, context.Canceled):
					failed = "ls-remote-deadline"
					probeErr = err
				default:
					failed = "git-unavailable"
					probeErr = err
				}
			}
		}
		target := remote
		if r.Id != nil {
			target = *r.Id
		}
		result := check("remote", target, failed)
		if failed == "" && checkout != "" {
			result.Reason = new(contract.CheckFetched)
		}
		if probeErr != nil {
			span.End(probeErr)
		} else {
			endReadinessSpan(ctx, span, failed == "")
		}
		return result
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
			// The repository this checkout holds: another one is not fetched into it.
			checkout := ""
			if resolved, err := canon(path); f == "" && err == nil && !overlaps(resolved, denied) && gitRepo(project, env.Repo) == r {
				checkout = path
			}
			checks = append(checks, checkRemote(r, checkout))
			ref, parsed := contract.ParseRepoRemote(str0(r.Remote), str0(r.Forge), str0(r.Host))
			// The App repository's push goes through the publisher; a repository this host may not publish is refused below.
			if checkout != "" && parsed && project.Execution != nil && project.Execution.Forge != nil && *project.Execution.Forge &&
				!projectpublisher.Required(ref) && forgeRepoGrantedRef(ref) {
				checks = append(checks, pushDryRun(ctx, *r, ref, checkout))
			}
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
			checks = append(checks, checkRemote(&project.Repos[i], ""))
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
		projectID := obs.RunOf(ctx).ProjectID
		if projectID == "" {
			_ = json.Unmarshal(pp.Rest["projectId"], &projectID)
		}
		for _, repo := range project.Repos {
			if ctx.Err() != nil {
				return contract.Readiness{}
			}
			checks = append(checks, forgeReadinessChecksContext(ctx, projectID, repo, host)...)
			ref, ok := contract.ParseRepoRemote(str0(repo.Remote), str0(repo.Forge), str0(repo.Host))
			if ok && projectpublisher.Required(ref) && host == projectpublisher.Executor {
				// An older publisher answers nothing: no check, nothing was tested.
				if reason := projectpublisher.ProbePush(ctx, ref.Slug).Push; reason != "" {
					checks = append(checks, pushCheck(repo, strings.TrimPrefix(reason, "ok")))
				}
			}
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
			failed, started := "", false
			var err error
			if tool == "browser" {
				if siteAccessDeclared(browserProject(payload), project.AgentSiteAccess) {
					if !browserRuntime() {
						failed = "coding-tool-unready: browser-runtime-unready"
					}
					checks = append(checks, check("tool:"+tool, name, failed))
					continue
				}
				if legacyBrowser == nil {
					err = errors.New("browser-runtime-unready")
				} else {
					_, _, err = legacyBrowser(payload, home) // it starts the browser on every path without an error
					started = err == nil
				}
				if err != nil {
					failed = "coding-tool-unready: " + err.Error()
				}
			} else if err = codingToolContext(ctx, tool, home); err != nil {
				failed = "coding-tool-unready: " + err.Error()
			}
			c := check("tool:"+tool, name, failed)
			if started {
				c.Reason = new(contract.CheckStarted)
			}
			checks = append(checks, c)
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
