// Package contract holds the Go types generated from contracts/*.schema.json, shared by the coordinator, the executor
// and the gateway. The generated files are committed; CI fails when go generate changes them.
package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
)

//go:generate go run ../gen -unions ../../contracts/host-protocol.schema.json contract host_protocol_gen.go
//go:generate go run ../gen ../../contracts/gateway.schema.json contract gateway_gen.go
//go:generate go run ../gen ../../contracts/host-files.schema.json contract host_files_gen.go
//go:generate go run ../gen ../../contracts/ops.schema.json contract ops_gen.go
//go:generate go run ../gen ../../contracts/ops-accounts.schema.json contract ops_accounts_gen.go
//go:generate go run ../gen ../../contracts/ops-analytics.schema.json contract ops_analytics_gen.go
//go:generate go run ../gen ../../contracts/ops-artifacts.schema.json contract ops_artifacts_gen.go
//go:generate go run ../gen ../../contracts/ops-board.schema.json contract ops_board_gen.go
//go:generate go run ../gen ../../contracts/ops-bots.schema.json contract ops_bots_gen.go
//go:generate go run ../gen ../../contracts/ops-definitions.schema.json contract ops_definitions_gen.go
//go:generate go run ../gen ../../contracts/ops-executions.schema.json contract ops_executions_gen.go
//go:generate go run ../gen ../../contracts/ops-lab.schema.json contract ops_lab_gen.go
//go:generate go run ../gen ../../contracts/lab-registry.schema.json contract lab_registry_gen.go
//go:generate go run ../gen ../../contracts/ops-projects.schema.json contract ops_projects_gen.go
//go:generate go run ../gen ../../contracts/ops-publishing.schema.json contract ops_publishing_gen.go
//go:generate go run ../gen ../../contracts/ops-people.schema.json contract ops_people_gen.go
//go:generate go run ../gen ../../contracts/ops-sessions.schema.json contract ops_sessions_gen.go
//go:generate go run ../gen ../../contracts/ops-tasks.schema.json contract ops_tasks_gen.go
//go:generate go run ../gen ../../contracts/ops-telemetry.schema.json contract ops_telemetry_gen.go
//go:generate go run ../gen ../../contracts/ops-telegram.schema.json contract ops_telegram_gen.go
//go:generate go run ../gen ../../contracts/profile.schema.json contract profile_gen.go
//go:generate go run ../gen ../../contracts/vocabulary.json contract vocabulary_gen.go

// BoardReadMaxWaitSeconds is the board_read waitSeconds cap in contracts/ops-board.schema.json.
const BoardReadMaxWaitSeconds = 45

// Operation is one entry of an "operations" list in contracts/ops-<domain>.schema.json: a read snapshot or a write, long (no surrounding
// transaction), the status codes its handler returns besides 401, 403 and 500, who may call it (Auth: person, project:<path>
// of the project id in the request, holder:<kind> of the named object, architect, owner or system), how a host agent calls
// it (Agent: no, tool, or bound:<binder> when the coordinator binds its arguments to the calling session, project or focus)
// and the tool description agents read.
type Operation struct {
	Group      string // contracts/ops-<group>.schema.json
	Read, Long bool
	// View: one screen's read (contract view: true, docs/designs/fleet-data-layer.md); db_explain explains its queries.
	View                     bool
	Errors                   []int
	Auth, Agent, Description string
	// Changes: the change kinds that can alter its reply, "<kind>" or "<kind>:<id prefix>"; each change row the feed
	// sends names the operations it touches (Change.touches), so the app rereads without predicates of its own.
	Changes     []string
	InputSchema json.RawMessage
	// AgentInputSchema describes the optional pre-binding request shape for host-agent discovery.
	AgentInputSchema json.RawMessage
}

// AgentSchema is the request advertised to a host agent before argument binding.
func (o Operation) AgentSchema() json.RawMessage {
	if len(o.AgentInputSchema) > 0 {
		return o.AgentInputSchema
	}
	return o.InputSchema
}

