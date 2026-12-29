// Delivery status (docs/design-system/pages/delivery.md): every connected GitHub repository's pull requests by delivery
// stage, read server side every few minutes and cached here, so browsers never call GitHub. The stages follow
// scripts/delivery-latency.sh and scripts/watch-landings.sh: PR CI (pull_request runs), merge queue (merge_group runs on
// gh-readonly-queue/<base>/pr-<n>-<sha>), merged, release (the first v* or, in the fleet repository, UI-only release
// whose target commit contains the merge; main is linear behind the merge queue, so "contains" is "merged no later than
// the release's target"), installed on hosts (every live host runs the required executor part under release pacing). A UI-only
// release (ui-<backend>-v<UI version>, release.yml) ships the web app alone: hosts install nothing, so it is installed
// when the site serves that UI or newer. Fleet releases and installs only the fleet repository: in every other one (GitLab
// repositories, external projects' GitHub repositories) merged is the last stage unless a CI deployment is configured.
// Reads go through the gateway's github connection when it exists (the owner adds a read-only key: scripts/key-add.sh github); without it
// the coordinator reads the fleet repository unauthenticated (60 requests an hour per address), which the reply says.
// Each read also stores the per-stage counts, so the chart is the recorded history of the last 24 hours.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

// deliveryState: the last pass, per repository (lower-case owner/name). A repository listed by several projects is read
// once; a caller sees it when it may see any of those projects.
type deliveryState struct {
	refreshedAt  *string
	source       contract.DeliverySource
	repos        map[string]*deliveryRepo
	samples      []contract.DeliverySample
	samplesSince *time.Time
}

type deliveryNotificationRetry struct {
	baseline deliveryState
	projects map[string]bool
}

type deliveryRepo struct {
	projects       []string
	items          []contract.DeliveryItem
	ci             deliveryEvidence
	checkedAt      time.Time
	landing        int64
	problem        string
	restored       bool // Display evidence only until this process reads the forge.
	delivered      []deliveryMergedPR
	gitLabInstalls map[string]map[string]*gitLabInstallation
	gcOpen         []publishingGCObservation // positive observations from this process's provider reads
	releaseCovered map[string]string         // Problem ID to covering native tag, from this pass only
}

// deliveryMergedPR records a merged pull request snapshot and whether its delivery/deployment has completed.
type deliveryMergedPR struct {
	linkedStartedAt   time.Time
	linkedReadAt      time.Time
	Repo              string                  `json:"repo"`
	Number            int64                   `json:"number"`
	Title             string                  `json:"title"`
	Body              string                  `json:"-"`
	URL               string                  `json:"url"`
	Branch            string                  `json:"branch,omitempty"`
	HeadSHA           string                  `json:"headSha,omitempty"`
	MergeSHA          string                  `json:"mergeSha,omitempty"`
	OpenedAt          string                  `json:"openedAt,omitempty"`
	ClosedAt          string                  `json:"closedAt,omitempty"`
	MergedAt          string                  `json:"mergedAt"`
	Stage             string                  `json:"stage"`
	Release           string                  `json:"release,omitempty"`
	DeliveredAt       string                  `json:"deliveredAt,omitempty"`
	Delivered         bool                    `json:"-"`
	ChangedFiles      []installedChangedFile  `json:"changedFiles,omitempty"`
	ReleaseTarget     string                  `json:"releaseTarget,omitempty"`
	ObservedOn        []taskDeliveryHostProof `json:"-"`
	RollbackConfirmed bool                    `json:"rollbackConfirmed,omitempty"`
	AtOnce            bool                    `json:"atOnce,omitempty"` // its label asks for a release at once
	GitLabFailedJob   string                  `json:"gitLabFailedJob,omitempty"`
	gitLabSeen        bool                    // this pass read the deployment of the merge
	gitLabRolledBack  bool
	ReleaseCovered    bool                    `json:"releaseCovered,omitempty"`
	InstalledOn       []taskDeliveryHostProof `json:"installedOn,omitempty"`
	GitLab            *gitLabInstallation     `json:"gitLabInstallation,omitempty"`
	gitLabExactMerge  bool
	gitLabTarget      string
	gitLabSource      int64
	ownedHead         bool
	// A GitLab merge whose head moved from the task's last publication: the published head whose reviewed
	// patch was compared, whether the merged patch is the same, and why not (gitLabRebasedPatch).
	gitLabPatchFrom   string
	gitLabPatchSame   bool
	gitLabPatchReason string
	checks            string // the state of the pipeline of HeadSHA, from one read of a GitLab change (forgeChangeState)
}

var (
	deliveryKeylessAt           time.Time // when keyless repositories were last read: they keep FLEET_DELIVERY_KEYLESS_MS apart
	deliveryMu                  sync.Mutex
	deliveryPublishMu           sync.Mutex // serializes projection comparison and installation
	deliveryLast                = deliveryState{source: contract.DeliverySourceNone}
	deliveryPendingNotification *deliveryNotificationRetry // under deliveryMu
	queueBranch                 = regexp.MustCompile(`^gh-readonly-queue/[^/]+/pr-(\d+)-`)
	githubRemote                = regexp.MustCompile(`github\.com[:/]([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(\.git)?/?$`)
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		// Keyless the five reads each pass use 50 of the 60 an hour; with a key the period can be much shorter.
		// With a key a pass runs every minute (GitHub allows 5000 reads an hour); keyless ones keep FLEET_DELIVERY_KEYLESS_MS apart.
		d := envMs("FLEET_DELIVERY_TICK_MS", 60*1000)
		// The last pass's state until this process's first pass (delivery_snapshot.go).
		deliveryRestore(ctx, a)
		if d > 0 { // the first read at start: a deploy every few minutes must not blank the page
			untilDone(ctx, "delivery-first", d, func(ctx context.Context) error { deliveryPass(ctx, a); return nil })
		}
		every(ctx, "delivery", d, func(ctx context.Context) error { return deliveryPass(ctx, a) })
	})
	op("delivery_status", deliveryStatus)
}

func deliveryStatus(q *Request, r *contract.DeliveryStatusRequest) (contract.DeliveryStatusReply, error) {
	if err := excludeCheck(r.ExcludeProjectIds); err != nil {
		return contract.DeliveryStatusReply{}, err
	}
	last, may := deliveryViewScope(q, r)
	out := deliveryReply(last, may)
	if err := linkDeliveryItems(q, out.Items); err != nil {
		return out, err
	}
	return out, linkParkedDeliveryTasks(q, out.Items, last.repos, may)
}

// deliveryViewScope supplies the same snapshot and project visibility to the status and card projections.
func deliveryViewScope(q *Request, r *contract.DeliveryStatusRequest) (deliveryState, func(string) bool) {
	deliveryMu.Lock()
	last := deliveryLast
	deliveryMu.Unlock()
	full := fullAccess(q.person)
	in := func(p string) bool {
		has := func(ids []string) bool { return slices.Contains(ids, p) || p == "" && slices.Contains(ids, "-") }
		return (len(r.ProjectIds) == 0 || has(r.ProjectIds)) && !has(r.ExcludeProjectIds)
	}
	// The focus works like access: a repository shows when a focused project that is not left out (excludeProjectIds, the
	// person's ignored projects) lists it; items carry only its first project.
	may := func(p string) bool { return (full || mayAccessProjectID(q.person, p)) && in(p) }
	return last, may
}

// deliveryReply: the part of the last pass a caller may see. A repository (its items, landing count, error and
// samples) is visible when the caller may see a project listing it; a sample recorded before samples carried their
// repository, when the caller may see its project. An item or sample names the repository's first project; when the
// caller may not see that one (no access, outside the focus, ignored), it names the first listing project the caller sees.
func deliveryReply(last deliveryState, may func(project string) bool) contract.DeliveryStatusReply {
	return deliveryReplyWithSources(last, may, nil)
}

