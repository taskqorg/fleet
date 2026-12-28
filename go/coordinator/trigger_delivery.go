package main

import (
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func deliveryWatchOf(t db.Trigger) *contract.TriggerDeliveryWatch {
	var watch *contract.TriggerDeliveryWatch
	if json.Unmarshal(t.DeliveryWatch, &watch) != nil {
		return nil
	}
	return watch
}

func validDeliveryWatch(watch *contract.TriggerDeliveryWatch) bool {
	if watch == nil || watch.ProjectId == "" || len(watch.Stages) == 0 {
		return false
	}
	u, err := url.Parse(watch.PullRequestUrl)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	for _, stage := range watch.Stages {
		if !stage.Valid() {
			return false
		}
	}
	return true
}

type deliveryTriggerScope struct {
	watch *contract.TriggerDeliveryWatch
	xid   uint64
	seq   int64
}

func triggerDeliveryScopes(q *Request, primary db.Trigger, sources []db.Trigger) ([]deliveryTriggerScope, error) {
	if !slices.Contains(primary.IfChanged, "delivery") {
		return nil, nil
	}
	if len(sources) == 0 {
		watch := deliveryWatchOf(primary)
		if watch == nil {
			return nil, nil
		}
		// The change feed is already after the sole trigger's cursor.
		return []deliveryTriggerScope{{watch: watch}}, nil
	}
	var scopes []deliveryTriggerScope
	for _, t := range sources {
		watch := deliveryWatchOf(t)
		if watch == nil || !slices.Contains(t.IfChanged, "delivery") {
			continue
		}
		scope := deliveryTriggerScope{watch: watch, seq: t.ChangeCursor}
		if t.ChangeCursor != 0 {
			xid, err := q.db().StreamChangeXid(q.ctx(), t.ChangeCursor)
			if errors.Is(err, pgx.ErrNoRows) {
				// This watch will encounter pruned-history recovery at the start of the shared pass.
				continue
			}
			if err != nil {
				return nil, err
			}
			scope.xid, err = strconv.ParseUint(xid, 10, 64)
			if err != nil {
				return nil, err
			}
		}
		scopes = append(scopes, scope)
	}
	return scopes, nil
}

func deliveryWatchMatches(c change, scopes []deliveryTriggerScope) (bool, error) {
	if c.DeliveryWatchStage == nil || c.ProjectID == nil {
		return false, nil
	}
	xid, err := strconv.ParseUint(c.Xid, 10, 64)
	if err != nil {
		return false, err
	}
	for _, scope := range scopes {
		w := scope.watch
		if (xid > scope.xid || xid == scope.xid && c.Seq > scope.seq) &&
			*c.ProjectID == w.ProjectId && c.Id == w.PullRequestUrl &&
			slices.Contains(w.Stages, contract.DeliveryStage(*c.DeliveryWatchStage)) {
			return true, nil
		}
	}
	return false, nil
}

func deliveryStageChanges(beforeRepos map[string]deliverySnapRepo, after deliveryState) []db.DeliveryStageChangeParams {
	var changes []db.DeliveryStageChangeParams
	for key, repo := range after.repos {
		if repo.problem != "" {
			continue
		}
		priorRepo := beforeRepos[key]
		priorStages := make(map[string]contract.DeliveryStage, len(priorRepo.Items))
		for _, item := range priorRepo.Items {
			priorStages[item.Url] = item.Stage
		}
		for _, item := range repo.items {
			if !item.Stage.Valid() || !strings.HasPrefix(item.Url, "https://") {
				continue
			}
			for _, project := range repo.projects {
				if priorStages[item.Url] == item.Stage && slices.Contains(priorRepo.Projects, project) {
					continue
				}
				p := project
				changes = append(changes, db.DeliveryStageChangeParams{
					ID: item.Url, ProjectID: &p, DeliveryWatchStage: ptr(string(item.Stage)),
				})
			}
		}
	}
	return changes
}

func writeDeliveryStageChanges(q *Request, changes []db.DeliveryStageChangeParams) error {
	for _, change := range changes {
		if err := q.db().DeliveryStageChange(q.ctx(), change); err != nil {
			return err
		}
	}
	return nil
}
