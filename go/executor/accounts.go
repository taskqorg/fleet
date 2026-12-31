package main

// account-inspect (contracts review N6): the coordinator's account_connect / account_discover and
// subscription_limits_refresh send it; the executor reads its own registry (FLEET_NATIVE_ACCOUNTS) and, for limits, asks
// the vendor CLI on this host. No token is read, stored or sent: the CLI holds its own login.

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fleet/cidiagnostics"
	"fleet/contract"
	"fleet/errtrack"
	"fleet/executor/supervise"
)

// registryEntry is one named host account of FLEET_NATIVE_ACCOUNTS.
type registryEntry struct {
	OwnerAccountID string `json:"ownerAccountId,omitempty"`
	ReleaseManaged bool   `json:"-"`
	Harness        string `json:"harness"`
	Home           string `json:"home"`
	NativeHome     string `json:"nativeHome"`
	Executable     string `json:"executable"`
	Readiness      string `json:"readiness"`
	// CredentialAuthority native-current: the login lives in CredentialHome (HOME for Claude), as the start path uses it.
	CredentialAuthority string `json:"credentialAuthority,omitempty"`
	CredentialHome      string `json:"credentialHome,omitempty"`
}

func readNativeRegistryFile(path string) ([]byte, error) {
	raw, err := readConfiguredRegistryFile(path)
	if err != nil {
		return nil, err
	}
	return registryWithGeneratedAccounts(path, raw)
}

func readConfiguredRegistryFile(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("FLEET_NATIVE_ACCOUNTS required")
	}
	if err := private(path); err != nil {
		return nil, err
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if owner(st) != os.Geteuid() {
		return nil, errors.New("registry must be owned by executor user")
	}
	return os.ReadFile(path)
}

func readRegistry() (map[string]registryEntry, error) {
	b, err := readNativeRegistryFile(os.Getenv("FLEET_NATIVE_ACCOUNTS"))
	if err != nil {
		return nil, err
	}
	var r map[string]registryEntry
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, errors.New("account registry unreadable")
	}
	return r, nil
}

// runnable: the same gate as the start path (commandRegistry) before anything is launched under an entry: reviewed
// ready, absolute executable, private home directories, no shared native-current login, Claude placement.
func runnable(x registryEntry) error {
	executable, managed, err := managedExecutable(x.Harness, x.Executable, "")
	if err != nil {
		return err
	}
	switch {
	case x.Readiness != "ready":
		return errors.New("named host account is unprovisioned; operator login and readiness review required")
	case !filepath.IsAbs(executable):
		return errors.New("host executable must be absolute")
	case x.CredentialAuthority != "" && (x.CredentialAuthority != "native-current" || !contract.IsACPHarness(x.Harness) && x.Harness != "claude"):
		// As commandRegistry: native-current is for ACP and Claude only; Codex reads its login from CODEX_HOME.
		return errors.New("unsupported credential authority")
	case x.CredentialAuthority == "native-current":
		// The same check as commandRegistry: an owner-controlled directory.
		st, err := os.Lstat(x.CredentialHome)
		if err != nil || !filepath.IsAbs(x.CredentialHome) || !st.IsDir() || owner(st) != os.Geteuid() || st.Mode().Perm()&0o022 != 0 {
			return errors.New("native-current credential home must be owner-controlled")
		}
	}
	if managed && !isFile(executable) {
		return errors.New("release-managed executable missing")
	}
	for _, d := range []string{x.Home, x.NativeHome} {
		if err := private(d); err != nil {
			return err
		}
		if st, err := os.Stat(d); err != nil || !st.IsDir() {
			return errors.New("homes must be directories")
		}
	}
	if x.Harness == "claude" {
		if _, err := claudePlacementHere(); err != nil {
			return errors.New("Claude is ineligible on this host: " + err.Error())
		}
	}
	return nil
}

// nativeEnv: the environment variables a harness reads its home from.
func nativeEnv(e registryEntry) contract.AccountEnvironment {
	env := contract.AccountEnvironment{HOME: &e.Home}
	switch e.Harness {
	case "codex":
		env.CODEXHOME = &e.NativeHome
	case "claude":
		env.CLAUDECONFIGDIR = &e.NativeHome
	case "antigravity":
		env.GEMINIHOME = &e.NativeHome
	}
	return env
}

// loginObserved: the harness's own credential file exists in its native home; presence only, never read.
func loginObserved(e registryEntry) *bool {
	file := map[string]string{"codex": "auth.json", "claude": ".credentials.json"}[e.Harness]
	if file == "" {
		return nil
	}
	_, err := os.Stat(filepath.Join(e.NativeHome, file))
	ok := err == nil
	return &ok
}

