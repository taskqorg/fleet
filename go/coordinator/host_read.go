package main

// host_read (docs/designs/fleet-agent-changes.md#64-host_read): counts from the coordinator's own host for an agent that
// proves a delivery, with no new host or database right. The coordinator reads the journal of its own systemd unit as
// its own Linux user, and its database role reads its own sessions in pg_stat_activity. A reply carries numbers only:
// never a log line and never query text.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

const (
	hostReadProject        = "fleet" // the project that owns the coordinator installation
	hostReadAuditTarget    = "coordinator:host-read"
	hostReadJournalCounts  = "journal-counts"
	hostReadDBActivity     = "db-activity"
	hostReadMaxWindow      = 24 * time.Hour
	hostReadBucket         = 10 * time.Minute
	hostReadJournalTimeout = 45 * time.Second
)

// hostReadPatterns: the fixed journal patterns, each one literal substring. A caller names an id, never a string of its
// own: free strings would let an agent probe the log by guessing. A new pattern is a reviewed change of this list, of
// the request's enum (contracts/ops-executions.schema.json) and of the table in the specification.
var hostReadPatterns = []struct{ id, literal string }{
	{"context-deadline-exceeded", "context deadline exceeded"},
	{"managed-account-row-lock", `could not obtain lock on row in relation "managed_account"`},
}

// hostReadMatchers: the fixed query matchers, each the leading comment sqlc puts before a typed query
// (go/coordinator/db), which is how the query appears in pg_stat_activity.
var hostReadMatchers = []struct{ id, prefix string }{
	{"work-stalls-view", "-- name: WorkStallsView :"},
}

// hostReadUnavailable: why a recipe counted nothing. It becomes the reply's state unavailable, never a zero count.
type hostReadUnavailable string

func (e hostReadUnavailable) Error() string { return string(e) }

// hostReadJournal streams the coordinator's own journal entries between from and to (whole seconds around the window)
// to read, as journalctl JSON lines. Tests replace it.
var hostReadJournal = ownJournal

func init() {
	op("host_read", hostRead)
}

func hostRead(q *Request, r *contract.HostReadRequest) (contract.HostReadReply, error) {
	out := contract.HostReadReply{Recipe: r.Recipe, State: "ok"}
	if err := hostReadAuthority(q); err != nil {
		return out, err
	}
	literal, from, to, err := hostReadArgs(r, nowMs())
	if err != nil {
		return out, err
	}
	// The record commits before anything is read, so no read goes unrecorded.
	args := struct {
		Pattern *string `json:"pattern,omitempty"`
		From    *int64  `json:"from,omitempty"`
		To      *int64  `json:"to,omitempty"`
	}{Pattern: r.Pattern}
	if r.Recipe == hostReadJournalCounts {
		args.From, args.To = &from, &to
	}
	if err := q.app.store.Write(q.ctx(), q, nil, func(wq *Request) error {
		return audit(wq, hostReadAuditTarget, r.Recipe, nil, args, auditExtra{ProjectID: ptr(hostReadProject)})
	}); err != nil {
		return out, err
	}
	if r.Recipe == hostReadJournalCounts {
		out.Journal, err = hostReadJournalCount(q.ctx(), *r.Pattern, literal, from, to)
	} else {
		out.Activity, err = hostReadActivity(q)
	}
	var unavailable hostReadUnavailable
	if errors.As(err, &unavailable) {
		out.State, out.Reason, out.Journal, out.Activity = "unavailable", ptr(string(unavailable)), nil, nil
		return out, nil
	}
	return out, err
}

// hostReadArgs checks a request against the fixed lists and the window limits: the literal of its journal pattern and
// its window [from, to] in epoch milliseconds, to defaulting to now.
func hostReadArgs(r *contract.HostReadRequest, now int64) (literal string, from, to int64, err error) {
	switch r.Recipe {
	case hostReadJournalCounts:
		i := slices.IndexFunc(hostReadPatterns, func(p struct{ id, literal string }) bool { return p.id == deref(r.Pattern) })
		if i < 0 {
			ids := []string{}
			for _, p := range hostReadPatterns {
				ids = append(ids, p.id)
			}
			return "", 0, 0, fail(400, "pattern must be one of: "+strings.Join(ids, ", "))
		}
		literal = hostReadPatterns[i].literal
		if r.From == nil {
			return "", 0, 0, fail(400, "Expected from")
		}
		from, to = *r.From, now
		if r.To != nil {
			to = *r.To
		}
		switch {
		case from <= 0:
			return "", 0, 0, fail(400, "from must be a positive epoch time")
		case to > now:
			return "", 0, 0, fail(400, "to is in the future")
		case from >= to:
			return "", 0, 0, fail(400, "from must be before to")
		case to-from > hostReadMaxWindow.Milliseconds():
			return "", 0, 0, fail(400, "The window is at most 24 hours")
		}
	case hostReadDBActivity:
		if r.Pattern != nil || r.From != nil || r.To != nil {
			return "", 0, 0, fail(400, "db-activity takes no pattern, from or to")
		}
	default:
		return "", 0, 0, fail(400, "recipe must be one of: "+hostReadJournalCounts+", "+hostReadDBActivity)
	}
	return literal, from, to, nil
}