// touchIndex: each change kind's declared (id prefix, operation) pairs, built once from Operations on first use (every
// generated init has run by then).
var touchIndex = sync.OnceValue(func() map[string][][2]string {
	out := map[string][][2]string{}
	for n, o := range Operations {
		for _, c := range o.Changes {
			k, prefix, _ := strings.Cut(c, ":")
			out[k] = append(out[k], [2]string{prefix, n})
		}
	}
	return out
})

// Touches: the operations whose declared Changes match a change of this id and one of these kinds, sorted.
func Touches(id string, kinds ...string) []string {
	out := []string{}
	for _, kind := range kinds {
		for _, p := range touchIndex()[kind] {
			if strings.HasPrefix(id, p[0]) && !slices.Contains(out, p[1]) {
				out = append(out, p[1])
			}
		}
	}
	sort.Strings(out)
	return out
}

// Operations: every coordinator operation; each name has <Name>Request and <Name>Reply. The generated init of each
// ops-<domain> file fills it.
var Operations = map[string]Operation{}

// DbExplainAcceptsView identifies the operations db_explain can run in its read transaction.
func DbExplainAcceptsView(name string) bool {
	o := Operations[name]
	return o.Read && !o.Long && (o.View || slices.Contains([]string{"questions_list", "nav_counts", "analytics_series", "analytics_work_report", "access_grants"}, name))
}

// DbExplainViewHelp is shared by MCP discovery and the handler's invalid-view refusal.
func DbExplainViewHelp() string {
	var views []string
	for name := range Operations {
		if DbExplainAcceptsView(name) {
			views = append(views, name)
		}
	}
	slices.Sort(views)
	return "Accepted view values are " + strings.Join(views, ", ") + "."
}

func addOperation(group, name string, o Operation) {
	if _, ok := Operations[name]; ok {
		panic("contract: operation " + name + " is in two ops-<domain>.schema.json files")
	}
	o.Group = group
	Operations[name] = o
}

// FieldError: a body field the schema requires is missing (Missing) or holds a value outside its enum.
type FieldError struct {
	Path    string
	Missing bool
}

func (e *FieldError) Error() string {
	if e.Missing {
		return "Expected " + e.Path
	}
	return "Invalid " + e.Path
}

// Missing: the required field name is absent or empty.
func Missing(name string) error { return &FieldError{Path: name, Missing: true} }

// Check validates a nested value: a generated struct (Validate) or enum (Valid); other values pass. The error names the
// field path from the outer struct.
func Check(v any, name string) error {
	switch x := v.(type) {
	case interface{ Validate() error }:
		if err := x.Validate(); err != nil {
			if fe, ok := err.(*FieldError); ok {
				return &FieldError{Path: name + "." + fe.Path, Missing: fe.Missing}
			}
			return err
		}
	case interface{ Valid() bool }:
		if !x.Valid() {
			return &FieldError{Path: name}
		}
	}
	return nil
}

// marshalRest: an open object (additionalProperties: true) as its named fields plus the keys in rest; a named field wins.
func marshalRest(named any, rest map[string]json.RawMessage) ([]byte, error) {
	b, err := json.Marshal(named)
	if err != nil || len(rest) == 0 {
		return b, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	for k, v := range rest {
		if _, ok := m[k]; !ok {
			m[k] = v
		}
	}
	return json.Marshal(m)
}

// unmarshalRest: an open object into its exact named fields. Every other key
// belongs to rest, including alternate spellings of a named field.
func unmarshalRest(b []byte, named any, rest *map[string]json.RawMessage) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	fields := map[string]json.RawMessage{}
	t := reflect.TypeOf(named).Elem()
	for i := 0; i < t.NumField(); i++ {
		tag, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if tag == "-" || tag == "" {
			continue
		}
		if v, ok := m[tag]; ok {
			fields[tag] = v
			delete(m, tag)
		}
	}
	if len(fields) > 0 {
		raw, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, named); err != nil {
			return err
		}
	}
	if len(m) > 0 {
		*rest = m
	}
	return nil
}

// HostRoute: one host route of contracts/host-protocol.schema.json (routes), typed by its request and reply. Long: no
// surrounding transaction; Plain: the body is decoded only (older hosts omit required fields), else required keys are
// checked and Validate runs, and a closed request refuses unknown keys.
type HostRoute[Req, Rep any] struct {
	Path        string
	Long, Plain bool
}

