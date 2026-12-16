package imchannel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/reminder"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
	node "github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
	httpapi "github.com/simplexai-labs/linger/contracts-go/teamhubpublic"
)

// The Direct Room UI probes this read when a conversation opens. Unrelated
// Rooms and non-owners cannot discover the binding or trigger Native lookups.
func (b *WeChatBot) manageAuthorizations(ctx context.Context, tenantID, accountID, humanID string, req node.WeChatBotOwnerRequest) (httpapi.WeChatBotOwnerResponse, error) {
	var out httpapi.WeChatBotOwnerResponse
	if req.RoomId == nil || !validWeChatField(*req.RoomId, 128) || req.Enabled != nil || req.Ids != nil ||
		req.Policy != nil || req.Recent != nil || req.Refresh != nil || req.Revision != nil {
		return out, ErrInvalid
	}
	if req.Action != "authorize" && (req.Proposal != nil || req.RoutineId != nil || req.RoutineRevision != nil) ||
		(req.Action == "authorizations" || req.Action == "dismiss") && req.Targets != nil ||
		req.Action == "authorizations" && req.AuthorizationId != nil {
		return out, ErrInvalid
	}
	scope := store.GetWeChatBotOwnerBindingParams{TenantID: tenantID, AccountID: accountID, HumanID: humanID, RoomID: *req.RoomId}
	bot, err := b.queries.GetWeChatBotOwnerBinding(ctx, scope)
	if errors.Is(err, pgx.ErrNoRows) {
		if req.Action == "authorizations" {
			return out, nil
		}
		return out, ErrForbidden
	}
	if err != nil {
		return out, err
	}
	if req.Action != "authorizations" {
		if err := b.changeAuthorization(ctx, bot, req); err != nil {
			return out, err
		}
	}
	rows, err := b.queries.ListWeChatBotGrants(ctx, store.ListWeChatBotGrantsParams(scope))
	if err != nil {
		return out, err
	}
	grants := make([]httpapi.WeChatBotAuthorization, 0, len(rows))
	for _, row := range rows {
		item := httpapi.WeChatBotAuthorization{Id: row.ID, State: httpapi.WeChatBotAuthorizationState(row.State), SourceMessageId: &row.SourceMessageID}
		if err = json.Unmarshal(row.Proposal, &item.Proposal); err != nil {
			return out, err
		}
		if row.RoutineID.Valid {
			revision := strconv.FormatInt(row.RoutineRevision.Int64, 10)
			item.RoutineId = &row.RoutineID.String
			item.RoutineRevision = &revision
			if err = json.Unmarshal(row.Targets, &item.Targets); err != nil {
				return out, err
			}
			if err = json.Unmarshal(row.Outcomes, &item.Outcomes); err != nil {
				return out, err
			}
		}
		grants = append(grants, item)
	}
	return httpapi.WeChatBotOwnerResponse{Available: true, Enabled: &bot.Enabled, Authorizations: &grants}, nil
}

