package main

import (
	"strings"
	"testing"

	"fleet/contract"
	"fleet/projectpublisher"
)

// T-FLT-1066: the Hosts route row names why a host has no repository App route, from the same predicates as placement.
func TestPublishingRouteMissing(t *testing.T) {
	ref := contract.RepoRef{Provider: "github", Host: projectpublisher.Host, Slug: projectpublisher.Repo}
	pubCaps := []string{projectpublisher.Capability, projectpublisher.SourceCapability, string(contract.CapabilityArtifactStore)}
	remote := []string{projectpublisher.SourceCapability, string(contract.CapabilityArtifactStore)}
	okLogin := &[]contract.ForgeLogin{{Provider: projectpublisher.Mode, Host: projectpublisher.Host, Ok: true}}
	badLogin := &[]contract.ForgeLogin{{Provider: projectpublisher.Mode, Host: projectpublisher.Host, Ok: false}}
	pub := func(caps []string, l *[]contract.ForgeLogin) publishingHostView {
		return publishingHostView{id: projectpublisher.Executor, caps: caps, forgeLogins: l}
	}
	updating := pub(pubCaps, okLogin)
	updating.updating = "9.9.9"
	for _, tt := range []struct {
		name   string
		online []publishingHostView
		host   string
		caps   []string
		want   string
	}{
		{"publisher itself ready", []publishingHostView{pub(pubCaps, okLogin)}, projectpublisher.Executor, pubCaps, ""},
		{"remote host ready", []publishingHostView{pub(pubCaps, okLogin)}, "owner-mac", remote, ""},
		{"publisher offline", nil, "owner-mac", remote, "offline"},
		{"App login failed on publisher", []publishingHostView{pub(pubCaps, badLogin)}, projectpublisher.Executor, pubCaps, "login failed"},
		{"App login failed seen from a remote host", []publishingHostView{pub(pubCaps, badLogin)}, "windows", remote, "login failed"},
		{"publisher lacks capabilities", []publishingHostView{pub(nil, okLogin)}, "windows", remote, "does not advertise"},
		{"publisher updating", []publishingHostView{updating}, "owner-mac", remote, "updating"},
		{"publisher with login failed and no App caps", []publishingHostView{pub(nil, badLogin)}, projectpublisher.Executor, nil, "login failed"},
		{"remote host lacks source capability", []publishingHostView{pub(pubCaps, okLogin)}, "windows", nil, "lacks the capabilities"},
	} {
		if got := publishingRouteMissing(nil, tt.online, tt.host, tt.caps, ref); (tt.want == "") != (got == "") || !strings.Contains(got, tt.want) {
			t.Errorf("%s: %q, want containing %q", tt.name, got, tt.want)
		}
	}
}
