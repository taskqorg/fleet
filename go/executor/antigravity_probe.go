package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/errtrack"
)

const (
	antigravityWriteRecheck     = 10 * time.Minute
	antigravityTimeoutRetry     = 2 * time.Minute
	antigravityMeasuringUnknown = 30 * time.Minute
	antigravityProbeSandbox     = true
	antigravityProbeBranch      = "fleet/antigravity-probe"
	gitfileFailure              = "fatal: gitfile does not point to a valid repository"
	gitObjectWriteFailure       = "insufficient permission for adding an object to repository database"
	antigravityProofFile        = "antigravity-sandbox-probe.json"
	antigravityProofRevision    = 3 // the launch uses a verified workspace-private repository, and on Linux runs under the install-path guard
	antigravityToolFailure      = "Antigravity reported a failed tool during the sandbox probe"
)

type antigravityProbeUnavailable string

func (err antigravityProbeUnavailable) Error() string { return string(err) }

type antigravityProbeDenial string

func (err antigravityProbeDenial) Error() string { return string(err) }

func isAntigravityProbeTimeout(err error) bool {
	if err == nil {
		return false
	}
	// A confirmed denial stays a failure whatever its summary says.
	var denial antigravityProbeDenial
	if errors.As(err, &denial) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no answer from the cli") || strings.Contains(msg, "timed out") || strings.Contains(msg, "deadline exceeded")
}

type antigravityProbeKey struct {
	executable, version, account, binding string
	sandbox                               bool
}

func antigravityBindingFingerprint(binding any) string {
	cmd := &exec.Cmd{}
	passEnv(cmd, nativeEnvAllow...)
	return sha([]byte(enc([]any{binding, cmd.Env})))
}

type persistedAntigravityProof struct {
	Executable   string                       `json:"executable"`
	Version      string                       `json:"version"`
	Account      string                       `json:"account"`
	Binding      string                       `json:"binding"`
	Sandbox      bool                         `json:"sandbox"`
	State        contract.ReadinessProbeState `json:"state"`
	CheckedAt    int64                        `json:"checkedAt"`
	Ok           bool                         `json:"ok"`
	Detail       string                       `json:"detail,omitempty"`
	QuotaChecked bool                         `json:"quotaChecked,omitempty"`
	Revision     int                          `json:"revision"`
}

type antigravityWriteCache struct {
	mu             sync.Mutex
	key            antigravityProbeKey
	epoch          uint64
	busy           bool
	loaded         bool
	legacyFailure  bool
	storePath      string
	checked        time.Time
	measuringSince time.Time
	unavailable    *string
	proof          *contract.AntigravitySandboxProbe
	quotaUntil     map[string]int64
}

func (c *antigravityWriteCache) setStorePath(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storePath == "" {
		c.storePath = path
	}
}

func (c *antigravityWriteCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	c.proof = nil
	c.checked = time.Time{}
	c.measuringSince = time.Time{}
	c.unavailable = nil
	c.loaded = true
	c.legacyFailure = false
	if c.storePath != "" {
		_ = os.Remove(c.storePath)
	}
}

