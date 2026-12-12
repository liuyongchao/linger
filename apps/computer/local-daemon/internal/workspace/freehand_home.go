package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
)

var freehandSessionID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,255}$`)

// FreeHandAccountHome is the separately authenticated, Computer-owned provider
// store. Scope claims and resume ownership remain in RuntimeHome, not here.
func FreeHandAccountHome(harnessRoot string) string {
	if !filepath.IsAbs(harnessRoot) {
		return ""
	}
	return filepath.Join(harnessRoot, "freehand-account")
}

// PrepareFreeHandRuntimeHome claims the existing tenant/owner/Agent/scope lease.
// No standalone provider credentials are copied into the account or scope home.
func PrepareFreeHandRuntimeHome(ctx context.Context, root string, identity RuntimeHomeIdentity) (*RuntimeHome, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if identity.ProviderType != "freehand" {
		return nil, errors.New("FreeHand Runtime home identity is invalid")
	}
	return claimRuntimeHome(root, identity)
}

// ConfigureFreeHandProject installs the stable managed hook and trusts only the
// validated owned context directory. It preserves account/provider settings.
func ConfigureFreeHandProject(home, cwd, hook string) error {
	if !filepath.IsAbs(home) || !filepath.IsAbs(cwd) || hook == "" {
		return errors.New("FreeHand managed home, project and hook are required")
	}
	if err := privatefs.EnsureDir(home); err != nil {
		return err
	}
	lock, acquired, err := privatefs.AcquireLock(filepath.Join(home, "config.lock"))
	if err != nil {
		return err
	}
	if !acquired {
		return errors.New("FreeHand settings are being updated; retry this operation")
	}
	defer privatefs.ReleaseLock(lock)
	path := filepath.Join(home, "config.json")
	settings := map[string]any{}
	if raw, err := readFreeHandFile(path); err == nil {
		if json.Unmarshal(raw, &settings) != nil || settings == nil {
			return errors.New("FreeHand managed configuration is invalid")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	projects, _ := settings["projects"].(map[string]any)
	if projects == nil {
		projects = map[string]any{}
	}
	projects[cwd] = "trusted"
	settings["projects"] = projects
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	hooks["pre_bash"] = []any{map[string]any{"command": hook, "timeout_s": 120}}
	settings["hooks"] = hooks
	data, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return writePrivateRuntimeFile(path, data)
}

// FreeHandSession binds a provider session to the already scope-owned home.
type FreeHandSession struct {
	ID            string `json:"id"`
	Directory     string `json:"directory"`
	Configuration string `json:"configuration"`
}

// LoadFreeHandSession refuses unowned IDs and non-regular metadata files.
func LoadFreeHandSession(home, id string) (FreeHandSession, error) {
	var binding FreeHandSession
	if !filepath.IsAbs(home) || !freehandSessionID.MatchString(id) {
		return binding, errors.New("invalid FreeHand session ownership")
	}
	data, err := readFreeHandFile(filepath.Join(home, "freehand-session.json"))
	if err != nil {
		return binding, err
	}
	if json.Unmarshal(data, &binding) != nil || binding.ID != id {
		return binding, errors.New("FreeHand session is not owned by this scope")
	}
	return binding, nil
}

// SaveFreeHandSession atomically records the current session in its claimed scope.
func SaveFreeHandSession(home string, binding FreeHandSession) error {
	if !filepath.IsAbs(home) || !freehandSessionID.MatchString(binding.ID) || !filepath.IsAbs(binding.Directory) {
		return errors.New("invalid FreeHand session binding")
	}
	data, err := json.Marshal(binding)
	if err != nil {
		return err
	}
	return writePrivateRuntimeFile(filepath.Join(home, "freehand-session.json"), data)
}

func readFreeHandFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, errors.New("FreeHand state must be a bounded regular file")
	}
	return os.ReadFile(path)
}
