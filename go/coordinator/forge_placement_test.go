package main

import "testing"

func TestHostLacksEnvironment(t *testing.T) {
	cos := []projectEnvironment{{HostID: "owner-mac"}, {HostID: "pds18-native"}}
	for host, want := range map[string]bool{"windows": true, "owner-mac": false, "pds18-native": false} {
		if got := hostLacksEnvironment(cos, host); got != want {
			t.Errorf("%s: lacks = %v, want %v", host, got, want)
		}
	}
	if hostLacksEnvironment(nil, "windows") {
		t.Error("a project with no environments declares no host list")
	}
}

func TestPlacementMisfireDoesNotCountAsRetry(t *testing.T) {
	cos := []projectEnvironment{{HostID: "owner-mac"}}
	win, mac := "windows", "owner-mac"
	for name, tc := range map[string]struct {
		run  agentExecution
		want bool
	}{
		"outside environments": {agentExecution{HostID: &win, Error: "preparation failed: project-forge-unready"}, true},
		"inside environments":  {agentExecution{HostID: &mac, Error: "preparation failed: project-forge-unready"}, false},
		"another failure":      {agentExecution{HostID: &win, Error: "preparation failed: git"}, false},
	} {
		if got := placementMisfireIn(&tc.run, cos); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

func TestSettingsOnlyRevisionKeepsPreparation(t *testing.T) {
	repo := `{"id":"r","remote":"https://github.com/o/r"}`
	before := rawObject{"repos": []byte(`[` + repo + `]`), "execution": []byte(`{"forge":true,"profiles":["worker"]}`)}
	after := rawObject{"repos": []byte(`[` + repo + `]`), "execution": []byte(`{"forge":true,"profiles":["worker","pm"]}`)}
	if shouldAutoPrepareProject(false, before, after) {
		t.Fatal("a profiles-only revision restarted preparation")
	}
}
