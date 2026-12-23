package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/ccdtlink"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/transport"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

// handleCcdtCommand signs this Computer's bundled ccdt in to the CC Desk
// Tunnel service the owner configured, checks the connection, or signs out,
// and answers with the resulting status.
func (d *Daemon) handleCcdtCommand(ctx context.Context, stream transport.Stream, command protocol.Command) error {
	var request wire.CapabilityCcdt
	if err := json.Unmarshal(command.Payload, &request); err != nil {
		return errors.New("invalid CCDT command")
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, request.ExpiresAt)
	if err != nil {
		return errors.New("invalid CCDT command expiry")
	}
	send := func(eventType string, frame any) error {
		payload, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		return stream.Send(ctx, protocol.Event{
			Type:            eventType,
			ProtocolVersion: command.ProtocolVersion,
			CommandID:       command.CommandID,
			RunnerID:        command.RunnerID,
			TenantID:        request.TenantID,
			OwnerActorID:    request.OwnerActorID,
			ConnectionEpoch: command.ConnectionEpoch,
			SentAt:          time.Now().UTC(),
			Payload:         payload,
		})
	}
	sendFailed := func(code, message string, retryable bool) error {
		return send(protocol.EventCapabilityCcdtFailed, wire.CapabilityCcdtFailed{
			ProtocolVersion: request.ProtocolVersion, CommandID: request.CommandID, RunnerID: request.RunnerID,
			TenantID: request.TenantID, OwnerActorID: request.OwnerActorID, ConnectionEpoch: request.ConnectionEpoch,
			ExpiresAt: request.ExpiresAt, Type: wire.TypeExecuted, Kind: wire.KindCcdt, Action: request.Action,
			Outcome: wire.OutcomeFailed,
			Error:   wire.AgentRunnerError{Code: code, Message: message, Retryable: retryable},
		})
	}
	switch {
	case request.RunnerID != d.computerID || !d.ownedBy(request.TenantID, request.OwnerActorID):
		return sendFailed("CCDT_FORBIDDEN", "This Computer does not belong to the owner", false)
	case !expiresAt.After(time.Now()):
		return sendFailed("CCDT_TIMEOUT", "The CCDT request expired; try again", true)
	case d.ccdt == nil:
		return sendFailed(ccdtlink.CodeNotBundled, "This Computer cannot run CCDT", false)
	case request.Action == "configure" && request.Connection == nil:
		return sendFailed("CCDT_INVALID", "The CCDT connection is missing", false)
	}
	env := map[string]string(nil)
	if d.ccdtEnvironment != nil {
		env = d.ccdtEnvironment()
	}
	commandCtx, cancel := context.WithDeadline(ctx, expiresAt)
	defer cancel()
	var status ccdtlink.Status
	switch request.Action {
	case "configure":
		status = d.ccdt.Configure(commandCtx, env, *request.Connection)
	case "test":
		status = d.ccdt.Test(commandCtx, env)
	case "clear":
		status = d.ccdt.Clear()
	default:
		return sendFailed("CCDT_INVALID", "Unknown CCDT action", false)
	}
	if d.refreshRuntimes != nil {
		go func() {
			refreshCtx, refreshCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer refreshCancel()
			d.refreshRuntimes(refreshCtx)
		}()
	}
	return send(protocol.EventCapabilityCcdtSucceeded, wire.CapabilityCcdtSucceeded{
		ProtocolVersion: request.ProtocolVersion, CommandID: request.CommandID, RunnerID: request.RunnerID,
		TenantID: request.TenantID, OwnerActorID: request.OwnerActorID, ConnectionEpoch: request.ConnectionEpoch,
		ExpiresAt: request.ExpiresAt, Type: wire.TypeExecuted, Kind: wire.KindCcdt, Action: request.Action,
		Status: status.Wire(), Outcome: wire.OutcomeSucceeded,
	})
}
