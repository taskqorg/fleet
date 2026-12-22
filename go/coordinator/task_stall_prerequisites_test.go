package main

import (
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

// A stale generic card must neither block a known prerequisite nor replace an
// authorized decision. Exercise the question operation and the work-stall audit
// against synthetic retained records, without running a trigger or forge call.
var granted = true

func seedStallPublication(t *testing.T, e *testCoordEnv, project string, target deliveryBlocker, url string) {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value)
		VALUES($1,'publishing:fixture','publish_draft',$2,'fleet',$3)`,
		newID(), project, jsonBytes(doc{"provider": target.Provider, "host": target.Host, "repo": target.Repo,
			"number": target.Number, "branch": target.Branch, "headSha": target.Head, "sourceExecutionId": target.Execution,
			"url": url, "state": "OPEN"}))
}

func TestObservationMatchesInstalledChange(t *testing.T) {
	gh := deliveryMergedPR{Repo: "taskqorg/fleet", Number: 2079, URL: "https://github.com/taskqorg/fleet/pull/2079", MergedAt: "2026-12-13T22:30:00Z"}
	gl := deliveryMergedPR{Repo: "gradus/dam", Number: 42, URL: "https://gitlab.example.com/gradus/dam/-/merge_requests/42", MergedAt: "2026-12-13T22:30:00Z"}
	for _, tc := range []struct {
		name  string
		text  string
		watch string
		pr    deliveryMergedPR
		want  bool
	}{
		{"bare PR matches installed repo", "Read-only T-FLT-1000 / P-2882 follow-up. Fleet delivery_history PR #2079 recorded uiOnSite.", "", gh, true},
		{"same repo URL", "Read-only T-FLT-1000 follow-up. https://github.com/taskqorg/fleet/pull/2079 installed.", "", gh, true},
		{"other repo URL", "Read-only T-FLT-1000 follow-up. https://github.com/other/repo/pull/2079 installed.", "", gh, false},
		{"same repo short ref", "Read-only T-FLT-1000 follow-up. taskqorg/fleet#2079 installed.", "", gh, true},
		{"other repo short ref", "Read-only T-FLT-1000 follow-up. other/repo#2079 installed.", "", gh, false},
		{"same repo prefixed prose", "Read-only T-FLT-1000 follow-up. taskqorg/fleet PR #2079 installed.", "", gh, true},
		{"other repo prefixed prose", "Read-only T-FLT-1000 follow-up. other/repo PR #2079 installed.", "", gh, false},
		{"other repo paren prose", "Read-only T-FLT-1000 follow-up. PR #2079 (other/repo) installed.", "", gh, false},
		{"other repo in prose", "Read-only T-FLT-1000 follow-up. PR #2079 in other/repo installed.", "", gh, false},
		{"other number", "Read-only T-FLT-1000 follow-up. PR #2080 installed.", "", gh, false},
		{"watch URL mismatch", "Read-only T-FLT-1000 follow-up. PR #2079 installed.", `{"pullRequestUrl":"https://github.com/other/repo/pull/2079"}`, gh, false},
		{"watch URL match", "Read-only T-FLT-1000 follow-up. PR #2079 installed.", `{"pullRequestUrl":"https://github.com/taskqorg/fleet/pull/2079"}`, gh, true},
		{"gitlab same repo URL", "Observe T-DAM-1 https://gitlab.example.com/gradus/dam/-/merge_requests/42 installed.", "", gl, true},
		{"gitlab other repo URL", "Observe T-DAM-1 https://gitlab.example.com/other/dam/-/merge_requests/42 installed.", "", gl, false},
		{"gitlab other repo short", "Observe T-DAM-1 other/dam!42 installed.", "", gl, false},
		{"gitlab PR kind mismatch", "Observe T-DAM-1 PR #42 installed.", "", gl, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := db.Trigger{Text: tc.text}
			if tc.watch != "" {
				tr.DeliveryWatch = []byte(tc.watch)
			}
			if got := observationMatchesInstalledChange(tr, tc.pr); got != tc.want {
				t.Fatalf("observationMatchesInstalledChange = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestGrantMarkerOnlyOnGrantAuthority(t *testing.T) {
	for _, authority := range []contract.DeliveryAuthorityKind{"external_authority", "product_decision", "project_grant", "project_policy"} {
		d := contract.DeliveryAuthorityDecision{Authority: authority, Check: "c", Diagnosis: "d", Attempts: "a", Uncertainty: "u", Waiting: "w", Recommendation: "Allow",
			Choices: []contract.DeliveryAuthorityChoice{{Label: "Allow", Consequence: "x", Grants: &granted}, {Label: "Keep", Consequence: "y"}}}
		_, _, _, err := deliveryAuthorityCopy("title", d)
		grant := authority == "project_grant" || authority == "project_policy"
		if (err == nil) != grant {
			t.Errorf("%s: err=%v, want accepted=%v", authority, err, grant)
		}
	}
	allow := contract.DeliveryAuthorityChoice{Label: "Allow", Consequence: "x", Grants: &granted}
	keep := contract.DeliveryAuthorityChoice{Label: "Keep", Consequence: "y"}
	markedKeep := keep
	markedKeep.Grants = &granted
	for _, tc := range []struct {
		name           string
		recommendation string
		choices        []contract.DeliveryAuthorityChoice
		ok             bool
	}{
		{"one marked recommended choice", "Allow", []contract.DeliveryAuthorityChoice{allow, keep}, true},
		{"marked decline", "Allow", []contract.DeliveryAuthorityChoice{{Label: "Allow", Consequence: "x"}, markedKeep}, false},
		{"every choice marked", "Allow", []contract.DeliveryAuthorityChoice{allow, markedKeep}, false},
		{"marked choice not recommended", "Keep", []contract.DeliveryAuthorityChoice{allow, keep}, false},
	} {
		d := contract.DeliveryAuthorityDecision{Authority: "project_grant", Check: "c", Diagnosis: "d", Attempts: "a", Uncertainty: "u", Waiting: "w",
			Recommendation: tc.recommendation, Choices: tc.choices}
		_, _, card, err := deliveryAuthorityCopy("title", d)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err=%v, want accepted=%v", tc.name, err, tc.ok)
		}
		if tc.ok && !strings.Contains(card, "Allow — x "+grantingChoiceNote) {
			t.Errorf("%s: card %q does not show which answer approves", tc.name, card)
		}
	}
}