func (e *executor) accountInspect(c contract.Command) error {
	p, err := payloadOf[contract.AccountInspectPayload](c)
	if err != nil {
		return e.finish(c, "failed", "")
	}
	cid, _ := idOf(c, "id")
	execution, _ := idOf(c, "executionId")
	mode := str0(p.Mode)
	r := contract.AccountReceipt{HostId: e.host, CommandId: cid, ExecutionId: execution}
	if mode == contract.TightCleanupMode {
		return e.tightAccountCleanup(c, p, r)
	}
	if mode == contract.AccountProvisionLoginMode {
		return e.prepareAccountLogin(c, p, r)
	}
	reg, rerr := readRegistry()
	if mode == "limits" {
		return e.readLimits(c, p, reg, rerr)
	}
	if mode == "login" {
		return e.accountLogin(c, p, reg, rerr)
	}
	if mode == "catalogue" {
		if rerr != nil {
			if err := e.event(c, 1, contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: rerr.Error()}); err != nil {
				return err
			}
			return e.finish(c, "failed", "")
		}
		cat := contract.AccountCatalogue{AccountId: p.AccountId, Binding: p.Binding, Bindings: []contract.AccountBinding{}}
		for _, name := range sortedKeysOf(reg) {
			if x := reg[name]; x.Harness == p.Harness && filepath.IsAbs(x.Executable) {
				cat.Bindings = append(cat.Bindings, catalogueEntry(name, x))
			}
		}
		r.AccountCatalogue = &cat
	} else {
		binding := str0(p.Binding)
		x, known := reg[binding]
		o := contract.AccountObservation{AccountId: p.AccountId, Binding: binding, Platform: contract.Platform(platform()), Quota: "unknown", Readiness: "unknown"}
		switch {
		case rerr != nil:
			o.Reason = "configuration-error"
		case !known || x.Harness != p.Harness || !x.belongsTo(p.AccountId) || !filepath.IsAbs(x.Executable):
			o.Readiness, o.Reason = "unavailable", "binding-absent"
		default:
			o.Roots = &contract.AccountRoots{Home: &x.Home, NativeHome: &x.NativeHome, Executable: &x.Executable,
				CredentialAuthority: nonEmptyPtr(x.CredentialAuthority), CredentialHome: nonEmptyPtr(x.CredentialHome)}
			o = inspectAccountStatus(o, x)
		}
		r.AccountObservation = &o
	}
	if err := e.inTx(func() error { return queueTo(e.ex, contract.RouteAccountsReport, r) }); err != nil {
		return err
	}
	return e.finish(c, "completed", "")
}

func (x registryEntry) belongsTo(accountID string) bool {
	return x.OwnerAccountID == "" || x.OwnerAccountID == accountID
}

func catalogueEntry(name string, x registryEntry) contract.AccountBinding {
	return contract.AccountBinding{Name: name, Executable: x.Executable, Environment: nativeEnv(x), OwnerAccountId: nonEmptyPtr(x.OwnerAccountID)}
}

// inspectAccountStatus is also the verification step after a successful vendor login.
func inspectAccountStatus(o contract.AccountObservation, x registryEntry) contract.AccountObservation {
	o.NativeLoginObserved = loginObserved(x)
	o.Readiness, o.Reason = "unknown", "configuration-error"
	if err := runnable(x); err != nil {
		if x.Readiness != "ready" {
			o.Readiness, o.Reason = "unavailable", "binding-unprovisioned"
		}
		return o
	}
	if !contract.HasAccountAuthProbe(x.Harness) {
		o.Reason = "status-unknown"
		observeModels(&o, x)
		return o
	}
	_, err := authenticatedLimits(x)
	switch {
	case err == nil:
		o.Readiness, o.Reason = "ready", "auth-verified"
		observeModels(&o, x)
	case contract.ValidAccountAuthCause(err.Error()):
		cause := err.Error()
		o.Readiness, o.Reason, o.AuthCause = "unavailable", "auth-expired", &cause
	default:
		o.Reason = "auth-failed"
	}
	return o
}

func nonEmptyPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func sortedKeysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// readLimits (section 8 "Read without a run"): ask the vendor CLI for its current limits and report them as a
// limit_reading event with source probe. A harness with no such request answers unsupported.
func (e *executor) readLimits(c contract.Command, p contract.AccountInspectPayload, reg map[string]registryEntry, rerr error) error {
	fail := func(reason string) error {
		if err := e.event(c, 1, contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: reason}); err != nil {
			return err
		}
		return e.finish(c, "failed", "")
	}
	if rerr != nil {
		return fail(rerr.Error())
	}
	x, ok := reg[str0(p.Binding)]
	if !ok || x.Harness != p.Harness {
		return fail("binding not in this host's account registry for " + p.Harness)
	}
	if err := runnable(x); err != nil {
		return fail(err.Error())
	}
	reading, err := authenticatedLimits(x)
	if err != nil {
		return fail("limits read failed: " + err.Error())
	}
	reading["source"], reading["subscriptionId"], reading["hostId"] = string(contract.LimitSourceProbe), p.AccountId, e.host
	if err := e.event(c, 1, contract.FleetEventTypeLimitReading, reading); err != nil {
		return err
	}
	return e.finish(c, "completed", "")
}

// authenticatedLimits returns only fixed error text, never a vendor's raw diagnostic.
func authenticatedLimits(x registryEntry) (M, error) {
	executable, managed, err := managedExecutable(x.Harness, x.Executable, "")
	if err != nil {
		return nil, errors.New("vendor CLI executable unavailable")
	}
	x.Executable, x.ReleaseManaged = executable, managed
	switch x.Harness {
	case "codex":
		return codexReadLimits(x)
	case "claude":
		return claudeReadLimits(x)
	case "antigravity":
		return antigravityReadLimits(x)
	default:
		return nil, errors.New("harness has no authenticated limits request")
	}
}

