package main

import (
	"testing"
)

func TestShouldAutoPrepareProject(t *testing.T) {
	noRepo := rawObject{"id": jsonBytes("p"), "name": jsonBytes("P")}
	withRepo := rawObject{
		"id":    jsonBytes("p"),
		"name":  jsonBytes("P"),
		"repos": jsonBytes([]doc{{"id": "main", "remote": "https://github.com/taskqorg/demo.git", "forge": "github"}}),
	}
	withForge := rawObject{
		"id":        jsonBytes("p"),
		"name":      jsonBytes("P"),
		"repos":     jsonBytes([]doc{{"id": "main", "remote": "https://github.com/taskqorg/demo.git", "forge": "github"}}),
		"execution": jsonBytes(doc{"forge": true}),
	}
	changedRemote := rawObject{
		"id":    jsonBytes("p"),
		"name":  jsonBytes("P"),
		"repos": jsonBytes([]doc{{"id": "main", "remote": "https://github.com/taskqorg/demo-v2.git", "forge": "github"}}),
	}
	for _, tc := range []struct {
		name          string
		create        bool
		before, after rawObject
		want          bool
	}{
		{"create without repo", true, nil, noRepo, false},
		{"create with repo", true, nil, withRepo, true},
		{"update adds repo", false, noRepo, withRepo, true},
		{"update unchanged repo", false, withRepo, withRepo, false},
		{"update changes remote", false, withRepo, changedRemote, true},
		{"update enables forge", false, withRepo, withForge, true},
		{"update keeps forge", false, withForge, withForge, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldAutoPrepareProject(tc.create, tc.before, tc.after); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
