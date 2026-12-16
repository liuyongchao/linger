package imchannel

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentcredential"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/idempotency"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/reminder"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
	node "github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
	api "github.com/simplexai-labs/linger/contracts-go/teamhubagentapi"
)

func parseWeChatControl(req node.WeChatBotAgentRequest) (reminder.WeChatCommand, error) {
	var command reminder.WeChatCommand
	c := req.Control
	if c == nil || req.Proposal != nil || req.Group != nil || req.Text != nil || req.Files != nil || req.Day != nil || req.SourceKey != nil || req.After != nil || req.MessageId != nil ||
		(c.Mode != "digest" && c.Mode != "text") || (c.RoutineId != nil && !validWeChatField(*c.RoutineId, 128)) {
		return command, ErrInvalid
	}
	command.Operation = string(c.Operation)
	switch c.Operation {
	case "today_at", "daily_at":
		if c.Time == nil || c.Names != nil {
			return command, ErrInvalid
		}
		command.Clock = *c.Time
	case "skip_today":
		if c.Time != nil || c.Names != nil {
			return command, ErrInvalid
		}
	case "status", "send", "makeup", "resend":
		if c.Time != nil || (c.Operation == "resend" && c.Names == nil) {
			return command, ErrInvalid
		}
		if c.Names != nil {
			if len(*c.Names) < 1 || len(*c.Names) > 32 {
				return command, ErrInvalid
			}
			for _, name := range *c.Names {
				if !validWeChatField(name, 256) {
					return command, ErrInvalid
				}
			}
			command.Names = *c.Names
		}
	default:
		return command, ErrInvalid
	}
	return command, nil
}

// The server supplies both the grant scope and the single owner Message.
// One Message can authorize at most one distinct mutation, even across Runs.
func (b *WeChatBot) control(ctx context.Context, p agentcredential.Principal, roomID, runID string, req node.WeChatBotAgentRequest) (api.WeChatBotAgentResponse, error) {
	var out api.WeChatBotAgentResponse
	cmd, err := parseWeChatControl(req)
	if err != nil {
		return out, err
	}
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	q := store.New(tx)
	if err = q.AcquireAdvisoryTransactionLock(ctx, "wechat-consent|"+roomID); err != nil {
		return out, err
	}
	if err = agentcredential.RevalidateInTx(ctx, tx, p); err != nil {
		if errors.Is(err, agentcredential.ErrInvalid) {
			return out, ErrForbidden
		}
		return out, err
	}
	cmd.Source, err = weChatInput(ctx, q, p, roomID, runID, false)
	if err != nil {
		return out, err
	}
	scope := store.FindWeChatControlGrantsParams{TenantID: p.TenantID, RoomID: roomID, AgentID: p.AgentActorID, RuntimeAgentID: p.AgentID, Mode: string(req.Control.Mode)}
	if req.Control.RoutineId != nil {
		scope.RoutineID = *req.Control.RoutineId
	}
	raw, err := json.Marshal(req.Control)
	if err != nil {
		return out, err
	}
	hash := sha256.Sum256(raw)
	key := idempotency.Key{}
	if cmd.Operation != "status" {
		key = idempotency.AgentKey(p.AgentActorID, "wechatDeliveryControl", cmd.Source)
		if err = idempotency.Lock(ctx, tx, key); err != nil {
			return out, err
		}
		record, replayed, lookupErr := idempotency.Lookup(ctx, tx, key, hash[:])
		if errors.Is(lookupErr, idempotency.ErrConflict) {
			return out, ErrConflict
		}
		if lookupErr != nil {
			return out, lookupErr
		}
		if replayed {
			// Re-read the current scope so revocation also applies to retries.
			scope.RoutineID = record.ResourceID
			cmd.Operation = "status"
			key = idempotency.Key{}
		}
	}
	report, err := reminder.ControlWeChatTx(ctx, tx, scope, cmd)
	switch {
	case errors.Is(err, reminder.ErrInvalid):
		return out, ErrInvalid
	case errors.Is(err, reminder.ErrNotFound), errors.Is(err, reminder.ErrForbidden):
		return out, ErrForbidden
	case errors.Is(err, reminder.ErrConflict):
		return out, ErrConflict
	case err != nil:
		return out, err
	}
	if err = idempotency.Save(ctx, tx, key, hash[:], idempotency.Record{ResourceID: report.RoutineID, Status: 200, Body: []byte("{}")}); err != nil {
		return out, err
	}
	if _, err = weChatInput(ctx, q, p, roomID, runID, false); err != nil {
		return out, err
	}
	if err = tx.Commit(ctx); err != nil {
		return out, err
	}
	result := api.WeChatBotControlResult{
		Operation: string(req.Control.Operation), RoutineId: report.RoutineID, Flexible: report.Flexible,
		Time: report.Schedule.Time, Timezone: report.Schedule.Timezone,
	}
	if !report.NextRunAt.IsZero() {
		next := report.NextRunAt.UTC().Format(time.RFC3339)
		result.NextRunAt = &next
	}
	for _, o := range report.Outcomes {
		result.Outcomes = append(result.Outcomes, api.WeChatBotControlOutcome{Name: o.Name, State: o.State})
	}
	return api.WeChatBotAgentResponse{Status: "controlled", Control: &result}, nil
}
