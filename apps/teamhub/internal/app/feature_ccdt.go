package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/ccdtconnection"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/roomagent"
	"github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
	httpapi "github.com/simplexai-labs/linger/contracts-go/teamhubpublic"
)

func (a *App) ccdtManager() roomagent.CcdtManagement {
	manager, ok := a.localComputers.(roomagent.CcdtManagement)
	if !ok {
		return nil
	}
	return manager
}

// ccdtRuntime is a Computer's CCDT runtime as it last reported it.
func ccdtRuntime(computer httpapi.LocalComputer) (httpapi.LocalComputerRuntime, bool) {
	for _, runtime := range computer.Runtimes {
		if string(runtime.Type) == "ccdt" {
			return runtime, true
		}
	}
	return httpapi.LocalComputerRuntime{}, false
}

// splitCcdtMessage separates the CCDT code the Computer put ahead of a
// diagnostic message from the message itself.
func splitCcdtMessage(message string) httpapi.CcdtError {
	code, rest, found := strings.Cut(message, ": ")
	if found && strings.HasPrefix(code, "CCDT_") {
		return httpapi.CcdtError{Code: code, Message: rest}
	}
	return httpapi.CcdtError{Code: "CCDT_CONNECTION_FAILED", Message: message}
}

// ccdtComputerFromDiagnostic reads one Computer's CCDT connection from its
// last runtime diagnostics.
func ccdtComputerFromDiagnostic(computer httpapi.LocalComputer) httpapi.CcdtComputerStatus {
	status := httpapi.CcdtComputerStatus{ComputerId: computer.ComputerId, DisplayName: computer.DisplayName}
	runtime, found := ccdtRuntime(computer)
	switch {
	case !found:
		status.State = httpapi.CcdtComputerStateUnsupported
		return status
	case computer.Status != httpapi.LocalComputerStatusOnline:
		status.State = httpapi.CcdtComputerStateOffline
	case runtime.Status == httpapi.LocalRuntimeDiagnosticStatusReady:
		status.State = httpapi.CcdtComputerStateReady
	case runtime.Status == httpapi.LocalRuntimeDiagnosticStatusNotInstalled:
		status.State = httpapi.CcdtComputerStateUnsupported
	case runtime.Status == httpapi.LocalRuntimeDiagnosticStatusAuthenticationRequired:
		status.State = httpapi.CcdtComputerStateCleared
	default:
		status.State = httpapi.CcdtComputerStateFailed
		if runtime.Message != nil {
			failure := splitCcdtMessage(*runtime.Message)
			status.Error = &failure
		}
	}
	status.Version = runtime.Version
	status.ModelCount = len(runtime.Models)
	return status
}

func ccdtComputerFromCommand(computer httpapi.LocalComputer, reported nodeservicesinternal.CcdtCommandStatus, err error) httpapi.CcdtComputerStatus {
	status := httpapi.CcdtComputerStatus{ComputerId: computer.ComputerId, DisplayName: computer.DisplayName}
	switch {
	case errors.Is(err, roomagent.ErrLocalComputerOffline), errors.Is(err, roomagent.ErrLocalComputerNotFound):
		status.State = httpapi.CcdtComputerStateOffline
	case errors.Is(err, roomagent.ErrLocalComputerCcdtUnsupported):
		status.State = httpapi.CcdtComputerStateUnsupported
	case errors.Is(err, roomagent.ErrLocalComputerCcdtTimeout):
		status.State = httpapi.CcdtComputerStateFailed
		status.Error = &httpapi.CcdtError{Code: "CCDT_TIMEOUT", Message: "The Computer did not answer in time"}
	case err != nil:
		status.State = httpapi.CcdtComputerStateFailed
		status.Error = &httpapi.CcdtError{Code: "CCDT_FAILED", Message: "The Computer could not complete the CCDT step"}
	default:
		status.State = httpapi.CcdtComputerState(reported.State)
		checked := reported.CheckedAt
		status.CheckedAt = &checked
		status.Version = reported.Version
		status.ModelCount = reported.ModelCount
		if reported.Error != nil {
			status.Error = &httpapi.CcdtError{Code: reported.Error.Code, Message: scrubComputerMessage(reported.Error.Message)}
		}
	}
	return status
}

