package localmodels

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/kitfixture"
)

func lifecycleKit(t *testing.T) (*Tool, map[string]string) {
	t.Helper()
	python, module := kitfixture.Paths(t)
	home := t.TempDir()
	tool := &Tool{Python: python, ModuleDirectory: module, StateDirectory: filepath.Join(home, "state"), BaseDirectory: filepath.Join(home, "models")}
	if !tool.ownsLifecycle() {
		t.Skip("Kit predates lifecycle ownership")
	}
	if err := os.MkdirAll(tool.StateDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	return tool, map[string]string{"PATH": os.Getenv("PATH"), "HOME": home, "USERPROFILE": home, "LOCALMODELS_DEBUG": "simulate"}
}

func TestRestorePublishesHealthyLoadBeforeReturning(t *testing.T) {
	fake := newFakeTool(t)
	published := &recorder{}
	lib := newLibrary(t, fake, published, time.Second)
	fake.write("status.json", status(model(testModel, "loading")))
	lib.Refresh(t.Context())
	fake.write("status.json", status(model(testModel, "loaded")))
	lib.backgroundRefresh = func() { t.Error("healthy recovery deferred its final snapshot") }
	result := RestoreResult{AlreadyHealthy: []string{testModel}}
	if _, err := lib.finishRestore(t.Context(), RestoreOptions{}, fake.state, "", result.AlreadyHealthy, result); err != nil {
		t.Fatal(err)
	}
	if got := modelState(published.last(), testModel); got == nil || got.State != "loaded" {
		t.Fatalf("stale startup state: %+v", got)
	}
}

func TestRestorePublishesTerminalStatusOnSkipOrFailure(t *testing.T) {
	lib := New(Options{IdleUnloadTTL: -1})
	defer lib.Close()
	refreshes := 0
	lib.backgroundRefresh = func() { refreshes++ }
	for _, result := range []RestoreResult{{Skipped: []string{"busy"}}, {Errors: []string{"failed"}}} {
		if _, err := lib.finishRestore(t.Context(), RestoreOptions{}, t.TempDir(), "", nil, result); err != nil {
			t.Fatal(err)
		}
	}
	if refreshes != 2 {
		t.Fatalf("got %d status refreshes, want 2", refreshes)
	}
}

func TestKitLifecycleManagedStandbyAndOfflineStop(t *testing.T) {
	tool, env := lifecycleKit(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	writeModelSourceJSON(t, tool.StateDirectory, map[string]any{"schema": modelSourceSchema, "mode": "local", "runtime": "pi", "runtime_model": "localmodels-lib-model/example"})
	if err := WriteResumeLocalModels(tool.StateDirectory, []string{}); err != nil {
		t.Fatal(err)
	}
	lib := New(Options{Tool: tool, StateDirectory: tool.StateDirectory, Environment: env, IdleUnloadTTL: -1})
	defer lib.Close()
	result, err := lib.RestoreOnStartup(ctx, RestoreOptions{})
	if err != nil || len(result.Restored) != 0 || len(result.Errors) != 0 {
		t.Fatalf("startup: %+v %v", result, err)
	}
	lib.kitGate <- struct{}{}
	child := lib.kitProcess
	<-lib.kitGate
	if child == nil || child.client == nil {
		t.Fatal("managed server missing on standby")
	}
	if _, ok := ReadResumeLocalModels(tool.StateDirectory); !ok {
		t.Fatal("explicit standby was lost")
	}
	stopped, err := lib.StopAll(ctx, StopOptions{})
	if err != nil || !stopped.OK || !stopped.UsedFullShutdown {
		t.Fatalf("stop: %+v %v", stopped, err)
	}
	select {
	case <-child.done:
	default:
		t.Fatal("managed server outlived stop")
	}
	if err := WriteResumeLocalModels(tool.StateDirectory, []string{"removed"}); err != nil {
		t.Fatal(err)
	}
	offline, err := StopAllOffline(ctx, tool, env, StopOptions{KeepController: true})
	if err != nil || !offline.OK || offline.UsedFullShutdown || !slices.Equal(offline.ResumableModels, []string{"removed"}) {
		t.Fatalf("offline: %+v %v", offline, err)
	}
	result, err = lib.RestoreOnStartup(ctx, RestoreOptions{})
	if err != nil || !slices.Equal(result.Skipped, []string{"removed"}) {
		t.Fatalf("resume: %+v %v", result, err)
	}
}

func TestKitLifecycleIndependentNeverStartsOrStopsLocalKit(t *testing.T) {
	tool, env := lifecycleKit(t)
	writeModelSourceJSON(t, tool.StateDirectory, map[string]any{"schema": modelSourceSchema, "mode": "local", "runtime": "pi", "runtime_model": remoteKitPrefix + "aa/model"})
	if err := WriteResumeLocalModels(tool.StateDirectory, []string{"prior"}); err != nil {
		t.Fatal(err)
	}
	lib := New(Options{Tool: tool, StateDirectory: tool.StateDirectory, Environment: env, IdleUnloadTTL: -1})
	defer lib.Close()
	if _, err := lib.RestoreOnStartup(t.Context(), RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.StopAll(t.Context(), StopOptions{}); err != nil {
		t.Fatal(err)
	}
	result, err := StopAllOffline(t.Context(), tool, env, StopOptions{})
	if err != nil || !result.OK || result.UsedFullShutdown {
		t.Fatalf("offline stop: %+v %v", result, err)
	}
	if models, ok := ReadResumeLocalModels(tool.StateDirectory); !ok || !slices.Equal(models, []string{"prior"}) {
		t.Fatal("independent source mutated local state")
	}

	// Selecting a URL must not orphan a previously loaded on-device model.
	lib.mu.Lock()
	lib.piInstances["prior"] = &PiModelInstance{}
	lib.mu.Unlock()
	if stopped, err := lib.StopAll(t.Context(), StopOptions{}); err != nil || !stopped.OK || !stopped.UsedFullShutdown {
		t.Fatalf("separate managed workload was left running: %+v %v", stopped, err)
	}
}

func TestKitLifecycleFailureNeverRunsLegacyFallback(t *testing.T) {
	home := t.TempDir()
	tool := &Tool{Python: kitfixture.Python(t), ModuleDirectory: home, StateDirectory: filepath.Join(home, "state"), BaseDirectory: home}
	dir := filepath.Join(home, "localmodels")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "model_lifecycle.py"), []byte("print('{}')"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := WriteResumeLocalModels(tool.StateDirectory, []string{"previous"}); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": home, "USERPROFILE": home, "PATH": os.Getenv("PATH")}
	lib := New(Options{Tool: tool, Environment: env, IdleUnloadTTL: -1})
	defer lib.Close()
	if _, err := lib.RestoreOnStartup(t.Context(), RestoreOptions{}); err == nil {
		t.Fatal("accepted malformed restore result")
	}
	if _, err := lib.StopAll(t.Context(), StopOptions{}); err == nil {
		t.Fatal("accepted malformed shutdown result")
	}
	if models, ok := ReadResumeLocalModels(tool.StateDirectory); !ok || !slices.Equal(models, []string{"previous"}) {
		t.Fatal("legacy fallback rewrote pending state")
	}
}

func TestKitLifecycleReusesHealthyEngineWithoutDirectDaemonControl(t *testing.T) {
	tool, env := lifecycleKit(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const id = "inkling-2-mini-iq3xxs:UD-IQ3_XXS"
	server := testKitEngines(t, "test", makeTinyWav(22050, 16))
	defer server.Close()
	writeTestKitDeployment(t, tool, env, server, id, "test")
	if err := WriteResumeLocalModels(tool.StateDirectory, []string{id}); err != nil {
		t.Fatal(err)
	}
	t.Run("managed restore", func(t *testing.T) {
		lib := New(Options{Tool: tool, StateDirectory: tool.StateDirectory, Environment: env, IdleUnloadTTL: -1})
		defer lib.Close()
		lib.healthCheck = func(context.Context, string) bool { t.Error("Daemon contacted the engine directly"); return false }
		result, err := lib.RestoreOnStartup(ctx, RestoreOptions{})
		if err != nil || !slices.Equal(result.AlreadyHealthy, []string{id}) || len(result.Restored) != 0 {
			t.Fatalf("healthy deployment was not reused: %+v %v", result, err)
		}
		if _, ok := ReadResumeLocalModels(tool.StateDirectory); ok {
			t.Fatal("settled resume list retained")
		}
		speech := NewSpeech(SpeechOptions{Library: lib})
		defer speech.Close()
		tts := NewTts(TtsOptions{Library: lib})
		defer tts.Close()
		for _, endpoints := range []func() ([]sidecarEndpoint, error){speech.sidecarEndpoints, tts.sidecarEndpoints} {
			if direct, err := endpoints(); err != nil || len(direct) != 0 {
				t.Fatal("exposed private Kit sidecar to Daemon")
			}
		}
	})
	// A headless restart closes the server without a Desktop stop.
	cmd := tool.commandArgs(env, []string{"-P", "-s", "-S", "-c", "from localmodels import library_state; assert library_state.records()[0]['state'] == 'loaded'"})
	if err := cmd.Run(); err != nil {
		t.Fatalf("headless restart unloaded engine: %v", err)
	}
}