// Source projects, when requested, follow the item order before any visibility relabeling.
func deliveryReplyWithSources(last deliveryState, may func(project string) bool, sources *[]string) contract.DeliveryStatusReply {
	shown := func(r *deliveryRepo) (string, bool) {
		if r == nil {
			return "", false
		}
		i := slices.IndexFunc(r.projects, may)
		if i < 0 {
			return "", false
		}
		return r.projects[i], true
	}
	out := contract.DeliveryStatusReply{Source: last.source, RefreshedAt: last.refreshedAt, Items: []contract.DeliveryItem{}, Samples: []contract.DeliverySample{}}
	var problems []string
	for _, r := range last.repos {
		if p, ok := shown(r); ok {
			for _, it := range r.items {
				if sources != nil {
					*sources = append(*sources, it.ProjectId)
				}
				if !may(it.ProjectId) {
					it.ProjectId = p
				}
				if r.problem != "" {
					it.StoppedCiSince = nil
				}
				out.Items = append(out.Items, it)
			}
			out.Landing += r.landing
			if r.problem != "" {
				problems = append(problems, r.problem)
			}
		}
	}
	for _, s := range last.samples {
		if p, ok := shown(last.repos[strings.ToLower(deref(s.Repo))]); ok {
			if !may(s.ProjectId) {
				s.ProjectId = p
			}
			out.Samples = append(out.Samples, s)
		} else if s.Repo == nil && may(s.ProjectId) {
			out.Samples = append(out.Samples, s)
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		out.Error = ptr(strings.Join(problems, "; "))
	}
	return out
}

// ghPull, ghRun and ghRelease: the fields of the GitHub REST replies the stages need.
type ghPullHead struct {
	SHA  string `json:"sha"`
	Ref  string `json:"ref"`
	Repo struct {
		FullName string `json:"full_name"`
	} `json:"repo"`
}
type ghPull struct {
	Number       int64      `json:"number"`
	NodeID       string     `json:"node_id"`
	Title        string     `json:"title"`
	Body         string     `json:"body"`
	URL          string     `json:"html_url"`
	Draft        bool       `json:"draft"`
	Mergeable    *bool      `json:"mergeable"`
	MergeState   string     `json:"mergeable_state"`
	State        string     `json:"state"`
	Commits      int        `json:"commits"`
	ChangedFiles *int       `json:"changed_files"`
	CreatedAt    string     `json:"created_at"`
	UpdatedAt    string     `json:"updated_at"`
	ClosedAt     string     `json:"closed_at"`
	MergedAt     *string    `json:"merged_at"`
	MergeSHA     string     `json:"merge_commit_sha"`
	AutoMerge    any        `json:"auto_merge"`
	Head         ghPullHead `json:"head"`
	Base         ghPullHead `json:"base"`
	Labels       []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// releasesAtOnce: the labels that deploy/release-urgency.sh reads too.
func (p ghPull) releasesAtOnce() bool {
	for _, l := range p.Labels {
		if l.Name == "release:now" || l.Name == "security" {
			return true
		}
	}
	return false
}

func ghPullAutoMergeMethod(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	var m struct {
		MergeMethod string `json:"merge_method"`
	}
	if json.Unmarshal(b, &m) == nil {
		return strings.ToLower(m.MergeMethod)
	}
	return ""
}

type ghRun struct {
	ID         int64  `json:"id,omitempty"`
	Attempt    int64  `json:"run_attempt,omitempty"`
	Event      string `json:"event"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HeadSHA    string `json:"head_sha"`
	Branch     string `json:"head_branch"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Workflow   int64  `json:"workflow_id"`
	Path       string `json:"path,omitempty"`
}
type ghRelease struct {
	Tag       string `json:"tag_name"`
	Target    string `json:"target_commitish"`
	Draft     bool   `json:"draft"`
	Published string `json:"published_at"`
	Author    struct {
		Login string `json:"login"`
	} `json:"author"`
}

// headRun keys the latest finished pull_request run of one workflow on one head commit.
type headRun struct {
	sha      string
	workflow int64
}

// latestRunPerWorkflow: the latest finished pull_request run per head commit and workflow. A head whose latest run of
// any workflow failed has failed checks (ghWorkflowFailed); a rerun or a later run of the workflow replaces it, so this
// one rule decides both the pr_failed stage and the run the failed-delivery cause links.
func latestRunPerWorkflow(runs []ghRun) map[headRun]ghRun {
	latest := map[headRun]ghRun{}
	for _, r := range runs {
		k := headRun{r.HeadSHA, r.Workflow}
		if o, ok := latest[k]; r.Event == "pull_request" && r.Conclusion != "" && (!ok || r.UpdatedAt > o.UpdatedAt) {
			latest[k] = r
		}
	}
	return latest
}

func ghWorkflowFailed(r ghRun) bool { return r.Conclusion == "failure" || r.Conclusion == "timed_out" }

type ghRepo struct {
	open, closed []ghPull
	runs         []ghRun
	finished     []ghRun // the latest finished pull_request runs (keyed reads only)
	queueDone    []ghRun // the latest finished merge_group runs (keyed reads only)
	releases     []ghRelease
}

// deliverySpan traces only the periodic delivery pass and its descendants. The
// shared forge and Store paths also serve other passes and interactive calls.
func deliverySpan(ctx context.Context, stage string) (context.Context, *obs.Span) {
	if deliverySpanParent(obs.From(ctx)) || ctx.Value(deliveryGatewayTimingKey{}) == true {
		return obs.Start(ctx, "delivery."+stage, obs.KindInternal)
	}
	return ctx, nil
}

// A shared timing span can sit between the Delivery parent and its DB spans.
type deliveryGatewayTimingKey struct{}

func deliverySpanParent(span *obs.Span) bool {
	return span != nil && (span.Name == "pass.delivery" || strings.HasPrefix(span.Name, "delivery."))
}

func deliveryPass(ctx context.Context, a *App) error {
	preflightCtx, preflight := deliverySpan(ctx, "preflight")
	ui := uiServed()
	type gitLabScope struct {
		deployment         *gitLabDeployment
		branch, connection string
		linked, blockers   []int64
		published          map[int64]gitLabPublication
	}
	type target struct {
		gitLabScopes map[string]gitLabScope
		projects     []string
		provider     string
		host         string
		owner, repo  string
		slug         string
		repoConn     string
	}
	var targets []string // keys of byKey in project order
	byKey := map[string]*target{}
	keyedRepo := map[string]bool{}
	keyed := false // any repository read with a key
	var rollout taskDeliveryRollout
	var recordedUI, recordedNative []ghRelease
	exact := map[string][]forgeChange{}
	err := a.store.Read(preflightCtx, nil, func(q *Request) error {
		ids, err := projectIDs(q)
		if err != nil {
			return err
		}
		for _, id := range ids {
			settings := projectSettingsOf(q, id)
			deploy, err := parseGitLabDeployment(settings["delivery"])
			if err != nil {
				return err
			}
			var settingsRepos struct {
				Repos []projectRepo `json:"repos"`
			}
			jsonRoundTrip(settings, &settingsRepos)
			for _, spec := range settingsRepos.Repos {
				if ref, rok := contract.ParseRepoRemote(spec.Remote, spec.Forge, spec.Host); rok && ref.Provider == "gitlab" {
					owner := strings.Split(ref.Slug, "/")[0]
					_, available, err := deliveryConnectionAvailable(q, id, ref, spec.Connection)
					if err != nil {
						return err
					}
					if !available {
						continue
					}
					keyed = true
					key := "gitlab:" + strings.ToLower(ref.Host+"/"+ref.Slug)
					keyedRepo[key] = true
					t := byKey[key]
					if t == nil {
						t = &target{provider: "gitlab", host: ref.Host, owner: owner, repo: ref.Slug, slug: ref.Slug,
							repoConn: spec.Connection, gitLabScopes: map[string]gitLabScope{}}
						byKey[key] = t
						targets = append(targets, key)
					}
					if !slices.Contains(t.projects, id) {
						t.projects = append(t.projects, id)
					}
					prefix := "https://" + ref.Host + "/" + ref.Slug + "/-/merge_requests/"
					publications, err := q.db().DeliveryReplacementPublications(q.ctx(), []string{id})
					if err != nil {
						return err
					}
					replacements := map[string]string{}
					published := map[int64]gitLabPublication{}
					for _, publication := range publications {
						if strings.EqualFold(publication.Host, ref.Host) && strings.EqualFold(publication.Repo, ref.Slug) {
							replacements[publication.TaskID] = prefix + strconv.FormatInt(publication.Number, 10)
							published[publication.Number] = gitLabPublication{Head: publication.HeadSha, Branch: publication.Branch}
						}
					}
					params := db.TaskLinkedGitLabMRsParams{ProjectID: &id, Prefix: prefix, BlockersOnly: deploy == nil,
						Replacements: jsonBytes(replacements)}
					linked, err := q.db().TaskLinkedGitLabMRs(q.ctx(), params)
					if err != nil {
						return err
					}
					params.BlockersOnly = true
					blockers := linked
					if deploy != nil {
						blockers, err = q.db().TaskLinkedGitLabMRs(q.ctx(), params)
						if err != nil {
							return err
						}
					}
					scope := gitLabScope{deployment: deploy, connection: spec.Connection, linked: linked, blockers: blockers,
						published: published}
					if deploy != nil {
						scope.branch = firstString(deploy.Branch, spec.DefaultBranch, "main")
					}
					t.gitLabScopes[id] = scope
					continue
				}
				m := githubRemote.FindStringSubmatch(spec.Remote)
				if m == nil {
					continue
				}
				ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: m[1] + "/" + m[2]}
				k, available, err := deliveryConnectionAvailable(q, id, ref, spec.Connection)
				if err != nil {
					return err
				}
				if !available {
					continue
				}
				keyed = keyed || k
				key := strings.ToLower(m[1] + "/" + m[2])
				keyedRepo[key] = keyedRepo[key] || k
				if t := byKey[key]; t != nil {
					if !slices.Contains(t.projects, id) {
						t.projects = append(t.projects, id)
					}
					continue
				}
				byKey[key] = &target{projects: []string{id}, provider: "github", host: "github.com", owner: m[1], repo: m[2], slug: m[1] + "/" + m[2]}
				targets = append(targets, key)
			}
		}
		signals, err := q.db().TaskStallSignals(q.ctx(), taskStallSignalParams(time.Now(), nil))
		if err != nil {
			return err
		}
		for _, signal := range signals {
			if signal.StallKind != deliveryProofStall {
				continue
			}
			task, err := taskLoad(q, signal.TaskID)
			if err != nil {
				return err
			}
			changes, err := taskExactChanges(q, task)
			if err != nil {
				return err
			}
			for _, change := range changes {
				key := change.ref.Slug
				if change.ref.Provider == "gitlab" {
					key = "gitlab:" + change.ref.Host + "/" + key
				}
				target := byKey[key]
				if target == nil || !slices.Contains(target.projects, change.project) || slices.Contains(exact[key], change) {
					continue
				}
				exact[key] = append(exact[key], change)
			}
		}
		if byKey[strings.ToLower(githubPublicRepo)] == nil {
			return nil
		}
		rollout, err = observeFleetTaskRollout(q, ui)
		return err
	})
	if err != nil {
		preflight.End(err)
		return err
	}
	// The UI-only releases the delivery history recorded (it reads 100 releases a pass): GitHub's release list is not by
	// date, and a ui-* tag sorts among older native ones, past the 30 the releases read returns (#626). Extra evidence
	// only, in its own transaction: a failed read leaves the pass as it was.
	if byKey[strings.ToLower(githubPublicRepo)] != nil {
		if rerr := a.store.Read(preflightCtx, nil, func(q *Request) error {
			recordedUI, recordedNative = nil, nil // a retried transaction starts over
			var rs [][]byte
			var err error
			if len(exact[strings.ToLower(githubPublicRepo)]) > 0 {
				rs, err = q.db().DeliveryReleasePayloads(q.ctx())
			} else {
				rs, err = q.db().DeliveryUIReleasePayloads(q.ctx())
			}
			for _, r := range rs {
				var x contract.DeliveryRelease
				if json.Unmarshal(r, &x) != nil {
					continue
				}
				release := ghRelease{Tag: x.Tag, Target: x.Target, Published: x.Published}
				if uiOnlyRelease(x.Tag) {
					recordedUI = append(recordedUI, release)
				} else if releaseVersionRe.MatchString(releaseVersionOf(x.Tag)) {
					recordedNative = append(recordedNative, release)
				}
			}
			return err
		}); rerr != nil {
			recordedUI, recordedNative = nil, nil
			log.Printf("delivery: recorded UI releases unread: %v", rerr)
			err = rerr
		}
	}
	now := time.Now().UTC()
	deliveryMu.Lock()
	prev := deliveryLast
	// Keyless reads share GitHub's 60 an hour per address: a keyless repository is read at most every 6 minutes even
	// while keyed ones are read every minute; between its reads it keeps its last items.
	readKeyless := deliveryKeylessDue(now, deliveryKeylessAt)
	if readKeyless {
		deliveryKeylessAt = now
	}
	deliveryMu.Unlock()
	preflight.End(err)
	repos, counts, failed := map[string]*deliveryRepo{}, map[string]map[string]int64{}, 0
	repoCtx, repositories := deliverySpan(ctx, "repositories")
	var repoErr error
	// Repository reads are independent. Keep each repository's requests serial so a refusal still stops its reads.
	type collection struct {
		repo  *deliveryRepo
		fresh bool
	}
	results, errs := parallel(len(targets), 3, func(i int) (collection, error) {
		key := targets[i]
		t := byKey[key]
		var replyAt, openReadAt, openStartedAt, closedReplyAt, closedReadAt, closedStartedAt time.Time
		// One span per repository; everything under it, database blocks too, carries the repository's name.
		repoCtx, turn := deliverySpan(obs.WithLabels(repoCtx, "fleet.repo", t.slug), "repo")
		defer turn.End(nil)
		pollCtx := forgePollContext(repoCtx, t.host, t.slug)
		retain := func(err error) (collection, error) {
			r := &deliveryRepo{projects: t.projects, problem: t.slug + ": " + err.Error(), checkedAt: time.Now().UTC()}
			if p := prev.repos[key]; p != nil {
				r.items, r.landing, r.delivered, r.ci, r.gitLabInstalls = p.items, p.landing, p.delivered, p.ci, p.gitLabInstalls
			}
			return collection{repo: r}, err
		}
		if t.provider == "gitlab" {
			var gl glRepo
			var err error
			projParam := url.PathEscape(t.slug)
			for _, r := range []struct {
				tool string
				into any
			}{
				{"mrs_open", &gl.open},
				{"mrs_merged", &gl.merged},
				{"pipelines_running", &gl.running},
				{"pipelines_pending", &gl.pending},
				{"pipelines_failed", &gl.failed},
				{"releases", &gl.releases},
			} {
				var body []byte
				readCtx := pollCtx
				if r.tool == "mrs_open" {
					readCtx = context.WithValue(readCtx, forgeStartedAtKey{}, &openStartedAt)
					readCtx = context.WithValue(readCtx, forgeReadAtKey{}, &replyAt)
				} else if r.tool == "mrs_merged" {
					readCtx = context.WithValue(readCtx, forgeStartedAtKey{}, &closedStartedAt)
					readCtx = context.WithValue(readCtx, forgeReadAtKey{}, &closedReplyAt)
				}
				if body, err = gitlabRead(readCtx, a, t.projects[0], t.host, t.owner, t.repoConn, r.tool, map[string]string{"project_id": projParam}); err == nil {
					if r.tool == "mrs_open" {
						gl.openReadAt = replyAt
					} else if r.tool == "mrs_merged" {
						gl.mergedReadAt = closedReplyAt
					}
					err = json.Unmarshal(body, r.into)
				}
				if err != nil {
					break
				}
			}
			deliveryCIWorkerPass(pollCtx, a, contract.RepoRef{Provider: t.provider, Host: t.host, Slug: t.slug}, t.projects, nil, func(ctx context.Context, project, tool string, args map[string]string) ([]byte, error) {
				args["project_id"] = projParam
				return gitlabRead(ctx, a, project, t.host, t.owner, t.gitLabScopes[project].connection, tool, args)
			})

			if err != nil {
				return retain(err)
			}
			observedAt := time.Now().UTC()
			its, merged := gitlabDeliveryStages(t.projects[0], t.host, t.slug, gl, now)
			r := &deliveryRepo{projects: t.projects, items: its, delivered: merged, ci: gitLabDeliveryFacts(gl, observedAt), checkedAt: observedAt}
			r.ci.OpenListStartedAt = openStartedAt
			r.ci.ClosedListStartedAt = closedStartedAt
			r.ci.ReadProject = t.projects[0]
			for _, mr := range gl.open {
				r.gcOpen = append(r.gcOpen, publishingGCObserveGitLab(contract.RepoRef{Provider: t.provider, Host: t.host, Slug: t.slug}, mr, gl))
			}
			if len(t.gitLabScopes) == 0 {
				return collection{repo: r, fresh: true}, nil
			}
			r.gitLabInstalls = map[string]map[string]*gitLabInstallation{}
			for _, project := range t.projects {
				scope, configured := t.gitLabScopes[project]
				if !configured {
					continue
				}
				read := func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
					args["project_id"] = projParam
					return gitlabRead(ctx, a, project, t.host, t.owner, scope.connection, tool, args)
				}
				for _, change := range exact[key] {
					if change.project == project && !slices.Contains(scope.linked, change.number) {
						scope.linked = append(scope.linked, change.number)
					}
				}
				linkedHeads := map[int64]linkedHead{}
				extra := readLinkedGitLabRequests(pollCtx, read, t.host, t.slug, scope.linked, scope.blockers, r.delivered, r.ci.Changes, linkedHeads, project != r.ci.ReadProject)
				if r.ci.LinkedHeads == nil {
					r.ci.LinkedHeads = map[string]linkedHead{}
				}
				for id, observation := range linkedHeads {
					r.ci.LinkedHeads[fmt.Sprintf("%s|%d", project, id)] = observation
				}
				r.delivered = append(r.delivered, extra...)
				for _, pr := range extra {
					if pr.Stage == "closed" { // a linked request read as closed after the open list: closed without merge
						if r.ci.ClosedUnmerged == nil {
							r.ci.ClosedUnmerged = map[int64]string{}
						}
						if r.ci.LinkedClosed == nil {
							r.ci.LinkedClosed = map[string]linkedClosure{}
						}
						r.ci.LinkedClosed[fmt.Sprintf("%s|%d", project, pr.Number)] = linkedClosure{StartedAt: pr.linkedStartedAt, ReadAt: pr.linkedReadAt, Project: project}
					}
				}
				if err := markGitLabRebasedPatches(pollCtx, read, t.host, t.slug, scope.published, r.delivered); err != nil {
					log.Printf("delivery %s rebased merge patch for %s: %v", t.slug, project, err)
				}
				if scope.deployment == nil {
					continue
				}
				candidates, err := gitLabInstallationCandidates(pollCtx, a, project, r.delivered)
				if err == nil {
					r.gitLabInstalls[project], err = observeGitLabInstallation(pollCtx, read, *scope.deployment, scope.branch, candidates, gitLabHealthSHA)
				}
				if err != nil {
					log.Printf("delivery %s GitLab installation for %s: %v", t.slug, project, err)
				}
			}
			return collection{repo: r, fresh: true}, nil
		}
		if !keyedRepo[key] && !readKeyless {
			if p := prev.repos[key]; p != nil {
				r := *p
				r.projects = t.projects
				r.gcOpen = nil
				r.releaseCovered = nil
				return collection{repo: &r}, nil
			}
		}
		var g ghRepo
		var active, queued, finished, queueDone struct {
			Runs []ghRun `json:"workflow_runs"`
		}
		var err error
		for _, r := range []struct {
			tool string
			into any
		}{{"pulls_open", &g.open}, {"pulls_closed", &g.closed}, {"runs_in_progress", &active}, {"runs_queued", &queued}, {"releases", &g.releases}} {
			var body []byte
			readCtx := pollCtx
			if r.tool == "pulls_open" {
				readCtx = context.WithValue(readCtx, forgeStartedAtKey{}, &openStartedAt)
				readCtx = context.WithValue(readCtx, forgeReadAtKey{}, &replyAt)
			} else if r.tool == "pulls_closed" {
				readCtx = context.WithValue(readCtx, forgeStartedAtKey{}, &closedStartedAt)
				readCtx = context.WithValue(readCtx, forgeReadAtKey{}, &closedReplyAt)
			}
			// The read is made for the first project listing the repository (its token's access check).
			if body, _, err = githubRead(readCtx, a, t.projects[0], r.tool, map[string]string{"owner": t.owner, "repo": t.repo}); err == nil {
				if r.tool == "pulls_open" {
					openReadAt = replyAt
				} else if r.tool == "pulls_closed" {
					closedReadAt = closedReplyAt
				}
				err = json.Unmarshal(body, r.into)
			}
			if err != nil {
				break // the rest would be thrown away, and a rate limit only grows with more reads
			}
		}
		readRecovery := func(ctx context.Context, project, tool string, args map[string]string) ([]byte, error) {
			args["owner"], args["repo"] = t.owner, t.repo
			return githubReadKeyed(ctx, a, project, tool, args)
		}
		recoveryRef := contract.RepoRef{Provider: t.provider, Host: t.host, Slug: t.slug}

		name := t.owner + "/" + t.repo
		if err != nil {
			// The last good items of this repository stand; it records no sample this pass (a gap, not a dip).
			deliveryCIWorkerPass(pollCtx, a, recoveryRef, t.projects, nil, readRecovery)
			return retain(err)
		}
		// Failed checks: the latest finished pull_request runs, through the key only (never the keyless budget) and not
		// required: a connection that does not grant runs_completed_pr leaves failed checks unseen, not the repository.
		if keyedRepo[key] {
			if body, ferr := githubReadKeyed(pollCtx, a, t.projects[0], "runs_completed_pr", map[string]string{"owner": t.owner, "repo": t.repo}); ferr == nil {
				if uerr := json.Unmarshal(body, &finished); uerr != nil {
					log.Printf("delivery %s: failed checks unreadable: %v", name, uerr)
				}
			} else {
				log.Printf("delivery %s: failed checks unread: %v", name, ferr)
			}
			// Removed from the merge queue: the latest finished merge_group runs, the same way (runs_completed_mq).
			if body, ferr := githubReadKeyed(pollCtx, a, t.projects[0], "runs_completed_mq", map[string]string{"owner": t.owner, "repo": t.repo}); ferr == nil {
				if uerr := json.Unmarshal(body, &queueDone); uerr != nil {
					log.Printf("delivery %s: failed queue checks unreadable: %v", name, uerr)
				}
			} else {
				log.Printf("delivery %s: failed queue checks unread: %v", name, ferr)
			}
		}
		openList := g.open
		supplementGitHubPulls(pollCtx, a, &g, exact[key], t.owner, t.repo)
		g.runs, g.finished, g.queueDone = append(active.Runs, queued.Runs...), finished.Runs, queueDone.Runs
		observedAt := time.Now().UTC()
		if strings.EqualFold(name, githubPublicRepo) {
			g.releases = withReleases(g.releases, recordedUI)
			pinsCtx, pins := deliverySpan(repoCtx, "pins")
			pinsErr := pinsPass(pinsCtx, a, g.open)
			if pinsErr != nil {
				log.Printf("pins proposal question: %v", pinsErr)
			}
			if watchErr := pinsWatchPass(pinsCtx, a, g.closed); watchErr != nil {
				log.Printf("pins watch: %v", watchErr)
				pinsErr = watchErr
			}
			pinsViewPass(pinsCtx, a, g.open, g.closed)
			pins.End(pinsErr)
		}
		its, l, merged := deliveryStagesWithMerged(t.projects[0], name, g, rollout, now)
		var queue []int64
		for _, item := range its {
			if item.Stage == contract.DeliveryStageMqCi {
				queue = append(queue, item.Number)
			}
		}
		facts := githubDeliveryFacts(g, openList, observedAt)
		queue = append(queue, facts.QueuedGroups...)
		deliveryCIWorkerPass(pollCtx, a, recoveryRef, t.projects, queue, readRecovery)
		if strings.EqualFold(name, githubPublicRepo) {
			var err error
			merged, err = supplementFleetTaskMerges(repoCtx, a, t.projects, merged, rollout)
			if err != nil {
				log.Printf("delivery %s task merge history: %v", name, err)
			}
			exactNative := map[int64]string{}
			for _, change := range exact[key] {
				exactNative[change.number] = change.project
			}
			if err := qualifyFleetTaskDeliveries(repoCtx, a, t.projects, merged, rollout, exactNative); err != nil {
				log.Printf("delivery %s task qualification: %v", name, err)
			}
			releases := append(slices.Clone(g.releases), recordedNative...)
			for i := range merged {
				pr := &merged[i]
				project, exact := exactNative[pr.Number]
				if !exact || uiOnlyRelease(pr.Release) {
					continue
				}
				if err := fleetInstallationFromVersions(pollCtx, a, project, pr, rollout, releases); err != nil {
					log.Printf("delivery %s task installation for PR %d: %v", name, pr.Number, err)
				}
			}
		}
		if strings.EqualFold(name, githubPublicRepo) {
			if err := observeMinorUIInstalledFiles(pollCtx, a, merged); err != nil {
				log.Printf("delivery %s installed PR files: %v", name, err)
			}
		}
		facts.OpenListReadAt = openReadAt
		facts.OpenListStartedAt = openStartedAt
		facts.ClosedListReadAt = closedReadAt
		facts.ClosedListStartedAt = closedStartedAt
		facts.ReadProject = t.projects[0]
		r := &deliveryRepo{projects: t.projects, items: its, landing: l, delivered: merged, ci: facts, checkedAt: observedAt}
		if strings.EqualFold(name, githubPublicRepo) {
			r.releaseCovered = observeFleetReleaseCoverage(pollCtx, a, t.projects, g)
		}
		for _, pr := range g.open {
			r.gcOpen = append(r.gcOpen, publishingGCObserveGitHub(contract.RepoRef{Provider: t.provider, Host: t.host, Slug: t.slug}, pr, g))
		}
		return collection{repo: r, fresh: true}, nil
	})
	for i, result := range results {
		key := targets[i]
		repos[key] = result.repo
		if err := errs[i]; err != nil {
			failed++
			repoErr = err
		}
		if !result.fresh {
			continue
		}
		c := map[string]int64{}
		for _, s := range contract.DeliveryStageValues {
			c[string(s)] = 0
		}
		for _, it := range result.repo.items {
			c[string(it.Stage)]++
		}
		t := byKey[key]
		counts[t.projects[0]+" "+t.slug] = c
	}
	repositories.End(repoErr)
	next := deliveryState{source: contract.DeliverySourcePublic, repos: repos, refreshedAt: ptr(now.Format(time.RFC3339))}
	if keyed {
		next.source = contract.DeliverySourceKey
	}
	if failed == len(targets) && len(targets) > 0 && prev.refreshedAt != nil {
		next.refreshedAt = prev.refreshedAt // nothing new was read: the age shows how old the items are
	}
	// Persist the observation even when an optional delivery-state notification
	// fails. Problems, authority and GC use the committed observations below.
	err = publishDeliveryProjection(ctx, a, &next, counts, now)
	if err != nil {
		log.Printf("delivery snapshot: %v", err)
	} else if err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := observeDeliveryProblems(q, next); err != nil {
			return err
		}
		return reconcileDeliveryAuthority(q)
	}); err != nil {
		log.Printf("delivery authority reconciliation: %v", err)
	}
	if err == nil {
		gcCtx, gc := deliverySpan(ctx, "publishing-gc")
		gcErr := enqueuePublishingGC(gcCtx, a, next, now, publishingGCRead)
		gc.End(gcErr)
		if gcErr != nil {
			log.Printf("delivery publishing GC: %v", gcErr)
		}
	}
	return nil
}