func (b *WeChatBot) changeAuthorization(ctx context.Context, bot store.GetWeChatBotOwnerBindingRow, req node.WeChatBotOwnerRequest) error {
	if req.AuthorizationId == nil || !validWeChatField(*req.AuthorizationId, 128) {
		return ErrInvalid
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	receipt := hex.EncodeToString(digest[:])
	var plan reminder.WeChatSchedule
	if req.Action == "authorize" {
		if !bot.Enabled {
			return ErrConflict
		}
		if plan, err = validatedSchedule(req); err != nil {
			return err
		}
		// Never hold a database transaction while waiting for the directory.
		// A completed confirmation is replayable even if Native is offline.
		consent, err := b.queries.GetWeChatBotConsent(ctx, store.GetWeChatBotConsentParams{
			ID: *req.AuthorizationId, TenantID: bot.TenantID, AccountID: bot.AccountID, HumanID: bot.HumanID, RoomID: bot.RoomID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if consent.State == "active" {
			if consent.ConfirmationHash.String == receipt {
				return nil
			}
			return ErrConflict
		}
		if err := b.verifyTargets(ctx, bot, *req.Targets); err != nil {
			return err
		}
	}

	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := store.New(tx)
	if err = q.AcquireAdvisoryTransactionLock(ctx, "wechat-consent|"+bot.RoomID); err != nil {
		return err
	}
	grant, err := q.LockWeChatBotGrant(ctx, store.LockWeChatBotGrantParams{
		ID: *req.AuthorizationId, TenantID: bot.TenantID, AccountID: bot.AccountID, HumanID: bot.HumanID,
		RoomID: bot.RoomID, AgentID: bot.AgentID, RuntimeAgentID: bot.RuntimeAgentID, NativeAccountID: bot.NativeAccountID,
		RequireEnabled: req.Action == "authorize",
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if req.Action == "authorize" {
		err = confirmWeChatGrant(ctx, tx, q, grant, req, plan, receipt)
	} else {
		err = withdrawWeChatGrant(ctx, tx, q, grant, req, receipt)
	}
	switch {
	case errors.Is(err, reminder.ErrNotFound), errors.Is(err, reminder.ErrConflict), errors.Is(err, reminder.ErrLimitReached):
		return ErrConflict
	case errors.Is(err, reminder.ErrForbidden):
		return ErrForbidden
	case errors.Is(err, reminder.ErrInvalid):
		return ErrInvalid
	case err != nil:
		return err
	}
	return tx.Commit(ctx)
}

var weChatPeerID = regexp.MustCompile("^[a-zA-Z0-9_.-]+(@chatroom|@openim)?$")

func validatedSchedule(req node.WeChatBotOwnerRequest) (reminder.WeChatSchedule, error) {
	var plan reminder.WeChatSchedule
	if req.Proposal == nil || req.Targets == nil || len(*req.Targets) == 0 || len(*req.Targets) > 32 ||
		(req.RoutineId == nil) != (req.RoutineRevision == nil) {
		return plan, ErrInvalid
	}
	cadence, err := validateWeChatProposal(req.Proposal, true)
	if err != nil {
		return plan, err
	}
	seen := make(map[string]bool)
	for _, peer := range *req.Targets {
		group := strings.HasSuffix(peer.Id, "@chatroom")
		if seen[peer.Id] || !weChatPeerID.MatchString(peer.Id) || len(peer.Id) > 256 || !validWeChatField(peer.Name, 256) ||
			peer.LastActiveAt != nil || peer.Remark != nil || peer.Nickname != nil ||
			(group && peer.Kind != "group") || (!group && (peer.Kind != "contact" || req.Proposal.Mode == "digest")) {
			return plan, ErrInvalid
		}
		seen[peer.Id] = true
	}
	if req.RoutineId != nil {
		revision, err := strconv.ParseInt(*req.RoutineRevision, 10, 64)
		if !validWeChatField(*req.RoutineId, 128) || err != nil || revision < 1 || strconv.FormatInt(revision, 10) != *req.RoutineRevision {
			return plan, ErrInvalid
		}
		plan.ID, plan.Revision = *req.RoutineId, revision
	}
	plan.Cadence, plan.Mode = cadence, string(req.Proposal.Mode)
	return plan, nil
}

func (b *WeChatBot) verifyTargets(ctx context.Context, bot store.GetWeChatBotOwnerBindingRow, selected []node.WeChatBotDirectoryItem) error {
	recent := true
	directory, err := b.Manage(ctx, bot.TenantID, bot.AccountID, bot.HumanID, node.WeChatBotOwnerRequest{Action: "directory", Recent: &recent})
	if err != nil {
		return err
	}
	if !directory.Available || directory.Items == nil {
		return ErrUnavailable
	}
	for _, peer := range selected {
		found := false
		for _, item := range *directory.Items {
			if item.Id != peer.Id {
				continue
			}
			if found || item.Name != peer.Name || string(item.Kind) != string(peer.Kind) {
				return ErrConflict
			}
			found = true
		}
		if !found {
			return ErrConflict
		}
	}
	return nil
}
