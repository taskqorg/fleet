package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func githubCIProbeFixture() (deliveryRecoveryTarget, githubCIPR, githubCIPR) {
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/repo"}
	target := deliveryRecoveryTarget{ref: ref, worker: db.DeliveryCIWorkersRow{Number: "42", Branch: "fleet/fixture", BaseBranch: "main"}}
	pr := githubCIPR{ID: 101, Number: 42, State: "open", Draft: ptr(false)}
	pr.Head.Ref, pr.Head.SHA = "fleet/fixture", strings.Repeat("a", 40)
	pr.Base.Ref, pr.Base.SHA = "main", strings.Repeat("b", 40)
	pr.Head.Repo.ID, pr.Head.Repo.FullName = 99, ref.Slug
	pr.Base.Repo.ID, pr.Base.Repo.FullName = 99, ref.Slug
	sibling := pr
	sibling.ID, sibling.Number, sibling.Base.Ref, sibling.Base.SHA = 102, 43, "release", strings.Repeat("c", 40)
	return target, pr, sibling
}

type githubCIProbeCase struct {
	name, mutation string
	want           int64
}

func githubCIProbeRead(t *testing.T, target deliveryRecoveryTarget, pr, sibling githubCIPR, mutation string) gitLabDeliveryRead {
	t.Helper()
	pullReads := 0
	return func(_ context.Context, tool string, args map[string]string) ([]byte, error) {
		switch tool {
		case "pull_get":
			if args["number"] != "42" {
				t.Fatal(args)
			}
			pullReads++
			reply := pr
			if mutation == "draft" {
				reply.Draft = ptr(true)
			}
			if mutation == "draft and base move" && pullReads == 2 {
				reply.Draft = ptr(true)
				reply.Base.SHA = strings.Repeat("e", 40)
			}
			if mutation == "missing first draft" && pullReads == 1 || mutation == "missing second draft" && pullReads == 2 {
				reply.Draft = nil
			}
			if mutation == "missing base sha" {
				reply.Base.SHA = ""
			}
			if mutation == "head moves" && pullReads == 2 {
				reply.Head.SHA = strings.Repeat("d", 40)
			}
			return jsonBytes(reply), nil
		case "delivery_required_checks":
			if args["ref"] != "main" {
				t.Fatal(args)
			}
			return jsonBytes([]doc{{"type": "required_status_checks", "parameters": doc{
				"required_status_checks": []doc{{"context": "go", "integration_id": 5}},
			}}}), nil
		case "delivery_required_branch":
			return jsonBytes(doc{"name": "main"}), nil
		case "delivery_check_runs":
			check := func(id, wf, job int, name string, links ...githubCIPR) doc {
				return doc{"id": id, "name": name, "head_sha": pr.Head.SHA, "status": "completed", "conclusion": "failure",
					"details_url": fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", target.ref.Slug, wf, job),
					"app":         doc{"id": 5, "slug": "github-actions"}, "pull_requests": links}
			}
			links := []githubCIPR{pr}
			switch mutation {
			case "no association":
				links = nil
			case "ambiguous association":
				links = append(links, sibling)
			case "wrong base":
				links[0].Base.Ref = "release"
			case "wrong id":
				links[0].ID = 1337
			case "wrong repo":
				links[0].Base.Repo.ID = 777
			}
			own := check(70, 12, 5, "go", links...)
			foreign := check(80, 14, 7, "go", sibling)
			optional := check(90, 13, 6, "optional", pr)
			checks := []doc{own, foreign, optional}
			if mutation == "only optional and sibling" {
				checks = []doc{foreign, optional}
			}
			if mutation == "newer unknown" {
				checks = append(checks, check(99, 15, 9, "go"))
			}
			total := len(checks)
			if mutation == "incomplete checks" {
				total++
			}
			return jsonBytes(doc{"total_count": total, "check_runs": checks}), nil
		case "delivery_check_annotations":
			return []byte("[]"), nil
		case "commit_status":
			return jsonBytes(doc{"sha": pr.Head.SHA, "statuses": []doc{}}), nil
		case "run_jobs":
			if args["run_id"] != "12" {
				t.Fatalf("selected unproved run %v", args)
			}
			url := "https://api.github.com/repos/" + target.ref.Slug + "/check-runs/70"
			if mutation == "wrong job backlink" {
				url = "https://api.github.com/repos/" + target.ref.Slug + "/check-runs/80"
			}
			return jsonBytes(doc{"total_count": 1, "jobs": []doc{{"id": 5, "run_id": 12, "head_sha": pr.Head.SHA,
				"status": "completed", "conclusion": "failure", "check_run_url": url}}}), nil
		default:
			t.Fatalf("unexpected tool %s", tool)
			return nil, nil
		}
	}
}

