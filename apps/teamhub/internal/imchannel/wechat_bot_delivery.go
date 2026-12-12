package imchannel

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/collaboration"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/idempotency"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
	wire "github.com/simplexai-labs/linger/contracts-go/teamhubinternal"
	httpapi "github.com/simplexai-labs/linger/contracts-go/teamhubpublic"
)

// Dispatch admits only accepted events belonging to the provisioned owner,
// active Agent and live Direct Room, even for an authenticated internal caller.
func (b *WeChatBot) Dispatch(ctx context.Context, req wire.WeChatBotInternalRequest) (wire.WeChatBotInternalResponse, error) {
	var out wire.WeChatBotInternalResponse
	if req.SourceKey == "" || len(req.SourceKey) > 128 || (req.Action != "post" && req.Action != "resolve" && req.Action != "result") {
		return out, ErrInvalid
	}
	job, err := b.queries.GetWeChatBotJob(ctx, store.GetWeChatBotJobParams{
		TenantID: req.TenantId, AccountID: req.AccountId, HumanID: req.HumanId, RoomID: req.RoomId,
		AgentID: req.AgentId, RuntimeAgentID: req.RuntimeAgentId, SourceKey: req.SourceKey,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrForbidden
	}
	if err != nil {
		return out, err
	}
	if req.Action == "post" {
		if job.State != "queued" {
			return out, ErrConflict
		}
		out.MessageId, err = b.post(ctx, req, job.Busy)
		return out, err
	}
	if req.Action == "resolve" {
		if req.MessageId == nil || req.RunId != nil || req.Files != nil || req.Text != "" || req.PublishedMessageId != nil || req.SharedRoomId != nil {
			return out, ErrInvalid
		}
		if (job.State != "ready" && job.State != "claimed") || !job.MessageID.Valid || *req.MessageId != job.MessageID.String {
			return out, ErrForbidden
		}
		out.MessageId = job.MessageID.String
		out.Completion, err = b.completion(ctx, req, job)
		return out, err
	}
	return b.result(ctx, req, job)
}

func (b *WeChatBot) post(ctx context.Context, req wire.WeChatBotInternalRequest, busy bool) (string, error) {
	if strings.TrimSpace(req.Text) == "" || req.RunId != nil || req.Files != nil || req.MessageId != nil || req.PublishedMessageId != nil || req.SharedRoomId != nil {
		return "", ErrInvalid
	}
	key := "wx-channel-" + req.SourceKey
	if busy {
		// A lost response can leave the initial Run busy with this very
		// Message. Only CreateMessage's locked, hash-checked replay may pass.
		_, err := b.queries.GetCommandReplay(ctx, store.GetCommandReplayParams{
			Scope: idempotency.AccountScope(req.AccountId), Operation: "createMessage:" + req.RoomId, Key: key,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrConflict
		}
		if err != nil {
			return "", err
		}
	}
	var text httpapi.MessageSegment
	if err := text.FromTextSegment(httpapi.TextSegment{Type: "text", Content: req.Text}); err != nil {
		return "", ErrInvalid
	}
	request := httpapi.MessageCreateRequest{RawMessage: req.Text, Segments: []httpapi.MessageSegment{text}}
	content, err := collaboration.NormalizeMessageCreateRequest(request)
	if err != nil {
		return "", ErrInvalid
	}
	result, err := b.collab.CreateMessage(ctx, req.AccountId, req.RoomId, request, content, key)
	if errors.Is(err, idempotency.ErrConflict) {
		return "", ErrConflict
	}
	if err != nil {
		return "", err
	}
	id := extractCreatedMessageID(result.Body)
	if id == "" {
		return "", ErrConflict
	}
	return id, nil
}

func (b *WeChatBot) result(ctx context.Context, req wire.WeChatBotInternalRequest, job store.GetWeChatBotJobRow) (wire.WeChatBotInternalResponse, error) {
	var out wire.WeChatBotInternalResponse
	if req.MessageId == nil || req.PublishedMessageId == nil || req.RunId == nil || req.Files == nil {
		return out, ErrInvalid
	}
	shared := ""
	if req.SharedRoomId != nil {
		shared = *req.SharedRoomId
	}
	var files []wire.WeChatBotFile
	if (job.State != "published" && job.State != "delivering") || shared != job.SharedRoomID ||
		!job.MessageID.Valid || job.MessageID.String != *req.MessageId || !job.PublishedMessageID.Valid || job.PublishedMessageID.String != *req.PublishedMessageId ||
		!job.RunID.Valid || job.RunID.String != *req.RunId || !job.FinalText.Valid || job.FinalText.String != req.Text ||
		json.Unmarshal(job.Files, &files) != nil || files == nil || !slices.Equal(files, *req.Files) {
		return out, ErrForbidden
	}
	// Publication may finish after the Run closes. Its input and output
	// provenance remain mandatory, even across a delivery restart.
	sources, err := b.queries.ListWeChatBotRunSources(ctx, store.ListWeChatBotRunSourcesParams{
		TenantID: req.TenantId, AgentActorID: req.AgentId, RuntimeAgentID: req.RuntimeAgentId, RoomID: req.RoomId, RunID: *req.RunId,
	})
	if err != nil {
		return out, err
	}
	if !slices.Contains(sources, *req.MessageId) {
		return out, ErrForbidden
	}
	reply, err := b.queries.GetWeChatBotReply(ctx, store.GetWeChatBotReplyParams{
		TenantID: req.TenantId, RoomID: req.RoomId, AgentActorID: req.AgentId, MessageID: *req.PublishedMessageId,
		RunID: *req.RunId, SourceID: *req.MessageId,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// A Room reply without a quote is valid only with the same unique,
		// completed turn that established its receipt. Recheck after restart.
		completion, err := b.completion(ctx, req, job)
		if err != nil {
			return out, err
		}
		if completion == nil || completion.PublishedMessageId != *req.PublishedMessageId || completion.Text != req.Text || !slices.Equal(completion.Files, files) {
			return out, ErrForbidden
		}
	} else if err != nil {
		return out, err
	} else if int(reply.FileCount) != len(files) || !matchesBotText(reply, req.Text) {
		return out, ErrForbidden
	}
	downloads, err := b.download(ctx, req, files)
	if err != nil {
		return out, err
	}
	if shared != "" && shared != req.RoomId {
		target, err := b.queries.GetRoomByID(ctx, shared)
		if err != nil || target.TenantID != req.TenantId {
			return out, ErrForbidden
		}
		_, err = b.collab.ForwardMessage(ctx, req.AccountId, req.RoomId, *req.PublishedMessageId,
			httpapi.MessageForwardRequest{Target: httpapi.MessageForwardTarget{Kind: "room", Id: shared}}, "wx-channel-forward-"+req.SourceKey)
		if err != nil {
			return out, err
		}
	}
	return wire.WeChatBotInternalResponse{MessageId: *req.PublishedMessageId, Files: &downloads}, nil
}

func matchesBotText(reply store.GetWeChatBotReplyRow, expected string) bool {
	text, ok := botText(reply.Segments, reply.FileCount)
	return ok && text == expected
}

func botText(raw []byte, files int32) (string, bool) {
	// The CLI includes generated file labels in raw_message. Verify all
	// text segments and require an exact manifest for every file instead.
	var segments []struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	}
	if json.Unmarshal(raw, &segments) != nil || len(segments) == 0 {
		return "", false
	}
	var text strings.Builder
	var count int32
	for _, segment := range segments {
		switch segment.Type {
		case "text":
			text.WriteString(segment.Content)
		case "file", "document":
			count++
		default:
			return "", false
		}
	}
	return strings.TrimSpace(text.String()), count == files
}

func (b *WeChatBot) completion(ctx context.Context, req wire.WeChatBotInternalRequest, job store.GetWeChatBotJobRow) (*wire.WeChatBotCompletion, error) {
	turns, err := b.queries.ListWeChatBotCompletions(ctx, store.ListWeChatBotCompletionsParams{
		TenantID: req.TenantId, RoomID: req.RoomId, AgentActorID: req.AgentId, RuntimeAgentID: req.RuntimeAgentId, SourceID: job.MessageID.String,
	})
	if err != nil || len(turns) == 0 {
		return nil, err
	}
	turn := turns[0]
	if len(turns) != 1 || (job.RunID.Valid && job.RunID.String != turn.RunID) {
		return nil, ErrForbidden
	}
	if turn.Status == "queued" || turn.Status == "running" {
		return nil, nil
	}
	text, ok := botText(turn.Segments, turn.FileCount)
	if turn.Status != "succeeded" || turn.ReplyID == "" || !ok || (text == "" && turn.FileCount == 0) {
		return nil, ErrForbidden
	}
	attachments, err := b.queries.ListMessageAttachments(ctx, []string{turn.ReplyID})
	if err != nil {
		return nil, err
	}
	if len(attachments) != int(turn.FileCount) {
		return nil, ErrForbidden
	}
	files := make([]wire.WeChatBotFile, 0, len(attachments))
	for _, file := range attachments {
		if !file.Available || (file.SourceRoomID.Valid && file.SourceRoomID.String != req.RoomId) || strings.ContainsAny(file.Filename, "/\\\r\n") {
			return nil, ErrForbidden
		}
		files = append(files, wire.WeChatBotFile{Name: file.Filename, Sha256: file.Sha256, Delivery: "auto"})
	}
	return &wire.WeChatBotCompletion{RunId: turn.RunID, PublishedMessageId: turn.ReplyID, Text: text, Files: files}, nil
}

func (b *WeChatBot) download(ctx context.Context, req wire.WeChatBotInternalRequest, files []wire.WeChatBotFile) ([]wire.WeChatBotDownloadedFile, error) {
	attachments, err := b.queries.ListMessageAttachments(ctx, []string{*req.PublishedMessageId})
	if err != nil {
		return nil, err
	}
	if len(attachments) != len(files) {
		return nil, ErrForbidden
	}
	downloads := make([]wire.WeChatBotDownloadedFile, 0, len(files))
	remaining := int64(24 << 20)
	for i, file := range files {
		actual := attachments[i]
		if !actual.Available || file.Name != actual.Filename || file.Sha256 != actual.Sha256 ||
			actual.SizeBytes < 0 || actual.SizeBytes > remaining {
			return nil, ErrForbidden
		}
		version, err := b.documents.GetVersionContent(ctx, req.AccountId, actual.DocumentVersionID)
		if err != nil {
			return nil, err
		}
		reader, err := b.objects.Open(ctx, version.ObjectKey)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(reader, actual.SizeBytes+1))
		err = errors.Join(err, reader.Close())
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(data)
		if int64(len(data)) != actual.SizeBytes || hex.EncodeToString(digest[:]) != file.Sha256 {
			return nil, ErrForbidden
		}
		remaining -= actual.SizeBytes
		downloads = append(downloads, wire.WeChatBotDownloadedFile{
			Name: file.Name, Sha256: file.Sha256, MediaType: actual.MediaType, DataBase64: base64.StdEncoding.EncodeToString(data),
		})
	}
	return downloads, nil
}