// ponytail: one bounded wait for a vendor answer (60 s), so a hung CLI never holds the command loop; a background
// probe is the upgrade if reads get slow.
const probeWait = 60 * time.Second

// rpcExchange starts cmd, writes frames (one JSON line each) and returns the first stdout object accept takes.
func rpcExchange(cmd *exec.Cmd, frames []M, accept func(M) bool) (M, error) {
	return rpcConversation(context.Background(), cmd, frames, func(v M) ([]M, bool, error) {
		return nil, accept(v), nil
	}, nil)
}

func rpcConversation(parent context.Context, cmd *exec.Cmd, frames []M, receive func(M) ([]M, bool, error), sendPrompt func(context.Context, func() error) error) (_ M, err error) {
	ctx, cancel := context.WithTimeout(parent, probeWait)
	defer cancel()
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// Our own pipe, not StdoutPipe: the reaper's Wait would close that one at exit, before its last lines are read.
	out, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer out.Close()
	errOut, errW, err := os.Pipe()
	if err != nil {
		w.Close()
		return nil, err
	}
	defer errOut.Close()
	cmd.Stdout, cmd.Stderr = w, errW
	p, err := supervise.Spawn(supervise.Spec{Cmd: cmd, Deadline: probeWait, KillLeftovers: true})
	w.Close()
	errW.Close()
	if err != nil {
		return nil, err
	}
	defer func() { p.End(cmp.Or(ctx.Err(), err)); p.Wait() }() // the CLI runs in its own group
	auth := probeAuthDiagnostics(errOut)
	for _, f := range frames {
		if _, err := in.Write([]byte(enc(f) + "\n")); err != nil {
			return nil, expectProbeAuth(ctx, auth, "the CLI closed its request stream")
		}
	}
	type response struct {
		frame M
		err   error
	}
	found := make(chan response, 1)
	errtrack.Go("rpc.read", func() {
		defer close(found)
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			v, ok := decAny(sc.Text()).(M)
			if !ok {
				continue
			}
			next, done, err := receive(v)
			if err != nil {
				found <- response{v, err}
				return
			}
			for _, f := range next {
				write := func() error {
					_, err := in.Write([]byte(enc(f) + "\n"))
					return err
				}
				if sendPrompt != nil && f["method"] == "session/prompt" {
					err = sendPrompt(ctx, write)
				} else {
					err = write()
				}
				if err != nil {
					break
				}
			}
			if done || err != nil {
				found <- response{v, err}
				return
			}
		}
	})
	for {
		select {
		case v, ok := <-found:
			if ok {
				return v.frame, v.err
			}
			return nil, expectProbeAuth(ctx, auth, "the CLI ended without an answer")
		case cause, ok := <-auth:
			if ok {
				return nil, errors.New(cause)
			}
			// Stderr can close before the response. Keep waiting for stdout.
			auth = nil
		case <-ctx.Done():
			return nil, errors.New("no answer from the CLI")
		}
	}
}

// probeAuthDiagnostics drains stderr without retaining any vendor output.
func probeAuthDiagnostics(stderr io.Reader) <-chan string {
	auth := make(chan string, 1)
	errtrack.Go("account-probe.stderr", func() {
		defer close(auth)
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			if cause := contract.AccountAuthCause(sc.Text()); cause != "" {
				auth <- cause
				return
			}
		}
	})
	return auth
}

func expectProbeAuth(ctx context.Context, auth <-chan string, fallback string) error {
	if auth != nil {
		select {
		case cause := <-auth:
			if cause != "" {
				return errors.New(cause)
			}
		case <-ctx.Done():
			return errors.New("no answer from the CLI")
		}
	}
	return errors.New(fallback)
}

func decAny(s string) any { v, _ := dec(s); return v }

func probeCmd(x registryEntry, args ...string) *exec.Cmd {
	c := newCmd(x.Executable, x.Home)
	if x.ReleaseManaged && x.Harness == "claude" {
		setEnv(c, "DISABLE_AUTOUPDATER", "1")
	}
	passEnv(c, nativeEnvAllow...)
	setEnv(c, "HOME", x.Home)
	env := nativeEnv(x)
	if env.CODEXHOME != nil {
		setEnv(c, "CODEX_HOME", *env.CODEXHOME)
	}
	if env.CLAUDECONFIGDIR != nil {
		setEnv(c, "CLAUDE_CONFIG_DIR", *env.CLAUDECONFIGDIR)
	}
	if x.Harness == "claude" {
		// As the start path: the user names the login keychain; a native-current login is read from its own HOME.
		if u, err := user.Current(); err == nil && u.Username != "" {
			setEnv(c, "USER", u.Username)
			setEnv(c, "LOGNAME", u.Username)
		}
		if x.CredentialAuthority == "native-current" {
			setEnv(c, "HOME", x.CredentialHome)
		}
	}
	c.Args = append(c.Args, args...)
	return c
}

