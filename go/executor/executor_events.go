package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"fleet/contract"
	"fleet/projectpublisher"
)

// cmdID returns a command identity field: non-empty ASCII alphanumerics, '_' and '-'.
func cmdID(v any, k string) (string, error) {
	s, ok := jAt(v, k).(string)
	if !ok || s == "" {
		return "", errMissingIdentity
	}
	return checkedField(k, s)
}

// errMissingIdentity: the command names no such identity (absent or empty).
var errMissingIdentity = errors.New("missing identity")

// workID: the identity a command's directory, launch row and native id are kept under: its sessionId, or its
// executionId for a host job that runs in no session (fleet-conversations.md, migration step 2).
func workID(c M) (string, error) {
	s, err := cmdID(c, "sessionId")
	if errors.Is(err, errMissingIdentity) {
		return cmdID(c, "executionId")
	}
	return s, err
}

// workOf is workID of a typed command.
func workOf(c contract.Command) (string, error) {
	s, err := idOf(c, "sessionId")
	if errors.Is(err, errMissingIdentity) {
		return idOf(c, "executionId")
	}
	return s, err
}

// idOf returns a command's identity field (id, executionId or sessionId) as cmdID checks it; a command that does not fit
// its kind's type is read from its JSON.
func idOf(c contract.Command, k string) (string, error) {
	if c.Value() != nil {
		var s *string
		switch k {
		case "id":
			s = new(c.Id())
		case "executionId":
			s = new(c.ExecutionId())
		case "sessionId":
			s = c.SessionId()
		}
		if s != nil && *s != "" {
			return checkedField(k, *s)
		}
	}
	raw := c.Raw
	if raw == nil {
		raw, _ = json.Marshal(c)
	}
	s, ok := valStr(typedRaw[map[string]jsonValue](raw)[k])
	if !ok || s == "" {
		return "", errMissingIdentity
	}
	return checkedField(k, s)
}

// checkedField checks a command's identity field k. The executionId of a start that failed on this host and moved to
// another one is the coordinator's attempt, "<execution>:attempt:<id>" (hostfault.go): its teardown names it.
func checkedField(k, s string) (string, error) {
	if execution, attempt, ok := strings.Cut(s, ":attempt:"); ok && k == "executionId" {
		if _, err := checkedID(execution); err != nil {
			return "", err
		}
		if _, err := checkedID(attempt); err != nil {
			return "", err
		}
		return s, nil
	}
	return checkedID(s)
}

// errInvalidIdentity: the command carries an identity that this executor does not accept.
var errInvalidIdentity = errors.New("invalid identity")

func checkedID(s string) (string, error) {
	if s == "" || !onlyBytes(s, func(b byte) bool { return alnum(b) || b == '_' || b == '-' }) {
		return "", errInvalidIdentity
	}
	return s, nil
}

// typedCommand: a decoded command as its contract type (commandOf of its journal body).
func typedCommand(c M) contract.Command { return commandOf(enc(c)) }

// commandOf: a journal body as its contract type; one that does not fit its kind's type keeps only Raw (no member set),
// so its identities are still read from the JSON.
func commandOf(body string) contract.Command {
	var cmd contract.Command
	if json.Unmarshal([]byte(body), &cmd) != nil {
		return contract.Command{Raw: json.RawMessage(body)}
	}
	return cmd
}

// commandKind: the kind of a command's JSON, "" when it names none.
func commandKind(body string) contract.CommandKind {
	var k struct {
		Kind contract.CommandKind `json:"kind"`
	}
	json.Unmarshal([]byte(body), &k)
	return k.Kind
}

// payloadOf decodes a command payload into its per-kind contract type (an absent or null payload is the zero value).
func payloadOf[T any](c contract.Command) (T, error) {
	var v T
	raw := c.Raw
	if raw == nil {
		raw, _ = json.Marshal(c)
	}
	var x struct {
		Payload json.RawMessage `json:"payload"`
	}
	json.Unmarshal(raw, &x)
	if len(x.Payload) > 0 && string(x.Payload) != "null" {
		err := json.Unmarshal(x.Payload, &v)
		return v, err
	}
	return v, nil
}

