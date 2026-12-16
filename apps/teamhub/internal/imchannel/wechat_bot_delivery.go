package imchannel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image/png"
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
	if req.SourceKey == "" || len(req.SourceKey) > 128 {
		return out, ErrInvalid
	}
	if req.Multiple != nil && req.Action != "resolve" {
		return out, ErrInvalid
	}
	switch req.Action {
	case "scheduled_wake", "scheduled_result":
		return b.dispatchScheduled(ctx, req)
	case "post", "resolve", "result":
	default:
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
		runID, replies, err := b.completedReplies(ctx, req, job)
		if err != nil || len(replies) == 0 {
			return out, err
		}
		first := replies[0]
		out.Completion = &wire.WeChatBotCompletion{
			RunId: runID, PublishedMessageId: first.PublishedMessageId, Text: first.Text, Files: first.Files,
		}
		if len(replies) > 1 {
			if req.Multiple == nil || !*req.Multiple {
				return wire.WeChatBotInternalResponse{}, ErrForbidden
			}
			more := replies[1:]
			out.Completion.AdditionalReplies = &more
		}
		return out, nil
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
	if (job.State != "published" && job.State != "delivering") || shared != job.SharedRoomID ||
		!job.MessageID.Valid || job.MessageID.String != *req.MessageId || !job.PublishedMessageID.Valid || job.PublishedMessageID.String != *req.PublishedMessageId ||
		!job.RunID.Valid || job.RunID.String != *req.RunId || !job.FinalText.Valid || job.FinalText.String != req.Text {
		return out, ErrForbidden
	}
	replies := savedBotReplies(job)
	if len(replies) == 0 || !slices.Equal(replies[0].Files, *req.Files) {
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
	if err := b.verifyBotReplies(ctx, req, job, replies); err != nil {
		return out, err
	}
	downloads, err := b.download(ctx, req, replies)
	if err != nil {
		return out, err
	}
	if shared != "" && shared != req.RoomId {
		target, err := b.queries.GetRoomByID(ctx, shared)
		if err != nil || target.TenantID != req.TenantId {
			return out, ErrForbidden
		}
		for _, reply := range replies {
			// ForwardMessage scopes this retry key to each source Message and destination.
			_, err = b.collab.ForwardMessage(ctx, req.AccountId, req.RoomId, reply.PublishedMessageId,
				httpapi.MessageForwardRequest{Target: httpapi.MessageForwardTarget{Kind: "room", Id: shared}}, "wx-channel-forward-"+req.SourceKey)
			if err != nil {
				return out, err
			}
		}
	}
	return wire.WeChatBotInternalResponse{MessageId: *req.PublishedMessageId, Files: &downloads}, nil
}

func savedBotReplies(job store.GetWeChatBotJobRow) []wire.WeChatBotReply {
	first := wire.WeChatBotReply{PublishedMessageId: job.PublishedMessageID.String, Text: job.FinalText.String}
	if bytes.HasPrefix(bytes.TrimSpace(job.Files), []byte("[")) {
		if json.Unmarshal(job.Files, &first.Files) != nil {
			return nil
		}
		return []wire.WeChatBotReply{first}
	}
	var manifest struct {
		Files             []wire.WeChatBotFile  `json:"files"`
		AdditionalReplies []wire.WeChatBotReply `json:"additional_replies"`
	}
	if json.Unmarshal(job.Files, &manifest) != nil || manifest.Files == nil || len(manifest.AdditionalReplies) == 0 {
		return nil
	}
	first.Files = manifest.Files
	return append([]wire.WeChatBotReply{first}, manifest.AdditionalReplies...)
}

func (b *WeChatBot) verifyBotReplies(ctx context.Context, req wire.WeChatBotInternalRequest, job store.GetWeChatBotJobRow, replies []wire.WeChatBotReply) error {
	// A Skill can publish one explicitly quoted Message before the Run ends.
	if len(replies) == 1 {
		reply, err := b.queries.GetWeChatBotReply(ctx, store.GetWeChatBotReplyParams{
			TenantID: req.TenantId, RoomID: req.RoomId, AgentActorID: req.AgentId, MessageID: *req.PublishedMessageId,
			RunID: *req.RunId, SourceID: *req.MessageId,
		})
		if err == nil {
			if int(reply.FileCount) != len(replies[0].Files) || !matchesBotText(reply, req.Text) {
				return ErrForbidden
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	_, actual, err := b.completedReplies(ctx, req, job)
	if err != nil {
		return err
	}
	if !slices.EqualFunc(replies, actual, func(saved, current wire.WeChatBotReply) bool {
		return saved.PublishedMessageId == current.PublishedMessageId && saved.Text == current.Text &&
			saved.Files != nil && slices.Equal(saved.Files, current.Files)
	}) {
		return ErrForbidden
	}
	return nil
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

func (b *WeChatBot) completedReplies(ctx context.Context, req wire.WeChatBotInternalRequest, job store.GetWeChatBotJobRow) (string, []wire.WeChatBotReply, error) {
	outputs, err := b.queries.ListWeChatBotCompletions(ctx, store.ListWeChatBotCompletionsParams{
		TenantID: req.TenantId, RoomID: req.RoomId, AgentActorID: req.AgentId, RuntimeAgentID: req.RuntimeAgentId, SourceID: job.MessageID.String,
	})
	if err != nil || len(outputs) == 0 {
		return "", nil, err
	}
	first := outputs[0]
	if (job.RunID.Valid && job.RunID.String != first.RunID) || outputs[len(outputs)-1].RunID != first.RunID {
		return "", nil, ErrForbidden
	}
	if first.Status == "queued" || first.Status == "running" {
		return "", nil, nil
	}
	replies := make([]wire.WeChatBotReply, len(outputs))
	ids := make([]string, len(outputs))
	seen := make(map[string]bool, len(outputs))
	for i, output := range outputs {
		text, ok := botText(output.Segments, output.FileCount)
		if output.Status != "succeeded" || output.ReplyID == "" || seen[output.ReplyID] || !ok || (text == "" && output.FileCount == 0) {
			return "", nil, ErrForbidden
		}
		ids[i] = output.ReplyID
		seen[output.ReplyID] = true
		replies[i] = wire.WeChatBotReply{PublishedMessageId: output.ReplyID, Text: text, Files: []wire.WeChatBotFile{}}
	}
	attachments, err := b.queries.ListMessageAttachments(ctx, ids)
	if err != nil {
		return "", nil, err
	}
	for i, output := range outputs {
		for range output.FileCount {
			if len(attachments) == 0 || attachments[0].MessageID != output.ReplyID {
				return "", nil, ErrForbidden
			}
			file := attachments[0]
			attachments = attachments[1:]
			if !file.Available || (file.SourceRoomID.Valid && file.SourceRoomID.String != req.RoomId) || strings.ContainsAny(file.Filename, "/\\\r\n") {
				return "", nil, ErrForbidden
			}
			replies[i].Files = append(replies[i].Files, wire.WeChatBotFile{Name: file.Filename, Sha256: file.Sha256, Delivery: "auto"})
		}
	}
	if len(attachments) != 0 {
		return "", nil, ErrForbidden
	}
	return first.RunID, replies, nil
}

func (b *WeChatBot) download(ctx context.Context, req wire.WeChatBotInternalRequest, replies []wire.WeChatBotReply) ([]wire.WeChatBotDownloadedFile, error) {
	ids := make([]string, len(replies))
	for i, reply := range replies {
		ids[i] = reply.PublishedMessageId
	}
	attachments, err := b.queries.ListMessageAttachments(ctx, ids)
	if err != nil {
		return nil, err
	}
	downloads := make([]wire.WeChatBotDownloadedFile, 0, len(attachments))
	remaining := int64(24 << 20)
	for _, reply := range replies {
		for _, file := range reply.Files {
			if len(attachments) == 0 || attachments[0].MessageID != reply.PublishedMessageId {
				return nil, ErrForbidden
			}
			actual := attachments[0]
			attachments = attachments[1:]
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
			if req.Action == "scheduled_result" {
				if actual.MediaType != "image/png" || (actual.SourceRoomID.Valid && actual.SourceRoomID.String != req.RoomId) {
					return nil, ErrForbidden
				}
				if _, err := png.DecodeConfig(bytes.NewReader(data)); err != nil {
					return nil, ErrForbidden
				}
			}
			remaining -= actual.SizeBytes
			downloads = append(downloads, wire.WeChatBotDownloadedFile{
				Name: file.Name, Sha256: file.Sha256, MediaType: actual.MediaType, DataBase64: base64.StdEncoding.EncodeToString(data),
			})
		}
	}
	if len(attachments) != 0 {
		return nil, ErrForbidden
	}
	return downloads, nil
}
