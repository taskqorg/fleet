package main

import (
	"strings"
	"testing"

	"fleet/contract"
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
