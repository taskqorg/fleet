package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestGrantedQuestionPathPlacementOnWindowsAndPDS18(t *testing.T) {
	const project, director = "desiign", "agents@trial.test"
	const folder = "/home/fixture/service/runtime"
	for _, host := range []struct {
		id       string
		platform contract.Platform
	}{{"windows", contract.PlatformWin32}, {"pds18-native", contract.PlatformLinux}} {
		t.Run(host.id, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
			h := e.ownerHeaders()
			asDirector := e.ownerHeaders()
			asDirector["X-Fleet-Person"] = director
			if host.id != "windows" { // the fixture project configures a checkout on windows only
				addTestCheckout(t, e, project, host.id, "/home/fleet-agent/desiign")
			}
			token := e.registerHost(t, host.id)
			lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
				VALUES ('fleet-secondary','fleet-secondary','codex',$1,'all',$2)`, testOwnerEmail,
				jsonBytes(doc{"bindings": []doc{{"hostId": host.id, "binding": "fixture-binding", "readiness": "ready"}}}))
			lifecycleSQL(t, e, `INSERT INTO access_server(id,address) VALUES ('fixture-server', '192.0.2.14')`)
			lifecycleSQL(t, e, `INSERT INTO access_grant(id,project_id,server_id,kind,level,state,request_id,asked_by,payload)
				VALUES ('fixture-grant',$1,'fixture-server','files','read','ready','fixture-grant','agent:worker',$2::jsonb)`,
				project, jsonBytes(doc{"scope": doc{"paths": []string{folder}}, "connection": "fixture-files"}))
			code, body := e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", contract.PollRequest{
				HostId: host.id, Platform: host.platform, Load: testPlacementLoad(), ProjectRoots: []string{project},
				HostPaths:    []string{"/", "/home/fleet-agent"},
				Capabilities: []string{string(contract.CapabilityStartAccessV1), string(contract.CapabilityCheckoutOriginV1), "codex"},
			}, map[string]string{"Authorization": "Bearer " + token})
			if code != 200 {
				t.Fatalf("fixture host poll: %d %v", code, body)
			}
			for _, tc := range []struct {
				name, questionPath string
				place              bool
			}{
				{"granted question", folder + "/logs/jobs.log", true},
				{"repeated separator", "/home/fixture/service//runtime/logs/jobs.log", true},
				{"current directory", "/home/fixture/service/./runtime/logs/jobs.log", true},
				{"ungranted", "/home/fixture/service/config/main.php", false},
				{"prefix collision", folder + "-other/logs/jobs.log", false},
				{"plain terminal", folder + "/..", false},
				{"parenthesised terminal", "(" + folder + "/..)", false},
				{"file URI terminal", "file://" + folder + "/..", false},
				{"encoded file URI terminal", "file://" + folder + "/%2E%2e", false},
				{"bare encoded terminal", folder + "/%2E%2e", false},
				{"bare encoded first dot", folder + "/%2e.", false},
				{"bare encoded second dot", folder + "/.%2e", false},
				{"literal percent filename", folder + "/report%20copy.txt", true},
				{"percent dots within a name", folder + "/%2e%2e.txt", true},
				{"file URI with a literal percent", "file://" + folder + "/%252e%252e", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					startId := newID()
					var task contract.TaskCreateReply
					e.opInto(t, "task_create", doc{"requestId": startId, "projectId": project, "title": "Inspect an authorized folder",
						"expectedOutcome": "Answer the fixture question.", "completionRequirements": doc{"visualImpact": "nonvisual"}}, asDirector, &task)
					var session contract.SessionStartReply
					e.opInto(t, "session_start", doc{"projectId": project, "taskId": task.Id, "requestId": newID(),
						"profileId": "codex-researcher", "text": "Prepare the fixture question."}, asDirector, &session)
					writer, _ := jsonText(session.ExecutionId)
					if writer == "" {
						t.Fatal("missing fixture writer")
					}
					lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, writer)
					qid := newID()
					if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
						_, err := askQuestionAs(q, questionAsk{ID: qid, Kind: "agent_question",
							Text: "May I inspect " + tc.questionPath + " now?", ProjectID: project, TaskID: task.Id,
							SessionID: &session.SessionId, ExecutionID: &writer, AskedBy: ptr("execution:" + writer)})
						return err
					}); err != nil {
						t.Fatal(err)
					}
					e.opInto(t, "question_answer", doc{"questionId": qid, "answer": "Yes, proceed."}, h, new(contract.QuestionRow))
					request := "reply:" + qid
					runLifecycleWake(t, e, request, time.Now().Add(time.Second))
					var run, message string
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT execution_id,text FROM message
						WHERE session_id=$1 AND request_id=$2`, session.SessionId, request).Scan(&run, &message); err != nil ||
						!strings.Contains(message, tc.questionPath) {
						t.Fatalf("continuation did not preserve the path from the question: %v", err)
					}
					t.Cleanup(func() {
						lifecycleSQL(t, e, `UPDATE command SET status='stopped' WHERE execution_id=$1 AND status='pending'`, run)
						lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run)
					})
					if err := e.app.dispatchRun(e.ctx, ""); err != nil {
						t.Fatal(err)
					}
					var placed, detail string
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,''),coalesce(data->>'waitDetail','')
						FROM execution WHERE id=$1`, run).Scan(&placed, &detail); err != nil {
						t.Fatal(err)
					}
					if tc.place && placed != host.id {
						t.Fatalf("granted question reply: placement=%q want=%q wait=%q", placed, host.id, detail)
					}
					if !tc.place && (placed != "" || !strings.HasPrefix(detail, "The task names /home/fixture/service/")) {
						t.Fatalf("uncovered question reply: placement=%q wait=%q", placed, detail)
					}
					if strings.HasPrefix(tc.name, "bare encoded") && !strings.Contains(detail, tc.questionPath) {
						t.Fatalf("host-path diagnosis changed the bare spelling: wait=%q", detail)
					}
				})
			}
		})
	}
}
