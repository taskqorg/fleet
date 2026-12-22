package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

const telegramWatchLock = "problems:telegram-delivery"

const (
	telegramWatchRender = iota
	telegramWatchOutbox
	telegramWatchRoomDecisions
	telegramWatchRepairCards
	telegramWatchCheckDelivery
	telegramWatchPrivateDecisions
	telegramWatchLocalizeAnswered
	telegramWatchCloseDecisions
	telegramWatchQuestionsEnded
	telegramWatchClearLegacyNotices
	telegramWatchMilestones
	telegramWatchDailySummary
	telegramWatchOverlaps
	telegramWatchTxCommit
	telegramWatchStageCount
)

var telegramWatchStageNames = [telegramWatchStageCount]string{
	telegramWatchRender:             "render",
	telegramWatchOutbox:             "outbox",
	telegramWatchRoomDecisions:      "room_decisions",
	telegramWatchRepairCards:        "repair_cards",
	telegramWatchCheckDelivery:      "check_delivery",
	telegramWatchPrivateDecisions:   "private_decisions",
	telegramWatchLocalizeAnswered:   "localize_answered",
	telegramWatchCloseDecisions:     "close_decisions",
	telegramWatchQuestionsEnded:     "questions_ended",
	telegramWatchClearLegacyNotices: "clear_legacy_notices",
	telegramWatchMilestones:         "milestones",
	telegramWatchDailySummary:       "daily_summary",
	telegramWatchOverlaps:           "overlaps",
	telegramWatchTxCommit:           "tx_commit",
}

type telegramWatchTimingsKey struct{}

type telegramWatchTimings struct {
	stages             [telegramWatchStageCount]telegramWatchStage
	questionsEndedRows int
}

type telegramWatchStage struct {
	elapsed       time.Duration
	calls, errors int
}

func telegramWatchTimingsOf(q *Request) *telegramWatchTimings {
	timings, _ := q.baseCtx().Value(telegramWatchTimingsKey{}).(*telegramWatchTimings)
	return timings
}

func telegramWatchStageOf(q *Request, index int) *telegramWatchStage {
	timings := telegramWatchTimingsOf(q)
	if timings == nil {
		return nil
	}
	return &timings.stages[index]
}

func telegramWatchRecordCtx(ctx context.Context, index int, start time.Time, err error) {
	timings, _ := ctx.Value(telegramWatchTimingsKey{}).(*telegramWatchTimings)
	if timings == nil {
		return
	}
	timings.stages[index].record(start, err)
}

type telegramWatchStep struct {
	stage int
	run   func(*Request) error
}

// telegramWatchStages runs every step, whatever became of the earlier ones, and joins their errors by stage name.
func telegramWatchStages(ctx context.Context, steps []telegramWatchStep, run func(context.Context, telegramWatchStep) error) error {
	var errs []error
	for _, step := range steps {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		if err := run(ctx, step); err != nil {
			errs = append(errs, fmt.Errorf("telegram watch %s: %w", telegramWatchStageNames[step.stage], err))
		}
	}
	return errors.Join(errs...)
}

func telegramWatchStageRun(q *Request, index int, fn func() error) error {
	stage := telegramWatchStageOf(q, index)
	if stage == nil {
		return fn()
	}
	start := time.Now()
	err := fn()
	stage.record(start, err)
	return err
}

func (s *telegramWatchStage) record(start time.Time, err error) {
	s.elapsed += time.Since(start)
	s.calls++
	if err != nil {
		s.errors++
	}
}

func telegramWatchOutboxRead[P, T any](q *Request, read func(context.Context, P) (T, error), params P) (_ T, err error) {
	if stage := telegramWatchStageOf(q, telegramWatchOutbox); stage != nil {
		start := time.Now()
		defer func() {
			if errors.Is(err, pgx.ErrNoRows) {
				stage.record(start, nil)
			} else {
				stage.record(start, err)
			}
		}()
	}
	return read(q.ctx(), params)
}

func telegramWakePendingOutbox(q *Request) (err error) {
	if stage := telegramWatchStageOf(q, telegramWatchOutbox); stage != nil {
		start := time.Now()
		defer func() { stage.record(start, err) }()
	}
	return kitNotify(q, "telegram-send")
}

func (s *telegramWatchTimings) setAttrs(span *obs.Span) {
	for index, name := range telegramWatchStageNames {
		stage := s.stages[index]
		prefix := "fleet.telegram_watch." + name
		span.Set(prefix+"_calls", strconv.Itoa(stage.calls))
		span.Set(prefix+"_errors", strconv.Itoa(stage.errors))
		if stage.calls > 0 {
			span.Set(prefix+"_us", strconv.FormatInt(stage.elapsed.Microseconds(), 10))
		} else {
			span.Set("missing.telegram_watch_"+name+"_us", "not_reached")
		}
	}
	if ended := s.stages[telegramWatchQuestionsEnded]; ended.calls > ended.errors {
		span.Set("fleet.telegram_watch.questions_ended_rows", strconv.Itoa(s.questionsEndedRows))
	}
}

// Only the watch stage writes hold this lock with watch timings. Follow-up
// writes started by afterCommit hooks can inherit the context.
func telegramWatchAdmission(ctx context.Context, locks []string) *obs.Span {
	if len(locks) == 1 && locks[0] == telegramWatchLock && ctx.Value(telegramWatchTimingsKey{}) != nil {
		_, span := obs.Start(ctx, "telegram.watch.tx-admission", obs.KindCheck)
		return span
	}
	return nil
}
