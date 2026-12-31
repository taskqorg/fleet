package main

// Worktree lifecycle: roots, base, branch, links, setup, teardown; trial worktrees for lab scripts.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fleet/contract"
	"fleet/obs"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// setAsideStale renames a working-area directory that is no git worktree (no .git: an interrupted teardown removed
// the link and left the files) to <dir>.stale-<unix ms>, so git worktree add gets an empty path. Nothing is deleted:
// the files may hold the session's only copy of its work. 2026-11-24: such a leftover failed every start of a session.
func setAsideStale(w string) error {
	if _, err := os.Lstat(w); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return os.Rename(w, w+".stale-"+strconv.FormatInt(time.Now().UnixMilli(), 10))
}

// removeStale deletes the <w>.stale-* copies setAsideStale made (links inside are removed, never followed).
func removeStale(w string) {
	stale, _ := filepath.Glob(w + ".stale-*")
	for _, p := range stale {
		makeTreeWritable(p)
		os.RemoveAll(p)
	}
}

// gitFsync: Git's default fsyncs refs but not loose objects, so an unclean shutdown (a killed WSL VM) could keep a new
// branch ref and lose the fetched commit it names; every later fetch then fails with "bad object". committed adds
// loose objects.
const gitFsync = "committed"

// hardenedGit: cleared environment, no system or global config, hooks and fsmonitor off, file protocol refused, objects
// and refs fsynced.
func hardenedGit(args ...string) *obs.Cmd {
	c := obs.Command("git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "protocol.file.allow=never", "-c", "core.fsync=" + gitFsync}, args...)...)
	c.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	if p, ok := os.LookupEnv("PATH"); ok {
		c.Env = append(c.Env, "PATH="+p)
	}
	return c
}

// cleanCmd: child environment from an allowlist only, never executor secrets.
func cleanCmd(name string, args ...string) *obs.Cmd {
	return cleanCmdContext(context.Background(), name, args...)
}

func cleanCmdContext(ctx context.Context, name string, args ...string) *obs.Cmd {
	c := obs.CommandContext(ctx, name, args...)
	c.Env = []string{}
	keys := []string{"PATH", "HOME", "SSH_AUTH_SOCK", "LANG"}
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			c.Env = append(c.Env, k+"="+v)
		}
	}
	return c
}

func splitRoots() []string {
	var v []string
	for _, s := range strings.Split(os.Getenv("FLEET_PROJECT_ROOTS"), ":") {
		if strings.HasPrefix(s, "/") {
			v = append(v, s)
		}
	}
	return v
}

func canon(p string) (string, error) {
	a, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(a)
}

// under is Path::starts_with: component-wise prefix.
func under(p, root string) bool {
	return p == root || strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/")
}

func projectRoots() []string {
	var v []string
	for _, s := range splitRoots() {
		if c, err := canon(s); err == nil {
			v = append(v, c)
		}
	}
	return v
}

// projectRootsFor: the checkouts the project's environments declare for this host, then FLEET_PROJECT_ROOTS as an extra
// allow-list. A project's environment is its own allow-list, so a new project needs no edit of the host's env file
// (DAM Lab, 2026-11-25: owner-mac lacked /Users/kirs/Projects/dam and every Claude trial waited unplaced). The
// forbidden directories still apply to both.
func projectRootsFor(project contract.ProjectContext, host string) []string {
	v := []string{}
	for _, e := range project.Environments {
		if str0(e.HostId) == host && e.CheckoutPath != nil && strings.HasPrefix(*e.CheckoutPath, "/") {
			if c, err := canon(*e.CheckoutPath); err == nil {
				v = append(v, c)
			}
		}
	}
	return append(v, projectRoots()...)
}

// reportedRoots: the roots as configured and as resolved, for the coordinator's check.
func reportedRoots() []string {
	v := append(splitRoots(), projectRoots()...)
	sort.Strings(v)
	out := []string{}
	for i, s := range v {
		if i == 0 || s != v[i-1] {
			out = append(out, s)
		}
	}
	return out
}

// hostEnvironment selects this host's environment for the primary repository, preferring an
// explicitly labelled repo match with a checkout path over an unlabelled fallback so checkout,
// credentials, and publishing agree.
func hostEnvironment(project contract.ProjectContext, host string) (*contract.ProjectEnvironment, *contract.ProjectRepo) {
	if en, repo := hostEnvironmentFor(project, host, true); en != nil {
		return en, repo
	}
	return hostEnvironmentFor(project, host, false)
}

// hostEnvironmentForCheckout binds git credentials and publishing to the actual checkout directory
// when one is active (such as an explicit workingDirectory targeting a secondary repository).
// When explicit is true, an unbindable checkout returns (nil, nil) rather than falling back to the
// primary repository.
func hostEnvironmentForCheckout(project contract.ProjectContext, host, checkoutPath string, explicit bool) (*contract.ProjectEnvironment, *contract.ProjectRepo) {
	if checkoutPath != "" {
		if out, err := hardenedGit("-C", checkoutPath, "remote", "get-url", "origin").Output(); err == nil {
			origin := strings.TrimSpace(string(out))
			if origin != "" {
				for i := range project.Repos {
					r := &project.Repos[i]
					want, ok := contract.ParseRepoRemote(str0(r.Remote), str0(r.Forge), str0(r.Host))
					if !ok {
						continue
					}
					actual, ok2 := contract.ParseRepoRemote(origin, str0(r.Forge), str0(r.Host))
					if !ok2 {
						actual, ok2 = contract.ParseRepoRemote(origin, "", "")
					}
					if !ok2 || !strings.EqualFold(actual.Provider, want.Provider) || !strings.EqualFold(actual.Host, want.Host) || !strings.EqualFold(actual.Slug, want.Slug) {
						continue
					}
					for j := range project.Environments {
						en := &project.Environments[j]
						if str0(en.HostId) == host && en.CheckoutPath != nil && *en.CheckoutPath != "" && sameCheckoutPath(checkoutPath, *en.CheckoutPath) {
							return en, r
						}
					}
					if r.Id != nil {
						for j := range project.Environments {
							en := &project.Environments[j]
							if str0(en.HostId) == host && en.Repo != nil && *en.Repo == *r.Id {
								return en, r
							}
						}
					}
					return nil, r
				}
				if explicit {
					return nil, nil
				}
			}
		}
		for i := range project.Environments {
			en := &project.Environments[i]
			if str0(en.HostId) != host || en.CheckoutPath == nil || *en.CheckoutPath == "" || !sameCheckoutPath(checkoutPath, *en.CheckoutPath) {
				continue
			}
			if en.Repo != nil {
				return en, gitRepo(project, en.Repo)
			}
			if !explicit || len(project.Repos) <= 1 {
				return en, gitRepo(project, nil)
			}
			return nil, nil
		}
		if explicit {
			return nil, nil
		}
	}
	return hostEnvironment(project, host)
}

func sameCheckoutPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ra, errA := filepath.EvalSymlinks(ca)
	rb, errB := filepath.EvalSymlinks(cb)
	return errA == nil && errB == nil && ra == rb
}

