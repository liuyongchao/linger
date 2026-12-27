package localmodels

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

func writeActiveByokSource(t *testing.T, dir, model string) {
	t.Helper()
	writeModelSourceJSON(t, dir, map[string]any{
		"schema": modelSourceSchema, "mode": "byok", "runtime": "pi",
		"runtime_model": byokPiProviderID + "/" + model,
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(dir)},
	})
}

func TestAutomaticByokWindowRefreshKeepsPinnedWindows(t *testing.T) {
	for _, tc := range []struct {
		name       string
		legacy     bool
		explicit   bool
		wantWindow uint64
	}{
		{"legacy saved window", true, true, 32768},
		{"fresh automatic window", false, false, 65536},
		{"fresh explicit window", false, true, 32768},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, byokCredentialsFileName)
			var refreshing atomic.Bool
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if refreshing.Load() {
					hits.Add(1)
					if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
						t.Errorf("unexpected refresh request %s %s", r.Method, r.URL.Path)
					}
					_, _ = io.WriteString(w, `{"data":[{"id":"demo","max_model_len":65536,"supported_reasoning_efforts":["none","low","high"]}]}`)
					return
				}
				switch r.URL.Path {
				case "/v1/models":
					_, _ = io.WriteString(w, `{"data":[{"id":"demo","max_model_len":32768,"reasoning_efforts":["none","low"]}]}`)
				case "/v1/responses":
					_, _ = io.WriteString(w, `{"output":[]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			checkWindowFlag := func() {
				t.Helper()
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var doc struct {
					Explicit *bool `json:"explicit_context_window"`
				}
				if json.Unmarshal(raw, &doc) != nil || doc.Explicit == nil || *doc.Explicit != tc.explicit {
					t.Fatalf("expected an explicit_context_window boolean of %v", tc.explicit)
				}
			}
			opts := ModelSourceOptions{StateDirectory: dir, HTTPClient: srv.Client()}
			if tc.legacy {
				if err := writePrivateJSON(path, map[string]any{
					"schema": byokCredentialsSchema, "base_url": srv.URL, "path": "/v1",
					"protocol": "openai-responses", "endpoint": "/responses",
					"model_id": "demo", "context_window": 32768,
				}); err != nil {
					t.Fatal(err)
				}
				writeActiveByokSource(t, dir, "demo")
			} else {
				input := &wire.ByokConfigInput{
					BaseURL: srv.URL, Path: "/v1", Protocol: "openai-responses", Endpoint: "/responses", ModelID: "demo",
				}
				if tc.explicit {
					window := uint64(32768)
					input.ContextWindow = &window
				}
				opts.OnApplied = func(context.Context) map[string][]RuntimeModelOption {
					return map[string][]RuntimeModelOption{
						"pi": {{ID: "localmodels-byok/demo", AllowedReasoningEffort: []string{"none", "low"}}},
					}
				}
				ms := NewModelSource(opts)
				status, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "byok", Byok: input})
				ms.Close()
				if err != nil {
					t.Fatal(err)
				}
				if status.ReasoningEffort != "none" {
					t.Fatalf("BYOK default effort = %q, want none", status.ReasoningEffort)
				}
				checkWindowFlag()
				saved, err := LoadByokCredentials(dir)
				if err != nil || saved == nil || saved.ContextWindow != 32768 || !slices.Equal(saved.SupportedEfforts, []string{"none", "low"}) {
					t.Fatalf("initial save lost model metadata, error %v", err)
				}
			}

			refreshing.Store(true)
			var wantEfforts []string
			if !tc.legacy {
				wantEfforts = []string{"none", "low"}
			}
			for range 2 {
				ms := NewModelSource(opts)
				ms.RefreshAutomaticByokWindow(t.Context())
				ms.Close()
				if !tc.legacy {
					checkWindowFlag()
				}
				saved, err := LoadByokCredentials(dir)
				if err != nil || saved == nil {
					t.Fatalf("reload failed, error %v", err)
				}
				if saved.ExplicitContextWindow != tc.explicit || saved.ContextWindow != tc.wantWindow ||
					!slices.Equal(saved.SupportedEfforts, wantEfforts) {
					t.Fatalf("reloaded window %d, explicit %v, efforts %v", saved.ContextWindow, saved.ExplicitContextWindow, saved.SupportedEfforts)
				}
			}
			if tc.explicit {
				if hits.Load() != 0 {
					t.Fatalf("a pinned window sent %d model lists, want none", hits.Load())
				}
				return
			}
			if hits.Load() != 2 {
				t.Fatalf("got %d model lists, want 2", hits.Load())
			}
			piDir := ManagedPiDir(dir)
			model := readRawPiModelJSON(t, piDir, byokPiProviderID)
			levels, _ := model["thinkingLevelMap"].(map[string]any)
			if model["contextWindow"] != float64(tc.wantWindow) || levels["off"] != "none" || levels["low"] != "low" || levels["high"] != nil {
				t.Fatalf("unexpected refreshed Pi model %v", model)
			}
			if got := readManagedPiSettings(piDir).DefaultThinkingLevel; got != "off" {
				t.Fatalf("default thinking level = %q, want off", got)
			}
		})
	}
}

func TestAutomaticByokWindowRecoversBeforePeriodicRefresh(t *testing.T) {
	dir := t.TempDir()
	var lists int
	periodic := false
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if periodic && (r.Method != http.MethodGet || r.URL.Path != "/v1/models") {
			t.Errorf("unexpected periodic request %s %s", r.Method, r.URL.Path)
		}
		body := `{"output":[]}`
		if r.URL.Path == "/v1/models" {
			lists++
			if lists == 1 {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}
			body = `{"data":[{"id":"other/demo","max_model_len":65536},{"id":"demo","max_model_len":8192,"reasoning_efforts":["high"]}]}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	ms := NewModelSource(ModelSourceOptions{StateDirectory: dir, HTTPClient: client})
	defer ms.Close()
	input := &wire.ByokConfigInput{BaseURL: "http://localhost", Path: "/v1", Protocol: "openai-responses", Endpoint: "/responses", ModelID: "demo"}
	if _, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "byok", Byok: input}); err != nil {
		t.Fatal(err)
	}
	if lists != 1 {
		t.Fatalf("initial lookups = %d", lists)
	}
	periodic = true
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := provider.MonitorRuntimeDiagnostics(ctx, provider.RuntimeMonitorOptions{
		RefreshInterval: time.Millisecond, FullRefreshEveryTicks: 1,
		BeforePeriodicRefresh: ms.RefreshAutomaticByokWindow,
		Discover: func(context.Context, provider.DiscoveryOptions) (provider.DiscoveryResult, error) {
			cancel()
			model := readRawPiModelJSON(t, ManagedPiDir(dir), byokPiProviderID)
			if model["contextWindow"] != float64(8192) {
				t.Errorf("profile window = %v", model["contextWindow"])
			}
			return provider.DiscoveryResult{}, nil
		},
		OnChanged: func(provider.DiscoveryResult) error { return nil },
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	saved, err := LoadByokCredentials(dir)
	if err != nil || saved == nil || saved.ContextWindow != 8192 || saved.ExplicitContextWindow || len(saved.SupportedEfforts) != 0 || lists != 2 {
		t.Fatalf("expected only the automatic window to recover, lookups = %d, error %v", lists, err)
	}
}

func TestAutomaticByokWindowRefreshSkipsInactiveSources(t *testing.T) {
	for _, mode := range []string{"local", "subscription", ""} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			if err := SaveByokCredentials(dir, ByokCredentials{
				BaseURL: "http://localhost", Protocol: "openai-chat", Path: "/v1", Endpoint: "/chat/completions", ModelID: "demo",
			}); err != nil {
				t.Fatal(err)
			}
			if mode != "" {
				writeModelSourceJSON(t, dir, map[string]any{"schema": modelSourceSchema, "mode": mode, "runtime": "pi"})
			}
			var calls atomic.Int32
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("unexpected metadata request")
			})}
			ms := NewModelSource(ModelSourceOptions{StateDirectory: dir, HTTPClient: client})
			defer ms.Close()
			ms.RefreshAutomaticByokWindow(t.Context())
			if calls.Load() != 0 {
				t.Fatalf("unexpected metadata requests = %d", calls.Load())
			}
		})
	}
}

