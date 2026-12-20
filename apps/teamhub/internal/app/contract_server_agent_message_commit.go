package app

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentsendmessage"
	artifactstore "github.com/simplexai-labs/linger/apps/teamhub/internal/artifact"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/document"
	teamhubagentapi "github.com/simplexai-labs/linger/contracts-go/teamhubagentapi"
)

// commitAgentMessage stages transport bytes without publishing business state;
// Send then commits the resources, one message, events and receipt together.
func (a *App) commitAgentMessage(c *gin.Context) {
	token, ok := strictAgentBearer(c)
	if !ok {
		a.writeAgentSendMessageError(c, agentauth.ErrCredentialInvalid)
		return
	}
	policy := agentsendmessage.UploadPolicy{LargeFiles: a.cfg.LargeMessageFiles}
	reader, err := agentFileToolMultipartReader(c, policy.MaxTotalBytes()+(8<<20))
	if err != nil {
		a.writeInvalidAgentSendMessage(c)
		return
	}
	// NextPart closes the previous part. Closing a rejected part explicitly
	// would drain the unchecked remainder of the file.
	part, err := reader.NextPart()
	if err != nil || part.FormName() != "metadata" || part.FileName() != "" {
		a.writeInvalidAgentSendMessage(c)
		return
	}
	metadata, err := io.ReadAll(io.LimitReader(part, agentSendMessageRequestMaxBytes+1))
	if err != nil || len(metadata) > agentSendMessageRequestMaxBytes {
		a.writeInvalidAgentSendMessage(c)
		return
	}
	var envelope struct {
		InvocationID    string                             `json:"invocation_id"`
		InboxID         string                             `json:"inbox_id"`
		SourceMessageID string                             `json:"source_message_id,omitempty"`
		Continues       bool                               `json:"continues,omitempty"`
		CardTitle       string                             `json:"card_title,omitempty"`
		CardKind        string                             `json:"card_kind,omitempty"`
		Segments        []agentsendmessage.PreparedSegment `json:"segments"`
		Uploads         []agentsendmessage.PreparedUpload  `json:"uploads"`
	}
	var requiredFields map[string]json.RawMessage
	// Malformed metadata leaves requiredFields nil and is rejected by the checks just below.
	_ = json.Unmarshal(metadata, &requiredFields)
	if key := agentExecutionClaim(requiredFields); key != "" {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "Agent commands cannot supply execution authority: "+key)
		return
	}
	if requiredFields["invocation_id"] == nil || requiredFields["inbox_id"] == nil || requiredFields["segments"] == nil || requiredFields["uploads"] == nil || decodeStrictJSONBytes(metadata, &envelope) != nil {
		a.writeInvalidAgentSendMessage(c)
		return
	}
	input := agentsendmessage.Input{
		UploadPolicy: policy, SourceInboxIDs: []string{}, InvocationID: envelope.InvocationID,
		InboxID: envelope.InboxID, SourceMessageID: envelope.SourceMessageID, Continues: envelope.Continues,
		CardTitle: envelope.CardTitle, CardKind: envelope.CardKind,
		Atomic: &agentsendmessage.AtomicInput{Segments: envelope.Segments, Uploads: envelope.Uploads},
	}
	if a.writeAgentMessageCommitError(c, agentsendmessage.ValidateAtomicInput(input)) {
		return
	}
	// Refuse unauthorized/unsupported contexts before accepting resource bytes.
	ctx := c.Request.Context()
	auth, err := a.agentAuth.Authorize(ctx, token, "send_message")
	if a.writeAgentSendMessageError(c, err) {
		return
	}
	remaining := input.LargeUploadBytes()
	if remaining > 0 && a.writeAgentSendMessageError(c, a.agentSendMessages.CheckUploadTarget(ctx, auth, input.InboxID)) {
		return
	}
	transferred := false
	defer func() {
		if !transferred {
			for _, u := range input.Atomic.Uploads {
				if u.ObjectKey != "" {
					_ = artifactstore.DeleteDetached(ctx, a.artifacts, u.ObjectKey)
				}
			}
		}
	}()
	for index, upload := range input.Atomic.Uploads {
		file, err := reader.NextPart()
		if err != nil || file.FormName() != "file" || file.FileName() != upload.UploadID {
			a.writeInvalidAgentSendMessage(c)
			return
		}
		source := io.LimitReader(file, upload.SizeBytes+1)
		var object artifactstore.Object
		if remaining > 0 {
			object, err = a.messageUploads.Put(ctx, a.artifacts, &progressReader{Reader: source, c: c}, remaining)
			remaining -= upload.SizeBytes
		} else {
			object, err = a.artifacts.Put(ctx, source)
		}
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) || isMaxBytesError(err) {
				a.writeInvalidAgentSendMessage(c)
				return
			}
			a.writeAgentMessageCommitError(c, err)
			return
		}
		input.Atomic.Uploads[index].ObjectKey = object.Key
		if object.Size != upload.SizeBytes || hex.EncodeToString(object.SHA256[:]) != upload.SHA256 {
			a.writeInvalidAgentSendMessage(c)
			return
		}
	}
	_, err = reader.NextPart()
	if !errors.Is(err, io.EOF) {
		a.writeInvalidAgentSendMessage(c)
		return
	}
	transferred = true
	result, err := a.agentSendMessages.Send(ctx, token, input)
	if a.writeAgentMessageCommitError(c, err) {
		return
	}
	a.recordAgentMessageCommitTiming(c, envelope.InvocationID, result)
	kind, id := "room", result.InboxID
	if prefix, remainder, found := strings.Cut(result.InboxID, ":"); found {
		kind, id = prefix, remainder
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, agentMessageReceipt(gin.H{"accepted": result.Accepted, "target": gin.H{"type": kind, "id": id}, "inbox_id": result.InboxID, "message_id": result.MessageID, "resources": result.Resources}, result.Replay, "The original message and resources are already persisted."))
}

