package main

import (
	"os"
	osexec "os/exec"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestReleaseWorkflow(t *testing.T) {
	var workflow struct {
		On struct {
			Push struct {
				Branches []string `yaml:"branches"`
			} `yaml:"push"`
			Schedule []struct {
				Cron string `yaml:"cron"`
			} `yaml:"schedule"`
			Dispatch map[string]any `yaml:"workflow_dispatch"`
		} `yaml:"on"`
		Concurrency struct {
			Group            string `yaml:"group"`
			CancelInProgress bool   `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
		Jobs map[string]struct {
			Steps []struct {
				ID   string `yaml:"id"`
				Name string `yaml:"name"`
				If   string `yaml:"if"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	data, err := os.ReadFile("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(workflow.On.Push.Branches, []string{"main"}) || workflow.On.Dispatch == nil {
		t.Fatal("release must run on pushes to main and support manual dispatch")
	}
	if len(workflow.On.Schedule) != 1 || workflow.On.Schedule[0].Cron != "6,26,46 * * * *" {
		t.Fatal("release must retain the recovery schedule")
	}
	if workflow.Concurrency.Group != "release" || workflow.Concurrency.CancelInProgress {
		t.Fatal("release runs must share the release lock and let the active run finish")
	}

	var pace string
	for _, step := range workflow.Jobs["gate"].Steps {
		if step.ID == "check" {
			break
		}
		if step.ID == "pace" {
			if step.If != "github.event_name != 'workflow_dispatch' && env.PAUSE == ''" {
				t.Fatal("push and recovery runs must both pace, with bypasses for pause and manual dispatch")
			}
			if step.Name != releaseSlotStep {
				t.Fatal("delivery history must recognize the pacing step")
			}
			pace = step.Run
		}
	}
	if pace == "" {
		t.Fatal("pacing must run before candidate selection")
	}

	// Stub the queue read and advance the pacing clock without waiting.
	const stub = `
unset SECONDS
SECONDS=0
timeout() { shift; "$@"; }
gh() {
  [[ "$1 $2 $3 $4 $5 $6" == "api graphql -f owner=test -f name=fleet" ]] || return 2
  [[ "$8" == *'mergeQueue(branch:"main"){entries(first:1){totalCount}}'* ]] || return 2
  [[ "${10}" == .data.repository.mergeQueue.entries.totalCount ]] || return 2
  case "$QUEUE" in
    idle) echo 0 ;;
    draining) if (( SECONDS < 60 )); then echo 2; else echo 0; fi ;;
    busy) echo 1 ;;
    missing) echo null ;;
    failed) return 1 ;;
  esac
}
sleep() { echo "sleep $1"; SECONDS=$((SECONDS + $1)); }
`
	for _, tc := range []struct {
		queue, result string
		sleeps        int
	}{
		{"idle", "Main merge queue is empty", 0},
		{"draining", "Main merge queue is empty", 2},
		{"busy", "Merge queue wait reached five minutes", 10},
		{"missing", "::warning::Main merge queue state unknown", 0},
		{"failed", "::warning::Main merge queue state unknown", 0},
	} {
		t.Run(tc.queue, func(t *testing.T) {
			cmd := osexec.Command("bash", "-e", "-c", stub+pace)
			cmd.Env = append(os.Environ(), "GH_REPO=test/fleet", "QUEUE="+tc.queue)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("pacing failed: %v\n%s", err, out)
			}
			var sleeps int
			for _, line := range strings.Split(string(out), "\n") {
				if strings.HasPrefix(line, "sleep ") {
					if line != "sleep 30" {
						t.Fatalf("unexpected pacing interval %q", line)
					}
					sleeps++
				}
			}
			if sleeps != tc.sleeps || !strings.Contains(string(out), tc.result) {
				t.Fatalf("got %d waits, want %d and %q\n%s", sleeps, tc.sleeps, tc.result, out)
			}
		})
	}
}
