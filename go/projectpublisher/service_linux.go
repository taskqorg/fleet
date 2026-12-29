package projectpublisher

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/user"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/executor/supervise"
	"fleet/obs"

	"golang.org/x/sys/unix"
)

const gitOrigin = "https://github.com/"

// repositoryName admits a repository of the App's own organization, so a name cannot leave its place in a path or an address.
var repositoryName = regexp.MustCompile(`^` + Owner + `/[A-Za-z0-9_-][A-Za-z0-9._-]{0,99}$`)

type peerKey struct{}

type publisher struct {
	installation          *installation
	others                map[string]*installation // by repository name; the caller holds mu
	coordinator, executor uint32
	mu                    sync.Mutex
	// ponytail: serialize pushes, readiness, and recovery across this publisher; use per-PR locks if operations contend.
	recoveryMu   sync.Mutex
	tickets      map[string]pushTicket
	activePushes map[string]int
	spans        *obs.Buffer
}

// publisherSpanName names a request's span; "" leaves out the one that takes the spans away.
func publisherSpanName(r *http.Request) string {
	if r.URL.Path == "/spans" {
		return ""
	}
	if kind := obs.From(r.Context()).Attrs["fleet.operation"]; kind != "" {
		return "publisher." + kind
	}
	return "unmatched"
}

// serving returns what asks for tokens of that repository. Each repository has its own token.
func (p *publisher) serving(repo string) *installation {
	if repo == Repo {
		return p.installation
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	i := p.others[repo]
	if i == nil {
		i = &installation{repo: repo, app: p.installation.app, id: p.installation.id, key: p.installation.key, do: p.installation.do}
		if p.others == nil {
			p.others = make(map[string]*installation)
		}
		p.others[repo] = i
	}
	return i
}

type pushTicket struct {
	op      Operation
	expires time.Time
}

// Serve runs only as the dedicated system service. Worker and coordinator UIDs have distinct IPC authority.
func Serve() error {
	obs.Main("publisher", obs.Version)
	spans := &obs.Buffer{}
	obs.SetSink(spans.Add) // no folder another service can read: the executor takes them (GET /spans)
	l, err := activatedPublisherListener(Socket, 0)
	if err != nil {
		return err
	}
	defer l.Close()

	app, _ := strconv.ParseInt(os.Getenv("FLEET_PUBLISHER_APP_ID"), 10, 64)
	id, _ := strconv.ParseInt(os.Getenv("FLEET_PUBLISHER_INSTALLATION_ID"), 10, 64)
	if app != publisherAppID || id != publisherInstallationID {
		return errors.New("publisher App or installation ID does not match Fleet")
	}
	raw, err := readCredential()
	if err != nil {
		return err
	}
	key, err := appKey(raw)
	clear(raw)
	if err != nil {
		return err
	}
	coordinator, err := accountUID("fleet")
	if err != nil {
		return err
	}
	executor, err := accountUID("fleet-agent")
	if err != nil || executor == coordinator {
		return errors.New("publisher requires a separate executor account")
	}
	if euid := uint32(os.Geteuid()); euid == 0 || euid == coordinator || euid == executor {
		return errors.New("publisher requires its dedicated service account")
	}

	p := publisher{installation: &installation{app: app, id: id, key: key, do: githubClient().Do},
		coordinator: coordinator, executor: executor, tickets: make(map[string]pushTicket), spans: spans}
	s := http.Server{Handler: obs.Handler(&p, publisherSpanName), ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 2 * time.Minute, WriteTimeout: 2 * time.Minute,
		IdleTimeout: 10 * time.Second, MaxHeaderBytes: 8 << 10, ErrorLog: log.New(io.Discard, "", 0), ConnContext: withPeer}
	return s.Serve(l)
}

func readCredential() ([]byte, error) {
	const directory = "/run/credentials/fleet-project-publisher.service"
	if os.Getenv("CREDENTIALS_DIRECTORY") != directory {
		return nil, errors.New("publisher systemd credential directory invalid")
	}
	dir, err := unix.Open(directory, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, errors.New("publisher systemd credential directory unavailable")
	}
	defer unix.Close(dir)
	var d unix.Stat_t
	var fs unix.Statfs_t
	serviceUID := uint32(os.Geteuid())
	if unix.Fstat(dir, &d) != nil || (d.Uid != 0 && d.Uid != serviceUID) || d.Mode&0022 != 0 ||
		unix.Fstatfs(dir, &fs) != nil || fs.Flags&unix.ST_RDONLY == 0 {
		return nil, errors.New("publisher requires a read-only systemd credential namespace")
	}
	fd, err := unix.Openat(dir, "github-app.pem", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, errors.New("publisher systemd credential unavailable")
	}
	file := os.NewFile(uintptr(fd), "github-app.pem")
	defer file.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || !validCredentialMode(st, serviceUID) {
		return nil, errors.New("publisher systemd credential mode rejected")
	}
	const pemLimit = 32 << 10
	b, err := io.ReadAll(io.LimitReader(file, pemLimit+1))
	if err != nil || len(b) > pemLimit {
		return nil, errors.New("publisher systemd credential unreadable")
	}
	return b, nil
}

// Systemd can give a dynamic service a root:root 0440 credential in its read-only namespace.
// Other group-readable PEM files are outside this boundary.
func validCredentialMode(st unix.Stat_t, uid uint32) bool {
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		return false
	}
	mode := st.Mode & 07777
	return (st.Uid == 0 && st.Gid == 0 && mode == 0440) ||
		(st.Uid == uid && mode == 0400)
}