func hostEnvironmentFor(project contract.ProjectContext, host string, requireCheckout bool) (*contract.ProjectEnvironment, *contract.ProjectRepo) {
	primary := gitRepo(project, nil)
	hasPath := func(en *contract.ProjectEnvironment) bool {
		return !requireCheckout || (en.CheckoutPath != nil && *en.CheckoutPath != "")
	}
	var fallback *contract.ProjectEnvironment
	for i := range project.Environments {
		en := &project.Environments[i]
		if str0(en.HostId) != host || !hasPath(en) {
			continue
		}
		if primary != nil && primary.Id != nil && en.Repo != nil && *en.Repo == *primary.Id {
			return en, primary
		}
		if en.Repo == nil && fallback == nil {
			fallback = en
		}
	}
	if fallback != nil {
		return fallback, gitRepo(project, fallback.Repo)
	}
	for i := range project.Environments {
		en := &project.Environments[i]
		if str0(en.HostId) == host && hasPath(en) {
			return en, gitRepo(project, en.Repo)
		}
	}
	return nil, primary
}

// repoPath: payload workingDirectory, else this host's checkout for the primary repo (preferring an explicitly labelled environment).
func repoPath(workingDirectory *string, project contract.ProjectContext, host string) (string, bool) {
	if workingDirectory != nil {
		return *workingDirectory, true
	}
	if en, _ := hostEnvironmentFor(project, host, true); en != nil && en.CheckoutPath != nil && *en.CheckoutPath != "" {
		return *en.CheckoutPath, true
	}
	return "", false
}

func tail(b []byte) string {
	s := string(b)
	if len(s) <= 4000 {
		return s
	}
	n := len(s) - 4000
	for n < len(s) && (s[n]&0xC0) == 0x80 {
		n++
	}
	return s[n:]
}

func overlaps(p string, forbidden []string) bool {
	for _, f := range forbidden {
		if c, err := canon(f); err == nil && (under(p, c) || under(c, p)) {
			return true
		}
	}
	return false
}

// syncAllowed: the same gate as worktree: a canonical path under a host project root, not overlapping executor dirs; the
// toplevel must be the checkout itself and the git dirs under the same root.
func syncAllowed(dir string, roots, forbidden []string) string {
	p, err := canon(dir)
	if err != nil || overlaps(p, forbidden) {
		return ""
	}
	root := ""
	for _, r := range roots {
		if under(p, r) {
			root = r
			break
		}
	}
	if root == "" {
		return ""
	}
	for _, x := range []struct {
		arg   string
		exact bool
	}{{"--show-toplevel", true}, {"--git-common-dir", false}, {"--absolute-git-dir", false}} {
		c := hardenedGit("-C", p, "rev-parse", "--path-format=absolute", x.arg)
		c.Env = append(c.Env, "GIT_CEILING_DIRECTORIES="+root)
		o, err := c.Output()
		if err != nil {
			return ""
		}
		q, err := canon(strings.TrimSpace(string(o)))
		if err != nil || overlaps(q, forbidden) || !under(q, root) || x.exact && q != p {
			return ""
		}
	}
	return p
}

// remoteReadinessFailure: a run that could not fetch its code ends with the host cause host-remote before its agent
// starts, so the coordinator requeues it, tries another host and tests the route (docs/designs/fleet-route-health.md).
const remoteReadinessFailure = "readiness-check-failed: remote fetch-failed: "

// refusedRead: GitHub refused the read, which every host meets.
var refusedRead = regexp.MustCompile(`Authentication failed for 'https://github\.com/|'https://github\.com/[^']*' not found|'https://github\.com/[^']*': The requested URL returned error: 403`)

// readCode: a code at the start of a reason, also of the reason that readinessFailure names after its check.
var readCode = regexp.MustCompile(`(?:^|[:,] )(?:(?:remote|` + contract.RouteCheckFetch + `) )?(` + contract.GitReadRefused + "|" + contract.CheckoutLayout + `):`)

// readCause puts the code of a failed read that no key of this host repairs in front of text; "" for any other failure.
func readCause(text string) string {
	code := contract.GitReadRefused
	if !refusedRead.MatchString(text) {
		m := readCode.FindStringSubmatch(text)
		if m == nil {
			return ""
		}
		code = m[1]
	}
	if strings.HasPrefix(text, code+":") {
		return text
	}
	return code + ": " + text
}

// remoteFailure names the host's access as the cause of a failed read, unless readCause knows better.
func remoteFailure(text string) error {
	return errors.New(cmp.Or(readCause(text), remoteReadinessFailure+text))
}

// fetchRetryPause: a failed fetch for a run is tried once more after it, so a short outage does not refuse the start.
var fetchRetryPause = func() { time.Sleep(5 * time.Second) }

// fetchRefusal is the failure of a step that needed err's work: a failed fetch keeps its host cause in front.
func fetchRefusal(step string, err error) string {
	if rest, ok := strings.CutPrefix(err.Error(), remoteReadinessFailure); ok {
		return remoteReadinessFailure + step + ": " + rest
	}
	text := step + ": " + err.Error()
	return cmp.Or(readCause(text), text)
}

// startBranch: the branch a run starting from origin begins at; the route test asks the same.
func startBranch(project contract.ProjectContext, boundRepo *contract.ProjectRepo) string {
	if boundRepo != nil && boundRepo.DefaultBranch != nil {
		return *boundRepo.DefaultBranch
	} else if repos := project.Repos; len(repos) > 0 && repos[0].DefaultBranch != nil {
		return *repos[0].DefaultBranch
	}
	return "main"
}

// gitFetchBase fetches wants (fetchApart) from origin for a new worktree; the error is git's own reason. A failed fetch
// is tried once more.
func gitFetchBase(top string, project contract.ProjectContext, boundRepo *contract.ProjectRepo, explicit bool, wants ...string) error {
	ran := false
	run := func(c *exec.Cmd) error { ran = true; return obs.RunCmd(c) }
	err := gitFetchBaseWith(run, top, project, boundRepo, explicit, wants...)
	if err != nil && ran { // with no access nothing was asked, and asking again changes nothing
		fetchRetryPause()
		err = gitFetchBaseWith(run, top, project, boundRepo, explicit, wants...)
	}
	return err
}

// noOrigin: neither the project nor the checkout names a remote, so no forge could answer and HEAD is the code.
func noOrigin(top string, project contract.ProjectContext) bool {
	for _, r := range project.Repos {
		if str0(r.Remote) != "" {
			return false
		}
	}
	out, err := hardenedGit("-C", top, "remote").Output()
	return err == nil && !contains(strings.Fields(string(out)), "origin")
}

