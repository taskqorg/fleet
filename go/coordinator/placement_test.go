package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/phaseadmission"
	"fleet/projectpublisher"
)

// L8 Placement: which route takes a run, and whether a run without a route waits or ends. The failures are a run on a
// route that cannot serve it, and a queue that stops while a route is free.
func TestPlacement(t *testing.T) {
	t.Run("public limits snapshot", checkPublicLimitsSnapshot)
	t.Run("heavy command queue bypass", checkHeavyCommandQueueBypass)

	check := func(what string, got, want bool) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %t, want %t", what, got, want)
		}
	}
	route := func(harness, cause string) *candidate {
		c := &candidate{Harness: harness, Host: "h", Cause: cause}
		if cause != "" {
			c.Skipped = "refused: " + cause
		}
		return c
	}

	// Shares: claude has all of them, codex none.
	for _, c := range []struct {
		name   string
		routes []*candidate
		want   string // the harness that takes the run; empty: it waits
	}{
		{"a free route", []*candidate{route("claude", ""), route("codex", "")}, "claude"},
		{"paused: a kind without a share helps out", []*candidate{route("claude", "subscription:s:paused"), route("codex", "")}, "codex"},
		{"out of quota", []*candidate{route("claude", "subscription:s:limit"), route("codex", "")}, "codex"},
		{"host offline", []*candidate{route("claude", "host:h:offline"), route("codex", "")}, "codex"},
		{"host updating", []*candidate{route("claude", "host:h:updating"), route("codex", "")}, "codex"},
		{"no subscription for it", []*candidate{route("claude", "director:alex:fleet:claude"), route("codex", "")}, "codex"},
		{"its subscription lacks the model", []*candidate{route("claude", "subscription:s:model:sonnet"), route("codex", "")}, "codex"},
		{"only busy: it waits", []*candidate{route("claude", "host:h:concurrency"), route("codex", "")}, ""},
		{"everything paused", []*candidate{route("claude", "subscription:s:paused"), route("codex", "subscription:c:paused")}, ""},
	} {
		best, _, _ := dispatchChoice(orderBalanceDraw("conversation", []int64{0, 0, 10}, c.routes))
		if best == nil {
			best = &candidate{}
		}
		if best.Harness != c.want {
			t.Errorf("%s: %q takes the run, want %q", c.name, best.Harness, c.want)
		}
	}
	// A pause or an excluded host names the wait, and a pause opens its Problem, only when no other route is refused.
	paused, memory, excluded := route("codex", "subscription:s:paused"), route("codex", "host:h:overloaded"), route("codex", "placement:only:host")
	down := route("codex", "route:h:codex:down")
	paused.Subscription, memory.quotaPassed = &candidateSubscription{ID: "s"}, true
	for _, c := range []struct {
		routes   []*candidate
		wait     *candidate
		problems int
	}{
		{[]*candidate{paused, excluded, route("codex", "host:h:tool:node"), down, memory}, memory, 0},
		{[]*candidate{paused, excluded, route("codex", "host:h:tool:node"), down}, down, 0},
		{[]*candidate{excluded, paused, memory}, memory, 0},
		{[]*candidate{paused, excluded}, paused, 1},
	} {
		st := &dispatchStalls{subscriptions: map[string]subscriptionStall{}}
		st.addSubscriptions(c.routes, "run", 1)
		if _, wait, _ := dispatchChoice(c.routes); wait != c.wait || len(st.subscriptions) != c.problems {
			t.Errorf("the wait is named by %+v with %d Problems, want %+v with %d", wait, len(st.subscriptions), c.wait, c.problems)
		}
	}
	check("a memory wait is named without its host", placementStallLabel(RefusalHostOverloaded, "h has 4.6 GB free, a start needs 5.0 GB") == "Eligible hosts lack free memory for a start", true)
	// With shares for every kind, the kind drawn for a run that cannot run it hands the run on.
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		best, _, _ := dispatchChoice(orderBalanceDraw(id, []int64{4, 4, 2}, []*candidate{route("codex", "host:h:offline"), route("antigravity", ""), route("claude", "")}))
		check("run "+id+" finds a free kind", best != nil && best.Harness != "codex", true)
	}

	// A placeholder in the task's text is no path of a host.
	for text, want := range map[string]string{"see /home/<code>…</code>": "", "`/home/u/sessions/.../worktree`": "", `C:\<name>\x`: "", "/home/u/x.": "/home/u/x", "/home/u/../v": "/home/u/../v"} {
		check("paths named by "+text, strings.Join(taskNamedPaths(text), " ") == want, true)
	}

	// No route at all: a refusal that no later pass lifts ends the run, anything else waits.
	for _, c := range []struct {
		name   string
		causes []string
		want   bool
	}{
		{"the path is on no host", []string{"host:a:path-missing", "host:b:roots:x"}, true},
		{"the other host is excluded", []string{"host:a:path-missing", "placement:only:host"}, true},
		{"the other host is busy", []string{"host:a:path-missing", "host:b:overloaded"}, false},
		{"the other host is free", []string{"host:a:path-missing", ""}, false},
		{"no browser yet", []string{"host:a:path-missing", "host:b:tool:browser"}, false},
		{"only excluded hosts", []string{"placement:only:host"}, false},
		{"no host", nil, false},
	} {
		var cs []*candidate
		for _, cause := range c.causes {
			cs = append(cs, route("claude", cause))
		}
		check(c.name+": the run is refused", staticPlacementRefusals(cs), c.want)
		check(c.name+": the run ends", staticRefusalExpired(cs, 1, 1+staticRefusalLimit.Milliseconds()), c.want)
		check(c.name+": the run ends at once", staticRefusalExpired(cs, 1, staticRefusalLimit.Milliseconds()), false)
	}
	host := "a"
	pinned := &dispatchExecution{Dispatch: &dispatchSpec{Harness: "claude", Host: &host}}
	check("a run pinned to a host without its subscription ends", pinnedHostLacks(pinned, []*candidate{route("claude", "host:a:subscription:claude")}), true)
	check("a run pinned to a host at its limit ends", pinnedHostLacks(pinned, []*candidate{route("claude", "subscription:s:limit")}), false)
	check("a zero share is a refusal", settingsRefuse([]*candidate{route("claude", balanceSharesCause)}), false)
	check("a missing project folder is a refusal", settingsRefuse([]*candidate{route("claude", "host:a:roots:x")}), true)
	check("a missing project folder beside an offline host is a refusal", settingsRefuse([]*candidate{route("claude", "host:a:roots:x"), route("claude", "host:b:offline")}), false)

	t.Run("PR reviewer order", func(t *testing.T) {
		for _, tc := range []struct {
			name                  string
			prefs                 contract.PersonSettings
			codexRank, claudeRank int
			codexSkip, claudeSkip string
			want                  string
		}{
			{name: "Codex first", want: reviewCodex},
			{name: "Claude avoided", prefs: contract.PersonSettings{HarnessPreferences: map[string]contract.BalancePreferenceSetting{
				reviewClaude: {Value: contract.BalancePreferenceAvoid},
			}}, codexRank: 1, want: reviewCodex},
			{name: "Codex cannot start", codexRank: 4, codexSkip: "Codex quota", want: reviewClaude},
			{name: "Claude near limit", claudeRank: 4, claudeSkip: "Claude quota", want: reviewCodex},
			{name: "Requested Claude account", claudeRank: -1, want: reviewClaude},
		} {
			t.Run(tc.name, func(t *testing.T) {
				claude := &candidate{Harness: reviewClaude, Reviewer: reviewClaude, Model: "sonnet", reviewRank: tc.claudeRank, Skipped: tc.claudeSkip}
				codex := &candidate{Harness: reviewCodex, Reviewer: reviewCodex, Model: "gpt-6.2-sol", reviewRank: tc.codexRank, Skipped: tc.codexSkip}
				candidates := []*candidate{claude, codex}
				for _, c := range candidates {
					c.reviewPreference = modelPreference(tc.prefs, contract.ModelClassCandidate{Harness: contract.ProfileHarness(c.Harness), Model: c.Model}, 0)
				}
				sortReviewCandidates(candidates, reviewCodex)
				if candidates[0].Reviewer != tc.want || candidates[0].Skipped != "" {
					t.Errorf("first reviewer %s (%s), want %s", candidates[0].Reviewer, candidates[0].Skipped, tc.want)
				}
			})
		}
	})

	t.Run("task model selectors before preference", func(t *testing.T) {
		class := contract.ModelClassDefinition{Id: codingClass, Candidates: []contract.ModelClassCandidate{
			{Harness: contract.ProfileHarnessClaude, Model: "sonnet"},
			{Harness: contract.ProfileHarnessCodex, Model: "gpt-6.2-sol"},
			{Harness: contract.ProfileHarnessAntigravity, Model: "gemini-4-neon-medium"},
		}}
		prefs := contract.PersonSettings{HarnessPreferences: map[string]contract.BalancePreferenceSetting{
			"codex": {Value: contract.BalancePreferencePrefer},
		}}
		for _, tc := range []struct {
			name     string
			required *contract.TaskPlacement
			want     string
		}{
			{"default", nil, "gpt-6.2-sol,sonnet,gemini-4-neon-medium"},
			{"host only", &contract.TaskPlacement{HostId: ptr("invented-host")}, "gpt-6.2-sol,sonnet,gemini-4-neon-medium"},
			{"mandatory harness despite preference", &contract.TaskPlacement{Harness: ptr("claude")}, "sonnet"},
			{"model only", &contract.TaskPlacement{Model: ptr("gemini-4-neon-medium")}, "gemini-4-neon-medium"},
			{"compatible combination", &contract.TaskPlacement{HostId: ptr("invented-host"), Harness: ptr("claude"), Model: ptr("sonnet")}, "sonnet"},
			{"conflicting combination", &contract.TaskPlacement{Harness: ptr("codex"), Model: ptr("sonnet")}, ""},
		} {
			var models []string
			for _, c := range orderedTaskModels(class, tc.required, prefs, 0) {
				models = append(models, c.Model)
			}
			if got := strings.Join(models, ","); got != tc.want {
				t.Errorf("%s: eligible models %q, want %q", tc.name, got, tc.want)
			}
		}
	})

	// Models.
	offers := accountBinding{Models: []string{"opus", "gemini-4-neon-medium"}}
	for _, c := range []struct {
		name           string
		binding        accountBinding
		harness, model string
		refused        bool
	}{
		{"offered by its short name", offers, "claude", "claude-opus-5-5", false},
		{"not offered", offers, "antigravity", "gemini-4-neon-high", true},
		{"no list yet", accountBinding{}, "codex", "gpt-6.2-sol", false},
		{"no list yet, a harness that needs one", accountBinding{}, "antigravity", "gemini-4-neon-medium", true},
		{"rejected at its start", accountBinding{RejectedModels: map[string]int64{"gpt-5.5": 1}}, "codex", "gpt-5.5", true},
	} {
		check("model "+c.name+" is refused", c.binding.classModelRefusal(c.harness, c.model) != "", c.refused)
	}
	check("an unknown model is rejected", rejectedModelText.MatchString("Error: model claude-opus-9 not found"), true)
	check("an overloaded model is rejected", rejectedModelText.MatchString("the model is not available right now (overloaded)"), false)

	// Load of the host.
	const now, gb = int64(2 * hostLoadStaleMs), 1e9
	load := func(free, disk float64) *contract.HostLoad {
		return &contract.HostLoad{MemFree: &free, MemTotal: ptr(30 * gb), DiskFree: &disk, DiskTotal: ptr(1000 * gb)}
	}
	// pds18-native on 26 December 2026 (UTC) while its memory ran out, and on 29 December with paging and no pressure.
	paging := func(free, load1, psi float64, in, out int64) *contract.HostLoad {
		l := load(free, 500*gb)
		l.Cpus, l.Load1, l.MemorySomeAvg10, l.SwapInPages, l.SwapOutPages = ptr(int64(24)), &load1, &psi, &in, &out
		return l
	}
	beforePressure := paging(6252867584, 17.79, 0, 51122, 13505)
	databaseHostDisk.Store(nil)
	t.Cleanup(func() { databaseHostDisk.Store(nil) })
	// What placement asks of a host, in its order: disk first, then the rest. The first reason is the text. The task is the
	// one approved for recovery: it may take one slot over the limit, but not on an old reading.
	refusal := func(host string, load *hostLoadObservation, active int64) string {
		k := &dispatchContext{loads: map[string]*hostLoadObservation{host: load}, running: map[string]int64{host: active},
			hosts: map[string]dispatchHost{host: {ID: host, MaxConcurrent: ptr(int64(24)), RescueTaskID: ptr("rescue")}}}
		refused := k.hostRoom(host, now, 0, false, ptr("rescue"))
		if len(refused) == 0 {
			return ""
		}
		return refused[0].Text
	}
	for _, c := range []struct {
		name   string
		load   *contract.HostLoad
		age    int64
		active int64
		want   string
	}{
		{"room", load(15*gb, 500*gb), 0, 1, ""},
		{"full disk", load(15*gb, 0), 0, 1, "free disk 0.0 GB, below the 50.0 GB floor for new work"},
		{"never seen", nil, 0, 0, "h is waiting for its first load observation"},
		{"old reading with room", load(15*gb, 0), hostLoadStaleMs, 1, ""},
		{"old reading, every slot taken", load(15*gb, 500*gb), hostLoadStaleMs, 24, "h observation is stale and its concurrency limit is reached (24/24 active)"},
		{"old reading without memory", load(0, 500*gb), hostLoadStaleMs, 1, "h has 0.0 GB free, a start needs 5.0 GB, by its last, stale reading"},
		{"reading without memory", &contract.HostLoad{Cpus: ptr(int64(24))}, 0, 1, "h cannot check memory reservations (free memory is unknown)"},
		{"old reading that never had memory", &contract.HostLoad{Cpus: ptr(int64(24))}, hostLoadStaleMs, 1, "h observation is stale and free memory is unknown"},
		{"paging without pressure", paging(9.31*gb, 17.54, 0.07, 16504, 52532), 0, 1, ""},
		{"the load of 06:21", paging(6.7*gb, 31.55, 0.21, 166772, 178908), 0, 1, "h is overloaded (one-minute load 31.55 exceeds 1.25 × 24 CPUs)"},
		{"the free memory of 06:47", paging(4.94*gb, 24.47, 3.85, 376528, 576739), 0, 1, "h has 4.6 GB free, a start needs 5.0 GB"},
		{"paging at 07:26, a minute before the pressure", beforePressure, 0, 1, ""},
		{"the memory pressure of 06:28", paging(15*gb, 11.73, 26, 279563, 178730), 0, 1, "h is overloaded (memory PSI some avg10 26.00%)"},
		{"load and memory pressure", paging(15*gb, 31.55, 26, 0, 0), 0, 1, "h is overloaded (one-minute load 31.55 exceeds 1.25 × 24 CPUs)"},
		{"too little memory, load and pressure", paging(0, 31.55, 26, 0, 0), 0, 1, "h has 0.0 GB free, a start needs 5.0 GB"},
		{"every slot taken, for the task approved for recovery", load(15*gb, 500*gb), 0, 24, ""},
		{"one slot over the limit", load(15*gb, 500*gb), 0, 25, "h is at concurrency limit (25/24 active)"},
		{"full disk and too little memory", load(0, 0), 0, 24, "free disk 0.0 GB, below the 50.0 GB floor for new work"},
	} {
		if got := refusal("h", hostLoadFromContract(c.load, now-c.age), c.active); got != c.want {
			t.Errorf("host with %s: %q, want %q", c.name, got, c.want)
		}
	}
	// The flag at a host's poll: the host itself is full, before any reservation.
	check("a host with a full disk is overloaded", hostOverloaded("h", hostLoadFromContract(load(15*gb, 0), now), now, defaultAdmission), true)
	check("a host below its free memory is overloaded", hostOverloaded("h", hostLoadFromContract(load(3*gb, 500*gb), now), now, defaultAdmission), true)
	check("a host with room for less than one run is overloaded", hostOverloaded("h", hostLoadFromContract(load(4*gb, 500*gb), now), now, defaultAdmission), false)
	check("a host under pressure is overloaded", hostOverloaded("h", hostLoadFromContract(paging(15*gb, 11.73, 26, 0, 0), now), now, defaultAdmission), true)
	check("a host with an old reading is overloaded", hostOverloaded("h", hostLoadFromContract(load(0, 0), now-hostLoadStaleMs), now, defaultAdmission), false)
	// The record of a refusal keeps every check that refused, with the value and the limit; a figure that nobody read is absent.
	everything := paging(1*gb, 36, 26, 0, 0)
	everything.DiskFree = ptr(20 * gb)
	for want, l := range map[string]*contract.HostLoad{
		"disk 20000000000 50000000000, memory -1147483648 3221225472, load 36 30, pressure 26 5, slots 25 24": everything,
		"memory - -, slots 25 24": {Cpus: ptr(int64(24))},
	} {
		k := &dispatchContext{loads: map[string]*hostLoadObservation{"h": hostLoadFromContract(l, now)}, running: map[string]int64{"h": 24},
			hosts: map[string]dispatchHost{"h": {ID: "h", MaxConcurrent: ptr(int64(24))}}}
		var got []string
		figure := func(v *float64) string {
			if v == nil {
				return "-"
			}
			return fmt.Sprintf("%.0f", *v)
		}
		for _, r := range k.hostRoom("h", now, 1, false, nil) {
			got = append(got, r.Check+" "+figure(r.Value)+" "+figure(r.Limit))
		}
		if strings.Join(got, ", ") != want {
			t.Errorf("recorded reasons %q, want %q", strings.Join(got, ", "), want)
		}
	}
	// The setting replaces single numbers. What is missing, unreadable or out of range is Fleet's own.
	changed := defaultAdmission
	changed.LoadPerCpu, changed.StartGiB = 2, 0
	for stored, want := range map[string]admissionNumbers{"": defaultAdmission, "null": defaultAdmission, "[1]": defaultAdmission,
		`{"loadPerCpu":"2","memoryPressure":null,"freeMemoryGiB":9999,"startMinutes":-1}`: defaultAdmission,
		`{"loadPerCpu":2,"startGiB":0,"freeMemoryShare":-1,"pagingGiB":1}`:                changed} {
		check("stored capacity numbers "+stored, admissionOf(json.RawMessage(stored)) == want, true)
	}
	refused := (&placementMemory{numbers: &changed}).wait("h", hostLoadFromContract(paging(15*gb, 50, 0, 0, 0), now), now, 0, 24)
	check("a refusal names the number in force", len(refused) == 1 && refused[0].Text == "h is overloaded (one-minute load 50.00 exceeds 2 × 24 CPUs)", true)
	// After running out of memory the run needs a fresh reading above the one at the failure; the failed host only when a
	// person asked for it.
	for _, c := range []struct {
		name  string
		retry oomRetry
		free  float64
		age   int64
		want  bool
	}{
		{"more free memory elsewhere", oomRetry{Host: "failed", Free: 9 * gb}, 9*gb + 1, 0, true},
		{"the same free memory elsewhere", oomRetry{Host: "failed", Free: 9 * gb}, 9 * gb, 0, false},
		{"more free memory in an old reading", oomRetry{Host: "failed", Free: 9 * gb}, 15 * gb, hostLoadStaleMs, false},
		{"more free memory on the failed host", oomRetry{Host: "h", Free: 9 * gb}, 15 * gb, 0, false},
		{"more free memory on the failed host, asked by a person", oomRetry{Host: "h", Free: 9 * gb, SameHost: true}, 15 * gb, 0, true},
	} {
		figures := c.retry.refusal("h", hostLoadFromContract(load(c.free, 500*gb), now-c.age)).Value != nil
		check("figures after out of memory, "+c.name, figures, c.free <= c.retry.Free)
		check("after out of memory, "+c.name, c.retry.allows("h", hostLoadFromContract(load(c.free, 500*gb), now-c.age), now), c.want)
	}
	// Free disk below which new work is refused: 30 GB, and on the database host what its nightly jobs took. As long as
	// that is not known, the floor of the cleanup (here 50 GB). The cleanup itself starts below 100 GB everywhere.
	for _, c := range []struct {
		name, host string
		night      *nightlyDisk
		free       float64
		reason     string
	}{
		{"28 GB", "h", &nightlyDisk{"db", 57.4 * gb, "2026-12-14"}, 28 * gb, "free disk 28.0 GB, below the 30.0 GB floor for new work"},
		{"31 GB", "h", &nightlyDisk{"db", 57.4 * gb, "2026-12-14"}, 31 * gb, ""},
		{"57 GB on the database host", "db", &nightlyDisk{"db", 57.4 * gb, "2026-12-14"}, 57 * gb, "free disk 57.0 GB, below the 57.4 GB floor for new work, which the backup of 2026-12-14 took"},
		{"a small nightly dip", "db", &nightlyDisk{"db", 8 * gb, "2026-12-23"}, 29 * gb, "free disk 29.0 GB, below the 30.0 GB floor for new work"},
		{"no recorded nightly dip", "db", &nightlyDisk{"db", 0, ""}, 49 * gb, "free disk 49.0 GB, below the 50.0 GB floor for new work"},
		{"the database host not known yet", "h", nil, 49 * gb, "free disk 49.0 GB, below the 50.0 GB floor for new work"},
	} {
		databaseHostDisk.Store(c.night)
		host := hostLoadFromContract(load(15*gb, c.free), now)
		if got := refusal(c.host, host, 1); got != c.reason {
			t.Errorf("host with %s: %q, want %q", c.name, got, c.reason)
		}
		level := diskLevel(c.host, c.free, host.DiskTotal)
		check("host with "+c.name+" is critical", level != nil && *level == contract.HostDiskCapacityLevelFailure, c.reason != "")
		check("host with "+c.name+" is cleaned", contract.HostDiskReclaim(host.DiskFree, host.DiskTotal), true)
	}
	// A disk Problem names low free space, not how fast the last hour took it (P-4128): 2 TB, refused below 30 GB.
	databaseHostDisk.Store(&nightlyDisk{"db", 0, ""})
	for free, want := range map[float64]string{
		146 * gb: "", 60 * gb: "",
		59 * gb: "Disk space running low on h. The Fleet data volume has 59 GB available; placement refuses a host below 30 GB.",
		30 * gb: "Placement refused for disk on h. The Fleet data volume has 30 GB available; placement refuses a host below 30 GB.",
	} {
		beat := func(at int64, free float64) diskHeartbeat {
			return diskHeartbeat{HostID: "h", TraceID: "t", Source: "s", At: at, Free: free, Total: 2000 * gb, Swept: 1}
		}
		readings, findings := diskCapacityByHost([]diskHeartbeat{beat(now, free), beat(now-hourMs, free+200*gb)}, now)
		got := ""
		if len(findings) > 0 {
			got = *findings[0].Text
		}
		if got != want || (readings["h"].Warning != nil) != (want != "") {
			t.Errorf("%.0f GB free after a fast hour: %q, want %q", free/gb, got, want)
		}
	}
	// The Problem also says what holds the space.
	held := diskHolders(contract.HostDisk{Total: ptr(2000 * gb), Other: ptr(1830 * gb), Journal: ptr(8.6 * gb), Harnesses: ptr(1.2 * gb),
		SessionsWorktree: ptr(2.5 * gb), ProjectGoCache: ptr(2.3 * gb), RunTmp: ptr(3.1 * gb)})
	check("disk holders: "+held, held == "By the last inventory Fleet's largest folders are journal 8.6 GB, run temp files 3.1 GB, session worktrees 2.5 GB; 1830 of 2000 GB are outside the folders that Fleet measures.", true)
	// What a sweep left behind: a Problem only at the configured budget (P-5725) or from 5 GB of the same leftovers (P-109).
	for _, c := range []struct {
		name              string
		budget            *int64
		stuck             float64
		overBudget, large bool
	}{
		{"no budget, 156 KB stuck", nil, 155648, false, false},
		{"below its budget", ptr(int64(29e9)), 155648, false, false},
		{"at its budget", ptr(int64(28e9)), 155648, true, false},
		{"no budget, 6 GB stuck", nil, 6 * gb, false, true},
	} {
		s := inventorySummary{AllocatedBytes: ptr(int64(28e9)), IdleBytes: int64(c.stuck), Repeated: 2, RepeatedBytes: c.stuck}
		_, over := diskBudgetFinding("h", s, c.budget)
		_, large := leftoversFinding("h", s)
		check(c.name+": disk-budget", over, c.overBudget)
		check(c.name+": leftovers", large, c.large)
		check(c.name+": sweep requested", s.overDiskWatermark(c.budget), c.budget != nil)
	}
	updating := &contract.DrainReport{Fenced: true, Target: "1.261222.0"}
	check("a draining host is updating", hostUpdatingTarget(ptr("1.261221.4"), updating, mergedUpdate{}) != "", true)
	check("a host after its update is updating", hostUpdatingTarget(ptr("1.261222.0"), updating, mergedUpdate{}) != "", false)

	// Quota of the subscription.
	later := float64(now + hourMs)
	reading := func(pct float64) Reading {
		return Reading{Period: "5h", Pct: &pct, ResetsAt: &later, At: now, State: "known"}
	}
	rejected, expired := reading(9), reading(100)
	rejected.Status, expired.ResetsAt, expired.State = ptr("rejected"), ptr(float64(now-1)), "unknown"
	for _, c := range []struct {
		name     string
		switchAt *float64
		reading  Reading
		full     bool
	}{
		{"at 100 %", nil, reading(100), true},
		{"at 99 %", nil, reading(99), false},
		{"past its switch point", ptr(80.0), reading(85), true},
		{"refused by the provider", nil, rejected, true},
		{"after the reset", nil, expired, false},
	} {
		reason, _, _ := placementLimit(c.switchAt, []Reading{c.reading}, now, time.Minute)
		check("subscription "+c.name+" is full", reason != "", c.full)
	}

	// Publishing: Fleet's own repository only through its App, any other through a host with a working login.
	publisher, app := projectpublisher.Executor, []string{projectpublisher.Capability, projectpublisher.SourceCapability}
	login := []string{contract.PublishingHostCapability("github", "github.com", projectpublisher.Repo)}
	settings := runSettings{Repos: []projectRepo{{ID: "main", Remote: "https://github.com/" + projectpublisher.Repo + ".git"}}}
	for _, c := range []struct {
		name  string
		caps  []string
		ready bool
		wait  RefusalCode
		want  RefusalCode
	}{
		{"App ready", app, true, "", ""},
		{"App login failed", app, false, "", RefusalHostForge},
		{"personal login only", login, false, "", RefusalHostForge},
		{"publisher offline", app, false, RefusalHostOffline, RefusalHostOffline},
	} {
		if got, _, _ := hostProjectPublishingRefusal(c.caps, settings, publisher, c.ready, c.wait); got != c.want {
			t.Errorf("publishing with %s: %q, want %q", c.name, got, c.want)
		}
	}
	group := []string{contract.PublishingHostCapability("gitlab", "gitlab.example.test", "team/*")}
	view := func(id string, ok bool) publishingHostView {
		return publishingHostView{id: id, caps: group, forgeLogins: &[]contract.ForgeLogin{{Provider: "gitlab", Host: "gitlab.example.test", Ok: ok}}}
	}
	for _, c := range []struct {
		slug  string
		hosts []publishingHostView
		want  string
	}{
		{"team/app", []publishingHostView{view("failed", false), view("healthy", true)}, "healthy"},
		{"team/app", []publishingHostView{view("failed", false)}, ""},
		{"teammate/app", []publishingHostView{view("healthy", true)}, ""},
	} {
		ref := contract.RepoRef{Provider: "gitlab", Host: "gitlab.example.test", Slug: c.slug}
		if got := selectPublishingMediator(c.hosts, ref, func(publishingHostView) bool { return true }); got != c.want {
			t.Errorf("%s is published by %q, want %q", c.slug, got, c.want)
		}
	}
	appHost := publishingHostView{id: publisher, caps: app, updating: "9.9.9", forgeLogins: &[]contract.ForgeLogin{{Provider: projectpublisher.Mode, Host: projectpublisher.Host, Ok: true}}}
	check("the App publishes while its host updates", publishingAppHostReady(nil, []publishingHostView{appHost}, "fleet"), true)
	(*appHost.forgeLogins)[0].Ok = false
	check("the App publishes with a failed login", publishingAppHostReady(nil, []publishingHostView{appHost}, "fleet"), false)

	// Default host concurrency: 6 per configured executing host when maxConcurrent is unset, bounded by fresh CPUs
	// when lower; explicit maxConcurrent takes precedence; stale/missing/future load leaves an uncapped host unknown.
	t.Run("default host concurrency", func(t *testing.T) {
		freshObs := func(cpus int64) *hostLoadObservation {
			return &hostLoadObservation{UpdatedAt: now, Cpus: &cpus}
		}
		staleLoad := func(cpus int64) *hostLoadObservation {
			return &hostLoadObservation{UpdatedAt: now - hostLoadStaleMs, Cpus: &cpus}
		}
		futureLoad := func(cpus int64) *hostLoadObservation {
			return &hostLoadObservation{UpdatedAt: now + 1000, Cpus: &cpus}
		}
		for _, c := range []struct {
			name          string
			configured    bool
			maxConcurrent *int64
			obs           *hostLoadObservation
			want          int64
		}{
			{"8 CPU without cap defaults to 6", true, nil, freshObs(8), 6},
			{"24 CPU without cap defaults to 6", true, nil, freshObs(24), 6},
			{"4 CPU without cap keeps stricter CPU bound", true, nil, freshObs(4), 4},
			{"fresh load without CPUs on configured host defaults to 6", true, nil, &hostLoadObservation{UpdatedAt: now}, 6},
			{"explicit cap below 6 takes precedence", true, ptr(int64(3)), freshObs(8), 3},
			{"explicit cap above 6 takes precedence", true, ptr(int64(10)), freshObs(24), 10},
			{"explicit cap holds with stale load", true, ptr(int64(6)), staleLoad(24), 6},
			{"new configured host without load is unknown", true, nil, nil, 0},
			{"configured host with stale load and no cap is unknown", true, nil, staleLoad(24), 0},
			{"configured host with future load and no cap is unknown", true, nil, futureLoad(8), 0},
			{"unconfigured host uses fresh CPUs", false, nil, freshObs(8), 8},
			{"unconfigured host with fresh load without CPUs is unknown", false, nil, &hostLoadObservation{UpdatedAt: now}, 0},
			{"unconfigured host without load is unknown", false, nil, nil, 0},
		} {
			hv := dispatchHost{MaxConcurrent: c.maxConcurrent}
			if c.configured {
				hv.ID = "h"
			}
			gotDispatch := hostConcurrencyLimit(hv, c.obs, now)
			gotSlot := valueOr(hostSlotLimit(c.maxConcurrent, c.configured, c.obs, now))
			if gotDispatch != c.want || gotSlot != c.want {
				t.Errorf("%s: dispatch=%d slotLimit=%d, want %d", c.name, gotDispatch, gotSlot, c.want)
			}
		}
		rescue, other := ptr("task-r"), ptr("task-o")
		check("one free slot admits any task", slotsFull(5, 6, rescue, other), false)
		check("full host refuses another task", slotsFull(6, 6, rescue, other), true)
		check("full host without an approval refuses", slotsFull(6, 6, nil, nil), true)
		check("full host admits the approved task", slotsFull(6, 6, rescue, rescue), false)
		check("approval gives one slot, not two", slotsFull(7, 6, rescue, rescue), true)
		// Resource guards and stale-metric guards still hold under the default cap of 6.
		eight := int64(8)
		highLoad := &hostLoadObservation{UpdatedAt: now, Cpus: &eight, Load1: ptr(12.0), MemFree: ptr(20 * gb), MemTotal: ptr(30 * gb)}
		check("overloaded 8-CPU host refuses even below default cap", len((&placementMemory{}).wait("h", highLoad, now, 2, 6)) > 0, true)
		lowMem := &hostLoadObservation{UpdatedAt: now, Cpus: &eight, Load1: ptr(1.0), MemFree: ptr(2 * gb), MemTotal: ptr(30 * gb)}
		check("low-memory host refuses even below default cap", len((&placementMemory{}).wait("h", lowMem, now, 2, 6)) > 0, true)
		check("host without first load observation still waits", len((&placementMemory{}).wait("h", nil, now, 0, 0)) > 0, true)
		staleUncapped := &hostLoadObservation{UpdatedAt: now - hostLoadStaleMs, Cpus: &eight, MemFree: ptr(20 * gb), MemTotal: ptr(30 * gb)}
		staleSlots := hostConcurrencyLimit(dispatchHost{ID: "h"}, staleUncapped, now)
		check("stale uncapped host refuses even below 6 active", len((&placementMemory{}).wait("h", staleUncapped, now, 2, staleSlots)) > 0, true)
	})

	// A poll waits for the dispatch pass that it asked for, not for the requests that came later.
	waiting := &App{}
	waiting.ensureRuntime()
	waiting.dispatchLoopStarted.Store(true)
	waiting.dispatchReqGen, waiting.dispatchDoneGen = 2, 1
	late, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	check("a poll whose pass is done waits for later requests", waiting.waitDispatchCaughtUp(late, 1) != nil, false)
	check("a poll whose pass is not done goes on", waiting.waitDispatchCaughtUp(late, 2) == nil, false)
	t.Run("queue order", func(t *testing.T) {
		now := time.Now()
		run := func(id, project, priority string, minutes, unlocks int) db.DispQueuedRankRow {
			return db.DispQueuedRankRow{ID: id, ProjectID: project, Priority: priority, Resources: "claude|sonnet||",
				QueuedAt: now.Add(-time.Duration(minutes) * time.Minute).UnixMilli(), Unlocks: int32(unlocks)}
		}
		rows := []db.DispQueuedRankRow{
			run("old", "a", "normal", 20, 0), run("mid", "a", "normal", 9, 0), run("unblocks", "a", "normal", 5, 2),
			run("urgent", "a", "urgent", 4, 0), run("after", "a", "normal", 3, 3),
			run("chat", "", "", 2, 0), run("other", "b", "normal", 1, 5),
		}
		rankQueued(rows, now)
		var got []string
		for _, r := range rows {
			got = append(got, r.ID)
		}
		if want := "old unblocks mid urgent after chat other"; strings.Join(got, " ") != want {
			t.Errorf("order %q, want %q", strings.Join(got, " "), want)
		}
	})
}