func TestAutomaticByokWindowRefreshDiscardsStaleResults(t *testing.T) {
	for _, change := range []string{"endpoint", "model", "generation"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			creds := ByokCredentials{
				BaseURL: "http://192.168.1.2", Protocol: "openai-chat", Path: "/v1",
				Endpoint: "/chat/completions", ModelID: "demo", ContextWindow: 32768,
			}
			if err := SaveByokCredentials(dir, creds); err != nil {
				t.Fatal(err)
			}
			writeActiveByokSource(t, dir, creds.ModelID)
			started, release := make(chan struct{}), make(chan struct{})
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/v1/models" {
					return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
				}
				close(started)
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-release:
				}
				body := `{"data":[{"id":"demo","max_model_len":65536,"supported_reasoning_efforts":["high"]}]}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			ms := NewModelSource(ModelSourceOptions{StateDirectory: dir, HTTPClient: client})
			defer ms.Close()
			var refresh sync.WaitGroup
			refresh.Go(func() { ms.RefreshAutomaticByokWindow(t.Context()) })
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("metadata request never started")
			}
			switch change {
			case "endpoint":
				creds.BaseURL = "http://192.168.1.3"
			case "model":
				creds.ModelID = "other"
			case "generation":
				ms.mu.Lock()
				ms.resetByokProbeStateLocked()
				ms.mu.Unlock()
			}
			if err := SaveByokCredentials(dir, creds); err != nil {
				t.Fatal(err)
			}
			close(release)
			refresh.Wait()
			saved, err := LoadByokCredentials(dir)
			if err != nil || saved == nil || saved.ModelID != creds.ModelID || saved.BaseURL != creds.BaseURL ||
				saved.ContextWindow != 32768 || len(saved.SupportedEfforts) != 0 {
				t.Fatalf("stale metadata overwrote the new configuration, error %v", err)
			}
		})
	}
}

func TestEnsureGatewayUpgradesLegacyBifrostByokToDirectPi(t *testing.T) {
	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema:        byokCredentialsSchema,
		Protocol:      "openai-chat",
		BaseURL:       "https://api.example.com",
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-legacy-key",
		ModelID:       "gpt-4o",
		ContextWindow: 128000,
		KeySaved:      true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	// Simulate an upgraded Computer still carrying a legacy Bifrost BYOK record.
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "byok",
		"runtime":       "claude",
		"runtime_model": "localmodels-byok",
		"model_label":   "gpt-4o",
		"gateway_url":   "http://127.0.0.1:18480",
		"environment": map[string]string{
			"CLAUDE_CONFIG_DIR": filepath.Join(stateDir, "byok-home", ".claude"),
		},
	})

	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	defer ms.Close()

	if !ms.ReconcileOnStartup(t.Context()) {
		t.Fatal("expected ReconcileOnStartup to migrate legacy Bifrost BYOK state")
	}
	overlay := ReadOverlay(stateDir)
	if overlay == nil {
		t.Fatal("expected model-source.json after startup reconciliation")
	}
	if overlay.Mode != "byok" || overlay.Runtime != "pi" || overlay.RuntimeModel != "localmodels-byok/gpt-4o" || overlay.GatewayURL != "" {
		t.Fatalf("unexpected migrated overlay: %+v", overlay)
	}
	if overlay.Environment["PI_CODING_AGENT_DIR"] != ManagedPiDir(stateDir) {
		t.Fatalf("PI_CODING_AGENT_DIR = %q, want %q", overlay.Environment["PI_CODING_AGENT_DIR"], ManagedPiDir(stateDir))
	}
	if overlay.NeedsCleanup {
		t.Fatalf("expected NeedsCleanup=false after migration, got %+v", overlay)
	}

	// Second call is an immediate no-op.
	if ms.ReconcileOnStartup(t.Context()) {
		t.Fatal("expected second ReconcileOnStartup to be a no-op")
	}
	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("EnsureGateway error: %v", err)
	}
}

func TestReconcileOnStartupScrubsLegacyLocalModeAndKeepsSavedByok(t *testing.T) {
	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema:        byokCredentialsSchema,
		Protocol:      "openai-chat",
		BaseURL:       "https://api.example.com",
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-saved-byok",
		ModelID:       "deepseek/v4.1-flash",
		ContextWindow: 128000,
		KeySaved:      true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	// Legacy local-mode record carrying stale CODEX_HOME/CLAUDE_CONFIG_DIR and gateway_url.
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "local",
		"runtime":       "pi",
		"runtime_model": "localmodels-lib-qwen/Qwen",
		"gateway_url":   "http://127.0.0.1:18480",
		"environment": map[string]string{
			"CODEX_HOME":          filepath.Join(stateDir, "byok-home", ".codex"),
			"CLAUDE_CONFIG_DIR":   filepath.Join(stateDir, "byok-home", ".claude"),
			"PI_CODING_AGENT_DIR": filepath.Join(stateDir, "gateway-home", ".pi", "agent"),
		},
	})

	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	defer ms.Close()

	if !ms.ReconcileOnStartup(t.Context()) {
		t.Fatal("expected ReconcileOnStartup to clean legacy local model-source.json")
	}
	overlay := ReadOverlay(stateDir)
	if overlay == nil || overlay.Mode != "local" || overlay.GatewayURL != "" || overlay.NeedsCleanup ||
		overlay.Environment["PI_CODING_AGENT_DIR"] != ManagedPiDir(stateDir) {
		t.Fatalf("unexpected cleaned local overlay: %+v", overlay)
	}
	// Saved BYOK provider is materialized inside unified models.json even while active mode is local.
	if !managedPiMatchesByok(stateDir, creds, "https://api.example.com/v1", "openai-completions") {
		t.Fatal("expected saved BYOK provider materialized in unified models.json during local startup reconcile")
	}
	if ms.ReconcileOnStartup(t.Context()) {
		t.Fatal("expected second local ReconcileOnStartup to be a no-op")
	}
}

func TestEnsureGatewayStartsInProcessProxyForCustomByokEndpointPath(t *testing.T) {
	var (
		mu       sync.Mutex
		seenPath string
		seenAuth string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenPath = r.URL.Path
		seenAuth = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
	}))
	defer upstream.Close()

	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema:           byokCredentialsSchema,
		Protocol:         "openai-chat",
		BaseURL:          upstream.URL,
		Path:             "/custom",
		Endpoint:         "/my-chat",
		APIKey:           "sk-custom-path",
		ModelID:          "custom-model",
		ContextWindow:    65536,
		NativeJSONSchema: piNativeJSONSchemaUnsupported,
		KeySaved:         true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "byok",
		"runtime":       "pi",
		"runtime_model": "localmodels-byok/custom-model",
		"model_label":   "custom-model",
		"gateway_url":   nil,
		"environment": map[string]string{
			"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir),
		},
	})

	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir, HTTPClient: upstream.Client()})
	defer ms.Close()

	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("EnsureGateway failed: %v", err)
	}
	overlay := ReadOverlay(stateDir)
	if overlay == nil || !strings.HasPrefix(overlay.GatewayURL, "http://127.0.0.1:") {
		t.Fatalf("expected loopback proxy gateway_url, got %+v", overlay)
	}
	if !gatewayAnswers(t.Context(), overlay.GatewayURL+"/health") {
		t.Fatalf("custom path proxy health check failed at %s", overlay.GatewayURL)
	}

	// Verify models.json points to the loopback proxy and requests rewrite to /custom/my-chat.
	raw, err := os.ReadFile(filepath.Join(ManagedPiDir(stateDir), "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc piModelsFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	provider := doc.Providers[byokPiProviderID]
	if provider.BaseURL != overlay.GatewayURL+"/v1" {
		t.Fatalf("models.json baseUrl = %q, want %q", provider.BaseURL, overlay.GatewayURL+"/v1")
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, provider.BaseURL+"/chat/completions", strings.NewReader(`{"model":"custom-model"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer sk-custom-path")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy status = %d, want 200", resp.StatusCode)
	}
	mu.Lock()
	gotPath, gotAuth := seenPath, seenAuth
	mu.Unlock()
	if gotPath != "/custom/my-chat" || gotAuth != "Bearer sk-custom-path" {
		t.Fatalf("upstream saw path=%q auth=%q, want /custom/my-chat and Bearer sk-custom-path", gotPath, gotAuth)
	}

	// Unknown paths are rejected by the proxy mux.
	badResp, err := http.Get(overlay.GatewayURL + "/admin/secrets")
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusNotFound {
		t.Fatalf("disallowed path status = %d, want 404", badResp.StatusCode)
	}
}