type progressReader struct {
	io.Reader
	c    *gin.Context
	next time.Time
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 && err == nil && time.Now().After(r.next) {
		err = extendUploadReadDeadline(r.c)
		r.next = time.Now().Add(uploadReadTimeout / 10)
	}
	return n, err
}

func (a *App) writeAgentMessageCommitError(c *gin.Context, err error) bool {
	// Resource publication retains the existing file-domain errors even though
	// its transaction is now committed with the message.
	var limit *agentsendmessage.UploadLimitError
	switch {
	case errors.As(err, &limit):
		details := &teamhubagentapi.AgentApiErrorDetails{}
		if limit.Total {
			details.MaxTotalBytes = &limit.Limit
		} else {
			details.MaxFileBytes = &limit.Limit
		}
		a.writeAgentAPIErrorWithDetails(c, http.StatusRequestEntityTooLarge, teamhubagentapi.AgentApiErrorCodePayloadTooLarge, "Message upload exceeds the size limit", details)
		return true
	case errors.Is(err, artifactstore.ErrStorageCapacity):
		a.writeAgentAPIError(c, http.StatusInsufficientStorage, teamhubagentapi.AgentApiErrorCodeDependencyUnavailable, "Insufficient storage for message files")
		return true
	case errors.Is(err, document.ErrAgentTreePathConflict),
		errors.Is(err, document.ErrVersionConflict), errors.Is(err, document.ErrIdempotencyConflict),
		errors.Is(err, document.ErrInvalidInput), errors.Is(err, document.ErrNotFound), errors.Is(err, document.ErrConflict),
		errors.Is(err, document.ErrRecoveryBudgetExceeded), errors.Is(err, artifactstore.ErrTooLarge):
		return a.writeAgentCLIFileError(c, err)
	default:
		return a.writeAgentSendMessageError(c, err)
	}
}

// Send has returned successfully: never label a replay as a new DB commit.
func (a *App) recordAgentMessageCommitTiming(c *gin.Context, invocationID string, result agentsendmessage.Result) {
	code := "committed"
	if result.Replay {
		code = "replayed"
	}
	a.logger.InfoContext(c.Request.Context(), "room.message_committed",
		"invocation_id", invocationID, "inbox_id", result.InboxID,
		"message_id", result.MessageID, "observed_at_unix_ms", time.Now().UnixMilli(), "result", code)
}
