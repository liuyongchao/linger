package winupdate

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// LockingProcess identifies one process reported by Windows Restart Manager as
// holding an open handle to a file blocking an update operation.
type LockingProcess struct {
	PID         uint32 `json:"pid"`
	AppName     string `json:"appName,omitempty"`
	ServiceName string `json:"serviceName,omitempty"`
	AppType     string `json:"appType,omitempty"`
}

const defaultMaxLockProbeFiles = 64

var priorityLockProbeRelPaths = []string{
	"Linger.exe",
	"Uninstall Linger.exe",
	filepath.Join("resources", "computer", "linger-computer-daemon.exe"),
	filepath.Join("resources", "cli", "linger-computer.exe"),
	filepath.Join("resources", "cli", "computer-tools", "cua", "cua-driver.exe"),
	filepath.Join("resources", "cli", "computer-tools", "bin", "pi.exe"),
	filepath.Join("resources", "runtime", "bin", "node.exe"),
	filepath.Join("resources", "runtime", "pwsh", "pwsh.exe"),
	filepath.Join("resources", "runtime", "git-bash", "bin", "bash.exe"),
}

// collectLockProbeFiles gathers existing regular files under rootDir that are
// most likely to hold handles blocking directory operations, bounded to
// maxFiles so Restart Manager queries stay fast and predictable.
func collectLockProbeFiles(rootDir string, maxFiles int) []string {
	if strings.TrimSpace(rootDir) == "" {
		return nil
	}
	if maxFiles <= 0 {
		maxFiles = defaultMaxLockProbeFiles
	}
	seen := make(map[string]struct{}, maxFiles)
	files := make([]string, 0, maxFiles)
	addFile := func(candidate string) bool {
		if len(files) >= maxFiles {
			return false
		}
		clean := filepath.Clean(candidate)
		key := strings.ToLower(clean)
		if _, dup := seen[key]; dup {
			return true
		}
		info, err := os.Lstat(clean)
		if err != nil || !info.Mode().IsRegular() {
			return true
		}
		seen[key] = struct{}{}
		files = append(files, clean)
		return len(files) < maxFiles
	}

	for _, rel := range priorityLockProbeRelPaths {
		if !addFile(filepath.Join(rootDir, rel)) {
			return files
		}
	}

	// Scan remaining executables, libraries, and Chromium resource packs.
	var extra []string
	_ = filepath.WalkDir(rootDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		switch ext {
		case ".exe", ".dll", ".pak", ".bin", ".node", ".dat":
			extra = append(extra, path)
		}
		return nil
	})
	sort.Strings(extra)
	for _, path := range extra {
		if !addFile(path) {
			break
		}
	}
	return files
}

// FormatLockingProcesses renders a compact single-line summary for diagnostic logs.
func FormatLockingProcesses(processes []LockingProcess) string {
	if len(processes) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(processes))
	for _, proc := range processes {
		label := strings.TrimSpace(proc.AppName)
		if label == "" {
			label = "unknown"
		}
		entry := fmt.Sprintf("pid=%d app=%q", proc.PID, label)
		if svc := strings.TrimSpace(proc.ServiceName); svc != "" {
			entry += fmt.Sprintf(" service=%q", svc)
		}
		if kind := strings.TrimSpace(proc.AppType); kind != "" {
			entry += fmt.Sprintf(" type=%s", kind)
		}
		parts = append(parts, entry)
	}
	return strings.Join(parts, ", ")
}

func rmAppTypeName(appType uint32) string {
	switch appType {
	case 1:
		return "main_window"
	case 2:
		return "other_window"
	case 3:
		return "service"
	case 4:
		return "explorer"
	case 5:
		return "console"
	case 1000:
		return "critical"
	default:
		return "unknown"
	}
}
