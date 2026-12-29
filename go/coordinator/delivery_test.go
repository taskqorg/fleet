package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: a person sees only the delivery data of repositories listed by projects they may see.
// Risk: pull requests, landing counts, errors or samples of another project's private repository reach the page.
func TestDeliveryReplyScoped(t *testing.T) {
	s := func(v string) *string { return &v }
	last := deliveryState{source: contract.DeliverySourceKey, repos: map[string]*deliveryRepo{
		"o/a": {projects: []string{"p1"}, items: []contract.DeliveryItem{{ProjectId: "p1", Repo: "o/a", Number: 1}}, landing: 1, problem: "o/a: slow"},
		"o/b": {projects: []string{"p2", "p3"}, items: []contract.DeliveryItem{{ProjectId: "p2", Repo: "o/b", Number: 2}}, landing: 5, problem: "o/b: 404"},
	}, samples: []contract.DeliverySample{{ProjectId: "p1", Repo: s("o/a")}, {ProjectId: "p2", Repo: s("o/b")}, {ProjectId: "p1"}, {ProjectId: "p2"}}}
	r := deliveryReply(last, func(p string) bool { return p == "p1" })
	if len(r.Items) != 1 || r.Items[0].Number != 1 || r.Landing != 1 || r.Error == nil || *r.Error != "o/a: slow" || len(r.Samples) != 2 {
		t.Fatalf("p1 sees %+v", r)
	}
	for _, x := range r.Samples {
		if x.ProjectId != "p1" {
			t.Fatalf("p1 sees sample %+v", x)
		}
	}
	if r := deliveryReply(last, func(p string) bool { return p == "p3" }); len(r.Items) != 1 || r.Items[0].Number != 2 || r.Landing != 5 {
		t.Fatalf("p3 (lists o/b) sees %+v", r)
	}
	if r := deliveryReply(last, func(string) bool { return false }); len(r.Items)+len(r.Samples) != 0 || r.Landing != 0 || r.Error != nil {
		t.Fatalf("no access sees %+v", r)
	}
	// The card of a pull request (entity-card.md) follows the same rule, in the delivery pass and in the history of the
	// fleet repository.
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryLast = last
	deliveryMu.Unlock()
	t.Cleanup(func() { deliveryMu.Lock(); deliveryLast = saved; deliveryMu.Unlock() })
	var member Person
	if err := json.Unmarshal([]byte(`{"email":"m@x","roles":["operator"],"grants":[{"kind":"project","id":"p1"}]}`), &member); err != nil {
		t.Fatal(err)
	}
	// An unrelated operator gets the same refusal for the aggregate and the exact PR lookup,
	// with no repository name, samples, subject links or raw history in either result.
	var denied *HTTPError
	request := &Request{person: &member}
	for _, req := range []contract.LiveDeliveryHistoryRequest{
		{}, {Hours: ptr(int64(168)), ToMs: ptr(int64(0))},
		{Hours: ptr(int64(24)), ToMs: ptr(int64(0)), SeriesVersion: ptr(int64(1))},
	} {
		live, err := liveDeliveryHistory(request, &req)
		if !errors.As(err, &denied) || denied.Code != http.StatusNotFound ||
			live.Repo != "" || len(live.Rows)+len(live.Paths)+len(live.Subjects) != 0 {
			t.Fatalf("restricted live history: error %v, reply %+v", err, live)
		}
	}
	history, err := deliveryHistory(request, &contract.DeliveryHistoryRequest{Number: ptr(int64(2316))})
	// The handler returns only the error over HTTP. Its reply material must still contain no records.
	if !errors.As(err, &denied) || denied.Code != http.StatusNotFound ||
		len(history.Prs)+len(history.Runs)+len(history.Releases) != 0 {
		t.Fatalf("restricted exact PR history: error %v, reply %+v", err, history)
	}
	if _, err := deliveryHistory(&Request{}, &contract.DeliveryHistoryRequest{Number: ptr(int64(377)),
		Rest: map[string]json.RawMessage{"projectId": json.RawMessage(`"p1"`)}}); !errors.As(err, &denied) || denied.Code != http.StatusBadRequest {
		t.Fatalf("a number of another project was read from the Fleet repository: %v", err)
	}
	if _, err := liveDeliveryHistory(&Request{}, &contract.LiveDeliveryHistoryRequest{ProjectIds: []string{"p1"}}); err == nil {
		t.Fatal("Fleet delivery aggregates leaked outside project focus")
	}
	if _, err := liveDeliveryHistory(&Request{}, &contract.LiveDeliveryHistoryRequest{ExcludeProjectIds: []string{ciProject}}); err == nil {
		t.Fatal("Fleet delivery aggregates leaked into an ignored project view")
	}
	for _, req := range []contract.LiveDeliveryHistoryRequest{
		{ProjectIds: []string{"lead-assistant"}},
		{ProjectIds: []string{ciProject, "lead-assistant"}, ExcludeProjectIds: []string{ciProject}},
		{ProjectIds: []string{}},
		{ProjectIds: []string{"-"}},
	} {
		req.Hours, req.ToMs, req.SeriesVersion = ptr(int64(24)), ptr(int64(0)), ptr(int64(1))
		live, err := liveDeliveryHistory(request, &req)
		if err != nil || live.Coverage == nil || live.Coverage.ProjectIds == nil || len(live.Coverage.ProjectIds) != 0 ||
			live.Repo != "" || len(live.Rows)+len(live.Paths)+len(live.Subjects) != 0 {
			t.Fatalf("scope without supported history: error %v, reply %+v", err, live)
		}
	}

	for id, seen := range map[string]bool{"o/a#1": true, "o/b#2": false, "taskqorg/fleet#3": false} {
		if c, err := cardPullRequest(&Request{person: &member}, id); err != nil || (c != nil) != seen {
			t.Fatalf("p1 opens the card %s: %+v %v", id, c, err)
		}
	}

	t.Run("versioned hourly history", checkLiveDeliverySeries)
}

