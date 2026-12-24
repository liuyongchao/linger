package native

import (
	"maps"
	"os"
	"slices"
	"testing"
)

func TestAntigravityEnvironmentDefaultsAndPreservesCallerOverride(t *testing.T) {
	if got := AntigravityEnvironment(nil); got[antigravityDisableAutoUpdateKey] != "true" {
		t.Fatalf("AntigravityEnvironment(nil) = %+v, want %s=true", got, antigravityDisableAutoUpdateKey)
	}

	caller := map[string]string{"GEMINI_API_KEY": "key"}
	derived := AntigravityEnvironment(caller)
	if derived[antigravityDisableAutoUpdateKey] != "true" || derived["GEMINI_API_KEY"] != "key" {
		t.Fatalf("derived = %+v, want %s=true and the caller entries", derived, antigravityDisableAutoUpdateKey)
	}
	if _, mutated := caller[antigravityDisableAutoUpdateKey]; mutated {
		t.Fatal("AntigravityEnvironment mutated caller environment map")
	}

	for _, tc := range []struct{ key, value string }{
		{antigravityDisableAutoUpdateKey, "false"},
		{antigravityDisableAutoUpdateKey, "0"},
		{"agy_cli_disable_auto_update", "false"},
	} {
		input := map[string]string{tc.key: tc.value}
		got := AntigravityEnvironment(input)
		if got[tc.key] != tc.value || len(got) != 1 {
			t.Fatalf("override %s=%s -> %+v, want single preserved entry", tc.key, tc.value, got)
		}
	}
}

func TestAntigravityInvocationDefaultsAndPreservesCallerOverride(t *testing.T) {
	inv := Invocation{Program: "agy", Env: []string{"GEMINI_API_KEY=key"}}
	derived := AntigravityInvocation(inv)
	if !slices.Contains(derived.Env, antigravityDisableAutoUpdateKey+"=true") || !slices.Contains(derived.Env, "GEMINI_API_KEY=key") {
		t.Fatalf("derived Env = %q, want default and caller entry", derived.Env)
	}
	if len(inv.Env) != 1 {
		t.Fatal("AntigravityInvocation mutated caller Env slice")
	}

	for _, entry := range []string{
		antigravityDisableAutoUpdateKey + "=false",
		antigravityDisableAutoUpdateKey + "=0",
		"agy_cli_disable_auto_update=false",
	} {
		override := Invocation{Program: "agy", Env: []string{entry}}
		gotOverride := AntigravityInvocation(override)
		if !slices.Equal(gotOverride.Env, []string{entry}) {
			t.Fatalf("override %q -> Env = %q", entry, gotOverride.Env)
		}
	}

	t.Setenv("LINGER_TEST_AGY_INV_INHERIT", "kept")
	t.Setenv(antigravityDisableAutoUpdateKey, "")
	if err := os.Unsetenv(antigravityDisableAutoUpdateKey); err != nil {
		t.Fatal(err)
	}
	inherited := AntigravityInvocation(Invocation{Program: "agy"})
	if !slices.Contains(inherited.Env, antigravityDisableAutoUpdateKey+"=true") || !slices.Contains(inherited.Env, "LINGER_TEST_AGY_INV_INHERIT=kept") {
		t.Fatalf("nil Env did not preserve inherited env and add default: %q", inherited.Env)
	}
}

func TestAntigravityLaunchDisablesAutoUpdateUnlessOverridden(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, override, want string }{
		{"default", "", "true"},
		{"override-false", "false", "false"},
		{"override-zero", "0", "0"},
	} {
		env := map[string]string{fixtureEnvKey: "agy-auto-update", "FIXTURE_WANT_AUTO_UPDATE_DISABLED": tc.want}
		if tc.override != "" {
			env["AGY_CLI_DISABLE_AUTO_UPDATE"] = tc.override
		}
		original := maps.Clone(env)
		inv := profileInvocation(executable, nil, env)
		before := slices.Clone(inv.Env)
		t.Run("acp/"+tc.name, func(t *testing.T) {
			proc, err := startACPProcess(inv, []string{"acp"}, t.TempDir(), "antigravity", "Antigravity", "", nil, nil)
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
	t.Run("acp/non-antigravity", func(t *testing.T) {
		inv := profileInvocation(executable, nil, map[string]string{
			fixtureEnvKey:                       "agy-auto-update",
			"FIXTURE_WANT_AUTO_UPDATE_DISABLED": "",
		})
		proc, err := startACPProcess(inv, []string{"acp"}, t.TempDir(), "other", "Other", "", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !proc.stop() || proc.waitErr != nil {
			t.Fatalf("expected non-antigravity ACP child not to set AGY_CLI_DISABLE_AUTO_UPDATE, got %v", proc.waitErr)
		}
	})
}
