package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

// Requirement: configuration.md a host grant "<host>/<group>/*" places publishing for every project of the group;
// risk: a new project of the group needs a per-project host step, or a grant leaks to another host or group.
func TestHostCapsHaveRepoGroupGrant(t *testing.T) {
	caps := []string{contract.PublishingHostCapability("gitlab", "gitlab.ufobe.com", "gradus/*")}
	for slug, want := range map[string]bool{"gradus/dam": true, "gradus/sub/app": true, "other/dam": false, "gradusx/dam": false} {
		ref := contract.RepoRef{Provider: "gitlab", Host: "gitlab.ufobe.com", Slug: slug}
		if got := hostCapsHaveRepo(caps, ref); got != want {
			t.Errorf("%s: got %v, want %v", slug, got, want)
		}
	}
	if hostCapsHaveRepo(caps, contract.RepoRef{Provider: "gitlab", Host: "gitlab.com", Slug: "gradus/dam"}) {
		t.Error("group grant matched another host")
	}
}

// Requirement: resolvePublishingTarget prefers an online eligible host whose latest observation reports a
// verified forge login (ok: true) for the target forge over one with a missing or failed login (FLT-70).
func TestResolvePublishingTargetPrefersVerifiedForgeLogin(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	var ignore map[string]any
	e.opInto(t, "project_create", map[string]any{
		"requestId": "req-create-dam",
		"id":        "dam",
		"content": map[string]any{
			"settings": map[string]any{
				"id":           "dam",
				"name":         "dam",
				"contextFiles": []string{"rules.md"},
				"repos": []map[string]any{{
					"id": "main", "remote": "git@gitlab.ufobe.com:gradus/dam.git", "forge": "gitlab", "defaultBranch": "main",
				}},
				"environments": []map[string]any{
					{"hostId": "owner-mac", "checkoutPath": "/tmp/dam"},
					{"hostId": "pds18-native", "checkoutPath": "/tmp/dam"},
				},
				"execution":   map[string]any{"forge": true},
				"integration": map[string]any{"mode": "pr", "autoMerge": true, "mergeMethod": "squash"},
			},
			"contextFiles": []map[string]any{{"path": "rules.md", "text": "Rules."}},
		},
	}, h, &ignore)

	now := time.Now()
	cap := contract.PublishingHostCapability("gitlab", "gitlab.ufobe.com", "gradus/*")
	putHost := func(id string, logins *[]contract.ForgeLogin) {
		t.Helper()
		payload, _ := json.Marshal(hostPollObservationPayload{
			Capabilities: &[]string{cap, string(contract.CapabilityPublishingMergeAdmissionV1)},
			ForgeLogins:  logins,
		})
		if err := e.app.store.Write(e.ctx, nil, []string{"host:" + id}, func(q *Request) error {
			return q.db().HostObservationPut(q.ctx(), db.HostObservationPutParams{
				ID:         id,
				Holder:     ptr(testOwnerEmail),
				LastSeenAt: &now,
				Payload:    payload,
			})
		}); err != nil {
			t.Fatal(err)
		}
	}

	// First host in seq order (owner-mac) fails login; second host (pds18-native) has verified ok: true login.
	putHost("owner-mac", &[]contract.ForgeLogin{{Provider: "gitlab", Host: "gitlab.ufobe.com", Ok: false}})
	putHost("pds18-native", &[]contract.ForgeLogin{{Provider: "gitlab", Host: "gitlab.ufobe.com", Ok: true}})

	if err := e.app.store.Write(e.ctx, nil, []string{"project:dam"}, func(q *Request) error {
		q.person = q.peopleSnapshot().person(testOwnerEmail)
		_, target, _, err := resolvePublishingTarget(q, publishingMutationParams{
			action:    "request_merge",
			requestID: "req-verified-1",
			projectID: ptr("dam"),
			number:    ptr(int64(46)),
		})
		if err != nil {
			return err
		}
		if target != "pds18-native" {
			t.Fatalf("targetHost = %q, want pds18-native", target)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Legacy/missing login check on owner-mac (forgeLogins == nil) still loses to verified ok: true on pds18-native.
	putHost("owner-mac", nil)
	if err := e.app.store.Write(e.ctx, nil, []string{"project:dam"}, func(q *Request) error {
		q.person = q.peopleSnapshot().person(testOwnerEmail)
		_, target, _, err := resolvePublishingTarget(q, publishingMutationParams{
			action:    "request_merge",
			requestID: "req-verified-2",
			projectID: ptr("dam"),
			number:    ptr(int64(46)),
		})
		if err != nil {
			return err
		}
		if target != "pds18-native" {
			t.Fatalf("targetHost = %q, want pds18-native over unverified host", target)
		}
		// Explicit hostId overrides ranking.
		_, pinned, _, err := resolvePublishingTarget(q, publishingMutationParams{
			action:    "request_merge",
			requestID: "req-pinned-mac",
			projectID: ptr("dam"),
			number:    ptr(int64(46)),
			hostID:    ptr("owner-mac"),
		})
		if err != nil {
			return err
		}
		if pinned != "owner-mac" {
			t.Fatalf("pinned targetHost = %q, want owner-mac", pinned)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Both hosts report ok: true. A preflight read failure on owner-mac permits failover to pds18-native.
	putHost("owner-mac", &[]contract.ForgeLogin{{Provider: "gitlab", Host: "gitlab.ufobe.com", Ok: true}})
	done := make(chan struct{})
	var seenHosts []string
	go func() {
		defer close(done)
		handled := map[string]bool{}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			pubMu.Lock()
			var ids []string
			for id := range pubCmdWaiters {
				if !handled[id] {
					ids = append(ids, id)
				}
			}
			pubMu.Unlock()
			for _, id := range ids {
				var hostID string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT host_id FROM command WHERE id = $1`, id).Scan(&hostID); err != nil {
					continue
				}
				handled[id] = true
				seenHosts = append(seenHosts, hostID)
				pubMu.Lock()
				if hostID == "owner-mac" {
					pubCmdOutcomes[id] = publishingCmdOutcome{reported: true, outcome: "failed", errMsg: "project-pr-read-failed: glab: 401 Unauthorized (HTTP 401)"}
				} else {
					pubCmdOutcomes[id] = publishingCmdOutcome{
						reported: true,
						outcome:  "completed",
						result:   json.RawMessage(`{"requestId":"req-failover","provider":"gitlab","host":"gitlab.ufobe.com","repo":"gradus/dam","branch":"fix/x","kind":"merge_request","number":46,"url":"https://gitlab.ufobe.com/gradus/dam/-/merge_requests/46","requested":true,"autoMergeEnabled":true}`),
					}
				}
				pubMu.Unlock()
				publishingWakeCommand(id)
				if hostID != "owner-mac" {
					return
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	var reply contract.PublishingRequestMergeReply
	e.opInto(t, "publishing_request_merge", map[string]any{
		"requestId": "req-failover",
		"projectId": "dam",
		"number":    46,
	}, h, &reply)
	<-done
	if !reply.Requested || reply.Number != 46 || len(seenHosts) != 2 || seenHosts[0] != "owner-mac" || seenHosts[1] != "pds18-native" {
		t.Fatalf("failover hosts=%v reply=%+v, want [owner-mac pds18-native]", seenHosts, reply)
	}
}

func TestPublishingMergePollRequiresAdmissionCapability(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, project = "windows", "specq"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	job, cmd := newID(), newID()
	if err := e.app.store.Write(e.ctx, nil, []string{"host:" + host}, func(q *Request) error {
		if err := executionWrite(q, &agentExecution{ID: job, ProjectID: project, HostID: ptr(host), State: "preparing",
			Actor: "program-worker", CreatedAt: nowMs()}); err != nil {
			return err
		}
		payload := contract.PublishingCommandPayload{ProjectId: project, Provider: "gitlab", Host: "gitlab.example.test",
			Repo: "invented/repo", Action: "request_merge", RequestId: "queued-invented-merge", BaseBranch: "main", Number: new(int64(42))}
		return commandPut(q, &agentCommand{ID: cmd, ExecutionID: job, ProjectID: project, HostID: host, Kind: "publishing",
			Status: "pending", HandedOut: new(false), Payload: jsonBytes(payload)})
	}); err != nil {
		t.Fatal(err)
	}
	poll := func(caps []string, want bool) {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/hosts/poll?wait=1ms", doc{"hostId": host, "platform": "linux", "capabilities": caps}, headers)
		if code != 200 {
			t.Fatalf("poll failed with HTTP %d: %v", code, reply)
		}
		var handed bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT handed_out FROM command WHERE id=$1", cmd).Scan(&handed); err != nil || handed != want {
			t.Fatalf("publishing command handed out = %v, want %v: %v (%v)", handed, want, err, reply)
		}
	}
	poll([]string{}, false)
	poll([]string{string(contract.CapabilityPublishingMergeAdmissionV1)}, true)
}

// A legacy GitHub login cannot place Fleet writes, even on PDS18. The App's ready report is repository-scoped.
func TestFleetAppPublishingPlacement(t *testing.T) {
	legacy := []string{contract.PublishingHostCapability("github", "github.com", projectpublisher.Repo)}
	app := []string{projectpublisher.Capability}
	settings := runSettings{Repos: []projectRepo{{ID: "main", Remote: "https://github.com/" + projectpublisher.Repo + ".git"}}}
	remote := []string{projectpublisher.SourceCapability, string(contract.CapabilityArtifactStore)}
	for _, tt := range []struct {
		name, host string
		caps       []string
		appReady   bool
		wait, want RefusalCode
	}{
		{name: "publisher offline", host: "owner-mac", caps: remote, wait: RefusalHostOffline, want: RefusalHostOffline},
		{name: "publisher updating", host: "windows", caps: remote, wait: RefusalHostUpdating, want: RefusalHostUpdating},
		{name: "local publisher updating", host: projectpublisher.Executor, caps: app, wait: RefusalHostUpdating, want: RefusalHostUpdating},
		{name: "local legacy login", host: projectpublisher.Executor, caps: legacy, want: RefusalHostForge},
		{name: "online publisher lacks App route", host: "owner-mac", caps: remote, want: RefusalHostForge},
		{name: "remote candidate lacks source capabilities", host: "owner-mac", caps: app, appReady: true, want: RefusalHostForge},
		{name: "local App route ready", host: projectpublisher.Executor, caps: app, appReady: true},
		// T-FLT-1066: caps alone are not a route; a failed App login or unreadable holder makes publishing fail with 409.
		{name: "local App login failed", host: projectpublisher.Executor, caps: app, want: RefusalHostForge},
		{name: "remote App route ready", host: "owner-mac", caps: remote, appReady: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, reason, _ := hostProjectPublishingRefusal(tt.caps, settings, tt.host, tt.appReady, tt.wait)
			if code != tt.want || strings.Contains(reason, "hosts.yml") {
				t.Fatalf("got %q, %q, want code %q and GitHub App guidance", code, reason, tt.want)
			}
			if tt.wait != "" {
				def, _ := LookupRefusalCause(code)
				if def.Class != ClassPassing || !strings.Contains(reason, projectpublisher.Executor) {
					t.Fatalf("got class %q and reason %q, want a temporary publisher wait", def.Class, reason)
				}
			}
		})
	}
	settings.Repos[0].Remote = "https://github.com/invented/project.git"
	if code, _, _ := hostProjectPublishingRefusal(app, settings, projectpublisher.Executor, false, RefusalHostOffline); code != RefusalHostForge {
		t.Fatal("Fleet App capability authorized an unrelated legacy repository")
	}
	unconfigured := []string{contract.PublishingHostCapability("github", "github.com", "invented/project")}
	if code, _, _ := hostProjectPublishingRefusal(unconfigured, settings, "owner-mac", false, RefusalHostOffline); code != "" {
		t.Fatal("Fleet App availability affected an unrelated legacy repository")
	}
}

// A draft must skip a failed connection even when a host still advertises its repository capability.
func TestSelectPublishingMediator(t *testing.T) {
	legacy := contract.RepoRef{Provider: "gitlab", Host: "gitlab.ufobe.com", Slug: "gradus/dam"}
	app := contract.RepoRef{Provider: "github", Host: projectpublisher.Host, Slug: projectpublisher.Repo}
	gitlabCap := contract.PublishingHostCapability(legacy.Provider, legacy.Host, legacy.Slug)
	windows := publishingHostView{id: "windows", caps: []string{gitlabCap}, forgeLogins: &[]contract.ForgeLogin{
		{Provider: legacy.Provider, Host: legacy.Host, Ok: false},
	}}
	healthy := publishingHostView{id: "healthy", caps: []string{gitlabCap}, forgeLogins: &[]contract.ForgeLogin{
		{Provider: legacy.Provider, Host: legacy.Host, Ok: true},
	}}
	unobserved := publishingHostView{id: "unobserved", caps: []string{gitlabCap}, forgeLogins: &[]contract.ForgeLogin{
		{Provider: legacy.Provider, Host: "gitlab.com", Ok: false},
	}}
	appCaps := []string{projectpublisher.Capability, projectpublisher.SourceCapability}
	appFailed := publishingHostView{id: projectpublisher.Executor, caps: appCaps, forgeLogins: &[]contract.ForgeLogin{
		{Provider: app.Provider, Host: app.Host, Ok: true},
		{Provider: projectpublisher.Mode, Host: app.Host, Ok: false},
	}}
	appHealthy := publishingHostView{id: projectpublisher.Executor, caps: appCaps, forgeLogins: &[]contract.ForgeLogin{
		{Provider: app.Provider, Host: app.Host, Ok: false},
		{Provider: projectpublisher.Mode, Host: app.Host, Ok: true},
	}}
	remote := publishingHostView{id: "remote", caps: appHealthy.caps, forgeLogins: appHealthy.forgeLogins}

	for _, tt := range []struct {
		name     string
		ref      contract.RepoRef
		hosts    []publishingHostView
		excluded string
		want     string
	}{
		{name: "healthy fallback", ref: legacy, hosts: []publishingHostView{windows, healthy}, want: healthy.id},
		{name: "failed connection alone", ref: legacy, hosts: []publishingHostView{windows}},
		{name: "failed connection on pinned host", ref: legacy, hosts: []publishingHostView{windows, healthy}, excluded: healthy.id},
		{name: "another forge failure", ref: legacy, hosts: []publishingHostView{windows, unobserved}, want: unobserved.id},
		{name: "verified preferred", ref: legacy, hosts: []publishingHostView{unobserved, healthy}, want: healthy.id},
		{name: "failed App with healthy legacy login", ref: app, hosts: []publishingHostView{appFailed, remote}},
		{name: "healthy App with failed legacy login", ref: app, hosts: []publishingHostView{remote, appHealthy}, want: appHealthy.id},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := selectPublishingMediator(tt.hosts, tt.ref, func(h publishingHostView) bool { return h.id != tt.excluded }); got != tt.want {
				t.Errorf("mediator = %q, want %q", got, tt.want)
			}
		})
	}
	for _, tt := range []struct {
		host publishingHostView
		want bool
	}{{appFailed, false}, {appHealthy, true}, {remote, false}} {
		if got := publishingAppHostReady(nil, []publishingHostView{tt.host}); got != tt.want {
			t.Errorf("App relay host %q ready = %t, want %t", tt.host.id, got, tt.want)
		}
	}
}
