package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"fleet/contract"
)

func TestHostProjectPublishingMissingReason(t *testing.T) {
	settings := runSettings{
		Repos: []projectRepo{{
			ID:     "cs",
			Remote: "git@gitlab.ufobe.com:gradus/cs.git",
			Forge:  "gitlab",
			Host:   "gitlab.ufobe.com",
		}},
	}
	code, got, _ := hostProjectPublishingRefusal(nil, settings, "windows", false, "")
	if code != RefusalHostForge {
		t.Fatalf("got %q, want host_forge", code)
	}
	if !strings.HasPrefix(got, "project forge connection unavailable on windows: ") {
		t.Fatalf("unexpected prefix: %q", got)
	}
	if !strings.Contains(got, "FLEET_FORGE_CONFIG_DIR/glab/config.yml") {
		t.Fatalf("expected glab config path in %q", got)
	}
	if !strings.Contains(got, "gitlab.ufobe.com/gradus/cs") {
		t.Fatalf("expected repo slug in %q", got)
	}

	caps := []string{contract.PublishingHostCapability("gitlab", "gitlab.ufobe.com", "gradus/cs")}
	if code, got, _ := hostProjectPublishingRefusal(caps, settings, "windows", false, ""); code != "" || got != "" {
		t.Fatalf("expected empty reason when capability present, got %q", got)
	}
}