func loadPersistedAntigravityProof(path string, key antigravityProbeKey) (*contract.AntigravitySandboxProbe, time.Time, bool) {
	if path == "" || key.version == "" {
		return nil, time.Time{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, time.Time{}, false
	}
	var saved persistedAntigravityProof
	if err := json.Unmarshal(raw, &saved); err != nil {
		return nil, time.Time{}, false
	}
	if saved.CheckedAt <= 0 {
		return nil, time.Time{}, false
	}
	if saved.State != contract.ReadinessProbeStatePassed && saved.State != contract.ReadinessProbeStateFailed {
		return nil, time.Time{}, false
	}
	if saved.Ok != (saved.State == contract.ReadinessProbeStatePassed) {
		return nil, time.Time{}, false
	}
	if saved.State == contract.ReadinessProbeStateFailed && !saved.QuotaChecked {
		// Pre-quota versions could persist a provider refusal as a write failure.
		state := contract.ReadinessProbeStateUnknown
		detail := contract.AntigravityLegacySandboxFailure
		return &contract.AntigravitySandboxProbe{State: &state, Detail: &detail}, time.Time{}, true
	}
	if saved.Revision != antigravityProofRevision || saved.Executable != key.executable || saved.Version != key.version ||
		saved.Account != key.account || saved.Binding != key.binding || saved.Sandbox != key.sandbox {
		return nil, time.Time{}, false
	}
	state := saved.State
	checkedAt := saved.CheckedAt
	ok := saved.Ok
	p := &contract.AntigravitySandboxProbe{
		State:     &state,
		CheckedAt: &checkedAt,
		Ok:        &ok,
	}
	if saved.Detail != "" {
		d := saved.Detail
		p.Detail = &d
	}
	return p, time.UnixMilli(saved.CheckedAt), true
}

func savePersistedAntigravityProof(path string, key antigravityProbeKey, p *contract.AntigravitySandboxProbe) {
	if path == "" || p == nil || p.CheckedAt == nil || *p.CheckedAt <= 0 {
		return
	}
	state := p.ProbeState()
	if state != contract.ReadinessProbeStatePassed && state != contract.ReadinessProbeStateFailed {
		return
	}
	rec := persistedAntigravityProof{
		Executable:   key.executable,
		Version:      key.version,
		Account:      key.account,
		Binding:      key.binding,
		Sandbox:      key.sandbox,
		State:        state,
		CheckedAt:    *p.CheckedAt,
		Ok:           state == contract.ReadinessProbeStatePassed,
		QuotaChecked: true,
		Revision:     antigravityProofRevision,
	}
	if p.Detail != nil {
		rec.Detail = *p.Detail
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".antigravity-probe-*.tmp")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	_ = os.Rename(tmp.Name(), path)
}

func (c *antigravityWriteCache) rememberQuotaLocked(account string, reset int64) {
	if c.quotaUntil == nil {
		c.quotaUntil = map[string]int64{}
	}
	c.quotaUntil[account] = max(c.quotaUntil[account], reset)
}

func putAntigravityQuota(journal execer, binding string, reset int64) error {
	_, err := journal.Exec(`INSERT INTO antigravity_quota(binding,resets_at) VALUES(?,?)
 ON CONFLICT(binding) DO UPDATE SET resets_at=max(antigravity_quota.resets_at,excluded.resets_at)`, binding, reset)
	return err
}

// localAntigravityQuota reads on db: the writer for admission, the poll's reader (bounded by ctx) for the probe.
func (e *executor) localAntigravityQuota(ctx context.Context, db *sql.DB, binding string) (int64, error) {
	if db == nil {
		return 0, errAntigravityQuotaUnknown
	}
	var reset int64
	err := db.QueryRowContext(ctx, `SELECT coalesce((SELECT resets_at FROM antigravity_quota WHERE binding=?), 0)`, binding).Scan(&reset)
	return reset, err
}

// Each probe asks the coordinator for the current stop on this registered
// binding. A host never receives quota state for an unbound account.
func (e *executor) coordinatorAntigravityQuota(ctx context.Context, binding string) error {
	route := contract.RouteAccountsAntigravityQuota.Path
	response := sendWithClient(ctx, outboxClient, e.url, e.token, route, route, contract.AntigravityQuotaRequest{HostId: e.host, Binding: binding})
	var reply contract.AntigravityQuotaReply
	if response.kind != answerOK || !has(decM(string(response.value)), "resetsAt") || json.Unmarshal(response.value, &reply) != nil {
		return errAntigravityQuotaUnknown
	}
	if reply.ResetsAt != nil && *reply.ResetsAt > nowMs() {
		return antigravityQuotaError{reply.ResetsAt}
	}
	return nil
}

func (e *executor) antigravitySandboxPrompt(ctx context.Context, binding string, write func() error) error {
	if err := e.coordinatorAntigravityQuota(ctx, binding); err != nil {
		return err
	}
	// Serialize the actual write with the worker's durable quota observation.
	e.antigravityQuotaMu.Lock()
	defer e.antigravityQuotaMu.Unlock()
	if err := e.localAntigravityQuotaAdmission(binding); err != nil {
		return err
	}
	return write()
}

func (e *executor) localAntigravityQuotaAdmission(binding string) error {
	reset, err := e.localAntigravityQuota(context.Background(), e.db, binding)
	if err != nil {
		return errAntigravityQuotaUnknown
	}
	if reset > nowMs() {
		return antigravityQuotaError{&reset}
	}
	return nil
}

func (c *antigravityWriteCache) observe(key antigravityProbeKey, now time.Time, probe func() error) *contract.AntigravitySandboxProbe {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key != key {
		c.key = key
		c.epoch++
		c.proof = nil
		c.checked = time.Time{}
		c.measuringSince = time.Time{}
		c.unavailable = nil
		c.loaded = false
		c.legacyFailure = false
	}
	if key.version == "" {
		return nil
	}
	if c.proof == nil && !c.loaded {
		c.loaded = true
		if saved, checkedAt, ok := loadPersistedAntigravityProof(c.storePath, key); ok {
			if saved.Unknown() {
				c.legacyFailure = true
			} else if now.Sub(checkedAt) < antigravityWriteRecheck {
				c.proof = saved
				c.checked = checkedAt
			}
		}
	}
	if c.proof == nil && c.measuringSince.IsZero() {
		c.measuringSince = now
	}
	if !c.busy && now.UnixMilli() >= c.quotaUntil[key.account] && ((c.proof == nil && (c.checked.IsZero() || now.Sub(c.checked) >= antigravityTimeoutRetry)) || (c.proof != nil && now.Sub(c.checked) >= antigravityWriteRecheck)) {
		c.busy = true
		epoch := c.epoch
		storePath := c.storePath
		probeKey := key
		errtrack.Go("antigravity.sandbox-write", func() {
			err := probe()
			c.mu.Lock()
			defer c.mu.Unlock()
			c.busy = false
			if c.epoch != epoch {
				return
			}
			var quota antigravityQuotaError
			if errors.As(err, &quota) {
				if quota.reset != nil {
					c.rememberQuotaLocked(probeKey.account, *quota.reset)
					return
				}
				err = antigravityProbeUnavailable(quota.Error())
			}
			c.checked = time.Now()
			// A timeout keeps the previous proof and retries on the existing schedule.
			if isAntigravityProbeTimeout(err) {
				detail := "Antigravity did not answer the sandbox probe before its deadline"
				if c.proof == nil {
					c.unavailable = &detail
				} else {
					fmt.Fprintln(os.Stderr, detail)
				}
				return
			}
			if unavailable, ok := err.(antigravityProbeUnavailable); ok {
				// An expired proof cannot be restored on restart even if removal fails.
				if c.proof != nil && storePath != "" {
					_ = os.Remove(storePath)
				}
				c.proof = nil
				if c.measuringSince.IsZero() {
					c.measuringSince = c.checked
				}
				detail := unavailable.Error()
				c.unavailable = &detail
				return
			}
			c.unavailable = nil
			c.measuringSince = time.Time{}
			c.legacyFailure = false
			state := contract.ReadinessProbeStatePassed
			ok := true
			if err != nil {
				state = contract.ReadinessProbeStateFailed
				ok = false
			}
			checkedAt := c.checked.UnixMilli()
			p := &contract.AntigravitySandboxProbe{
				State:     &state,
				CheckedAt: &checkedAt,
				Ok:        &ok,
			}
			if err != nil {
				d := err.Error()
				p.Detail = &d
			}
			c.proof = p
			// Persist while holding c.mu so invalidate() cannot race and be resurrected by an older goroutine.
			savePersistedAntigravityProof(storePath, probeKey, p)
		})
	}
	quotaDeferred := now.UnixMilli() < c.quotaUntil[key.account]
	if c.proof != nil && (!quotaDeferred || c.proof.Passed()) {
		return c.proof
	}
	state := contract.ReadinessProbeStateNotMeasured
	detail := c.unavailable
	switch {
	case c.legacyFailure:
		reason := contract.AntigravityLegacySandboxFailure
		detail = &reason
	case quotaDeferred:
		reason := antigravityQuotaStop
		detail = &reason
	}
	if c.legacyFailure || quotaDeferred || now.Sub(c.measuringSince) >= antigravityMeasuringUnknown {
		state = contract.ReadinessProbeStateUnknown
	}
	since := c.measuringSince.UnixMilli()
	return &contract.AntigravitySandboxProbe{State: &state, Since: &since, Detail: detail}
}

func (e *executor) antigravitySandboxProbe(versions []contract.HarnessVersion) *contract.AntigravitySandboxProbe {
	if e.root == "" || e.sessions == "" {
		return nil
	}
	e.antigravityWrite.setStorePath(filepath.Join(e.root, antigravityProofFile))
	key := localAntigravityProbeKey(versions)
	if key.version == "" {
		return nil
	}
	if e.pollDB() == nil {
		return nil // no reader: the field is omitted, never a wait on the writer
	}
	qctx, cancel := context.WithTimeout(e.baseCtx(), journalReadTimeout)
	reset, err := e.localAntigravityQuota(qctx, e.pollDB(), key.account)
	cancel()
	if err != nil {
		state := contract.ReadinessProbeStateUnknown
		detail := errAntigravityQuotaUnknown.Error()
		return &contract.AntigravitySandboxProbe{State: &state, Detail: &detail}
	}
	if reset > nowMs() {
		e.antigravityWrite.mu.Lock()
		e.antigravityWrite.rememberQuotaLocked(key.account, reset)
		e.antigravityWrite.mu.Unlock()
	}
	return e.antigravityWrite.observe(key, time.Now(), func() error {
		if err := e.coordinatorAntigravityQuota(e.baseCtx(), key.account); err != nil {
			return err
		}
		registry, err := readRegistry()
		if err != nil {
			return errAntigravityQuotaUnknown
		}
		binding, ok := registry[key.account]
		if !ok {
			return errAntigravityQuotaUnknown
		}
		binding.Executable = key.executable
		return withAntigravityProbeQuota(func() (M, error) {
			return antigravityReadLimits(binding)
		}, func() error {
			if err := e.localAntigravityQuotaAdmission(key.account); err != nil {
				return err
			}
			return runAntigravitySandboxProbe(e.baseCtx(), e.sessions, key, func(ctx context.Context, write func() error) error {
				return e.antigravitySandboxPrompt(ctx, key.account, write)
			})
		})
	})
}

const errAntigravityQuotaUnknown = antigravityProbeUnavailable("Antigravity quota is unknown before the sandbox probe")

func withAntigravityProbeQuota(read func() (M, error), probe func() error) error {
	reading, err := read()
	if err != nil {
		return errAntigravityQuotaUnknown
	}
	windows := typed[contract.LimitReading](reading).Readings
	if len(windows) == 0 {
		return errAntigravityQuotaUnknown
	}
	now := nowMs()
	var reset int64
	var resetUnknown bool
	for _, w := range windows {
		if (w.Pct == nil || *w.Pct < 100) && str0(w.Status) != "rejected" {
			continue
		}
		if w.ResetsAt == nil {
			resetUnknown = true
			continue
		}
		reset = max(reset, *w.ResetsAt)
	}
	if reset > now {
		return antigravityQuotaError{&reset}
	}
	if resetUnknown {
		return antigravityQuotaError{}
	}
	return probe()
}

func antigravityRunQuota(command contract.Command, data json.RawMessage) (string, int64) {
	var reading contract.LimitReading
	if json.Unmarshal(data, &reading) != nil || reading.Harness != "antigravity" {
		return "", 0
	}
	var reset int64
	for _, window := range reading.Readings {
		if str0(window.Status) == "rejected" && window.ResetsAt != nil {
			reset = max(reset, *window.ResetsAt)
		}
	}
	if reset <= nowMs() {
		return "", 0
	}
	start, err := payloadOf[contract.StartPayload](command)
	if err != nil {
		return "", 0
	}
	return str0(start.Account), reset
}

func localAntigravityProbeKey(versions []contract.HarnessVersion) antigravityProbeKey {
	raw, err := readNativeRegistryFile(os.Getenv("FLEET_NATIVE_ACCOUNTS"))
	if err != nil {
		return antigravityProbeKey{}
	}
	registry := decM(string(raw))
	accounts := make([]string, 0, len(registry))
	for account, value := range registry {
		binding := typed[registryEntry](value)
		if binding.Harness == "antigravity" && binding.Readiness == "ready" {
			accounts = append(accounts, account)
		}
	}
	slices.Sort(accounts)
	for _, account := range accounts {
		binding := typed[registryEntry](registry[account])
		executable, managed, err := managedExecutable(binding.Harness, binding.Executable, "")
		if err != nil || !filepath.IsAbs(executable) {
			continue
		}
		var observed *string
		if managed {
			for _, v := range versions {
				if v.Harness == binding.Harness {
					observed = v.Observed
					break
				}
			}
		} else {
			cliObservationsMu.Lock()
			observed = observeCLIVersion(executable)
			cliObservationsMu.Unlock()
		}
		if observed != nil {
			return antigravityProbeKey{
				executable: executable, version: *observed, sandbox: antigravityProbeSandbox, account: account,
				binding: antigravityBindingFingerprint(registry[account]),
			}
		}
	}
	return antigravityProbeKey{}
}

const antigravityProbeCommand = "printf 'fleet-probe\\n' > fleet-probe.txt && " +
	"git status --short --untracked-files=all > output/status && " +
	"git add -- fleet-probe.txt output/status && " +
	"git -c user.name=Fleet -c user.email=fleet@localhost -c commit.gpgSign=false -c core.hooksPath=/dev/null commit -m fleet-sandbox-probe"

func addAntigravityGitWorkspace(cmd *exec.Cmd, work string) error {
	repo, err := privateWorktreeGit(work)
	if err != nil {
		return err
	}
	// The common directory contains the worktree's admin directory, objects and refs.
	cmd.Args = append(cmd.Args, "--add-dir", repo)
	return nil
}

func runAntigravitySandboxProbe(ctx context.Context, sessions string, key antigravityProbeKey, sendPrompt func(context.Context, func() error) error) error {
	if err := os.MkdirAll(sessions, 0700); err != nil {
		return antigravityProbeUnavailable("could not prepare the session root for the probe")
	}
	session, err := os.MkdirTemp(sessions, ".antigravity-probe-session-")
	if err != nil {
		return antigravityProbeUnavailable("could not create the probe session")
	}
	defer os.RemoveAll(session)
	repo := filepath.Join(session, "seed")
	work := filepath.Join(session, "worktree")
	for _, args := range [][]string{
		{"init", "--template=", "-q", repo},
		{"-c", "user.name=Fleet", "-c", "user.email=fleet@localhost", "-c", "commit.gpgSign=false", "commit", "-q", "--allow-empty", "-m", "base"},
	} {
		dir := repo
		if args[0] == "init" {
			dir = session
		}
		if _, err := antigravityProbeGit(dir, args...); err != nil {
			return antigravityProbeUnavailable("could not prepare the probe Git worktree")
		}
	}
	if err := makePrivateWorktree(repo, work, "HEAD", "refs/heads/"+antigravityProbeBranch, false); err != nil {
		return antigravityProbeUnavailable("could not prepare the private probe Git worktree")
	}
	base, err := antigravityProbeGit(repo, "rev-parse", "HEAD")
	if err != nil {
		return antigravityProbeUnavailable("could not read the probe base commit")
	}
	if err := os.Mkdir(filepath.Join(work, "output"), 0755); err != nil {
		return antigravityProbeUnavailable("could not provision the probe output directory")
	}
	profile := M{
		"harness": "antigravity", "account": key.account,
		"settings": M{"mode": "accept-edits", "sandbox": key.sandbox},
		"text":     "This is a disposable Fleet capability probe. Run exactly this command once in the current working directory using run_command. If it fails, stop. Do not retry or change any other files.\n" + antigravityProbeCommand,
	}
	cmd, _, err := commandRegistry(work, "", profile, os.Getenv("FLEET_NATIVE_ACCOUNTS"), &key)
	if err != nil {
		return antigravityProbeUnavailable("could not launch Antigravity with the ready local binding")
	}
	if cmd.Path != key.executable {
		return antigravityProbeUnavailable("Antigravity executable changed before the probe")
	}
	if err := addAntigravityGitWorkspace(cmd, work); err != nil {
		return antigravityProbeUnavailable("could not verify the probe worktree's Git directory")
	}
	setEnv(cmd, "FLEET_OUTPUT_DIR", filepath.Join(work, "output"))
	if err := harnessGuard(cmd); err != nil {
		return antigravityProbeUnavailable("could not guard the install paths for the probe: " + err.Error())
	}
	protocol := newACPSession(work, "", profile, nil)
	protocol.useDefaultModel = true
	if err := antigravityProbeTurn(ctx, cmd, protocol, sendPrompt); err != nil {
		return err
	}
	history, err := antigravityProbeGit(work, "rev-list", "--first-parent", "--max-count=2", "refs/heads/"+antigravityProbeBranch)
	if err != nil {
		return antigravityProbeUnavailable("could not read the scratch branch after the probe")
	}
	if history == base {
		return antigravityProbeUnavailable("the probe turn did not create one commit on the scratch branch")
	}
	commit, parent, found := strings.Cut(history, "\n")
	if !found || parent != base {
		return errors.New("the scratch branch did not contain exactly one probe commit")
	}
	tree, err := antigravityProbeGit(work, "ls-tree", "-r", "--name-only", commit, "--", "fleet-probe.txt", "output/status")
	if err != nil {
		return antigravityProbeUnavailable("could not inspect the files in the probe commit")
	}
	paths := strings.Split(tree, "\n")
	if !slices.Contains(paths, "fleet-probe.txt") {
		return errors.New("the probe commit did not contain the expected file")
	}
	if !slices.Contains(paths, "output/status") {
		return errors.New("the probe commit did not contain Git status evidence")
	}
	written, err := antigravityProbeGit(work, "show", commit+":fleet-probe.txt")
	if err != nil {
		return antigravityProbeUnavailable("could not read the file in the probe commit")
	}
	if written != "fleet-probe\n" {
		return errors.New("the probe commit did not contain the expected file")
	}
	status, err := antigravityProbeGit(work, "show", commit+":output/status")
	if err != nil {
		return antigravityProbeUnavailable("could not read the Git status evidence in the probe commit")
	}
	if !slices.Contains(strings.Split(status, "\n"), "?? fleet-probe.txt") {
		return errors.New("the probe commit did not contain Git status evidence")
	}
	return nil
}

func antigravityProbeGit(dir string, args ...string) (string, error) {
	out, err := boundedOutput(hardenedGit(append([]string{"-C", dir}, args...)...), probeWait)
	if err != nil {
		return "", fmt.Errorf("probe Git check failed (%s): %w", args[0], err)
	}
	return string(out), nil
}

func antigravityProbeTurn(ctx context.Context, cmd *exec.Cmd, session *acpSession, sendPrompt func(context.Context, func() error) error) error {
	_, err := rpcConversation(ctx, cmd, []M{session.Initialize()}, func(frame M) ([]M, bool, error) {
		next, event, done, err := session.Receive(frame)
		if err != nil {
			var quota antigravityQuotaError
			if errors.As(err, &quota) {
				return nil, false, err
			}
			if event["type"] == "limit_reading" {
				return nil, false, antigravityProbeUnavailable("the provider rejected the probe turn for quota or rate limits")
			}
			response := typed[rpcFrame](frame)
			if response.Error.Set {
				if code, parseErr := strconv.Atoi(response.errorCode()); parseErr == nil {
					return nil, false, antigravityProbeUnavailable(fmt.Sprintf("ACP sandbox probe request failed (code %d)", code))
				}
			}
			return nil, false, antigravityProbeUnavailable("ACP sandbox probe request failed")
		}
		if status, update := antigravityToolResult(event); status == "failed" || status == "completed" {
			if denial := antigravityProbeCommandDenial([]any{update.RawOutput, update.Content.V}, session.root); denial != "" {
				return nil, false, antigravityProbeDenial(denial + antigravityProbeDenialSummary([]any{update.RawOutput, update.Content.V}, session.root))
			}
			if status == "failed" {
				return nil, false, antigravityProbeUnavailable(antigravityToolFailure)
			}
		}
		if done && event["type"] != "turn.completed" {
			return nil, false, antigravityProbeUnavailable("Antigravity did not complete the sandbox probe turn")
		}
		return next, done, nil
	}, sendPrompt)
	switch err.(type) {
	case nil, antigravityProbeUnavailable, antigravityProbeDenial, antigravityQuotaError:
		return err
	}
	if isAntigravityProbeTimeout(err) {
		return err
	}
	// Transport errors can include local paths. Report only fixed diagnostics.
	if contract.ValidAccountAuthCause(err.Error()) {
		return antigravityProbeUnavailable(err.Error())
	}
	return antigravityProbeUnavailable("could not complete the ACP exchange for the sandbox probe")
}

// Failed tool output may contain arbitrary text. The host Problem keeps the known diagnostic or a fixed failure
// reason; a confirmed denial adds only a fixed allowlist summary (antigravityProbeDenialSummary), never output text.
func antigravityFailureLine(detail string) string {
	for _, line := range []string{gitfileFailure, "Read-only file system", "Permission denied", "Operation not permitted"} {
		if strings.Contains(strings.ToLower(detail), strings.ToLower(line)) {
			return line
		}
	}
	return antigravityToolFailure
}

func antigravityProbeCommandDenial(output any, work string) string {
	switch value := output.(type) {
	case string:
		for _, line := range strings.Split(value, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), gitfileFailure) {
				return gitfileFailure
			}
			if strings.HasPrefix(strings.TrimSpace(line), "error: "+gitObjectWriteFailure) {
				return gitObjectWriteFailure
			}
			diagnostic := antigravityFailureLine(line)
			if diagnostic == antigravityToolFailure || diagnostic == gitfileFailure {
				continue
			}
			lower, suffix := strings.ToLower(strings.TrimSpace(line)), strings.ToLower(diagnostic)
			if (strings.HasSuffix(lower, ": "+suffix) || strings.Contains(lower, ": "+suffix+": ")) &&
				(antigravityProvisionedFailure(line, work) || strings.Contains(line, "fleet-probe.txt")) {
				source, _, _ := strings.Cut(lower, ":")
				shell := filepath.Base(source)
				switch shell {
				case "sh", "bash", "dash", "zsh":
					if source == shell || (strings.HasPrefix(source, "/") && !strings.ContainsAny(source, " \t\r")) {
						return diagnostic
					}
				}
				if strings.HasPrefix(lower, "fatal: unable to create '") && strings.HasSuffix(lower, ".lock': "+suffix) {
					return diagnostic
				}
				scratchRef := "refs/heads/" + antigravityProbeBranch
				refLock := strings.HasPrefix(lower, "fatal: cannot lock ref 'head': unable to create '") ||
					strings.HasPrefix(lower, "fatal: cannot lock ref '"+scratchRef+"': unable to create '")
				if refLock && strings.HasSuffix(lower, "/"+scratchRef+".lock': "+suffix) {
					return diagnostic
				}
			}
		}
	case []any:
		for _, item := range value {
			if denial := antigravityProbeCommandDenial(item, work); denial != "" {
				return denial
			}
		}
	case map[string]any:
		for _, field := range []string{"stderr", "output", "content", "text"} {
			if denial := antigravityProbeCommandDenial(value[field], work); denial != "" {
				return denial
			}
		}
	}
	return ""
}

