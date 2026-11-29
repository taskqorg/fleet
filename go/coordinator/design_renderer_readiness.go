package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"fleet/contract"
)

func init() {
	op("design_renderer_readiness", getDesignRendererReadiness)
}

func getDesignRendererReadiness(q *Request, _ *contract.DesignRendererReadinessRequest) (contract.DesignRendererReadinessReply, error) {
	var result contract.DesignRendererReadinessReply
	if !mayAccessProjectID(q.person, "fleet") || q.caller != nil && q.caller.ProjectID != "fleet" {
		return result, fail(403, "Renderer readiness is scoped to project fleet")
	}
	if q.agent != "" {
		execution, err := getExecution(q, strings.TrimPrefix(q.agent, "execution:"))
		if err != nil || execution.ProjectID != "fleet" || deref(execution.HostID) != contract.DesignCaptureHost {
			return result, fail(403, "Renderer readiness requires a Fleet execution on PDS18")
		}
	}
	unknown := contract.RendererQualification{State: contract.RendererQualificationStateUnconfirmed, Reason: new("updater_receipt_unavailable")}
	if pds18Host() != contract.DesignCaptureHost {
		return unknown, nil
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(pds18StateFile), contract.RendererReadinessFilename))
	if err != nil || json.Unmarshal(raw, &result) != nil || contract.Check(&result, "") != nil {
		return unknown, nil
	}
	if result.State == contract.RendererQualificationStateChecked &&
		(result.Checks == nil || !result.Checks.Cleanup || result.At == nil || !forgeSHAPattern.MatchString(deref(result.ReleaseCommit)) ||
			!validDesignHash(deref(result.ReleaseSha256)) || !validDesignHash(deref(result.LaunchSha256))) {
		return unknown, nil
	}
	return result, nil
}