func TestGitHubCIProofVerifiesExactRequiredPRCheck(t *testing.T) {
	target, pr, sibling := githubCIProbeFixture()
	for _, tc := range []githubCIProbeCase{
		{"required 12 ignores same-head sibling 14 and optional 13", "", 12},
		{"draft admits exact observation only", "draft", 12},
		{"optional and sibling do not count", "only optional and sibling", 0},
		{"missing PR association remains unknown", "no association", 0},
		{"ambiguous PR association remains unknown", "ambiguous association", 0},
		{"different target branch remains unknown", "wrong base", 0},
		{"different stable PR ID remains unknown", "wrong id", 0},
		{"different repository remains unknown", "wrong repo", 0},
		{"newer unknown same-name check supersedes older proof", "newer unknown", 0},
		{"job without the selected check backlink remains unknown", "wrong job backlink", 0},
		{"changed PR during read disproves the original candidate", "head moves", 0},
		{"incomplete check list is refused", "incomplete checks", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := probeGitHubRequiredFailure(t.Context(), target, pr.Head.SHA, githubCIBroadPublication{}, githubCIProbeRead(t, target, pr, sibling, tc.mutation))
			got := result.proof
			if tc.mutation == "head moves" && result.publication.state != githubCIChanged {
				t.Fatalf("changed head was collapsed into unknown: %+v", result)
			}
			if tc.mutation == "incomplete checks" {
				if err == nil || got != nil {
					t.Fatalf("incomplete list got %+v err=%v", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == 0 {
				if got != nil {
					t.Fatalf("unproved case returned %+v", got)
				}
			} else if got == nil || got.RunID != tc.want || got.CheckID != 70 || got.JobID != 5 || got.PullID != pr.ID || got.Change != target.key() {
				t.Fatalf("exact proof %+v, want run %d", got, tc.want)
			}
		})
	}
}

func TestGitHubCIProofProviderWaitLeavesGlobalAvailable(t *testing.T) {
	e := openTestCoordinator(t, false)
	target, pr, sibling := githubCIProbeFixture()
	ctx, cancel := context.WithTimeout(e.ctx, 8*time.Second)
	defer cancel()
	read := githubCIProbeRead(t, target, pr, sibling, "")
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		result, err := probeGitHubRequiredFailure(ctx, target, pr.Head.SHA, githubCIBroadPublication{}, func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
			if tool == "delivery_check_runs" {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return read(ctx, tool, args)
		})
		proof := result.proof
		if err == nil && (proof == nil || proof.RunID != 12) {
			err = fmt.Errorf("bad proof: %+v", proof)
		}
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("probe did not reach provider")
	}
	writeCtx, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if err := e.appStore.Write(writeCtx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		_, err := q.tx.Exec(q.ctx(), `INSERT INTO task(id,title,state) VALUES('proof-lock-test','local fixture','queued')`)
		return err
	}); err != nil {
		t.Fatalf("unrelated writer while provider read blocked: %v", err)
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("probe did not finish")
	}
}

