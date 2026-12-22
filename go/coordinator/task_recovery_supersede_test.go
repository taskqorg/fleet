package main

import (
	"strings"
	"testing"
)

func TestInstalledSupersedingDelivery(t *testing.T) {
	policy := deliveryProjectPolicy{repos: map[string]bool{"github.com/taskqorg/fleet": true}}
	sha := strings.Repeat("a", 40)
	pr := deliveryMergedPR{Repo: githubPublicRepo, Number: 12, URL: "https://github.com/taskqorg/fleet/pull/12",
		HeadSHA: sha, MergeSHA: sha, ReleaseTarget: sha, Release: "ui-1.261201.1-v1.261201.4", ReleaseCovered: true,
		Stage: "installed", Delivered: true, MergedAt: "2026-12-01T00:00:00Z", DeliveredAt: "2026-12-01T00:01:00Z",
		InstalledOn: []taskDeliveryHostProof{{Target: "site", Version: "1.261201.4"}}}
	if !installedSupersedingDelivery(pr, policy) {
		t.Fatal("verified site installation was refused")
	}
	for _, tc := range []struct {
		name   string
		change func(*deliveryMergedPR)
	}{
		{"rollback", func(p *deliveryMergedPR) { p.RollbackConfirmed = true }},
		{"no merge SHA", func(p *deliveryMergedPR) { p.MergeSHA = "" }},
		{"no release ancestry", func(p *deliveryMergedPR) { p.ReleaseCovered = false }},
		{"repo outside project", func(p *deliveryMergedPR) { p.Repo = "fixture/other" }},
		{"no site proof", func(p *deliveryMergedPR) {
			p.InstalledOn = []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261201.4"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proof := pr
			tc.change(&proof)
			if installedSupersedingDelivery(proof, policy) {
				t.Fatal("accepted invalid installation proof")
			}
		})
	}
}
