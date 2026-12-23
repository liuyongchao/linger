package imchannel

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/messagecreation"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
	wire "github.com/simplexai-labs/linger/contracts-go/teamhubinternal"
)

// announceFailure tells the owner in the bound Direct Room that one reply did
// not reach WeChat. It works while the Bot is disconnected, which can itself be
// the cause, and writes at most one notice per incoming message.
func (b *WeChatBot) announceFailure(ctx context.Context, req wire.WeChatBotInternalRequest) (wire.WeChatBotInternalResponse, error) {
	var out wire.WeChatBotInternalResponse
	if req.Failure == nil || !req.Failure.Valid() || req.Text != "" || req.RunId != nil || req.Files != nil ||
		req.MessageId != nil || req.PublishedMessageId != nil || req.SharedRoomId != nil {
		return out, reject(ErrInvalid, "request_fields_invalid")
	}
	code := ""
	if req.FailureCode != nil {
		code = *req.FailureCode
	}
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	q := store.New(tx)
	if err = q.AcquireAdvisoryTransactionLock(ctx, "wechat-failure|"+req.RoomId); err != nil {
		return out, err
	}
	job, err := q.GetWeChatBotFailedJob(ctx, store.GetWeChatBotFailedJobParams{
		TenantID: req.TenantId, AccountID: req.AccountId, HumanID: req.HumanId, RoomID: req.RoomId,
		AgentID: req.AgentId, RuntimeAgentID: req.RuntimeAgentId, SourceKey: req.SourceKey,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return out, reject(ErrForbidden, "failed_job_not_found")
	}
	if err != nil {
		return out, err
	}
	// The response names a Message; an incoming message that never reached the
	// Room has none, so the delivery key stands in.
	out.MessageId = req.SourceKey
	if job.Announced {
		return out, nil
	}
	agent, err := q.GetActor(ctx, store.GetActorParams{ID: req.AgentId, TenantID: req.TenantId})
	if err != nil {
		return out, err
	}
	notice := messagecreation.WeChatDeliveryFailed(req.SourceKey, string(*req.Failure), code, strings.HasSuffix(job.ChatID.String, "@chatroom"))
	if _, err = messagecreation.CreateNotice(ctx, q, req.TenantId, req.RoomId, agent, notice); err != nil {
		return out, err
	}
	return out, tx.Commit(ctx)
}
