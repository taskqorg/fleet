package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"fleet/contract"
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
	for _, req := range []contract.LiveDeliveryHistoryRequest{{}, {Hours: ptr(int64(168)), ToMs: ptr(int64(0))}} {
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
	if _, err := liveDeliveryHistory(&Request{}, &contract.LiveDeliveryHistoryRequest{ProjectIds: []string{"p1"}}); err == nil {
		t.Fatal("Fleet delivery aggregates leaked outside project focus")
	}
	if _, err := liveDeliveryHistory(&Request{}, &contract.LiveDeliveryHistoryRequest{ExcludeProjectIds: []string{ciProject}}); err == nil {
		t.Fatal("Fleet delivery aggregates leaked into an ignored project view")
	}

	for id, seen := range map[string]bool{"o/a#1": true, "o/b#2": false, "taskqorg/fleet#3": false} {
		if c, err := cardPullRequest(&Request{person: &member}, id); err != nil || (c != nil) != seen {
			t.Fatalf("p1 opens the card %s: %+v %v", id, c, err)
		}
	}
}
