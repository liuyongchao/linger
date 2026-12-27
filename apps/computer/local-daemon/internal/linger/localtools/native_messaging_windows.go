//go:build windows

package localtools

import (
	"errors"
	"path/filepath"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	"golang.org/x/sys/windows/registry"
)

// InstallNativeMessagingHost stages the Native Messaging host binary outside
// the application install directory under LocalAppData, writes the manifest,
// and registers HKCU keys for Chrome and Edge on Windows.
func InstallNativeMessagingHost(homeDir, executable string, env []string) error {
	if executable == "" {
		return nil
	}
	base := environmentValue(env, "LOCALAPPDATA")
	if base == "" && homeDir != "" {
		base = filepath.Join(homeDir, "AppData", "Local")
	}
	if base == "" {
		return nil
	}
	dir := filepath.Join(base, "Linger", "NativeMessagingHosts")
	if err := privatefs.EnsureDir(dir); err != nil {
		return err
	}
	stagedExecutable, err := stageWindowsNativeHostExecutable(dir, executable)
	if err != nil {
		return err
	}
	manifest, err := buildNativeMessagingManifest(stagedExecutable)
	if err != nil {
		return err
	}
	manifestPath := filepath.Join(dir, NativeMessagingHostName+".json")
	if err := privatefs.WriteFile(manifestPath, append(manifest, '\n'), false); err != nil {
		return err
	}
	var errs []error
	for _, keyPath := range []string{
		`Software\Google\Chrome\NativeMessagingHosts\` + NativeMessagingHostName,
		`Software\Microsoft\Edge\NativeMessagingHosts\` + NativeMessagingHostName,
		`Software\Chromium\NativeMessagingHosts\` + NativeMessagingHostName,
	} {
		key, _, createErr := registry.CreateKey(registry.CURRENT_USER, keyPath, registry.SET_VALUE)
		if createErr != nil {
			errs = append(errs, createErr)
			continue
		}
		if setErr := key.SetStringValue("", manifestPath); setErr != nil {
			errs = append(errs, setErr)
		}
		if closeErr := key.Close(); closeErr != nil {
			errs = append(errs, closeErr)
		}
	}
	return errors.Join(errs...)
}