func checkPublicLimitsSnapshot(t *testing.T) {
	now := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
	reset := now - 13*hourMs
	samples := []limitObs{
		{at: now - 23*hourMs, pct: ptr(96.0), resetsAt: &reset},
		{at: now - 10*hourMs, status: ptr("allowed")},
		{at: now - hourMs, pct: ptr(0.0), resetsAt: ptr(now + 2*hourMs)},
		{at: now - 1, status: ptr("invented-secret@example.invalid raw vendor error")},
	}
	history := func(xs []limitObs) map[string]map[string][]limitObs {
		return map[string]map[string][]limitObs{"a": {"weekly": xs}}
	}
	// The older read misses the last sample; the newer one repeats the sample at the cut.
	if joined := joinLimitHistory(history(samples[:3]), history(samples[2:]), now-hourMs); !reflect.DeepEqual(joined, history(samples)) {
		t.Fatalf("expected every sample once and in order: %v", joined)
	}
	bars := publicLimitsFold(samples, now, 24*hourMs)
	if valueOr(bars[0]) != 96 || bars[1] != nil || bars[12] != nil || bars[21] == nil || *bars[21] != 0 {
		t.Fatalf("expected measured high and zero bars with empty and status-only gaps: %v", bars)
	}
	week := publicLimitsFold(samples, now, 7*24*hourMs)
	if week[21] == nil || *week[21] != 0 || week[0] != nil {
		t.Fatalf("expected measured zero and an uncovered bucket: %v", week)
	}
	var months [2]publicLimitsMonth
	publicLimitsResets(samples, now, now-12*hourMs, now-31*24*hourMs, &months)
	if months[0].EstimatedResets == nil || *months[0].EstimatedResets != 0 || valueOr(months[1].EstimatedResets) != 1 {
		t.Fatalf("expected the reset to count once in November: %+v", months)
	}
	dir := t.TempDir()
	snapshot := publicLimitsSnapshot{Version: 1, GeneratedMs: now, Accounts: []publicLimitsSubscription{
		{Provider: "codex", Number: 1, Status: "Host offline", Windows: []publicLimitsWindow{{Period: "weekly", Day: bars, Week: week}}, Months: months},
	}}
	if err := writePublicLimits(dir, snapshot); err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(dir, "limits.json")
	body, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"@", "raw vendor error", "holder", "hostId", "comment"} {
		if strings.Contains(string(body), forbidden) {
			t.Errorf("public JSON contains %q", forbidden)
		}
	}
	snapshot.Accounts[0].Windows[0].Pct = ptr(math.NaN())
	if err := writePublicLimits(dir, snapshot); err == nil {
		t.Fatal("non-JSON percentage published")
	}
	retained, err := os.ReadFile(filename)
	if err != nil || string(retained) != string(body) {
		t.Fatalf("failed update did not retain prior snapshot: %v", err)
	}
}

