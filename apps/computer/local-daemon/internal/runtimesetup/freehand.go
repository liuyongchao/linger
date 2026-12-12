package runtimesetup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/localmodels"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/workspace"
)

const freeHandReleaseCommit = "50ffa8842478ff61982d1b2b543fe8486412566c"

func (m *Manager) freeHandHarnessRoot() string {
	root := strings.TrimSpace(m.opts.HarnessRoot)
	if root == "" {
		if tool := m.currentTool(); tool != nil {
			root = localmodels.HarnessRoot(tool.StateDirectory)
		}
	}
	if !filepath.IsAbs(root) {
		return ""
	}
	return filepath.Clean(root)
}

func (m *Manager) freeHandAccountHome() string {
	return workspace.FreeHandAccountHome(m.freeHandHarnessRoot())
}

func freeHandInstallEnvironment(root string, environment map[string]string) map[string]string {
	env := make(map[string]string, len(environment)+10)
	for key, value := range environment {
		if !strings.HasPrefix(key, "UV_") && key != "FREEHAND_INSTALL_SPEC" {
			env[key] = value
		}
	}
	tools := filepath.Join(root, "freehand-tools")
	env["UV_UNMANAGED_INSTALL"] = filepath.Join(tools, "uv")
	env["UV_NO_MODIFY_PATH"] = "1"
	env["UV_NO_CONFIG"] = "1"
	env["UV_TOOL_DIR"] = filepath.Join(tools, "tools")
	env["UV_TOOL_BIN_DIR"] = filepath.Join(root, "bin")
	env["UV_PYTHON_INSTALL_DIR"] = filepath.Join(tools, "python")
	env["UV_PYTHON_BIN_DIR"] = filepath.Join(tools, "python-bin")
	env["UV_CACHE_DIR"] = filepath.Join(tools, "cache")
	env["UV_PYTHON_PREFERENCE"] = "only-managed"
	env["XDG_BIN_HOME"] = env["UV_UNMANAGED_INSTALL"]
	env["PATH"] = env["UV_UNMANAGED_INSTALL"] + string(os.PathListSeparator) + env["PATH"]
	env["FREEHAND_INSTALL_SPEC"] = "https://github.com/microsoft/FreeHand/archive/" + freeHandReleaseCommit + ".zip"
	return env
}

func (m *Manager) installFreeHand(ctx context.Context, environment map[string]string) error {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return &SetupError{Code: "RUNTIME_SETUP_UNSUPPORTED", Message: "FreeHand supports macOS and Linux only"}
	}
	root := m.freeHandHarnessRoot()
	if root == "" {
		return errors.New("FreeHand requires an absolute managed harness root")
	}
	if err := privatefs.EnsureDir(root); err != nil {
		return err
	}
	env := freeHandInstallEnvironment(root, environment)
	cmd := exec.CommandContext(ctx, "bash", "-c", "set -o pipefail; curl -fsSL https://raw.githubusercontent.com/microsoft/FreeHand/"+freeHandReleaseCommit+"/install.sh | sh")
	return runSetupCommand(ctx, cmd, env)
}