func checkLiveDeliverySeries(t *testing.T) {
	hour := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	at := func(offset time.Duration) *string { return ptr(hour.Add(offset).Format(time.RFC3339Nano)) }
	var prs []contract.DeliveryPr
	for i := range 12 {
		ms := int64(8)
		if i >= 6 {
			ms = 12
		}
		prs = append(prs, contract.DeliveryPr{
			Number: int64(i + 1), Released: at(time.Duration(i-200) * time.Hour),
			Durations: map[string]int64{"release": ms},
		})
	}
	prs = append(prs, contract.DeliveryPr{
		Number: 13, PrCiDone: at(-time.Millisecond), MqCiDone: at(time.Minute),
		Released: at(0), Merged: *at(2 * time.Minute), MergeSha: "matched",
		Durations: map[string]int64{"release": 30, "pr_ci": 40, "queue": 50},
	})
	prs = append(prs, contract.DeliveryPr{
		Number: 14, Released: at(time.Hour), Durations: map[string]int64{"release": 90},
	})
	runs := []contract.DeliveryRun{
		{Id: 101, Attempt: 1, Pr: ptr(int64(13)), Created: *at(-time.Minute), Completed: at(time.Minute), Conclusion: "failure",
			Jobs: []contract.DeliveryJob{{Name: "go-test", Conclusion: "failure", DurationMs: 500, Reused: ptr(false)}}},
		{Id: 102, Attempt: 2, Pr: ptr(int64(13)), Created: *at(-time.Minute), Started: at(0), Completed: at(time.Minute), Conclusion: "success", Sha: "matched",
			Jobs: []contract.DeliveryJob{
				{Name: "go-test", Conclusion: "success", DurationMs: 400, Reused: ptr(true)},
				{Name: "go-test", Conclusion: "success", DurationMs: 300},
				{Name: "go-test", Conclusion: "success", DurationMs: 20, Reused: ptr(false)},
			}},
	}
	read := func(hours int, v1 bool) contract.LiveDeliveryHistoryReply {
		to := hour.Add(time.Hour)
		return aggregateLiveDelivery(prs, runs, to.Add(-time.Duration(hours)*time.Hour), to, time.Hour, hours, v1)
	}
	short, long := read(24, true), read(168, true)
	if deref(short.BaselineVersion) != "prior-12-v1" || short.Rows[2].BaselineMs != nil {
		t.Fatalf("wrong versioned baseline: %+v", short)
	}
	for i, row := range short.Rows {
		if len(row.Cells) != len(long.Rows[i].Cells) {
			t.Fatalf("%s: common hours changed occupancy", row.Label)
		}
		for j, cell := range row.Cells {
			cell.Index += 144
			if !reflect.DeepEqual(cell, long.Rows[i].Cells[j]) {
				t.Fatalf("%s: common hour changed with range", row.Label)
			}
		}
	}
	if cells := short.Rows[2].Cells; len(cells) != 1 || cells[0].PeakMs != 30 || valueOr(cells[0].Pr) != 13 ||
		valueOr(cells[0].MedianMs) != 10 || valueOr(cells[0].BaselineN) != 12 || !valueOr(cells[0].Spike) {
		t.Fatalf("release: want pre-window baseline 10 and a spike at exactly 3x, got %+v", cells)
	}
	queue, job := short.Rows[1].Cells[0], short.Rows[4].Cells[0]
	if valueOr(queue.RunId) != 102 || valueOr(queue.Attempt) != 2 || valueOr(queue.JobMs) != 20 ||
		job.PeakMs != 20 || job.N != 1 || valueOr(job.RunId) != 102 || valueOr(job.Attempt) != 2 ||
		job.BaselineN == nil || *job.BaselineN != 0 || job.MedianMs != nil || job.Spike != nil {
		t.Fatalf("attempt attribution or sparse go-test baseline: queue %+v, job %+v", queue, job)
	}
	if legacy := read(24, false); legacy.BaselineVersion != nil || legacy.Rows[2].Cells[0].BaselineN != nil ||
		legacy.Rows[2].Cells[0].MedianMs != nil || valueOr(legacy.Rows[2].BaselineMs) != 30 {
		t.Fatalf("legacy mode changed: %+v", legacy.Rows[2])
	}

	// The pass can record events after other, newer completions are already present.
	prs = append(prs, contract.DeliveryPr{
		Number: 15, Released: at(-time.Millisecond), Durations: map[string]int64{"release": 100},
	}, contract.DeliveryPr{
		Number: 16, Released: at(0), Durations: map[string]int64{"release": 100},
	})
	cells := read(24, true).Rows[2].Cells
	if len(cells) != 2 || cells[0].BaselineN == nil || *cells[0].BaselineN != 12 ||
		valueOr(cells[1].MedianMs) != 12 || cells[1].N != 2 || cells[1].PeakMs != 100 || valueOr(cells[1].Pr) != 16 {
		t.Fatalf("late arrivals must go in their completion hour: %+v", cells)
	}
}

