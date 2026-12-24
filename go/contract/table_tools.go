package contract

// FleetTableTools names the tools that serve the tables of Fleet's own database that its read grant leaves out. The
// gateway names them in a refused read; such a refusal opens no agent-gap finding.
var FleetTableTools = map[string]string{
	"problem":                    "problem_get or problems_list",
	"task_delivery_result":       "task_get or delivery_status",
	"task_delivery_verification": "task_get or delivery_status",
	"task_site_release":          "delivery_status or publishing_status",
	"youtrack_binding":           "the YouTrack tools",
	"youtrack_task":              "the YouTrack tools",
	"youtrack_comment_work":      "the YouTrack tools",
}
