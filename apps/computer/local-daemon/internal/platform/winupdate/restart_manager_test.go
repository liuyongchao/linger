package winupdate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollectLockProbeFilesPrioritizesCoreExecutablesAndBoundsCount(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel string) string {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return full
	}

	exe := mustWrite("Linger.exe")
	daemon := mustWrite(filepath.Join("resources", "computer", "linger-computer-daemon.exe"))
	nativeHost := mustWrite(filepath.Join("resources", "cli", "linger-computer.exe"))
	extraDll := mustWrite("ffmpeg.dll")
	ignoredTxt := mustWrite("README.txt")

	files := collectLockProbeFiles(root, 3)
	if len(files) != 3 {
		t.Fatalf("len(files) = %d, want 3 (%v)", len(files), files)
	}
	if files[0] != exe || files[1] != daemon || files[2] != nativeHost {
		t.Fatalf("priority order mismatch: got %v, want [%s %s %s]", files, exe, daemon, nativeHost)
	}

	all := collectLockProbeFiles(root, 16)
	joined := strings.Join(all, "\n")
	if !strings.Contains(joined, extraDll) {
		t.Fatalf("expected %s in probe files: %v", extraDll, all)
	}
	if strings.Contains(joined, ignoredTxt) {
		t.Fatalf("did not expect non-binary %s in probe files: %v", ignoredTxt, all)
	}
}

func TestFormatLockingProcesses(t *testing.T) {
	if got := FormatLockingProcesses(nil); got != "none" {
		t.Fatalf("FormatLockingProcesses(nil) = %q, want none", got)
	}
	got := FormatLockingProcesses([]LockingProcess{
		{PID: 4242, AppName: "Google Chrome", AppType: "main_window"},
		{PID: 9001, AppName: "", ServiceName: "LingerSvc", AppType: "service"},
	})
	want := `pid=4242 app="Google Chrome" type=main_window, pid=9001 app="unknown" service="LingerSvc" type=service`
	if got != want {
		t.Fatalf("FormatLockingProcesses = %q, want %q", got, want)
	}
}