// localCopyNotice: what a run that only reads is told when it goes on with the local copy at ref.
func localCopyNotice(top, ref string) (string, error) {
	sha, err := teardownGit(top, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	ts, err := gitCommitTimestamp(top, sha)
	if err != nil {
		return "", err
	}
	age, n, unit := time.Since(time.Unix(ts, 0)), 0, "minutes"
	switch {
	case age >= 48*time.Hour:
		n, unit = int(age.Hours()/24), "days"
	case age >= 2*time.Hour:
		n, unit = int(age.Hours()), "hours"
	default:
		n = max(int(age.Minutes()), 0)
	}
	return fmt.Sprintf("Fetching origin failed, so this conversation reads the host's local copy: commit %s, committed %d %s ago (%s). It may be behind origin.",
		sha, n, unit, time.Unix(ts, 0).UTC().Format("2006-01-02 15:04 UTC")), nil
}

// gitFetchBaseWith: one try of gitFetchBase, with the process that reads the remote run by run (the route test bounds it).
func gitFetchBaseWith(run func(*exec.Cmd) error, top string, project contract.ProjectContext, boundRepo *contract.ProjectRepo, explicit bool, wants ...string) error {
	fetchRepo := boundRepo
	if fetchRepo == nil {
		if explicit && len(project.Repos) > 0 {
			// An explicit checkout that did not bind to any configured repository must never fetch
			// using the primary repository's credentials.
			return errors.New("no repository access for this checkout")
		}
		fetchRepo = gitRepo(project, nil)
	}
	access, err := gitEnv(project, fetchRepo, connectionsDir())
	if err != nil {
		return err
	}
	return fetchApart(run, top, fetchRepo, access, wants...)
}

func verifyCheckoutOrigin(top string, want contract.RepoRef) error {
	origin, err := teardownGit(top, "remote", "get-url", "origin")
	if err != nil {
		return errors.New("could not read checkout origin remote")
	}
	return originNames(origin, want)
}

func originNames(origin string, want contract.RepoRef) error {
	got, ok := contract.ParseRepoRemote(origin, want.Provider, want.Host)
	if !ok || !strings.EqualFold(got.Host, want.Host) || !strings.EqualFold(got.Slug, want.Slug) {
		return errors.New("checkout origin does not match requested repository " + want.Provider + ":" + want.Host + "/" + want.Slug)
	}
	return nil
}

// fetchOriginBranch fetches one exact branch of origin, the primary repo's, into refs/remotes/origin/<branch>.
func fetchOriginBranch(top string, project contract.ProjectContext, branch string) error {
	if err := gitFetchBase(top, project, nil, false, branch); err != nil {
		return remoteFailure("git fetch failed for origin/" + branch + ": " + err.Error())
	}
	return nil
}

// gitObjectDamage: git's stderr names a missing or corrupt local object, which a fetch that reads no local ref or
// object can work around.
func gitObjectDamage(stderr string) bool {
	for _, s := range []string{"bad object", "did not send all necessary objects", "missing object", "is corrupt", "object file", "invalid sha1 pointer", "bad ref for"} {
		if strings.Contains(stderr, s) {
			return true
		}
	}
	return false
}

var urlUserinfo = regexp.MustCompile(`((?:https?|ssh)://)[^/\s@]+@`)
var urlQuery = regexp.MustCompile(`(https?://[^\s?#]*)[?#]\S*`)

// gitFailureReason keeps the first and last lines of stderr, or the process error when Git printed none.
func gitFailureReason(err error, stderr string) string {
	var lines []string
	for _, l := range strings.Split(stderr, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > 3 {
		lines = append(lines[:1], lines[len(lines)-2:]...)
	}
	r := strings.Join(lines, "; ")
	if r == "" {
		r = err.Error()
	}
	r = urlQuery.ReplaceAllString(redactLine(r), "${1}?[REDACTED]")
	r = urlUserinfo.ReplaceAllString(r, "${1}[REDACTED]@")
	if len(r) > 400 {
		r = r[:400]
	}
	return r
}

// fetchCommit makes the commit available in the checkout: fetch origin, then require the commit. A review of a head
// that was never pushed fails here, before any agent turn, instead of reviewing the base.
func fetchCommit(top string, project contract.ProjectContext, boundRepo *contract.ProjectRepo, explicit bool, sha, ceiling string) error {
	fetchErr := gitFetchBase(top, project, boundRepo, explicit, sha, startBranch(project, boundRepo))
	c := hardenedGit("-C", top, "cat-file", "-e", sha+"^{commit}")
	c.Env = append(c.Env, ceiling)
	if c.Run() != nil {
		if fetchErr != nil && !strings.Contains(fetchErr.Error(), "not our ref") {
			return remoteFailure("review-head-unreachable: fetching origin failed and commit " + sha + " is not in the checkout: " + fetchErr.Error())
		}
		return errors.New("review-head-unreachable: commit " + sha + " is not on origin; push it before requesting the review")
	}
	return nil
}

// fetchApart brings branches of origin, "HEAD" or an exact commit into the checkout top, as a plain fetch does. Its Git
// works in a Git folder of the executor that shares only the objects and the refs of the checkout: the checkout's own
// configuration takes no part. run runs the processes that read the remote; the error is Git's own reason.
func fetchApart(run func(*exec.Cmd) error, top string, repo *contract.ProjectRepo, access []string, wants ...string) error {
	folder, err := teardownGit(top, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return errors.New("the Git folder of the checkout is unknown")
	}
	url, err := hardenedGit("config", "--no-includes", "--file", filepath.Join(folder, "config"), "--get", "remote.origin.url").Output()
	origin := strings.TrimSuffix(string(url), "\n") // verbatim: a folder's name may hold spaces
	if err != nil || origin == "" {
		return errors.New("the checkout has no origin")
	}
	if repo != nil {
		if want, ok := contract.ParseRepoRemote(str0(repo.Remote), str0(repo.Forge), str0(repo.Host)); ok {
			if err := originNames(origin, want); err != nil {
				return fmt.Errorf("%s: %w", contract.CheckoutLayout, err)
			}
		}
	}
	apart, err := fetchTempDir()
	if err != nil {
		return err
	}
	defer removeTree(apart)
	if err := gitFolderApart(apart, folder); err != nil {
		return err
	}
	refs, sources, specs := make([]string, len(wants)), slices.Clone(wants), slices.Clone(wants)
	for i, want := range wants {
		if want != "HEAD" && !validForgeHex40(want) {
			refs[i], sources[i] = "refs/remotes/origin/"+want, "refs/heads/"+want
			specs[i] = "+" + sources[i] + ":" + refs[i]
		}
	}
	c := cleanCmd("git", append([]string{"--git-dir=" + apart, "fetch", "--quiet", "--no-tags",
		"--no-write-fetch-head", "--no-auto-maintenance", "--", origin}, specs...)...)
	c.Dir = top // a relative origin is read from here
	gitApply(c.Cmd, access)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	if err = run(c.Cmd); err == nil {
		return nil
	}
	err = errors.New(gitFailureReason(err, stderr.String()))
	if !gitObjectDamage(stderr.String()) {
		return err
	}
	for i, source := range sources {
		sha, ok := fetchIsolated(run, top, folder, origin, access, source)
		if !ok || refs[i] != "" && hardenedGit("--git-dir="+apart, "update-ref", refs[i], sha).Run() != nil {
			return fmt.Errorf("%w; the isolated re-fetch did not repair it", err)
		}
	}
	return nil
}

// fetchTempDir is a new folder in the install paths, for the executor's own process: the shells of runs do not write
// there, and the executor's start clears what a crash left (cleanupAtStart).
func fetchTempDir() (string, error) {
	dir := filepath.Join(envOr("FLEET_DATA_DIR", defaultDataDir()), "shell-guard", "captures")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(dir, "fetch-")
}

// gitFolderApart makes the empty folder apart a bare Git folder with links to the objects and the refs of the Git folder
// of a checkout, and nothing else of it: no configuration, hooks or attributes. Git's own locks and checks of a ref hold.
// Git's automatic maintenance is off in it: from here it would not see the HEAD, index and reflogs of the worktrees.
func gitFolderApart(apart, folder string) error {
	for i, name := range []string{"objects/info/alternates", "reftable", "objects", "objects/pack", "refs", "refs/remotes", "refs/remotes/origin"} {
		if st, err := os.Lstat(filepath.Join(folder, name)); err == nil && (i < 2 || st.Mode()&os.ModeSymlink != 0) {
			return errors.New(contract.CheckoutLayout + ": " + contract.CheckoutLayoutStep)
		}
	}
	out, err := hardenedGit("init", "--quiet", "--bare", "--template=", apart).CombinedOutput()
	if err != nil {
		return errors.New("the temporary Git folder was not made: " + gitFailureReason(err, string(out)))
	}
	for _, off := range [][2]string{{"gc.auto", "0"}, {"maintenance.auto", "false"}} {
		err = errors.Join(err, hardenedGit("config", "--file", filepath.Join(apart, "config"), off[0], off[1]).Run())
	}
	for _, shared := range []string{"objects", "refs", "packed-refs", "shallow"} {
		err = errors.Join(err, os.RemoveAll(filepath.Join(apart, shared)), os.Symlink(filepath.Join(folder, shared), filepath.Join(apart, shared)))
	}
	return err
}

// fetchIsolated fetches want into a repository that shares nothing with the checkout top, so its damaged refs and objects
// cannot stop it. The new objects are added to the pack folder of top's Git folder; it answers the commit.
func fetchIsolated(run func(*exec.Cmd) error, top, folder, origin string, access []string, want string) (string, bool) {
	tmp, err := fetchTempDir()
	if err != nil {
		return "", false
	}
	defer removeTree(tmp)
	if hardenedGit("init", "--quiet", "--bare", "--template=", tmp).Run() != nil {
		return "", false
	}
	// No objects are borrowed: Git would read the damaged ones. A full pack is larger but correct.
	c := cleanCmd("git", "-c", "protocol.file.allow=user", "--git-dir="+tmp, "fetch", "--quiet", "--no-tags", "--", origin, "+"+want+":refs/heads/fetched")
	c.Dir = top // a relative origin is read from here
	gitApply(c.Cmd, access)
	if run(c.Cmd) != nil {
		return "", false
	}
	sha, err := teardownGit(tmp, "rev-parse", "--verify", "refs/heads/fetched^{commit}")
	if err != nil || hardenedGit("-C", tmp, "repack", "--quiet", "-a", "-d").Run() != nil {
		return "", false
	}
	packs, _ := filepath.Glob(filepath.Join(tmp, "objects", "pack", "*.pack"))
	for _, p := range packs {
		for _, ext := range []string{".pack", ".idx"} { // pack first: an index without its pack is never visible
			src := strings.TrimSuffix(p, ".pack") + ext
			dst := filepath.Join(folder, "objects", "pack", filepath.Base(src))
			if !exists(dst) && !copyAtomic(src, dst) {
				return "", false
			}
		}
	}
	return sha, hardenedGit("-C", top, "cat-file", "-e", sha+"^{commit}").Run() == nil
}

// copyAtomic copies src to dst through a temporary name in dst's directory, so dst is never partial or replaced.
func copyAtomic(src, dst string) bool {
	b, err := os.ReadFile(src)
	if err != nil {
		return false
	}
	f, err := os.CreateTemp(filepath.Dir(dst), "tmp_fetch_")
	if err != nil {
		return false
	}
	_, werr := f.Write(b)
	if cerr := f.Close(); werr != nil || cerr != nil || os.Chmod(f.Name(), 0o444) != nil {
		os.Remove(f.Name())
		return false
	}
	// Link never replaces: an existing dst (same content-addressed name) stays untouched.
	lerr := os.Link(f.Name(), dst)
	os.Remove(f.Name())
	return lerr == nil || exists(dst)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// worktreeRegistrationBlock checks only the destination and the requested branch.
// Even a prunable entry can be the only place Git records staged or local state.
func worktreeRegistrationBlock(top, target, branchRef, ceiling string) error {
	c := hardenedGit("-C", top, "worktree", "list", "--porcelain", "-z")
	c.Env = append(c.Env, ceiling)
	out, err := c.Output()
	if err != nil {
		return errors.New("worktree-registration-unverified: Git worktree registrations could not be inspected")
	}
	targetInfo, _ := os.Stat(target)
	for record := range strings.SplitSeq(string(out), "\x00\x00") {
		var pathMatch, branchMatch, locked, prunable bool
		for field := range strings.SplitSeq(record, "\x00") {
			key, value, _ := strings.Cut(field, " ")
			switch key {
			case "worktree":
				pathMatch = value == target
				if !pathMatch && targetInfo != nil {
					info, err := os.Stat(value)
					pathMatch = err == nil && os.SameFile(targetInfo, info)
				}
			case "branch":
				branchMatch = branchRef != "" && value == branchRef
			case "locked":
				locked = true
			case "prunable":
				prunable = true
			}
		}
		if !pathMatch && !branchMatch {
			continue
		}
		scope := "the session branch"
		if pathMatch {
			scope = "the intended workspace"
		}
		switch {
		case locked:
			return errors.New("worktree-registration-locked: Git protects " + scope + " with a worktree lock")
		case prunable:
			return errors.New("worktree-registration-prunable: Git still reserves " + scope + ". Restore the registered worktree or verify recovery of its files and Git state before releasing the registration")
		default:
			return errors.New("worktree-registration-in-use: Git already registers " + scope)
		}
	}
	return nil
}

// The checkout readiness cause lets the coordinator requeue a host checkout failure before the harness starts.
const checkoutReadinessFailure = "readiness-check-failed: checkout: "

func startCheckoutOrigin(sp contract.StartPayload, project contract.ProjectContext) (*contract.RepoRef, error) {
	if sp.VerifyCheckoutOrigin == nil || !*sp.VerifyCheckoutOrigin {
		return nil, nil
	}
	if sp.ReviewBundle != nil || len(project.Repos) != 1 {
		return nil, errors.New("checkout origin verification requires one forge repository and no review bundle")
	}
	repo := project.Repos[0]
	want, ok := contract.ParseRepoRemote(str0(repo.Remote), str0(repo.Forge), str0(repo.Host))
	if !ok {
		return nil, errors.New("checkout origin verification requires a valid forge repository")
	}
	return &want, nil
}

// scopedReviewRepo identifies an exact detached review whose start payload specifies one repository.
func scopedReviewRepo(project contract.ProjectContext, detached bool) (contract.RepoRef, bool) {
	if !detached || project.Worktree == nil || !validForgeHex40(str0(project.Worktree.BaseRef)) || len(project.Repos) != 1 {
		return contract.RepoRef{}, false
	}
	repo := project.Repos[0]
	return contract.ParseRepoRemote(str0(repo.Remote), str0(repo.Forge), str0(repo.Host))
}

func verifyRetainedReviewHead(work, want string) error {
	ref, err := worktreeHeadRef(work)
	if err != nil || ref != "" {
		return errors.New("existing review worktree must have a detached HEAD")
	}
	head, err := teardownGit(work, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || head != want {
		return errors.New("existing review worktree differs from the requested commit")
	}
	return nil
}

// worktree: a project session whose working directory is a git repository runs in its own worktree (branch
// <prefix>/<session>, or detached at the same base when the start says branch false: a session with no branch). The
// payload path is untrusted: it must resolve under a configured project root and outside the executor and session dirs.
// Returns (worktree, checkout toplevel, created); ok false means no worktree.
func worktree(dir, session, repo string, hasRepo bool, roots, forbidden []string, project contract.ProjectContext, host string, explicit, detached, private bool) (w, top string, created, ok bool, err error) {
	return worktreeWithCheckoutOrigin(dir, session, repo, hasRepo, roots, forbidden, project, host, explicit, detached, private, nil, nil)
}

func worktreeWithCheckoutOrigin(dir, session, repo string, hasRepo bool, roots, forbidden []string, project contract.ProjectContext, host string, explicit, detached, private bool, wantOrigin *contract.RepoRef, localCopy *string) (w, top string, created, ok bool, err error) {
	reviewRepo, scopedReview := scopedReviewRepo(project, detached)
	sourceOrigin := wantOrigin
	if sourceOrigin == nil && scopedReview {
		sourceOrigin = &reviewRepo
	}
	if !hasRepo || (wantOrigin != nil && repo == "") {
		if sourceOrigin != nil {
			err = errors.New(checkoutReadinessFailure + "no checkout for the requested repository")
		}
		return
	}
	allowed := func(p string) string {
		if overlaps(p, forbidden) {
			return ""
		}
		for _, r := range roots {
			if under(p, r) {
				return r
			}
		}
		return ""
	}
	r, e := canon(repo)
	if e != nil {
		if wantOrigin != nil {
			err = errors.New(checkoutReadinessFailure + "working directory unavailable")
		} else {
			err = errors.New("working directory unavailable")
		}
		return
	}
	root := allowed(r)
	if root == "" {
		err = errors.New("working directory outside configured project roots")
		return
	}
	rev := func(arg string) string {
		c := hardenedGit("-C", r, "rev-parse", "--path-format=absolute", arg)
		c.Env = append(c.Env, "GIT_CEILING_DIRECTORIES="+root)
		o, e := c.Output()
		if e != nil {
			return ""
		}
		p, e := canon(strings.TrimSpace(string(o)))
		if e != nil {
			return ""
		}
		return p
	}
	top = rev("--show-toplevel")
	common := rev("--git-common-dir")
	if top == "" || common == "" {
		if sourceOrigin != nil {
			return "", "", false, false, errors.New(checkoutReadinessFailure + "no Git checkout for the requested repository")
		}
		return "", "", false, false, nil
	}
	if allowed(top) == "" || allowed(common) == "" {
		err = errors.New("repository outside configured project roots")
		return
	}
	if sourceOrigin != nil {
		if err = verifyCheckoutOrigin(top, *sourceOrigin); err != nil {
			return "", "", false, false, fmt.Errorf("%s%w", checkoutReadinessFailure, err)
		}
	}
	w = filepath.Join(dir, "worktree")
	existing := exists(filepath.Join(w, ".git"))
	dehydrated, err := readDehydratedWorktree(dir)
	if err != nil {
		return "", "", false, false, err
	}
	restoreBase := ""
	if dehydrated != nil {
		defer func() {
			if err != nil && dehydrated != nil {
				err = fmt.Errorf("%w; the files are kept in refs/fleet-kept/%s", err, session)
			}
		}()
		if dehydrated.Repo != top {
			return "", "", false, false, errors.New("dehydrated worktree belongs to a different source")
		}
		ref := "refs/fleet-kept/" + session
		snapshot, readErr := teardownGit(top, "rev-parse", "--verify", ref+"^{commit}")
		if readErr != nil || snapshot != dehydrated.Commit {
			return "", "", false, false, errors.New("retained worktree snapshot changed")
		}
		restoreBase, err = teardownGit(top, "rev-parse", snapshot+"^1")
		if err != nil {
			return "", "", false, false, err
		}
		if !exists(w) {
			if err = clearDehydratedWorktree(dir, w, top); err != nil {
				return "", "", false, false, err
			}
		}
	}
	retainedPrivate := privateGitPathExists(dir)
	if !existing && retainedPrivate {
		err = errors.New("private Git repository retained without a verified worktree")
		return
	}
	if retainedPrivate && (private || wantOrigin != nil) {
		if err = verifyPrivateGitSource(w, top); err != nil {
			return "", "", false, false, err
		}
		if _, err = privateWorktreeGit(w); err != nil {
			return "", "", false, false, err
		}
	}
	if existing && wantOrigin != nil {
		if !retainedPrivate && !ownsTeardownWorktree(top, w) {
			return "", "", false, false, errors.New("existing worktree belongs to a different Git checkout")
		}
		if err = verifyCheckoutOrigin(w, *wantOrigin); err != nil {
			return "", "", false, false, fmt.Errorf("existing worktree: %w", err)
		}
	}
	if existing && dehydrated != nil {
		owner := top
		if retainedPrivate {
			if err = verifyPrivateGitSource(w, top); err != nil {
				return "", "", false, false, err
			}
			owner, err = privateWorktreeGit(w)
		}
		head, headErr := teardownGit(w, "rev-parse", "HEAD")
		if err != nil || headErr != nil || head != restoreBase || !ownsTeardownWorktree(owner, w) {
			return "", "", false, false, errors.New("existing dehydrated checkout ownership or head changed")
		}
		if dehydrated.Restoring {
			// No agent has worked in an unfinished restore, and any of its files can be missing: start it again.
			if err := clearDehydratedWorktree(dir, w, top); err != nil {
				return "", "", false, false, err
			}
			existing, retainedPrivate = false, false
		} else {
			// The original worktree survived dehydration. Keep its live files and index exactly as they are.
			if err := os.Remove(filepath.Join(dir, dehydratedWorktreeFile)); err != nil {
				return "", "", false, false, err
			}
			dehydrated, restoreBase = nil, ""
		}
	}
	if existing && (!private || retainedPrivate) {
		if scopedReview {
			if !private && !ownsTeardownWorktree(top, w) {
				return "", "", false, false, errors.New("existing review worktree belongs to a different Git checkout")
			}
			if err = verifyRetainedReviewHead(w, *project.Worktree.BaseRef); err != nil {
				return "", "", false, false, err
			}
		}
		if detached && project.Worktree != nil && project.Worktree.BaseRef != nil && validForgeHex40(*project.Worktree.BaseRef) {
			_, boundRepo := hostEnvironmentForCheckout(project, host, top, explicit)
			if err = checkReviewHeadStaleBase(top, project, boundRepo, *project.Worktree.BaseRef); err != nil {
				return "", "", false, false, err
			}
		}
		if !detached && !scopedReview {
			syncReusedSessionWorktree(top, w, contract.SessionBranch(project, session), project, host, explicit)
		}
		return w, top, false, true, nil
	}
	wt := contract.ProjectWorktree{}
	if project.Worktree != nil {
		wt = *project.Worktree
	}
	branch := contract.SessionBranch(project, session)
	branchRef := ""
	if !detached {
		branchRef = "refs/heads/" + branch
	}
	ceil := "GIT_CEILING_DIRECTORIES=" + root
	if private && !existing {
		if err = worktreeRegistrationBlock(top, w, branchRef, ceil); err != nil {
			return
		}
	}
	if _, err = os.Lstat(w); err == nil && !existing {
		if err = worktreeRegistrationBlock(top, w, branchRef, ceil); err != nil {
			return
		}
		if err = setAsideStale(w); err != nil {
			return
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	if dehydrated != nil && !dehydrated.Restoring {
		dehydrated.Restoring = true
		if err = writeDehydratedMarker(dir, filepath.Join(dir, dehydratedWorktreeFile), *dehydrated); err != nil {
			return
		}
	}
	v := hardenedGit("-C", top, "rev-parse", "--verify", "--quiet", branch)
	v.Env = append(v.Env, ceil)
	args := []string{"-C", top, "worktree", "add"}
	base := "HEAD"
	reusedLocalBranch := false
	if !detached && v.Run() == nil {
		reusedLocalBranch = true
		args = append(args, w, branch)
		base = branchRef
		if restoreBase != "" {
			head, err := teardownGit(top, "rev-parse", "--verify", base)
			if err != nil || head != restoreBase {
				return "", "", false, false, errors.New("session branch changed since the worktree was dehydrated")
			}
		}
	} else {
		if detached {
			args = append(args, "--detach", w)
		} else {
			args = append(args, "--no-track", "-b", branch, w)
		}
		// Base: explicit baseRef, else fresh origin/<defaultBranch> when startFromOrigin, else HEAD. A new worktree that is
		// to start from origin and cannot fetch is refused; with localCopy set (the run only reads) it takes the local copy
		// and *localCopy says which. A baseRef that
		// is a full commit SHA (a reviewer's pushed head) is fetched first with the host's Git access, outside the sandbox.
		_, boundRepo := hostEnvironmentForCheckout(project, host, top, explicit)
		if restoreBase != "" {
			base = restoreBase
		} else if wt.BaseRef != nil && validForgeHex40(*wt.BaseRef) {
			if err = fetchCommit(top, project, boundRepo, explicit, *wt.BaseRef, ceil); err != nil {
				return
			}
			if detached {
				if err = checkReviewHeadStaleBase(top, project, boundRepo, *wt.BaseRef); err != nil {
					return
				}
			}
			base = *wt.BaseRef
		} else if wt.BaseRef != nil {
			baseRef := *wt.BaseRef
			if wt.StartFromOrigin != nil && *wt.StartFromOrigin && strings.HasPrefix(baseRef, "origin/") {
				branch := strings.TrimPrefix(baseRef, "origin/")
				baseRef = "refs/remotes/origin/" + branch
				if err = fetchOriginBranch(top, project, branch); err != nil {
					if localCopy == nil || !strings.HasPrefix(err.Error(), remoteReadinessFailure) {
						return
					}
					notice, e := localCopyNotice(top, baseRef)
					if e != nil {
						return
					}
					*localCopy, err = notice, nil
				}
			}
			base = baseRef
		} else if wt.StartFromOrigin != nil && *wt.StartFromOrigin && !existing && !noOrigin(top, project) {
			from := startBranch(project, boundRepo)
			if e := gitFetchBase(top, project, boundRepo, explicit, from); e == nil {
				base = "origin/" + from
			} else {
				refused := remoteFailure(e.Error())
				if localCopy == nil || !strings.HasPrefix(refused.Error(), remoteReadinessFailure) {
					err = refused
					return
				}
				if *localCopy, err = localCopyNotice(top, base); err != nil {
					err = refused
					return
				}
			}
		}
		args = append(args, base)
	}
	if private {
		if existing {
			base, err = sharedWorktreeHead(top, w, branchRef, project, host, explicit)
			if err != nil {
				return
			}
		}
		err = makePrivateWorktree(top, w, base, branchRef, existing)
	} else {
		c := hardenedGit(args...)
		c.Env = append(c.Env, ceil)
		err = c.Run()
	}
	if err != nil {
		if private {
			return
		}
		err = worktreeRegistrationBlock(top, w, branchRef, ceil)
		if err == nil {
			err = errors.New("git worktree add failed")
		}
		return
	}
	if wantOrigin != nil {
		if err = verifyCheckoutOrigin(w, *wantOrigin); err != nil {
			return "", "", false, false, fmt.Errorf("new worktree: %w", err)
		}
	}
	if dehydrated != nil {
		if err = restoreDehydratedWorktree(top, w, session, dehydrated, private); err != nil {
			return "", "", false, false, fmt.Errorf("restore dehydrated worktree: %w", err)
		}
	}
	if err = linkWorktreePaths(top, w, project.Worktree); err != nil {
		return
	}
	if dehydrated != nil {
		if err = os.Remove(filepath.Join(dir, dehydratedWorktreeFile)); err != nil {
			return
		}
	}
	if reusedLocalBranch && restoreBase == "" {
		syncReusedSessionWorktree(top, w, branch, project, host, explicit)
	}
	return w, top, true, true, nil
}

// syncReusedSessionWorktree refreshes origin/<defaultBranch> and origin/<branch> outside the
// offline sandbox when reusing an existing writable worktree or local session branch (e.g. after
// a host_move back to this host), and fast-forwards w to origin/<branch> only when w is on branch,
// clean, and strictly behind the remote head so uncommitted or diverged local work is never lost.
func syncReusedSessionWorktree(top, w, branch string, project contract.ProjectContext, host string, explicit bool) {
	if branch == "" || noOrigin(w, project) {
		return
	}
	_, boundRepo := hostEnvironmentForCheckout(project, host, top, explicit)
	access, err := gitEnv(project, boundRepo, connectionsDir())
	if err != nil {
		return
	}
	fetchRef := func(refBranch string) bool {
		if refBranch == "" {
			return false
		}
		return fetchApart(obs.RunCmd, w, boundRepo, access, refBranch) == nil
	}
	if defBranch := startBranch(project, boundRepo); defBranch != "" && defBranch != branch {
		fetchRef(defBranch)
	}
	if !fetchRef(branch) {
		return
	}
	curOut, err := hardenedGit("-C", w, "symbolic-ref", "--short", "HEAD").Output()
	if err != nil || strings.TrimSpace(string(curOut)) != branch {
		return
	}
	localOut, err := hardenedGit("-C", w, "rev-parse", "--verify", "HEAD").Output()
	if err != nil {
		return
	}
	remoteOut, err := hardenedGit("-C", w, "rev-parse", "--verify", "refs/remotes/origin/"+branch).Output()
	if err != nil {
		return
	}
	localHead, remoteHead := strings.TrimSpace(string(localOut)), strings.TrimSpace(string(remoteOut))
	if localHead == "" || remoteHead == "" || localHead == remoteHead {
		return
	}
	if hardenedGit("-C", w, "merge-base", "--is-ancestor", localHead, remoteHead).Run() != nil {
		return
	}
	statusOut, err := hardenedGit("-C", w, "status", "--porcelain").Output()
	if err != nil || len(bytes.TrimSpace(statusOut)) > 0 {
		return
	}
	_ = hardenedGit("-C", w, "merge", "--ff-only", "--no-overwrite-ignore", remoteHead).Run()
}

// checkoutBranch names the branch a checkout works on, also while a rebase that a turn left unfinished detaches HEAD.
func checkoutBranch(w string) string {
	if out, err := hardenedGit("-C", w, "symbolic-ref", "--quiet", "--short", "HEAD").Output(); err == nil {
		return strings.TrimSpace(string(out))
	}
	for _, name := range []string{"rebase-merge/head-name", "rebase-apply/head-name"} {
		out, err := hardenedGit("-C", w, "rev-parse", "--path-format=absolute", "--git-path", name).Output()
		if err != nil {
			continue
		}
		ref, err := os.ReadFile(strings.TrimSpace(string(out)))
		if branch, ok := strings.CutPrefix(strings.TrimSpace(string(ref)), "refs/heads/"); err == nil && ok {
			return branch
		}
	}
	return ""
}

func linkWorktreePaths(top, w string, wt *contract.ProjectWorktree) error {
	if wt == nil {
		return nil
	}
	// linkPaths and sharedDirectories: symlinks into the main checkout; only existing, relative, non-escaping paths.
	for _, list := range [][]json.RawMessage{wt.LinkPaths, wt.SharedDirectories} {
		for _, rel := range stringsOf(list) {
			if strings.HasPrefix(rel, "/") || contains(strings.Split(rel, "/"), "..") {
				continue
			}
			src, dst := filepath.Join(top, rel), filepath.Join(w, rel)
			if !exists(src) || exists(dst) {
				continue
			}
			d := filepath.Dir(dst)
			if e := os.MkdirAll(d, 0o755); e != nil {
				return e
			}
			cd, e1 := canon(d)
			cw, e2 := canon(w)
			cs, e3 := canon(src)
			if e1 != nil || e2 != nil || e3 != nil || !under(cd, cw) || !under(cs, top) {
				continue
			}
			if e := os.Symlink(src, dst); e != nil {
				return e
			}
		}
	}
	return nil
}

func isHex(s string) bool {
	return onlyBytes(s, func(b byte) bool { return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F' })
}

// trialWorktree: detached at the pinned commit under the trial's session dir, no links. A retried command reuses it.
func trialWorktree(dir, repo, commit string, roots, forbidden []string) (string, string, error) {
	if !(len(commit) == 40 || len(commit) == 64) || !isHex(commit) {
		return "", "", errors.New("trial commit must be a full hash")
	}
	r, err := canon(repo)
	if err != nil {
		return "", "", errors.New("working directory unavailable")
	}
	inside := func(p string) bool {
		if overlaps(p, forbidden) {
			return false
		}
		for _, x := range roots {
			if under(p, x) {
				return true
			}
		}
		return false
	}
	if !inside(r) {
		return "", "", errors.New("working directory outside configured project roots")
	}
	o, err := hardenedGit("-C", r, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir").Output()
	var paths []string
	for _, l := range strings.Split(strings.TrimSpace(string(o)), "\n") {
		if p, e := canon(strings.TrimSpace(l)); e == nil {
			paths = append(paths, p)
		}
	}
	if err != nil || len(paths) != 2 || !inside(paths[0]) || !inside(paths[1]) {
		return "", "", errors.New("repository outside configured project roots")
	}
	w := filepath.Join(dir, "trial")
	if exists(filepath.Join(w, ".git")) {
		head, _ := hardenedGit("-C", w, "rev-parse", "HEAD").Output()
		if !strings.EqualFold(strings.TrimSpace(string(head)), commit) {
			return "", "", errors.New("trial worktree exists at another commit")
		}
		return w, paths[0], nil
	}
	if err := setAsideStale(w); err != nil {
		return "", "", err
	}
	if hardenedGit("-C", paths[0], "worktree", "add", "--detach", w, commit).Run() != nil {
		return "", "", errors.New("git worktree add failed (commit missing?)")
	}
	return w, paths[0], nil
}

func removeTrial(top, w string) bool {
	removeStale(w) // a trial checks out a fixed commit: its set-aside copies hold no work
	makeTreeWritable(w)
	return hardenedGit("-C", top, "worktree", "remove", "--force", w).Run() == nil
}

// makeTreeWritable adds owner write/search bits to directories (0o700) and owner write to regular files (0o200)
// inside w so read-only tool caches (e.g. Go module caches) can be removed, without following symlinks.
func makeTreeWritable(w string) {
	st, err := os.Lstat(w)
	if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return
	}
	root, err := os.OpenRoot(w)
	if err != nil {
		return
	}
	defer root.Close()
	_ = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		need := fs.FileMode(0)
		switch {
		case d.IsDir():
			need = 0o700
		case d.Type().IsRegular():
			need = 0o200
		default:
			return nil
		}
		info, err := root.Lstat(rel)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if mode := info.Mode().Perm(); mode&need != need {
			_ = root.Chmod(rel, mode|need)
		}
		return nil
	})
}

// projectScript runs a project script in the worktree and waits; event data with exit code and truncated output.
func projectScript(name, cmd, top, w, session string) contract.ProjectScriptResult {
	c := cleanCmd("sh", "-c", cmd)
	c.Dir = w
	c.Env = append(c.Env, "FLEET_ROOT_PATH="+top, "FLEET_WORKTREE_PATH="+w, "FLEET_SESSION_ID="+session)
	var so, se strings.Builder
	c.Stdout, c.Stderr = &so, &se
	err := c.Run()
	if err != nil && c.ProcessState == nil {
		msg := err.Error()
		return contract.ProjectScriptResult{Script: name, Ok: false, Stderr: &msg}
	}
	var code *int64
	if n := c.ProcessState.ExitCode(); n != -1 {
		v := int64(n)
		code = &v
	}
	stdout, stderr := tail([]byte(so.String())), tail([]byte(se.String()))
	return contract.ProjectScriptResult{Script: name, ExitCode: code, Ok: c.ProcessState.Success(), Stdout: &stdout, Stderr: &stderr}
}

var worktreeKeepReasons = []string{"uncommitted", "unpushed", "teardown-failed"}

// keepReasons: the project's cleanup.keepWhen (default uncommitted, unpushed, teardown-failed).
func keepReasons(project contract.ProjectContext) map[string]bool {
	keep := map[string]bool{}
	list := worktreeKeepReasons
	if project.Cleanup != nil && project.Cleanup.KeepWhen != nil {
		list = stringsOf(project.Cleanup.KeepWhen)
	}
	for _, s := range list {
		keep[s] = true
	}
	return keep
}

// teardownOptions carries retention evidence for settled worktrees. Other callers preserve dirty worktrees.
type teardownOptions struct {
	deleteBranch, detached, preserveSource bool
	release, keepBranch, discardSource     bool
	outputProof                            []contract.TeardownOutput
	mergedHead                             string
	refSession                             string
}

// teardownWith: teardown script, then remove the worktree unless a cleanup.keepWhen reason holds (uncommitted changes,
// commits on no remote branch, a failed teardown script). The branch goes with -d (merged only), or -D
// when the work was delivered (deleteBranch: the task was accepted).
func teardownWith(dir, session, top string, project contract.ProjectContext, opt teardownOptions) contract.Teardown {
	out, _ := teardownWithOutcome(dir, session, top, project, opt)
	return out
}

func teardownWithOutcome(dir, session, top string, project contract.ProjectContext, opt teardownOptions) (contract.Teardown, contract.InventoryOutcome) {
	deleteBranch, detached := opt.deleteBranch, opt.detached
	keep := keepReasons(project)
	w := filepath.Join(dir, "worktree")
	if !exists(filepath.Join(w, ".git")) {
		return refusedTeardown("no-worktree"), contract.InventoryOutcomeNoWorktree
	}
	worktreeRepo := top
	private := privateGitPathExists(dir)
	if private {
		if err := verifyPrivateGitSource(w, top); err != nil {
			return unownedTeardown("private-git-source"), contract.InventoryOutcomeGitCommonDirError
		}
		var err error
		worktreeRepo, err = privateWorktreeGit(w)
		if err != nil {
			return unownedTeardown("private-git-registration"), contract.InventoryOutcomeGitCommonDirError
		}
		if privateGitHasAdditionalWork(w, top, "refs/heads/"+contract.SessionBranch(project, session), "refs/fleet-kept/"+opt.refSession, opt.discardSource) {
			return refusedTeardown("unpushed"), contract.InventoryOutcomeUnpushed
		}
	}
	if gap := teardownOwnershipGap(worktreeRepo, w); gap != "" {
		return unownedTeardown(gap), contract.InventoryOutcomeGitCommonDirError
	}
	if err := removeRetainedOutput(w, opt.outputProof); err != nil {
		return refusedTeardown("output-unverified"), contract.InventoryOutcomeUncommitted
	}
	if stale, _ := filepath.Glob(w + ".stale-*"); len(stale) > 0 {
		return refusedTeardown("stale-worktree-unverified"), contract.InventoryOutcomeUncommitted
	}
	removeProjectEnv(session)
	out := contract.Teardown{}
	if project.Scripts != nil && project.Scripts.Teardown != nil {
		t := projectScript("teardown", *project.Scripts.Teardown, top, w, session)
		out.Teardown = &t
		if !t.Ok && keep["teardown-failed"] {
			out.Reason = new("teardown-failed")
			return out, contract.InventoryOutcomeTeardownFailed
		}
		if private {
			repo, err := privateWorktreeGit(w)
			if err != nil || repo != worktreeRepo {
				out.Reason = new("source-unverified")
				return out, contract.InventoryOutcomeGitCommonDirError
			}
		}
	}
	// Fleet-made links are excluded from the dirty check and removed before `worktree remove`.
	var links []string
	if wt := project.Worktree; wt != nil {
		for _, list := range [][]json.RawMessage{wt.LinkPaths, wt.SharedDirectories} {
			for _, r := range stringsOf(list) {
				if m, err := os.Lstat(filepath.Join(w, r)); err == nil && m.Mode()&os.ModeSymlink != 0 {
					links = append(links, r)
				}
			}
		}
	}
	args := []string{"-C", w, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames", "--", "."}
	for _, r := range links {
		args = append(args, ":(exclude,literal)"+r)
	}
	o, err := hardenedGit(args...).Output()
	if err != nil {
		out.Reason = new("source-unverified")
		return out, contract.InventoryOutcomeGitStatusError
	}
	if len(o) > 0 && !opt.preserveSource && !opt.discardSource {
		out.Reason = new("uncommitted")
		return out, contract.InventoryOutcomeUncommitted
	}
	if opt.mergedHead != "" && !detached {
		// The merge can authorize branch deletion only across the exact history it covered.
		deleteBranch = deleteBranch || hardenedGit("-C", w, "merge-base", "--is-ancestor", "HEAD", opt.mergedHead).Run() == nil
	}
	// Delivered work (deleteBranch: the task was accepted) is not unpushed even when its squash-merged remote branch
	// was deleted and pruned. The source snapshot below protects later working changes.
	snapshot := len(o) > 0
	if !deleteBranch && !opt.discardSource && (opt.release && detached || !opt.release && keep["unpushed"]) {
		// Commits on no remote-tracking branch (session branches are created --no-track, so there is no @{u} to ask). A
		// detached worktree (a session with no branch) also started from the checkout's own branches: what they hold is not
		// its work, so a local unpushed commit of the checkout never keeps it.
		// Branchless by how it started (the teardown command's branch: false), never by the refs it finds now.
		not := []string{"-C", w, "rev-list", "-n", "1", "HEAD", "--not", "--remotes"}
		if detached {
			not = append(not, "--branches")
		}
		ahead, err := hardenedGit(not...).Output()
		if err != nil {
			out.Reason = new("unpushed")
			return out, contract.InventoryOutcomeGitReachabilityError
		}
		if len(strings.TrimSpace(string(ahead))) > 0 {
			if !opt.release {
				out.Reason = new("unpushed")
				return out, contract.InventoryOutcomeUnpushed
			}
			snapshot = true
		}
	}
	// Project teardown scripts may produce new output. Apply the same
	// retention proof before the worktree can be removed.
	if err := removeRetainedOutput(w, opt.outputProof); err != nil {
		out.Reason = new("output-unverified")
		return out, contract.InventoryOutcomeUncommitted
	}
	args = []string{"-C", worktreeRepo, "worktree", "remove"}
	if snapshot && !opt.discardSource {
		if private {
			ref := "refs/fleet-kept/" + opt.refSession
			_, ownerErr := teardownGit(top, "rev-parse", "--verify", "--quiet", ref)
			_, localErr := teardownGit(worktreeRepo, "rev-parse", "--verify", "--quiet", ref)
			if ownerErr == nil && localErr != nil && retainPrivateGitRef(worktreeRepo, top, ref) != nil {
				out.Reason = new("source-unverified")
				return out, contract.InventoryOutcomeUncommitted
			}
		}
		ref, err := keepWorktreeSource(dir, w, opt.refSession, o)
		if err != nil || private && retainPrivateGitRef(top, worktreeRepo, ref) != nil {
			out.Reason = new("source-unverified")
			return out, contract.InventoryOutcomeUncommitted
		}
		out.KeptRef = &ref
	}
	if private && !detached && !opt.discardSource && (opt.keepBranch || !deleteBranch) {
		ref := "refs/heads/" + contract.SessionBranch(project, session)
		if retainPrivateGitRef(top, worktreeRepo, ref) != nil {
			out.Reason = new("source-unverified")
			return out, contract.InventoryOutcomeUnpushed
		}
	}
	if len(o) > 0 {
		args = append(args, "--force")
	}
	for _, r := range links {
		os.Remove(filepath.Join(w, r))
	}
	makeTreeWritable(w)
	size := treeSize(w)
	removed := hardenedGit(append(args, w)...).Run() == nil
	out.Removed = removed
	if !removed {
		out.Reason = new("worktree-remove-failed")
		return out, contract.InventoryOutcomeWorktreeRemoveFailed
	}
	freed := cleanupLedger{dirs: 1, bytes: size}
	defer func() { freed.record("teardown") }()
	if private {
		if err := freed.removeDir(worktreeRepo); err != nil {
			out.Reason = new("worktree-remove-failed")
			return out, contract.InventoryOutcomeWorktreeRemoveFailed
		}
		if err := os.Remove(privateGitSourcePath(w)); err != nil {
			out.Reason = new("worktree-remove-failed")
			return out, contract.InventoryOutcomeWorktreeRemoveFailed
		}
		if !detached && deleteBranch && !opt.keepBranch {
			ref := "refs/heads/" + contract.SessionBranch(project, session)
			_, err := teardownGit(top, "show-ref", "--verify", "--quiet", ref)
			var missing *exec.ExitError
			out.BranchDeleted = new(errors.As(err, &missing) && missing.ExitCode() == 1)
		}
		return out, contract.InventoryOutcomeRemoved
	}
	if detached || opt.keepBranch || opt.discardSource {
		return out, contract.InventoryOutcomeRemoved
	}
	flag := "-d"
	if deleteBranch {
		flag = "-D"
	}
	deleted := hardenedGit("-C", top, "branch", flag, contract.SessionBranch(project, session)).Run() == nil
	out.BranchDeleted = &deleted
	return out, contract.InventoryOutcomeRemoved
}

// refusedTeardown: a teardown that removed nothing, with its reason.
func refusedTeardown(reason string) contract.Teardown {
	return contract.Teardown{Removed: false, Reason: &reason}
}

// unownedTeardown: the refusal of a failed ownership proof; detail names the check that failed.
func unownedTeardown(detail string) contract.Teardown {
	out := refusedTeardown("worktree-ownership-unknown")
	out.Detail = &detail
	return out
}

// nativeGitRoots grants this checkout's common metadata and the linked worktree's more-specific admin directory.
func nativeGitRoots(checkout, work string) ([]any, error) {
	read := func(dir, arg string) (string, error) {
		b, err := hardenedGit("-C", dir, "rev-parse", "--path-format=absolute", arg).Output()
		if err != nil {
			return "", err
		}
		return canon(strings.TrimSpace(string(b)))
	}
	common, err := read(checkout, "--git-common-dir")
	if err != nil {
		return nil, err
	}
	own, err := read(work, "--git-common-dir")
	if err != nil {
		return nil, err
	}
	admin, err := read(work, "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	if common != own || !under(admin, common) {
		return nil, errors.New("native Git worktree ownership mismatch")
	}
	roots := []any{common}
	if admin != common {
		roots = append(roots, admin)
	}
	return roots, nil
}