// hostReadAuthority: the coordinator installation belongs to project fleet (fleet-project-access.md, Fleet's own
// database). A person needs full access (the owner). An agent execution needs its own project to be fleet and a
// director who sees that project; an outside agent connection carries a project scope and so is refused.
func hostReadAuthority(q *Request) error {
	refuse := fail(403, "host_read is for the owner and for runs of project "+hostReadProject)
	p := q.person
	if p == nil {
		return refuse
	}
	if q.agent == "" {
		if !fullAccess(p) {
			return refuse
		}
		return nil
	}
	id, ok := strings.CutPrefix(q.agent, "execution:")
	if !ok || id == "" || !mayAccessProjectID(p, hostReadProject) {
		return refuse
	}
	project := ""
	err := q.app.store.Read(q.ctx(), q, func(rq *Request) error {
		row, err := rq.db().ExecutionByID(rq.ctx(), id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		project = deref(row.ProjectID)
		return err
	})
	if err != nil {
		return err
	}
	if project != hostReadProject {
		return refuse
	}
	return nil
}

// hostReadActivity: one sample of the coordinator role's sessions. It runs on the pool, outside any request scope.
func hostReadActivity(q *Request) (*contract.HostReadActivity, error) {
	prefixes := []string{}
	for _, m := range hostReadMatchers {
		prefixes = append(prefixes, m.prefix)
	}
	rows, err := connDB(q.ctx(), q.app).HostReadActivity(q.ctx(), prefixes)
	if err != nil {
		return nil, err
	}
	out := &contract.HostReadActivity{Matchers: []contract.HostReadActivityMatcher{}}
	for _, m := range hostReadMatchers {
		i := slices.IndexFunc(rows, func(r db.HostReadActivityRow) bool { return r.Prefix == m.prefix })
		if i < 0 {
			return nil, fmt.Errorf("host_read: no activity row for matcher %s", m.id)
		}
		row := rows[i]
		if row.HiddenSessions > 0 {
			return nil, hostReadUnavailable(fmt.Sprintf("The coordinator role cannot read the query text of %d of its %d sessions", row.HiddenSessions, row.Sessions))
		}
		out.SampledAt, out.Sessions, out.ActiveSessions = row.SampledAtMs, row.Sessions, row.ActiveSessions
		out.Matchers = append(out.Matchers, contract.HostReadActivityMatcher{Id: m.id, Active: row.Active, OldestAgeSeconds: row.OldestAgeSeconds})
	}
	return out, nil
}

// hostReadJournalCount counts the journal lines of the window and those that contain literal.
func hostReadJournalCount(ctx context.Context, pattern, literal string, from, to int64) (*contract.HostReadJournal, error) {
	var out *contract.HostReadJournal
	err := hostReadJournal(ctx, time.UnixMilli(from), time.UnixMilli(to), func(r io.Reader) error {
		var err error
		out, err = hostReadTally(r, literal, from, to)
		return err
	})
	if err != nil {
		return nil, err
	}
	if out.Lines == 0 {
		// Zero lines prove no coverage (an unreadable or rotated journal looks the same), so they are not zero matches.
		return nil, hostReadUnavailable("The journal holds no line of the coordinator in the window, so the window is not covered")
	}
	out.Pattern = pattern
	return out, nil
}

// hostReadTally reads journalctl JSON lines (-o json) and counts those inside [from, to] and those whose MESSAGE
// contains literal, in total and per bucket. It keeps no text.
func hostReadTally(r io.Reader, literal string, from, to int64) (*contract.HostReadJournal, error) {
	bucket := hostReadBucket.Milliseconds()
	first := from - from%bucket
	out := &contract.HostReadJournal{From: from, To: to, BucketMs: bucket, Buckets: []contract.HostReadJournalBucket{}}
	for start := first; start <= to; start += bucket {
		out.Buckets = append(out.Buckets, contract.HostReadJournalBucket{Start: start})
	}
	lines := bufio.NewReaderSize(r, 1<<16)
	for {
		line, err := lines.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			var entry struct {
				At      string          `json:"__REALTIME_TIMESTAMP"`
				Message json.RawMessage `json:"MESSAGE"`
			}
			if json.Unmarshal(line, &entry) != nil {
				return nil, hostReadUnavailable("journalctl answered a line that is not a journal entry")
			}
			micros, perr := strconv.ParseInt(entry.At, 10, 64)
			if perr != nil {
				return nil, hostReadUnavailable("journalctl answered an entry without its time")
			}
			if at := micros / 1000; at >= from && at <= to {
				b := &out.Buckets[(at-first)/bucket]
				if out.Lines == 0 || at < out.FirstAt {
					out.FirstAt = at
				}
				out.LastAt = max(out.LastAt, at)
				out.Lines++
				b.Lines++
				if strings.Contains(journalMessage(entry.Message), literal) {
					out.Matches++
					b.Matches++
				}
			}
		}
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// journalMessage: a journal MESSAGE as text. journalctl writes a string, or a list of byte values when the message is
// not valid UTF-8, or null when it is too large to print (not with --all).
func journalMessage(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var bytes []uint8Value
	if json.Unmarshal(raw, &bytes) == nil {
		b := make([]byte, len(bytes))
		for i, v := range bytes {
			b[i] = byte(v)
		}
		return string(b)
	}
	return ""
}

// uint8Value: one byte of a JSON number list (a []byte would decode base64 text instead).
type uint8Value uint8

// ownJournal runs journalctl for the coordinator's own systemd unit, found in its own control group, and hands the
// output to read. Every reason it cannot is a hostReadUnavailable.
func ownJournal(ctx context.Context, from, to time.Time, read func(io.Reader) error) error {
	if runtime.GOOS != "linux" {
		return hostReadUnavailable("The coordinator runs on " + runtime.GOOS + "; its journal is read on Linux with systemd only")
	}
	cgroup, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return hostReadUnavailable("The coordinator cannot read its control group, so its systemd unit is unknown")
	}
	match, ok := ownJournalMatch(string(cgroup), os.Getuid())
	if !ok {
		return hostReadUnavailable("The coordinator does not run as a systemd service unit, so it has no journal of its own")
	}
	bin, err := osexec.LookPath("journalctl")
	if err != nil {
		return hostReadUnavailable("journalctl is not installed on the coordinator's host")
	}
	ctx, cancel := context.WithTimeout(ctx, hostReadJournalTimeout)
	defer cancel()
	// Whole seconds around the window; hostReadTally keeps the exact bounds. --all prints a long MESSAGE in full
	// (journalctl answers null for one over 4096 bytes otherwise, which would hide a match).
	args := append([]string{"--no-pager", "--quiet", "--all", "--output=json", "--output-fields=MESSAGE",
		"--since=@" + strconv.FormatInt(from.Unix(), 10), "--until=@" + strconv.FormatInt(to.Unix()+1, 10)}, match...)
	cmd := obs.CommandContext(ctx, bin, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return hostReadUnavailable("journalctl did not start on the coordinator's host")
	}
	readErr := read(stdout)
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		return hostReadUnavailable(fmt.Sprintf("journalctl did not finish within %d s", int(hostReadJournalTimeout.Seconds())))
	case ctx.Err() != nil:
		return ctx.Err()
	case waitErr != nil:
		return hostReadUnavailable("journalctl failed on the coordinator's host: " + waitErr.Error())
	}
	return readErr
}

// ownJournalMatch: the journal match fields of the unit a control group file (/proc/self/cgroup) names. A user unit
// (under user@<uid>.service) is matched with the user's id, as its lines are stored in the user's journal.
func ownJournalMatch(cgroup string, uid int) ([]string, bool) {
	for _, line := range strings.Split(strings.TrimSpace(cgroup), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 || parts[1] != "" && parts[1] != "name=systemd" {
			continue
		}
		segments := strings.Split(strings.Trim(parts[2], "/"), "/")
		// The innermost service: a unit may keep its processes in a sub-group of its own.
		unit, user := "", false
		for _, s := range segments {
			if strings.HasPrefix(s, "user@") {
				user = true
			} else if strings.HasSuffix(s, ".service") {
				unit = s
			}
		}
		if unit == "" {
			return nil, false
		}
		if user {
			return []string{"_UID=" + strconv.Itoa(uid), "_SYSTEMD_USER_UNIT=" + unit}, true
		}
		return []string{"_SYSTEMD_UNIT=" + unit}, true
	}
	return nil, false
}
