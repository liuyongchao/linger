package imchannel

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/reminder"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
	node "github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
)

// Confirmation, replacement of the old scope, and scheduling are atomic. A
// stale Routine revision or failed enqueue leaves the previous grant intact.
func confirmWeChatGrant(ctx context.Context, tx pgx.Tx, q *store.Queries, grant store.LockWeChatBotGrantRow, req node.WeChatBotOwnerRequest, plan reminder.WeChatSchedule, receipt string) error {
	if grant.State == "active" && grant.ConfirmationHash.String == receipt {
		return nil
	}
	if grant.State != "pending" || grant.Expired {
		return ErrConflict
	}
	var suggestion node.WeChatBotProposal
	if err := json.Unmarshal(grant.Proposal, &suggestion); err != nil {
		return err
	}
	if suggestion.Mode != req.Proposal.Mode {
		return ErrConflict
	}
	proposal, err := json.Marshal(req.Proposal)
	if err != nil {
		return err
	}
	targets, err := json.Marshal(req.Targets)
	if err != nil {
		return err
	}
	routine, err := reminder.SetWeChatScheduleTx(ctx, tx, grant, plan)
	if err != nil {
		return err
	}
	if plan.ID != "" {
		previous, err := q.ReplaceWeChatBotGrant(ctx, pgtype.Text{String: routine.ID, Valid: true})
		if err == nil {
			err = q.CancelWeChatBotQueued(ctx, store.CancelWeChatBotQueuedParams{GrantID: previous, Remaining: []byte("[]")})
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	return q.ConfirmWeChatBotGrant(ctx, store.ConfirmWeChatBotGrantParams{
		ID: grant.ID, RoutineID: routine.ID, RoutineRevision: routine.Revision, Proposal: proposal,
		Targets: targets, ConfirmationHash: receipt,
	})
}

// Withdrawal must work with Channels offline. Use the approved identities,
// never the current directory, and stop only the exact last approved Routine.
func withdrawWeChatGrant(ctx context.Context, tx pgx.Tx, q *store.Queries, grant store.LockWeChatBotGrantRow, req node.WeChatBotOwnerRequest, receipt string) error {
	if grant.WithdrawalHash.String == receipt {
		return nil
	}
	update := store.WithdrawWeChatBotGrantParams{ID: grant.ID, Targets: []byte("[]"), WithdrawalHash: receipt}
	if req.Action == "dismiss" {
		if grant.State != "pending" {
			return ErrConflict
		}
		update.State = "dismissed"
		return q.WithdrawWeChatBotGrant(ctx, update)
	}
	if req.Action != "revoke" || grant.State != "active" {
		return ErrConflict
	}
	update.State = "revoked"
	if req.Targets != nil {
		var stored []node.WeChatBotDirectoryItem
		if err := json.Unmarshal(grant.Targets, &stored); err != nil {
			return err
		}
		remove := *req.Targets
		if len(remove) == 0 || len(remove) > len(stored) {
			return ErrInvalid
		}
		keep := make([]node.WeChatBotDirectoryItem, 0, len(stored))
		for _, peer := range stored {
			matched := false
			for _, recipient := range remove {
				if peer == recipient {
					matched = true
					break
				}
			}
			if !matched {
				keep = append(keep, peer)
			}
		}
		if len(keep)+len(remove) != len(stored) {
			return ErrConflict
		}
		if len(keep) > 0 {
			update.State = "active"
			targets, err := json.Marshal(keep)
			if err != nil {
				return err
			}
			update.Targets = targets
		}
	}
	if update.State == "revoked" {
		if _, err := reminder.SetWeChatScheduleTx(ctx, tx, grant, reminder.WeChatSchedule{}); err != nil {
			return err
		}
	}
	if err := q.WithdrawWeChatBotGrant(ctx, update); err != nil {
		return err
	}
	return q.CancelWeChatBotQueued(ctx, store.CancelWeChatBotQueuedParams{GrantID: grant.ID, Remaining: update.Targets})
}
