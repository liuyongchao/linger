package reminder

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

// WeChatCommand is a request from one verified owner message. It cannot carry
// a recipient address, new content, or permission to expand a grant.
type WeChatCommand struct {
	Source, Operation, Clock string
	Names                    []string
}

// WeChatReport distinguishes the daily cadence from today's effective next fire.
type WeChatReport struct {
	RoutineID string
	Flexible  bool
	Schedule  Schedule
	NextRunAt time.Time
	Outcomes  []WeChatOutcome
}

// ControlWeChatTx takes the same owner and Routine locks as grant confirmation.
// The caller holds the consent lock and authenticates the source in this transaction.
func ControlWeChatTx(ctx context.Context, tx pgx.Tx, scope store.FindWeChatControlGrantsParams, command WeChatCommand) (WeChatReport, error) {
	var report WeChatReport
	q := store.New(tx)
	matches, err := q.FindWeChatControlGrants(ctx, scope)
	if err != nil {
		return report, err
	}
	if len(matches) != 1 {
		return report, ErrConflict
	}
	match := matches[0]
	owner, err := HumanCaller(match.AccountID).authorize(ctx, tx, q, scope.RoomID)
	if err != nil {
		return report, err
	}
	if owner.ActorID != match.HumanID || owner.TenantID != scope.TenantID {
		return report, ErrNotFound
	}
	r, err := q.LockRoomReminder(ctx, store.LockRoomReminderParams{ID: match.RoutineID, TenantID: owner.TenantID, RoomID: owner.RoomID})
	if err != nil {
		return report, notFound(err)
	}
	now := time.Now().UTC()
	g, err := weChatGrant(ctx, q, r.ID, now)
	if errors.Is(err, pgx.ErrNoRows) {
		return report, ErrConflict
	}
	if err != nil {
		return report, err
	}
	if !g.Admitted || g.ID != match.ID || g.HumanID != owner.ActorID || command.Source == "" {
		return report, ErrConflict
	}
	plan, err := readWeChatPlan(g)
	if err != nil {
		return report, err
	}
	op := command.Operation
	if !plan.Flexible && op != "status" {
		return report, ErrConflict
	}
	if err = plan.narrow(command.Names); err != nil {
		return report, err
	}
	result, err := plan.dispatch(ctx, q, r, op, now, now, command.Source)
	if err != nil {
		return report, err
	}
	switch op {
	case "skip_today", "today_at", "daily_at":
		r, err = changeWeChatClock(ctx, tx, q, r, g.ID, op, command.Clock, now)
	case "send", "makeup", "resend":
		if result.queued {
			_, err = appendFired(ctx, q, r)
		}
	case "status":
	default:
		return report, ErrInvalid
	}
	if err != nil {
		return report, err
	}
	return WeChatReport{RoutineID: r.ID, Flexible: plan.Flexible, Schedule: ScheduleFromCadence(cadenceFromRecord(r)), NextRunAt: r.NextRunAt.Time, Outcomes: result.outcomes}, nil
}
