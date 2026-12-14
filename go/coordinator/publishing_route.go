package main

import (
	"fleet/contract"
	"fleet/projectpublisher"
)

const (
	readinessCheckPublishingRoute = "publishing-route"
	readinessCausePublishingRoute = "publishing-route-missing"
)

// publishingRouteReadiness: the Fleet repository publishing route of one host as Hosts shows it: passed, or failed with
// the cause. It answers from the same predicates as placement and the publishing call (publishingHostHasRoute and
// publishingAppHostReady), so a passing row means neither refuses the host (T-FLT-1066). Hosts that carry no Fleet
// repository capability get no row.
func publishingRouteReadiness(q *Request, online []publishingHostView, hostID string, caps []string) (contract.HostReadinessEntry, bool) {
	ref := contract.RepoRef{Provider: "github", Host: projectpublisher.Host, Slug: projectpublisher.Repo}
	// The publisher always shows its row: a failed login removes its App capabilities, which must not hide the failure.
	if hostID != projectpublisher.Executor && !hostCapsHaveLegacyRepo(caps, ref) && !contract.HasCapability(caps, projectpublisher.Capability) && !contract.HasCapability(caps, projectpublisher.SourceCapability) {
		return contract.HostReadinessEntry{}, false
	}
	proj, target := "fleet", projectpublisher.Repo
	e := contract.HostReadinessEntry{Project: &proj, Check: readinessCheckPublishingRoute, Target: &target, State: contract.ReadinessProbeStatePassed}
	detail := publishingRouteMissing(q, online, hostID, caps, ref)
	if detail != "" {
		cause := readinessCausePublishingRoute
		e.State, e.Cause, e.Detail = contract.ReadinessProbeStateFailed, &cause, &detail
	}
	return e, true
}

func publishingRouteMissing(q *Request, online []publishingHostView, hostID string, caps []string, ref contract.RepoRef) string {
	var pub, self *publishingHostView
	for i := range online {
		if online[i].id == projectpublisher.Executor {
			pub = &online[i]
		}
		if online[i].id == hostID {
			self = &online[i]
		}
	}
	switch {
	case pub != nil && pub.updating != "":
		return projectpublisher.Executor + " is draining or updating to " + pub.updating
	case self != nil && self.updating != "":
		return hostID + " is draining or updating to " + self.updating
	case pub == nil:
		return projectpublisher.Executor + " is offline, so the repository App publisher is unreachable"
	case publishingForgeLoginRank(pub.forgeLogins, projectpublisher.Mode, projectpublisher.Host) >= publishingLoginFailed:
		return "GitHub App login failed on " + projectpublisher.Executor
	case !publishingAppExecutorReady(pub.caps):
		return projectpublisher.Executor + " does not advertise the repository App publisher capabilities"
	case !hostHolderAllowsProject(q, pub.holder, "fleet"):
		return projectpublisher.Executor + " holder has no Fleet project access"
	case !publishingHostHasRoute(caps, ref, hostID, true):
		return hostID + " lacks the capabilities for repository App publishing"
	}
	return ""
}
