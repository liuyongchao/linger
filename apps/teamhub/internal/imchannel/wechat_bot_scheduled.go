package imchannel

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/reminder"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
	node "github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
	wire "github.com/simplexai-labs/linger/contracts-go/teamhubinternal"
)

func validDigestFile(name, hash, delivery string) bool {
	if len(hash) != 64 || delivery != "auto" || !strings.HasSuffix(strings.ToLower(name), ".png") || strings.ContainsAny(name, "/\\\r\n") {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

func validScheduledCommand(req node.WeChatBotAgentRequest) bool {
	if req.Group != nil {
		return false
	}
	switch req.Action {
	case "scheduled_claim":
		return req.SourceKey == nil && req.Files == nil && req.MessageId == nil && req.Text == nil && req.Day == nil && req.After == nil
	case "scheduled_archive":
		return req.SourceKey != nil && req.Day != nil && req.Files == nil && req.MessageId == nil && req.Text == nil
	case "scheduled_publish":
		if req.SourceKey == nil || req.Day != nil || req.After != nil || req.MessageId == nil || req.Text == nil || *req.Text != "" ||
			req.Files == nil || len(*req.Files) == 0 {
			return false
		}
		for _, file := range *req.Files {
			if !validDigestFile(file.Name, file.Sha256, string(file.Delivery)) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// Scheduled dispatches have no incoming text, quote or shared Room. Only
// the owner-approved job may choose the target. Channels handles Native I/O.
func (b *WeChatBot) dispatchScheduled(ctx context.Context, req wire.WeChatBotInternalRequest) (wire.WeChatBotInternalResponse, error) {
	var out wire.WeChatBotInternalResponse
	if req.Text != "" || req.SharedRoomId != nil {
		return out, reject(ErrInvalid, "request_fields_invalid")
	}
	binding := store.GetWeChatBotScheduledJobParams{
		SourceKey: req.SourceKey, TenantID: req.TenantId, AccountID: req.AccountId, HumanID: req.HumanId,
		RoomID: req.RoomId, AgentID: req.AgentId, RuntimeAgentID: req.RuntimeAgentId,
	}
	if req.Action == "scheduled_wake" {
		if req.Files != nil || req.MessageId != nil || req.PublishedMessageId != nil || req.RunId != nil {
			return out, reject(ErrInvalid, "request_fields_invalid")
		}
		id, err := b.wakeScheduled(ctx, binding)
		return wire.WeChatBotInternalResponse{MessageId: id}, err
	}
	if req.Files == nil || len(*req.Files) == 0 || req.MessageId == nil || req.RunId == nil || req.PublishedMessageId == nil {
		return out, reject(ErrInvalid, "request_fields_invalid")
	}
	job, err := b.queries.GetWeChatBotScheduledJob(ctx, binding)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, reject(ErrForbidden, "job_not_found")
	}
	if err != nil {
		return out, err
	}
	if (job.State != "published" && job.State != "delivering") || !job.MessageID.Valid || job.MessageID.String != *req.MessageId ||
		!job.PublishedMessageID.Valid || job.PublishedMessageID.String != *req.PublishedMessageId ||
		!job.RunID.Valid || job.RunID.String != *req.RunId || job.FinalText.String != "" {
		return out, reject(ErrForbidden, "job_binding_mismatch")
	}
	var files []wire.WeChatBotFile
	if json.Unmarshal(job.Files, &files) != nil || !slices.Equal(files, *req.Files) {
		return out, reject(ErrForbidden, "files_mismatch")
	}
	for _, file := range files {
		if !validDigestFile(file.Name, file.Sha256, string(file.Delivery)) {
			return out, reject(ErrForbidden, "attachment_not_png")
		}
	}
	// The Run may have finished. Still require one explicit quoted response to
	// this exact wake. Never fall back to an unrelated final presentation.
	source, err := b.queries.GetWeChatBotSingleInput(ctx, store.GetWeChatBotSingleInputParams{
		TenantID: req.TenantId, RoomID: req.RoomId, AgentID: req.AgentId, RuntimeAgentID: req.RuntimeAgentId,
		RunID: *req.RunId, Scheduled: true,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return out, reject(ErrForbidden, "wake_not_in_run")
	}
	if err != nil {
		return out, err
	}
	if source != *req.MessageId {
		return out, reject(ErrForbidden, "wake_not_in_run")
	}
	reply, err := b.queries.GetWeChatBotReply(ctx, store.GetWeChatBotReplyParams{
		TenantID: req.TenantId, RoomID: req.RoomId, AgentActorID: req.AgentId,
		MessageID: *req.PublishedMessageId, RunID: *req.RunId, SourceID: source,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return out, reject(ErrForbidden, "reply_not_quoting_wake")
	}
	if err != nil {
		return out, err
	}
	if int(reply.FileCount) != len(files) || !matchesBotText(reply, "") {
		return out, reject(ErrForbidden, "reply_content_mismatch")
	}
	downloads, err := b.download(ctx, req, []wire.WeChatBotReply{{PublishedMessageId: *req.PublishedMessageId, Files: files}})
	if err != nil {
		return out, err
	}
	return wire.WeChatBotInternalResponse{MessageId: *req.PublishedMessageId, Files: &downloads}, nil
}

func (b *WeChatBot) wakeScheduled(ctx context.Context, binding store.GetWeChatBotScheduledJobParams) (string, error) {
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	q := store.New(tx)
	// Serialize inspection and admission for the entire Direct Room. A retry
	// may arrive after commit but before a Run has consumed the first input.
	if err = q.AcquireAdvisoryTransactionLock(ctx, "wechat-consent|"+binding.RoomID); err != nil {
		return "", err
	}
	job, err := q.GetWeChatBotScheduledJob(ctx, binding)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", reject(ErrForbidden, "job_not_found")
	}
	if err != nil {
		return "", err
	}
	switch job.State {
	case "ready", "claimed":
		if job.Terminal {
			if err = q.FailUnpublishedWeChatBotWake(ctx, binding.SourceKey); err != nil {
				return "", err
			}
			return job.MessageID.String, tx.Commit(ctx)
		}
		return job.MessageID.String, nil
	case "published", "delivering", "delivered", "uncertain":
		return job.MessageID.String, nil
	case "queued":
		if job.Busy {
			return "", nil
		}
	default:
		return "", reject(ErrConflict, "job_state_not_wakeable")
	}
	id, err := reminder.WakeWeChatDigestTx(ctx, tx, binding, job.RoutineID.String)
	if err != nil {
		return "", err
	}
	count, err := q.SetWeChatBotWake(ctx, store.SetWeChatBotWakeParams{SourceKey: binding.SourceKey, MessageID: id})
	if err != nil {
		return "", err
	}
	if count != 1 {
		return "", reject(ErrConflict, "wake_not_recorded")
	}
	return id, tx.Commit(ctx)
}