func accountUID(name string) (uint32, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, errors.New("publisher IPC account unavailable")
	}
	id, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil || id == 0 {
		return 0, errors.New("publisher IPC UID invalid")
	}
	return uint32(id), nil
}

func withPeer(ctx context.Context, c net.Conn) context.Context {
	conn, ok := c.(*net.UnixConn)
	if !ok {
		return ctx
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return ctx
	}
	var cred *unix.Ucred
	if err := raw.Control(func(fd uintptr) {
		cred, _ = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil || cred == nil {
		return ctx
	}
	return context.WithValue(ctx, peerKey{}, cred.Uid)
}

func (p *publisher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	uid, ok := r.Context().Value(peerKey{}).(uint32)
	if !ok {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if kind := operationKind(r.URL.RequestURI()); kind != "" {
		r = r.WithContext(nameOnSpan(nameOnSpan(r.Context(), "fleet.repo", Repo), "fleet.operation", kind))
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/spans" && uid == p.executor && p.spans != nil:
		_ = json.NewEncoder(w).Encode(p.spans.Take())
	case r.Method == http.MethodGet && r.URL.Path == "/readiness" && (uid == p.executor || uid == p.coordinator || uid == 0):
		v := Identity()
		v.Repo = cmp.Or(r.URL.Query().Get("repo"), Repo)
		if v.Repo != Repo {
			if !repositoryName.MatchString(v.Repo) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			v.RepositoryID = 0 // GitHub's token reply names it
			r = r.WithContext(nameOnSpan(r.Context(), "fleet.repo", v.Repo))
		}
		v.IncrementalPack = true
		v.AppID, v.InstallationID = p.installation.app, p.installation.id
		serving := p.serving(v.Repo)
		t, err := serving.access(r.Context())
		if err != nil {
			v.Reason = err.Error()
		} else {
			v.Ready, v.VerifiedAt, v.ExpiresAt = true, &t.verified, &t.expires
			v.RepositoryID, v.Permissions = t.repo.ID, t.permissions
			if r.URL.Query().Get("merge") == "main" {
				observed := (github{installation: serving, token: t}).mergePermission(r.Context(), "main")
				v.MergePermission = &observed
			}
			if r.URL.Query().Get("push") == "dry-run" {
				v.Push = pushDryRun(r.Context(), t)
			}
		}
		_ = json.NewEncoder(w).Encode(v)
	case r.Method == http.MethodPost && r.URL.Path == "/operation" && uid == p.coordinator:
		var op Operation
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if dec.Decode(&op) != nil || dec.Decode(new(any)) != io.EOF || !validOperation(op) {
			writeReply(w, Reply{}, errors.New("publisher-operation-invalid"))
			return
		}
		op.Repo = cmp.Or(op.Repo, Repo)
		r = r.WithContext(namePull(nameOnSpan(r.Context(), "fleet.operation", op.Action), op.Number))
		if op.Action == FenceTaskPushes {
			writeReply(w, Reply{Result: json.RawMessage(`{"fenced":true}`)}, p.fenceTaskPushes(op.TaskID))
			return
		}
		if op.Action == PrepareCI || op.Action == DispatchCI {
			writeReply(w, Reply{Ticket: p.issue(op)}, nil)
			return
		}
		if PushAction(op.Action) {
			if op.TaskID != "" {
				p.mu.Lock()
				p.beginTaskPush(op.TaskID)
				p.mu.Unlock()
				defer p.finishTaskPush(op.TaskID)
			}
			if _, err := p.serving(op.Repo).access(r.Context()); err != nil {
				writeReply(w, Reply{}, err)
				return
			}
			if r.Context().Err() != nil {
				return
			}
			ticket := p.issue(op)
			writeReply(w, Reply{Ticket: ticket}, nil)
			return
		}
		if op.Action == FenceRecovery || op.Action == "cancel_merge_request" || op.Action == "request_merge" || op.Action == "mark_ready" || op.Action == EditBody || op.Action == ClosePR {
			p.recoveryMu.Lock()
			defer p.recoveryMu.Unlock()
		}
		if op.Action == FenceRecovery {
			if op.Branch == "" {
				token, err := p.serving(op.Repo).access(r.Context())
				if err != nil {
					writeReply(w, Reply{}, err)
					return
				}
				lookup := op
				lookup.Action = "cancel_merge_request"
				pr, err := (github{installation: p.serving(op.Repo), token: token}).lookup(r.Context(), lookup, "all")
				if err != nil {
					writeReply(w, Reply{}, err)
					return
				}
				op.Branch = pr.Head.Ref
			}
			p.revokeRecoveries(op)
			result, err := json.Marshal(struct {
				Fenced bool   `json:"fenced"`
				Branch string `json:"branch"`
			}{true, op.Branch})
			writeReply(w, Reply{Result: result}, err)
			return
		}
		if op.Action == "cancel_merge_request" {
			p.revokeRecoveries(op)
		}
		p.run(w, r, op, nil)
	case r.Method == http.MethodPost && uid == p.executor && (r.URL.Path == "/ci/prepare" || r.URL.Path == "/ci/dispatch"):
		action := PrepareCI
		if r.URL.Path == "/ci/dispatch" {
			action = DispatchCI
			p.recoveryMu.Lock()
			defer p.recoveryMu.Unlock()
		}
		op, ok := p.consumeFor(r.Header.Get("X-Fleet-Publish-Ticket"), func(op Operation) bool { return op.Action == action })
		if !ok {
			writeReply(w, Reply{}, errors.New("publisher-ci-ticket-invalid"))
			return
		}
		p.runCI(w, r.WithContext(namePull(r.Context(), op.Number)), op)
	case r.Method == http.MethodPost && r.URL.Path == "/push" && uid == p.executor:
		// A push must not move the head between mark_ready's review check and mutation.
		p.recoveryMu.Lock()
		defer p.recoveryMu.Unlock()
		op, ok := p.consume(r.Header.Get("X-Fleet-Publish-Ticket"))
		if !ok {
			writeReply(w, Reply{}, errors.New("publisher-push-ticket-invalid; read the current PR status before retrying"))
			return
		}
		if op.TaskID != "" {
			defer p.finishTaskPush(op.TaskID)
		}
		p.run(w, r.WithContext(namePull(r.Context(), op.Number)), op, r.Body)
	default:
		w.WriteHeader(http.StatusForbidden)
	}
}

func (p *publisher) issue(op Operation) string {
	ticket := rand.Text()
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for id, t := range p.tickets {
		if now.After(t.expires) {
			delete(p.tickets, id)
		}
	}
	p.tickets[ticket] = pushTicket{op: op, expires: now.Add(time.Minute)}
	return ticket
}

func (p *publisher) consume(ticket string) (Operation, bool) {
	return p.consumeFor(ticket, func(op Operation) bool { return PushAction(op.Action) })
}

func (p *publisher) consumeFor(ticket string, accepts func(Operation) bool) (Operation, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.tickets[ticket]
	if !ok || !accepts(t.op) || !time.Now().Before(t.expires) {
		return t.op, false
	}
	delete(p.tickets, ticket)
	if task := t.op.TaskID; task != "" {
		p.beginTaskPush(task)
	}
	return t.op, true
}

// The caller holds mu.
func (p *publisher) beginTaskPush(task string) {
	if p.activePushes == nil {
		p.activePushes = make(map[string]int)
	}
	p.activePushes[task]++
}

func (p *publisher) finishTaskPush(task string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.activePushes[task]--
	if p.activePushes[task] == 0 {
		delete(p.activePushes, task)
	}
}

// Order the handoff against both unused tickets and pushes already consuming one.
func (p *publisher) fenceTaskPushes(task string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.activePushes[task] > 0 {
		return errors.New("A publishing push for this task is in progress")
	}
	for id, t := range p.tickets {
		if t.op.TaskID == task {
			delete(p.tickets, id)
		}
	}
	return nil
}

// A veto, recovery ref update and CI dispatch are ordered under recoveryMu.
// A veto that arrives first invalidates outstanding mutation tickets for that PR.
func (p *publisher) revokeRecoveries(veto Operation) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, t := range p.tickets {
		if (t.op.Action == RepublishDraft || t.op.Action == DispatchCI) && t.op.Repo == veto.Repo &&
			(veto.Number == 0 || t.op.Number == veto.Number) &&
			(veto.Branch == "" || t.op.Branch == veto.Branch) {
			delete(p.tickets, id)
		}
	}
}

func validOperation(op Operation) bool {
	if op.Base != "main" || op.Number < 0 || (op.DraftOnly && op.Action != RepublishDraft) || (op.RecoverDraftReceipt && !op.DraftOnly) || (op.Lease != "" && op.Action != RepublishDraft) || (op.Head != "" && !validSHA(op.Head)) ||
		strings.ContainsAny(op.Branch, " ~^:?*[\\\x00\t\n\r") || strings.Contains(op.Branch, "..") {
		return false
	}
	if op.Repo != "" && op.Repo != Repo && (!repositoryName.MatchString(op.Repo) || op.CI != nil || op.Action == ClosePR) {
		return false // CI reruns and closing serve Fleet's repository alone
	}
	if op.Action == FenceTaskPushes {
		return op.TaskID != "" && op.Branch == "" && op.Number == 0
	}
	if op.Action == FenceRecovery || op.Action == "cancel_merge_request" {
		return op.Branch != "" || op.Number > 0
	}
	if !strings.HasPrefix(op.Branch, "fleet/") || len(op.Branch) <= len("fleet/") {
		return false
	}
	switch op.Action {
	case PrepareCI, DispatchCI:
		c := op.CI
		return op.TaskID == "" && c != nil && c.ProjectId == "fleet" && c.Provider == "github" && c.Host == Host &&
			c.Repo == Repo && ciString(c.Prefix) == "fleet" && ciString(c.Branch) == op.Branch && c.BaseBranch == op.Base &&
			c.Number != nil && *c.Number == op.Number && op.Number > 0 && ciString(c.ExpectedHeadSha) == op.Head &&
			validSHA(op.Head) && c.CiRecovery != nil && c.CiRecovery.RunId > 0 && c.CiRecovery.Attempt > 0 &&
			c.CiRecovery.Policy.Workflow == ".github/workflows/ci.yml" && (op.Action != DispatchCI || c.CiRecovery.Attempt == 1 && !c.CiRecovery.ObserveOnly)
	case "status", ResolveMergeTarget:
		return true
	case "publish_draft":
		return validSHA(op.Head) && op.Number == 0 && strings.TrimSpace(op.Title) != ""
	case RepublishDraft:
		return validSHA(op.Head) && validSHA(op.Lease) && op.Head != op.Lease && op.Number > 0
	case ClosePR:
		return op.Prefix == "fleet" && ManagedCloseBranch(op.Branch, op.Prefix, op.Base) && op.Number > 0 && validSHA(op.Head) &&
			(op.RetirementStep == RetireInspect || op.RetirementStep == RetireClose || op.RetirementStep == RetireDelete || op.RetirementStep == RetireComment || IsHygieneStep(op.RetirementStep))
	case "mark_ready":
		return true
	case EditBody:
		return op.Replaces != ""
	case "record_code_review":
		return validSHA(op.Head) && len(op.Description) <= 140 && strings.TrimSpace(op.Description) != "" &&
			!strings.ContainsAny(op.Description, "\r\n\x00")
	case "request_merge":
		return op.MergeMethod == "squash" || op.MergeMethod == "merge" || op.MergeMethod == "rebase"
	default:
		return false
	}
}

func writeReply(w http.ResponseWriter, v Reply, err error) {
	if err != nil {
		v = Reply{Error: err.Error()}
	}
	_ = json.NewEncoder(w).Encode(v)
}

func (p *publisher) runCI(w http.ResponseWriter, r *http.Request, op Operation) {
	ctx, cancel := context.WithTimeout(r.Context(), 50*time.Second)
	defer cancel()
	t, err := p.installation.access(ctx)
	result := ciPublisherReply{}
	reply := Reply{}
	switch {
	case err != nil:
		result.Observation = contract.PublishingCIObservation{State: contract.PublishingCIStateRateLimited, Reason: "publisher_ci_unavailable"}
	case t.permissions["actions"] != "write":
		result.Observation = ciRefused("publisher_actions_write_missing")
	default:
		target := *op.CI
		result.Observation, _ = RecoverGitHubCI(ctx, target, t.value, p.installation.do, func(name string) string {
			// Emit only Fleet's configured required job names from this App path: go, app and the jobs behind go.
			if name == "go" || name == "app" || name == "go-build" || name == "go-test" || name == "ui-stability" {
				return name
			}
			return ""
		}, func(jobs []contract.PublishingCIFailedJob) bool {
			if op.Action == DispatchCI {
				return true
			}
			result.Jobs = jobs
			return false
		})
	}
	reply.Result, err = json.Marshal(result)
	writeReply(w, reply, err)
}

func (p *publisher) run(w http.ResponseWriter, r *http.Request, op Operation, pack io.Reader) {
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	ctx = nameOnSpan(ctx, "fleet.repo", op.Repo)
	serving := p.serving(op.Repo)
	t, err := serving.access(ctx)
	if err != nil {
		writeReply(w, Reply{}, err)
		return
	}
	g := github{installation: serving, token: t}
	pushPack := func(ctx context.Context) error {
		err := push(ctx, op, pack, g)
		if errors.Is(err, pushUnconfirmed) {
			serving.invalidate(t.value)
		}
		return err
	}
	if op.Action == ClosePR {
		ref := contract.RepoRef{Provider: "github", Host: Host, Slug: Repo}
		result, err := ManagedRetirementStep(ctx, ref, op, func(callCtx context.Context, method, path string, payload, out any) error {
			// Get an issue exposes the PR's current closer. Fleet's
			// public repository supports this read without an Issues grant.
			if method == http.MethodGet && path == g.repoPath()+"/issues/"+strconv.FormatInt(op.Number, 10) {
				return g.installation.api(callCtx, "", method, path, nil, out)
			}
			return g.rest(callCtx, method, path, payload, out)
		}, Actor, func(branch, head string) error {
			return deleteRemoteBranch(ctx, branch, head, t)
		})
		if err != nil {
			writeReply(w, Reply{}, err)
			return
		}
		body, err := json.Marshal(result)
		writeReply(w, Reply{Result: body}, err)
		return
	}
	var result map[string]any
	switch op.Action {
	case RepublishDraft:
		result, err = g.republish(ctx, op, pushPack)
	case "publish_draft":
		result, err = g.draft(ctx, op, pushPack)
	default:
		result, err = g.publication(ctx, op)
	}
	if err != nil {
		writeReply(w, Reply{}, err)
		return
	}
	if number, ok := result["number"].(int64); ok {
		namePull(r.Context(), number) // a new pull request has its number only now
	}
	result["appId"], result["installationId"] = p.installation.app, p.installation.id
	body, err := json.Marshal(result)
	writeReply(w, Reply{Result: body}, err)
}

func push(ctx context.Context, op Operation, pack io.Reader, g github) error {
	dir, err := os.MkdirTemp("", "fleet-publisher-")
	if err != nil {
		return errors.New("publisher-object-directory-unavailable")
	}
	defer os.RemoveAll(dir)
	loadBase := func(base string) error {
		if op.Base != "main" {
			return errors.New("publisher-incremental-pack-requires-main")
		}
		_, err := git(ctx, dir, nil, g.token.value, "fetch", "--no-tags", "--no-recurse-submodules", "--",
			g.token.remote(), "refs/heads/main:refs/fleet/base")
		if err != nil {
			return errors.New("publisher-incremental-pack-prerequisite-fetch-failed")
		}
		if _, err := git(ctx, dir, nil, "", "merge-base", "--is-ancestor", base, "refs/fleet/base"); err != nil {
			return errors.New("publisher-incremental-pack-prerequisite-unavailable")
		}
		return nil
	}
	if err := importPublishingObjects(ctx, dir, pack, op.Head, loadBase); err != nil {
		return err
	}
	if _, err := git(ctx, dir, nil, "", "check-ref-format", "refs/heads/"+op.Branch); err != nil {
		return errors.New("publisher-branch-invalid")
	}
	if op.DraftOnly {
		baseHead, err := g.branchHead(ctx, op.Base)
		if err != nil {
			return fmt.Errorf("managed draft rebase could not confirm the current main head: %w", err)
		}
		if baseHead == "" {
			return errors.New("managed draft rebase could not find current main")
		}
		if _, err := git(ctx, dir, nil, "", "merge-base", "--is-ancestor", baseHead, op.Head); err != nil {
			return errors.New("managed draft rebase candidate does not contain current main; fetch and rebase before retrying")
		}
	}
	ref := "refs/heads/" + op.Branch
	args := []string{"push", "--no-follow-tags", "--recurse-submodules=no"}
	if op.Lease != "" {
		args = append(args, "--force-with-lease="+ref+":"+op.Lease)
	}
	args = append(args, "--", g.token.remote(), op.Head+":"+ref)
	if _, err := git(ctx, dir, nil, g.token.value, args...); err != nil {
		return pushUnconfirmed
	}
	return nil
}

// pushDryRun asks GitHub to accept a push of an empty commit without making it: "ok" or a reason code.
func pushDryRun(ctx context.Context, t token) string {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "fleet-publisher-")
	if err != nil {
		return "" // nothing was tested
	}
	defer os.RemoveAll(dir)
	var head []byte
	for _, args := range [][]string{{"init", "--bare", "--template=", "--object-format=sha1", "."}, {"mktree"},
		{"-c", "user.name=fleet", "-c", "user.email=fleet@localhost", "commit-tree", "-m", "readiness"}} {
		if args[0] == "-c" {
			args = append(args, strings.TrimSpace(string(head))) // the empty tree
		}
		if head, err = git(ctx, dir, nil, "", args...); err != nil {
			return ""
		}
	}
	_, err = git(ctx, dir, nil, t.value, "push", "--dry-run", "--", t.remote(), strings.TrimSpace(string(head))+":refs/heads/fleet/readiness-check")
	var failure gitFailure
	switch {
	case err == nil:
		return "ok"
	case ctx.Err() != nil:
		return "push-deadline"
	case errors.As(err, &failure) && contract.GitNetworkFailure(failure.stderr):
		return "push-network-unreachable"
	}
	return "push-refused"
}

func (t token) remote() string { return gitOrigin + t.repo.Name + ".git" }

// gitFailure: a failed git command with its stderr, which is read here and never passed on.
type gitFailure struct {
	error
	stderr string
}

func (f gitFailure) Unwrap() error { return f.error }

func deleteRemoteBranch(ctx context.Context, branch, head string, t token) error {
	dir, err := os.MkdirTemp("", "fleet-publisher-")
	if err != nil {
		return errors.New("publisher-object-directory-unavailable")
	}
	defer os.RemoveAll(dir)
	if _, err := git(ctx, dir, nil, "", "init", "--bare", "--template=", "--object-format=sha1", "."); err != nil {
		return errors.New("publisher-object-directory-unavailable")
	}
	if _, err := git(ctx, dir, nil, t.value, DeleteBranchArgs(branch, head, t.remote())...); err != nil {
		return pushUnconfirmed
	}
	return nil
}

func importPublishingObjects(ctx context.Context, dir string, pack io.Reader, head string, loadBase func(string) error) error {
	if _, err := git(ctx, dir, nil, "", "init", "--bare", "--template=", "--object-format=sha1", "."); err != nil {
		return errors.New("publisher-object-directory-unavailable")
	}
	// Bound an untrusted stream before Git parses it. This ceiling protects the dedicated service's temporary storage.
	reader := &io.LimitedReader{R: pack, N: 512 << 20}
	stream := bufio.NewReader(reader)
	if prefix, _ := stream.Peek(len(PackChainV1)); string(prefix) == PackChainV1 {
		_, _ = stream.Discard(len(PackChainV1))
		if err := importPackChain(ctx, dir, stream, head, loadBase); err != nil {
			return err
		}
	} else if err := importPackSegment(ctx, dir, stream, head, "", loadBase); err != nil {
		return err
	}
	if reader.N == 0 {
		return errors.New("publisher-object-pack-rejected")
	}
	return nil
}

func importPackChain(ctx context.Context, dir string, stream *bufio.Reader, head string, loadBase func(string) error) error {
	var previous string
	for {
		var size uint64
		err := binary.Read(stream, binary.BigEndian, &size)
		if errors.Is(err, io.EOF) && previous == head {
			return nil
		}
		if err != nil || size == 0 || size >= 512<<20 {
			return errors.New("publisher-pack-chain-invalid")
		}
		var rawHead [40]byte
		if _, err := io.ReadFull(stream, rawHead[:]); err != nil || !contract.ValidPublishingSHA(string(rawHead[:])) {
			return errors.New("publisher-pack-chain-invalid")
		}
		entry := &io.LimitedReader{R: stream, N: int64(size)}
		entryHead := string(rawHead[:])
		if err := importPackSegment(ctx, dir, bufio.NewReader(entry), entryHead, previous, loadBase); err != nil {
			return err
		}
		if entry.N != 0 {
			return errors.New("publisher-pack-chain-incomplete")
		}
		previous = entryHead
	}
}

func importPackSegment(ctx context.Context, dir string, stream *bufio.Reader, head, previous string, loadBase func(string) error) error {
	var base string
	if prefix, _ := stream.Peek(len(IncrementalPackV1)); string(prefix) == IncrementalPackV1 {
		var header [len(IncrementalPackV1) + 40 + 1]byte
		if _, err := io.ReadFull(stream, header[:]); err != nil || header[len(header)-1] != '\n' {
			return errors.New("publisher-incremental-pack-header-invalid")
		}
		base = string(header[len(IncrementalPackV1) : len(header)-1])
		if !contract.ValidPublishingSHA(base) {
			return errors.New("publisher-incremental-pack-header-invalid")
		}
		if previous == "" {
			if err := loadBase(base); err != nil {
				return err
			}
		}
	}
	if previous != "" && base != previous {
		return errors.New("publisher-pack-chain-prerequisite-mismatch")
	}
	if _, err := git(ctx, dir, stream, "", "index-pack", "--strict", "--stdin"); err != nil {
		return errors.New("publisher-object-pack-rejected")
	}
	out, err := git(ctx, dir, nil, "", "rev-parse", "--verify", head+"^{commit}")
	if err != nil || strings.TrimSpace(string(out)) != head {
		return errors.New("publisher-object-head-mismatch")
	}
	if base != "" && previous == "" {
		if _, err := git(ctx, dir, nil, "", "merge-base", "--is-ancestor", base, head); err != nil {
			return errors.New("publisher-incremental-pack-head-mismatch")
		}
	}
	return nil
}

func git(ctx context.Context, dir string, stdin io.Reader, secret string, args ...string) ([]byte, error) {
	hardening := []string{"-c", "core.hooksPath=/dev/null", "-c", "credential.helper=",
		"-c", "http.followRedirects=false", "-c", "protocol.allow=never", "-c", "protocol.https.allow=always"}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := obs.Command("/usr/bin/git", append(hardening, args...)...)
	cmd.Dir, cmd.Stdin = dir, stdin
	cmd.Env = []string{"HOME=" + dir, "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1"}
	// The secret goes only to the remote that this command names.
	if i := slices.IndexFunc(args, func(arg string) bool { return strings.HasPrefix(arg, gitOrigin) }); i >= 0 && secret != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + secret))
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http."+args[i]+".extraHeader",
			fmt.Sprintf("GIT_CONFIG_VALUE_0=Authorization: Basic %s", basic))
	}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	proc, err := supervise.Spawn(supervise.Spec{Cmd: cmd.Cmd, KillLeftovers: true, Context: ctx})
	if err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		proc.End(ctx.Err())
	case <-proc.Done():
	}
	if err = proc.Wait(); err != nil {
		err = gitFailure{err, errOut.String()}
	}
	return out.Bytes(), err
}
