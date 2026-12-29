package projectpublisher

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Own test O6: the publishing service, which runs only on Linux, pushes only for the current writer of a task and only
// the authorized commit.
func TestPublishingService(t *testing.T) {
	t.Run("caller", eachCallerHasItsOperations)
	t.Run("handoff", earlierWriterCannotPush)
	t.Run("commit", onlyAuthorizedCommitIsImported)
}

// Only the coordinator authorizes an operation; the executor only redeems what was authorized.
func eachCallerHasItsOperations(t *testing.T) {
	const coordinator, executor, stranger = 1, 2, 3
	p := &publisher{coordinator: coordinator, executor: executor, tickets: map[string]pushTicket{}}
	const fence = `{"action":"fence_task_pushes","base":"main","taskId":"invented-task"}`
	for _, tc := range []struct {
		uid          uint32
		method, path string
		admitted     bool
	}{
		{coordinator, http.MethodPost, "/operation", true}, {executor, http.MethodPost, "/operation", false}, {stranger, http.MethodPost, "/operation", false},
		{executor, http.MethodPost, "/push", true}, {coordinator, http.MethodPost, "/push", false}, {stranger, http.MethodPost, "/push", false},
		{executor, http.MethodPost, "/ci/dispatch", true}, {stranger, http.MethodPost, "/ci/dispatch", false},
		{stranger, http.MethodGet, "/readiness", false}, {executor, http.MethodGet, "/readiness?repo=invented/other", false},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(fence))
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), peerKey{}, tc.uid)))
		if (w.Code == http.StatusOK) != tc.admitted {
			t.Errorf("user %d, %s: status %d, want admitted %t", tc.uid, tc.path, w.Code, tc.admitted)
		}
		if tc.path == "/operation" && tc.admitted && !strings.Contains(w.Body.String(), `"fenced":true`) {
			t.Errorf("the coordinator's operation: %s", w.Body)
		}
	}
}

func earlierWriterCannotPush(t *testing.T) {
	// The start of Fleet's release takes no repository, branch, commit or text from its caller.
	for _, c := range []struct {
		op       Operation
		admitted bool
	}{
		{Operation{Action: StartRelease, Base: "main"}, true},
		{Operation{Action: StartRelease, Base: "main", Repo: Owner + "/invented"}, false},
		{Operation{Action: StartRelease, Base: "main", Head: strings.Repeat("a", 40)}, false},
		{Operation{Action: StartRelease, Base: "main", Branch: "fleet/invented"}, false},
		{Operation{Action: "mark_ready", Base: "main", Branch: "fleet/invented", ReleaseNow: true}, true},
		{Operation{Action: "mark_ready", Base: "main", Branch: "fleet/invented", ReleaseNow: true, Repo: Owner + "/invented"}, false},
		{Operation{Action: "request_merge", Base: "main", Branch: "fleet/invented", ReleaseNow: true, MergeMethod: "merge"}, false},
	} {
		if got := validOperation(c.op); got != c.admitted {
			t.Errorf("%+v: admitted %t", c.op, got)
		}
	}
	// Another repository of the App's organization has the ordinary operations; a name outside it has none.
	for repo, admitted := range map[string]bool{"": true, Repo: true, Owner + "/invented": true, "invented/other": false,
		Owner + "/..": false, Owner + "/a/b": false, Owner + "/": false} {
		if got := validOperation(Operation{Action: "status", Repo: repo, Branch: "fleet/invented", Base: "main"}); got != admitted {
			t.Errorf("repository %q: admitted %t", repo, got)
		}
		if got := validOperation(Operation{Action: ClosePR, Repo: repo, Branch: "fleet/invented", Prefix: "fleet", Base: "main",
			Number: 1, Head: strings.Repeat("a", 40), RetirementStep: RetireClose}); got != admitted {
			t.Errorf("closing in repository %q: admitted %t", repo, got)
		}
	}
	p := &publisher{tickets: make(map[string]pushTicket)}
	const task = "invented-task"
	op := Operation{Action: "publish_draft", Branch: "fleet/invented-writer", TaskID: task}
	redeeming, waiting := p.issue(op), p.issue(op)
	other := p.issue(Operation{Action: "publish_draft", Branch: "fleet/other-writer", TaskID: "invented-other-task"})
	if _, ok := p.consume(redeeming); !ok {
		t.Fatal("publishing ticket could not start its push")
	}
	if err := p.fenceTaskPushes(task); err == nil {
		t.Fatal("moved publishing while the prior writer was pushing")
	}
	p.finishTaskPush(task)
	if err := p.fenceTaskPushes(task); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.consume(waiting); ok {
		t.Fatal("the superseded writer redeemed its unused ticket")
	}
	if _, ok := p.consume(other); !ok {
		t.Fatal("the handoff affected another task's ticket")
	}
}

// A push arrives as a whole pack, as a pack over a recorded base, or as a chain of stored packs.
func onlyAuthorizedCommitIsImported(t *testing.T) {
	ctx, source := t.Context(), t.TempDir()
	run := func(in io.Reader, args ...string) []byte {
		t.Helper()
		out, err := git(ctx, source, in, "", args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	commit := func(message string) string {
		if err := os.WriteFile(filepath.Join(source, "shared.txt"), []byte(message), 0600); err != nil {
			t.Fatal(err)
		}
		run(nil, "add", "shared.txt")
		run(nil, "-c", "user.name=Invented", "-c", "user.email=invented@example.test", "commit", "-m", message)
		return strings.TrimSpace(string(run(nil, "rev-parse", "HEAD")))
	}
	run(nil, "init", "--template=", "--object-format=sha1", ".")
	base, head := commit("base"), commit("head")
	basePack := run(strings.NewReader(base+"\n"), "pack-objects", "--stdout", "--revs")
	whole := run(strings.NewReader(head+"\n"), "pack-objects", "--stdout", "--revs")
	over := append([]byte(IncrementalPackV1+base+"\n"), run(strings.NewReader(head+"\n^"+base+"\n"), "pack-objects", "--stdout", "--revs")...)
	chain := func(last string, cut int) []byte {
		out := []byte(PackChainV1)
		for _, entry := range []struct {
			head string
			pack []byte
		}{{base, basePack}, {last, over}} {
			out = binary.BigEndian.AppendUint64(out, uint64(len(entry.pack)))
			out = append(append(out, entry.head...), entry.pack...)
		}
		return out[:len(out)-cut]
	}
	const mismatch, rejected = "publisher-object-head-mismatch", "publisher-object-pack-rejected"
	other := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, head, want string
		pack             []byte
		stored           bool // the recorded base is in the store
	}{
		{"whole pack", head, "", whole, false},
		{"whole pack, another commit", other, mismatch, whole, false},
		{"pack over its base", head, "", over, true},
		{"pack over its base, another commit", other, mismatch, over, true},
		{"pack without its base", head, "invented base is missing", over, false},
		{"stored chain", head, "", chain(head, 0), false},
		{"stored chain, another commit", head, "publisher-pack-chain-invalid", chain(base, 0), false},
		{"cut chain", head, rejected, chain(head, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, got := t.TempDir(), ""
			err := importPublishingObjects(ctx, dir, bytes.NewReader(tc.pack), tc.head, func(prerequisite string) error {
				if prerequisite != base || !tc.stored {
					return errors.New("invented base is missing")
				}
				_, err := git(ctx, dir, bytes.NewReader(basePack), "", "index-pack", "--strict", "--stdin")
				return err
			})
			if err != nil {
				got = err.Error()
			}
			if got != tc.want {
				t.Fatalf("import = %q, want %q", got, tc.want)
			}
		})
	}
}
