package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

// Fleet undoes only what Fleet did (owner decision 2026-12-23, docs/contracts/task-lifecycle.md, "A stop on the forge").
// When somebody else sets a change to draft, takes it out of the merge queue or switches off its auto-merge, its task is
// held until a person releases it.

// forgeStopTool reads who changed a change's draft state, merge queue entry and auto-merge.
const forgeStopTool = "delivery_stop_events"

// forgeStopReleased (on the task) records that a person or an agent let the task go on (letsTaskGo). It covers every stop made
// before it.
const forgeStopReleased = "forge_stop_released"

type forgeStopKind string

const (
	forgeDraft    forgeStopKind = "draft"
	forgeReady    forgeStopKind = "ready"
	forgeMergeOn  forgeStopKind = "merge-on" // auto-merge enabled, or added to the merge queue
	forgeDequeued forgeStopKind = "dequeued"
	forgeMergeOff forgeStopKind = "merge-off"
)

var forgeStopText = map[forgeStopKind]string{
	forgeDraft: "set it to draft", forgeDequeued: "took it out of the merge queue", forgeMergeOff: "switched off its auto-merge",
}

// forgeStopReceipts: the Fleet publishing action whose receipt explains an event of this kind.
var forgeStopReceipts = map[forgeStopKind]string{
	forgeReady: "mark_ready", forgeMergeOn: "request_merge", forgeDequeued: "cancel_merge_request", forgeMergeOff: "cancel_merge_request",
}

type forgeStopEvent struct {
	ID    string // of the forge
	Kind  forgeStopKind
	Actor string // login; empty when the forge names none
	At    time.Time
}

// forgeChange names one change of a task.
type forgeChange struct {
	project string
	ref     contract.RepoRef
	number  int64
}

// forgeStopsNeeded asks Store.write to roll back, read the events outside the transaction and run it again.
type forgeStopsNeeded struct{ change forgeChange }

func (e *forgeStopsNeeded) Error() string {
	return "the forge's record of who stopped the change is needed"
}

// forgeStopsUnread: the read failed for now, so Fleet does not know whether a person stopped the change.
type forgeStopsUnread struct{ err error }

func (e *forgeStopsUnread) Unwrap() []error {
	return []error{fail(409, "Fleet could not read on the forge who last changed the draft state and the merge of this change, so it changes neither. Try again"), e.err}
}
func (e *forgeStopsUnread) Error() string { return "read who stopped the change: " + e.err.Error() }

// readForgeStops reads the events. A passing fault is an error: the action waits. A lasting refusal is not, because it
// would stop every delivery of the repository: Fleet acts as if nobody stopped the change, and one Problem per connection
// and repository says that it cannot see it. The next complete answer for that repository closes the Problem.
func readForgeStops(ctx context.Context, a *App, c forgeChange) ([]forgeStopEvent, error) {
	read, connection, keyed, err := forgeChangeReader(ctx, a, c)
	if err != nil {
		return nil, err
	}
	var events []forgeStopEvent
	err = fmt.Errorf("%w: the connection has no active key", errForgeStopRefused)
	if keyed {
		events, err = forgeStopEvents(ctx, c, read)
	}
	if ctx.Err() != nil || err != nil && !forgeStopRefused(err) {
		return nil, cmp.Or(err, ctx.Err())
	}
	return events, forgeStopsBlind(ctx, a, connection, c, err)
}

// forgeChangeReader reads one change on the forge now, through its project's connection. keyed: that has an active key.
func forgeChangeReader(ctx context.Context, a *App, c forgeChange) (_ gitLabDeliveryRead, connection string, keyed bool, _ error) {
	owner, repo, _ := strings.Cut(c.ref.Slug, "/")
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		if c.ref.Provider == "github" {
			connection, _, keyed, err = githubConnectionOf(q, owner)
			return err
		}
		for _, spec := range projectRepoSpecs(q, c.project) {
			if ref, ok := contract.ParseRepoRemote(spec.Remote, spec.Forge, spec.Host); ok && ref.Host == c.ref.Host && strings.EqualFold(ref.Slug, c.ref.Slug) {
				connection = spec.Connection
			}
		}
		connection, _, keyed, err = gitlabConnectionOf(q, c.ref.Host, owner, connection)
		return err
	}); err != nil {
		return nil, "", false, err
	}
	return func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
		// No poll backoff: after a lasting refusal it would read as a passing fault, and the action would wait for it.
		ctx = context.WithValue(ctx, forgePollRepoKey{}, nil)
		// Not from the reply cache: a stop made seconds ago counts.
		if c.ref.Provider == "github" {
			args["owner"], args["repo"] = owner, repo
			return readGitHubKeyed(ctx, a, c.project, tool, args, 0)
		}
		args["project_id"] = url.PathEscape(c.ref.Slug)
		return readGitlab(ctx, a, c.project, c.ref.Host, owner, connection, tool, args, 0)
	}, connection, keyed, nil
}

