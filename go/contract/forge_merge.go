package contract

import (
	"fmt"
	"strings"
)

const (
	ForgePermissionDenied = "project-forge-permission-denied"
	ForgeMergeScopeCheck  = "merge_permission_check"
)

type ForgeMergePermission struct {
	Actor                string `json:"actor,omitempty"`
	Rule                 string `json:"rule,omitempty"`
	Reason               string `json:"reason,omitempty"`
	Repository           bool   `json:"repositoryVisible"`
	CanMerge             *bool  `json:"canMerge,omitempty"`
	RequireGreenPipeline *bool  `json:"requireGreenPipeline,omitempty"`
	AllowSkippedPipeline *bool  `json:"allowSkippedPipeline,omitempty"`
	DeleteSourceBranch   *bool  `json:"deleteSourceBranch,omitempty"`
}

func (p ForgeMergePermission) Detail() string {
	actor, rule := p.Actor, p.Rule
	if actor == "" {
		actor = "unknown"
	}
	if rule == "" {
		rule = "unknown"
	}
	detail := "actor " + actor + ", rule " + rule
	if p.Reason != "" {
		detail += ", " + p.Reason
	}
	return detail
}

func MergePermissionError(status int, base string, p ForgeMergePermission) error {
	return fmt.Errorf("%s: HTTP %d on %s (%s). Stop this delivery attempt and report the refusal in the task", ForgePermissionDenied, status, base, p.Detail())
}

func IsMergePermissionError(message string) bool {
	return strings.HasPrefix(message, ForgePermissionDenied+": HTTP 401 on ") ||
		strings.HasPrefix(message, ForgePermissionDenied+": HTTP 403 on ")
}

// IsMergeRefusal reports an answer by which this call did nothing at the forge: no merge and no auto-merge. An earlier call
// may have done either.
func IsMergeRefusal(message string) bool {
	return IsMergePermissionError(message) || strings.HasPrefix(message, PublishingMergeRefused)
}

func MergePermissionProblemDetail(message, code string) string {
	if code == "" {
		return message
	}
	return message + ". Include " + code + " in the task report so Fleet can resume after the permission is restored"
}

func ForgeMergeTarget(remote, branch string) string {
	return remote + " @ " + branch
}
