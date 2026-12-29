// Package projectpublisher carries Fleet's repository-scoped GitHub App operations over a local Unix socket.
package projectpublisher

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/obs"
)

const (
	Owner               = "taskqorg"
	Repo                = Owner + "/fleet"
	Host                = "github.com"
	RepoID              = 1450484391
	Mode                = "github_app"
	Slug                = "taskqorg-fleet-publisher"
	Actor               = Slug + "[bot]"
	Executor            = "pds18-native"
	Socket              = "/run/fleet-project-publisher/publisher.sock"
	CIRerunCapability   = "publishing-app-ci-rerun-v1:github:github.com:taskqorg/fleet"
	Capability          = "publishing-app:github:github.com:taskqorg/fleet"
	SourceCapability    = "publishing-app-source-v1:github:github.com:taskqorg/fleet"
	PackReuseCapability = "publishing-app-pack-reuse-v1:github:github.com:taskqorg/fleet"
	RepublishDraft      = "republish_draft"
	EditBody            = "edit_body"
	StartRelease        = "start_release"
	// ReleaseUnconfirmed begins the error of a start whose outcome at GitHub is unknown. Every other error of the publisher means that nothing was started.
	ReleaseUnconfirmed  = "publisher-release-unconfirmed"
	FenceRecovery       = "fence_recovery"
	FenceTaskPushes     = "fence_task_pushes"
	ResolveMergeTarget  = "resolve_merge_target"
	PackMediaType       = "application/x-git-packed-objects"
	PackRequired        = "pack_required"
	PackPending         = "pack_pending"
	PackUnreserved      = "pack_unreserved"
	IncrementalPackV1   = "FLEET-PACK-V1 "
	PackChainV1         = "FLEET-PACK-CHAIN-V1\n"
	PackChainCapability = "publishing-pack-chain-v1:github:github.com:taskqorg/fleet"
)

const (
	DraftPackReuseCapability = "publishing-app-draft-pack-reuse-v1:github:github.com:taskqorg/fleet"
	DraftPackPrefix          = "draft-pack-"
)

type PackOffer struct {
	State           string `json:"state"`
	IncrementalPack bool   `json:"incrementalPack,omitempty"`
	BaseArtifact    string `json:"baseArtifact,omitempty"`
	BaseHead        string `json:"baseHead,omitempty"`
}

// MergeTargetConflict is the operation reply's error text for a rejected merge preflight.
const MergeTargetConflict = "merge target is not open on the expected head; read PR status before retrying"

func DraftPackID(execution, request string) string {
	return fmt.Sprintf("%s%x", DraftPackPrefix, sha256.Sum256([]byte(execution+"\x00"+request)))
}

func PackHead(name string) string {
	head := strings.TrimSuffix(strings.TrimPrefix(name, "publishing-"), ".pack")
	if name != "publishing-"+head+".pack" || !contract.ValidPublishingSHA(head) {
		return ""
	}
	return head
}

// NewPackObjects takes rev-list --objects --no-object-names output. Comparing
// object IDs also excludes shared trees and blobs when the branch was rebased.
func NewPackObjects(head, base []byte) []byte {
	known := make(map[string]struct{})
	for id := range bytes.FieldsSeq(base) {
		known[string(id)] = struct{}{}
	}
	var objects []byte
	for id := range bytes.FieldsSeq(head) {
		if _, exists := known[string(id)]; !exists {
			objects = append(objects, id...)
			objects = append(objects, '\n')
		}
	}
	return objects
}

// served: the repositories that Fleet's App publishes, each with the one project whose runs may publish it. Every other
// repository keeps the login of its host. This is the only place that says so.
var served = map[string]string{Repo: "fleet", Owner + "/fleet-canary": "fleet-canary", Owner + "/fin": "fin"}

func servedFor(ref contract.RepoRef) string {
	if ref.Provider != "github" || ref.Host != Host {
		return ""
	}
	return served[strings.ToLower(ref.Slug)]
}

// Required: Fleet's App publishes this repository, and no host login does.
func Required(ref contract.RepoRef) bool { return servedFor(ref) != "" }

// Serves: Fleet's App publishes this repository for the runs of this project. A project that only names the repository in
// its settings gets nothing.
func Serves(project string, ref contract.RepoRef) bool {
	return Required(ref) && servedFor(ref) == project
}

// Own: this is Fleet's own repository. Rules that come from its settings on GitHub and from its CI workflow ask this:
// branches without merge commits, and the reading and rerun of its CI runs. Another repository of the App does not
// inherit them.
func Own(ref contract.RepoRef) bool { return Required(ref) && strings.EqualFold(ref.Slug, Repo) }