func TestGitHubCIProofUsesExistingGatewayTools(t *testing.T) {
	target, pr, sibling := githubCIProbeFixture()
	read := githubCIProbeRead(t, target, pr, sibling, "")
	bases := map[string]string{
		"pull_get": "", "delivery_required_checks": "pull_get", "delivery_required_branch": "pull_get",
		"delivery_check_runs": "run_jobs", "delivery_check_annotations": "run_jobs", "run_jobs": "",
	}
	got, err := probeGitHubRequiredFailure(t.Context(), target, pr.Head.SHA, githubCIBroadPublication{}, func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
		required, ok := bases[tool]
		if !ok {
			t.Fatalf("unexpected or new provider tool: %s", tool)
		}
		spec := gatewayProviders["github"].Tools[tool]
		if spec.Method != "GET" || !spec.Idempotent || deref(spec.CoordinatorRequires) != required {
			t.Fatalf("unexpected tool binding for %s: %+v", tool, spec)
		}
		args["owner"], args["repo"] = "invented", "repo"
		path, err := githubToolPath(tool, args)
		if err != nil || !strings.HasPrefix(path, "/repos/invented/repo/") {
			t.Fatalf("existing tool %s cannot address fixture repository: path=%q err=%v", tool, path, err)
		}
		return read(ctx, tool, args)
	})
	if err != nil || got.proof == nil {
		t.Fatalf("registered read path proof=%+v err=%v", got, err)
	}
}

func TestGitHubCIProofComparesFirstDedicatedBase(t *testing.T) {
	target, pr, sibling := githubCIProbeFixture()
	different := strings.Repeat("e", 40)
	for _, tc := range []struct {
		name, broadBase, mutation string
		state                     githubCIPublicationState
		proof                     bool
	}{
		{name: "known old base differs", broadBase: different, state: githubCIChanged},
		{name: "known base agrees", broadBase: pr.Base.SHA, state: githubCICurrent, proof: true},
		{name: "missing broad base does not disprove the current base", state: githubCICurrent, proof: true},
		{name: "invalid broad base does not disprove the current base", broadBase: "invalid", state: githubCICurrent, proof: true},
		{name: "missing dedicated base is unknown", broadBase: different, mutation: "missing base sha"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := probeGitHubRequiredFailure(t.Context(), target, pr.Head.SHA, githubCIBroadPublication{baseSHA: tc.broadBase}, githubCIProbeRead(t, target, pr, sibling, tc.mutation))
			if err != nil || result.publication.state != tc.state || (result.proof != nil) != tc.proof {
				t.Fatalf("probe=%+v, err=%v, want state=%q proof=%v", result, err, tc.state, tc.proof)
			}
			if tc.state == githubCIChanged && result.publication.priorBaseSHA != tc.broadBase {
				t.Fatalf("lost original broad base in the retained fence: %+v", result.publication)
			}
		})
	}
}

func TestGitHubCIProofUsesManagedReadyObservation(t *testing.T) {
	target, pr, sibling := githubCIProbeFixture()
	for _, tc := range []struct {
		name, mutation      string
		state               githubCIPublicationState
		proof, requireReady bool
	}{
		{name: "ready matches both exact reads", state: githubCICurrent, proof: true},
		{name: "draft at first exact read", mutation: "draft", state: githubCIChanged, requireReady: true},
		{name: "second exact read moves base and becomes draft", mutation: "draft and base move", state: githubCIChanged, requireReady: true},
		{name: "missing first draft remains unknown", mutation: "missing first draft"},
		{name: "missing second draft remains unknown", mutation: "missing second draft"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broad := githubCIBroadPublication{baseSHA: pr.Base.SHA, requireReady: true}
			result, err := probeGitHubRequiredFailure(t.Context(), target, pr.Head.SHA, broad, githubCIProbeRead(t, target, pr, sibling, tc.mutation))
			if err != nil || result.publication.state != tc.state || (result.proof != nil) != tc.proof || result.publication.requireReady != tc.requireReady {
				t.Fatalf("probe=%+v err=%v, want state=%q proof=%v require ready=%v", result, err, tc.state, tc.proof, tc.requireReady)
			}
		})
	}
}
