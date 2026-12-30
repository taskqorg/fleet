package db

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"
)

// The compatibility release keeps the stored Trigger shape while its queries
// explicitly select only canonical fields. Remove these adapters when the
// schema no longer includes the retired field and sqlc can embed Trigger again.

func (q *Queries) TriggerGet(ctx context.Context, id string) (Trigger, error) {
	row, err := q.TriggerGetFields(ctx, id)
	return triggerFromFields(row), err
}

func (q *Queries) TriggerDue(ctx context.Context) ([]Trigger, error) {
	rows, err := q.TriggerDueFields(ctx)
	if err != nil || rows == nil {
		return nil, err
	}
	result := make([]Trigger, len(rows))
	for i, row := range rows {
		result[i] = triggerFromFields(TriggerGetFieldsRow(row))
	}
	return result, nil
}

type TriggerListParams = TriggerListFieldsParams

type TriggerListRow struct {
	Trigger         Trigger
	LastState       string
	LastObservation string
	LastReason      string
	LastRunAt       pgtype.Timestamptz
}

func (q *Queries) TriggerList(ctx context.Context, arg TriggerListParams) ([]TriggerListRow, error) {
	rows, err := q.TriggerListFields(ctx, arg)
	if err != nil || rows == nil {
		return nil, err
	}
	result := make([]TriggerListRow, len(rows))
	for i, row := range rows {
		result[i] = TriggerListRow{
			Trigger: triggerFromFields(TriggerGetFieldsRow{
				ID:                  row.ID,
				SessionID:           row.SessionID,
				BotID:               row.BotID,
				ProjectID:           row.ProjectID,
				Revision:            row.Revision,
				Name:                row.Name,
				PresetID:            row.PresetID,
				Text:                row.Text,
				WhenKind:            row.WhenKind,
				EveryMs:             row.EveryMs,
				DailyTime:           row.DailyTime,
				DailyZone:           row.DailyZone,
				IfChanged:           row.IfChanged,
				Enabled:             row.Enabled,
				EffectiveSince:      row.EffectiveSince,
				ChangeCursor:        row.ChangeCursor,
				NextAt:              row.NextAt,
				LastSlot:            row.LastSlot,
				Fires:               row.Fires,
				LastFireAt:          row.LastFireAt,
				QuietChecks:         row.QuietChecks,
				QuietSince:          row.QuietSince,
				LastError:           row.LastError,
				LimitsSignaled:      row.LimitsSignaled,
				CreatedAt:           row.CreatedAt,
				ObservedScheduleDay: row.ObservedScheduleDay,
				ScheduledFires:      row.ScheduledFires,
				DeliveryWatch:       row.DeliveryWatch,
				Shadow:              row.Shadow,
				EnabledBy:           row.EnabledBy,
				Op:                  row.Op,
				OpInput:             row.OpInput,
			}),
			LastState:       row.LastState,
			LastObservation: row.LastObservation,
			LastReason:      row.LastReason,
			LastRunAt:       row.LastRunAt,
		}
	}
	return result, nil
}

type TriggerOverviewRow struct {
	Trigger      Trigger
	TargetName   string
	BotPaused    bool
	OverdueSeq   int64
	RunawaySeq   int64
	OverdueOwner string
	RunawayOwner string
}

func (q *Queries) TriggerOverview(ctx context.Context) ([]TriggerOverviewRow, error) {
	rows, err := q.TriggerOverviewFields(ctx)
	if err != nil || rows == nil {
		return nil, err
	}
	result := make([]TriggerOverviewRow, len(rows))
	for i, row := range rows {
		result[i] = TriggerOverviewRow{
			Trigger: triggerFromFields(TriggerGetFieldsRow{
				ID:                  row.ID,
				SessionID:           row.SessionID,
				BotID:               row.BotID,
				ProjectID:           row.ProjectID,
				Revision:            row.Revision,
				Name:                row.Name,
				PresetID:            row.PresetID,
				Text:                row.Text,
				WhenKind:            row.WhenKind,
				EveryMs:             row.EveryMs,
				DailyTime:           row.DailyTime,
				DailyZone:           row.DailyZone,
				IfChanged:           row.IfChanged,
				Enabled:             row.Enabled,
				EffectiveSince:      row.EffectiveSince,
				ChangeCursor:        row.ChangeCursor,
				NextAt:              row.NextAt,
				LastSlot:            row.LastSlot,
				Fires:               row.Fires,
				LastFireAt:          row.LastFireAt,
				QuietChecks:         row.QuietChecks,
				QuietSince:          row.QuietSince,
				LastError:           row.LastError,
				LimitsSignaled:      row.LimitsSignaled,
				CreatedAt:           row.CreatedAt,
				ObservedScheduleDay: row.ObservedScheduleDay,
				ScheduledFires:      row.ScheduledFires,
				DeliveryWatch:       row.DeliveryWatch,
				Shadow:              row.Shadow,
				EnabledBy:           row.EnabledBy,
				Op:                  row.Op,
				OpInput:             row.OpInput,
			}),
			TargetName:   row.TargetName,
			BotPaused:    row.BotPaused,
			OverdueSeq:   row.OverdueSeq,
			RunawaySeq:   row.RunawaySeq,
			OverdueOwner: row.OverdueOwner,
			RunawayOwner: row.RunawayOwner,
		}
	}
	return result, nil
}

