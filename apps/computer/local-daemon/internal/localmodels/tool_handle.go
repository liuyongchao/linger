package localmodels

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
)

// KitOrigin identifies where the active localmodels kit originated.
type KitOrigin string

const (
	// KitOriginBundled indicates the kit came from the bundled or configured baseline.
	KitOriginBundled KitOrigin = "bundled"
	// KitOriginActive indicates the kit came from a verified signed active.json override.
	KitOriginActive KitOrigin = "active"
	// KitOriginDev indicates the kit came from a developer checkout override.
	KitOriginDev KitOrigin = "dev"
)

type toolHandleState struct {
	tool         *Tool
	origin       KitOrigin
	generation   uint64
	parkedReason string
}

// ToolHandle provides concurrency-safe atomic reads and swaps of the active
// *Tool and its origin across Library, ModelSource, SpeechLibrary, and
// TtsLibrary so kit upgrades can activate in-process without restarting the
// Daemon.
type ToolHandle struct {
	state      atomic.Pointer[toolHandleState]
	activation chan struct{}
	pending    *toolHandleState
	updater    *KitUpdater
}

// NewToolHandle creates a ToolHandle initialized with tool and KitOriginBundled.
func NewToolHandle(tool *Tool) *ToolHandle {
	return NewToolHandleWithOrigin(tool, KitOriginBundled)
}

// NewToolHandleWithOrigin creates a ToolHandle initialized with tool and origin.
func NewToolHandleWithOrigin(tool *Tool, origin KitOrigin) *ToolHandle {
	if origin == "" {
		origin = KitOriginBundled
	}
	h := &ToolHandle{activation: make(chan struct{}, 1)}
	h.state.Store(&toolHandleState{
		tool:       cloneTool(tool),
		origin:     origin,
		generation: 1,
	})
	return h
}

// Current returns an immutable snapshot of the currently active *Tool, or nil
// when no tool is configured.
func (h *ToolHandle) Current() *Tool {
	tool, _ := h.Snapshot()
	return tool
}

// Snapshot atomically reads both an immutable snapshot of the active *Tool and
// its monotonically increasing generation in one pointer load.
func (h *ToolHandle) Snapshot() (*Tool, uint64) {
	if h == nil {
		return nil, 0
	}
	cur := h.state.Load()
	if cur == nil {
		return nil, 0
	}
	return cloneTool(cur.tool), cur.generation
}

// ActiveOrigin returns the origin of the currently active kit.
func (h *ToolHandle) ActiveOrigin() KitOrigin {
	if h == nil {
		return KitOriginBundled
	}
	cur := h.state.Load()
	if cur == nil || cur.origin == "" {
		return KitOriginBundled
	}
	return cur.origin
}

// Generation returns a monotonically increasing counter bumped on every swap.
func (h *ToolHandle) Generation() uint64 {
	if h == nil {
		return 0
	}
	cur := h.state.Load()
	if cur == nil {
		return 0
	}
	return cur.generation
}

// Swap atomically replaces the active *Tool while preserving the current origin
// and returns the previous *Tool.
func (h *ToolHandle) Swap(next *Tool) *Tool {
	if h == nil {
		return nil
	}
	return h.SwapWithOrigin(next, h.ActiveOrigin())
}

// SwapWithOrigin atomically replaces both the active *Tool and its origin,
// returning the previous *Tool.
func (h *ToolHandle) SwapWithOrigin(next *Tool, origin KitOrigin) *Tool {
	if h == nil {
		return nil
	}
	if origin == "" {
		origin = KitOriginBundled
	}
	copied := cloneTool(next)
	for {
		prev := h.state.Load()
		var prevGen uint64
		var prevTool *Tool
		if prev != nil {
			prevGen = prev.generation
			prevTool = prev.tool
		}
		candidate := &toolHandleState{
			tool:       copied,
			origin:     origin,
			generation: prevGen + 1,
		}
		if h.state.CompareAndSwap(prev, candidate) {
			return cloneTool(prevTool)
		}
	}
}

func cloneTool(tool *Tool) *Tool {
	if tool == nil {
		return nil
	}
	copied := *tool
	return &copied
}

