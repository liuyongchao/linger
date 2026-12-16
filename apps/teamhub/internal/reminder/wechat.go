package reminder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/ids"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/messagecreation"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

// WeChatSchedule describes the daily Routine an owner selected when confirming a grant.
type WeChatSchedule struct {
	ID       string
	Revision int64
	Cadence  Cadence
	Mode     string
}

// SetWeChatScheduleTx creates or updates the selected Routine with its grant in the same transaction.
// Removing the final recipient pauses only the revision covered by that grant.
func SetWeChatScheduleTx(ctx context.Context, tx pgx.Tx, grant store.LockWeChatBotGrantRow, plan WeChatSchedule) (store.RoomReminder, error) {
	var record store.RoomReminder
	q := store.New(tx)
	owner, err := HumanCaller(grant.AccountID).authorize(ctx, tx, q, grant.RoomID)
	if err != nil {
		return record, err
	}
	if owner.ActorID != grant.HumanID || owner.TenantID != grant.TenantID {
		return record, ErrForbidden
	}
	pause := plan.Mode == ""
	if pause {
		plan.ID, plan.Revision = grant.RoutineID.String, grant.RoutineRevision.Int64
	}
	if plan.ID != "" {
		record, err = q.LockRoomReminder(ctx, store.LockRoomReminderParams{ID: plan.ID, TenantID: grant.TenantID, RoomID: grant.RoomID})
		if pause && (errors.Is(err, pgx.ErrNoRows) || err == nil && record.Revision != plan.Revision) {
			return store.RoomReminder{}, nil
		}
		if err != nil {
			return record, notFound(err)
		}
		if record.Revision != plan.Revision || record.MentionActorID.String != grant.AgentID ||
			record.CadenceKind.String != "daily" || record.TrackingItemID.Valid || record.TemplateAgentActorID.Valid ||
			len(record.Trigger) > 0 || record.CreatedByActorID != grant.AgentID && record.CreatedByActorID != grant.HumanID {
			return record, ErrConflict
		}
		if pause {
			plan.Cadence = cadenceFromRecord(record)
		}
	} else if pause {
		return record, ErrConflict
	}
	if !pause {
		if err := lockMention(ctx, q, grant.RoomID, &grant.AgentID); err != nil {
			return record, err
		}
	}
	cadence := plan.Cadence
	next, err := upcomingRun(cadence, !pause)
	if err != nil {
		return record, err
	}
	action := "updated"
	if plan.ID == "" {
		if err := checkLimits(ctx, q, owner, nil, cadence.Kind, true); err != nil {
			return record, err
		}
		action = "created"
		name := "WeChat message"
		if plan.Mode == "digest" {
			name = "WeChat daily digest"
		}
		record, err = q.CreateRoomReminder(ctx, store.CreateRoomReminderParams{
			ID: ids.New("routine"), TenantID: owner.TenantID, RoomID: owner.RoomID, CreatedByActorID: owner.ActorID,
			Name: name, Instruction: "Delivery requires the owner's matching WeChat authorization. Only the server can queue approved recipients.",
			MentionActorID: optionalText(&grant.AgentID), CadenceKind: optionalText(&cadence.Kind),
			Timezone: cadence.Timezone, Hour: optionalInt4(cadence.Hour), Minute: optionalInt4(cadence.Minute),
			Enabled: true, NextRunAt: optionalTimestamptz(next),
		})
	} else {
		record, err = q.UpdateRoomReminder(ctx, store.UpdateRoomReminderParams{
			ID: record.ID, TenantID: record.TenantID, RoomID: record.RoomID, ExpectedRevision: plan.Revision,
			Name: record.Name, Instruction: record.Instruction, MentionActorID: record.MentionActorID, CadenceKind: record.CadenceKind,
			Timezone: cadence.Timezone, Hour: optionalInt4(cadence.Hour), Minute: optionalInt4(cadence.Minute),
			Enabled: !pause, NextRunAt: optionalTimestamptz(next),
		})
	}
	if err != nil {
		return record, notFound(err)
	}
	if err = scheduleTx(ctx, tx, record.ID, next); err != nil {
		return record, err
	}
	_, err = appendChanged(ctx, q, owner, record.ID, action, record.Revision)
	return record, err
}

