package app

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentcredential"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/imchannel"
	node "github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
	"github.com/simplexai-labs/linger/contracts-go/teamhubagentapi"
	"github.com/simplexai-labs/linger/contracts-go/teamhubinternal"
)

func (a *App) manageWeChatBot(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var request node.WeChatBotOwnerRequest
	if decodeJSON(c, &request) != nil {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "Invalid WeChat Bot request")
		return
	}
	session := currentPrincipal(c).Session
	result, err := a.weChatBot.Manage(c.Request.Context(), session.HumanTenantID, session.AccountID, session.HumanActorID, request)
	if !a.writeIMChannelError(c, "manage WeChat Bot", err) {
		c.JSON(http.StatusOK, result)
	}
}

func (a *App) useWeChatBot(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	token, ok := a.agentCommandBearer(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	principal, err := a.agentCredentials.Authenticate(ctx, token)
	if errors.Is(err, agentcredential.ErrForbidden) {
		a.writeAgentAPIError(c, http.StatusForbidden, teamhubagentapi.AgentApiErrorCodeForbidden, "Agent identity does not match credential")
		return
	}
	if err != nil {
		a.writeAgentAPIError(c, http.StatusUnauthorized, teamhubagentapi.AgentApiErrorCodeAgentCredentialInvalid, "Agent credential is invalid or expired")
		return
	}
	params := contractParams[teamhubagentapi.UseWeChatBotParams](c)
	var request node.WeChatBotAgentRequest
	if params.XTeamHubContextKind != "room" || params.XTeamHubContextId == "" || params.XTeamHubRunId == "" || decodeJSON(c, &request) != nil {
		a.writeAgentAPIError(c, http.StatusBadRequest, teamhubagentapi.AgentApiErrorCodeInvalidRequest, "A Room, Run and valid WeChat Bot request are required")
		return
	}
	result, err := a.weChatBot.Use(ctx, principal, params.XTeamHubContextId, params.XTeamHubRunId, request)
	switch {
	case err == nil:
		c.JSON(http.StatusOK, result)
	case errors.Is(err, imchannel.ErrInvalid):
		a.writeAgentAPIError(c, http.StatusBadRequest, teamhubagentapi.AgentApiErrorCodeInvalidRequest, "Invalid WeChat Bot command")
	case errors.Is(err, imchannel.ErrForbidden):
		a.writeAgentAPIError(c, http.StatusForbidden, teamhubagentapi.AgentApiErrorCodeForbidden, "This Run cannot access the requested source")
	case errors.Is(err, imchannel.ErrConflict):
		a.writeAgentAPIError(c, http.StatusConflict, teamhubagentapi.AgentApiErrorCodeIdempotencyConflict, "WeChat Bot receipt conflicts with the current state")
	default:
		a.writeAgentAPIError(c, http.StatusServiceUnavailable, teamhubagentapi.AgentApiErrorCodeDependencyUnavailable, "WeChat Bot is unavailable")
	}
}

func (a *App) dispatchInternalWeChatBot(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var request teamhubinternal.WeChatBotInternalRequest
	if decodeJSON(c, &request) != nil {
		a.writeError(c, http.StatusBadRequest, "invalid_request", "Invalid WeChat Bot dispatch")
		return
	}
	result, err := a.weChatBot.Dispatch(c.Request.Context(), request)
	switch {
	case err == nil:
		c.JSON(http.StatusOK, result)
	case errors.Is(err, imchannel.ErrInvalid):
		a.writeError(c, http.StatusBadRequest, "invalid_request", "Invalid WeChat Bot dispatch")
	case errors.Is(err, imchannel.ErrForbidden):
		a.writeError(c, http.StatusForbidden, "forbidden", "WeChat Bot dispatch is outside the authorized scope")
	case errors.Is(err, imchannel.ErrConflict):
		a.writeError(c, http.StatusConflict, "conflict", "WeChat Bot dispatch conflicts with current state")
	default:
		a.writeError(c, http.StatusServiceUnavailable, "service_unavailable", "WeChat Bot dispatch is unavailable")
	}
}
