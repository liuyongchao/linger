package localtools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStageWindowsNativeHostExecutableCopiesOutsideInstallDirAndReusesDigest(t *testing.T) {
	installDir := filepath.Join(t.TempDir(), "Programs", "Linger", "resources", "cli")
	if err := os.MkdirAll(installDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sourceExe := filepath.Join(installDir, "linger-computer.exe")
	v1Bytes := []byte("MZ-native-host-binary-v1")
	if err := os.WriteFile(sourceExe, v1Bytes, 0o700); err != nil {
		t.Fatal(err)
	}

	hostDir := filepath.Join(t.TempDir(), "LocalAppData", "Linger", "NativeMessagingHosts")
	staged1, err := stageWindowsNativeHostExecutable(hostDir, sourceExe)
	if err != nil {
		t.Fatalf("stageWindowsNativeHostExecutable v1 failed: %v", err)
	}
	if !strings.HasPrefix(staged1, filepath.Join(hostDir, "bin")+string(os.PathSeparator)) {
		t.Fatalf("staged path %q is not under %s/bin", staged1, hostDir)
	}
	if strings.HasPrefix(strings.ToLower(staged1), strings.ToLower(installDir)) {
		t.Fatalf("staged path %q must not live inside installDir %q", staged1, installDir)
	}
	gotBytes, err := os.ReadFile(staged1)
	if err != nil || string(gotBytes) != string(v1Bytes) {
		t.Fatalf("staged content = %q (err=%v), want %q", string(gotBytes), err, string(v1Bytes))
	}

	// Re-staging identical bytes reuses the existing content-addressed binary.
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(staged1, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	staged1Again, err := stageWindowsNativeHostExecutable(hostDir, sourceExe)
	if err != nil {
		t.Fatalf("re-stage identical bytes failed: %v", err)
	}
	if staged1Again != staged1 {
		t.Fatalf("expected identical staged path %q, got %q", staged1, staged1Again)
	}
	info, err := os.Stat(staged1Again)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(oldTime) {
		t.Fatalf("expected identical staged binary to be reused without rewriting; modTime changed from %v to %v", oldTime, info.ModTime())
	}

	// Leave a stale temp file beside staged1 to verify GC.
	staleTmp := filepath.Join(hostDir, "bin", ".linger-native-host-deadbeef-old.tmp")
	if err := os.WriteFile(staleTmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleTime := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(staleTmp, staleTime, staleTime); err != nil {
		t.Fatal(err)
	}

	// Updating the source binary writes a new content-addressed copy and prunes old unlocked copies.
	v2Bytes := []byte("MZ-native-host-binary-v2-updated")
	if err := os.WriteFile(sourceExe, v2Bytes, 0o700); err != nil {
		t.Fatal(err)
	}
	staged2, err := stageWindowsNativeHostExecutable(hostDir, sourceExe)
	if err != nil {
		t.Fatalf("stageWindowsNativeHostExecutable v2 failed: %v", err)
	}
	if staged2 == staged1 {
		t.Fatalf("expected distinct content-addressed path for updated binary, both were %q", staged2)
	}
	if _, err := os.Stat(staged1); !os.IsNotExist(err) {
		t.Fatalf("expected old unlocked binary %q to be pruned, stat err=%v", staged1, err)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("expected stale temp file %q to be pruned, stat err=%v", staleTmp, err)
	}
}

func TestStageWindowsNativeHostExecutableRejectsMissingOrEmptySource(t *testing.T) {
	hostDir := t.TempDir()
	if _, err := stageWindowsNativeHostExecutable(hostDir, filepath.Join(t.TempDir(), "missing.exe")); err == nil {
		t.Fatal("expected error for missing source executable")
	}
	empty := filepath.Join(t.TempDir(), "empty.exe")
	if err := os.WriteFile(empty, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := stageWindowsNativeHostExecutable(hostDir, empty); err == nil {
		t.Fatal("expected error for empty source executable")
	}
}
