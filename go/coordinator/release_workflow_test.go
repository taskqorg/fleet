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
				ID  string `yaml:"id"`
				If  string `yaml:"if"`
				Run string `yaml:"run"`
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
		t.Fatal("recovery schedule must start one minute before the release train slots")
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
			pace = step.Run
		}
	}
	if pace == "" {
		t.Fatal("pacing must run before candidate selection")
	}

	// 1800000000 is 08:00:00 UTC. Stub the runner's clock, run API and sleep.
	const stub = `
gh() {
  [ "$1 $2" = "api repos/test/fleet/actions/runs/1" ] || return 1
  [ -n "$CREATED" ] || return 1
  echo "$CREATED"
}
date() { echo "$NOW"; }
sleep() { echo "sleep $1"; }
`
	for _, tc := range []struct{ name, created, now, want string }{
		{"first push", "1800000300", "1800000305", "sleep 115"},
		{"concurrent push uses same slot", "1800000330", "1800000335", "sleep 85"},
		{"queued past slot", "1800000330", "1800000480", ""},
		{"push at slot starts next batch", "1800000420", "1800000425", "sleep 1195"},
		{"delayed recovery takes the next slot", "1800000660", "1800000780", "sleep 840"},
		{"unavailable run API", "", "1800000305", "sleep 115"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := osexec.Command("bash", "-e", "-c", stub+pace)
			cmd.Env = append(os.Environ(), "GH_REPO=test/fleet", "GITHUB_RUN_ID=1", "CREATED="+tc.created, "NOW="+tc.now)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("pacing failed: %v\n%s", err, out)
			}
			var slept []string
			for _, line := range strings.Split(string(out), "\n") {
				if strings.HasPrefix(line, "sleep ") {
					slept = append(slept, line)
				}
			}
			if got := strings.Join(slept, "\n"); got != tc.want {
				t.Fatalf("sleep = %q, want %q\n%s", got, tc.want, out)
			}
		})
	}
}