// codexReadLimits: codex app-server, initialize, then account/rateLimits/read.
func codexReadLimits(x registryEntry) (M, error) {
	// Fleet's fixed isolation (codexIsolation), as for a run: no user MCP servers, hooks, plugins or apps start for a limits read.
	r, err := rpcExchange(probeCmd(x, codexAppServerArgs()...), []M{
		{"id": 1, "method": "initialize", "params": M{"clientInfo": M{"name": "fleet", "version": "0.1.0"}}},
		{"method": "initialized"},
		{"id": 2, "method": "account/rateLimits/read"},
	}, func(v M) bool { return isID(v, 2) })
	if err != nil {
		return nil, err
	}
	if has(r, "error") {
		return nil, accountProbeError(jAt(r, "error"), "account/rateLimits/read refused")
	}
	result, _ := jAt(r, "result").(M)
	if _, ok := result["rateLimits"].(M); !ok && !has(result, "primary") && !has(result, "secondary") {
		return nil, errors.New("account/rateLimits/read answered without limits")
	}
	return codexLimitResult(r), nil
}

// claudeReadLimits: Claude Code stream-json control request get_usage; its windows carry utilization 0-100 already.
func claudeReadLimits(x registryEntry) (M, error) {
	r, err := rpcExchange(probeCmd(x, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--strict-mcp-config", "--setting-sources", ""), []M{
		{"type": "control_request", "request_id": "fleet-init", "request": M{"subtype": "initialize"}},
		{"type": "control_request", "request_id": "fleet-usage", "request": M{"subtype": "get_usage"}},
	}, func(v M) bool {
		a := claudeControlAnswer(v)
		return a.Type == "control_response" && a.Response.RequestId == "fleet-usage" ||
			v["type"] == "result" && v["is_error"] == true
	})
	if err != nil {
		return nil, err
	}
	a := claudeControlAnswer(r)
	if a.Response.Subtype != "success" {
		return nil, accountProbeError(r, "get_usage refused")
	}
	usage, ok := a.Response.Response.V.(M)
	if !ok || len(usage) == 0 {
		return nil, errors.New("get_usage answered without usage")
	}
	if has(usage, "error") {
		return nil, accountProbeError(usage["error"], "get_usage refused")
	}
	native := usage["rate_limits"]
	if _, ok := native.(M); !ok && !has(usage, "five_hour") && !has(usage, "seven_day") {
		return nil, errors.New("get_usage answered without rate limits")
	}
	return claudeUsageReading(json.RawMessage(enc(a.Response.Response.V)), native), nil
}

func accountProbeError(value any, fallback string) error {
	for _, field := range []string{"code", "status", "statusCode"} {
		v := jAt(value, field)
		if code, _ := num(v); code == 401 || v == "401" {
			return errors.New(contract.AccountAuthRejected)
		}
	}
	if cause := contract.AccountAuthCause(enc(value)); cause != "" {
		return errors.New(cause)
	}
	return errors.New(fallback)
}

// antigravityReadLimits: agy's /usage slash command in print mode (agy 1.5.10, seen live 2026-11-25). It sends no prompt,
// so it uses no quota. It runs with the run's GEMINI_HOME and, for a native-current login, its own HOME.
func antigravityReadLimits(x registryEntry) (M, error) {
	// Print mode with no terminal or stdin refuses authentication without opening an interactive browser.
	cmd := probeCmd(x, "-p", "/usage")
	setEnv(cmd, "GEMINI_HOME", x.NativeHome)
	if x.CredentialAuthority == "native-current" {
		setEnv(cmd, "HOME", x.CredentialHome)
	}
	text, err := textExchange(cmd)
	if err != nil {
		return nil, err
	}
	windows := antigravityUsageWindows(text)
	if len(windows) == 0 {
		return nil, accountProbeError(text, "agy /usage answered no limit lines")
	}
	return limitReading("antigravity", windows, text), nil
}

// antigravityUsageWindows reads agy /usage lines "<model group>\t<Weekly|Five Hour> Limit Remaining\t<n>%\t<RFC 3339
// reset>". Pct is the used share (100 minus remaining), as for the other harnesses. A reset at the Unix epoch means the
// window has not started, so it has no reset time. The model is the group's name in lower case with dashes
// ("gemini-models", "claude-and-gpt-models").
func antigravityUsageWindows(text string) []contract.LimitWindow {
	windows := []contract.LimitWindow{}
	for _, line := range strings.Split(text, "\n") {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) < 3 || !strings.HasSuffix(f[2], "%") {
			continue
		}
		period := map[string]string{"weekly limit remaining": "weekly", "five hour limit remaining": "5h"}[strings.ToLower(f[1])]
		left, err := strconv.ParseFloat(strings.TrimSuffix(f[2], "%"), 64)
		if period == "" || err != nil || math.IsNaN(left) || left < 0 || left > 100 {
			continue
		}
		used := math.Round((100-left)*100) / 100
		model := strings.ToLower(strings.Join(strings.Fields(f[0]), "-"))
		w := contract.LimitWindow{Period: period + "-" + model, Pct: &used, Model: &model}
		if len(f) > 3 {
			if at, err := time.Parse(time.RFC3339, f[3]); err == nil && at.Unix() > 0 {
				v := at.UnixMilli()
				w.ResetsAt = &v
			}
		}
		windows = append(windows, w)
	}
	return windows
}