type TaskStallObservationSchedulesParams = TaskStallObservationSchedulesFieldsParams

func (q *Queries) TaskStallObservationSchedules(ctx context.Context, arg TaskStallObservationSchedulesParams) ([]Trigger, error) {
	rows, err := q.TaskStallObservationSchedulesFields(ctx, arg)
	if err != nil || rows == nil {
		return nil, err
	}
	result := make([]Trigger, len(rows))
	for i, row := range rows {
		result[i] = triggerFromFields(TriggerGetFieldsRow(row))
	}
	return result, nil
}

type WaitingTaskStallObservationSchedulesParams = WaitingTaskStallObservationSchedulesFieldsParams

type WaitingTaskStallObservationSchedulesRow struct {
	Trigger       Trigger
	SessionTaskID string
}

func (q *Queries) WaitingTaskStallObservationSchedules(ctx context.Context, arg WaitingTaskStallObservationSchedulesParams) ([]WaitingTaskStallObservationSchedulesRow, error) {
	rows, err := q.WaitingTaskStallObservationSchedulesFields(ctx, arg)
	if err != nil || rows == nil {
		return nil, err
	}
	result := make([]WaitingTaskStallObservationSchedulesRow, len(rows))
	for i, row := range rows {
		result[i] = WaitingTaskStallObservationSchedulesRow{
			Trigger: triggerFromFields(TriggerGetFieldsRow{
				ID:                  row.ID,
				SessionID:           row.SessionID,
				BotID:               row.BotID,
				ProjectID:           row.ProjectID,
				Revision:            row.Revision,
				Name:                row.Name,
				PresetID:            row.PresetID,
				Text:                row.Text,
				WhenKind:            row.WhenKind,
				EveryMs:             row.EveryMs,
				DailyTime:           row.DailyTime,
				DailyZone:           row.DailyZone,
				IfChanged:           row.IfChanged,
				Enabled:             row.Enabled,
				EffectiveSince:      row.EffectiveSince,
				ChangeCursor:        row.ChangeCursor,
				NextAt:              row.NextAt,
				LastSlot:            row.LastSlot,
				Fires:               row.Fires,
				LastFireAt:          row.LastFireAt,
				QuietChecks:         row.QuietChecks,
				QuietSince:          row.QuietSince,
				LastError:           row.LastError,
				LimitsSignaled:      row.LimitsSignaled,
				CreatedAt:           row.CreatedAt,
				ObservedScheduleDay: row.ObservedScheduleDay,
				ScheduledFires:      row.ScheduledFires,
				DeliveryWatch:       row.DeliveryWatch,
				Shadow:              row.Shadow,
				EnabledBy:           row.EnabledBy,
				Op:                  row.Op,
				OpInput:             row.OpInput,
			}),
			SessionTaskID: row.SessionTaskID,
		}
	}
	return result, nil
}

func triggerFromFields(row TriggerGetFieldsRow) Trigger {
	return Trigger{
		ID:                  row.ID,
		SessionID:           row.SessionID,
		BotID:               row.BotID,
		ProjectID:           row.ProjectID,
		Revision:            row.Revision,
		Name:                row.Name,
		PresetID:            row.PresetID,
		Text:                row.Text,
		WhenKind:            row.WhenKind,
		EveryMs:             row.EveryMs,
		DailyTime:           row.DailyTime,
		DailyZone:           row.DailyZone,
		IfChanged:           row.IfChanged,
		Enabled:             row.Enabled,
		EffectiveSince:      row.EffectiveSince,
		ChangeCursor:        row.ChangeCursor,
		NextAt:              row.NextAt,
		LastSlot:            row.LastSlot,
		Fires:               row.Fires,
		LastFireAt:          row.LastFireAt,
		QuietChecks:         row.QuietChecks,
		QuietSince:          row.QuietSince,
		LastError:           row.LastError,
		LimitsSignaled:      row.LimitsSignaled,
		CreatedAt:           row.CreatedAt,
		ObservedScheduleDay: row.ObservedScheduleDay,
		ScheduledFires:      row.ScheduledFires,
		DeliveryWatch:       row.DeliveryWatch,
		Shadow:              row.Shadow,
		EnabledBy:           row.EnabledBy,
		Op:                  row.Op,
		OpInput:             row.OpInput,
	}
}
