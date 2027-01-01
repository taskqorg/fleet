package main

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: docs/designs/fleet-delivery-pipeline.md: a task is delivered by its own merged change, once the last
// expected stage is proved. Risk: the task closes although another change was merged, or the deployment failed, is
// missing or was rolled back.
func TestDeliveredProof(t *testing.T) {
	// The turns after a published result, as TaskTurnsAfter reads them (T-FLT-1323): the admitted check could not be
	// done, and a later message turn of the same conversation, not admitted, did it.
	turn := func(outcome string, passed, exemptible bool) db.TaskTurnsAfterRow {
		return db.TaskTurnsAfterRow{SessionID: "publisher", State: "succeeded", Observation: "confirmed",
			Outcome: outcome, PassedCheck: passed, Exemptible: exemptible}
	}
	failed, passed := turn("failed", false, true), turn("succeeded", true, false)
	for name, c := range map[string]struct {
		tail []db.TaskTurnsAfterRow
		want bool
	}{
		"failed then proven": {[]db.TaskTurnsAfterRow{failed, turn("", false, false), passed}, false},
		"proven then failed": {[]db.TaskTurnsAfterRow{passed, failed}, true},
	} {
		if got := contradictedAfterCheck(c.tail, "publisher"); got != c.want {
			t.Errorf("%s: contradicted = %v", name, got)
		}
	}
	merge, head, other := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)

	// Two merge requests of one branch that may both be the task's change: a person decides.
	t.Run("whose merge", func(t *testing.T) {
		const host, repo, sid = "gitlab.example.com", "o/r", "11111111-2222-4333-8444-555555555555"
		start := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
		at := func(minutes int) string { return start.Add(time.Duration(minutes) * time.Minute).Format(time.RFC3339) }
		mr := func(iid int64, created, merged int, sha string) glMR {
			return glMR{IID: iid, WebURL: "https://" + host + "/" + repo + "/-/merge_requests/" + strconv.FormatInt(iid, 10), SourceBranch: "fleet/" + sid, TargetBranch: "main",
				SourceProjectID: 1, CreatedAt: at(created), MergedAt: ptr(at(merged)), SHA: sha}
		}
		for _, c := range []struct {
			name         string
			change       func(*glMR)
			requirements string
			blocked      bool
		}{
			{name: "overlapping requests", change: func(m *glMR) { m.CreatedAt = at(0) }},
			{name: "another target branch", change: func(m *glMR) { m.TargetBranch = "release" }},
			{name: "the branch name in a fork", change: func(m *glMR) { m.SourceProjectID = 2 }},
			{name: "another request was named", change: func(*glMR) {}, requirements: `{"prNumber":10}`},
			{name: "a blocked request on the branch", change: func(*glMR) {}, blocked: true},
		} {
			second := mr(20, 2, 3, head)
			c.change(&second)
			_, candidates := gitlabDeliveryStages("project", host, repo, glRepo{merged: []glMR{second, mr(10, 0, 1, merge)}}, start.Add(time.Hour))
			if c.blocked {
				candidates = append(candidates, deliveryMergedPR{Number: 30, Repo: repo, URL: "https://" + host + "/" + repo + "/-/merge_requests/30",
					Branch: "fleet/" + sid, Stage: "pr-failed", HeadSHA: other})
			}
			pr, ok := matchTaskDeliveredPR(db.TaskDeliveryCandidatesRow{CreatedAt: start, CompletionRequirements: []byte(c.requirements)},
				deliveryProjectPolicy{repos: map[string]bool{host + "/" + repo: true}}, []string{sid}, nil, candidates)
			if !ok || pr.Stage != "ambiguous" || pr.Delivered {
				t.Errorf("%s: matched %v, %+v, want ambiguous", c.name, ok, pr)
			}
		}
	})

	t.Run("a merge as the last stage", func(t *testing.T) {
		for _, c := range []struct {
			name   string
			change func(*deliveryMergedPR)
			want   bool
		}{
			{"confirmed", func(*deliveryMergedPR) {}, true},
			{"release still expected", func(pr *deliveryMergedPR) { pr.Delivered = false }, false},
			{"installing", func(pr *deliveryMergedPR) { pr.Stage = "installing" }, false},
			{"rolled back", func(pr *deliveryMergedPR) { pr.RollbackConfirmed = true }, false},
			{"unknown merge commit", func(pr *deliveryMergedPR) { pr.MergeSHA = "" }, false},
		} {
			pr := deliveryMergedPR{Number: 7, Delivered: true, Stage: "merged", HeadSHA: head, MergeSHA: merge,
				MergedAt: "2026-12-20T10:00:00Z", DeliveredAt: "2026-12-20T10:00:00Z"}
			c.change(&pr)
			if got := taskDeliveryEndsAtMerge(pr); got != c.want {
				t.Errorf("%s: delivered %v, want %v", c.name, got, c.want)
			}
		}
	})

	// GitLab: the merge is in the deploy branch, every deploy job of a later pipeline of its head passed, and the site runs it.
	t.Run("GitLab deployment", func(t *testing.T) {
		const merged, after = "2026-12-04T12:00:00.125Z", "2026-12-04T12:01:00Z"
		deploy := gitLabDeployment{DeployJobs: []string{"deploy-dev", "deploy"}, HealthURL: "https://example.test/health"}
		_, merges := gitlabDeliveryStages("p", "gitlab.example.com", "o/r", glRepo{merged: []glMR{{State: "merged", SHA: merge, MergedAt: ptr(merged)}}}, time.Now())
		for _, c := range []struct {
			name, status, sha, ref, at, job, ancestor, health string
			want                                              bool
		}{
			{"deployed", "success", head, "main", after, "success", merge, head, true},
			{"pipeline of another commit", "success", other, "main", after, "success", merge, head, false},
			{"pipeline of the merge request", "success", head, "refs/merge-requests/9/head", after, "success", merge, head, false},
			{"failed pipeline", "failed", head, "main", after, "success", merge, head, false},
			{"skipped deployment", "success", head, "main", after, "skipped", merge, head, false},
			{"missing deployment", "success", head, "main", after, "", merge, head, false},
			{"merge not in the branch", "success", head, "main", after, "success", other, head, false},
			{"site on another commit", "success", head, "main", after, "success", merge, other, false},
			{"pipeline before the merge", "success", head, "main", "2026-12-04T12:00:00Z", "success", merge, head, false},
		} {
			proofs, err := observeGitLabInstallation(t.Context(), func(_ context.Context, tool string, args map[string]string) ([]byte, error) {
				switch tool {
				case "delivery_branch":
					return jsonBytes(doc{"name": args["branch"], "commit": doc{"id": head}}), nil
				case "delivery_pipelines":
					return jsonBytes([]glPipeline{{ID: 204, Status: c.status, SHA: c.sha, Ref: c.ref, UpdatedAt: c.at}}), nil
				case "pipeline_jobs":
					jobs := []doc{{"id": 1, "name": "deploy-dev", "status": "success"}}
					if c.job != "" {
						jobs = append(jobs, doc{"id": 2, "name": "deploy", "status": c.job})
					}
					return jsonBytes(jobs), nil
				case "delivery_merge_base":
					return jsonBytes(doc{"id": c.ancestor}), nil
				}
				return nil, errors.New("unexpected read " + tool)
			}, deploy, "main", merges, func(context.Context, string) (string, error) { return c.health, nil })
			if err != nil || (proofs[merge] != nil && proofs[merge].Pipeline > 0) != c.want {
				t.Errorf("%s: proof %+v, %v, want %v", c.name, proofs[merge], err, c.want)
			}
		}
	})

	// GitLab: a failed deploy job and a site without the merge are told apart from a deployment nobody started.
	t.Run("GitLab failure and rollback", func(t *testing.T) {
		const job = "https://gitlab.example.com/o/r/-/jobs/2"
		deploy := gitLabDeployment{DeployJobs: []string{"deploy"}, HealthURL: "https://example.test/health"}
		_, merges := gitlabDeliveryStages("p", "gitlab.example.com", "o/r", glRepo{merged: []glMR{{State: "merged", SHA: merge, MergedAt: ptr("2026-12-04T12:00:00Z")}}}, time.Now())
		for _, c := range []struct {
			name, status, health, failed string
			rolledBack                   bool
		}{
			{"failed job", "failed", "", job, false},
			{"job not started", "manual", "", "", false},
			{"null commit", "success", "", "", false},
			{"foreign commit", "success", other, "", true},
		} {
			seen, err := observeGitLabInstallation(t.Context(), func(_ context.Context, tool string, args map[string]string) ([]byte, error) {
				switch tool {
				case "delivery_branch":
					return jsonBytes(doc{"name": args["branch"], "commit": doc{"id": head}}), nil
				case "delivery_pipelines":
					return jsonBytes([]glPipeline{{ID: 204, Status: c.status, SHA: head, Ref: "main", UpdatedAt: "2026-12-04T12:01:00Z"}}), nil
				case "pipeline_jobs":
					return jsonBytes([]doc{{"id": 2, "name": "deploy", "status": c.status, "web_url": job}}), nil
				}
				if args["head"] == head {
					return jsonBytes(doc{"id": merge}), nil
				}
				return jsonBytes(doc{"id": head}), nil // the health commit forked before the merge
			}, deploy, "main", merges, func(context.Context, string) (string, error) { return c.health, nil })
			got := seen[merge]
			if err != nil || got == nil || got.Pipeline != 0 || got.FailedJob != c.failed || got.RolledBack != c.rolledBack {
				t.Errorf("%s: %+v, %v", c.name, got, err)
			}
		}
	})

	// Fleet's own release: the coordinator runs it and every required executor has its host part.
	t.Run("release rollout", func(t *testing.T) {
		const older, before, target = "1.261127.60", "1.261127.61", "1.261127.62"
		now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
		releases := []ghRelease{
			{Tag: "v" + target, Target: merge, Published: "2026-11-28T00:00:00Z"},
			{Tag: "v" + before, Target: other, Published: "2026-11-27T22:00:00Z"},
			{Tag: "v" + older, Target: merge, Published: "2026-11-27T23:30:00Z"},
		}
		var installed deliveryMergedPR
		for _, c := range []struct {
			name, coordinator, changedIn string // changedIn: the last release that changed the executor
			unhealthy                    bool
			host                         hostRecord
			version                      string
			age                          time.Duration
			want                         bool
		}{
			{name: "executor unchanged", coordinator: target, changedIn: before, version: before, want: true},
			{name: "executor below the floor on a release containing the merge", coordinator: target, changedIn: before, version: older},
			{name: "executor installed", coordinator: target, changedIn: target, version: target, want: true},
			{name: "executor still to install", coordinator: target, changedIn: target, version: before},
			{name: "coordinator behind", coordinator: before, changedIn: before, version: target},
			{name: "coordinator in its health check", coordinator: target, changedIn: before, version: before, unhealthy: true},
			{name: "host silent", coordinator: target, changedIn: target, version: target, age: 2 * time.Hour},
			{name: "host without a version", coordinator: target, changedIn: target},
			{name: "host updates off", coordinator: target, changedIn: target, version: before, host: hostRecord{hostPayload: hostPayload{AutoUpdate: jsonBytes("off")}}, want: true},
			{name: "host hold expired", coordinator: target, changedIn: target, version: before, host: hostRecord{hostPayload: hostPayload{AutoUpdate: jsonBytes("2026-11-27T23:00:00Z")}}},
		} {
			rollout := taskDeliveryRollout{coordinator: c.coordinator, coordinatorHealthy: !c.unhealthy}
			rollout.release.Version, rollout.release.Executor.ChangedIn = c.coordinator, c.changedIn
			c.host.ID = "host"
			if c.host.AutoUpdate == nil {
				c.host.AutoUpdate = jsonBytes("on")
			}
			rollout.observeExecutor(c.host, db.DeliveryHostsSeenRow{ID: "host", Version: c.version, LastSeenMs: float64(now.Add(-c.age).UnixMilli())}, c.age, now)
			proof := rollout.installation("v" + target)
			if (len(proof) != 0) != c.want {
				t.Errorf("%s: proof %+v, want %v", c.name, proof, c.want)
			}
			pr := deliveryMergedPR{HeadSHA: head, MergeSHA: merge, MergedAt: "2026-11-27T23:00:00Z", Stage: "installing"}
			err := fleetInstallationFromVersions(t.Context(), nil, "fleet", &pr, rollout, releases)
			if err != nil || pr.Delivered != c.want || taskDeliveryInstalled(pr) != c.want {
				t.Errorf("%s: exact delivery %+v, err %v, want installed %v", c.name, pr, err, c.want)
			}
			if c.name == "executor unchanged" {
				if pr.Release != "v"+target || pr.ReleaseTarget != merge || len(pr.InstalledOn) != 2 ||
					pr.InstalledOn[1] != (taskDeliveryHostProof{Target: "host", Version: before, RequiredVersion: before}) {
					t.Errorf("exact receipt must record the running release and executor floor: %+v", pr)
				}
				installed = pr
			}
		}
		for observed, want := range map[taskDeliveryHostProof]bool{{Target: "host", Version: before}: false, {Target: "host", Version: "dev"}: false,
			{Target: "host", Version: "1.261127.60"}: true, {Target: "coordinator", Version: before}: true} {
			if got := confirmedRolloutRollback(installed, []taskDeliveryHostProof{observed}); got != want {
				t.Errorf("rollback on %+v: %v, want %v", observed, got, want)
			}
		}

		// A legacy receipt may name a host that is now intermittent.
		for _, c := range []struct {
			name string
			seen float64
			age  time.Duration
		}{
			{"offline", 0, 2 * time.Hour},
			{"waking", float64(now.UnixMilli()), 0},
			{"online but behind", float64(now.Add(-time.Minute).UnixMilli()), time.Minute},
		} {
			workstation := hostRecord{ID: "host", hostPayload: hostPayload{Availability: contract.HostAvailabilityIntermittent}}
			rollout := taskDeliveryRollout{coordinator: target, coordinatorHealthy: true}
			rollout.observeExecutor(workstation, db.DeliveryHostsSeenRow{ID: workstation.ID, Version: "1.261127.60", LastSeenMs: c.seen}, c.age, now)
			if rollout.unknown || len(rollout.observed()) != 1 || rollout.displayedInstallation("v"+target) ||
				len(rollout.installation("v"+target)) != 0 || confirmedRolloutRollback(installed, rollout.observed()) {
				t.Errorf("%s: intermittent host affected rollout: %+v", c.name, rollout)
			}
			server := hostRecord{ID: "server"}
			rollout.observeExecutor(server, db.DeliveryHostsSeenRow{ID: server.ID, Version: target, LastSeenMs: float64(now.UnixMilli())}, 0, now)
			proof := rollout.installation("v" + target)
			if len(proof) != 2 || proof[1].Target != server.ID || !rollout.displayedInstallation("v"+target) {
				t.Errorf("%s: expected coordinator and server proof, got %+v", c.name, proof)
			}
			rollout.observeExecutor(hostRecord{ID: "reporter", hostPayload: hostPayload{Roles: []string{"telemetry"}}}, db.DeliveryHostsSeenRow{}, 2*time.Hour, now)
			if rollout.unknown || len(rollout.installation("v"+target)) != 2 {
				t.Errorf("%s: a telemetry-only host affected rollout", c.name)
			}
			rollout.observeExecutor(hostRecord{ID: "unseen"}, db.DeliveryHostsSeenRow{}, 2*time.Hour, now)
			if !rollout.unknown || len(rollout.installation("v"+target)) != 0 {
				t.Errorf("%s: unseen always-on host did not block proof", c.name)
			}
		}
	})

	t.Run("host availability", func(t *testing.T) {
		workstation := hostRecord{ID: "desk", hostPayload: hostPayload{Availability: contract.HostAvailabilityIntermittent}}
		server := hostRecord{ID: "server"} // legacy rows have no availability field
		removed := hostRecord{ID: "gone", State: "removed"}
		reporter := hostRecord{ID: "reporter", hostPayload: hostPayload{Roles: []string{"telemetry"}}}
		if otherAlwaysOnHost([]hostRecord{workstation, server, removed, reporter}, server.ID) ||
			!otherAlwaysOnHost([]hostRecord{workstation, server}, workstation.ID) {
			t.Fatal("availability update must leave another active always-on host that can poll")
		}
		const now int64 = 2 * hostStaleMs
		for _, c := range []struct {
			name    string
			host    hostRecord
			running bool
			active  bool
			seen    float64
			want    bool
		}{
			{"never seen", workstation, false, true, 0, false},
			{"idle intermittent", workstation, false, true, 1, false},
			{"busy intermittent", workstation, true, true, 1, true},
			{"busy intermittent with paused intake", workstation, true, false, 1, true},
			{"idle intermittent with paused intake", workstation, false, false, 1, false},
			{"always on", server, false, true, 1, true},
			{"always on with paused intake", server, true, false, 1, false},
		} {
			cause := hostSilenceCause(c.host.ID)
			silence := map[string]bool{}
			if intermittentHostOffline(c.host, c.seen, now) {
				silence[cause] = c.running
			}
			findings := groupFindings([]contract.Finding{{Rule: "absence-host", Cause: cause, HostId: ptr(c.host.ID)}},
				map[string]bool{c.host.ID: c.active}, nil, silence)
			if got := len(findings) == 1; got != c.want {
				t.Errorf("%s: keep absence-host = %v, want %v", c.name, got, c.want)
			}
		}
	})

	// The CI guest is a worker: its load is no runaway process and must not hide one.
	t.Run("busy process of a host", func(t *testing.T) {
		guest := contract.HostCPUConsumer{Pid: 1, User: "fleet-ci-vm", Command: "qemu-system-x86", CpuPct: 465, Fleet: true}
		coordinator := contract.HostCPUConsumer{Pid: 2, User: "fleet", Command: "fleet-coordinat", CpuPct: 102, Fleet: true}
		now := time.Now()
		for _, c := range []struct {
			name string
			top  []contract.HostCPUConsumer
			want string
		}{
			{"CI guest", []contract.HostCPUConsumer{guest}, ""},
			{"CI guest and coordinator", []contract.HostCPUConsumer{guest, coordinator}, "Host h had fleet-coordinat (PID 2, fleet)"},
		} {
			beats := make([]hostPressureBeat, ruleSaturationBeats)
			for i := range beats {
				for j := range c.top {
					c.top[j].AgeSeconds = float64(3600 - 60*i)
				}
				beats[i] = hostPressureBeat{HostID: "h", Workers: "null", CPUAttrs: map[string]string{"fleet.top_cpu.0": string(jsonBytes(c.top))}}
				beats[i].At = now.Add(-time.Duration(i) * time.Minute).UTC().Format(time.RFC3339Nano)
			}
			got := ""
			for _, f := range hostPressureFindings(beats, now) {
				got += deref(f.Text)
			}
			if !strings.HasPrefix(got, c.want) || c.want == "" && got != "" {
				t.Errorf("%s: finding %q, want %q", c.name, got, c.want)
			}
		}
	})

	// A later change that replaces a task's own counts only when it is itself installed.
	t.Run("superseding change", func(t *testing.T) {
		policy := deliveryProjectPolicy{repos: map[string]bool{"github.com/taskqorg/fleet": true}}
		for _, c := range []struct {
			name   string
			change func(*deliveryMergedPR)
			want   bool
		}{
			{"installed", func(*deliveryMergedPR) {}, true},
			{"rolled back", func(p *deliveryMergedPR) { p.RollbackConfirmed = true }, false},
			{"not in the release", func(p *deliveryMergedPR) { p.ReleaseCovered = false }, false},
			{"another project's repository", func(p *deliveryMergedPR) { p.Repo = "o/other" }, false},
			{"installed elsewhere", func(p *deliveryMergedPR) { p.InstalledOn[0].Target = "coordinator" }, false},
		} {
			pr := deliveryMergedPR{Repo: githubPublicRepo, Number: 12, URL: "https://github.com/taskqorg/fleet/pull/12",
				HeadSHA: head, MergeSHA: merge, ReleaseTarget: merge, Release: "ui-1.261201.1-v1.261201.4", ReleaseCovered: true,
				Stage: "installed", Delivered: true, MergedAt: "2026-12-01T00:00:00Z", DeliveredAt: "2026-12-01T00:01:00Z",
				InstalledOn: []taskDeliveryHostProof{{Target: "site", Version: "1.261201.4"}}}
			c.change(&pr)
			if got := installedSupersedingDelivery(pr, policy); got != c.want {
				t.Errorf("%s: %v, want %v", c.name, got, c.want)
			}
		}
	})
}