func TestGatewayModeNamesTheManagedSourceARuntimeReaches(t *testing.T) {
	stateDir := t.TempDir()
	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	if got := ms.GatewayMode("pi"); got != "" {
		t.Fatalf("mode without a saved source = %q, want empty", got)
	}
	for _, tc := range []struct {
		mode, home, runtime, want string
	}{
		{"byok", "byok-home", "pi", "byok"},
		{"local", "pi-home", "pi", "local"},
		{"local", "gateway-home", "pi", "local"},
		{"byok", "byok-home", "codex", ""},
		{"subscription", "byok-home", "pi", ""},
	} {
		t.Run(tc.mode+"/"+tc.home+"/"+tc.runtime, func(t *testing.T) {
			writeModelSourceJSON(t, stateDir, map[string]any{
				"schema":        modelSourceSchema,
				"mode":          tc.mode,
				"runtime":       "pi",
				"runtime_model": "localmodels-byok/gpt-4o",
				"gateway_url":   nil,
				"environment":   map[string]string{"PI_CODING_AGENT_DIR": filepath.Join(stateDir, tc.home, ".pi", "agent")},
			})
			if got := ms.GatewayMode(tc.runtime); got != tc.want {
				t.Fatalf("mode = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEnsureGatewayFastPathDetectsCredentialChangesAndReconcileNormalizesLegacy(t *testing.T) {
	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema: byokCredentialsSchema, Protocol: "openai-chat",
		BaseURL: "https://api.example.com", Path: "/v1", Endpoint: "/chat/completions",
		APIKey: "sk-key-v1", ModelID: "gpt-4o", ContextWindow: 128000, KeySaved: true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("initial EnsureGateway: %v", err)
	}
	// Rotate API key and context window in byok-credentials.json; fast path must rewrite models.json.
	creds.APIKey = "sk-key-v2"
	creds.ContextWindow = 256000
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("second EnsureGateway: %v", err)
	}
	providers := readManagedPiModels(ManagedPiDir(stateDir))
	gotByok := providers[byokPiProviderID]
	if gotByok.APIKey != "sk-key-v2" || len(gotByok.Models) != 1 || gotByok.Models[0].ContextWindow != 256000 {
		t.Fatalf("models.json not updated after credential change: %+v", gotByok)
	}

	// ReconcileOnStartup normalizes legacy 3-segment localmodels-library/ runtime_model.
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "local",
		"runtime":       "pi",
		"runtime_model": "localmodels-library/localmodels-lib-qwen3-4b/Qwen3-4B",
		"gateway_url":   nil,
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir)},
	})
	if changed := ms.ReconcileOnStartup(t.Context()); !changed {
		t.Fatal("expected ReconcileOnStartup to normalize legacy local runtime_model")
	}
	overlay := ReadOverlay(stateDir)
	if overlay == nil || overlay.RuntimeModel != "localmodels-lib-qwen3-4b/Qwen3-4B" {
		t.Fatalf("overlay after ReconcileOnStartup = %+v", overlay)
	}
}