// OperationRepo: how an Operation names a repository of the App.
func OperationRepo(ref contract.RepoRef) string {
	if Own(ref) {
		return ""
	}
	return ref.Slug
}

// ReplacePassage changes one passage of a live description. Everything outside it stays as somebody else wrote it.
// A repeated request finds its text in place and the old passage gone, or only inside that text: the body stays.
// A new text that is a part of the old passage is no repeat.
func ReplacePassage(body, old, text string) (string, error) {
	done := !strings.Contains(body, old) || strings.Contains(text, old) && !strings.Contains(strings.ReplaceAll(body, text, "\x00"), old)
	if done && old != "" && text != "" && strings.Contains(body, text) {
		return body, nil
	}
	i := strings.Index(body, old)
	if old == "" || i < 0 || i != strings.LastIndex(body, old) {
		return "", errors.New("the passage to replace is not in the live description exactly once; nothing was changed")
	}
	return body[:i] + text + body[i+len(old):], nil
}

// PushAction identifies operations that redeem a ticket with a Git object pack.
func PushAction(action string) bool {
	return action == "publish_draft" || action == RepublishDraft
}

type Readiness struct {
	Mode            string                         `json:"mode"`
	Actor           string                         `json:"actor"`
	Repo            string                         `json:"repo"`
	RepositoryID    int64                          `json:"repositoryId"`
	AppID           int64                          `json:"appId,omitempty"`
	InstallationID  int64                          `json:"installationId,omitempty"`
	Ready           bool                           `json:"ready"`
	Reason          string                         `json:"reason,omitempty"`
	VerifiedAt      *time.Time                     `json:"verifiedAt,omitempty"`
	ExpiresAt       *time.Time                     `json:"expiresAt,omitempty"`
	Permissions     map[string]string              `json:"permissions,omitempty"`
	MergePermission *contract.ForgeMergePermission `json:"mergePermission,omitempty"`
	IncrementalPack bool                           `json:"incrementalPack,omitempty"`
	// Push: the push dry run asked with ProbePush: "ok" or a reason code.
	Push string `json:"push,omitempty"`
}

func Identity() Readiness {
	return Readiness{Mode: Mode, Actor: Actor, Repo: Repo, RepositoryID: RepoID}
}

const (
	PrepareCI  = "prepare_ci"
	DispatchCI = "dispatch_ci"
)

type Operation struct {
	Repo                 string                             `json:",omitempty"` // empty: Fleet's
	CI                   *contract.PublishingCommandPayload `json:",omitempty"`
	TaskID               string                             `json:",omitempty"`
	RetirementStep       string                             `json:",omitempty"`
	HygieneRequestState  string                             `json:",omitempty"`
	ProviderRepositoryID int64                              `json:",omitempty"`
	ClosedAt             string                             `json:",omitempty"`
	ClosedBy             string                             `json:",omitempty"`
	Prefix               string                             `json:",omitempty"`
	Action               string
	Branch               string
	Number               int64
	Base                 string
	Head                 string
	Title                string
	Body                 string
	Replaces             string `json:",omitempty"`
	Lease                string
	MergeMethod          string
	Description          string
	TargetURL            string
	KeepBranch           bool `json:",omitempty"`
	ReleaseNow           bool `json:",omitempty"`
	DraftOnly            bool `json:",omitempty"`
	RecoverDraftReceipt  bool `json:",omitempty"`
}

// Repository is the full name of the repository that the operation serves.
func (op Operation) Repository() string { return cmp.Or(op.Repo, Repo) }

