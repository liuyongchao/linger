package localmodels

import (
	"context"
	"log/slog"

	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

// RefreshAutomaticByokWindow lets the next idle discovery recover a missing
// or stale automatic window without changing a manual or legacy pin.
func (m *ModelSource) RefreshAutomaticByokWindow(ctx context.Context) {
	if m == nil || m.stateDir == "" || m.oneShot || ctx.Err() != nil {
		return
	}
	m.mu.Lock()
	gen, closed := m.byokGeneration, m.closed
	m.mu.Unlock()
	if overlay := ReadOverlay(m.stateDir); closed || overlay == nil || overlay.Mode != "byok" {
		return
	}
	creds, err := LoadByokCredentials(m.stateDir)
	if err != nil || creds == nil {
		return
	}
	endpoint, err := creds.probeEndpoint()
	if err != nil || endpoint.ExplicitContextWindow {
		return
	}

	listCtx, cancel := context.WithTimeout(ctx, byokModelListTimeout)
	defer cancel()
	rows, _ := fetchByokListedModels(listCtx, m.httpClient, endpoint)
	window, _, _ := byokListedModelMetadata(rows, endpoint.ModelID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if window == 0 || m.closed || m.byokGeneration != gen || ctx.Err() != nil {
		return
	}
	// Merge into the latest saved credentials so a newly pinned window
	// survives the network round trip.
	updated, err := LoadByokCredentials(m.stateDir)
	if err != nil || !endpoint.matches(updated) || updated.ExplicitContextWindow || updated.ContextWindow == window {
		return
	}
	if overlay := ReadOverlay(m.stateDir); overlay == nil || overlay.Mode != "byok" {
		return
	}
	updated.ContextWindow = window
	_, err = m.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
		if err := ctx.Err(); err != nil {
			return wire.ModelSourceStatus{}, err
		}
		if err := SaveByokCredentials(m.stateDir, *updated); err != nil {
			return wire.ModelSourceStatus{}, err
		}
		return m.materializeByokLocked(*updated, m.readExecutableRuntimePaths())
	})
	if err != nil {
		slog.Warn("model_source.byok_metadata_refresh_failed", "error", err)
	}
}