// textExchange returns stdout once the headless CLI exits. A classified authentication refusal ends the wait early.
func textExchange(cmd *exec.Cmd) (_ string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), probeWait)
	defer cancel()
	out, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	defer out.Close()
	errOut, errW, err := os.Pipe()
	if err != nil {
		w.Close()
		return "", err
	}
	defer errOut.Close()
	cmd.Stdout, cmd.Stderr = w, errW
	p, err := supervise.Spawn(supervise.Spec{Cmd: cmd})
	w.Close()
	errW.Close()
	if err != nil {
		return "", err
	}
	defer func() { p.End(cmp.Or(ctx.Err(), err)); p.Wait() }() // the CLI runs in its own group
	read := make(chan string, 1)
	stderr := probeAuthDiagnostics(errOut)
	errtrack.Go("text.read", func() {
		b, _ := io.ReadAll(io.LimitReader(out, 1<<20))
		read <- string(b)
	})
	for {
		select {
		case text := <-read:
			if stderr != nil {
				select {
				case cause := <-stderr:
					if cause != "" {
						return "", errors.New(cause)
					}
				case <-ctx.Done():
					return "", errors.New("no answer from the CLI")
				}
			}
			select {
			case <-p.Done():
				if p.Wait() != nil {
					return "", accountProbeError(text, "the CLI exited without a successful answer")
				}
				return text, nil
			case <-ctx.Done():
				return "", errors.New("no answer from the CLI")
			}
		case cause, ok := <-stderr:
			if ok {
				return "", errors.New(cause)
			}
			stderr = nil
		case <-ctx.Done():
			return "", errors.New("no answer from the CLI")
		}
	}
}

// claudeControl: a Claude Code stream-json control response; a field of another type reads as absent.
// A response that is not an object: only the type is read.
type claudeControl struct {
	Type     string `json:"type"`
	Response struct {
		RequestId string    `json:"request_id"`
		Subtype   string    `json:"subtype"`
		Response  jsonValue `json:"response"`
	} `json:"response"`
}

func claudeControlAnswer(v M) claudeControl { return typed[claudeControl](v) }

// claudeUsageReading: a get_usage answer (Claude Code 2.1.319, seen live 2026-11-11): response.rate_limits holds
// five_hour, seven_day and seven_day_<name> as {utilization 0-100, resets_at RFC 3339} or null, and model_scoped as
// [{display_name, utilization, resets_at}] for per-model weekly limits. Other keys (extra usage, spend, breakdowns) are
// not limit windows.
func claudeUsageReading(answer json.RawMessage, native any) M {
	// The windows: rate_limits when it is an object, else the answer itself; a value that is not an object has none.
	ans := decRaw(answer)
	outer := typed[struct {
		RateLimits jsonValue `json:"rate_limits"`
	}](ans)
	usage, ok := outer.RateLimits.V.(M)
	if !ok {
		usage, _ = ans.(M)
	}
	type window struct {
		Utilization jsonValue `json:"utilization"`
		ResetsAt    jsonValue `json:"resets_at"`
		DisplayName string    `json:"display_name"`
	}
	windows := []contract.LimitWindow{}
	add := func(period string, w window, model *string) {
		u, ok := num(w.Utilization.V)
		if !ok {
			return
		}
		lw := contract.LimitWindow{Period: period, Pct: &u, Model: model}
		if t, ok := valStr(w.ResetsAt); ok {
			if at, err := time.Parse(time.RFC3339, t); err == nil {
				v := at.UnixMilli()
				lw.ResetsAt = &v
			}
		} else {
			lw.ResetsAt = ms(w.ResetsAt.V) // epoch seconds, as rate_limit_event sends
		}
		windows = append(windows, lw)
	}
	read := func(v any) window { return typed[window](v) }
	for _, k := range sortedKeysOf(usage) {
		if k == "five_hour" || k == "seven_day" || strings.HasPrefix(k, "seven_day_") {
			var model *string
			if m := strings.TrimPrefix(k, "seven_day_"); m != k {
				model = &m
			}
			add(claudePeriod(k), read(usage[k]), model)
		}
	}
	scoped, _ := usage["model_scoped"].([]any)
	for _, raw := range scoped {
		// One model name for both sources: the lower-case key form (seven_day_opus and a display name "Opus" agree).
		w := read(raw)
		if name := strings.ToLower(strings.ReplaceAll(w.DisplayName, " ", "-")); name != "" {
			add("weekly-"+name, w, &name)
		}
	}
	return limitReading("claude", windows, native)
}

// claudePeriod: fleet-people-access.md section 8 period table for Claude window names.
func claudePeriod(t string) string {
	switch {
	case t == "five_hour":
		return "5h"
	case t == "seven_day":
		return "weekly"
	case strings.HasPrefix(t, "seven_day_"):
		return "weekly-" + strings.TrimPrefix(t, "seven_day_")
	}
	return t
}

// observeModels puts the probe on the observation; an empty answer is said apart, the list itself is left out.
func observeModels(o *contract.AccountObservation, x registryEntry) {
	o.Models = probeModels(x)
	if o.Models != nil && len(o.Models) == 0 {
		empty := true
		o.ModelsEmpty = &empty
	}
}

