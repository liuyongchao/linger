package runtimesetup

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFreeHandInstallerKeepsStateManaged(t *testing.T) {
	root := t.TempDir()
	parent := map[string]string{"HOME": filepath.Join(root, "personal"), "PATH": "fixture-path", "UV_TOOL_DIR": "personal-tools", "UV_CONFIG_FILE": "personal-config"}
	env := freeHandInstallEnvironment(root, parent)
	for _, key := range []string{"UV_UNMANAGED_INSTALL", "UV_TOOL_DIR", "UV_TOOL_BIN_DIR", "UV_PYTHON_INSTALL_DIR", "UV_PYTHON_BIN_DIR", "UV_CACHE_DIR"} {
		rel, err := filepath.Rel(root, env[key])
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("%s escaped managed root", key)
		}
	}
	if env["UV_NO_MODIFY_PATH"] != "1" || env["UV_NO_CONFIG"] != "1" || env["UV_CONFIG_FILE"] != "" {
		t.Fatal("personal uv configuration remains active")
	}
	if parent["UV_TOOL_DIR"] != "personal-tools" || env["HOME"] != parent["HOME"] {
		t.Fatal("mutated caller environment")
	}
	if !strings.Contains(env["FREEHAND_INSTALL_SPEC"], freeHandReleaseCommit) {
		t.Fatal("unpinned install")
	}
}

func TestFreeHandSetupRefusesWindowsBeforeStarting(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows platform refusal")
	}
	manager := New(Options{InstallRunner: func(context.Context, string, map[string]string, func(int64, int64)) error {
		t.Fatal("installer started")
		return nil
	}})
	defer manager.Close()
	for _, action := range []string{"install", "update", "login"} {
		_, err := manager.Act(context.Background(), ActRequest{Runtime: "freehand", Action: action})
		var setup *SetupError
		if !errors.As(err, &setup) || setup.Code != "RUNTIME_SETUP_UNSUPPORTED" || setup.Retryable {
			t.Fatalf("%s: %v", action, err)
		}
	}
}

func TestFreeHandOAuthURLValidation(t *testing.T) {
	valid := "https://auth.openai.com/oauth/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback"
	if !validAuthURL("freehand", "browser", valid) {
		t.Fatal("official sign-in URL rejected")
	}
	for _, candidate := range []string{"https://example.com/oauth/authorize", "https://auth.openai.com/codex/device", "https://auth.openai.com/oauth/authorize?redirect_uri=https%3A%2F%2Fevil.example"} {
		if validAuthURL("freehand", "browser", candidate) {
			t.Fatalf("unsafe sign-in URL accepted: %s", candidate)
		}
	}
}
