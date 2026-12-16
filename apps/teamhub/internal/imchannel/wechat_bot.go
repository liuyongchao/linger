package imchannel

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentcredential"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/artifact"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/collaboration"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/document"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/roomagent"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
	node "github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
	"github.com/simplexai-labs/linger/contracts-go/teamhubagentapi"
	httpapi "github.com/simplexai-labs/linger/contracts-go/teamhubpublic"
)

// WeChatBot connects one operator-provisioned Direct Room to Channels. Pairing
// sessions and isolated Another Me channel Rooms use the separate IM service.
type WeChatBot struct {
	pool      *pgxpool.Pool
	queries   *store.Queries
	collab    *collaboration.Service
	documents *document.Service
	objects   artifact.ObjectStore
	client    *node.ClientWithResponses
}

// NewWeChatBot uses the internal Channels endpoint and never follows a redirect
// carrying the operator's key or an Agent's response.
func NewWeChatBot(pool *pgxpool.Pool, collab *collaboration.Service, docs *document.Service, objects artifact.ObjectStore, baseURL, token string) (*WeChatBot, error) {
	bot := &WeChatBot{pool: pool, queries: store.New(pool), collab: collab, documents: docs, objects: objects}
	if baseURL == "" || token == "" {
		return bot, nil
	}
	client, err := roomagent.NewAgentManagementClient(baseURL, token, &http.Client{
		Timeout:       nodePairingTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})
	if err != nil {
		return nil, err
	}
	bot.client = client
	return bot, nil
}

// Manage forwards only session-derived identity, without cookies. Channels
// matches the complete owner tuple to the server's provisioned account.
func (b *WeChatBot) Manage(ctx context.Context, tenantID, accountID, humanID string, request node.WeChatBotOwnerRequest) (httpapi.WeChatBotOwnerResponse, error) {
	var out httpapi.WeChatBotOwnerResponse
	if tenantID == "" || accountID == "" || humanID == "" {
		return out, ErrForbidden
	}
	if (request.Action == "connect") != (request.Key != nil) {
		return out, ErrInvalid
	}
	switch request.Action {
	case "authorizations", "authorize", "dismiss", "revoke":
		return b.manageAuthorizations(ctx, tenantID, accountID, humanID, request)
	}
	var body node.WeChatBotNodeRequest
	if err := body.FromWeChatBotNodeOwnerRequest(node.WeChatBotNodeOwnerRequest{
		Kind: "owner", TenantId: tenantID, AccountId: accountID, HumanId: humanID, Request: request,
	}); err != nil {
		return out, ErrInvalid
	}
	err := b.command(ctx, body, &out)
	if request.Action == "status" && (errors.Is(err, ErrUnavailable) || errors.Is(err, ErrForbidden)) {
		return httpapi.WeChatBotOwnerResponse{}, nil
	}
	return out, err
}

