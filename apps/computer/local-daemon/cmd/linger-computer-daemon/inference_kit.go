package main

import (
	"context"
	"errors"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/computerconfig"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/localmodels"
)

func configuredKit(computer computerconfig.Config) *localmodels.Tool {
	tool := computer.LocalModels
	if tool == nil {
		return nil
	}
	return &localmodels.Tool{
		Python: tool.Python, ModuleDirectory: tool.ModuleDirectory,
		StateDirectory: tool.StateDirectory, BaseDirectory: tool.BaseDirectory,
	}
}

// Resolve installed tools only. Network repair runs under the Library's
// cancellable startup restore, independently of the Computer connection.
func prepareStartupKit(ctx context.Context, computer computerconfig.Config, state string, h *localmodels.ToolHandle) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	overlay := localmodels.ReadOverlay(state)
	required := overlay.UsesLocalKit() ||
		overlay == nil && computer.LocalModels != nil && computer.Desktop == nil
	tool := h.Current()
	if !required {
		if tool != nil && tool.Installed() {
			h.DeferInference()
		} else if tool != nil {
			h.Swap(nil)
		}
		return nil
	}
	if tool == nil || !tool.Installed() {
		h.RejectStartupKit(errors.New("missing localmodels Kit"))
		return nil
	}
	use, err := localmodels.PrepareInferenceKit(ctx, tool.Python, tool.ModuleDirectory)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		h.RejectStartupKit(err)
		return nil
	}
	use.Activate()
	return nil
}