// snapshotDeliveredPRs returns the latest cached delivered pull requests without reading GitHub.
func snapshotDeliveredPRs() []deliveryMergedPR {
	deliveryMu.Lock()
	defer deliveryMu.Unlock()
	var out []deliveryMergedPR
	for _, r := range deliveryLast.repos {
		for _, pr := range r.delivered {
			if pr.Delivered {
				out = append(out, pr)
			}
		}
	}
	return out
}

// deliveryStagesWithMerged classifies the pull requests using the observed Fleet rollout.
// landing counts the pull requests with auto-merge on or in the merge queue.
func deliveryStagesWithMerged(project, repo string, g ghRepo, rollout taskDeliveryRollout, now time.Time) ([]contract.DeliveryItem, int64, []deliveryMergedPR) {
	item := func(p ghPull, s contract.DeliveryStage, since string) contract.DeliveryItem {
		prov := string(contract.PublishingProviderGithub)
		kind := string(contract.PublishingKindPullRequest)
		host := "github.com"
		auto := p.AutoMerge != nil
		it := contract.DeliveryItem{
			ProjectId:        project,
			Repo:             repo,
			Number:           p.Number,
			Title:            p.Title,
			Url:              p.URL,
			Stage:            s,
			Since:            since,
			Provider:         &prov,
			Host:             &host,
			Kind:             &kind,
			Branch:           optStr(p.Head.Ref),
			BaseBranch:       optStr(p.Base.Ref),
			HeadSha:          optStr(p.Head.SHA),
			IsDraft:          ptr(p.Draft),
			AutoMergeEnabled: ptr(auto),
		}
		if p.AutoMerge != nil {
			if mm := ghPullAutoMergeMethod(p.AutoMerge); mm != "" {
				it.MergeMethod = optStr(mm)
			}
		}
		if p.CreatedAt != "" {
			it.Opened = &p.CreatedAt
		}
		it.Merged = p.MergedAt
		return it
	}
	// The latest finished pull_request run per head commit and workflow: a head whose latest run of any workflow failed
	// has failed checks (one workflow passing later does not hide another's failure); since is the latest such failure.
	latest := latestRunPerWorkflow(g.finished)
	failedAt, headFrom, checkedAt := map[string]string{}, map[string]string{}, map[string]string{}
	for k, r := range latest {
		if ghWorkflowFailed(r) && r.UpdatedAt > failedAt[k.sha] {
			failedAt[k.sha] = r.UpdatedAt
		}
		checkedAt[k.sha] = max(checkedAt[k.sha], r.UpdatedAt)
	}
	// When a head was first checked: a head first checked after a queue failure is a new commit, the fix.
	for _, r := range g.finished {
		if r.Event == "pull_request" && r.CreatedAt != "" && (headFrom[r.HeadSHA] == "" || r.CreatedAt < headFrom[r.HeadSHA]) {
			headFrom[r.HeadSHA] = r.CreatedAt
		}
	}
	// The latest finished merge_group run per pull request (queue branch pr-<n>-) and workflow: a failure there removed it
	// from the queue, and another workflow of the group passing later does not hide it. Cancelled runs are left out: the
	// queue cancels a group when an entry ahead fails and starts it again. Both reads hold the latest 100 runs, so a
	// failure older than those is no longer seen.
	type queueRun struct {
		pr       int64
		workflow int64
	}
	queueLatest := map[queueRun]ghRun{}
	for _, r := range g.queueDone {
		m := queueBranch.FindStringSubmatch(r.Branch)
		if r.Event != "merge_group" || m == nil || r.Conclusion == "cancelled" || r.Conclusion == "skipped" {
			continue
		}
		n, _ := strconv.ParseInt(m[1], 10, 64)
		if k := (queueRun{n, r.Workflow}); queueLatest[k].UpdatedAt < r.UpdatedAt {
			queueLatest[k] = r
		}
	}
	// queueFailedAt: when the latest failure ended (the stage's since); queueFailedFrom: when that group started, so a
	// failure of a group started before a new head was pushed belongs to the old head.
	queueFailedAt, queueFailedFrom := map[int64]string{}, map[int64]string{}
	for k, r := range queueLatest {
		if (r.Conclusion == "failure" || r.Conclusion == "timed_out") && r.UpdatedAt > queueFailedAt[k.pr] {
			queueFailedAt[k.pr], queueFailedFrom[k.pr] = r.UpdatedAt, cmp.Or(r.CreatedAt, r.UpdatedAt)
		}
	}
	// The earliest active run per pull request: pull_request runs by head commit, merge_group runs by queue branch.
	type run struct{ at, status string }
	prRun, mqRun := map[string]run{}, map[int64]run{}
	for _, r := range g.runs {
		if r.Event == "pull_request" {
			if o, ok := prRun[r.HeadSHA]; !ok || r.CreatedAt < o.at {
				prRun[r.HeadSHA] = run{r.CreatedAt, r.Status}
			}
		}
		if m := queueBranch.FindStringSubmatch(r.Branch); r.Event == "merge_group" && m != nil {
			n, _ := strconv.ParseInt(m[1], 10, 64)
			o, ok := mqRun[n]
			// One running run makes the entry "in merge-queue CI"; only queued runs leave it waiting for a runner.
			if !ok || r.Status == "in_progress" && o.status != "in_progress" || r.Status == o.status && r.CreatedAt < o.at {
				mqRun[n] = run{r.CreatedAt, r.Status}
			}
		}
	}
	var out []contract.DeliveryItem
	var landing int64
	for _, p := range g.open {
		if r, ok := mqRun[p.Number]; ok {
			landing++
			if r.status == "in_progress" {
				out = append(out, item(p, contract.DeliveryStageMqCi, r.at))
			} else {
				out = append(out, item(p, contract.DeliveryStageMqWait, r.at))
			}
			continue
		}
		if p.AutoMerge != nil {
			landing++
		}
		if r, ok := prRun[p.Head.SHA]; ok {
			out = append(out, item(p, contract.DeliveryStagePrCi, r.at))
		} else if at, ok := failedAt[p.Head.SHA]; ok {
			it := item(p, contract.DeliveryStagePrFailed, at)
			it.StoppedCiSince = &at
			out = append(out, it)
		} else if at, ok := queueFailedAt[p.Number]; ok && p.AutoMerge == nil && headFrom[p.Head.SHA] < queueFailedFrom[p.Number] {
			// Removed from the queue and not set to enter it again, and its head is no newer: it waits on a person.
			out = append(out, item(p, contract.DeliveryStageMqFailed, at))
		} else if p.AutoMerge != nil {
			// Waiting to enter the queue since its head's checks finished or its last queue failure, as far as the reads
			// know (else since it opened): an early alarm on a long wait, never one a comment resets.
			out = append(out, item(p, contract.DeliveryStageMqWait, max(p.CreatedAt, checkedAt[p.Head.SHA], queueFailedAt[p.Number])))
		} else {
			out = append(out, item(p, contract.DeliveryStagePrOpen, p.CreatedAt))
		}
	}
	// Releases: v<version> and, in the fleet repository whose site serves the UI, ui-<backend>-v<UI version> tags
	// (release.yml cuts a UI-only release instead of a v* one when only the web app changed since the last release; both
	// share one version sequence), oldest first, each with the merge time of its target commit; a release whose target is
	// not among the merged pull requests read is left out.
	fleetRepo := strings.EqualFold(repo, githubPublicRepo)
	mergedAt := map[string]string{}
	for _, p := range g.closed {
		if p.MergedAt != nil {
			mergedAt[p.MergeSHA] = *p.MergedAt
		}
	}
	type rel struct {
		tag, covers, published, target string
	}
	var rels []rel
	for _, r := range g.releases {
		uiOnly := fleetRepo && uiOnlyRelease(r.Tag)
		if r.Draft || r.Published == "" || !uiOnly && !strings.HasPrefix(r.Tag, "v") {
			continue
		}
		c := mergedAt[r.Target]
		if c == "" {
			continue // the target's merge time is unknown: guessing it could claim merges the release lacks
		}
		rels = append(rels, rel{r.Tag, c, r.Published, r.Target})
	}
	sort.Slice(rels, func(i, j int) bool { return rels[i].published < rels[j].published })
	day := now.Add(-24 * time.Hour).Format(time.RFC3339)
	var merged []deliveryMergedPR
	for _, p := range g.closed {
		if p.MergedAt == nil {
			merged = append(merged, deliveryMergedPR{Repo: repo, Number: p.Number, URL: p.URL,
				Branch: p.Head.Ref, HeadSHA: p.Head.SHA, Stage: "closed", ClosedAt: deliveryTimestamp(p.ClosedAt)})
			continue
		}
		m := *p.MergedAt
		dm := deliveryMergedPR{
			Repo:      repo,
			Number:    p.Number,
			Title:     p.Title,
			Body:      p.Body,
			URL:       p.URL,
			Branch:    p.Head.Ref,
			HeadSHA:   p.Head.SHA,
			MergeSHA:  p.MergeSHA,
			OpenedAt:  deliveryTimestamp(p.CreatedAt),
			MergedAt:  deliveryTimestamp(m),
			ownedHead: strings.EqualFold(p.Head.Repo.FullName, repo),
			AtOnce:    p.releasesAtOnce(),
		}
		// Fleet releases and installs only its own repository: in another one (an external project's repository, whose v*
		// tags no Fleet host installs) and in one without releases a merge is the last stage, listed for a day like Installed.
		if len(rels) == 0 || !fleetRepo {
			dm.Stage = string(contract.DeliveryStageMerged)
			dm.DeliveredAt = m
			dm.Delivered = !fleetRepo
			merged = append(merged, dm)
			if m >= day {
				out = append(out, item(p, contract.DeliveryStageMerged, m))
			}
			continue
		}
		var r *rel
		for i := range rels {
			if rels[i].covers >= m {
				r = &rels[i]
				break
			}
		}
		if r == nil {
			dm.Stage = string(contract.DeliveryStageReleasing)
			out = append(out, item(p, contract.DeliveryStageReleasing, m))
			merged = append(merged, dm)
			continue
		}
		dm.Release, dm.ReleaseTarget = r.tag, r.target
		dm.Stage = string(contract.DeliveryStageInstalling)
		if len(rollout.installation(r.tag)) != 0 {
			dm.Stage = string(contract.DeliveryStageInstalled)
			dm.DeliveredAt = r.published
			dm.Delivered = true
		}

		// Keep the display's live-host scope separate from the durable task's required observations.
		if !rollout.displayedInstallation(r.tag) {
			it := item(p, contract.DeliveryStageInstalling, r.published)
			it.Release = &r.tag
			out = append(out, it)
		} else if m >= day && m >= rels[0].covers {
			it := item(p, contract.DeliveryStageInstalled, r.published)
			it.Release = &r.tag
			out = append(out, it)
		}
		merged = append(merged, dm)
	}
	return out, landing, merged
}

