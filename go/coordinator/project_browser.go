package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() {
	hostRoute(contract.RouteBrowserAccess, productionBrowserAccess)
}

func productionBrowserAccess(q *Request, request *contract.BrowserAccessRequest) (contract.BrowserAccessReply, error) {
	var empty contract.BrowserAccessReply
	if request.CaptureObservation != nil && (!isTrue(request.Managed) || isTrue(request.Pass) ||
		deref(request.Generation) == "" || deref(request.ExecutionId) == "" || deref(request.TargetId) == "") {
		return empty, fail(400, "A capture observation requires its managed run and grant generation")
	}
	if isTrue(request.Managed) {
		return managedSiteAccess(q, request)
	}
	projectID := request.ProjectId
	if !filepath.IsLocal(projectID) || strings.ContainsAny(projectID, `/\`) || projectID == "." {
		return empty, nil
	}
	var granted bool
	err := siteDatabase(q.ctx(), func() (err error) {
		granted, err = productionBrowserGranted(q, projectID)
		return err
	})
	if err != nil || !granted {
		return empty, err
	}
	var access contract.BrowserAccessReply
	if projectID == contract.ProductionBrowserProject {
		access, err = readProductionBrowserAccess(secretDir())
	} else {
		access, err = readGenericBrowserAccess(secretDir(), projectID)
	}
	if err != nil {
		return empty, fail(http.StatusServiceUnavailable, err.Error())
	}
	return access, nil
}

func productionBrowserGranted(q *Request, projectID string) (bool, error) {
	holder := q.peopleSnapshot().person(q.host.Holder)
	if holder == nil || !holder.Owner {
		return false, nil
	}
	settings, err := projectSettingsByID(q, projectID)
	if err != nil {
		var missing *HTTPError
		if errors.As(err, &missing) && missing.Code == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	project := agentView[runSettings](settings)
	if ambientSiteAccess(projectID, project.AgentSiteAccess) != nil || legacySiteRetired(secretDir(), projectID) {
		return false, nil
	}
	return coordinatorServesBrowser(q, project, q.hostID(), q.host.Holder), nil
}

// coordinatorServesBrowser: the one rule for which hosts get a project's browser binding from the coordinator: those in
// the project's environments that an owner holds. The browser access route and placement both ask it.
func coordinatorServesBrowser(q *Request, project runSettings, hostID, holder string) bool {
	person := q.peopleSnapshot().person(holder)
	return person != nil && person.Owner && project.Execution != nil && slices.Contains(project.Execution.Tools, "browser") &&
		slices.ContainsFunc(project.Environments, func(env projectEnvironment) bool { return env.HostID == hostID })
}

// projectNeedsBrowserGrant: a start of the project's runs is refused where no grant gives it the browser. Declared site
// access (its findings are advisory) and Fleet itself never end a start that way.
func projectNeedsBrowserGrant(projectID string, settings runSettings) bool {
	return projectID != "" && projectID != contract.ProductionBrowserProject && settings.AgentSiteAccess == nil &&
		settings.Execution != nil && slices.Contains(settings.Execution.Tools, "browser") && !legacySiteRetired(secretDir(), projectID)
}

// hostNeedsBrowserGrant: the host gets no binding of the project from the coordinator, so it needs a grant of its own.
func hostNeedsBrowserGrant(q *Request, projectID string, settings runSettings, hostID, holder string) bool {
	if !filepath.IsAbs(secretDir()) || !filepath.IsLocal(projectID) || !coordinatorServesBrowser(q, settings, hostID, holder) {
		return true
	}
	_, err := os.Lstat(filepath.Join(secretDir(), "project-browser", projectID+".binding.json"))
	return errors.Is(err, os.ErrNotExist)
}

// browserGrantRefusal: the recorded problem of a start the executor refused for the missing browser grant.
const browserGrantRefusal = "preparation failed: coding-tool-unready: browser (" + contract.BrowserNotGranted + ")"

// browserGrantRefusals: when each host last refused a start of the project for the missing browser grant.
func browserGrantRefusals(q *Request, projectID string) (map[string]time.Time, error) {
	since := time.Now().Add(-routeTestEvery)
	rows, err := q.db().BrowserGrantRefusals(q.ctx(), db.BrowserGrantRefusalsParams{
		ProjectID: projectID, Since: tsOf(&since), Problem: browserGrantRefusal})
	out := make(map[string]time.Time, len(rows))
	for _, r := range rows {
		out[r.Host] = r.RefusedAt.Time
	}
	return out, err
}

// hostLacksBrowserGrant: the latest word on the host is that no grant gives it the project's browser. The refusal cannot
// change by trying again, so placement skips the host. needed: the host depends on a grant of its own, so its report
// counts. A refused start counts on every host, whatever withheld the grant, until the host reports a grant that began
// after it; without such a report the host is asked again after ten minutes.
func hostLacksBrowserGrant(entries []contract.HostReadinessEntry, projectID string, needed bool, refused, now time.Time) bool {
	for _, e := range entries {
		if !needed || e.Check != contract.ReadinessCheckBrowserGrant || deref(e.Project) != projectID {
			continue
		}
		if e.State == contract.ReadinessProbeStateFailed {
			return true
		}
		if e.State == contract.ReadinessProbeStatePassed && valueOr(e.Since) > refused.UnixMilli() {
			return false
		}
	}
	return !refused.IsZero() && now.Sub(refused) < routeTestEvery
}

// browserGrantCause ends the wait cause host:<host>:<project>:browser-grant. It names the project: one project's missing
// grant is no other project's wait.
const (
	browserGrantCause = ":browser-grant"
	browserGrantFix   = "Fleet starts it by itself once the owner has added the grant."
)

// isBrowserWaitCause: a host that cannot give the run its browser: the tool is missing there, or the project's grant.
func isBrowserWaitCause(cause string) bool {
	return strings.HasSuffix(cause, ":tool:browser") || strings.HasSuffix(cause, browserGrantCause)
}

func readGenericBrowserAccess(root, projectID string) (contract.BrowserAccessReply, error) {
	var access contract.BrowserAccessReply
	unready := errors.New("Coordinator project browser binding or credential is invalid")
	if root == "" {
		return access, nil
	}
	if !filepath.IsAbs(root) {
		return access, unready
	}
	dir := filepath.Join(root, "project-browser")
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return access, nil
	}
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return access, unready
	}
	raw, err := readPrivateBrowserFile(filepath.Join(dir, projectID+".binding.json"))
	if errors.Is(err, os.ErrNotExist) {
		return access, nil
	}
	var grant contract.BrowserBindingProduction
	if err != nil || json.Unmarshal(raw, &grant) != nil || !filepath.IsLocal(grant.AccessFile) ||
		strings.ContainsAny(grant.AccessFile, `/\`) || grant.AccessFile == "." {
		return access, unready
	}
	env, err := readPrivateBrowserFile(filepath.Join(dir, grant.AccessFile))
	if err != nil {
		return access, unready
	}
	access.Production, err = grant.Resolve(string(env))
	reply, marshalErr := json.Marshal(access)
	if err != nil || marshalErr != nil || len(reply) >= contract.BrowserAccessBytes {
		return contract.BrowserAccessReply{}, unready
	}
	return access, nil
}

func readProductionBrowserAccess(root string) (contract.BrowserAccessReply, error) {
	return readBrowserToken(root, "site-agents.json")
}

// readBrowserToken reads one Access service token (clientId, clientSecret) of the private browser store.
func readBrowserToken(root, name string) (contract.BrowserAccessReply, error) {
	var access contract.BrowserAccessReply
	unready := errors.New("Coordinator production browser credential is missing or invalid")
	if !filepath.IsAbs(root) {
		return access, unready
	}
	dir := filepath.Join(root, "project-browser")
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0700 {
		return access, unready
	}
	raw, err := readPrivateBrowserFile(filepath.Join(dir, name))
	if err != nil || json.Unmarshal(raw, &access) != nil || access.Production != nil ||
		!validBrowserCredential(access.ClientId) || !validBrowserCredential(access.ClientSecret) {
		return contract.BrowserAccessReply{}, unready
	}
	return access, nil
}

func readPrivateBrowserFile(path string) ([]byte, error) {
	unready := errors.New("browser authority unavailable")
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if st.Mode() != 0600 {
		return nil, unready
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, unready
	}
	defer file.Close()
	if opened, err := file.Stat(); err != nil || opened.Mode() != 0600 || !os.SameFile(st, opened) {
		return nil, unready
	}
	raw, err := io.ReadAll(io.LimitReader(file, contract.BrowserAccessBytes+1))
	if err != nil || len(raw) > contract.BrowserAccessBytes {
		return nil, unready
	}
	return raw, nil
}

func validBrowserCredential(value string) bool {
	if len(value) == 0 || len(value) > 512 {
		return false
	}
	for _, char := range value {
		if char <= ' ' || char >= 127 {
			return false
		}
	}
	return true
}