// str0 is the value of an optional string field, "" when absent.
func str0(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func okStatus(ok bool) string {
	if ok {
		return "completed"
	}
	return "failed"
}

// startPayload reads the already-decoded start/input payload from c when available, falling back to payloadOf for
// raw commands without typed sub-payloads.
func startPayload(c contract.Command) (contract.StartPayload, error) {
	switch {
	case c.Start != nil:
		if c.Start.Payload != nil {
			return *c.Start.Payload, nil
		}
		return contract.StartPayload{}, nil
	case c.Input != nil:
		if c.Input.Payload != nil {
			return *c.Input.Payload, nil
		}
		return contract.StartPayload{}, nil
	}
	return payloadOf[contract.StartPayload](c)
}

// harnessName: payload harness, else agentConfig.harness; a non-string agentConfig harness is "invalid"; default codex.
// The decoded payload cannot tell a null harness from none: callers with the command check harnessNull.
func harnessName(p contract.StartPayload) string {
	if p.Harness != nil {
		return *p.Harness
	}
	raw, ok := p.AgentConfig["harness"]
	if !ok {
		return "codex"
	}
	if s := typedRaw[*string](raw); s != nil {
		return *s
	}
	return "invalid"
}

// harnessNull: the command's payload names "harness": null, which names no harness ("invalid": the start fails as an
// unknown harness, never falls back to codex).
func harnessNull(c contract.Command) bool {
	raw := c.Raw
	if raw == nil {
		return false // built here, not received: a nil harness was omitted
	}
	var x struct {
		Payload struct {
			Harness json.RawMessage `json:"harness"`
		} `json:"payload"`
	}
	return json.Unmarshal(raw, &x) == nil && string(x.Payload.Harness) == "null"
}

// commandHarness: the harness of a start or input command; other kinds name none, so codex.
func commandHarness(c contract.Command) string {
	if harnessNull(c) {
		return "invalid"
	}
	switch {
	case c.Start != nil && c.Start.Payload != nil:
		return harnessName(*c.Start.Payload)
	case c.Input != nil && c.Input.Payload != nil:
		return harnessName(*c.Input.Payload)
	}
	return harnessName(contract.StartPayload{})
}

// workspaceKey: the command payload's workspaceKey ("" when absent or not a string).
func workspaceKey(c contract.Command) string {
	raw := c.Raw
	if raw == nil {
		raw, _ = json.Marshal(c)
	}
	return typedRaw[struct {
		Payload struct {
			WorkspaceKey string `json:"workspaceKey"`
		} `json:"payload"`
	}](raw).Payload.WorkspaceKey
}

// safeNativeID: native ids reach argv; ASCII alphanumerics and '-', at most 64, never a leading '-'.
func safeNativeID(n string) bool {
	return n != "" && len(n) <= 64 && n[0] != '-' && onlyBytes(n, func(b byte) bool { return alnum(b) || b == '-' })
}

// hostSecret reads the host secret file: not a symlink, no group or other access, at least 32 characters.
func hostSecret(path string) (string, error) {
	m, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if m.Mode()&os.ModeSymlink != 0 || m.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s: host secret file must be a private file (0600)", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(b))
	if len(s) < 32 {
		return "", errors.New("host secret too short")
	}
	return s, nil
}

// platform for the coordinator: a WSL host whose Claude placement is windows-wsl counts as win32.
func platform() string {
	if p, err := claudePlacementHere(); err == nil && p == "windows-wsl" {
		return "win32"
	}
	return runtime.GOOS
}

func capabilities(browserReady bool, versions []contract.HarnessVersion) []string {
	_, claudePlacementErr := claudePlacementHere()
	c := reviewHarnessCapabilities(versions, claudePlacementErr == nil)
	c = append(c, contract.ReviewHarnessCapabilitiesV1)
	for _, x := range contract.CapabilityValues {
		switch x {
		case contract.CapabilityCodex:
			continue
		case contract.CapabilityCodexHomeProvisionV1:
			if !accountHomeRegistryUsable(os.Getenv("FLEET_NATIVE_ACCOUNTS")) {
				continue
			}
		}
		c = append(c, string(x))
	}
	if v := ffmpegVersion(); v != "" {
		c = append(c, contract.FfmpegCapability(v))
	}
	for _, tool := range []string{"node", "pnpm", "podman"} {
		if _, err := exec.LookPath(tool); err == nil {
			c = append(c, contract.ToolCapability(tool))
		}
	}
	if platform() == string(contract.PlatformLinux) && hasPostgreSQLFixtureTools() {
		c = append(c, contract.ToolCapability(contract.PostgreSQLFixtureTool))
	}
	fleetRepo := contract.RepoRef{Provider: "github", Host: projectpublisher.Host, Slug: projectpublisher.Repo}
	if forgeRepoGrantedRef(fleetRepo) {
		if os.Getenv("FLEET_HOST_ID") == projectpublisher.Executor {
			if forgeLoginVerified(projectpublisher.Mode, projectpublisher.Host) {
				c = append(c, projectpublisher.Capability, projectpublisher.SourceCapability, projectpublisher.PackReuseCapability, projectpublisher.DraftPackReuseCapability, projectpublisher.CIRerunCapability, projectpublisher.PackChainCapability)
			}
		} else if _, err := exec.LookPath("git"); err == nil {
			c = append(c, projectpublisher.SourceCapability)
		}
	}
	if store := os.Getenv("FLEET_FORGE_CONFIG_DIR"); filepath.IsAbs(store) {
		hasGH := isFile(filepath.Join(store, "hosts.yml"))
		glabHosts := glabConfiguredHosts(store)
		hasGL := resolveGlabStore(store) != ""
		hasGH = hasGH && forgeLoginVerified("github", "github.com")
		verified := []string{}
		for _, h := range glabHosts {
			if forgeLoginVerified("gitlab", h) {
				verified = append(verified, h)
			}
		}
		for _, raw := range strings.Split(os.Getenv("FLEET_FORGE_REPOSITORIES"), ",") {
			h, slug, ok := contract.ParseForgeRepoEntry(raw)
			if !ok {
				continue
			}
			if h == "" {
				if hasGH {
					c = append(c, contract.ForgeCapability(slug), contract.PublishingHostCapability("github", "github.com", slug))
				}
				if hasGL {
					for _, gh := range verified {
						c = append(c, contract.PublishingHostCapability("gitlab", gh, slug))
					}
					anyGL := len(verified) > 0
					if len(glabHosts) == 0 && forgeLoginVerified("gitlab", "gitlab.com") {
						c = append(c, contract.PublishingHostCapability("gitlab", "gitlab.com", slug))
						anyGL = true
					}
					if anyGL {
						c = append(c, contract.ForgeCapability(slug))
					}
				}
				continue
			}
			if h == "github.com" {
				if hasGH {
					c = append(c, contract.ForgeCapability(slug), contract.PublishingHostCapability("github", "github.com", slug))
				}
				continue
			}
			if hasGL && forgeLoginVerified("gitlab", h) {
				c = append(c, contract.PublishingHostCapability("gitlab", h, slug), contract.ForgeCapability(h+"/"+slug))
			}
		}
	}
	if browserReady {
		c = append(c, contract.ToolCapability("browser"))
	}
	return c
}

// A managed pin can launch only from its release path. A host running without CLI pins can still launch a
// managed-subscription review using an executable from its local account registry.
func reviewHarnessCapabilities(versions []contract.HarnessVersion, claudeAllowed bool) []string {
	var caps []string
	var legacy map[string]registryEntry
	for _, harness := range []string{"codex", "claude"} {
		if harness == "claude" && !claudeAllowed {
			continue
		}
		i := slices.IndexFunc(versions, func(v contract.HarnessVersion) bool { return v.Harness == harness && v.Expected != "" })
		if i >= 0 {
			if v := versions[i]; v.Observed != nil && *v.Observed == v.Expected {
				caps = append(caps, harness)
			}
			continue
		}
		if releaseHarnesses().err != nil {
			continue
		}
		if legacy == nil {
			legacy, _ = readRegistry()
		}
		for _, entry := range legacy {
			if entry.Harness == harness && filepath.IsAbs(entry.Executable) {
				if _, err := exec.LookPath(entry.Executable); err == nil {
					caps = append(caps, harness)
					break
				}
			}
		}
	}
	return caps
}

func (e *executor) stores() ([]contract.StoreReport, json.RawMessage) {
	if e.storeCfg == nil {
		return []contract.StoreReport{}, nil
	}
	e.storeMu.Lock()
	defer e.storeMu.Unlock()
	if e.storeAt.IsZero() || time.Since(e.storeAt) >= 15*time.Second {
		e.storeAt = time.Now()
		reports, trace := storeReport(e.storeCfg)
		e.storeLast, e.storeProbeTrace = reports, json.RawMessage(enc(trace))
	}
	return e.storeLast, e.storeProbeTrace
}

// sessionDir: existing sessions keep their directory; new ones go under FLEET_SESSIONS_ROOT.
func (e *executor) sessionDir(session string) string {
	legacy := filepath.Join(e.root, "sessions", session)
	if exists(legacy) {
		return legacy
	}
	return filepath.Join(e.sessions, session)
}

func workspaceSession(session, key string) string {
	return contract.WorkspaceSession(session, key)
}

// commandDir keeps transitioned workspaces isolated; legacy commands retain their original directory.
func (e *executor) commandDir(session, key string) string {
	dir := e.sessionDir(session)
	if key != "" {
		dir = filepath.Join(dir, "workspaces", contract.WorkspaceDirectory(key))
	}
	return dir
}

// insideDirs: dir is a real directory under the executor or session root.
func (e *executor) insideDirs(dir string) bool {
	m, err := os.Lstat(dir)
	if err != nil || m.Mode()&os.ModeSymlink != 0 || !m.IsDir() {
		return false
	}
	d, err := canon(dir)
	if err != nil {
		return false
	}
	for _, r := range []string{e.root, e.sessions} {
		if c, err := canon(r); err == nil && under(d, c) {
			return true
		}
	}
	return false
}

func (e *executor) forbidden() []string { return []string{e.root, e.sessions} }

func (e *executor) receipt(c contract.Command, status string, native string) error {
	return e.receiptWithSpawn(c, status, native, nil)
}

func (e *executor) receiptWithSpawn(c contract.Command, status string, native string, spawn *contract.NativeSpawnEvidence) error {
	return e.queueReceipt(c, status, native, spawn, nil, "")
}

func (e *executor) queueReceipt(c contract.Command, status, native string, spawn *contract.NativeSpawnEvidence, closed *contract.HostEvent, reason string) error {
	declared := e.declared
	e.declared = nil
	cid, err := idOf(c, "id")
	if err != nil {
		return err
	}
	ex, err := idOf(c, "executionId")
	if err != nil {
		return err
	}
	if declared == nil {
		declared = []string{}
	}
	r := contract.Receipt{HostId: e.host, CommandId: cid, ExecutionId: ex, Status: contract.ReceiptStatus(status), Artifacts: declared, NativeSpawn: spawn, ProcessClosed: closed}
	if reason != "" {
		r.Error = &reason
	}
	if native != "" {
		r.NativeSessionId = &native
	}
	return queueTo(e.ex, contract.RouteReceipts, r)
}

// event queues one Fleet-originated execution event; nativeEvent one harness record under its own open type.
func (e *executor) event(c contract.Command, seq uint64, kind contract.FleetEventType, data any) error {
	return e.nativeEvent(c, seq, string(kind), data)
}

func (e *executor) nativeEvent(c contract.Command, seq uint64, kind string, data any) error {
	return e.nativeEventAt(c, seq, kind, data, 0)
}

func (e *executor) nativeEventAt(c contract.Command, seq uint64, kind string, data any, observedAt int64) error {
	cid, err := idOf(c, "id")
	if err != nil {
		return err
	}
	ex, err := idOf(c, "executionId")
	if err != nil {
		return err
	}
	event := newHostEvent(cid, seq, kind, data)
	if observedAt > 0 {
		event.Timestamp = observedAt
	}
	ev := contract.HostEvents{HostId: e.host, ExecutionId: ex, Events: []contract.HostEvent{event}}
	return queueTo(e.ex, contract.RouteEvents, ev)
}

func newHostEvent(command string, seq uint64, kind string, data any) contract.HostEvent {
	return contract.HostEvent{Id: fmt.Sprintf("%s-%d", command, seq), Seq: int64(seq), Type: kind,
		Timestamp: nowMs(), Data: json.RawMessage(enc(data))}
}

// finishClosed ends a run with its worker's exit. The journal keeps whether that end was confirmed: only then is a later
// stop of the run answered stopped (endedStopStatus).
func (e *executor) finishClosed(c contract.Command, status, native string, ex *workerExit, data contract.ProcessClosed) error {
	data.ReceiptJournalPosition = new(int64)
	closed := newHostEvent(c.Id(), ex.Seq, string(contract.FleetEventTypeProcessClosed), data)
	return e.inTx(func() error {
		if err := e.finishReceipt(c, status, native, nil, &closed, ex.failureReason()); err != nil {
			return err
		}
		_, err := e.ex.Exec("UPDATE commands SET finish_clean=? WHERE id=?", !scriptExitUnconfirmed(ex), c.Id())
		return err
	})
}

func (e *executor) finish(c contract.Command, status, native string) error {
	return e.finishWithSpawn(c, status, native, nil)
}

func (e *executor) finishWithSpawn(c contract.Command, status, native string, spawn *contract.NativeSpawnEvidence) error {
	return e.finishReceipt(c, status, native, spawn, nil, "")
}

func (e *executor) finishReceipt(c contract.Command, status, native string, spawn *contract.NativeSpawnEvidence, closed *contract.HostEvent, reason string) error {
	execution, _ := idOf(c, "executionId")
	return e.inTx(func() error {
		cid, err := idOf(c, "id")
		if err != nil {
			return err
		}
		// This write comes before the read below: a transaction that starts with a read cannot write once another
		// journal handle has written.
		if _, err = e.ex.Exec("UPDATE launches SET mcp_fenced=1 WHERE execution=? AND command=?", execution, cid); err != nil {
			return err
		}
		if closed != nil { // the run ended: before its receipt, the outbox tells which required files are missing
			if err := reportRefusedFiles(e.ex, e.host, execution); err != nil {
				return err
			}
		}
		if err := e.queueReceipt(c, status, native, spawn, closed, reason); err != nil {
			return err
		}
		_, err = e.ex.Exec("UPDATE commands SET terminal=1 WHERE id=?", cid)
		return err
	})
}

// stderrTail: the end of a run's stderr file (a script's output/script.stderr) when it exited non-zero; nil otherwise. Harness stderr carries no
// credentials (they reach the harness through its own login files, never argv or stderr echo).
func stderrTail(dir, execution string, code *int64) *string {
	if code == nil || *code == 0 {
		return nil
	}
	read := func(parts ...string) []byte {
		f, err := openInside(dir, parts)
		if err != nil {
			return nil
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() {
			return nil
		}
		b := make([]byte, min(4000, st.Size()))
		n, _ := f.ReadAt(b, st.Size()-int64(len(b)))
		return b[:n]
	}
	b := read(execution + ".stderr")
	if len(b) == 0 {
		// A pipeline script writes stderr into its step output.
		b = read("output", "script.stderr")
	}
	if len(b) == 0 {
		return nil
	}
	t := tail(b)
	return &t
}

func buildExecutionResourceSummary(l *live) *contract.ExecutionResourceSummary {
	out := &contract.ExecutionResourceSummary{}
	if l.metrics != nil {
		l.metrics.applyTo(commandHarness(l.command), out)
	} else if !l.started.IsZero() {
		active := max(int64(0), time.Since(l.started).Milliseconds())
		out.ActiveMs = &active
	}
	missingReason := func() *contract.ExecutionResourceMissingReason {
		r := contract.ExecutionResourceMissingReasonNoSample
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			r = contract.ExecutionResourceMissingReasonOsUnsupported
		} else if l.stopped || l.timedOut {
			r = contract.ExecutionResourceMissingReasonInterrupted
		}
		return &r
	}
	if len(l.cpu) > 0 {
		var cpuSec float64
		for _, sec := range l.cpu {
			cpuSec += sec
		}
		cpuMs := int64(math.Round(cpuSec * 1000))
		out.CpuMs = &cpuMs
	} else {
		out.CpuMissingReason = missingReason()
	}
	if l.peakRSS > 0 {
		peak := int64(l.peakRSS)
		out.PeakMemoryBytes = &peak
	} else {
		out.MemoryMissingReason = missingReason()
	}
	return out
}

// artifacts collects the output folder dir/parts...: the folder and every entry below it are opened relative to their
// parent descriptor with O_NOFOLLOW, so no link at any level (including one swapped in after listing) leads outside.
// Each regular file with one link is copied into the spool, so later edits and worktree cleanup cannot change what is
// uploaded, and queued with its relative path as name. Links and hard-linked files are skipped, the same policy as
// artifact_save. A missing folder collects nothing.
func (e *executor) artifacts(dir string, parts []string, execution string, declared *[]string) error {
	return e.collectArtifacts(dir, parts, execution, declared, nil)
}

// A non-nil scriptOutputs contains the personal script outputs already
// journaled by an earlier completion attempt.
func (e *executor) collectArtifacts(dir string, parts []string, execution string, declared *[]string, scriptOutputs map[string]bool) error {
	root, err := openInside(dir, parts)
	if err != nil {
		if _, serr := os.Lstat(filepath.Join(append([]string{dir}, parts...)...)); os.IsNotExist(serr) {
			return nil
		}
		return errors.New("artifact folder is a link or unreadable")
	}
	return e.collect(root, "", execution, declared, scriptOutputs)
}

func (e *executor) collect(d *os.File, rel, execution string, declared *[]string, scriptOutputs map[string]bool) error {
	defer d.Close()
	if st, err := d.Stat(); err != nil || !st.IsDir() {
		return errors.New("artifact folder is not a directory")
	}
	entries, err := d.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, en := range entries {
		name := en.Name()
		if rel != "" {
			name = rel + "/" + en.Name()
		}
		fd, err := unix.Openat(int(d.Fd()), en.Name(), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ELOOP) {
			continue // a link
		}
		if err != nil {
			return err
		}
		f := os.NewFile(uintptr(fd), name)
		st, err := f.Stat()
		switch {
		case err != nil:
			f.Close()
			return err
		case st.IsDir():
			if err := e.collect(f, name, execution, declared, scriptOutputs); err != nil {
				return err
			}
			continue
		case !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1:
			f.Close()
			continue
		}
		if scriptOutputs[name] {
			f.Close()
			continue
		}
		var id string
		if scriptOutputs == nil {
			id = newUUID()
		} else {
			// Reuse the spool path if the poller stopped after copying but
			// before it journaled this file's transfer.
			sum := sha256.Sum256([]byte(execution + "\x00" + name))
			id = fmt.Sprintf("script-%x", sum[:16])
		}
		spool := filepath.Join(e.root, "spool", id)
		var out *os.File
		if scriptOutputs != nil {
			// The journal has no transfer for this name. Remove an abandoned
			// spool entry by name and create exclusively, without following links.
			if err = os.Remove(spool); err == nil || os.IsNotExist(err) {
				out, err = os.OpenFile(spool, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			}
		} else {
			out, err = os.Create(spool)
		}
		if err == nil {
			_, err = io.Copy(out, f)
			if scriptOutputs != nil {
				if err == nil {
					err = syncScriptOutput(out)
				}
				err = errors.Join(err, out.Close())
				if err != nil {
					_ = os.Remove(spool)
				}
			} else {
				out.Close()
			}
		}
		f.Close()
		if err != nil {
			return err
		}
		job := M{"path": spool, "spool": true, "previews": true, "name": name, "mediaType": mediaType(name), "executionId": execution, "required": false}
		if scriptOutputs != nil {
			job["scriptOutput"] = true
		}
		if err := enqueue(e.db, id, "upload", job); err != nil {
			if scriptOutputs != nil {
				var present int
				if lookupErr := e.db.QueryRow("SELECT 1 FROM transfers WHERE id=?", id).Scan(&present); errors.Is(lookupErr, sql.ErrNoRows) {
					_ = os.Remove(spool)
				}
				return scriptQueueError{err}
			}
			return err
		}
		*declared = append(*declared, name)
	}
	return nil
}

// mediaType from the file extension; unknown types are stored as octet-stream.
func mediaType(name string) string {
	ext := strings.ToLower(name[strings.LastIndexByte(name, '.')+1:])
	for types, exts := range map[string][]string{
		"text/html": {"html", "htm"}, "text/css": {"css"}, "text/javascript": {"js", "mjs"}, "application/json": {"json"},
		"text/plain": {"txt", "md", "log"}, "text/csv": {"csv"}, "application/xml": {"xml"}, "application/pdf": {"pdf"},
		"image/svg+xml": {"svg"}, "image/png": {"png"}, "image/jpeg": {"jpg", "jpeg"}, "image/webp": {"webp"}, "image/gif": {"gif"}, "image/x-icon": {"ico"},
		"video/mp4": {"mp4"}, "video/quicktime": {"mov"}, "video/webm": {"webm"}, "video/x-matroska": {"mkv"},
		"model/gltf-binary": {"glb"}, "model/gltf+json": {"gltf"}, "model/obj": {"obj"}, "model/stl": {"stl"}, "model/vnd.usdz+zip": {"usdz"},
		"font/woff2": {"woff2"}, "application/zip": {"zip"}, "application/x-ndjson": {"jsonl", "ndjson"},
	} {
		if contains(exts, ext) {
			return types
		}
	}
	return "application/octet-stream"
}

func newUUID() string {
	var b [16]byte
	if f, err := os.Open("/dev/urandom"); err == nil {
		io.ReadFull(f, b[:])
		f.Close()
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := fmt.Sprintf("%x", b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