// HostDiskFloorBytes: placement refuses new work on a host with less free space. The coordinator's own host has a floor
// of its own there (placementDiskFloor). HostDiskFloorShare applies to the executor's cleanup only (HostDiskFloor).
const (
	HostDiskFloorBytes = 30_000_000_000
	HostDiskFloorShare = 0.05
)

// HostDiskFloor is the free-byte floor that the executor's cleanup keeps twice over (HostDiskReserve); ok is false when
// the capacity is unknown.
func HostDiskFloor(total *float64) (floor float64, ok bool) {
	if total == nil || !(*total > 0) || math.IsInf(*total, 0) {
		return 0, false
	}
	return max(HostDiskFloorBytes, HostDiskFloorShare**total), true
}

// HostDiskReserveFactor: the free-space reserve is the cleanup floor times this (the floor plus a margin of one floor).
const HostDiskReserveFactor = 2

// HostDiskReserve is the free-byte level the executor's cache sweeper restores: the floor plus a margin derived from it.
func HostDiskReserve(total *float64) (reserve float64, ok bool) {
	floor, ok := HostDiskFloor(total)
	return HostDiskReserveFactor * floor, ok
}

// HostDiskReclaim: free space below the reserve, where the executor sweeps before placement refuses.
func HostDiskReclaim(free, total *float64) bool {
	reserve, ok := HostDiskReserve(total)
	return ok && free != nil && *free >= 0 && *free <= *total && *free < reserve
}

// StartNeeds: what a start or input asks of the executor that runs it.
type StartNeeds struct {
	CodexNoNativeTools      bool // an explicit empty Codex tool grant
	ReviewBundle            bool // an immutable Git bundle for an unpublished recovery review
	VerifyCheckoutOrigin    bool // the selected repository requires a physical Git origin comparison
	ReadOnly                bool // read access: the executor must honour it
	Branchless              bool // a project start without a branch
	WorkspaceKey            bool // a workspace key (its own worktree)
	Attachments             bool // message attachments
	RetentionTeardown       bool // verify output and preserve recoverable source
	ReleaseWorkspace        bool // release the directory under the settled-work policy
	AntigravitySandboxWrite bool // antigravity sandboxed accept-edits needs write access to worktree and git directory
}

// CapabilityAntigravitySandboxWriteV1 marks hosts where Antigravity's sandboxed accept-edits mode can write to the worktree and its git directory.
const CapabilityAntigravitySandboxWriteV1 Capability = "antigravity-sandbox-write-v1"

// MissingCapability is the one capability gate (dispatch and poll): the first capability the host lacks for n, and
// whether one is missing. caps is the host's last poll's list.
func MissingCapability(caps []string, n StartNeeds) (Capability, bool) {
	for _, c := range []struct {
		need bool
		cap  Capability
	}{{n.ReadOnly || n.Branchless, CapabilityStartAccessV1}, {n.WorkspaceKey, CapabilityWorkspaceKeyV1}, {n.Attachments, CapabilityAttachments}, {n.RetentionTeardown, CapabilityRetentionTeardownV1}, {n.ReleaseWorkspace, CapabilityWorkspaceReleaseV1}, {n.AntigravitySandboxWrite, CapabilityAntigravitySandboxWriteV1}, {n.ReviewBundle, CapabilityReviewBundleCheckoutV1}, {n.VerifyCheckoutOrigin, CapabilityCheckoutOriginV1}, {n.CodexNoNativeTools, CapabilityCodexNoNativeToolsV1}} {
		if c.need && !HasCapability(caps, string(c.cap)) {
			return c.cap, true
		}
	}
	return "", false
}

// FleetGitConnection: the `connection` of a repository the executor reads with a token Fleet issues
// (CapabilityGitReadV1), not with a key on the host.
const FleetGitConnection = "github"

// ReviewHarnessCapabilitiesV1 marks polls whose codex and claude capabilities represent executable availability.
const ReviewHarnessCapabilitiesV1 = "review-harness-capabilities-v1"

