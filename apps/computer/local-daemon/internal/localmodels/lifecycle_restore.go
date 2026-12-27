package localmodels

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"
)

const maxPlanFileBytes = 256 << 10

// RestoreOptions configures Go Daemon startup restoration of local models.
type RestoreOptions struct {
	// ModelSource optionally reconciles legacy model-source.json entries when a
	// local model is active in local mode without restarting the Daemon.
	ModelSource *ModelSource
}

// RestoreResult summarizes one startup restore pass.
type RestoreResult struct {
	AlreadyHealthy []string `json:"already_healthy,omitempty"`
	Restored       []string `json:"restored,omitempty"`
	Skipped        []string `json:"skipped,omitempty"`
	Errors         []string `json:"errors,omitempty"`
}

func (l *Library) cancelStartupRestoreLocked() {
	for id, cancel := range l.restoreCancels {
		delete(l.restoreCancels, id)
		cancel()
	}
}

func (l *Library) registerRestoreContext(parent context.Context, replaceExisting bool) (context.Context, func(), error) {
	if parent == nil {
		parent = context.Background()
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, nil, errLibraryClosed
	}
	if l.stoppingCount > 0 {
		l.mu.Unlock()
		return nil, nil, context.Canceled
	}
	if replaceExisting {
		l.cancelStartupRestoreLocked()
	}
	restoreCtx, cancel := context.WithCancel(parent)
	id := l.nextRestoreID
	l.nextRestoreID++
	if l.restoreCancels == nil {
		l.restoreCancels = make(map[uint64]context.CancelFunc)
	}
	l.restoreCancels[id] = cancel
	l.mu.Unlock()

	cleanup := func() {
		l.mu.Lock()
		delete(l.restoreCancels, id)
		l.mu.Unlock()
		cancel()
	}
	return restoreCtx, cleanup, nil
}

// StartStartupRestore launches startup local-model restoration asynchronously
// under Library's lifecycle tracking so Gateway startup is never blocked while
// stopped models reload, and StopAll or Close preempts it cleanly.
func (l *Library) StartStartupRestore(ctx context.Context, opts RestoreOptions) {
	if !l.track(1) {
		return
	}
	restoreCtx, cleanupRestore, err := l.registerRestoreContext(l.ctx, true)
	if err != nil {
		l.wg.Done()
		return
	}
	stopAfter := func() bool { return false }
	if ctx != nil && ctx != l.ctx {
		stopAfter = context.AfterFunc(ctx, cleanupRestore)
	}

	go func() {
		defer l.wg.Done()
		defer stopAfter()
		defer cleanupRestore()
		// Populate the scheduler and prewarm the saved deployment off the startup path.
		if source := ReadOverlay(l.stateDirectory); source.usesIndependentKit() {
			_ = l.ensureRemoteKit(restoreCtx, NormalizeLocalPiModel(source.RuntimeModel))
		}
		res, err := l.RestoreOnStartup(restoreCtx, opts)
		if err != nil && restoreCtx.Err() == nil {
			slog.Warn("local_models.startup_restore_failed", "error", err)
			return
		}
		if len(res.AlreadyHealthy) > 0 || len(res.Restored) > 0 || len(res.Errors) > 0 {
			slog.Info("local_models.startup_restore_finished",
				"already_healthy", len(res.AlreadyHealthy),
				"restored", len(res.Restored),
				"skipped", len(res.Skipped),
				"errors", len(res.Errors),
			)
		}
	}()
}

// RestoreOnStartup delegates managed deployment recovery to Kit. The Daemon
// owns the user's source selection, Pi profile and catalog publication.
func (l *Library) RestoreOnStartup(ctx context.Context, opts RestoreOptions) (RestoreResult, error) {
	tool, gen := l.toolHandle.Snapshot()
	state := l.stateDirectory
	if state == "" && tool != nil {
		state = tool.StateDirectory
	}
	if ReadOverlay(state).usesIndependentKit() {
		return RestoreResult{}, nil
	}
	repair := l.toolHandle.StartupFailed()
	if tool == nil && (repair || opts.ModelSource != nil && hasWorkloadToRestore(opts.ModelSource.stateDir)) {
		if err := l.toolHandle.activate(ctx, repair); err != nil {
			return RestoreResult{}, err
		}
		tool, gen = l.toolHandle.Snapshot()
	}
	if tool == nil || !tool.installed() || strings.TrimSpace(tool.StateDirectory) == "" {
		return RestoreResult{}, nil
	}
	ctx, cleanupRestore, err := l.registerRestoreContext(ctx, false)
	if err != nil {
		return RestoreResult{}, err
	}
	defer cleanupRestore()
	if !l.settled() {
		if err := l.awaitSettled(ctx); err != nil {
			return RestoreResult{}, err
		}
	}
	l.lifecycleMu.Lock()
	defer l.lifecycleMu.Unlock()
	if err := ctx.Err(); err != nil {
		return RestoreResult{}, err
	}
	if l.ctx.Err() != nil {
		return RestoreResult{}, errLibraryClosed
	}

	stateDir := tool.StateDirectory
	unlockFile, lockErr := AcquireOfflineLifecycleLock(ctx, stateDir)
	if lockErr != nil {
		return RestoreResult{}, lockErr
	}
	defer unlockFile()
	if err := ctx.Err(); err != nil {
		return RestoreResult{}, err
	}
	if l.ctx.Err() != nil {
		return RestoreResult{}, errLibraryClosed
	}
	if !tool.hasManagement() {
		return RestoreResult{}, errors.New("Kit HTTP management is required for restore")
	}
	return l.restoreManaged(ctx, tool, gen, opts, ReadOverlay(stateDir), readSavedPlanModelID(stateDir))
}

