package localmodels

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestRestoreOnStartupMigratesLegacyLocalRuntimeModelAfterReconcileOnStartup(t *testing.T) {
	fake := newFakeTool(t)
	modelsDir := filepath.Join(fake.state, "library", "models")
	if err := os.MkdirAll(modelsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	deployDir := filepath.Join(fake.tool.BaseDirectory, "deploy-qwen")
	if err := os.MkdirAll(deployDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deployDir, "api-key"), []byte("local-key-migrate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer engine.Close()

	// Legacy model-source.json from an older release with gateway_url +
	// runtime_model "localmodels/localmodels-agent".
	writeModelSourceJSON(t, fake.state, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "local",
		"runtime":       "pi",
		"runtime_model": "localmodels/localmodels-agent",
		"gateway_url":   "http://127.0.0.1:18480",
		"environment":   map[string]string{},
	})
	planPayload, _ := json.Marshal(map[string]any{
		"schema":  "localmodels.stack-plan/v1",
		"plan_id": "legacy-plan-migrate",
		"llm": map[string]any{
			"model": map[string]any{"id": "qwen3-4b", "quant": "Q4_K_M"},
		},
	})
	if err := os.WriteFile(PlanFile(fake.state), planPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	writeDiskModelJSON(t, modelsDir, "qwen3.json", map[string]any{
		"schema":   "localmodels.library-model/v2",
		"id":       testModel,
		"state":    "loaded",
		"pi_model": testPiModel,
		"plan": map[string]any{
			"endpoint": map[string]any{"base_url": engine.URL + "/v1", "model": "Qwen3-4B"},
			"service":  map[string]any{"deploy_dir": deployDir},
		},
	})
	loadedRow := model(testModel, "loaded")
	loadedRow["pi_model"] = testPiModel
	loadedRow["endpoint"] = map[string]any{"base_url": engine.URL + "/v1", "model": "Qwen3-4B"}
	loadedRow["service"] = map[string]any{"deploy_dir": deployDir}
	fake.write("status.json", status(loadedRow))

	wantPiModel := NormalizeLocalPiModel(testPiModel)
	lib := newLibrary(t, fake, &recorder{}, time.Second)
	ms := NewModelSource(ModelSourceOptions{
		StateDirectory: fake.state,
		Tool:           &fake.tool,
		Library:        lib,
		Environment:    map[string]string{"LOCALMODELS_FAKE_TOOL": "1"},
		JobDirectory:   filepath.Join(t.TempDir(), "jobs"),
		OnApplied: func(context.Context) map[string][]RuntimeModelOption {
			return map[string][]RuntimeModelOption{
				"pi": {{ID: wantPiModel, IsDefault: true}},
			}
		},
	})
	defer ms.Close()

	// Matches cmd/linger-computer-daemon/main.go startup order:
	// ReconcileOnStartup runs before StartStartupRestore and clears NeedsCleanup
	// while keeping legacy runtime_model "localmodels/localmodels-agent".
	ms.ReconcileOnStartup(context.Background())
	preOverlay := ReadOverlay(fake.state)
	if preOverlay == nil || preOverlay.NeedsCleanup || preOverlay.RuntimeModel != "localmodels/localmodels-agent" {
		t.Fatalf("unexpected pre-restore overlay after ReconcileOnStartup: %+v", preOverlay)
	}

	res, err := lib.finishRestore(t.Context(), RestoreOptions{ModelSource: ms}, fake.state, readSavedPlanModelID(fake.state), []string{testModel}, RestoreResult{AlreadyHealthy: []string{testModel}})
	if err != nil {
		t.Fatalf("RestoreOnStartup error: %v", err)
	}
	if !slices.Equal(res.AlreadyHealthy, []string{testModel}) {
		t.Fatalf("expected %q AlreadyHealthy, got %+v", testModel, res)
	}

	postOverlay := ReadOverlay(fake.state)
	if postOverlay == nil || postOverlay.RuntimeModel != wantPiModel {
		t.Fatalf("expected legacy runtime_model migrated to %q, got overlay=%+v", wantPiModel, postOverlay)
	}
	st, err := ms.Status(context.Background())
	if err != nil {
		t.Fatalf("ModelSource.Status error: %v", err)
	}
	if st.Mode != "local" || st.RuntimeModel != wantPiModel {
		t.Fatalf("ModelSource.Status = (%q, %q), want (local, %q)", st.Mode, st.RuntimeModel, wantPiModel)
	}
}

func TestRestoreKeepsOwnerSourceSwitch(t *testing.T) {
	fake := newFakeTool(t)
	lib := newLibrary(t, fake, &recorder{}, time.Second)
	ms := NewModelSource(ModelSourceOptions{StateDirectory: fake.state})
	writeModelSourceJSON(t, fake.state, map[string]any{"schema": modelSourceSchema, "mode": "subscription", "runtime": "claude", "environment": map[string]string{}})
	if _, err := lib.finishRestore(t.Context(), RestoreOptions{ModelSource: ms}, fake.state, testModel, []string{testModel}, RestoreResult{Restored: []string{testModel}}); err != nil {
		t.Fatal(err)
	}
	if post := ReadOverlay(fake.state); post == nil || post.Mode != "subscription" {
		t.Fatalf("owner switch overwritten: %+v", post)
	}
}
func TestRestorePreservesPendingUpgrade(t *testing.T) {
	fake := newFakeTool(t)
	lib := newLibrary(t, fake, &recorder{}, time.Second)
	if err := WriteResumeLocalModels(fake.state, []string{testModel}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.RestoreOnStartup(t.Context(), RestoreOptions{}); err == nil {
		t.Fatal("old Kit accepted for restore")
	}
	if models, ok := ReadResumeLocalModels(fake.state); !ok || !slices.Equal(models, []string{testModel}) || len(recordedCalls(fake)) != 0 {
		t.Fatalf("unsupported Kit touched resume state or invoked a CLI: %v", models)
	}
}