// withReleases: read plus the recorded releases it lacks (by tag), only those published since the oldest one read: an
// older one would reach back past the native releases read and claim merges a release not read delivered.
func withReleases(read, recorded []ghRelease) []ghRelease {
	out := slices.Clone(read)
	oldest := ""
	for _, r := range read {
		if r.Published != "" && (oldest == "" || r.Published < oldest) {
			oldest = r.Published
		}
	}
	for _, r := range recorded {
		if oldest != "" && r.Published >= oldest && !slices.ContainsFunc(out, func(x ghRelease) bool { return x.Tag == r.Tag }) {
			out = append(out, r)
		}
	}
	return out
}

// liveHostVersions returns the live always-on executor versions for the release card.
func liveHostVersions(q *Request) ([]string, error) {
	var rollout taskDeliveryRollout
	err := rollout.observeHosts(q)
	return rollout.liveVersions, err
}

// projectRepoSpecs: a project's configured repositories with forge/host metadata.
func projectRepoSpecs(q *Request, id string) []projectRepo {
	var settings struct {
		Repos []projectRepo `json:"repos"`
	}
	jsonRoundTrip(projectSettingsOf(q, id), &settings)
	return settings.Repos
}

type glMRPipeline struct {
	ProjectID int64  `json:"project_id"`
	ID        int64  `json:"id,omitempty"`
	Status    string `json:"status"`
	SHA       string `json:"sha"`
	UpdatedAt string `json:"updated_at"`
}
type glMR struct {
	State                     string        `json:"state"`
	DetailedMergeStatus       string        `json:"detailed_merge_status"`
	IID                       int64         `json:"iid"`
	Title                     string        `json:"title"`
	Description               string        `json:"description"`
	WebURL                    string        `json:"web_url"`
	Draft                     bool          `json:"draft"`
	WorkInProgress            bool          `json:"work_in_progress"`
	CreatedAt                 string        `json:"created_at"`
	UpdatedAt                 string        `json:"updated_at"`
	ClosedAt                  string        `json:"closed_at"`
	MergedAt                  *string       `json:"merged_at"`
	MergeCommitSHA            string        `json:"merge_commit_sha"`
	SquashCommitSHA           string        `json:"squash_commit_sha"`
	SHA                       string        `json:"sha"`
	SourceBranch              string        `json:"source_branch"`
	SourceProjectID           int64         `json:"source_project_id"`
	TargetProjectID           int64         `json:"target_project_id"`
	TargetBranch              string        `json:"target_branch"`
	MergeWhenPipelineSucceeds bool          `json:"merge_when_pipeline_succeeds"`
	HasConflicts              bool          `json:"has_conflicts"`
	Labels                    []string      `json:"labels"`
	HeadPipeline              *glMRPipeline `json:"head_pipeline"`
}
type glPipeline struct {
	ID        int64  `json:"id"`
	Status    string `json:"status"`
	SHA       string `json:"sha"`
	Ref       string `json:"ref"`
	UpdatedAt string `json:"updated_at"`
}
type glRelease struct {
	TagName    string `json:"tag_name"`
	ReleasedAt string `json:"released_at"`
}
type glRepo struct {
	open, merged             []glMR
	openReadAt, mergedReadAt time.Time
	running, pending, failed []glPipeline
	releases                 []glRelease
}

