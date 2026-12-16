package reminder

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

type weChatTarget struct{ ID, Name string }

type weChatPlan struct {
	Mode, Text string
	Flexible   bool
	SkippedOn  string `json:"skipped_on"`
	grantID    string
	targets    []weChatTarget
}

func readWeChatPlan(g store.GetWeChatBotOccurrenceRow) (weChatPlan, error) {
	plan := weChatPlan{grantID: g.ID}
	if err := json.Unmarshal(g.Proposal, &plan); err != nil {
		return plan, err
	}
	if err := json.Unmarshal(g.Targets, &plan.targets); err != nil {
		return plan, err
	}
	if len(plan.targets) == 0 || (plan.Mode != "digest" && plan.Mode != "text") {
		return plan, ErrInvalid
	}
	return plan, nil
}

func runWeChatNow(ctx context.Context, q *store.Queries, r store.RoomReminder, authority Authority, caller Caller, now time.Time) (bool, error) {
	if r.CadenceKind.String != "daily" || !r.MentionActorID.Valid {
		return false, nil
	}
	g, err := weChatGrant(ctx, q, r.ID, now)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	plan, err := readWeChatPlan(g)
	if err != nil {
		return true, err
	}
	if !plan.Flexible {
		return false, nil
	}
	if caller.isAgent() || caller.accountID != g.AccountID || authority.ActorID != g.HumanID {
		return true, ErrNotFound
	}
	if !g.Admitted {
		return true, ErrConflict
	}
	result, err := plan.dispatch(ctx, q, r, "send", now, now, "")
	if err == nil && result.queued {
		_, err = appendFired(ctx, q, r)
	}
	return true, err
}

// Names only narrow a confirmed list. A duplicate display name never picks a recipient.
func (plan *weChatPlan) narrow(names []string) error {
	if len(names) == 0 {
		return nil
	}
	selected := make([]weChatTarget, 0, len(names))
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			return ErrInvalid
		}
		seen[name] = true
		before := len(selected)
		for _, target := range plan.targets {
			if target.Name == name {
				selected = append(selected, target)
			}
		}
		if len(selected) != before+1 {
			return ErrConflict
		}
	}
	plan.targets = selected
	return nil
}

// WeChatOutcome reports one target without returning internal WeChat identifiers.
type WeChatOutcome struct{ Name, State string }

type deliveryDay struct {
	state                         string
	delivered, uncertain, pending bool
}

func (day *deliveryDay) observe(job store.ListWeChatControlDayRow, now time.Time) {
	state := job.State
	switch state {
	case "delivered":
		day.delivered = true
	case "uncertain":
		day.uncertain = true
	case "failed":
		if job.Attempted {
			state = "uncertain"
			day.uncertain = true
		}
	default:
		if !now.Before(job.ExpiresAt.Time) {
			state = "expired"
			if job.Attempted || job.State == "delivering" {
				state = "uncertain"
				day.uncertain = true
			}
		} else {
			day.pending = true
		}
	}
	day.state = state
}

func (day deliveryDay) eligible(operation string) bool {
	if day.uncertain || day.pending {
		return false
	}
	switch operation {
	case "send":
		return day.state == ""
	case "makeup":
		return !day.delivered
	case "resend":
		return day.state != ""
	}
	return false
}

type weChatDispatch struct {
	outcomes []WeChatOutcome
	queued   bool
}

// The caller holds the Routine row through enqueue. Manual and scheduled
// attempts share a local calendar day, including 23- and 25-hour days.
func (plan weChatPlan) dispatch(ctx context.Context, q *store.Queries, r store.RoomReminder, op string, due, now time.Time, source string) (weChatDispatch, error) {
	var result weChatDispatch
	loc, err := time.LoadLocation(r.Timezone)
	if err != nil {
		return result, err
	}
	y, m, d := due.In(loc).Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, loc)
	// Scheduled events use an immutable one-hour expiry from their dispatch slot.
	rows, err := q.ListWeChatControlDay(ctx, store.ListWeChatControlDayParams{
		GrantID: plan.grantID, StartExpiry: requiredTimestamptz(start.Add(time.Hour)),
		EndExpiry: requiredTimestamptz(start.AddDate(0, 0, 1).Add(time.Hour)),
	})
	if err != nil {
		return result, err
	}
	history := make(map[string]deliveryDay)
	for _, job := range rows {
		day := history[job.TargetID]
		day.observe(job, now)
		history[job.TargetID] = day
	}
	var queue []weChatTarget
	for _, target := range plan.targets {
		day := history[target.ID]
		state := day.state
		if state == "" {
			state = "unsent"
		}
		if day.uncertain {
			state = "uncertain"
		}
		if op == "skip_today" || op == "today_at" {
			if day.delivered || day.uncertain || day.pending {
				return result, ErrConflict
			}
			if op == "skip_today" {
				state = "skipped"
			}
		}
		skipped := plan.SkippedOn == start.Format(time.DateOnly) && (op == "status" || op == "makeup")
		if skipped && !day.delivered && !day.pending && !day.uncertain {
			state = "skipped"
		} else if day.eligible(op) {
			queue = append(queue, target)
			state = "queued"
			if plan.Mode == "text" {
				state = "published"
			}
		} else if op == "resend" {
			return result, ErrConflict
		}
		result.outcomes = append(result.outcomes, WeChatOutcome{Name: target.Name, State: state})
	}
	result.queued = len(queue) > 0
	return result, plan.enqueue(ctx, q, r.ID, queue, due, source)
}
