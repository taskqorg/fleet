package contract

import "strings"

const (
	GitHubHygiene = "github-hygiene"
	GitLabHygiene = "gitlab-hygiene"
	HygieneRead   = "settings_get"
	HygieneEnable = "settings_enable"
)

func ForgeHygieneProvider(provider string) bool {
	return provider == GitHubHygiene || provider == GitLabHygiene
}

// ForgeHygieneService also fences stale snapshot grants at the gateway.
func ForgeHygieneService(connection, provider, execution, project, actor, director string) bool {
	return connection == provider && ForgeHygieneProvider(provider) && actor == "coordinator" &&
		director == "" && project != "" && project != "*" && strings.HasPrefix(execution, connection+"-read:")
}

func ForgeHygieneSettingAllowed(provider, setting string) bool {
	switch provider {
	case GitHubHygiene:
		return setting == "delete_branch_on_merge"
	case GitLabHygiene:
		return setting == "remove_source_branch_after_merge" || setting == "only_allow_merge_if_pipeline_succeeds"
	}
	return false
}
