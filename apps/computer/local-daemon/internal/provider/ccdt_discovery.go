package provider

import (
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/ccdtlink"
)

// diagnoseCCDT reports the bundled ccdt from the last connection check: the
// service, not this Computer, decides which models it runs, so discovery
// never opens a session itself.
func diagnoseCCDT(base RuntimeDiagnostic, options DiscoveryOptions) RuntimeDiagnostic {
	install, err := ccdtlink.Locate(options.Environment)
	if err != nil {
		base.Status = "not_installed"
		base.Error = &DiagnosticError{Code: "RUNTIME_NOT_INSTALLED", Message: "ccdt is not bundled with this Computer"}
		return base
	}
	base.EntryPath, base.ExecutablePath = install.Script, install.Script
	manager := ccdtlink.Default()
	if manager == nil {
		base.Status = "authentication_required"
		base.Error = &DiagnosticError{Code: "RUNTIME_AUTHENTICATION_REQUIRED", Message: "CCDT is not configured on this Computer"}
		return base
	}
	status := manager.Snapshot()
	base.Version = status.Version
	if !status.CheckedAt.IsZero() {
		base.CheckedAt = status.CheckedAt
	}
	for _, model := range status.Models {
		efforts := append([]string{}, model.AllowedReasoningEffort...)
		entry := RuntimeModel{ID: model.ID, Label: model.Label, AllowedReasoningEffort: efforts, Link: model.Link}
		if model.IsDefault != nil {
			entry.IsDefault = *model.IsDefault
		}
		base.Models = append(base.Models, entry)
	}
	switch {
	case !status.Configured():
		base.Status = "authentication_required"
		base.Error = &DiagnosticError{Code: "RUNTIME_AUTHENTICATION_REQUIRED", Message: "CCDT is not configured on this Computer"}
	case status.State == "ready":
		base.Status = "ready"
	default:
		base.Status = "error"
		// The wire allows only the shared diagnostic codes; the CCDT code
		// leads the message so the web app can still tell the cause.
		message := "The CCDT connection check failed"
		if status.Error != nil {
			message = status.Error.Code + ": " + status.Error.Message
		}
		if runes := []rune(message); len(runes) > 230 {
			message = string(runes[:230]) + "…"
		}
		base.Error = &DiagnosticError{Code: "RUNTIME_DIAGNOSTIC_FAILED", Message: message}
	}
	return base
}