// probeModels (J5, docs/designs/fleet-ia-and-journeys.md section 3): the models the vendor CLI offers this binding,
// read at inspection: codex app-server model/list, Claude Code's stream-json initialize answer, Antigravity's ACP
// session/new answer. Nil when the CLI cannot answer, so the coordinator reads "not probed"; empty when it lists none.
func probeModels(x registryEntry) []string {
	if runnable(x) != nil {
		return nil
	}
	executable, managed, err := managedExecutable(x.Harness, x.Executable, "")
	if err != nil {
		return nil
	}
	x.Executable, x.ReleaseManaged = executable, managed
	var list any
	switch x.Harness {
	case "codex":
		r, err := rpcExchange(probeCmd(x, codexAppServerArgs()...), []M{
			{"id": 1, "method": "initialize", "params": M{"clientInfo": M{"name": "fleet", "version": "0.1.0"}}},
			{"method": "initialized"},
			{"id": 2, "method": "model/list", "params": M{}},
		}, func(v M) bool { return isID(v, 2) })
		if err != nil || has(r, "error") {
			return nil
		}
		list = jAt(r, "result", "data")
		if list == nil {
			list = jAt(r, "result", "models")
		}
	case "claude":
		r, err := rpcExchange(probeCmd(x, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
			"--strict-mcp-config", "--setting-sources", ""), []M{
			{"type": "control_request", "request_id": "fleet-init", "request": M{"subtype": "initialize"}},
		}, func(v M) bool {
			a := claudeControlAnswer(v)
			return a.Type == "control_response" && a.Response.RequestId == "fleet-init"
		})
		if err != nil || claudeControlAnswer(r).Response.Subtype != "success" {
			return nil
		}
		list = jAt(r, "response", "response", "models")
	case "antigravity":
		// ACP: initialize, then session/new answers the models the login offers. No prompt is sent, so no quota is used.
		// The run's argv (harness_command.go) and its GEMINI_HOME; the session's folder is the binding's own home.
		cmd := probeCmd(x, "acp", "--gemini-dir", x.NativeHome, "--app-data-dir", "antigravity-cli", "--include-default-customizations=false")
		setEnv(cmd, "GEMINI_HOME", x.NativeHome)
		if x.CredentialAuthority == "native-current" {
			setEnv(cmd, "HOME", x.CredentialHome) // as the start path: the login is read from its own HOME
		}
		r, err := rpcExchange(cmd, []M{
			acpRequest(1, "initialize", M{"protocolVersion": 1, "clientCapabilities": M{}, "clientInfo": M{"name": "fleet", "version": "0.1.0"}}),
			acpRequest(2, "session/new", M{"cwd": x.Home, "mcpServers": []any{}}),
		}, func(v M) bool { return isID(v, 2) })
		if err != nil || has(r, "error") {
			return nil
		}
		list = acpModelList(typed[acpResult](jAt(r, "result")))
	}
	return modelNames(list)
}

// acpModelList: the model ids an ACP session/new answer offers: the legacy models.availableModels and the values of the
// model select option (grouped values included), as the run path reads them (acpSelect). Nil when it names none.
func acpModelList(r acpResult) []any {
	var out []any
	if r.Models.AvailableModels != nil {
		out = []any{}
	}
	for _, m := range r.Models.AvailableModels {
		if m.ModelID != nil {
			out = append(out, *m.ModelID)
		}
	}
	if opt := acpSelect(r, "model", "", ""); opt != nil {
		for _, v := range opt.Options {
			for _, x := range append([]acpOptionValue{v}, v.Options...) {
				if x.Value != nil {
					out = append(out, *x.Value)
				}
			}
		}
	}
	return out
}

// modelNames: the names in a vendor model list (strings, or objects naming value, id, model or name), at most 200,
// each at most 200 characters, duplicates dropped. Nil when the list holds none.
func modelNames(list any) []string {
	items, _ := list.([]any)
	var out []string
	if items != nil && len(items) == 0 {
		return []string{}
	}
	seen := map[string]bool{}
	for _, it := range items {
		name, _ := it.(string)
		if m, ok := it.(M); ok {
			for _, k := range []string{"value", "id", "model", "name"} {
				if v, ok := m[k].(string); ok && v != "" {
					name = v
					break
				}
			}
		}
		name = strings.TrimSpace(name)
		if name == "" || len(name) > 200 || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
		if len(out) == 200 {
			break
		}
	}
	return out
}

// Login on the host starts the vendor CLI under the selected binding. Only output
// produced before any inbound authorization code can be reported as a prompt.
const loginPrompt = 60 * time.Second

// loginLinkGrace: after a sign-in link appears, how long the login waits for a code prompt or a device code before it
// reports the link alone.
const loginLinkGrace = 3 * time.Second

var (
	loginURL    = regexp.MustCompile(`https://[^\s"'<>\x1b]+`)
	loginCode   = regexp.MustCompile(`\b[A-Z0-9]{4,5}-[A-Z0-9]{4,5}\b`)
	ansiEsc     = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	loginSecret = regexp.MustCompile(`(?i)https?://[^\s"'<>]+|\b(?:(?:authorization[-_ ]code|oauth[-_]code|state|client_secret)["']?\s*[:=]|code\s*=)\s*["']?[^\s"',;]+|\b(?:ya29\.|1//|4/)[A-Za-z0-9._/-]+`)
)

func loginArgvOf(harness string) []string {
	for _, h := range contract.Vocabulary.Harnesses {
		if h.ID == harness {
			return h.LoginArgv
		}
	}
	return nil
}

type runningAccountLogin struct {
	proc      *supervise.Proc
	stdin     io.WriteCloser
	output    *loginOutput
	needsCode atomic.Bool
	finished  chan contract.AccountObservation
	command   contract.Command
}