// gitlabDeliveryStages records forge stages. A task in a project with GitLab
// CI deployment also needs the project's installation observation.
func gitlabDeliveryStages(project, host, repo string, g glRepo, now time.Time) ([]contract.DeliveryItem, []deliveryMergedPR) {
	items := []contract.DeliveryItem{}
	delivered := []deliveryMergedPR{}
	prov := string(contract.PublishingProviderGitlab)
	kind := string(contract.PublishingKindMergeRequest)
	mkItem := func(m glMR, st contract.DeliveryStage, since string) contract.DeliveryItem {
		isDraft := m.Draft || m.WorkInProgress
		it := contract.DeliveryItem{
			ProjectId:        project,
			Repo:             repo,
			Number:           m.IID,
			Title:            m.Title,
			Url:              m.WebURL,
			Stage:            st,
			Since:            since,
			Provider:         &prov,
			Host:             &host,
			Kind:             &kind,
			Branch:           optStr(m.SourceBranch),
			BaseBranch:       optStr(m.TargetBranch),
			HeadSha:          optStr(m.SHA),
			IsDraft:          ptr(isDraft),
			AutoMergeEnabled: ptr(m.MergeWhenPipelineSucceeds),
		}
		if m.CreatedAt != "" {
			it.Opened = &m.CreatedAt
		}
		it.Merged = m.MergedAt
		return it
	}
	pipeBySHA := map[string]glPipeline{}
	for _, list := range [][]glPipeline{g.failed, g.pending, g.running} {
		for _, p := range list {
			if prev, ok := pipeBySHA[p.SHA]; !ok || p.UpdatedAt > prev.UpdatedAt {
				pipeBySHA[p.SHA] = p
			}
		}
	}
	for _, m := range g.open {
		st := contract.DeliveryStagePrOpen
		since := m.CreatedAt
		if since == "" {
			since = m.UpdatedAt
		}
		pStatus := ""
		pSince := ""
		if p, ok := pipeBySHA[m.SHA]; ok {
			pStatus, pSince = p.Status, p.UpdatedAt
		}
		if m.HeadPipeline != nil && m.HeadPipeline.SHA == m.SHA && m.HeadPipeline.UpdatedAt >= pSince {
			pStatus, pSince = m.HeadPipeline.Status, m.HeadPipeline.UpdatedAt
		}
		switch pStatus {
		case "running", "pending":
			if m.MergeWhenPipelineSucceeds {
				st = contract.DeliveryStageMqCi
			} else {
				st = contract.DeliveryStagePrCi
			}
			if pSince != "" {
				since = pSince
			}
		case "failed", "canceled":
			st = contract.DeliveryStagePrFailed
			since = deliveryTimestamp(pSince)
		default:
			if m.MergeWhenPipelineSucceeds {
				st = contract.DeliveryStageMqWait
			}
		}
		var stoppedCI *string
		if (pStatus == "failed" || pStatus == "canceled") && validCommitSHA(m.SHA) {
			stoppedCI = optStr(deliveryTimestamp(pSince))
		}
		if gitLabNeedsRebase(m.DetailedMergeStatus) && !contract.GitLabQueueWaits(slices.Contains(m.Labels, contract.GitLabMergeQueueLabel), m.DetailedMergeStatus, m.HasConflicts) {
			st = contract.DeliveryStagePrFailed
			since = firstString(m.UpdatedAt, since)
		}
		if m.DetailedMergeStatus != "" || m.HasConflicts {
			readAt := g.openReadAt
			if readAt.IsZero() {
				readAt = now
			}
			obs := forgeBaseState("gitlab", "", m.DetailedMergeStatus, m.HasConflicts, m.SHA, readAt)
			recordDeliveryBaseObservation(project, "gitlab", host, repo, m.IID, m.SourceBranch, m.TargetBranch, obs)
		}
		it := mkItem(m, st, since)
		it.StoppedCiSince = stoppedCI
		items = append(items, it)
	}
	for _, m := range g.merged {
		mergedAt := deliveryTimestamp(deref(m.MergedAt))
		if at, err := time.Parse(time.RFC3339, mergedAt); err == nil && !at.Before(now.Add(-24*time.Hour)) {
			items = append(items, mkItem(m, contract.DeliveryStageMerged, mergedAt))
		}
		explicitMergeSHA := firstString(m.MergeCommitSHA, m.SquashCommitSHA)
		mergeSHA := firstString(explicitMergeSHA, m.SHA)
		delivered = append(delivered, deliveryMergedPR{
			Repo:             repo,
			Number:           m.IID,
			Title:            m.Title,
			Body:             m.Description,
			URL:              m.WebURL,
			Branch:           m.SourceBranch,
			HeadSHA:          m.SHA,
			MergeSHA:         mergeSHA,
			OpenedAt:         deliveryTimestamp(m.CreatedAt),
			MergedAt:         mergedAt,
			Stage:            string(contract.DeliveryStageMerged),
			DeliveredAt:      mergedAt,
			Delivered:        mergedAt != "",
			gitLabExactMerge: (explicitMergeSHA != "" || m.State == "merged") && validCommitSHA(mergeSHA),
			gitLabTarget:     m.TargetBranch,
			gitLabSource:     m.SourceProjectID,
			ownedHead:        m.SourceProjectID > 0 && m.SourceProjectID == m.TargetProjectID,
		})
	}
	return items, delivered
}

