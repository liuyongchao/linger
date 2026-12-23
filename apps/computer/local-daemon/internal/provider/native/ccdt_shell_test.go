package native

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCCDTShellBridgeWritesTeamHubWrappers(t *testing.T) {
	cli := t.TempDir()
	name := "teamhub"
	if runtime.GOOS == "windows" {
		name = "teamhub.exe"
	}
	executable := filepath.Join(cli, name)
	if err := os.WriteFile(executable, []byte("cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	env := map[string]string{
		"TEAMHUB_CONFIG":  filepath.Join(t.TempDir(), "it's config.json"),
		"TEAMHUB_PROFILE": "runtime",
		"PATH":            cli + string(os.PathListSeparator) + os.Getenv("PATH"),
		"SECRET_TOKEN":    "must-not-appear",
	}
	note, err := ccdtShellBridge(root, env)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(note, "teamhub") || !strings.Contains(note, "<linger-computer>") {
		t.Fatalf("note = %q", note)
	}
	dirs, _ := os.ReadDir(root)
	if len(dirs) != 1 {
		t.Fatalf("wrapper directories = %d, want 1", len(dirs))
	}
	scripts := []string{"teamhub"}
	if runtime.GOOS == "windows" {
		scripts = append(scripts, "teamhub.ps1")
	}
	for _, script := range scripts {
		content, err := os.ReadFile(filepath.Join(root, dirs[0].Name(), script))
		if err != nil {
			t.Fatal(err)
		}
		text := string(content)
		if strings.Contains(text, "must-not-appear") {
			t.Fatalf("%s carries an unrelated variable", script)
		}
		if !strings.Contains(text, "TEAMHUB_PROFILE") || !strings.Contains(text, "runtime") {
			t.Fatalf("%s misses the profile:\n%s", script, text)
		}
	}
	// The same Context reuses its wrappers.
	if _, err := ccdtShellBridge(root, env); err != nil {
		t.Fatal(err)
	}
	if dirs, _ = os.ReadDir(root); len(dirs) != 1 {
		t.Fatalf("wrapper directories after rerun = %d, want 1", len(dirs))
	}
}

func TestCCDTShellBridgeWithoutTeamHubCLI(t *testing.T) {
	root := t.TempDir()
	note, err := ccdtShellBridge(root, map[string]string{"PATH": t.TempDir()})
	if err != nil || note != "" {
		t.Fatalf("note = %q, err = %v", note, err)
	}
	if dirs, _ := os.ReadDir(root); len(dirs) != 0 {
		t.Fatalf("wrote %d directories without a TeamHub CLI", len(dirs))
	}
}
