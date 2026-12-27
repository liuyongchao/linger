//go:build windows

package winupdate

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWinUpdateRestartManagerHelperHoldFile(t *testing.T) {
	target := os.Getenv("GO_WANT_WINUPDATE_HOLD_FILE")
	if target == "" {
		return
	}
	f, err := os.OpenFile(target, os.O_RDWR, 0)
	if err != nil {
		os.Exit(2)
	}
	defer f.Close()
	readyFile := os.Getenv("GO_WANT_WINUPDATE_HOLD_READY")
	if readyFile != "" {
		_ = os.WriteFile(readyFile, []byte("ready"), 0o600)
	}
	time.Sleep(15 * time.Second)
	os.Exit(0)
}

func TestFindLockingProcessesDetectsRealFileHolder(t *testing.T) {
	dir := t.TempDir()
	lockedFile := filepath.Join(dir, "locked.dat")
	readyFile := filepath.Join(dir, "ready.flag")
	if err := os.WriteFile(lockedFile, []byte("held"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestWinUpdateRestartManagerHelperHoldFile$")
	cmd.Env = append(os.Environ(),
		"GO_WANT_WINUPDATE_HOLD_FILE="+lockedFile,
		"GO_WANT_WINUPDATE_HOLD_READY="+readyFile,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start file holder helper: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatalf("holder helper never signaled ready: %v", err)
	}

	holders, err := FindLockingProcesses([]string{lockedFile})
	if err != nil {
		t.Fatalf("FindLockingProcesses failed: %v", err)
	}
	found := false
	for _, proc := range holders {
		if proc.PID == uint32(cmd.Process.Pid) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected holder PID %d in Restart Manager results, got %+v", cmd.Process.Pid, holders)
	}
}

func TestApplyLogsRestartManagerHoldersOnRename1Failure(t *testing.T) {
	_, installDir, _, stagedDir := setupDirs(t, true)
	logPath := filepath.Join(t.TempDir(), "update-apply-0.17.0.log")

	deps := defaultApplyDeps()
	deps.rename1Timeout = 120 * time.Millisecond
	deps.retryInterval = 20 * time.Millisecond
	deps.relaunchFn = func(_, _ string) error { return nil }
	deps.renameFn = func(_, _ string) error {
		return errors.New("Access is denied.")
	}
	var probed []string
	deps.findLockingProcessesFn = func(paths []string) ([]LockingProcess, error) {
		probed = append([]string(nil), paths...)
		return []LockingProcess{
			{PID: 7777, AppName: "Google Chrome", AppType: "main_window"},
		}, nil
	}

	err := apply(context.Background(), Request{
		InstallDir:   installDir,
		StagedDir:    stagedDir,
		Version:      "0.17.0",
		SkipRegistry: true,
		Relaunch:     boolPtr(false),
		LogPath:      logPath,
	}, deps)
	if err == nil {
		t.Fatal("expected rename1 failure")
	}
	if len(probed) == 0 {
		t.Fatal("expected Restart Manager to probe files in installDir on rename1 failure")
	}
	logBytes, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read apply log: %v", readErr)
	}
	if !strings.Contains(string(logBytes), `rename1 locking processes`) || !strings.Contains(string(logBytes), `pid=7777 app="Google Chrome"`) {
		t.Fatalf("expected Restart Manager details in log, got:\n%s", string(logBytes))
	}
}
