package localmodels

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/kitpolicy"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
)

// MinimumInferenceKitVersion is the first complete Kit after 0.2.9, the last release without the HTTP runtime.
const MinimumInferenceKitVersion = "0.2.10rc1"

func supportsInferenceKit(version string) bool {
	cmp, err := CompareKitVersion(version, MinimumInferenceKitVersion)
	return err == nil && cmp >= 0
}

// PrepareInferenceKit rejects obsolete and unversioned tools before executing Python.
// A version alone cannot prove the package is intact or speaks the expected protocol.
func PrepareInferenceKit(ctx context.Context, python, module string) (*kitpolicy.Prepared, error) {
	tool := Tool{Python: python, ModuleDirectory: module}
	if !supportsInferenceKit(tool.VersionFromDisk()) {
		return nil, fmt.Errorf("localmodels Kit %s or later is required", MinimumInferenceKitVersion)
	}
	if !tool.hasManagement() || !tool.hasModelServer() || !tool.ownsLifecycle() || !tool.hasModule("model_audio.py") {
		return nil, errors.New("incomplete Kit HTTP runtime")
	}
	if readEngineUpdatePolicy(filepath.Join(module, "localmodels")) == nil {
		return nil, fmt.Errorf("invalid Kit engine update policy")
	}
	return kitpolicy.Prepare(ctx, python, module)
}

// A previous installation may have finished before computer.json was
// written. Reuse the signed selection before attempting another download.
func (u *KitUpdater) installedCandidate(ctx context.Context) (*toolHandleState, error) {
	for _, dir := range []string{u.toolsRoot, u.stateDir, u.baseDir} {
		if !filepath.IsAbs(dir) {
			return nil, errors.New("missing localmodels bootstrap directories")
		}
		if err := privatefs.EnsureDir(dir); err != nil {
			return nil, err
		}
	}
	opts := ResolveEffectiveKitOptions{VerifyKitManifestOptions: u.verifyManifestOptions(), UpdateChannel: u.updateChannel}
	res := ResolveEffectiveKit(u.toolsRoot, nil, opts)
	if u.prepareBundled != nil && (res.Tool == nil || !res.Tool.installed() || !supportsInferenceKit(res.Tool.VersionFromDisk())) {
		// A first install after onboarding uses the same verified Desktop package.
		bundled, err := u.prepareBundled(ctx)
		if err != nil {
			return nil, err
		}
		if bundled != nil {
			if err := WriteBundledKitRecord(u.toolsRoot, bundled); err != nil {
				return nil, err
			}
		}
		res = ResolveEffectiveKit(u.toolsRoot, bundled, opts)
	}
	if res.Tool == nil || !res.Tool.installed() {
		return nil, nil
	}
	res.Tool.StateDirectory, res.Tool.BaseDirectory = u.stateDir, u.baseDir
	return &toolHandleState{tool: res.Tool, origin: res.Origin}, nil
}
