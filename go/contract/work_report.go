package contract

const WorkReportOperation = "analytics_work_report"

// WorkReportCheckTool is the tool boundary of a dedicated work-report check.
func WorkReportCheckTool(name string) bool {
	return name == WorkReportOperation || name == "worker_done"
}