// RejectStartupKit quarantines a failed startup candidate before discovery starts.
// A successful install replaces this snapshot and clears the diagnostic.
func (h *ToolHandle) RejectStartupKit(err error) {
	reason := CodeToolFailed
	var failure *kitUpdaterError
	if errors.As(err, &failure) && failure.code != "" {
		reason = failure.code
	}
	slog.Warn("local_models.kit_unavailable", "code", reason, "origin", h.ActiveOrigin())
	h.park(CodeToolFailed)
}

// StartupFailed distinguishes a quarantined Kit from an unused installation.
func (h *ToolHandle) StartupFailed() bool {
	if h == nil {
		return false
	}
	s := h.state.Load()
	return s != nil && s.parkedReason == CodeToolFailed
}

// DeferInference parks an installed Kit before the daemon starts background
// inventory. A local action can activate it without a download or restart.
func (h *ToolHandle) DeferInference() {
	h.park(CodeToolInactive)
}

func (h *ToolHandle) park(reason string) {
	current := h.state.Load()
	if current.tool != nil && (reason == CodeToolInactive || current.tool.installed()) {
		h.pending = current
	}
	h.state.Store(&toolHandleState{origin: current.origin, generation: current.generation + 1, parkedReason: reason})
}

// activate serializes local actions across all libraries. Only an explicit
// local selection, startup repair or library setup can install a missing Kit.
// A concurrent signed update takes precedence over the startup candidate.
func (h *ToolHandle) activate(ctx context.Context, allowInstall bool) error {
	if h == nil {
		return nil
	}
	select {
	case h.activation <- struct{}{}:
		defer func() { <-h.activation }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	candidate := h.pending
	// A failed live swap advances the generation even when it rolls back to
	// nil. Only an active replacement supersedes the parked installation.
	if h.Current() != nil {
		h.pending = nil
		return nil
	}
	u := h.updater
	canUpdate := u != nil && !u.disabled
	if candidate == nil && (!allowInstall || !canUpdate) {
		return nil
	}
	if canUpdate {
		if err := u.lockOp(ctx, true); err != nil {
			return err
		}
		defer u.releaseOp()
		if h.Current() != nil {
			h.pending = nil
			return nil
		}
	}
	recoverPaths := candidate == nil || (canUpdate && u.prepareBundled != nil && !supportsInferenceKit(candidate.tool.VersionFromDisk()))
	if recoverPaths {
		var err error
		candidate, err = u.installedCandidate(ctx)
		if err != nil {
			return err
		}
	}
	if candidate != nil && (!canUpdate || supportsInferenceKit(candidate.tool.VersionFromDisk())) {
		prepare := PrepareInferenceKit
		if u != nil && u.prepareInference != nil {
			prepare = u.prepareInference
		}
		tool := candidate.tool
		use, err := prepare(ctx, tool.Python, tool.ModuleDirectory)
		if err == nil {
			if recoverPaths && u.updateComputerConfig != nil {
				if err := u.updateComputerConfig(tool.Python, tool.ModuleDirectory); err != nil {
					return err
				}
			}
			use.Activate()
			h.SwapWithOrigin(tool, candidate.origin)
		} else if !canUpdate || !allowInstall || ctx.Err() != nil {
			return err
		} else if !h.StartupFailed() {
			// A deferred Kit may fail its first check only when the user enables it.
			h.RejectStartupKit(err)
		}
	}
	if h.Current() == nil {
		// First install and repair use the same signature, verification and rollback gates.
		status, err := u.applyLocked(ctx, KitApplyOptions{})
		if err != nil {
			return err
		}
		if h.Current() == nil {
			_, err = u.failInferenceCheck(status.CurrentVersion, status.CurrentOrigin)
			return err
		}
		h.pending = nil
		u.Start(u.ctx)
		return nil
	}
	h.pending = nil
	if u != nil {
		u.Start(u.ctx)
		u.refreshVoiceLibrariesAsync()
		if u.library != nil {
			u.library.RefreshAsync()
		}
	}
	return nil
}