// errForgeStopRefused: no key to ask with, or GitHub answered the query with a refusal.
var errForgeStopRefused = errors.New("the read is refused")

// forgeStopRefused: the forge or the connection answered no, and would do so again. Everything else, also a token that
// GitHub did not issue, is a passing fault. GitHub reports a rate limit also as a 403.
func forgeStopRefused(err error) bool {
	text := strings.ToLower(err.Error())
	if isDeferredDeliveryReadError(err) || isTransientForgeReadError(err) || errors.Is(err, errGitHubAppAuth) ||
		strings.Contains(text, "rate limit") || strings.Contains(text, "rate_limit") || strings.Contains(text, "abuse detection") {
		return false
	}
	return errors.Is(err, errForgeStopRefused) || isForgeAuthorityObservationReason(text)
}

// forgeStopsBlind keeps the repository's Problem in step with its last read: open with the forge's own text, or closed.
func forgeStopsBlind(ctx context.Context, a *App, connection string, c forgeChange, cause error) error {
	id := "problem:forge-stops:" + connection + ":" + strings.ToLower(c.ref.Slug)
	if cause == nil {
		open := false
		if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
			open, err = q.db().ProblemIsOpen(q.ctx(), id)
			return err
		}); err != nil || !open {
			return err
		}
	}
	step := "Give the connection's key the right to read pull request events."
	if errors.Is(cause, errConnUnavailable) {
		step = fmt.Sprintf("Grant connection %s to project %s.", connection, c.project)
	}
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if cause == nil {
			return problemClose(q, id)
		}
		return problemRaise(q, "direct", Problem{Cause: id, RefreshText: true, Data: struct {
			Connection string `json:"connection"`
			Repository string `json:"repository"`
		}{connection, c.ref.Slug}, Text: fmt.Sprintf("Fleet cannot see who stopped a change (set it to draft, took it out of the merge queue or switched off its auto-merge) in %s through connection %s. Until it can, Fleet may undo a person's stop. %s The forge answered: %s",
			c.ref.Slug, connection, step, truncateRunes(cause.Error(), 500))})
	})
}

