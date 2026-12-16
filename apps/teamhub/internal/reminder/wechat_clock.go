package reminder

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

// The caller holds the consent and Routine locks. Changing next_run_at fences
// the old River job, which must still match that time to fire.
func changeWeChatClock(ctx context.Context, tx pgx.Tx, q *store.Queries, r store.RoomReminder, grantID, operation, clock string, now time.Time) (store.RoomReminder, error) {
	cadence, next, err := planWeChatClock(cadenceFromRecord(r), operation, clock, now)
	if err != nil {
		return store.RoomReminder{}, err
	}
	updated, err := q.UpdateRoomReminder(ctx, store.UpdateRoomReminderParams{
		ID: r.ID, TenantID: r.TenantID, RoomID: r.RoomID, ExpectedRevision: r.Revision,
		Name: r.Name, Instruction: r.Instruction, MentionActorID: r.MentionActorID, CadenceKind: r.CadenceKind,
		Timezone: r.Timezone, Hour: optionalInt4(cadence.Hour), Minute: optionalInt4(cadence.Minute),
		Enabled: r.Enabled, NextRunAt: requiredTimestamptz(next),
	})
	if err != nil {
		return store.RoomReminder{}, notFound(err)
	}
	var skippedOn string
	if operation == "skip_today" {
		// Preserve the exception for status and makeup even after today's
		// usual clock has passed. A later clock instruction supersedes it.
		zone, err := time.LoadLocation(cadence.Timezone)
		if err != nil {
			return store.RoomReminder{}, err
		}
		skippedOn = now.In(zone).Format(time.DateOnly)
	}
	owner, err := q.UpdateWeChatGrantClock(ctx, store.UpdateWeChatGrantClockParams{
		GrantID: grantID, RoutineID: r.ID, ExpectedRevision: r.Revision,
		Revision: updated.Revision, Clock: ScheduleFromCadence(cadence).Time, SkippedOn: skippedOn,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return store.RoomReminder{}, ErrConflict
	}
	if err != nil {
		return store.RoomReminder{}, err
	}
	if err = scheduleTx(ctx, tx, r.ID, &next); err != nil {
		return store.RoomReminder{}, err
	}
	authority := Authority{TenantID: r.TenantID, RoomID: r.RoomID, ActorID: owner}
	_, err = appendChanged(ctx, q, authority, r.ID, "updated", updated.Revision)
	return updated, err
}

// Only daily_at rewrites the recurring cadence. Today's exception lives in
// next_run_at so a restart cannot lose it or create an independent timer.
func planWeChatClock(daily Cadence, operation, clock string, now time.Time) (Cadence, time.Time, error) {
	if daily.Kind != "daily" {
		return Cadence{}, time.Time{}, ErrInvalid
	}
	slot := daily
	switch operation {
	case "skip_today":
		if clock != "" {
			return Cadence{}, time.Time{}, ErrInvalid
		}
	case "today_at", "daily_at":
		var err error
		slot, err = ParseSchedule(Schedule{Kind: "daily", Time: clock, Timezone: daily.Timezone})
		if err != nil {
			return Cadence{}, time.Time{}, err
		}
	default:
		return Cadence{}, time.Time{}, ErrInvalid
	}
	next, err := nextRunAt(slot, now)
	if err != nil || operation == "daily_at" {
		return slot, next, err
	}
	loc, err := time.LoadLocation(daily.Timezone)
	if err != nil {
		return Cadence{}, time.Time{}, ErrInvalid
	}
	today := now.In(loc)
	if operation == "skip_today" {
		next, err = afterWeChatDay(daily, today, next)
	} else if !sameWeChatDay(today, next) || next.In(loc).Format("15:04") != clock {
		// Do not silently turn a past time or a DST gap into another slot.
		return Cadence{}, time.Time{}, ErrInvalid
	}
	return daily, next, err
}

func nextReminderOccurrence(ctx context.Context, q *store.Queries, r store.RoomReminder, dueAt, now time.Time) (time.Time, error) {
	cadence := cadenceFromRecord(r)
	next, err := nextOccurrenceAt(cadence, dueAt, now)
	if err != nil || cadence.Kind != "daily" || !r.MentionActorID.Valid {
		return next, err
	}
	loc, err := time.LoadLocation(strings.TrimSpace(cadence.Timezone))
	if err != nil {
		return time.Time{}, err
	}
	due := dueAt.In(loc)
	if !sameWeChatDay(due, next) || (due.Hour() == *cadence.Hour && due.Minute() == *cadence.Minute) {
		return next, nil
	}
	// An early one-day replacement consumes the regular slot later that day.
	flexible, err := q.HasFlexibleWeChatClock(ctx, store.HasFlexibleWeChatClockParams{RoutineID: r.ID, Revision: r.Revision})
	if err != nil || !flexible {
		return next, err
	}
	return afterWeChatDay(cadence, due, next)
}

func sameWeChatDay(local, instant time.Time) bool {
	other := instant.In(local.Location())
	return local.Year() == other.Year() && local.YearDay() == other.YearDay()
}

func afterWeChatDay(daily Cadence, day, next time.Time) (time.Time, error) {
	// A midnight DST gap can place a second candidate on the skipped date.
	for sameWeChatDay(day, next) {
		var err error
		next, err = nextRunAt(daily, next)
		if err != nil {
			return time.Time{}, err
		}
	}
	return next, nil
}
