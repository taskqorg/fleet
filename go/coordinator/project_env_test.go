package main

import (
	"encoding/json"
	"fmt"
	"testing"

	"fleet/contract"
)

func TestCheckDevEnvironment(t *testing.T) {
	podman := json.RawMessage(`["podman"]`)
	for _, c := range []struct {
		env   string
		tools json.RawMessage
		ok    bool
	}{
		{`{"build":"Dockerfile","workdir":"/app","services":[{"name":"db","image":"mysql:8.0","env":{"MYSQL_DATABASE":"video"}}],"setup":"composer install"}`, podman, true},
		{`{"image":"php:8.2-cli"}`, podman, true},
		{`{"image":"php:8.2-cli"}`, json.RawMessage(`["node"]`), false},
		{`{"image":"php:8.2-cli","build":"Dockerfile"}`, podman, false},
		{`{}`, podman, false},
		{`{"build":"../Dockerfile"}`, podman, false},
		{`{"image":"x","workdir":"/"}`, podman, false},
		{`{"image":"x","services":[{"name":"main","image":"y"}]}`, podman, false},
		{`{"image":"x","services":[{"name":"db","image":"y"},{"name":"db","image":"z"}]}`, podman, false},
		{`{"image":"x","ports":[80]}`, podman, false},
	} {
		if err := checkDevEnvironment(json.RawMessage(c.env), c.tools); (err == nil) != c.ok {
			t.Errorf("%s %s: err %v, want ok %v", c.env, c.tools, err, c.ok)
		}
	}
}

func TestProjectSettingsEnvironment(t *testing.T) {
	_, unknown, err := projectSettings(map[string]any{"execution": map[string]any{"tools": []any{"podman"}, "environment": map[string]any{"image": "php:8.2-cli"}}})
	if err != nil || len(unknown) != 0 {
		t.Fatalf("err %v unknown %v", err, unknown)
	}
	if _, _, err := projectSettings(map[string]any{"execution": map[string]any{"environment": map[string]any{"image": "php:8.2-cli"}}}); err == nil {
		t.Fatal("environment without podman accepted")
	}
}

func TestProjectSettingsNativeBun(t *testing.T) {
	for _, tc := range []struct {
		project, host, setting string
		ok                     bool
	}{
		{"cs", "pds18-native", `,"nativeBun":"1.3.13"`, true},
		{"cs", "pds18-native", "", true},
		{"cs", "pds18-native", `,"nativeBun":"1.3.14"`, false},
		{"cs", "owner-mac", `,"nativeBun":"1.3.13"`, false},
		{"fleet", "pds18-native", `,"nativeBun":"1.3.13"`, false},
	} {
		raw := json.RawMessage(fmt.Sprintf(`{"id":%q,"environments":[{"hostId":%q,"checkoutPath":"/checkout"%s}]}`, tc.project, tc.host, tc.setting))
		settings, unknown, err := projectSettings(raw)
		if (err == nil) != tc.ok || len(unknown) != 0 {
			t.Errorf("%s: error %v, unknown %v", raw, err, unknown)
		}
		if tc.ok {
			var environments []contract.ProjectEnvironment
			if err := json.Unmarshal(settings["environments"], &environments); err != nil || len(environments) != 1 ||
				(deref(environments[0].NativeBun) == "1.3.13") != (tc.setting != "") {
				t.Errorf("frozen environments: %s, %v", settings["environments"], err)
			}
		}
	}
}