// A scheduled digest gets its own hidden input only when Channels can process
// this group. No display name, user text or historical instruction enters it.
const weChatDigestInstruction = "Use the wechat-digest Skill for this authorized scheduled digest. Run prepare --scheduled, analyze just this source, render --scheduled and publish --scheduled. Never send other output."

// WakeWeChatDigestTx creates a trusted Routine input for one queued group.
// The caller binds the resulting Message to the dispatch before committing.
func WakeWeChatDigestTx(ctx context.Context, tx pgx.Tx, binding store.GetWeChatBotScheduledJobParams, routineID string) (string, error) {
	q := store.New(tx)
	owner, err := q.GetActor(ctx, store.GetActorParams{ID: binding.HumanID, TenantID: binding.TenantID})
	if err != nil {
		return "", err
	}
	agent, err := q.GetActor(ctx, store.GetActorParams{ID: binding.AgentID, TenantID: binding.TenantID})
	if err != nil {
		return "", err
	}
	content, err := fireContent(scheduleLabel("WeChat daily digest"), weChatDigestInstruction, &agent)
	if err != nil {
		return "", err
	}
	result, err := messagecreation.Create(ctx, q, messagecreation.Draft{
		TenantID: binding.TenantID, RoomID: binding.RoomID, Author: owner, Content: content, Kind: "agent_runtime",
		FiredRoutine: &messagecreation.FiredRoutine{ID: routineID, Instruction: weChatDigestInstruction},
	})
	if err != nil {
		return "", err
	}
	return result.Message.ID, nil
}

func weChatGrant(ctx context.Context, q *store.Queries, id string, due time.Time) (store.GetWeChatBotOccurrenceRow, error) {
	return q.GetWeChatBotOccurrence(ctx, store.GetWeChatBotOccurrenceParams{RoutineID: id, DueAt: requiredTimestamptz(due)})
}

func enqueueWeChatOccurrence(ctx context.Context, q *store.Queries, r store.RoomReminder, dueAt, now time.Time) (bool, error) {
	if r.CadenceKind.String != "daily" || !r.MentionActorID.Valid {
		return false, nil
	}
	g, err := weChatGrant(ctx, q, r.ID, dueAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !g.Admitted || !now.Before(dueAt.Add(time.Hour)) || dueAt.After(now) {
		return true, nil
	}
	plan, err := readWeChatPlan(g)
	if err != nil {
		return true, err
	}
	// A replacement grant may follow a manual delivery on the same day.
	// Check receipts even when the new permission is schedule-only.
	_, err = plan.dispatch(ctx, q, r, "makeup", dueAt, now, "")
	return true, err
}

func (plan weChatPlan) enqueue(ctx context.Context, q *store.Queries, routineID string, targets []weChatTarget, dueAt time.Time, source string) error {
	expires := dueAt.Add(time.Hour)
	slot := dueAt.UTC().Format(time.RFC3339Nano)
	identity := slot
	if source != "" {
		identity = "owner:" + source
	}
	for _, target := range targets {
		key, err := json.Marshal([3]string{routineID, identity, target.ID})
		if err != nil {
			return err
		}
		digest := sha256.Sum256(key)
		event, err := json.Marshal(map[string]string{"origin": "routine", "mode": plan.Mode, "grant_id": plan.grantID,
			"routine_id": routineID, "due_at": slot, "target_name": target.Name})
		if err != nil {
			return err
		}
		row := store.EnqueueWeChatBotOccurrenceParams{
			SourceKey: hex.EncodeToString(digest[:]), ChatID: target.ID, Event: event,
			State: "queued", ExpiresAt: requiredTimestamptz(expires),
		}
		if plan.Mode == "text" {
			row.State = "published"
			row.FinalText = optionalText(&plan.Text)
		}
		if err = q.EnqueueWeChatBotOccurrence(ctx, row); err != nil {
			return err
		}
	}
	return nil
}
