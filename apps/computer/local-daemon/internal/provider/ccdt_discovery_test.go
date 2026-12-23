package provider

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/ccdtlink"
)

func ccdtDiscoveryScript(t *testing.T) map[string]string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "ccdt.mjs")
	if err := os.WriteFile(script, []byte("// fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	node, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{ccdtlink.ScriptEnv: script, ccdtlink.NodeEnv: node}
}

func TestCCDTDiscoveryWithoutTheBundledProgram(t *testing.T) {
	t.Setenv(ccdtlink.ScriptEnv, filepath.Join(t.TempDir(), "missing.mjs"))
	options := DiscoveryOptions{Environment: map[string]string{}}
	diagnostic := diagnoseCCDT(RuntimeDiagnostic{Type: "ccdt", Models: []RuntimeModel{}}, options)
	if diagnostic.Status != "not_installed" || diagnostic.Error == nil || diagnostic.Error.Code != "RUNTIME_NOT_INSTALLED" {
		t.Fatalf("unexpected diagnostic: %+v", diagnostic)
	}
}

func TestCCDTDiscoveryAsksForAConnectionThenReportsItsModels(t *testing.T) {
	env := ccdtDiscoveryScript(t)
	state := t.TempDir()
	manager, err := ccdtlink.Open(state, nil)
	if err != nil {
		t.Fatal(err)
	}
	ccdtlink.SetDefault(manager)
	t.Cleanup(func() { ccdtlink.SetDefault(nil) })
	options := DiscoveryOptions{Environment: env}
	diagnostic := diagnoseCCDT(RuntimeDiagnostic{Type: "ccdt", Models: []RuntimeModel{}}, options)
	if diagnostic.Status != "authentication_required" || diagnostic.Error.Code != "RUNTIME_AUTHENTICATION_REQUIRED" {
		t.Fatalf("unconfigured: %+v", diagnostic)
	}
	saved := `{"revision":1,"server_url":"wss://example.test:8787","fingerprint":"AA","state":"ready","checked_at":"2026-12-20T00:00:00Z","version":"0.3.30","models":[{"id":"default","label":"Default","allowed_reasoning_effort":["low","high"],"is_default":true,"link":"subscription"},{"id":"haiku","label":"Haiku","allowed_reasoning_effort":[]}]}`
	if err := os.WriteFile(filepath.Join(state, "ccdt", "status.json"), []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	manager, err = ccdtlink.Open(state, nil)
	if err != nil {
		t.Fatal(err)
	}
	ccdtlink.SetDefault(manager)
	diagnostic = diagnoseCCDT(RuntimeDiagnostic{Type: "ccdt", Models: []RuntimeModel{}}, options)
	if diagnostic.Status != "ready" || diagnostic.Version != "0.3.30" || len(diagnostic.Models) != 2 ||
		!diagnostic.Models[0].IsDefault || len(diagnostic.Models[0].AllowedReasoningEffort) != 2 || diagnostic.Models[1].AllowedReasoningEffort == nil {
		t.Fatalf("configured: %+v", diagnostic)
	}
}