func forgeStopEvents(ctx context.Context, c forgeChange, read gitLabDeliveryRead) ([]forgeStopEvent, error) {
	number := strconv.FormatInt(c.number, 10)
	// A complete timeline without events is different from a refused read.
	out := []forgeStopEvent{}
	if c.ref.Provider != "github" {
		raw, err := read(ctx, forgeStopTool, map[string]string{"mr_iid": number})
		if err != nil {
			return nil, err
		}
		var notes []struct {
			ID        int64     `json:"id"`
			Body      string    `json:"body"`
			System    bool      `json:"system"`
			CreatedAt time.Time `json:"created_at"`
			Author    struct {
				Username string `json:"username"`
			} `json:"author"`
		}
		if err := json.Unmarshal(raw, &notes); err != nil {
			return nil, err
		}
		for _, n := range notes {
			var kind forgeStopKind
			switch {
			case !n.System:
			case strings.HasPrefix(n.Body, "marked this merge request as **draft** from "): // a push of a "draft:" or "fixup!" commit
			case strings.HasPrefix(n.Body, "marked this merge request as **draft**"):
				kind = forgeDraft
			case strings.HasPrefix(n.Body, "marked this merge request as **ready**"):
				kind = forgeReady
			case strings.HasPrefix(n.Body, "enabled an automatic merge"):
				kind = forgeMergeOn
			case strings.HasPrefix(n.Body, "canceled the automatic merge"): // GitLab itself "aborted" it
				kind = forgeMergeOff
			}
			if kind != "" {
				out = append(out, forgeStopEvent{strconv.FormatInt(n.ID, 10), kind, n.Author.Username, n.CreatedAt})
			}
		}
	} else {
		raw, err := read(ctx, forgeStopTool, map[string]string{"number": number})
		if err != nil {
			return nil, err
		}
		var reply struct {
			Errors json.RawMessage `json:"errors"`
			Data   struct {
				Repository struct {
					PullRequest *struct {
						TimelineItems struct {
							Nodes []struct {
								Typename   string    `json:"__typename"`
								ID         string    `json:"id"`
								CreatedAt  time.Time `json:"createdAt"`
								Reason     string    `json:"reason"`
								ReasonCode string    `json:"reasonCode"`
								Actor      struct {
									Login string `json:"login"`
								} `json:"actor"`
							} `json:"nodes"`
						} `json:"timelineItems"`
					} `json:"pullRequest"`
				} `json:"repository"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &reply); err != nil {
			return nil, err
		}
		if len(reply.Errors) > 0 {
			var refusals []struct {
				Type, Message string
			}
			err := errors.New("GraphQL errors " + string(reply.Errors))
			if json.Unmarshal(reply.Errors, &refusals) == nil {
				for _, r := range refusals {
					if slices.Contains([]string{"FORBIDDEN", "INSUFFICIENT_SCOPES", "NOT_FOUND"}, r.Type) || strings.Contains(r.Message, "doesn't exist on type") {
						return nil, fmt.Errorf("%w: %w", errForgeStopRefused, err)
					}
				}
			}
			return nil, err
		}
		if reply.Data.Repository.PullRequest == nil {
			return nil, fmt.Errorf("github %s: no timeline of pull request %s", forgeStopTool, number)
		}
		for _, n := range reply.Data.Repository.PullRequest.TimelineItems.Nodes {
			var kind forgeStopKind
			switch n.Typename {
			case "ConvertToDraftEvent":
				kind = forgeDraft
			case "ReadyForReviewEvent":
				kind = forgeReady
			case "AddedToMergeQueueEvent", "AutoMergeEnabledEvent":
				kind = forgeMergeOn
			case "RemovedFromMergeQueueEvent": // the queue itself removes for failed_checks, merge_conflict, merged and others
				if n.Reason == "manual" && n.Actor.Login != "github-merge-queue" {
					kind = forgeDequeued
				}
			case "AutoMergeDisabledEvent": // GitHub itself also disables it: converted_to_draft, closed
				if n.ReasonCode == "manually_disabled" {
					kind = forgeMergeOff
				}
			}
			if kind != "" {
				out = append(out, forgeStopEvent{n.ID, kind, n.Actor.Login, n.CreatedAt})
			}
		}
	}
	slices.SortStableFunc(out, func(a, b forgeStopEvent) int {
		return cmp.Or(a.At.Compare(b.At), cmp.Compare(len(a.ID), len(b.ID)), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// humanStops returns the stops in effect that Fleet did not make, oldest first. history holds the change's effective
// Fleet receipts and the releases of its task. Fleet's App has an account of its own; elsewhere Fleet can share an account
// with a person, so there only a receipt shows that Fleet did it. What Fleet did ends no stop; another account that
// marks the change ready or requests its merge does.
func humanStops(c forgeChange, events []forgeStopEvent, history []db.ChangeStopHistoryRow) []forgeStopEvent {
	fleet := map[string]bool{}
	var released time.Time
	for _, h := range history {
		if h.Field == contract.ForgeDraftRebaseConverted && h.DraftEventID != "" {
			fleet[h.DraftEventID] = true
		}
		if h.Field == forgeStopReleased && h.At.After(released) {
			released = h.At
		}
		for kind, action := range forgeStopReceipts {
			if action != h.Field {
				continue
			}
			// The receipt is stored after the forge call: its event is the newest one of the kind before it.
			for _, e := range slices.Backward(events) {
				if e.Kind == kind && !e.At.After(h.At) {
					fleet[e.ID] = true
					break
				}
			}
		}
	}
	var stops []forgeStopEvent
	for _, e := range events {
		mine := fleet[e.ID]
		if projectpublisher.Required(c.ref) {
			mine = e.Actor == projectpublisher.Slug
		}
		if mine || !e.At.After(released) {
			continue
		}
		stops = slices.DeleteFunc(stops, func(s forgeStopEvent) bool {
			return s.Kind == e.Kind || e.Kind == forgeMergeOn || e.Kind == forgeReady && s.Kind == forgeDraft
		})
		if forgeStopText[e.Kind] != "" {
			stops = append(stops, e)
		}
	}
	return stops
}

// knownHumanStops answers from the events read for this transaction; read is false when nobody read them yet.
func knownHumanStops(q *Request, task string, c forgeChange) (stops []forgeStopEvent, read bool, err error) {
	events, read := q.forgeStops[c]
	if len(events) == 0 {
		return nil, read, nil
	}
	history, err := q.db().ChangeStopHistory(q.ctx(), db.ChangeStopHistoryParams{ProjectID: c.project,
		Target: "publishing:" + c.ref.Slug, TaskTarget: "task:" + task, Number: strconv.FormatInt(c.number, 10),
		Provider: c.ref.Provider, Host: c.ref.Host})
	if err != nil {
		return nil, read, err
	}
	return humanStops(c, events, history), read, nil
}

func humanStopReason(c forgeChange, stops []forgeStopEvent) string {
	mark := "#"
	if c.ref.Provider != "github" {
		mark = "!"
	}
	var parts []string
	for _, s := range stops {
		who := s.Actor
		if who == "" {
			who = "an account the forge does not name"
		}
		parts = append(parts, fmt.Sprintf("%s %s at %s", who, forgeStopText[s.Kind], s.At.UTC().Format("2006-01-02 15:04:05 UTC")))
	}
	return fmt.Sprintf("%s%s%d: %s. %s", c.ref.Slug, mark, c.number, strings.Join(parts, "; "), forgeStopRelease)
}

// holdStoppedOnForge holds the task with who stopped the change and how. A task that cannot be held keeps its state.
func holdStoppedOnForge(q *Request, t db.Task, c forgeChange, stops []forgeStopEvent) error {
	last := stops[len(stops)-1]
	if taskStopped(t) || !slices.Contains(taskRules["hold_from_forge"].from, string(t.State)) {
		return nil
	}
	name := firstString(last.Actor, "An unnamed account") + " on " + map[string]string{"github": "GitHub", "gitlab": "GitLab"}[c.ref.Provider]
	_, err := taskTransitionBy(q, t.ID, "hold_from_forge", humanStopReason(c, stops), c.ref.Provider+":"+last.Actor, name)
	return err
}

// forgeStopRelease says who ends a stop, and where.
const forgeStopRelease = "Release ends this stop: task_release, or Release on the task page in Fleet. The task's own run cannot release it"

// letsTaskGo: a person or an agent other than the task's own run (mayDecideTask) released or resumed the task, took it back from outside Fleet, or told Fleet to reopen its
// change, continue on its branch, mark it ready or merge it. That ends every earlier stop, whatever held the task, and also
// when the forge names Fleet's own account for what Fleet then does. The task's own run ends no stop, and a retry ends none
// either: whoever retries a failed run was not shown the stop.
func letsTaskGo(q *Request, task string, project *string, act string) error {
	if task == "" || !mayDecideTask(q, task) {
		return nil
	}
	return audit(q, "task:"+task, forgeStopReleased, nil, act, auditExtra{ProjectID: project})
}

// forgeStopNote parts Fleet's sentence about a stop from the text that somebody added to it (taskSetHoldReason).
const forgeStopNote = ". Note: "

func heldFromForge(t db.Task) bool {
	return strings.HasPrefix(deref(t.HeldBy), "github:") || strings.HasPrefix(deref(t.HeldBy), "gitlab:")
}

// checkHumanStop refuses an agent's or Fleet's own mark_ready and request_merge of a change that somebody else stopped,
// and holds its task. number 0 is the newest change the task published from branch.
func checkHumanStop(q *Request, project string, ref contract.RepoRef, number int64, branch, task string) error {
	if task == "" {
		return nil
	}
	if number == 0 {
		published, err := q.db().TaskReviewPublishedChanges(q.ctx(), task)
		if err != nil {
			return err
		}
		for _, p := range published {
			if strings.EqualFold(p.Repo, ref.Slug) && p.Branch == branch {
				number = p.Number
			}
		}
		if number == 0 {
			return nil
		}
	}
	t, err := taskLoad(q, task)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	c := forgeChange{project, ref, number}
	stops, read, err := knownHumanStops(q, task, c)
	if err != nil {
		return err
	}
	if !read {
		return &forgeStopsNeeded{c}
	}
	if len(stops) == 0 {
		return nil
	}
	if err := holdStoppedOnForge(q, t, c, stops); err != nil {
		return err
	}
	return &committedRefusal{reason: "Somebody else stopped this change on the forge. " + humanStopReason(c, stops) +
		". Fleet does not undo that and holds the task. Report the state of your work and end the turn; the work continues after that release"}
}