type Reply struct {
	Error  string          `json:"error,omitempty"`
	Ticket string          `json:"ticket,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

var local = obs.Client("publisher", &http.Client{
	Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", Socket)
	}},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
})

// DrainSpans takes the publisher's finished spans.
func DrainSpans(ctx context.Context) ([]json.RawMessage, error) {
	var spans []json.RawMessage
	err := localCall(obs.Unrecorded(ctx), "", http.MethodGet, "/spans", "", "", nil, &spans)
	return spans, err
}

// Probe reads whether the App can publish this repository ("owner/name").
func Probe(ctx context.Context, repo string) Readiness { return probe(ctx, repo, url.Values{}) }

func ProbeMerge(ctx context.Context, repo string) Readiness {
	return probe(ctx, repo, url.Values{"merge": {"main"}})
}

// ProbePush also dry-runs a push with the App's token; nothing changes on GitHub.
func ProbePush(ctx context.Context, repo string) Readiness {
	return probe(ctx, repo, url.Values{"push": {"dry-run"}})
}

func probe(ctx context.Context, repo string, query url.Values) Readiness {
	v := Identity()
	if !strings.EqualFold(repo, Repo) {
		v.Repo, v.RepositoryID = repo, 0
		query.Set("repo", repo)
	}
	endpoint := (&url.URL{Path: "/readiness", RawQuery: query.Encode()}).String()
	if err := localCall(ctx, v.Repo, http.MethodGet, endpoint, operationKind(endpoint), "", nil, &v); err != nil {
		v.Reason = "publisher-service-unavailable"
	}
	return v
}

func Authorize(ctx context.Context, op Operation) (Reply, error) {
	b, err := json.Marshal(op)
	if err != nil {
		return Reply{}, err
	}
	if op.Number > 0 {
		ctx = obs.WithLabels(ctx, "fleet.pull", strconv.FormatInt(op.Number, 10))
	}
	return call(ctx, op.Repository(), "/operation", op.Action, "", bytes.NewReader(b))
}

func Push(ctx context.Context, repo, ticket string, pack io.Reader) (Reply, error) {
	return call(ctx, repo, "/push", "push", ticket, pack)
}

func call(ctx context.Context, repo, endpoint, kind, ticket string, body io.Reader) (Reply, error) {
	var v Reply
	err := localCall(ctx, repo, http.MethodPost, endpoint, kind, ticket, body, &v)
	if err == nil && v.Error != "" {
		err = errors.New(v.Error)
	}
	return v, err
}

// operationKind names what a request to the publisher does; "" for the one that takes its spans.
func operationKind(endpoint string) string {
	path, query, _ := strings.Cut(endpoint, "?")
	switch path {
	case "/push":
		return "push"
	case "/readiness":
		if strings.Contains(query, "merge=main") {
			return "readiness.merge"
		} else if strings.Contains(query, "push=dry-run") {
			return "readiness.push"
		}
		return "readiness"
	case "/operation":
		return "operation"
	case "/ci/prepare":
		return "ci.prepare"
	case "/ci/dispatch":
		return "ci.dispatch"
	}
	return ""
}

// nameOnSpan sets the attribute on the span in ctx and on every span started under it.
func nameOnSpan(ctx context.Context, key, value string) context.Context {
	obs.From(ctx).Set(key, value)
	return obs.WithLabels(ctx, key, value)
}

func namePull(ctx context.Context, number int64) context.Context {
	if number <= 0 {
		return ctx
	}
	return nameOnSpan(ctx, "fleet.pull", strconv.FormatInt(number, 10))
}

func localCall(ctx context.Context, repo, method, endpoint, kind, ticket string, body io.Reader, v any) (err error) {
	var span *obs.Span
	if kind != "" {
		ctx = obs.WithLabels(obs.WithLabels(ctx, "fleet.repo", repo), "fleet.operation", kind)
		ctx, span = obs.Start(ctx, "publisher."+kind, obs.KindClient)
		span.Set("server.address", "publisher")
		defer func() { span.End(err) }()
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://publisher"+endpoint, body)
	if err != nil {
		return err
	}
	if ticket != "" {
		req.Header.Set("X-Fleet-Publish-Ticket", ticket)
	}
	resp, err := local.Do(req)
	if err != nil {
		span.End(err)
		return errors.New("publisher-service-unavailable")
	}
	defer resp.Body.Close()
	if span != nil {
		span.Set("http.response.status_code", strconv.Itoa(resp.StatusCode))
		span.Outcome, span.ErrorClass = obs.HTTPOutcome(resp.StatusCode, false)
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(v) != nil {
		return errors.New("publisher-service-reply-unavailable")
	}
	return nil
}

type ciPublisherReply struct {
	Jobs        []contract.PublishingCIFailedJob `json:"jobs,omitempty"`
	Observation contract.PublishingCIObservation `json:"observation"`
}

func RecoverCI(ctx context.Context, ticket string, claim func([]contract.PublishingCIFailedJob) (bool, string)) (contract.PublishingCIObservation, bool) {
	read := func(path, key string) (ciPublisherReply, bool) {
		reply, err := call(ctx, Repo, path, operationKind(path), key, nil)
		var result ciPublisherReply
		ok := err == nil && json.Unmarshal(reply.Result, &result) == nil
		return result, ok
	}
	result, ok := read("/ci/prepare", ticket)
	if !ok {
		return contract.PublishingCIObservation{State: contract.PublishingCIStateRateLimited, Reason: "publisher_ci_unavailable"}, false
	}
	if len(result.Jobs) == 0 {
		return result.Observation, false
	}
	claimed, dispatchTicket := claim(result.Jobs)
	if !claimed {
		return contract.PublishingCIObservation{}, false
	}
	result, ok = read("/ci/dispatch", dispatchTicket)
	if !ok {
		return contract.PublishingCIObservation{State: contract.PublishingCIStateDispatchUnknown, Reason: "provider_dispatch_unconfirmed"}, true
	}
	return result.Observation, true
}