func (l *Library) finishRestore(ctx context.Context, opts RestoreOptions, stateDir, savedPlanModelID string, activeModelIDs []string, result RestoreResult) (RestoreResult, error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// Re-read model-source.json after the loading loop so an owner switch to
	// subscription or BYOK during a long load is never overwritten back to local.
	currentOverlay := ReadOverlay(stateDir)
	currentIsLocal := currentOverlay.UsesLocalKit() || (currentOverlay == nil && savedPlanModelID != "")
	needsSourceMigration := currentOverlay == nil ||
		currentOverlay.NeedsCleanup ||
		strings.TrimSpace(currentOverlay.RuntimeModel) == "" ||
		strings.HasPrefix(currentOverlay.RuntimeModel, "localmodels/") ||
		strings.HasPrefix(currentOverlay.RuntimeModel, "localmodels-library/")
	if currentIsLocal && opts.ModelSource != nil && len(activeModelIDs) > 0 && needsSourceMigration {
		currentSavedRuntimeModel := ""
		if currentOverlay != nil && currentOverlay.Mode == "local" {
			currentSavedRuntimeModel = currentOverlay.RuntimeModel
		}
		primaryID := activeModelIDs[0]
		if currentSavedRuntimeModel != "" {
			for _, id := range activeModelIDs {
				if _, rec, ok := findDiskModelByID(stateDir, id); ok && sameLocalPiModel(rec.PiModel, currentSavedRuntimeModel) {
					primaryID = id
					break
				}
			}
		}
		applyCtx, applyCancel := context.WithTimeout(ctx, 30*time.Second)
		if _, err := opts.ModelSource.Apply(applyCtx, ModelSourceApply{
			Mode:         "local",
			Runtime:      "pi",
			LocalModelID: primaryID,
		}); err != nil {
			slog.Warn("local_models.startup_restore_source_apply_failed", "model", primaryID, "error", err)
		}
		applyCancel()
	}

	// Publish a fresh snapshot before declaring recovery complete, including
	// when a previous owner finished loading during startup.
	if len(result.Restored)+len(result.AlreadyHealthy) > 0 {
		l.Refresh(ctx)
		if len(result.Restored) > 0 {
			l.runtimeChanged()
			l.catalogChanged()
		}
	} else if len(result.Skipped)+len(result.Errors) > 0 {
		l.scheduleBackgroundRefresh()
	}
	return result, nil
}

func readSavedPlanModelID(stateDir string) string {
	path := PlanFile(stateDir)
	if path == "" {
		return ""
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || !ownedByCurrentUser(info) || info.Size() > maxPlanFileBytes {
		return ""
	}
	raw, err := readBounded(path, maxPlanFileBytes)
	if err != nil {
		return ""
	}
	var doc struct {
		ModelID string `json:"model_id"`
		LLM     *struct {
			Model *struct {
				ID    string `json:"id"`
				Quant string `json:"quant"`
			} `json:"model"`
			ModelID string `json:"model_id"`
			Quant   string `json:"quant"`
		} `json:"llm"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	if id := strings.TrimSpace(doc.ModelID); ValidModelID(id) {
		return id
	}
	if doc.LLM != nil {
		if doc.LLM.Model != nil {
			base := strings.TrimSpace(doc.LLM.Model.ID)
			quant := strings.TrimSpace(doc.LLM.Model.Quant)
			if base != "" && quant != "" {
				if candidate := base + ":" + quant; ValidModelID(candidate) {
					return candidate
				}
			}
			if ValidModelID(base) {
				return base
			}
		}
		base := strings.TrimSpace(doc.LLM.ModelID)
		quant := strings.TrimSpace(doc.LLM.Quant)
		if base != "" && quant != "" {
			if candidate := base + ":" + quant; ValidModelID(candidate) {
				return candidate
			}
		}
		if ValidModelID(base) {
			return base
		}
	}
	return ""
}

func matchFallbackRestoreModel(records []diskModelRecord, savedRuntimeModel, savedPlanModelID string) string {
	for _, rec := range records {
		if rec.State == "failed" && isNonRecoverableFailedErrorCode(rec.ErrorCode) {
			continue
		}
		if savedRuntimeModel != "" && (sameLocalPiModel(rec.PiModel, savedRuntimeModel) ||
			(rec.PiSpec != nil && sameLocalPiModel(rec.PiSpec.PiModel, savedRuntimeModel))) {
			return rec.ID
		}
	}
	if savedPlanModelID != "" {
		for _, rec := range records {
			if rec.State == "failed" && isNonRecoverableFailedErrorCode(rec.ErrorCode) {
				continue
			}
			if rec.ID == savedPlanModelID {
				return rec.ID
			}
		}
	}
	return ""
}