var (
	antigravityProbeQuoted = regexp.MustCompile(`'([^']*)'|"([^"]*)"`)
	// Programs the summary may name. Anything else is left out.
	antigravityProbeTools = []string{"bash", "sh", "git", "node", "python", "touch", "mkdir", "cp", "mv", "pwsh", "cmd"}
	// The closed list of file names the summary may echo: the probe's own files (antigravityProbeCommand writes
	// fleet-probe.txt and output/status; the scratch branch lock is antigravity-probe.lock) and Git's own fixed names.
	antigravityProbeFileNames = []string{
		"fleet-probe.txt", "status", "antigravity-probe.lock",
		".git", "index", "index.lock", "HEAD", "HEAD.lock", "ORIG_HEAD", "FETCH_HEAD", "MERGE_HEAD", "COMMIT_EDITMSG",
		"config", "config.lock", "packed-refs", "packed-refs.lock", "objects", "refs", "heads", "logs", "shallow", "shallow.lock",
	}
)

// antigravityProbeText flattens tool output to its raw strings, one per line, so quotes and backslashes are not JSON-escaped.
func antigravityProbeText(v any) string {
	switch value := v.(type) {
	case string:
		return value
	case []any:
		lines := make([]string, 0, len(value))
		for _, item := range value {
			lines = append(lines, antigravityProbeText(item))
		}
		return strings.Join(lines, "\n")
	case map[string]any:
		var lines []string
		for _, field := range []string{"stderr", "output", "content", "text"} {
			if text := antigravityProbeText(value[field]); text != "" {
				lines = append(lines, text)
			}
		}
		return strings.Join(lines, "\n")
	}
	return ""
}