// Risk: a skipped test gets a comparison, or a report that was never compared claims a count of comparable runs. Run 20 has
// the shape of CI run 52316029591: the test binaries did not build, so only the job times and the start of compilation exist.
func checkDeliveryTestReport(t *testing.T, e *testCoordEnv) {
	put := func(run int64, conclusion, raw string) {
		t.Helper()
		var details bytes.Buffer
		zip := gzip.NewWriter(&details)
		zip.Write([]byte(raw))
		zip.Close()
		report, err := readCITestReport(details.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		job := ciJob{CreatedAt: "2026-12-28T14:32:11Z", StartedAt: "2026-12-28T14:32:13Z", CompletedAt: ptr("2026-12-28T14:33:01Z")}
		if err := db.New(e.ownerStore.pool).DeliveryTestPut(e.ctx, db.DeliveryTestPutParams{
			RunID: run, Attempt: 1, JobID: run + 1, Event: "pull_request", Runner: "GitHub-hosted", Conclusion: conclusion,
			CompletedAt: time.Unix(run, 0), State: report.State, CompressedReport: details.Bytes(), Summary: jsonBytes(report.summary(job)),
		}); err != nil {
			t.Fatal(err)
		}
	}
	complete := func(second string) string {
		return `{"version":1,"state":"complete","runner":"github-hosted","buildCache":"restored","compileStart":"2026-12-28T14:32:39Z",
			"testStart":"2026-12-28T14:32:50Z","testEnd":"2026-12-28T14:32:55Z","compile":11,"execution":5,"streams":[{"pkg":"fleet/executor",
			"shard":"executor-0","outcome":"pass","cached":false,"subtests":[],"tests":[
			{"id":1,"repeat":1,"name":"TestRuns","group":"serial-1","outcome":"pass","elapsed":3},
			{"id":2,"repeat":1,"name":"TestNeedsTool","group":"serial-2",` + second + `}]}]}`
	}
	for run := range int64(5) {
		put(run+1, "success", complete(`"outcome":"pass","elapsed":1`))
	}
	put(10, "success", complete(`"outcome":"skip","elapsed":0`))
	put(20, "failure", `{"version":1,"state":"partial","runner":"github-hosted","buildCache":"restored",
		"compileStart":"2026-12-28T14:32:39.5Z","streams":[]}`)
	put(30, "failure", strings.Replace(complete(`"outcome":""`), `"complete"`, `"partial"`, 1))
	const job = `"url":"https://github.com/taskqorg/fleet/actions/runs/`
	for run, want := range map[int64]string{
		10: `{"compile":11,"conclusion":"success","execution":5,"job":11,"phases":[` +
			`{"delta":0,"median":2,"now":2,"phase":"wait","samples":5},{"delta":0,"median":26,"now":26,"phase":"preparation","samples":5},` +
			`{"delta":0,"median":11,"now":11,"phase":"compile","samples":5},{"delta":0,"median":5,"now":5,"phase":"execution","samples":5},` +
			`{"delta":0,"median":6,"now":6,"phase":"remaining","samples":5}],"state":"complete","tests":[` +
			`{"delta":0,"group":"serial-1","median":3,"now":3,"outcome":"pass","package":"fleet/executor","repeat":1,"samples":5,"stream":"executor-0","test":"TestRuns"},` +
			`{"group":"serial-2","now":0,"outcome":"skip","package":"fleet/executor","repeat":1,"samples":5,"stream":"executor-0","test":"TestNeedsTool"}],` +
			job + `10/job/11"}`,
		20: `{"conclusion":"failure","job":21,"phases":[{"now":2,"phase":"wait"},{"now":26.5,"phase":"preparation"},` +
			`{"phase":"compile"},{"phase":"execution"},{"phase":"remaining"}],"state":"partial",` +
			job + `20/job/21"}`,
		30: `{"compile":11,"conclusion":"failure","execution":5,"job":31,"phases":[{"now":2,"phase":"wait"},{"now":26,"phase":"preparation"},` +
			`{"now":11,"phase":"compile"},{"now":5,"phase":"execution"},{"now":6,"phase":"remaining"}],"state":"partial","tests":[` +
			`{"group":"serial-1","now":3,"outcome":"pass","package":"fleet/executor","repeat":1,"stream":"executor-0","test":"TestRuns"},` +
			`{"group":"serial-2","outcome":"","package":"fleet/executor","repeat":1,"stream":"executor-0","test":"TestNeedsTool"}],` +
			job + `30/job/31"}`,
	} {
		var got any
		e.opInto(t, "delivery_test_report", doc{"run": run, "attempt": 1}, e.ownerHeaders(), &got)
		if reply := string(jsonBytes(got)); reply != want {
			t.Errorf("run %d answers\n%s\nwant\n%s", run, reply, want)
		}
	}
}
