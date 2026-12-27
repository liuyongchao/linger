package provider

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func writeTestExecutable(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestResolveHarnessPathsDiscoversHarnessToolsAndVersionOrder(t *testing.T) {
	home := t.TempDir()
	stateDir := filepath.Join(home, "runtime", "localmodels", "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	harness := HarnessRoot(stateDir)
	piName := executableNames("pi")[0]

	writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "0.9.0", piName))
	piTen := writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "0.10.0", piName))
	writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "staging", piName))
	if err := os.MkdirAll(filepath.Join(harness, "tools", "pi", "99.0.0"), 0o700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		nonExecDir := filepath.Join(harness, "tools", "pi", "1.0.0")
		if err := os.MkdirAll(nonExecDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nonExecDir, piName), []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	got := ResolveHarnessPaths(harness, "")
	if got["pi"] != piTen {
		t.Fatalf("ResolveHarnessPaths tools/pi = %q, want %q", got["pi"], piTen)
	}

	piOneOneRC := writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "1.1.0-rc.1", piName))
	if got := ResolveHarnessPaths(harness, ""); got["pi"] != piOneOneRC {
		t.Fatalf("ResolveHarnessPaths prerelease = %q, want %q", got["pi"], piOneOneRC)
	}
	piOneOne := writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "1.1.0", piName))
	if got := ResolveHarnessPaths(harness, ""); got["pi"] != piOneOne {
		t.Fatalf("ResolveHarnessPaths release = %q, want %q", got["pi"], piOneOne)
	}

	codexName := executableNames("codex")[0]
	writeTestExecutable(t, filepath.Join(harness, "tools", "codex", "2.0.0", codexName))
	binCodex := writeTestExecutable(t, filepath.Join(harness, "bin", codexName))
	if got := ResolveHarnessPaths(harness, ""); got["codex"] != binCodex {
		t.Fatalf("ResolveHarnessPaths bin/codex = %q, want %q", got["codex"], binCodex)
	}

	customPi := writeTestExecutable(t, filepath.Join(t.TempDir(), piName))
	if got := ResolveRuntimePaths(map[string]string{"pi": customPi}, nil, stateDir, "").Configured; got["pi"] != customPi {
		t.Fatalf("ResolveHarnessPaths overwrote existing configured pi: %q", got["pi"])
	}
	if got := ResolveRuntimePaths(map[string]string{"pi": filepath.Join(t.TempDir(), "missing", piName)}, nil, stateDir, "").Managed; got["pi"] != piOneOne {
		t.Fatalf("ResolveHarnessPaths did not replace missing configured pi: %q, want %q", got["pi"], piOneOne)
	}
}

func TestResolveRuntimePathsWithBundledRespectsBundledPiVersion(t *testing.T) {
	home := t.TempDir()
	stateDir := filepath.Join(home, "runtime", "localmodels", "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	harness := HarnessRoot(stateDir)
	piName := executableNames("pi")[0]

	legacyPi := writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "1.2.0", piName))
	equalPi := writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "1.5.2", piName))
	binHarnessPi := writeTestExecutable(t, filepath.Join(harness, "bin", piName))
	bundledWrapperPi := writeTestExecutable(t, filepath.Join(home, "runtime", "bundled-pi", "bin", piName))

	saved := map[string]string{"pi": legacyPi}
	got := ResolveRuntimePaths(nil, saved, stateDir, "1.5.2")
	if got.Configured["pi"] != "" || got.Managed["pi"] != "" {
		t.Fatalf("legacy/equal harness pi resolved despite bundled 1.5.2: %+v", got)
	}
	for _, staleConfigured := range []string{legacyPi, equalPi, binHarnessPi, bundledWrapperPi} {
		got = ResolveRuntimePaths(map[string]string{"pi": staleConfigured}, saved, stateDir, "1.5.2")
		if got.Configured["pi"] != "" || got.Managed["pi"] != "" {
			t.Fatalf("configured %q leaked into layers despite bundled 1.5.2: %+v", staleConfigured, got)
		}
	}

	appBundledPi := writeTestExecutable(t, filepath.Join(t.TempDir(), "resources", "cli", "computer-tools", "bin", piName))
	saved = map[string]string{"pi": appBundledPi}
	got = ResolveRuntimePaths(map[string]string{"pi": appBundledPi}, saved, stateDir, "1.5.2", appBundledPi)
	if got.Configured["pi"] != "" || got.Managed["pi"] != "" {
		t.Fatalf("app-bundled pi leaked into layers despite bundledPiPaths: %+v", got)
	}

	userPi := writeTestExecutable(t, filepath.Join(t.TempDir(), piName))
	saved = map[string]string{"pi": userPi}
	got = ResolveRuntimePaths(nil, saved, stateDir, "1.5.2")
	if got.Configured["pi"] != "" || got.Managed["pi"] != "" {
		t.Fatalf("user pi in model-source.json must be ignored, got %+v", got)
	}

	newerPi := writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "1.6.0", piName))
	saved = map[string]string{"pi": legacyPi}
	got = ResolveRuntimePaths(nil, saved, stateDir, "1.5.2")
	if got.Configured["pi"] != "" || got.Managed["pi"] != newerPi {
		t.Fatalf("newer harness pi = %+v, want Managed[pi]=%q", got, newerPi)
	}

	for _, tc := range []struct {
		exe, bundled, want string
	}{
		{"", "1.5.2", ""},
		{legacyPi, "1.5.2", ""},
		{equalPi, "1.5.2", ""},
		{binHarnessPi, "1.5.2", ""},
		{newerPi, "1.5.2", newerPi},
		{legacyPi, "", legacyPi},
		{userPi, "1.5.2", userPi},
	} {
		if filtered := isSupersededHarnessPiPath(tc.exe, harness, tc.bundled); filtered != (tc.exe != tc.want) {
			t.Fatalf("unexpected Pi path decision for %q with bundle %q", tc.exe, tc.bundled)
		}
	}
}

