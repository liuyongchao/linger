package workspace

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
)

func TestFreeHandHomesKeepScopeClaimsAndAccountSeparate(t *testing.T) {
	root := t.TempDir()
	if FreeHandAccountHome("") != "" || FreeHandAccountHome("relative") != "" {
		t.Fatal("invalid account root accepted")
	}
	account := FreeHandAccountHome(root)
	identity := RuntimeHomeIdentity{TenantID: "tenant", OwnerActorID: "owner", AgentID: "agent", ScopeID: "scope", ProviderType: "freehand"}
	home, err := PrepareFreeHandRuntimeHome(t.Context(), root, identity)
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	if home.Path == account {
		t.Fatal("account replaced scope lease")
	}
	if _, err := PrepareFreeHandRuntimeHome(t.Context(), root, identity); !errors.Is(err, ErrRuntimeHomeInUse) {
		t.Fatalf("concurrent scope lease: %v", err)
	}
	identity.ScopeID = "another"
	other, err := PrepareFreeHandRuntimeHome(t.Context(), root, identity)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	binding := FreeHandSession{ID: "owned-session", Directory: root, Configuration: "digest"}
	if err := SaveFreeHandSession(home.Path, binding); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFreeHandSession(other.Path, binding.ID); err == nil {
		t.Fatal("session crossed scope boundary")
	}
	if _, err := LoadFreeHandSession(home.Path, "../owned-session"); err == nil {
		t.Fatal("session traversal accepted")
	}
	loaded, err := LoadFreeHandSession(home.Path, binding.ID)
	if err != nil || loaded != binding {
		t.Fatalf("binding: %+v %v", loaded, err)
	}
}

func TestFreeHandProjectSettingsPreserveAccountAndSerialize(t *testing.T) {
	root := t.TempDir()
	home := FreeHandAccountHome(root)
	cwd := filepath.Join(root, "context")
	if err := privatefs.EnsureDir(home); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := privatefs.WriteFile(filepath.Join(home, "config.json"), []byte(`{"model":"selected","provider":"anthropic","hooks":{"post_turn":["notify"]}}`), false); err != nil {
		t.Fatal(err)
	}
	if err := ConfigureFreeHandProject(home, cwd, "stable-hook"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if json.Unmarshal(data, &config) != nil {
		t.Fatal("invalid config")
	}
	if config["model"] != "selected" || config["provider"] != "anthropic" || config["projects"].(map[string]any)[cwd] != "trusted" {
		t.Fatalf("lost account selection: %v", config)
	}
	if config["hooks"].(map[string]any)["post_turn"] == nil {
		t.Fatal("lost account hook")
	}
	lock, ok, err := privatefs.AcquireLock(filepath.Join(home, "config.lock"))
	if err != nil || !ok {
		t.Fatalf("lock: %v", err)
	}
	defer privatefs.ReleaseLock(lock)
	if ConfigureFreeHandProject(home, cwd, "other-hook") == nil {
		t.Fatal("configuration overwrote another writer")
	}
}
