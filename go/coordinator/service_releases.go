package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"fleet/contract"
)

var systemReleaseUnit = regexp.MustCompile(`^[A-Za-z0-9_.@:-]+\.service$`)

// Project settings declare intent to connect a service. They carry no authority or observations.
func projectServiceReleases(raw json.RawMessage) ([]contract.ProjectServiceRelease, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var services []contract.ProjectServiceRelease
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&services); err != nil || services == nil {
		return nil, fail(400, "serviceReleases must be an array of service declarations")
	}
	seen := make(map[string]bool, len(services))
	for _, service := range services {
		connection := deref(service.Connection)
		if !idPattern.MatchString(service.Id) || seen[service.Id] ||
			strings.TrimSpace(service.Name) == "" || strings.TrimSpace(service.Environment) == "" ||
			!idPattern.MatchString(service.Server) || !systemReleaseUnit.MatchString(service.Unit) ||
			(connection != "" && !connName.MatchString(connection)) {
			return nil, fail(400, "Invalid or repeated system service declaration in serviceReleases")
		}
		seen[service.Id] = true
	}
	return services, nil
}

// The adapter resolves this tuple through a reviewed binding before it supplies an observation or authorization.
type serviceReleaseBinding struct {
	project, service, environment, server, unit, connection string
}

func systemReleaseBinding(project string, service contract.ProjectServiceRelease) serviceReleaseBinding {
	return serviceReleaseBinding{project, service.Id, service.Environment, service.Server, service.Unit, deref(service.Connection)}
}

type serviceReleaseObservation struct {
	binding                                            serviceReleaseBinding
	installed, candidate, rollback, outcome, auditTask string
	authorizedIntent                                   serviceReleaseIntent
	approvalReceipt                                    string
	checkedAt, validUntil                              int64
	healthy                                            *bool
}

func serviceReleaseStatus(binding serviceReleaseBinding, service contract.ProjectServiceRelease, observation *serviceReleaseObservation, approvalPending, approved bool, now int64) contract.ProjectServiceReleaseStatus {
	status := contract.ProjectServiceReleaseStatus{
		Id: service.Id, Name: service.Name, Environment: service.Environment, Unit: service.Unit, Readiness: "unverified",
	}
	if binding.connection == "" {
		status.Readiness = "endpoint_missing"
		return status
	}
	if observation == nil || observation.binding != binding || observation.checkedAt <= 0 || observation.checkedAt > now {
		return status
	}
	if observation.outcome == "rollback_failed" {
		status.Outcome, status.AuditTask = ptr(observation.outcome), optStr(observation.auditTask)
		return status
	}
	if observation.validUntil <= now {
		return status
	}
	status.Outcome, status.AuditTask = optStr(observation.outcome), optStr(observation.auditTask)
	status.CheckedAt, status.ValidUntil, status.Healthy = ptr(observation.checkedAt), ptr(observation.validUntil), observation.healthy
	status.Installed, status.Candidate, status.Rollback = optStr(observation.installed), optStr(observation.candidate), optStr(observation.rollback)
	if observation.healthy == nil || !*observation.healthy || observation.installed == "" || observation.candidate == "" ||
		observation.installed != observation.rollback || observation.installed == observation.candidate || observation.outcome == "verifying" {
		return status
	}
	switch {
	case approved:
		status.Readiness = "ready"
	case approvalPending:
		status.Readiness = "awaiting_approval"
	}
	return status
}

func declaredServiceReleaseStatuses(project string, services []contract.ProjectServiceRelease) []contract.ProjectServiceReleaseStatus {
	var statuses []contract.ProjectServiceReleaseStatus
	for _, service := range services {
		// The reviewed provider and authorization verifier are pending. Authored settings only describe the service.
		statuses = append(statuses, serviceReleaseStatus(systemReleaseBinding(project, service), service, nil, false, false, 0))
	}
	return statuses
}

type serviceReleaseIntent struct {
	binding                                       serviceReleaseBinding
	id, actor, action, current, desired, rollback string
}

type serviceReleaseAuthorization struct {
	intent    serviceReleaseIntent
	receipt   string
	expiresAt int64
}

// Apply must atomically claim the exact authorized intent, compare the expected running revision and
// own any automatic rollback. Observe reads independently by binding and intent. Neither accepts a URL or command.
type serviceReleaseProvider interface {
	apply(context.Context, serviceReleaseAuthorization) error
	observe(context.Context, serviceReleaseBinding, string) (serviceReleaseObservation, error)
}

// No provider or authorization verifier is registered in Fleet yet. This boundary is exercised in isolation.
func runServiceRelease(ctx context.Context, binding serviceReleaseBinding, intent serviceReleaseIntent, approval *serviceReleaseAuthorization, provider serviceReleaseProvider, now int64) (serviceReleaseObservation, error) {
	if binding.connection == "" || provider == nil {
		return serviceReleaseObservation{}, errors.New("verified release endpoint unavailable")
	}
	if intent.binding != binding || intent.id == "" || intent.actor == "" || intent.current == "" ||
		intent.desired == "" || intent.desired == intent.current ||
		(intent.action != "activate" && intent.action != "rollback") ||
		(intent.action == "activate" && intent.rollback != intent.current) ||
		(intent.action == "rollback" && intent.rollback != "") {
		return serviceReleaseObservation{}, errors.New("release intent does not match the service scope")
	}
	if approval == nil || approval.intent != intent || approval.receipt == "" || approval.expiresAt <= now {
		return serviceReleaseObservation{}, errors.New("exact release authorization unavailable")
	}
	_ = provider.apply(ctx, *approval)
	// A lost apply reply may still have changed the service. Reconcile this intent with the read-only operation.
	status, err := provider.observe(ctx, binding, intent.id)
	if err != nil || status.binding != binding || status.authorizedIntent != intent || status.approvalReceipt != approval.receipt || status.checkedAt < now || status.validUntil <= status.checkedAt {
		return serviceReleaseObservation{}, errors.New("release outcome unavailable; reconcile this intent before retrying")
	}
	switch status.outcome {
	case "released":
		if status.installed != intent.desired || status.healthy == nil || !*status.healthy {
			return serviceReleaseObservation{}, errors.New("release revision or health unverified")
		}
	case "rolled_back":
		if intent.action != "activate" || status.installed != intent.rollback || status.healthy == nil || !*status.healthy {
			return serviceReleaseObservation{}, errors.New("rollback revision or health unverified")
		}
	case "rollback_failed":
		status.installed, status.healthy = "", nil
	case "refused", "verifying":
	default:
		return serviceReleaseObservation{}, errors.New("release outcome unverified")
	}
	return status, nil
}