// A green provider status alone cannot admit an exact head, and a recorded
// owner veto must still stop it after its independent Fleet review is recorded.
func TestDeclaredNoQueueMergeAdmission(t *testing.T) {
	env := openTestCoordinator(t, false)
	const project, repo, branch = "lead-assistant", "taskqorg/lead-assistant", "fleet/invented"
	head, stale := strings.Repeat("a", 40), strings.Repeat("b", 40)
	if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		payload := contract.PublishingCommandPayload{
			Action: "request_merge", ProjectId: project, RequestId: "invented-request", Provider: "github",
			Host: "github.com", Repo: repo, BaseBranch: "main", Number: ptr(int64(3)), ExpectedHeadSha: &head,
		}
		cmd := agentCommand{ID: "invented-command", ProjectID: project, Kind: string(contract.CommandKindPublishing)}
		record := contract.PublishingHostRecord{
			ProjectId: ptr(project), Action: ptr(contract.ForgeMergeScopeCheck), RequestId: ptr("invented-request"),
			Provider: "github", Host: "github.com", Repo: repo, BaseBranch: ptr("main"), Number: 3,
			Branch: branch, HeadSha: head, Result: jsonBytes(doc{"mergeQueuePolicy": "none"}),
		}
		review := func(sha string, independent bool) {
			t.Helper()
			err := audit(q, "forge:"+repo+":"+sha, "code-review", nil, doc{
				"headSha": sha, "branch": branch, "host": "github.com", "provider": "github", "independent": independent,
			}, auditExtra{ProjectID: ptr(project)})
			if err != nil {
				t.Fatal(err)
			}
		}
		admit := func(refusal string) {
			t.Helper()
			cmd.Payload = jsonBytes(payload)
			_, err := recordLegacyMergePermission(q, &record, cmd, "")
			if refusal == "" && err != nil || refusal != "" && (err == nil || !strings.Contains(err.Error(), refusal)) {
				t.Fatalf("merge admission error = %v, want %q", err, refusal)
			}
		}
		review(stale, true)
		review(head, false)
		admit("recorded independent review of the exact head")
		review(head, true)
		record.Result = nil
		admit("does not support the project's declared no-queue merge policy")
		record.Result = jsonBytes(doc{"mergeQueuePolicy": "none"})
		veto := func() int64 {
			t.Helper()
			if err := audit(q, "publishing:"+repo, "merge_veto", nil, doc{"number": 3, "branch": branch}, auditExtra{ProjectID: ptr(project)}); err != nil {
				t.Fatal(err)
			}
			seq, err := publishingVetoSequence(q, project, repo, "3", branch)
			if err != nil || seq == 0 {
				t.Fatalf("veto sequence = %d, %v", seq, err)
			}
			return seq
		}
		first := veto()
		admit("on hold after a merge veto")
		for _, tc := range []struct {
			head *string
			want string
		}{
			{nil, "on hold after a merge veto"},
			{&stale, "does not match the dispatched operation"},
		} {
			payload.ExpectedHeadSha, payload.OperatorVetoSeq = tc.head, &first
			admit(tc.want)
		}
		newer := veto()
		payload.ExpectedHeadSha = &head
		admit("on hold after a merge veto")
		payload.OperatorVetoSeq = &newer
		admit("")
		payload.OperatorVetoSeq = nil
		admit("on hold after a merge veto")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The admission transaction commits before its HTTP reply. An unconfirmed
// legacy merge must not acquire a second admission through a request replay.
func TestGitLabLostMergeAdmissionReply(t *testing.T) {
	env := openTestCoordinator(t, false)
	const project, host = "lead-assistant", "invented-merge-host"
	payload := contract.PublishingCommandPayload{
		Action: "request_merge", ProjectId: project, RequestId: "invented-lost-ack",
		Provider: "gitlab", Host: "gitlab.example.test", Repo: "invented/repo",
		BaseBranch: "main", Branch: ptr("fleet/invented"), Number: ptr(int64(7)),
		ExpectedHeadSha: ptr(strings.Repeat("a", 40)),
	}
	queue := func(t *testing.T, payload contract.PublishingCommandPayload) contract.PublishingHostRecord {
		t.Helper()
		var record contract.PublishingHostRecord
		err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			id, err := queuePublishingCommand(q, host, payload)
			if err != nil {
				return err
			}
			command, err := commandGet(q, id)
			if err != nil {
				return err
			}
			record = contract.PublishingHostRecord{
				HostId: host, ProjectId: ptr(project), Action: ptr(contract.ForgeMergeScopeCheck),
				RequestId: &payload.RequestId, CommandId: &id, ExecutionId: &command.ExecutionID,
				Provider: payload.Provider, Host: payload.Host, Repo: payload.Repo,
				Branch: *payload.Branch, BaseBranch: &payload.BaseBranch, Number: *payload.Number,
				HeadSha: *payload.ExpectedHeadSha, State: "OPEN",
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
	admit := func(record contract.PublishingHostRecord) (contract.PublishingHostRecordReply, error) {
		req := &Request{app: env.app, host: &authHost{HostID: host, Holder: testOwnerEmail}}
		return publishingRecordRoute(req, &record)
	}

	requireAdmitted := func(t *testing.T, record contract.PublishingHostRecord) {
		t.Helper()
		ack, err := admit(record)
		if err != nil || !ack.Ok || !isTrue(ack.MergeScopeChecked) {
			t.Fatalf("merge admission did not commit: %+v, %v", ack, err)
		}
	}
	requireReceiptAuthority := func(t *testing.T, record contract.PublishingHostRecord, want bool) {
		t.Helper()
		err := env.app.store.Read(env.ctx, nil, func(q *Request) error {
			allowed, err := mayObserveMergeReceipt(q, &record, agentCommand{ID: *record.CommandId})
			if err != nil || allowed != want {
				t.Fatalf("command %s can settle as an admitted receipt = %v, %v; want %v", *record.CommandId, allowed, err, want)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	record := queue(t, payload)
	requireAdmitted(t, record)
	// Drop the caller's reply after the transaction, before any provider mutation.
	requireReceiptAuthority(t, record, true)
	t.Run("original command", func(t *testing.T) {
		requireGitLabMergeReplayRefused(t, admit, record)
	})
	t.Run("redispatched request", func(t *testing.T) {
		replay := queue(t, payload) // public retries and mediator fallback create a new command
		if *replay.CommandId == *record.CommandId {
			t.Fatal("fixture reused the original delivery command")
		}
		requireGitLabMergeReplayRefused(t, admit, replay)
		requireReceiptAuthority(t, replay, false)
	})
	t.Run("independent requests and exact scopes", func(t *testing.T) {
		changed := payload
		changed.RequestId = "invented-independent-id"
		requireAdmitted(t, queue(t, changed))
		changed = payload
		changed.ExpectedHeadSha = ptr(strings.Repeat("b", 40))
		requireAdmitted(t, queue(t, changed))
		changed = payload
		changed.Number = ptr(int64(8))
		requireAdmitted(t, queue(t, changed))
	})
	t.Run("concurrent different commands", func(t *testing.T) {
		fresh := payload
		fresh.RequestId = "invented-race-id"
		first, second := queue(t, fresh), queue(t, fresh)
		type outcome struct {
			record contract.PublishingHostRecord
			ack    contract.PublishingHostRecordReply
			err    error
		}
		start, outcomes := make(chan struct{}), make(chan outcome, 2)
		for _, candidate := range []contract.PublishingHostRecord{first, second} {
			go func() {
				<-start
				ack, err := admit(candidate)
				outcomes <- outcome{candidate, ack, err}
			}()
		}
		close(start)
		admitted := 0
		for range 2 {
			got := <-outcomes
			if got.err == nil && got.ack.Ok && isTrue(got.ack.MergeScopeChecked) {
				admitted++
				requireReceiptAuthority(t, got.record, true)
				continue
			}
			assertGitLabMergeReplayRefused(t, got.ack, got.err)
			requireReceiptAuthority(t, got.record, false)
		}
		if admitted != 1 {
			t.Fatalf("concurrent requests granted %d admissions; want one", admitted)
		}
	})
	t.Run("retained legacy acknowledgements", func(t *testing.T) {
		for _, mode := range []string{"publishing", "tombstoned publishing", "native", "keyed native"} {
			t.Run(mode, func(t *testing.T) {
				legacy := payload
				legacy.RequestId = "invented-legacy-" + mode
				session := newID()
				legacy.Branch = ptr("fleet/teams/" + session)
				if mode == "keyed native" {
					legacy.Branch = ptr("fleet/teams/" + contract.WorkspaceSession(session, "invented-workspace"))
				}
				old := queue(t, legacy)
				err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					if mode == "native" || mode == "keyed native" {
						// Native commands have no persisted publishing request ID in their payload.
						if err := sessionPut(q, &agentSession{ID: session, ProjectID: project}); err != nil {
							return err
						}
						id := newID()
						if err := commandPut(q, &agentCommand{ID: id, SessionID: session, HostID: host,
							ProjectID: project, Kind: string(contract.CommandKindStart), Status: "completed"}); err != nil {
							return err
						}
						old.CommandId = &id
					}
					if mode == "tombstoned publishing" {
						if err := showDeleted(q); err != nil {
							return err
						}
						if _, err := q.tx.Exec(q.ctx(), "UPDATE command SET tombstoned_at = now() WHERE id = $1", *old.CommandId); err != nil {
							return err
						}
					}
					// Seed the historical representation alone, without the new stable key.
					target := mergeReceiptBinding(project, *old.CommandId, &old)
					return audit(q, target, "merge_admitted", nil, nil, auditExtra{ProjectID: ptr(project)})
				})
				if err != nil {
					t.Fatal(err)
				}
				requireReceiptAuthority(t, old, true)
				replay := queue(t, legacy)
				requireGitLabMergeReplayRefused(t, admit, replay)
				requireReceiptAuthority(t, replay, false)
			})
		}
	})
	t.Run("migration with long historical request", func(t *testing.T) {
		const migrationID = "20261218T1650Z_legacy_merge_admission_lookup"
		lifecycleSQL(t, env, "DROP INDEX command_publishing_merge_request")
		lifecycleSQL(t, env, "DELETE FROM schema_migration WHERE id=$1", migrationID)

		var id strings.Builder
		for i := range 64 {
			fmt.Fprintf(&id, "%x", sha256.Sum256([]byte(fmt.Sprint(i))))
		}
		legacy := payload
		legacy.RequestId = id.String()
		old := queue(t, legacy)
		if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			target := mergeReceiptBinding(project, *old.CommandId, &old)
			return audit(q, target, "merge_admitted", nil, nil, auditExtra{ProjectID: ptr(project)})
		}); err != nil {
			t.Fatal(err)
		}

		if err := migrate(env.ctx, testPGURL("fleet", env.dbName, env.sockDir, env.pgPort)); err != nil {
			t.Fatalf("migrate a retained %d-byte request ID: %v", len(legacy.RequestId), err)
		}
		if err := env.app.store.Read(env.ctx, nil, func(q *Request) error {
			var enforced bool
			if err := q.tx.QueryRow(q.ctx(), "SELECT row_security_active('command')").Scan(&enforced); err != nil {
				return err
			}
			if !enforced {
				t.Fatal("admission lookup must run under command RLS")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		requireGitLabMergeReplayRefused(t, admit, queue(t, legacy))
		legacy.RequestId += "-independent"
		requireAdmitted(t, queue(t, legacy))
	})
}

func requireGitLabMergeReplayRefused(t *testing.T, admit func(contract.PublishingHostRecord) (contract.PublishingHostRecordReply, error), record contract.PublishingHostRecord) {
	t.Helper()
	ack, err := admit(record)
	assertGitLabMergeReplayRefused(t, ack, err)
}

func assertGitLabMergeReplayRefused(t *testing.T, ack contract.PublishingHostRecordReply, err error) {
	t.Helper()
	var httpErr *HTTPError
	if ack.Ok || !errors.As(err, &httpErr) || httpErr.Code != http.StatusConflict ||
		!strings.Contains(httpErr.Msg, "Inspect exact-head status before retry") {
		t.Fatalf("replayed request received %+v, %v; want 409 requiring exact-head status", ack, err)
	}
}