func (a *App) ccdtView(row *ccdtconnection.Connection, computers []httpapi.CcdtComputerStatus) httpapi.CcdtConnectionView {
	storage := a.ccdt.StorageAvailable()
	view := httpapi.CcdtConnectionView{Configured: row != nil, StorageAvailable: &storage, Computers: computers}
	if view.Computers == nil {
		view.Computers = []httpapi.CcdtComputerStatus{}
	}
	if row != nil {
		server, fingerprint, revision := row.ServerURL, row.Fingerprint, int(row.Revision)
		view.ServerUrl, view.Fingerprint, view.Revision = &server, &fingerprint, &revision
		if !row.UpdatedAt.IsZero() {
			updated := row.UpdatedAt
			view.UpdatedAt = &updated
		}
	}
	return view
}

// ccdtComputerDisabled reports a Computer its owner switched CCDT off for.
func ccdtComputerDisabled(computer httpapi.LocalComputer) httpapi.CcdtComputerStatus {
	return httpapi.CcdtComputerStatus{ComputerId: computer.ComputerId, DisplayName: computer.DisplayName, State: httpapi.CcdtComputerStateDisabled}
}

// ccdtStep runs one CCDT step on one Computer and reports it. A Computer that
// is offline or has no CCDT runtime only reports what it last said.
func (a *App) ccdtStep(ctx context.Context, tenantID, ownerID string, computer httpapi.LocalComputer, action string, connection *roomagent.CcdtConnection) httpapi.CcdtComputerStatus {
	manager := a.ccdtManager()
	_, carries := ccdtRuntime(computer)
	if manager == nil || !carries || computer.Status != httpapi.LocalComputerStatusOnline {
		return ccdtComputerFromDiagnostic(computer)
	}
	stepCtx, cancel := context.WithTimeout(ctx, ccdtconnection.CommandTimeout)
	defer cancel()
	reported, err := manager.LocalComputerCcdt(stepCtx, roomagent.LocalCcdtCommand{
		TenantID: tenantID, OwnerActorID: ownerID, ComputerID: computer.ComputerId,
		Action: action, Connection: connection,
	})
	if err != nil {
		a.logger.Warn("ccdt.command_failed", "action", action, "computer_id", computer.ComputerId, "error", err)
	}
	if err == nil && action == "configure" && connection != nil {
		a.ccdt.Remember(computer.ComputerId, connection.Revision)
	}
	return ccdtComputerFromCommand(computer, reported, err)
}

// runCcdtOnComputers runs one CCDT step on every online owned Computer that
// carries the CCDT runtime and has not been switched off, side by side, and
// reports each one.
func (a *App) runCcdtOnComputers(ctx context.Context, tenantID, ownerID, action string, connection *roomagent.CcdtConnection) ([]httpapi.CcdtComputerStatus, error) {
	computers, err := a.agents.ListOwnedLocalComputers(ctx, tenantID, ownerID)
	if err != nil {
		return nil, err
	}
	disabled, err := a.ccdt.Disabled(ctx, tenantID, ownerID)
	if err != nil {
		return nil, err
	}
	results := make([]httpapi.CcdtComputerStatus, len(computers))
	var wait sync.WaitGroup
	for index, computer := range computers {
		if disabled[computer.ComputerId] {
			results[index] = ccdtComputerDisabled(computer)
			continue
		}
		wait.Add(1)
		go func(index int, computer httpapi.LocalComputer) {
			defer wait.Done()
			results[index] = a.ccdtStep(ctx, tenantID, ownerID, computer, action, connection)
		}(index, computer)
	}
	wait.Wait()
	return results, nil
}