// deliveryTimestamp normalizes forge timestamps without inventing a boundary.
func deliveryTimestamp(value string) string {
	at, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return ""
	}
	return at.UTC().Format(time.RFC3339Nano)
}

// installed: every host runs version or newer (1.261112.31 compares part by part); no host known is not installed.
func installed(version string, hosts []string) bool {
	for _, h := range hosts {
		if versionLess(h, version) {
			return false
		}
	}
	return len(hosts) > 0
}

func versionLess(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(x) && i < len(y); i++ {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m < n
		}
	}
	return len(x) < len(y)
}

// buildDeliverySampleAdds prepares this read's counts (one delivery_sample row per repository) for atomic
// insertion with the snapshot and for the in-memory projection.
func buildDeliverySampleAdds(counts map[string]map[string]int64, now time.Time) ([]db.DeliverySampleAddParams, []contract.DeliverySample) {
	if len(counts) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	adds := make([]db.DeliverySampleAddParams, 0, len(keys))
	out := make([]contract.DeliverySample, 0, len(keys))
	atStr := now.UTC().Format(time.RFC3339)
	for _, k := range keys { // per "<first project> <owner/repo>": one sample per repository
		c := counts[k]
		p, repo, _ := strings.Cut(k, " ")
		repoCopy := repo
		adds = append(adds, db.DeliverySampleAddParams{ProjectID: p, Repo: &repoCopy, At: now, Payload: jsonBytes(c)})
		s := contract.DeliverySample{At: atStr, ProjectId: p, Counts: c}
		if repoCopy != "" {
			s.Repo = &repoCopy
		}
		out = append(out, s)
	}
	return adds, out
}