func TestResolveRuntimePathsPlacesHarnessSubscriptionRuntimesInManagedLayer(t *testing.T) {
	home := t.TempDir()
	stateDir := filepath.Join(home, "runtime", "localmodels", "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	harness := HarnessRoot(stateDir)
	codexName := executableNames("codex")[0]
	claudeName := executableNames("claude")[0]
	agyName := executableNames("agy")[0]

	nestedCodex := writeTestExecutable(t, filepath.Join(harness, "tools", "codex", "0.171.0", "package", "vendor", "aarch64-apple-darwin", "bin", codexName))
	harnessClaude := writeTestExecutable(t, filepath.Join(harness, "tools", "claude", "2.1.326", claudeName))
	harnessAgy := writeTestExecutable(t, filepath.Join(harness, "tools", "antigravity", "1.5.20", agyName))

	layers := ResolveRuntimePaths(nil, nil, stateDir, "1.5.2")
	if layers.Configured["codex"] != "" || layers.Managed["codex"] != nestedCodex {
		t.Fatalf("codex layers = %+v, want Managed[codex]=%q and empty Configured", layers, nestedCodex)
	}
	if layers.Configured["claude"] != "" || layers.Managed["claude"] != harnessClaude {
		t.Fatalf("claude layers = %+v, want Managed[claude]=%q and empty Configured", layers, harnessClaude)
	}
	if layers.Configured["antigravity"] != "" || layers.Managed["antigravity"] != harnessAgy {
		t.Fatalf("antigravity layers = %+v, want Managed[antigravity]=%q and empty Configured", layers, harnessAgy)
	}

	// Harness paths passed via configured config are demoted to Managed so user PATH upgrades win.
	demoted := ResolveRuntimePaths(map[string]string{
		"codex":       nestedCodex,
		"claude":      harnessClaude,
		"antigravity": harnessAgy,
	}, nil, stateDir, "1.5.2")
	if demoted.Configured["codex"] != "" || demoted.Managed["codex"] != nestedCodex {
		t.Fatalf("demoted codex = %+v", demoted)
	}
	if demoted.Configured["antigravity"] != "" || demoted.Managed["antigravity"] != harnessAgy {
		t.Fatalf("demoted antigravity = %+v", demoted)
	}

	// Explicit user paths outside harness stay in Configured.
	customCodex := writeTestExecutable(t, filepath.Join(t.TempDir(), codexName))
	explicit := ResolveRuntimePaths(map[string]string{"codex": customCodex}, nil, stateDir, "1.5.2")
	if explicit.Configured["codex"] != customCodex || explicit.Managed["codex"] != nestedCodex {
		t.Fatalf("explicit codex layers = %+v", explicit)
	}

	// Upgrading a harness runtime installs a newer version directory while leaving
	// the older version executable on disk; persisted older harness paths in
	// computer.json or model-source.json must NOT pin the older version.
	upgradedCodex := writeTestExecutable(t, filepath.Join(harness, "tools", "codex", "0.172.0", "package", "vendor", "aarch64-apple-darwin", "bin", codexName))
	afterUpgrade := ResolveRuntimePaths(map[string]string{"codex": nestedCodex}, map[string]string{"codex": nestedCodex}, stateDir, "1.5.2")
	if afterUpgrade.Configured["codex"] != "" || afterUpgrade.Managed["codex"] != upgradedCodex {
		t.Fatalf("after upgrade layers = %+v, want Managed[codex]=%q", afterUpgrade, upgradedCodex)
	}
}