// HasCapability: caps holds c (a Capability or a prefixed one: ToolCapability, ForgeCapability, PublishingHostCapability).
func HasCapability(caps []string, c string) bool {
	for _, x := range caps {
		if x == c {
			return true
		}
	}
	return false
}

// ToolCapability: the capability of a coding tool on the host's PATH (tool:<name>).
func ToolCapability(name string) string { return "tool:" + name }

const PostgreSQLFixtureTool = "postgresql-fixture"

// HostTools: the programs an executor looks up on its PATH and reports as tool:<name>.
var HostTools = []string{"node", "pnpm", "podman"}

// ForgeCapability: the capability of a forge connection to owner/repo (forge:<owner>/<repo>).
func ForgeCapability(repo string) string { return "forge:" + repo }

// FfmpegCapability: the host's ffmpeg version (ffmpeg:<version>).
func FfmpegCapability(version string) string { return "ffmpeg:" + version }

// RunsWithoutCheckout: the agent configuration grants no shell and no file tool, so its run needs no checkout or
// worktree. Codex accepts only an explicit empty list; Claude can also take a subset of tools.
func RunsWithoutCheckout(harness string, agentConfig []byte) bool {
	var c struct {
		Tools []string `json:"tools"`
	}
	if json.Unmarshal(agentConfig, &c) != nil || c.Tools == nil {
		return false
	}
	if harness == "codex" {
		return len(c.Tools) == 0
	}
	return harness == "claude" && !slices.ContainsFunc(c.Tools, func(t string) bool {
		return slices.Contains([]string{"Bash", "Read", "Edit", "Write", "Glob", "Grep"}, t)
	})
}

// WorkspaceSession is the branch and worktree identifier for a session in its keyed workspace.
func WorkspaceSession(session, key string) string {
	if key == "" {
		return session
	}
	return session + "-" + WorkspaceDirectory(key)
}

// SessionBranch names the branch for a session or keyed workspace.
func SessionBranch(project ProjectContext, session string) string {
	prefix := "fleet"
	if project.Worktree != nil && project.Worktree.BranchPrefix != nil {
		prefix = *project.Worktree.BranchPrefix
	}
	return prefix + "/" + session
}

// WorkspaceDirectory is the executor's directory name for a keyed workspace.
func WorkspaceDirectory(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// ProbeState returns the normalized three-value state of an AntigravitySandboxProbe,
// preserving backward compatibility with legacy executors that only send checkedAt and ok.
func (p *AntigravitySandboxProbe) ProbeState() ReadinessProbeState {
	if p == nil {
		return ""
	}
	if p.State != nil && *p.State != "" {
		return *p.State
	}
	if p.Ok != nil && *p.Ok {
		return ReadinessProbeStatePassed
	}
	if p.CheckedAt != nil && *p.CheckedAt > 0 || p.Ok != nil {
		return ReadinessProbeStateFailed
	}
	return ""
}

func (p *AntigravitySandboxProbe) Passed() bool {
	return p.ProbeState() == ReadinessProbeStatePassed
}

func (p *AntigravitySandboxProbe) Failed() bool {
	return p.ProbeState() == ReadinessProbeStateFailed
}

func (p *AntigravitySandboxProbe) Measuring() bool {
	return p.ProbeState() == ReadinessProbeStateNotMeasured
}

func (p *AntigravitySandboxProbe) Unknown() bool {
	return p.ProbeState() == ReadinessProbeStateUnknown
}

func (p *AntigravitySandboxProbe) CheckedAtMs() int64 {
	if p == nil || p.CheckedAt == nil {
		return 0
	}
	return *p.CheckedAt
}

func (p *AntigravitySandboxProbe) SinceMs() int64 {
	if p == nil || p.Since == nil {
		return 0
	}
	return *p.Since
}

// OutboxSetAsideReasonPrefix identifies a retained row with an unknown delivery outcome.
const OutboxSetAsideReasonPrefix = "Set aside outbox row "

// RunOutOfMemory is the terminal receipt reason for a confirmed worker-scope OOM.
const RunOutOfMemory = "out of memory"