func checkHeavyCommandQueueBypass(t *testing.T) {
	const host = "pds18"
	const gib = 1 << 30
	t0 := time.Date(2026, time.December, 31, 18, 38, 0, 0, time.UTC)
	req := func(id string, bytes uint64) phaseadmission.Request {
		return phaseadmission.Request{
			Key:          phaseadmission.Key{ID: id, Generation: 1},
			Execution:    "exec-" + id,
			OriginHost:   host,
			Continuation: "cont-" + id,
			Hosts:        map[string]phaseadmission.Demand{host: {Bytes: bytes}},
		}
	}
	fresh := func(result phaseadmission.Result, at time.Time) phaseadmission.HostResult {
		return phaseadmission.HostResult{
			Result:     result,
			ObservedAt: at,
			FreshUntil: at.Add(phaseadmission.HostSampleMaxAge),
		}
	}
	runBusy := func(t *testing.T, q *phaseadmission.Queue, wantID string, at time.Time) {
		t.Helper()
		e := q.Next(at)
		if e == nil || e.ID != wantID {
			t.Fatalf("Next(%v) = %v, want %s", at, e, wantID)
		}
		ticket := phaseadmission.Ticket{Key: e.Key, Round: e.Round}
		if err := q.Report(ticket, host, fresh(phaseadmission.Busy, at), at); err != nil {
			t.Fatal(err)
		}
		if err := q.Report(ticket, host, phaseadmission.HostResult{Result: phaseadmission.Released}, at); err != nil {
			t.Fatal(err)
		}
	}
	runGrant := func(t *testing.T, q *phaseadmission.Queue, wantID string, at time.Time) phaseadmission.Ticket {
		t.Helper()
		e := q.Next(at)
		if e == nil || e.ID != wantID {
			t.Fatalf("Next(%v) = %v, want %s", at, e, wantID)
		}
		ticket := phaseadmission.Ticket{Key: e.Key, Round: e.Round}
		if err := q.Report(ticket, host, fresh(phaseadmission.Prepared, at), at); err != nil {
			t.Fatal(err)
		}
		got, ok := q.Command(e.Key, e.Execution, host)
		if !ok || got.State != phaseadmission.Granted {
			t.Fatalf("%s state = %v, want granted", wantID, got.State)
		}
		return ticket
	}

	// Table of spent-bypass queue states:
	// (1) older 8 GiB is Busy with spent allowance and no grant exists -> younger 3 GiB is granted;
	// (2) with a grant held (or draining), spent allowance still fences younger;
	// (3) after that grant is released, the older request is tried first.
	for _, c := range []struct {
		name           string
		holderState    phaseadmission.State // empty: no reservation; Granted or Draining: reservation held
		olderReason    phaseadmission.Result
		olderExpired   bool
		wantYoungerRun bool
	}{
		{"spent bypass, no grant: younger 3 GiB passes", "", phaseadmission.Busy, false, true},
		{"spent bypass, grant held: younger fenced", phaseadmission.Granted, phaseadmission.Busy, false, false},
		{"spent bypass, draining held: younger fenced", phaseadmission.Draining, phaseadmission.Busy, false, false},
		{"unmeasured, no grant: younger still fenced", "", phaseadmission.Unmeasured, false, false},
		{"expired busy, no grant: younger still fenced", "", phaseadmission.Busy, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := phaseadmission.Queue{Enabled: true, MaxBypass: 1}
			var holderTicket phaseadmission.Ticket
			if c.holderState != "" {
				if err := q.Submit(req("holder", 3*gib), t0); err != nil {
					t.Fatal(err)
				}
				holderTicket = runGrant(t, &q, "holder", t0)
				if c.holderState == phaseadmission.Draining {
					if err := q.Stop(holderTicket.Key, "done", t0); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := q.Submit(req("older-8g", 8*gib), t0); err != nil {
				t.Fatal(err)
			}
			if err := q.Submit(req("younger-3g", 3*gib), t0); err != nil {
				t.Fatal(err)
			}
			// Spend older-8g's one bypass allowance.
			for i := range q.Entries {
				if q.Entries[i].ID == "older-8g" {
					q.Entries[i].Bypasses = 1
				}
			}
			e := q.Next(t0)
			if e == nil || e.ID != "older-8g" {
				t.Fatalf("first try = %v, want older-8g", e)
			}
			olderTicket := phaseadmission.Ticket{Key: e.Key, Round: e.Round}
			if err := q.Report(olderTicket, host, fresh(c.olderReason, t0), t0); err != nil {
				t.Fatal(err)
			}
			if err := q.Report(olderTicket, host, phaseadmission.HostResult{Result: phaseadmission.Released}, t0); err != nil {
				t.Fatal(err)
			}
			now := t0.Add(time.Second)
			if c.olderExpired {
				now = t0.Add(phaseadmission.HostSampleMaxAge + time.Second)
			}
			sweepBefore := q.Sweep
			q.ResampleWaiting(host, now)
			if c.wantYoungerRun && q.Sweep != sweepBefore {
				t.Fatalf("ResampleWaiting reopened sweep before younger-3g had its turn")
			}
			if !c.wantYoungerRun {
				// ResampleWaiting should reopen the sweep when older blocks, so reset to test Next directly too.
				if q.Sweep == sweepBefore {
					t.Fatalf("ResampleWaiting did not reopen sweep for fenced older-8g")
				}
				q.Sweep = sweepBefore
				if got := q.Next(now); got != nil {
					t.Fatalf("Next(%v) = %s, want nil (fenced)", now, got.ID)
				}
				if c.holderState != "" {
					if c.holderState == phaseadmission.Granted {
						if err := q.Stop(holderTicket.Key, "done", now); err != nil {
							t.Fatal(err)
						}
					}
					if err := q.Report(holderTicket, host, phaseadmission.HostResult{Result: phaseadmission.Released}, now); err != nil {
						t.Fatal(err)
					}
					// (3) After that grant is released, older-8g is tried first.
					if got := q.Next(now); got == nil || got.ID != "older-8g" {
						t.Fatalf("after release Next = %v, want older-8g", got)
					}
				}
				return
			}
			// (1) Younger 3 GiB is granted while older 8 GiB stays Busy with spent allowance.
			youngerTicket := runGrant(t, &q, "younger-3g", now)
			// Now younger-3g is Granted, so a third request is fenced behind older-8g.
			if err := q.Submit(req("third-3g", 3*gib), now); err != nil {
				t.Fatal(err)
			}
			if got := q.Next(now); got != nil {
				t.Fatalf("Next while younger-3g is granted = %s, want nil", got.ID)
			}
			// (3) Release younger-3g -> older-8g is tried first in the new sweep.
			if err := q.Stop(youngerTicket.Key, "done", now); err != nil {
				t.Fatal(err)
			}
			if err := q.Report(youngerTicket, host, phaseadmission.HostResult{Result: phaseadmission.Released}, now); err != nil {
				t.Fatal(err)
			}
			runBusy(t, &q, "older-8g", now.Add(time.Second))
		})
	}
}