func (e *executor) accountLogin(c contract.Command, p contract.AccountInspectPayload, reg map[string]registryEntry, rerr error) error {
	binding := str0(p.Binding)
	x, known := reg[binding]
	o := contract.AccountObservation{AccountId: p.AccountId, Binding: binding, Platform: contract.Platform(platform()), Quota: "unknown", Readiness: "unknown", Reason: "login-started"}
	e.loginStartedAt = max(nowMs(), e.loginStartedAt+1)
	prompt := contract.AccountLoginPrompt{State: "failed", StartedAt: e.loginStartedAt}
	argv := loginArgvOf(p.Harness)
	switch {
	case rerr != nil:
		o.Reason = rerr.Error()
	case !known || x.Harness != p.Harness || !x.belongsTo(p.AccountId) || !filepath.IsAbs(x.Executable):
		o.Readiness, o.Reason = "unavailable", "binding not in this host's account registry for "+p.Harness
	case len(argv) == 0:
		o.Reason = "this harness has no login command"
	default:
		if err := e.stopBindingLogin(binding); err != nil {
			return err
		}
		o.Roots = &contract.AccountRoots{Home: &x.Home, NativeHome: &x.NativeHome, Executable: &x.Executable,
			CredentialAuthority: nonEmptyPtr(x.CredentialAuthority), CredentialHome: nonEmptyPtr(x.CredentialHome)}
		var active *runningAccountLogin
		prompt, active = runLogin(e.baseCtx(), x, argv, prompt.StartedAt)
		o.Login = &prompt
		if active != nil {
			if err := e.queueLoginObservation(c, o); err != nil {
				active.proc.End(err)
				return err
			}
			attempt := contract.AccountLoginAttempt{AccountId: p.AccountId, Binding: binding, StartedAt: prompt.StartedAt}
			active.command = c
			active.finished = make(chan contract.AccountObservation, 1)
			e.accountLogins.Store(attempt, active)
			errtrack.Go("account.login", func() {
				final := loginOutcome(prompt.StartedAt, active.proc, active.output)
				active.needsCode.Store(false)
				active.finished <- loginObservation(o, x, final)
			})
			return nil
		}
		o = loginObservation(o, x, prompt)
	}
	if o.Login == nil {
		o.Login = &prompt
	}
	return e.finishLogin(c, o)
}

func (e *executor) stopBindingLogin(binding string) error {
	var err error
	e.accountLogins.Range(func(key, value any) bool {
		if key.(contract.AccountLoginAttempt).Binding != binding {
			return true
		}
		login := value.(*runningAccountLogin)
		login.needsCode.Store(false)
		login.proc.Kill()
		_ = login.proc.Wait()
		err = e.finish(login.command, "stopped", "")
		if err == nil {
			e.accountLogins.Delete(key)
		}
		return err == nil
	})
	return err
}

func loginObservation(o contract.AccountObservation, x registryEntry, prompt contract.AccountLoginPrompt) contract.AccountObservation {
	o.Login = &prompt
	if prompt.State == "signed-in" {
		o = inspectAccountStatus(o, x)
	} else {
		o.Readiness, o.Reason = "unknown", "login-failed"
	}
	return o
}

func (e *executor) queueLoginObservation(c contract.Command, o contract.AccountObservation) error {
	cid, _ := idOf(c, "id")
	execution, _ := idOf(c, "executionId")
	r := contract.AccountReceipt{HostId: e.host, CommandId: cid, ExecutionId: execution, AccountObservation: &o}
	return queueTo(e.ex, contract.RouteAccountsReport, r)
}

func (e *executor) finishLogin(c contract.Command, o contract.AccountObservation) error {
	return e.inTx(func() error {
		if err := e.queueLoginObservation(c, o); err != nil {
			return err
		}
		return e.finish(c, "completed", "")
	})
}

func (e *executor) activeAccountLogins() []contract.AccountLoginAttempt {
	var active []contract.AccountLoginAttempt
	e.accountLogins.Range(func(key, value any) bool {
		login := value.(*runningAccountLogin)
		if login.needsCode.Load() {
			active = append(active, key.(contract.AccountLoginAttempt))
		}
		return true
	})
	return active
}

func (e *executor) deliverLoginCodes(deliveries []contract.AccountLoginDelivery) {
	for _, delivery := range deliveries {
		v, ok := e.accountLogins.Load(delivery.Attempt)
		if !ok || !contract.ValidAccountLoginCode(delivery.Code) {
			continue
		}
		login := v.(*runningAccountLogin)
		if login.needsCode.CompareAndSwap(true, false) {
			login.output.protectCode(delivery.Code)
			_, err := io.WriteString(login.stdin, delivery.Code+"\n")
			login.stdin.Close()
			if err != nil {
				login.proc.End(err)
			}
		}
	}
}

func (e *executor) finishAccountLogins() error {
	var err error
	e.accountLogins.Range(func(key, value any) bool {
		login := value.(*runningAccountLogin)
		select {
		case o := <-login.finished:
			err = e.finishLogin(login.command, o)
			if err == nil {
				e.accountLogins.Delete(key)
			} else {
				login.finished <- o
			}
		default:
		}
		return err == nil
	})
	return err
}