func TestEnsureGatewaySkipsWriteWhenContextCanceled(t *testing.T) {
	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema: byokCredentialsSchema, Protocol: "openai-chat",
		BaseURL: "https://api.example.com", Path: "/custom/v1", Endpoint: "/chat/completions",
		APIKey: "sk-key-cancel", ModelID: "gpt-4o", ContextWindow: 128000, KeySaved: true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := ms.EnsureGateway(canceledCtx, "pi"); !errors.Is(err, context.Canceled) {
		t.Fatalf("EnsureGateway(canceled) = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(filepath.Join(ManagedPiDir(stateDir), "models.json")); !os.IsNotExist(err) {
		t.Fatalf("expected no models.json written after canceled EnsureGateway, stat err=%v", err)
	}
}

func TestEnsureGatewayForExplicitByokModelWorksInSubscriptionMode(t *testing.T) {
	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema: byokCredentialsSchema, Protocol: "openai-chat",
		BaseURL: "https://api.example.com", Path: "/custom/v1", Endpoint: "/custom/completions",
		APIKey: "sk-key-sub", ModelID: "gpt-5.4", ContextWindow: 128000, KeySaved: true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "subscription",
		"runtime":       "claude",
		"runtime_model": "claude-default",
		"gateway_url":   nil,
		"environment":   map[string]string{},
	})
	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	defer ms.Close()

	// Without an explicit BYOK model, subscription mode skips BYOK proxy/profile setup.
	if err := ms.EnsureGatewayForModel(t.Context(), "pi", ""); err != nil {
		t.Fatalf("EnsureGatewayForModel(empty): %v", err)
	}
	if providers := readManagedPiModels(ManagedPiDir(stateDir)); len(providers) != 0 {
		t.Fatalf("expected no models.json written for non-BYOK call in subscription mode, got %+v", providers)
	}

	// An explicit localmodels-byok/* call in subscription mode must start the
	// custom-path loopback proxy and materialize localmodels-byok without
	// writing settings.json's default to paid BYOK.
	if err := ms.EnsureGatewayForModel(t.Context(), "pi", "localmodels-byok/gpt-5.4"); err != nil {
		t.Fatalf("EnsureGatewayForModel(explicit BYOK): %v", err)
	}
	providers := readManagedPiModels(ManagedPiDir(stateDir))
	entry, ok := providers[byokPiProviderID]
	if !ok || !strings.HasPrefix(entry.BaseURL, "http://127.0.0.1:") {
		t.Fatalf("expected proxy-backed BYOK entry in models.json, got %+v", entry)
	}
	if settings := readManagedPiSettings(ManagedPiDir(stateDir)); settings.DefaultProvider == byokPiProviderID {
		t.Fatalf("explicit BYOK in subscription mode must not hijack settings.json default: %+v", settings)
	}
}