func (a *App) getCcdtConnection(c *gin.Context) {
	tenantID := c.Param("tenantId")
	ownerID, ok := a.spaceHuman(c, tenantID)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	row, err := a.ccdt.Get(ctx, tenantID, ownerID)
	if err != nil {
		a.internalError(c, "read CCDT connection", err)
		return
	}
	computers, err := a.agents.ListOwnedLocalComputers(ctx, tenantID, ownerID)
	if err != nil {
		a.internalError(c, "list Computers for CCDT", err)
		return
	}
	disabled, err := a.ccdt.Disabled(ctx, tenantID, ownerID)
	if err != nil {
		a.internalError(c, "read CCDT switches", err)
		return
	}
	statuses := make([]httpapi.CcdtComputerStatus, 0, len(computers))
	for _, computer := range computers {
		if disabled[computer.ComputerId] {
			statuses = append(statuses, ccdtComputerDisabled(computer))
			continue
		}
		statuses = append(statuses, ccdtComputerFromDiagnostic(computer))
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, a.ccdtView(row, statuses))
}

func (a *App) saveCcdtConnection(c *gin.Context) {
	tenantID := c.Param("tenantId")
	ownerID, ok := a.spaceHuman(c, tenantID)
	if !ok {
		return
	}
	var request httpapi.CcdtConnectionInput
	if decodeJSON(c, &request) != nil {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "CCDT connection request is invalid")
		return
	}
	request.ServerUrl = strings.TrimSpace(request.ServerUrl)
	request.Fingerprint = strings.TrimSpace(request.Fingerprint)
	request.Token = strings.TrimSpace(request.Token)
	if !strings.HasPrefix(request.ServerUrl, "wss://") || len(request.ServerUrl) > 512 || len(request.ServerUrl) < 7 ||
		request.Fingerprint == "" || len(request.Fingerprint) > 200 || request.Token == "" || len(request.Token) > 4096 {
		a.writeError(c, http.StatusBadRequest, "INVALID_CCDT_CONNECTION", "Enter a wss:// address, the certificate fingerprint, and the service credential")
		return
	}
	ctx := c.Request.Context()
	row, err := a.ccdt.Save(ctx, tenantID, ownerID, request.ServerUrl, request.Fingerprint, request.Token)
	if errors.Is(err, ccdtconnection.ErrStorageUnavailable) {
		a.writeError(c, http.StatusServiceUnavailable, "CCDT_STORAGE_UNAVAILABLE", "This deployment cannot store a CCDT credential; set TEAMHUB_SECRET_ENCRYPTION_KEY")
		return
	}
	if err != nil {
		a.internalError(c, "save CCDT connection", err)
		return
	}
	statuses, err := a.runCcdtOnComputers(ctx, tenantID, ownerID, "configure", &roomagent.CcdtConnection{
		ServerURL: row.ServerURL, Fingerprint: row.Fingerprint, Token: request.Token, Revision: row.Revision,
	})
	if err != nil {
		a.internalError(c, "sign Computers in to CCDT", err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, a.ccdtView(&row, statuses))
}

// needsCcdtSignIn reports whether a Computer has to sign in to CCDT again. A
// Computer whose last sign-in failed has had its configuration cleared, so it
// answers every later check with a connection failure; only signing in again
// brings it back.
func needsCcdtSignIn(status httpapi.CcdtComputerStatus) bool {
	if status.State != httpapi.CcdtComputerStateFailed || status.Error == nil {
		return false
	}
	switch status.Error.Code {
	case "CCDT_NOT_CONFIGURED", "CCDT_LOGIN_FAILED", "CCDT_CONNECTION_FAILED":
		return true
	}
	return false
}

