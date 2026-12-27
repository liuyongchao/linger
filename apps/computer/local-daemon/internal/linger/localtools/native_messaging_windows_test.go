//go:build windows

package localtools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallNativeMessagingHostStagesBinaryOutsideInstallDir(t *testing.T) {
	root := t.TempDir()
	installDir := filepath.Join(root, "Programs", "Linger", "resources", "cli")
	if err := os.MkdirAll(installDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sourceExe := filepath.Join(installDir, "linger-computer.exe")
	if err := os.WriteFile(sourceExe, []byte("MZ-win-native-host-v1"), 0o700); err != nil {
		t.Fatal(err)
	}

	localAppData := filepath.Join(root, "LocalAppData")
	env := []string{"LOCALAPPDATA=" + localAppData}

	// Hold an earlier staged binary open to prove version rotation succeeds
	// while a running browser still locks the previous host binary.
	hostDir := filepath.Join(localAppData, "Linger", "NativeMessagingHosts")
	v1Staged, err := stageWindowsNativeHostExecutable(hostDir, sourceExe)
	if err != nil {
		t.Fatalf("pre-stage v1 failed: %v", err)
	}
	held, err := os.Open(v1Staged)
	if err != nil {
		t.Fatalf("open v1 staged binary: %v", err)
	}
	defer held.Close()

	if err := os.WriteFile(sourceExe, []byte("MZ-win-native-host-v2"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := InstallNativeMessagingHost(root, sourceExe, env); err != nil {
		t.Fatalf("InstallNativeMessagingHost failed while previous host binary was locked: %v", err)
	}

	manifestPath := filepath.Join(hostDir, NativeMessagingHostName+".json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest %s: %v", manifestPath, err)
	}
	var manifest nativeMessagingManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if strings.HasPrefix(strings.ToLower(manifest.Path), strings.ToLower(installDir)) {
		t.Fatalf("manifest path %q must not point inside installDir %q", manifest.Path, installDir)
	}
	wantPrefix := strings.ToLower(filepath.Join(hostDir, "bin") + string(os.PathSeparator))
	if !strings.HasPrefix(strings.ToLower(manifest.Path), wantPrefix) {
		t.Fatalf("manifest path %q does not live under %q", manifest.Path, wantPrefix)
	}
	if strings.EqualFold(manifest.Path, v1Staged) {
		t.Fatalf("manifest path %q should have rotated away from locked v1 %q", manifest.Path, v1Staged)
	}
}
