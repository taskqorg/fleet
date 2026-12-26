package main

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

type analyticsEvidenceRow struct {
	key  string
	item contract.AnalyticsEvidenceItem
}

func analyticsEvidence(q *Request, req *contract.AnalyticsEvidenceRequest, scope contract.AnalyticsSeriesScope, outside bool, from, to time.Time, revision string) (*contract.AnalyticsEvidencePage, error) {
	if host := req.HostId; host != nil {
		if *host == "" || req.Mode != "same_hour" || req.Change != nil {
			return nil, fail(400, "A host selector requires a same_hour request for one host")
		}
		visible, err := q.db().LiveEvidenceHosts(q.ctx(), []string{*host})
		if err != nil {
			return nil, err
		}
		if len(visible) == 0 {
			return nil, fail(404, "Unknown host")
		}
	}
	selector := *req
	selector.After = nil
	cursorScope := payloadSHA(jsonBytes([]any{revision, selector}))
	after := ""
	if req.After != nil {
		raw, err := base64.RawURLEncoding.DecodeString(*req.After)
		key, ok := strings.CutPrefix(string(raw), cursorScope+":")
		if err != nil || !ok || key == "" {
			return nil, fail(400, "Invalid detail continuation")
		}
		after = key
	}
	fleetHistory := deliveryMay(q) == nil &&
		(q.seriesProjects == nil || slices.Contains(q.seriesProjects, ciProject)) &&
		!slices.Contains(scope.ExcludeProjectIds, ciProject) &&
		(len(scope.ProjectIds) == 0 || slices.Contains(scope.ProjectIds, ciProject)) != outside
	params := db.LiveEvidenceItemsParams{
		TaskID: req.TaskId, ExecutionID: req.ExecutionId, HostID: req.HostId, FromAt: tstz(from), ToAt: tstz(to), Focus: scope.ProjectIds,
		Ignored: scope.ExcludeProjectIds, AgentProjects: q.seriesProjects, OutsideGroup: outside,
		FleetHistory: fleetHistory, AfterKey: after, PageSize: analyticsSeriesPageSize + 1,
	}
	var rows []analyticsEvidenceRow
	var err error
	if c := req.Change; c != nil {
		host, repo, ok := contract.ParseForgeRepoEntry(c.Host + "/" + c.Repo)
		if !ok || strings.Contains(repo, "*") || c.Number <= 0 || !strings.EqualFold(c.Host, host) || !strings.EqualFold(c.Repo, repo) {
			return nil, fail(400, "Expected a forge host, repository and positive change number")
		}
		change := contract.AnalyticsEvidenceChange{Host: strings.ToLower(host), Repo: strings.ToLower(repo), Number: c.Number}
		params.AfterKey = ""
		params.OnlyKey = ptr("pr:" + change.Host + ":" + change.Repo + ":" + strconv.FormatInt(change.Number, 10))
		matches, err := q.db().LiveEvidenceItems(q.ctx(), params)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			return nil, fail(404, "Change is not in this detail scope")
		}
		rows, err = analyticsChangeEvidence(q, params, change)
		if err != nil {
			return nil, err
		}
		slices.SortFunc(rows, func(a, b analyticsEvidenceRow) int { return strings.Compare(a.key, b.key) })
		i, _ := slices.BinarySearchFunc(rows, after, func(row analyticsEvidenceRow, key string) int {
			return strings.Compare(row.key, key)
		})
		for i < len(rows) && rows[i].key == after {
			i++
		}
		rows = rows[i:]
	} else {
		rows, err = analyticsEvidenceItems(q, params)
		if err != nil {
			return nil, err
		}
	}
	mode := req.Mode
	if req.Change != nil || req.HostId != nil {
		mode = "same_object"
	}
	page := &contract.AnalyticsEvidencePage{Mode: mode, Items: make([]contract.AnalyticsEvidenceItem, 0, min(len(rows), analyticsSeriesPageSize))}
	for i, row := range rows {
		if i == analyticsSeriesPageSize {
			page.NextAfter = ptr(base64.RawURLEncoding.EncodeToString([]byte(cursorScope + ":" + rows[i-1].key)))
			break
		}
		page.Items = append(page.Items, row.item)
	}
	return page, nil
}