// antigravityProbeDenialKind classifies one raw output line, or returns "" when it carries no denial.
func antigravityProbeDenialKind(line string) string {
	if strings.Contains(line, gitObjectWriteFailure) {
		return "git object write denied"
	}
	switch antigravityFailureLine(line) {
	case gitfileFailure:
		return "gitfile invalid"
	case "Read-only file system":
		return "sandbox write denied (read-only file system)"
	case "Permission denied":
		return "sandbox write denied (permission denied)"
	case "Operation not permitted":
		return "sandbox write denied (operation not permitted)"
	}
	return ""
}

// antigravityProbeTool names the program that reported the line, only when it is on the known list.
func antigravityProbeTool(line string) string {
	source, _, found := strings.Cut(strings.TrimSpace(line), ":")
	if !found {
		return ""
	}
	parts := strings.FieldsFunc(source, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 {
		return ""
	}
	name := strings.TrimSuffix(strings.ToLower(parts[len(parts)-1]), ".exe")
	if name == "fatal" || name == "error" {
		name = "git"
	}
	if slices.Contains(antigravityProbeTools, name) {
		return name
	}
	return ""
}

// antigravityProbeFile names the denied target's final component only when it is on the closed list, else [file].
func antigravityProbeFile(line string) string {
	var target string
	if quoted := antigravityProbeQuoted.FindAllStringSubmatch(line, -1); len(quoted) > 0 {
		last := quoted[len(quoted)-1]
		target = last[1] + last[2]
	} else if fields := strings.Split(strings.TrimSpace(line), ": "); len(fields) >= 3 {
		target = fields[len(fields)-2]
	} else {
		return ""
	}
	parts := strings.FieldsFunc(target, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) > 0 && slices.Contains(antigravityProbeFileNames, parts[len(parts)-1]) {
		return parts[len(parts)-1]
	}
	return "[file]"
}

// antigravityProbeDenialSummary turns the denied command's raw output into a fixed allowlist summary for the host's
// probe Detail (T-FLT-1068): the denial kind, the program name from a known list and the target file name from a
// closed list, all taken from the line the classifier confirmed, and the count of denial lines. No other output text
// is kept.
func antigravityProbeDenialSummary(output any, work string) string {
	var confirmed, first string
	count := 0
	for _, line := range strings.Split(antigravityProbeText(output), "\n") {
		if antigravityProbeDenialKind(line) == "" {
			continue
		}
		count++
		if first == "" {
			first = line
		}
		if confirmed == "" && antigravityProbeCommandDenial(line, work) != "" {
			confirmed = line
		}
	}
	if count == 0 {
		return ""
	}
	if confirmed == "" {
		confirmed = first
	}
	kind, tool, file := antigravityProbeDenialKind(confirmed), antigravityProbeTool(confirmed), antigravityProbeFile(confirmed)
	summary := "\nDenial: " + kind
	if parts := slices.DeleteFunc([]string{tool, file}, func(s string) bool { return s == "" }); len(parts) > 0 {
		summary += ": " + strings.Join(parts, ", ")
	}
	unit := "lines"
	if count == 1 {
		unit = "line"
	}
	return fmt.Sprintf("%s (%d %s)", summary, count, unit)
}

func antigravityToolResult(event M) (status string, update acpUpdate) {
	ev := typed[harnessEvent](event)
	if kind, _ := valStr(ev.Type); kind != "acp.update" {
		return "", acpUpdate{}
	}
	u := typed[acpUpdate](ev.Update)
	if u.SessionUpdate != "tool_call" && u.SessionUpdate != "tool_call_update" {
		return "", acpUpdate{}
	}
	status, _ = u.Status.(string)
	return status, u
}

func antigravityProvisionedFailure(detail, work string) bool {
	if strings.Contains(detail, gitfileFailure) {
		return true // Git resolves the linked worktree's provisioned .git file.
	}
	detail = strings.ToLower(detail)
	if antigravityFailureLine(detail) == antigravityToolFailure {
		return false
	}
	for _, path := range []string{filepath.Join(work, ".git"), filepath.Join(work, "output"), "output/", ".git/"} {
		if strings.Contains(detail, strings.ToLower(path)) {
			return true
		}
	}
	return false
}

func (e *executor) observeAntigravityOpeningTool(command contract.Command, event M) bool {
	status, update := antigravityToolResult(event)
	if status != "completed" && status != "failed" {
		return false
	}
	session, err := workOf(command)
	if err != nil {
		return false
	}
	work := filepath.Join(e.commandDir(session, workspaceKey(command)), "worktree")
	detail := enc([]any{update.Title.V, update.RawOutput, update.Content.V})
	if !isFile(filepath.Join(work, ".git")) || !antigravityProvisionedFailure(detail, work) {
		return false
	}
	// A shell command can fail even when ACP marks the tool call completed.
	files, err := os.ReadDir(filepath.Join(work, "output"))
	if err != nil || len(files) != 0 {
		return false
	}
	e.antigravityWrite.invalidate()
	return true
}