func (a *App) testCcdtConnection(c *gin.Context) {
	tenantID := c.Param("tenantId")
	ownerID, ok := a.spaceHuman(c, tenantID)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	row, err := a.ccdt.Get(ctx, tenantID, ownerID)
	if err != nil {
		a.internalError(c, "read CCDT connection", err)
		return
	}
	if row == nil {
		a.writeError(c, http.StatusConflict, "CCDT_NOT_CONFIGURED", "Save a CCDT connection first")
		return
	}
	// A Computer that never signed in, or signed in to an older revision,
	// signs in again; the others only check their connection.
	connection, err := a.ccdt.Command(*row)
	if err != nil {
		a.internalError(c, "open CCDT credential", err)
		return
	}
	statuses, err := a.runCcdtOnComputers(ctx, tenantID, ownerID, "test", nil)
	if err != nil {
		a.internalError(c, "check CCDT connections", err)
		return
	}
	retry := false
	for _, status := range statuses {
		if needsCcdtSignIn(status) {
			retry = true
		}
	}
	if retry {
		if statuses, err = a.runCcdtOnComputers(ctx, tenantID, ownerID, "configure", connection); err != nil {
			a.internalError(c, "sign Computers in to CCDT", err)
			return
		}
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, a.ccdtView(row, statuses))
}

func (a *App) deleteCcdtConnection(c *gin.Context) {
	tenantID := c.Param("tenantId")
	ownerID, ok := a.spaceHuman(c, tenantID)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	if err := a.ccdt.Delete(ctx, tenantID, ownerID); err != nil {
		a.internalError(c, "delete CCDT connection", err)
		return
	}
	statuses, err := a.runCcdtOnComputers(ctx, tenantID, ownerID, "clear", nil)
	if err != nil {
		a.internalError(c, "sign Computers out of CCDT", err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, a.ccdtView(nil, statuses))
}

// setCcdtComputer switches CCDT on or off for one owned Computer. Off signs
// the Computer out and keeps it out; on signs it in to the saved service.
func (a *App) setCcdtComputer(c *gin.Context) {
	tenantID, computerID := c.Param("tenantId"), c.Param("computerId")
	ownerID, ok := a.spaceHuman(c, tenantID)
	if !ok {
		return
	}
	var request httpapi.CcdtComputerSwitch
	if decodeJSON(c, &request) != nil {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "CCDT switch request is invalid")
		return
	}
	ctx := c.Request.Context()
	computers, err := a.agents.ListOwnedLocalComputers(ctx, tenantID, ownerID)
	if err != nil {
		a.internalError(c, "list Computers for CCDT", err)
		return
	}
	var computer *httpapi.LocalComputer
	for index := range computers {
		if computers[index].ComputerId == computerID {
			computer = &computers[index]
		}
	}
	if computer == nil {
		a.writeError(c, http.StatusNotFound, "COMPUTER_NOT_FOUND", "Computer not found")
		return
	}
	var status httpapi.CcdtComputerStatus
	if !request.Enabled {
		if err := a.ccdt.SetDisabled(ctx, tenantID, ownerID, computerID, true); err != nil {
			a.internalError(c, "switch CCDT off", err)
			return
		}
		// The switch is already off. Signing the Computer out can take as long
		// as the Computer needs to answer, so it runs on its own; a Computer
		// that cannot hear us is signed out when it next comes online.
		signOut := context.WithoutCancel(ctx)
		go a.ccdtStep(signOut, tenantID, ownerID, *computer, "clear", nil)
		status = ccdtComputerDisabled(*computer)
	} else {
		row, err := a.ccdt.Get(ctx, tenantID, ownerID)
		if err != nil {
			a.internalError(c, "read CCDT connection", err)
			return
		}
		if row == nil {
			a.writeError(c, http.StatusConflict, "CCDT_NOT_CONFIGURED", "Save a CCDT connection first")
			return
		}
		connection, err := a.ccdt.Command(*row)
		if err != nil {
			a.internalError(c, "open CCDT credential", err)
			return
		}
		if err := a.ccdt.SetDisabled(ctx, tenantID, ownerID, computerID, false); err != nil {
			a.internalError(c, "switch CCDT on", err)
			return
		}
		status = a.ccdtStep(ctx, tenantID, ownerID, *computer, "configure", connection)
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, status)
}
