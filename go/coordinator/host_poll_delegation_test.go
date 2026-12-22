package main

import (
	"testing"
)

func TestDelegationGated(t *testing.T) {
	for _, c := range []struct {
		kind    string
		ev      pollExecutionView
		capture bool
		want    bool
	}{
		{"start", pollExecutionView{State: "preparing"}, false, true},
		{"steer", pollExecutionView{State: "running"}, false, true},
		{"script", pollExecutionView{State: "running"}, false, true},
		{"start", pollExecutionView{State: "preparing", ReviewReplan: true}, false, false},
		{"teardown", pollExecutionView{State: "running"}, false, false},
		{"teardown", pollExecutionView{State: "succeeded"}, false, false},
		{"teardown", pollExecutionView{State: "succeeded", ReviewReplan: true}, false, false},
		{"stop", pollExecutionView{State: "running"}, false, false},
		{"script", pollExecutionView{State: "running"}, true, false},
		{"script", pollExecutionView{State: "cancelled"}, false, false},
		{"start", pollExecutionView{State: "cancelled"}, false, true},
		{"input", pollExecutionView{State: "failed"}, false, true},
	} {
		if got := delegationGated(c.kind, c.ev, c.capture); got != c.want {
			t.Errorf("%s %+v capture=%t: %t, want %t", c.kind, c.ev, c.capture, got, c.want)
		}
	}
}
