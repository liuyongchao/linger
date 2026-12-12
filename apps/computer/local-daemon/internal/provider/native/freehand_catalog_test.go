package native

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFreeHandConfigurationUsesSelectedProvider(t *testing.T) {
	for _, test := range []struct {
		name, config, auth string
		ready              bool
	}{
		{"signed out", `{}`, `{}`, false},
		{"plan", `{}`, `{"active":"owner","accounts":{"owner":{"refresh_token":"fixture","plan_usage":true}}}`, true},
		{"wrong account", `{}`, `{"active":"other","accounts":{"owner":{"refresh_token":"fixture","plan_usage":true}}}`, false},
		{"plan not granted", `{}`, `{"active":"owner","accounts":{"owner":{"refresh_token":"fixture","plan_usage":false}}}`, false},
		{"wrong provider", `{"provider":"anthropic"}`, `{"api_keys":{"OPENAI_API_KEY":"fixture"}}`, false},
		{"anthropic", `{"provider":"anthropic"}`, `{"api_keys":{"ANTHROPIC_API_KEY":"fixture"}}`, true},
		{"explicit plan", `{"auth":"chatgpt"}`, `{"api_keys":{"OPENAI_API_KEY":"fixture"}}`, false},
		{"custom endpoint", `{"api_base":"http://127.0.0.1:12345/v1","auth":"none"}`, `{}`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			for name, value := range map[string]string{"config.json": test.config, "auth.json": test.auth} {
				if err := os.WriteFile(filepath.Join(home, name), []byte(value), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			catalog, ready, err := ProbeFreeHandConfiguration(map[string]string{"FREEHAND_HOME": home})
			if err != nil || ready != test.ready {
				t.Fatalf("ready=%v err=%v", ready, err)
			}
			if len(catalog.Models) != 1 || catalog.Models[0].ID != "freehand-default" || !catalog.Models[0].Default {
				t.Fatalf("catalog=%+v", catalog)
			}
		})
	}
}

func TestFreeHandConfigurationFailsClosed(t *testing.T) {
	if _, _, err := ProbeFreeHandConfiguration(nil); err == nil {
		t.Fatal("accepted personal default home")
	}
	home := t.TempDir()
	for _, config := range []string{`null`, `[]`, `{`, `{"provider":"unknown"}`, `{"provider":"copilot"}`} {
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ready, err := ProbeFreeHandConfiguration(map[string]string{"FREEHAND_HOME": home}); err == nil || ready {
			t.Fatalf("accepted config %s", config)
		}
	}
}