func analyticsEvidenceItems(q *Request, params db.LiveEvidenceItemsParams) ([]analyticsEvidenceRow, error) {
	rows, err := q.db().LiveEvidenceItems(q.ctx(), params)
	if err != nil {
		return nil, err
	}
	out := make([]analyticsEvidenceRow, 0, len(rows))
	for _, row := range rows {
		var item contract.AnalyticsEvidenceItem
		if err := json.Unmarshal(row.Item, &item); err != nil {
			return nil, err
		}
		out = append(out, analyticsEvidenceRow{row.Key, item})
	}
	return out, nil
}

func analyticsChangeEvidence(q *Request, scope db.LiveEvidenceItemsParams, change contract.AnalyticsEvidenceChange) ([]analyticsEvidenceRow, error) {
	var rows []analyticsEvidenceRow
	appendItem := func(key string, item contract.AnalyticsEvidenceItem) {
		item.Change = &change
		if item.TaskId == nil {
			item.TaskId = scope.TaskID
		}
		rows = append(rows, analyticsEvidenceRow{key, item})
	}
	links, err := q.db().LiveEvidenceChange(q.ctx(), db.LiveEvidenceChangeParams{
		TaskID: scope.TaskID, Host: change.Host, Repo: change.Repo, NumberText: strconv.FormatInt(change.Number, 10),
		Focus: scope.Focus, Ignored: scope.Ignored, AgentProjects: scope.AgentProjects, OutsideGroup: scope.OutsideGroup,
	})
	if err != nil {
		return nil, err
	}
	type releaseProof struct {
		pr            deliverySnapPR
		task, project string
	}
	var proofs []releaseProof
	gitLabSeen := make(map[int64]bool)
	hasInstall := false
	for _, link := range links {
		var item contract.AnalyticsEvidenceItem
		item.Kind, item.TaskId, item.ProjectId = "pull_request", optStr(link.TaskID), &link.ProjectID
		item.At = ptr(link.At.UTC().Format(time.RFC3339Nano))
		if link.Proof != nil {
			var proof deliverySnapPR
			if err := json.Unmarshal(link.Proof, &proof); err != nil {
				return nil, err
			}
			item.Source, item.Url, item.HeadSha = "task_delivery", optStr(proof.URL), optStr(proof.HeadSHA)
			appendItem("proof:"+link.TaskID, item)
			if proof.Release != "" && proof.ReleaseCovered && validCommitSHA(proof.ReleaseTarget) {
				proofs = append(proofs, releaseProof{proof, link.TaskID, link.ProjectID})
			}
			pr := proof.deliveryMerge()
			pr.Delivered = proof.SnapDelivered
			if inst := pr.GitLab; inst != nil && taskDeliveryInstalled(pr) && gitLabMerge(pr) &&
				inst.Pipeline > 0 && !gitLabSeen[inst.Pipeline] {
				gitLabSeen[inst.Pipeline] = true
				key := "pipeline:" + strconv.FormatInt(inst.Pipeline, 10)
				record := contract.AnalyticsEvidenceItem{Source: "task_delivery", ProjectId: &link.ProjectID,
					TaskId: &link.TaskID, RunId: &inst.Pipeline, HeadSha: optStr(inst.SHA), At: optStr(inst.At)}
				record.Kind, record.Status = "workflow_run", ptr("installed")
				appendItem(key, record)
				record.Kind, record.Target, record.Version = "install", optStr(inst.Branch), optStr(inst.SHA)
				appendItem(key+":install", record)
				hasInstall = true
				for name, id := range inst.Jobs {
					if id > 0 {
						appendItem(key+":job:"+strconv.FormatInt(id, 10), contract.AnalyticsEvidenceItem{Kind: "job",
							Source: "task_delivery", ProjectId: &link.ProjectID, TaskId: &link.TaskID,
							RunId: &inst.Pipeline, JobId: &id, Name: &name, Status: ptr("success"),
							IdentityStatus: ptr("recorded"), ReportStatus: ptr("unavailable")})
					}
				}
			}
			continue
		}
		var receipt contract.PublishingHostRecord
		if err := json.Unmarshal(link.Receipt, &receipt); err != nil {
			return nil, err
		}
		item.Source, item.ExecutionId, item.HeadSha, item.Url = "publication", &link.ExecutionID, optStr(receipt.HeadSha), optStr(receipt.Url)
		appendItem("publication:"+link.ExecutionID, item)
	}
	var pull contract.DeliveryPr
	var runs []contract.DeliveryRun
	var release contract.DeliveryRelease
	// The Delivery history's repository and its own project both have to be in the selected group.
	fleetChange := scope.FleetHistory && change.Host == "github.com" && change.Repo == ciOwner+"/"+ciRepo
	if fleetChange {
		facts, err := q.db().LiveEvidenceDelivery(q.ctx(), db.LiveEvidenceDeliveryParams{ProjectID: ciProject, Number: change.Number})
		if err != nil {
			return nil, err
		}
		for _, fact := range facts {
			switch fact.Kind {
			case "pull":
				err = json.Unmarshal(fact.Payload, &pull)
			case "run":
				var run contract.DeliveryRun
				err = json.Unmarshal(fact.Payload, &run)
				runs = append(runs, run)
			case "release":
				err = json.Unmarshal(fact.Payload, &release)
			}
			if err != nil {
				return nil, err
			}
		}
	}
	// A managed publication can precede CI, and a retained merge may lack a CI observation.
	workflow := func(file, event string, id, attempt int64, url, at, sha *string, status string) string {
		if id <= 0 || attempt <= 0 {
			return ""
		}
		key := "run:" + strconv.FormatInt(id, 10) + ":" + strconv.FormatInt(attempt, 10)
		appendItem(key, contract.AnalyticsEvidenceItem{Kind: "workflow_run", Source: "delivery_history", Workflow: &file, Event: optStr(event),
			RunId: &id, Attempt: &attempt, Url: url, At: at, HeadSha: sha, Status: optStr(status)})
		return key
	}
	prCI := workflow(deliveryWorkflow, "pull_request", valueOr(pull.PrCiRunId), valueOr(pull.PrCiAttempt), pull.PrCiUrl, pull.PrCiDone, optStr(pull.HeadSha), "")
	for _, run := range runs {
		key := workflow(deliveryWorkflow, "merge_group", run.Id, run.Attempt, optStr(run.Url), optStr(run.Created), optStr(run.Sha), run.Conclusion)
		for _, attempt := range run.UnplacedAttempts {
			if attempt != run.Attempt {
				workflow(deliveryWorkflow, "merge_group", run.Id, attempt, nil, nil, nil, "unavailable")
			}
		}
		if key == "" {
			continue
		}
		for i, job := range run.Jobs {
			suffix := "name:" + strconv.Itoa(i)
			identity := "unavailable"
			if job.Id != nil {
				suffix = "id:" + strconv.FormatInt(*job.Id, 10)
				identity = "recorded"
			}
			appendItem(key+":job:"+suffix, contract.AnalyticsEvidenceItem{Kind: "job", Source: "delivery_history",
				RunId: ptr(run.Id), Attempt: ptr(run.Attempt), JobId: job.Id, Url: job.Url, Name: ptr(job.Name),
				Status: optStr(job.Conclusion), IdentityStatus: &identity, ReportStatus: ptr("unavailable")})
		}
	}
	if fleetChange && prCI == "" {
		appendItem("gap:pr_ci", contract.AnalyticsEvidenceItem{Kind: "gap", Source: "delivery_history", Name: ptr("pr_ci"), Status: ptr("unavailable")})
	}
	if prCI == "" && len(runs) == 0 && len(gitLabSeen) == 0 {
		appendItem("gap:ci", contract.AnalyticsEvidenceItem{Kind: "gap", Source: "delivery_history", Name: ptr("ci"), Status: ptr("unavailable")})
	}
	type install struct {
		source, release, target, version, sha string
		at                                    *string
	}
	var installs []install
	releaseExact := release.Tag != "" && validCommitSHA(release.Target) &&
		(release.Target == pull.MergeSha || slices.ContainsFunc(proofs, func(p releaseProof) bool {
			return p.pr.Release == release.Tag && p.pr.ReleaseTarget == release.Target
		}))
	if releaseExact {
		appendItem("release:"+release.Tag, contract.AnalyticsEvidenceItem{Kind: "release", Source: "delivery_history",
			Release: &release.Tag, HeadSha: &release.Target, At: optStr(release.Published)})
		if w := release.Workflow; w != nil && w.Status == "observed" {
			workflow(deliveryReleaseWorkflowFile, deref(w.Event), valueOr(w.RunId), valueOr(w.Attempt), w.Url, nil, w.HeadSha, w.Status)
		}
		for target, at := range release.Installed {
			ver := release.InstalledVersions[target]
			if at != "" && ver != "" && ver == releaseVersionOf(release.Tag) {
				installs = append(installs, install{"delivery_history", release.Tag, target, ver, release.Target, &at})
			}
		}
	}
	if !releaseExact && len(proofs) == 0 {
		status := "unavailable"
		if release.Tag != "" {
			status = "ambiguous"
		}
		appendItem("gap:release", contract.AnalyticsEvidenceItem{Kind: "gap", Source: "delivery_history", Name: ptr("release"),
			Status: &status})
	}
	releaseSeen := make(map[string]bool)
	for _, proof := range proofs {
		pr := proof.pr
		key := "release:" + pr.Release + ":" + pr.ReleaseTarget
		if !releaseSeen[key] && (!releaseExact || pr.Release != release.Tag || pr.ReleaseTarget != release.Target) {
			appendItem(key, contract.AnalyticsEvidenceItem{Kind: "release", Source: "task_delivery",
				Release: &pr.Release, HeadSha: &pr.ReleaseTarget, TaskId: &proof.task, ProjectId: &proof.project})
			releaseSeen[key] = true
		}
		if pr.SnapDelivered {
			for _, host := range pr.InstalledOn {
				if host.Target == "" || host.Version == "" {
					continue
				}
				tag, sha := "", ""
				if validCommitSHA(host.SHA) {
					sha = host.SHA
				}
				if host.Version == releaseVersionOf(pr.Release) {
					if sha == "" || sha == pr.ReleaseTarget {
						tag, sha = pr.Release, pr.ReleaseTarget
					}
				} else if sha != "" && !uiOnlyRelease(pr.Release) && releaseVersionRe.MatchString(host.Version) {
					// The exact-installation writer resolves this version's v-tag and stores its own target SHA.
					tag = "v" + host.Version
				}
				installs = append(installs, install{"task_delivery", tag, host.Target, host.Version, sha, nil})
			}
		}
	}
	var targets []string
	for _, i := range installs {
		if i.target != "coordinator" && i.target != "site" {
			targets = append(targets, i.target)
		}
	}
	var hostIDs []string
	if len(targets) != 0 {
		var err error
		hostIDs, err = q.db().LiveEvidenceHosts(q.ctx(), targets)
		if err != nil {
			return nil, err
		}
	}
	seen := make(map[string]bool)
	for _, i := range installs {
		if i.target != "coordinator" && i.target != "site" && !slices.Contains(hostIDs, i.target) {
			continue
		}
		key := "install:" + i.release + ":" + i.target + ":" + i.version + ":" + i.sha
		if !seen[key] {
			seen[key] = true
			status := "installed"
			if i.release == "" {
				status = "release_unavailable"
			}
			appendItem(key, contract.AnalyticsEvidenceItem{Kind: "install", Source: i.source, Status: &status,
				Release: optStr(i.release), HeadSha: optStr(i.sha), Target: &i.target, Version: &i.version, At: i.at})
		}
	}
	if len(seen) == 0 && !hasInstall {
		appendItem("gap:install", contract.AnalyticsEvidenceItem{Kind: "gap", Source: "delivery_history", Name: ptr("install"), Status: ptr("unavailable")})
	}
	return rows, nil
}