func loadDeliverySamples(q *Request, since time.Time) ([]contract.DeliverySample, error) {
	rs, err := q.db().DeliverySamples(q.ctx(), since)
	if err != nil {
		return nil, err
	}
	out := make([]contract.DeliverySample, 0, len(rs))
	for _, r := range rs {
		var counts map[string]int64
		if json.Unmarshal(r.Payload, &counts) != nil {
			continue
		}
		s := contract.DeliverySample{At: r.At.UTC().Format(time.RFC3339), ProjectId: r.ProjectID, Counts: counts}
		if r.Repo != nil && *r.Repo != "" {
			s.Repo = r.Repo
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At < out[j].At })
	return out, nil
}

// deliveryKeylessDue reports whether keyless repositories are read again: FLEET_DELIVERY_KEYLESS_MS (6 minutes by
// default) since their last read. envMs already returns a duration.
func deliveryKeylessDue(now, last time.Time) bool {
	return now.Sub(last) >= envMs("FLEET_DELIVERY_KEYLESS_MS", 6*60*1000)
}

// Advance the observed state independently of the optional event. Serialize
// commits so a later pass cannot overwrite an unacknowledged comparison or
// interleave delivery_sample rows with delivery_snapshot.
func publishDeliveryProjection(ctx context.Context, a *App, next *deliveryState, counts map[string]map[string]int64, now time.Time) error {
	deliveryPublishMu.Lock()
	defer deliveryPublishMu.Unlock()
	var sampleAdds []db.DeliverySampleAddParams
	if !now.IsZero() {
		since := now.UTC().Truncate(time.Microsecond).Add(-24 * time.Hour)
		var newSamples []contract.DeliverySample
		sampleAdds, newSamples = buildDeliverySampleAdds(counts, now)
		samplesCtx, samplesSpan := deliverySpan(ctx, "samples")
		var existingSamples []contract.DeliverySample
		samplesErr := a.store.Read(samplesCtx, nil, func(q *Request) (err error) {
			existingSamples, err = loadDeliverySamples(q, since)
			return err
		})
		samplesSpan.End(samplesErr)
		if samplesErr != nil {
			log.Printf("delivery samples: %v", samplesErr)
		}
		samples := append(existingSamples, newSamples...)
		sort.Slice(samples, func(i, j int) bool { return samples[i].At < samples[j].At })
		next.samples = samples
		next.samplesSince = &since
	}
	deliveryMu.Lock()
	previous := deliveryLast
	baseline := previous
	retry := deliveryPendingNotification
	if retry != nil {
		baseline = retry.baseline
	}
	protectNewerDeliverySources(next, previous)
	// Event consumers must be able to read the new display as soon as a marker commits.
	deliveryLast = *next
	deliveryMu.Unlock()

	changed, warm := deliveryChangedProjects(baseline, *next)
	if retry != nil {
		for project := range retry.projects {
			changed[project] = true
		}
	}
	cold, coldErr := a.coldLinkedPublishingChanges(ctx, baseline, *next, changed, warm)
	for id := range cold {
		changed[id] = true
	}

	failed := &deliveryNotificationRetry{baseline: baseline, projects: changed}
	// Prepare snapshot JSON, stage diffs, and post-snapshot work outside GLOBAL.
	// deliveryPublishMu serializes all delivery_snapshot writes in this process.
	var stageChanges []db.DeliveryStageChangeParams
	if beforeRepos, ok, readErr := readDeliverySnapshotRepos(ctx, a); readErr != nil {
		deliveryMu.Lock()
		deliveryPendingNotification = failed
		deliveryMu.Unlock()
		return readErr
	} else if ok {
		stageChanges = deliveryStageChanges(beforeRepos, *next)
	}
	var initialPending *deliveryNotificationRetry
	if coldErr != nil {
		initialPending = failed
	}
	snapBytes := deliverySnapshotBytes(*next, initialPending)
	closedPRs, merges := deliverySnapshotClosedAndMerges(*next)
	mergesJSON := deduplicateSessionMerges(merges)

	saveAtomic := func(q *Request, payload []byte) error {
		if len(sampleAdds) > 0 {
			for _, add := range sampleAdds {
				if err := q.db().DeliverySampleAdd(q.ctx(), add); err != nil {
					return err
				}
			}
			if err := q.db().DeliverySamplePrune(q.ctx()); err != nil {
				return err
			}
		}
		if err := writeDeliveryStageChanges(q, stageChanges); err != nil {
			return err
		}
		if err := q.db().DeliverySnapshotPut(q.ctx(), payload); err != nil {
			return err
		}
		if err := releaseBotSubjects(q, "pr", closedPRs); err != nil {
			return err
		}
		if err := recordSessionMergesPayload(q, mergesJSON); err != nil {
			return err
		}
		return observeTaskDeliveries(q, next.repos)
	}

	var markerErr error
	var pending *deliveryNotificationRetry
	snapshotCtx, snapshot := deliverySpan(ctx, "snapshot")
	err := a.store.Write(snapshotCtx, nil, []string{GLOBAL}, func(q *Request) error {
		// Store.Write may retry the whole transaction.
		markerErr, pending = nil, nil
		if coldErr == nil && len(changed) > 0 {
			_, notify := deliverySpan(q.ctx(), "change-notification")
			markerErr = withSavepoint(q, func(sub *Request) error {
				return saveDeliveryMarkers(sub, next.refreshedAt, changed, cold, retry != nil)
			})
			notify.End(markerErr)
		}
		payload := snapBytes
		if coldErr != nil || markerErr != nil {
			pending = failed
			if initialPending == nil {
				payload = deliverySnapshotBytes(*next, pending)
			}
		}
		return saveAtomic(q, payload)
	})
	if markerErr != nil && err != nil {
		// A failed connection can leave the transaction unusable even after a
		// rollback to the savepoint. Try the primary snapshot on its own.
		pending = failed
		payload := deliverySnapshotBytes(*next, pending)
		err = a.store.Write(snapshotCtx, nil, []string{GLOBAL}, func(q *Request) error {
			return saveAtomic(q, payload)
		})
	}
	snapshot.End(err)
	if coldErr != nil {
		log.Printf("delivery cold linked publishing change: %v", coldErr)
	}
	if markerErr != nil {
		log.Printf("delivery state: %v", markerErr)
	}
	if err != nil {
		// Even a failed primary write must not consume the notification comparison.
		pending = failed
	}
	deliveryMu.Lock()
	deliveryPendingNotification = pending
	deliveryMu.Unlock()
	return err
}

