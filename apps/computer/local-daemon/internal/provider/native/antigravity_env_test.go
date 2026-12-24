package native

import (
	"maps"
	"os"
	"slices"
	"testing"
)

func TestAntigravityEnvironmentDefaultsAndPreservesCallerOverride(t *testing.T) {
	if got := AntigravityEnvironment(nil); got[antigravityDisableAutoUpdateKey] != "1" {
		t.Fatalf("AntigravityEnvironment(nil) = %+v, want %s=1", got, antigravityDisableAutoUpdateKey)
	}

	caller := map[string]string{"GEMINI_API_KEY": "key"}
	derived := AntigravityEnvironment(caller)
	if derived[antigravityDisableAutoUpdateKey] != "1" || derived["GEMINI_API_KEY"] != "key" {
		t.Fatalf("derived = %+v, want %s=1 and the caller entries", derived, antigravityDisableAutoUpdateKey)
	}
	if _, mutated := caller[antigravityDisableAutoUpdateKey]; mutated {
		t.Fatal("AntigravityEnvironment mutated caller environment map")
	}

	caseMatch := map[string]string{"agy_cli_disable_auto_update": "0"}
	gotCase := AntigravityEnvironment(caseMatch)
	if gotCase["agy_cli_disable_auto_update"] != "0" || len(gotCase) != 1 {
		t.Fatalf("case-insensitive override = %+v, want single preserved entry", gotCase)
	}
}

func TestAntigravityLaunchDisablesAutoUpdateUnlessOverridden(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, override, want string }{
		{"default", "", "1"},
		{"override", "0", "0"},
	} {
		env := map[string]string{fixtureEnvKey: "agy-auto-update", "FIXTURE_WANT_AUTO_UPDATE_DISABLED": tc.want}
		if tc.override != "" {
			env["AGY_CLI_DISABLE_AUTO_UPDATE"] = tc.override
		}
		original := maps.Clone(env)
		inv := profileInvocation(executable, nil, env)
		before := slices.Clone(inv.Env)
		t.Run("acp/"+tc.name, func(t *testing.T) {
			proc, err := startACP(inv, t.TempDir(), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !proc.stop() || proc.waitErr != nil {
				t.Fatalf("expected AGY_CLI_DISABLE_AUTO_UPDATE=%s in ACP child, got %v", tc.want, proc.waitErr)
			}
		})
		t.Run("print/"+tc.name, func(t *testing.T) {
			proc, err := startAntigravityPrintProcess(inv, t.TempDir(), nil, []string{"--output-format", "stream-json"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !proc.stop() || proc.exitError() != nil {
				t.Fatalf("expected AGY_CLI_DISABLE_AUTO_UPDATE=%s in print child, got %v", tc.want, proc.exitError())
			}
		})
		if !slices.Equal(inv.Env, before) || !maps.Equal(env, original) {
			t.Fatal("Antigravity launch changed the caller environment")
		}
	}
}
