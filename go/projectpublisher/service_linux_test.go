package projectpublisher

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Own test O6: the publishing service, which runs only on Linux, pushes only for the current writer of a task and only
// the authorized commit.
func TestPublishingService(t *testing.T) {
	t.Run("handoff", earlierWriterCannotPush)
	t.Run("commit", onlyAuthorizedCommitIsImported)
}

func earlierWriterCannotPush(t *testing.T) {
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