func saveDeliveryMarkers(q *Request, refreshedAt *string, changed, cold map[string]bool, retrying bool) error {
	// A cold change or a retry may settle in the same second as a prior marker.
	preciseAt := time.Now().UTC().Format(time.RFC3339Nano)
	for id := range changed {
		at := refreshedAt
		if cold[id] || retrying {
			at = &preciseAt
		}
		if err := q.db().DeliveryStatePut(q.ctx(), db.DeliveryStatePutParams{ID: "delivery-state:" + id, ProjectID: id, RefreshedAt: at}); err != nil {
			return err
		}
	}
	return nil
}

func deliveryChangedProjects(prev, next deliveryState) (changed, warm map[string]bool) {
	changed = map[string]bool{}
	same := func(p, r *deliveryRepo) bool {
		return p.problem == r.problem && p.landing == r.landing && string(jsonBytes(p.items)) == string(jsonBytes(r.items))
	}
	for key, r := range next.repos {
		if p := prev.repos[key]; p == nil || !same(p, r) {
			for _, id := range r.projects {
				changed[id] = true
			}
		}
	}
	for key, p := range prev.repos { // a repository no longer read (grant revoked, removed from the project): its rows go
		if next.repos[key] == nil {
			for _, id := range p.projects {
				changed[id] = true
			}
		}
	}
	pubMu.Lock()
	warm = make(map[string]bool, len(pubRecords))
	for _, receipt := range pubRecords {
		warm[publishingRecordKey(receipt.ProjectId, receipt.PublishingRecord)] = true
		if !changed[receipt.ProjectId] && publishingStatusObservationChanged(prev, next, receipt) {
			changed[receipt.ProjectId] = true
		}
	}
	pubMu.Unlock()
	return changed, warm
}

// protectNewerDeliverySources runs under deliveryMu. An older overlapping read
// cannot replace newer source facts, including a complete empty open list.
func protectNewerDeliverySources(next *deliveryState, current deliveryState) {
	for key, prior := range current.repos {
		newer := next.repos[key]
		if prior == nil || newer == nil {
			continue
		}
		oldStart, newStart := prior.ci.OpenListStartedAt, newer.ci.OpenListStartedAt
		if !oldStart.IsZero() && (newStart.IsZero() || newStart.Before(oldStart)) {
			next.repos[key] = prior
		}
	}
}
