package roomagent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
)

// Errors returned by CCDT commands.
var (
	ErrLocalComputerCcdtUnsupported = errors.New("Local Computer cannot run CCDT")
	ErrLocalComputerCcdtFailed      = errors.New("Local Computer CCDT command failed")
	ErrLocalComputerCcdtTimeout     = errors.New("Local Computer did not answer the CCDT command")
)

// CcdtConnection is the CC Desk Tunnel service a Computer signs in to.
type CcdtConnection struct {
	ServerURL, Fingerprint, Token string
	Revision                      int64
}

// LocalCcdtCommand targets the bundled ccdt on one owner's Computer.
type LocalCcdtCommand struct {
	TenantID, OwnerActorID, ComputerID string
	Action                             string
	Connection                         *CcdtConnection
}

// CcdtManagement signs owners' Computers in to and out of CC Desk Tunnel.
type CcdtManagement interface {
	LocalComputerCcdt(ctx context.Context, command LocalCcdtCommand) (nodeservicesinternal.CcdtCommandStatus, error)
}

// LocalComputerCcdt forwards one CCDT step to the owner's Computer.
func (g *HTTPGateway) LocalComputerCcdt(ctx context.Context, command LocalCcdtCommand) (nodeservicesinternal.CcdtCommandStatus, error) {
	empty := nodeservicesinternal.CcdtCommandStatus{}
	if !opaqueIDPattern.MatchString(command.TenantID) || !opaqueIDPattern.MatchString(command.OwnerActorID) || !opaqueIDPattern.MatchString(command.ComputerID) {
		return empty, ErrLocalComputerNotFound
	}
	request := nodeservicesinternal.CcdtCommandRequest{Action: nodeservicesinternal.CcdtAction(command.Action)}
	if command.Connection != nil {
		request.Connection = &struct {
			Fingerprint string `json:"fingerprint"`
			Revision    int    `json:"revision"`
			ServerUrl   string `json:"server_url"`
			Token       string `json:"token"`
		}{Fingerprint: command.Connection.Fingerprint, Revision: int(command.Connection.Revision), ServerUrl: command.Connection.ServerURL, Token: command.Connection.Token}
	}
	response, err := g.browserClient.ActOnLocalComputerCcdtWithResponse(ctx, command.TenantID, command.OwnerActorID, command.ComputerID, request)
	if err != nil {
		return empty, fmt.Errorf("ccdt %s: %w", command.Action, err)
	}
	code := response.StatusCode()
	if code == http.StatusOK && response.JSON200 != nil {
		return *response.JSON200, nil
	}
	body := firstError(response.JSON400, response.JSON409, response.JSON502, response.JSON503)
	switch code {
	case http.StatusNotFound:
		return empty, ErrLocalComputerNotFound
	case http.StatusConflict:
		return empty, ErrLocalComputerCcdtUnsupported
	case http.StatusServiceUnavailable:
		if body != nil && strings.EqualFold(body.Error.Code, "LOCAL_COMPUTER_OFFLINE") {
			return empty, ErrLocalComputerOffline
		}
		return empty, ErrLocalComputerCcdtTimeout
	}
	if body != nil && body.Error.Code != "" {
		return empty, fmt.Errorf("%w: %s", ErrLocalComputerCcdtFailed, body.Error.Code)
	}
	return empty, fmt.Errorf("AgentManagement returned status %d for ccdt %s", code, command.Action)
}