// Use authorizes a currently running Room Run and supplies its real input
// Messages. A Run selector or source key supplied by a Skill grants no access.
func (b *WeChatBot) Use(ctx context.Context, principal agentcredential.Principal, roomID, runID string, request node.WeChatBotAgentRequest) (teamhubagentapi.WeChatBotAgentResponse, error) {
	var out teamhubagentapi.WeChatBotAgentResponse
	if request.Action == "control" {
		return b.control(ctx, principal, roomID, runID, request)
	}
	if request.Control != nil {
		return out, ErrInvalid
	}
	if request.Action == "propose" {
		return b.propose(ctx, principal, roomID, runID, request)
	}
	if request.Proposal != nil {
		return out, ErrInvalid
	}
	var messageIDs []string
	var err error
	switch request.Action {
	case "scheduled_claim", "scheduled_archive", "scheduled_publish":
		if !validScheduledCommand(request) {
			return out, ErrInvalid
		}
		source, err := b.singleInput(ctx, principal, roomID, runID, true)
		if err != nil {
			return out, err
		}
		messageIDs = []string{source}
	default:
		messageIDs, err = b.queries.ListWeChatBotRunSources(ctx, store.ListWeChatBotRunSourcesParams{
			TenantID: principal.TenantID, AgentActorID: principal.AgentActorID, RuntimeAgentID: principal.AgentID,
			RoomID: roomID, RunID: runID, RequireRunning: true,
		})
		if err != nil {
			return out, err
		}
		if len(messageIDs) == 0 {
			return out, ErrForbidden
		}
	}
	if request.Action == "preview" {
		if len(messageIDs) != 1 {
			return out, ErrForbidden
		}
		if err := b.authorizePreview(ctx, roomID, runID, messageIDs[0], principal.AgentActorID); err != nil {
			return out, err
		}
	}
	var body node.WeChatBotNodeRequest
	if err := body.FromWeChatBotNodeAgentRequest(node.WeChatBotNodeAgentRequest{
		Kind: "agent", TenantId: principal.TenantID, AgentId: principal.AgentID, RoomId: roomID,
		RunId: runID, MessageIds: messageIDs, Request: request,
	}); err != nil {
		return out, ErrInvalid
	}
	err = b.command(ctx, body, &out)
	if err == nil && out.Status == "" {
		return out, ErrNodeServicesError
	}
	return out, err
}

func (b *WeChatBot) authorizePreview(ctx context.Context, roomID, runID, sourceID, agentActorID string) error {
	// The source query lists distinct owner Messages. A mixed Run could
	// also carry inputs without a Message or from another origin.
	inputs, err := b.queries.ListAgentLocalRunInputs(ctx, runID)
	if err != nil {
		return err
	}
	if len(inputs) != 1 || !inputs[0].SourceMessageID.Valid || inputs[0].SourceMessageID.String != sourceID {
		return ErrForbidden
	}
	message, err := b.queries.GetMessageInRoom(ctx, store.GetMessageInRoomParams{ID: sourceID, RoomID: roomID})
	if err != nil {
		return err
	}
	// Channel posts are text only. A literal @ in that text cannot grant
	// access, even before Channels persists the post's Message receipt.
	var segments []httpapi.ReferenceSegment
	if err := json.Unmarshal(message.Segments, &segments); err != nil {
		return err
	}
	for _, segment := range segments {
		if segment.Type == "reference" && segment.TargetType == httpapi.ReferenceSegmentTargetTypeAgent && segment.Target == agentActorID {
			return nil
		}
	}
	return ErrForbidden
}

func (b *WeChatBot) command(ctx context.Context, body node.WeChatBotNodeRequest, out any) error {
	if b.client == nil {
		return ErrUnavailable
	}
	resp, err := b.client.HandleWeChatBot(ctx, body)
	if err != nil {
		return ErrNodeServicesError
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return ErrUnavailable
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return ErrInvalid
	case http.StatusForbidden:
		return ErrForbidden
	case http.StatusConflict:
		return ErrConflict
	default:
		return ErrNodeServicesError
	}
	// Bound inline avatar batches and paginated history. UseNumber preserves
	// integer Native identifiers in opaque event fields.
	const limit = 4 << 20
	reader := &io.LimitedReader{R: resp.Body, N: limit + 1}
	decoder := json.NewDecoder(reader)
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil || !errors.Is(decoder.Decode(&struct{}{}), io.EOF) || reader.N == 0 {
		return ErrNodeServicesError
	}
	if reply, ok := out.(*httpapi.WeChatBotOwnerResponse); ok && reply.Avatars != nil {
		for _, data := range *reply.Avatars {
			if !strings.HasPrefix(data, "data:image/png;base64,") && !strings.HasPrefix(data, "data:image/jpeg;base64,") && !strings.HasPrefix(data, "data:image/webp;base64,") {
				return ErrNodeServicesError
			}
		}
	}
	return nil
}
