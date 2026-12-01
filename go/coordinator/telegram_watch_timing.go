package main

import (
	"context"
	"errors"
	"strconv"
	"time"

	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

const telegramWatchLock = "problems:telegram-delivery"

const (
	telegramWatchRender = iota
	telegramWatchOutbox
)

type telegramWatchTimingsKey struct{}
type telegramWatchTimings [2]telegramWatchStage

type telegramWatchStage struct {
	elapsed       time.Duration
	calls, errors int
}

func telegramWatchStageOf(q *Request, index int) *telegramWatchStage {
	timings, _ := q.baseCtx().Value(telegramWatchTimingsKey{}).(*telegramWatchTimings)
	if timings == nil {
		return nil
	}
	return &timings[index]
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
	for index, name := range [...]string{"render", "outbox"} {
		stage := s[index]
		prefix := "fleet.telegram_watch." + name
		span.Set(prefix+"_calls", strconv.Itoa(stage.calls))
		span.Set(prefix+"_errors", strconv.Itoa(stage.errors))
		if stage.calls > 0 {
			span.Set(prefix+"_us", strconv.FormatInt(stage.elapsed.Microseconds(), 10))
		} else {
			span.Set("missing.telegram_watch_"+name+"_us", "not_reached")
		}
	}
}

// Only the main watch write holds this lock with watch timings. Follow-up
// writes started by afterCommit hooks can inherit the context.
func telegramWatchAdmission(ctx context.Context, locks []string) *obs.Span {
	if len(locks) == 1 && locks[0] == telegramWatchLock && ctx.Value(telegramWatchTimingsKey{}) != nil {
		_, span := obs.Start(ctx, "telegram.watch.tx-admission", obs.KindCheck)
		return span
	}
	return nil
}
