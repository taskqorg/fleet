package main

import (
	"testing"
)

// A borrowed subscription keeps the holder's implicit connections. Explicit
// grants still use the director, project and experiment recorded on the run.
func TestSubscriptionConnectionHolder(t *testing.T) {
	holder, director, project := "holder@trial.test", "director@trial.test", "invented-project"
	run := mintRun{DirectedBy: &director, ProjectID: &project, SubscriptionHolder: &holder}
	connection := apiConnection{Holder: holder}
	if !connAllowedFor(connection, run) {
		t.Fatal("serving holder lost the holder-only connection")
	}
	connection.Access.People = []string{holder}
	if connAllowedFor(connection, run) {
		t.Fatal("serving holder bypassed an explicit people list")
	}
	connection.Access.People = []string{director}
	if !connAllowedFor(connection, run) {
		t.Fatal("director lost the explicit people grant")
	}
	connection.Access.People = nil
	run.SubscriptionHolder = nil
	if connAllowedFor(connection, run) {
		t.Fatal("run without a subscription acquired someone else's connection")
	}
	connection.Holder = director
	if !connAllowedFor(connection, run) {
		t.Fatal("run without a subscription lost its director's implicit grant")
	}
}