// loginOutput keeps a bounded, in-memory tail for the prompt and terminal diagnostic.
type loginOutput struct {
	mu      sync.Mutex
	tail    []byte
	clipped bool
	code    string
	changed chan struct{}
}

func (o *loginOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	const tailBytes = 32 * 1024
	o.tail = append(o.tail, p...)
	if extra := len(o.tail) - tailBytes; extra > 0 {
		copy(o.tail, o.tail[extra:])
		o.tail = o.tail[:tailBytes]
		o.clipped = true
	}
	select {
	case o.changed <- struct{}{}:
	default:
	}
	return len(p), nil
}

func (o *loginOutput) text() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return ansiEsc.ReplaceAllString(string(o.tail), "")
}

func (o *loginOutput) protectCode(code string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.code = code
}

func (o *loginOutput) diagnostic() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	text := string(o.tail)
	if o.clipped {
		// An incomplete line can start inside a URL or credential.
		_, rest, _ := strings.Cut(text, "\n")
		text = rest
	}
	text = redactLine(cidiagnostics.SanitizeText(text, o.code, false))
	text = loginSecret.ReplaceAllString(text, "[REDACTED]")
	return loginCode.ReplaceAllString(text, "[REDACTED]")
}

func runLogin(ctx context.Context, x registryEntry, argv []string, startedAt int64) (contract.AccountLoginPrompt, *runningAccountLogin) {
	out := contract.AccountLoginPrompt{State: "failed", StartedAt: startedAt}
	executable, managed, err := managedExecutable(x.Harness, x.Executable, "")
	if err != nil {
		return withText(out, err.Error()), nil
	}
	x.Executable, x.ReleaseManaged = executable, managed
	cmd := probeCmd(x, argv...)
	if x.Harness == "antigravity" {
		setEnv(cmd, "GEMINI_HOME", x.NativeHome)
		if x.CredentialAuthority == "native-current" {
			setEnv(cmd, "HOME", x.CredentialHome)
		}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return withText(out, "Could not open input for the host login."), nil
	}
	output := loginOutput{changed: make(chan struct{}, 1)}
	cmd.Stdout, cmd.Stderr = &output, &output
	proc, err := supervise.Spawn(supervise.Spec{Cmd: cmd, Deadline: contract.AccountLoginWindow, KillLeftovers: true})
	if err != nil {
		stdin.Close()
		return withText(out, "Could not start the host login."), nil
	}
	stop := context.AfterFunc(ctx, func() { proc.End(ctx.Err()) })
	errtrack.Go("account.login.cleanup", func() {
		<-proc.Done()
		stop()
	})
	deadline := time.NewTimer(loginPrompt)
	defer deadline.Stop()
	var linkGrace *time.Timer
	var linkReady <-chan time.Time
	delayPassed := false
	defer func() {
		if linkGrace != nil {
			linkGrace.Stop()
		}
	}()
	for {
		text := output.text()
		u, deviceCode := loginURL.FindString(text), loginCode.FindString(text)
		if u != "" {
			if linkGrace == nil {
				linkGrace = time.NewTimer(loginLinkGrace)
				linkReady = linkGrace.C
			}
			lower := strings.ToLower(text)
			asksCode := strings.Contains(lower, "paste code here") || strings.Contains(lower, "authorization code")
			decodedURL, _ := url.QueryUnescape(u)
			needsCode := x.Harness == "claude" || x.Harness == "antigravity" || asksCode ||
				strings.Contains(u, "/oauth-callback") || strings.Contains(decodedURL, "/oauth-callback")
			if asksCode || (x.Harness != "claude" && deviceCode != "") || delayPassed {
				select {
				case <-proc.Done():
					return loginOutcome(out.StartedAt, proc, &output), nil
				default:
				}
				out.State, out.Url = "waiting", &u
				active := &runningAccountLogin{proc: proc, stdin: stdin, output: &output}
				if needsCode {
					out.NeedsCode = &needsCode
					active.needsCode.Store(true)
				} else if deviceCode != "" {
					out.Code = &deviceCode
				}
				return out, active
			}
		}
		select {
		case <-proc.Done():
			return loginOutcome(out.StartedAt, proc, &output), nil
		case <-deadline.C:
			proc.End(context.DeadlineExceeded)
			return withText(out, "The host login printed no sign-in link within a minute."), nil
		case <-linkReady:
			delayPassed = true
		case <-output.changed:
		}
	}
}

func loginOutcome(startedAt int64, proc *supervise.Proc, output *loginOutput) contract.AccountLoginPrompt {
	out := contract.AccountLoginPrompt{State: "failed", StartedAt: startedAt}
	switch {
	case proc.Wait() == nil:
		out.State = "signed-in"
	case proc.TimedOut():
		out = withText(out, "The host login expired. Start sign-in again.")
	default:
		out = withText(out, nonEmpty(strings.TrimSpace(output.diagnostic()), "The host could not complete sign-in."))
	}
	return out
}

// withText: the last lines of the CLI's output, at most 500 characters.
func withText(p contract.AccountLoginPrompt, text string) contract.AccountLoginPrompt {
	t := strings.TrimSpace(text)
	if r := []rune(t); len(r) > 500 {
		t = string(r[len(r)-500:])
	}
	if t != "" {
		p.Text = &t
	}
	return p
}
