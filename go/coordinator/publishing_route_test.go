package main

import (
	"testing"

	"fleet/contract"
	"fleet/projectpublisher"
)

// An update or drain of PDS18 never refuses the publishing calls of tasks already running: the App route stays ready.
func TestPublishingAppHostReadyWhilePublisherUpdating(t *testing.T) {
	caps := []string{projectpublisher.Capability, projectpublisher.SourceCapability}
	ok := &[]contract.ForgeLogin{{Provider: projectpublisher.Mode, Host: projectpublisher.Host, Ok: true}}
	h := publishingHostView{id: projectpublisher.Executor, caps: caps, forgeLogins: ok, updating: "9.9.9"}
	if !publishingAppHostReady(nil, []publishingHostView{h}) {
		t.Fatal("publishing call refused while the publisher is updating")
	}
}
