package main

import (
	"fmt"
	"testing"
)

func TestReservationStallAuditAdvancesPastPermanentErrors(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	_, _, run := seedWriterTask(t, e, "audit stalled reservations", "deliver")
	for i := 0; i < 65; i++ {
		id := fmt.Sprintf("fair-%03d", i)
		lifecycleSQL(t, e, `INSERT INTO required_reservation_intent(artifact_id,execution_id,project_id,identity,initiating,initiation_started_at) VALUES ($1,$2,$3,'{}',true,now()-interval '31 minutes' + $4::int * interval '1 millisecond')`, id, run, fleetReviewProject, i)
	}
	lifecycleSQL(t, e, `CREATE FUNCTION reject_stall_problem() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.cause LIKE 'problem:artifact-reservation:fair-0%' AND NEW.cause <> 'problem:artifact-reservation:fair-064' THEN RAISE EXCEPTION 'fixture rejection'; END IF; RETURN NEW; END $$; CREATE TRIGGER reject_stall_problem BEFORE INSERT ON problem FOR EACH ROW EXECUTE FUNCTION reject_stall_problem()`)
	if err := auditReservationStalls(e.ctx, e.app); err == nil {
		t.Fatal("expected first page errors")
	}
	if err := auditReservationStalls(e.ctx, e.app); err != nil {
		t.Fatalf("second page: %v", err)
	}
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause='problem:artifact-reservation:fair-064' AND state='open'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("later item problems=%d err=%v", n, err)
	}
	if err := auditReservationStalls(e.ctx, e.app); err == nil {
		t.Fatal("failed items were not retried after wrap")
	}
}

func TestReservationStallAuditFiniteSweepUnderContinuousArrivals(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	_, _, run := seedWriterTask(t, e, "audit stalled reservations", "deliver")
	for i := 0; i < 65; i++ {
		id := fmt.Sprintf("fair-%03d", i)
		lifecycleSQL(t, e, `INSERT INTO required_reservation_intent(artifact_id,execution_id,project_id,identity,initiating,initiation_started_at) VALUES ($1,$2,$3,'{}',true,now()-interval '31 minutes' + $4::int * interval '1 millisecond')`, id, run, fleetReviewProject, i)
	}
	lifecycleSQL(t, e, `CREATE FUNCTION reject_stall_problem() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.cause LIKE 'problem:artifact-reservation:fair-0%' AND NEW.cause <> 'problem:artifact-reservation:fair-064' THEN RAISE EXCEPTION 'fixture rejection'; END IF; RETURN NEW; END $$; CREATE TRIGGER reject_stall_problem BEFORE INSERT ON problem FOR EACH ROW EXECUTE FUNCTION reject_stall_problem()`)
	if err := auditReservationStalls(e.ctx, e.app); err == nil {
		t.Fatal("expected first page errors")
	}
	for i := 0; i < 64; i++ {
		id := fmt.Sprintf("new-%03d", i)
		lifecycleSQL(t, e, `INSERT INTO required_reservation_intent(artifact_id,execution_id,project_id,identity,initiating,initiation_started_at) VALUES ($1,$2,$3,'{}',true,now()-interval '30 minutes' - interval '1 second' + $4::int * interval '1 millisecond')`, id, run, fleetReviewProject, i)
	}
	if err := auditReservationStalls(e.ctx, e.app); err != nil {
		t.Fatalf("second page: %v", err)
	}
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause='problem:artifact-reservation:fair-064' AND state='open'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("later item problems=%d err=%v", n, err)
	}
	if err := auditReservationStalls(e.ctx, e.app); err == nil {
		t.Fatal("failed items were not retried after wrap")
	}
}
