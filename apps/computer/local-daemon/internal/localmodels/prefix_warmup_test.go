package localmodels

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

func TestPrefixWarmupSelectionStateAndDedup(t *testing.T) {
	fake := newFakeTool(t)
	mPoly := model("poly-one", "loaded")
	mPoly["engine"] = "polystrata"
	mPoly["concurrency"] = 1

	mStrata := model("strata-nil", "loaded")
	mStrata["engine"] = "strata"
	withWarmup(mStrata)

	mLlama := model("llama-ignored", "loaded")
	mLlama["engine"] = "llama.cpp"

	withWarmup(mPoly)
	fake.write("status.json", status(mPoly, mStrata, mLlama))

	started := make(chan string, 4)
	release := make(chan struct{})
	var mu sync.Mutex
	calls := map[string]int{}

	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		RuntimeChanged:   record.runtimeChanged,
		ProgressInterval: time.Second,
		WarmupPrefix: func(ctx context.Context, target PrefixWarmupTarget) (bool, error) {
			mu.Lock()
			calls[target.ModelID]++
			mu.Unlock()
			started <- target.ModelID
			select {
			case <-release:
				return true, nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		},
	})
	t.Cleanup(library.Close)

	snap := library.Refresh(context.Background())
	// Warmup never overlays "loading" onto model.State even while in flight.
	if got := modelState(snap, "poly-one"); got == nil || got.State != "loaded" || got.ConcurrencyProbing != nil {
		t.Fatalf("poly-one snapshot during warmup = %+v, want loaded without ConcurrencyProbing", got)
	}
	if got := modelState(snap, "strata-nil"); got == nil || got.State != "loaded" || got.ConcurrencyProbing != nil {
		t.Fatalf("strata-nil snapshot during warmup = %+v, want loaded without ConcurrencyProbing", got)
	}

	gotIDs := map[string]bool{}
	for range 2 {
		select {
		case id := <-started:
			gotIDs[id] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for warmup start; got %v", gotIDs)
		}
	}
	if !gotIDs["poly-one"] || !gotIDs["strata-nil"] {
		t.Fatalf("unexpected warmed models: %v", gotIDs)
	}
	close(release)

	waitFor(t, "warmup goroutines to settle", func() bool {
		library.mu.Lock()
		defer library.mu.Unlock()
		return len(library.prefixWarmups) == 0 && len(library.prefixWarmed) == 2
	})

	// Repeated refresh deduplicates identical loaded models; llama.cpp stays ignored.
	library.Refresh(context.Background())
	library.mu.Lock()
	inFlight := len(library.prefixWarmups)
	_, polyWarmed := library.prefixWarmed["poly-one"]
	_, strataWarmed := library.prefixWarmed["strata-nil"]
	_, llamaWarmed := library.prefixWarmed["llama-ignored"]
	library.mu.Unlock()
	if inFlight != 0 || !polyWarmed || !strataWarmed || llamaWarmed {
		t.Fatalf("dedup state = (inFlight=%d, poly=%t, strata=%t, llama=%t), want (0, true, true, false)",
			inFlight, polyWarmed, strataWarmed, llamaWarmed)
	}
	mu.Lock()
	if calls["poly-one"] != 1 || calls["strata-nil"] != 1 || calls["llama-ignored"] != 0 {
		mu.Unlock()
		t.Fatalf("calls after dedup refresh = %#v", calls)
	}
	mu.Unlock()

	// Unload clears warmed state; reloading triggers a fresh warm-up.
	mPolyIdle := model("poly-one", "idle")
	mPolyIdle["engine"] = "polystrata"
	fake.write("status.json", status(mPolyIdle, mStrata, mLlama))
	library.Refresh(context.Background())

	withWarmup(mPoly)
	fake.write("status.json", status(mPoly, mStrata, mLlama))
	library.Refresh(context.Background())
	waitFor(t, "poly-one reload warmup", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return calls["poly-one"] == 2 && calls["strata-nil"] == 1
	})
}

func TestPrefixWarmupRetriesUnreadyOnRefresh(t *testing.T) {
	fake := newFakeTool(t)
	mPoly := model("poly-one", "loaded")
	mPoly["engine"] = "polystrata"
	withWarmup(mPoly)
	fake.write("status.json", status(mPoly))

	var piReady atomic.Bool
	var attempts atomic.Int32

	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		RuntimeChanged:   record.runtimeChanged,
		ProgressInterval: time.Second,
		WarmupPrefix: func(context.Context, PrefixWarmupTarget) (bool, error) {
			attempts.Add(1)
			if !piReady.Load() {
				return false, nil
			}
			return true, nil
		},
	})
	t.Cleanup(library.Close)

	library.Refresh(context.Background())
	waitFor(t, "initial unready warmup attempt", func() bool { return attempts.Load() >= 1 })
	// Still unready: another explicit Refresh retries.
	library.Refresh(context.Background())
	waitFor(t, "second unready retry on Refresh", func() bool { return attempts.Load() >= 2 })

	// Once ready, a subsequent Refresh finishes warmup and records it.
	piReady.Store(true)
	library.Refresh(context.Background())
	waitFor(t, "warmup completes on Refresh once ready", func() bool {
		library.mu.Lock()
		defer library.mu.Unlock()
		return library.prefixWarmed["poly-one"].InstanceID == testLoadID
	})
	if attempts.Load() < 3 {
		t.Fatalf("attempts = %d, want >= 3", attempts.Load())
	}
}

func TestPrefixWarmupCancelsOnLifecycleEvents(t *testing.T) {
	newLoadedLibrary := func(t *testing.T) (*fakeTool, *Library, <-chan struct{}, <-chan struct{}) {
		t.Helper()
		fake := newFakeTool(t)
		mPoly := model("poly-one", "loaded")
		mPoly["engine"] = "polystrata"
		withWarmup(mPoly)
		fake.write("status.json", status(mPoly))

		started := make(chan struct{}, 1)
		cancelled := make(chan struct{}, 1)
		record := &recorder{}
		library := New(Options{
			Tool:             &fake.tool,
			Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
			JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
			Publish:          record.publish,
			RuntimeChanged:   record.runtimeChanged,
			ProgressInterval: time.Second,
			WarmupPrefix: func(ctx context.Context, _ PrefixWarmupTarget) (bool, error) {
				select {
				case started <- struct{}{}:
				default:
				}
				<-ctx.Done()
				select {
				case cancelled <- struct{}{}:
				default:
				}
				return false, ctx.Err()
			},
		})
		t.Cleanup(library.Close)
		library.Refresh(context.Background())
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for warmup start")
		}
		return fake, library, started, cancelled
	}

	awaitCancel := func(t *testing.T, ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for cancel on %s", what)
		}
	}

	t.Run("unload", func(t *testing.T) {
		fake, library, _, cancelled := newLoadedLibrary(t)
		idle, _ := json.Marshal(status(model("poly-one", "idle")))
		fake.script("unload", fakeScript{Lines: []fakeLine{{Line: resultLine("poly-one")}}, StatusAfter: idle})
		if refusal, answered := library.Act(context.Background(), Action{Name: ActionUnload, Model: "poly-one"}, soon()); refusal != nil || !answered {
			t.Fatalf("unload refused=%+v answered=%t", refusal, answered)
		}
		awaitCancel(t, cancelled, "unload")
	})

	t.Run("remove", func(t *testing.T) {
		fake, library, _, cancelled := newLoadedLibrary(t)
		absent, _ := json.Marshal(status(model("poly-one", "absent")))
		fake.script("remove", fakeScript{Lines: []fakeLine{{Line: resultLine("poly-one")}}, StatusAfter: absent})
		if refusal, answered := library.Act(context.Background(), Action{Name: ActionRemove, Model: "poly-one"}, soon()); refusal != nil || !answered {
			t.Fatalf("remove refused=%+v answered=%t", refusal, answered)
		}
		awaitCancel(t, cancelled, "remove")
	})

	t.Run("load cancels UnloadFirst", func(t *testing.T) {
		fake, library, _, cancelled := newLoadedLibrary(t)
		second := model("other", "loaded")
		second["engine"] = "polystrata"
		loaded, _ := json.Marshal(status(model("poly-one", "idle"), second))
		fake.script("load", fakeScript{
			Lines:       []fakeLine{{Line: progressLine("other", "load", 0, 2)}, {Line: resultLine("other")}},
			StatusAfter: loaded,
		})
		if refusal, answered := library.Act(context.Background(), Action{Name: ActionLoad, Model: "other", UnloadFirst: []string{"poly-one"}}, soon()); refusal != nil || !answered {
			t.Fatalf("load refused=%+v answered=%t", refusal, answered)
		}
		awaitCancel(t, cancelled, "load UnloadFirst")
	})

	t.Run("unavailable snapshot", func(t *testing.T) {
		fake, library, _, cancelled := newLoadedLibrary(t)
		failStatus(t, fake, true)
		library.Refresh(context.Background())
		awaitCancel(t, cancelled, "unavailable")
	})

	t.Run("Close", func(t *testing.T) {
		_, library, _, cancelled := newLoadedLibrary(t)
		library.Close()
		awaitCancel(t, cancelled, "Close")
	})
}

func TestPrefixWarmupDoesNotSpinAfterErrorUntilReload(t *testing.T) {
	fake := newFakeTool(t)
	mPoly := model("poly-err", "loaded")
	mPoly["engine"] = "polystrata"
	withWarmup(mPoly)
	fake.write("status.json", status(mPoly))

	var calls atomic.Int32
	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		ProgressInterval: time.Second,
		WarmupPrefix: func(context.Context, PrefixWarmupTarget) (bool, error) {
			calls.Add(1)
			return false, errors.New("boom")
		},
	})
	t.Cleanup(library.Close)

	library.Refresh(context.Background())
	waitFor(t, "initial failing warmup", func() bool {
		library.mu.Lock()
		defer library.mu.Unlock()
		_, warmed := library.prefixWarmed["poly-err"]
		return calls.Load() == 1 && len(library.prefixWarmups) == 0 && warmed
	})
	library.Refresh(context.Background())
	library.mu.Lock()
	inFlight := len(library.prefixWarmups)
	_, warmed := library.prefixWarmed["poly-err"]
	library.mu.Unlock()
	if inFlight != 0 || !warmed {
		t.Fatalf("error dedup state = (inFlight=%d, warmed=%t), want (0, true)", inFlight, warmed)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 after error dedup", calls.Load())
	}
}

func TestPrefixWarmupUsesEffectivePostureContextTokens(t *testing.T) {
	fake := newFakeTool(t)
	mPoly := model("poly-posture", "loaded")
	mPoly["engine"] = "polystrata"
	mPoly["concurrency"] = 1
	mPoly["context_tokens"] = 131072
	mPoly["effective_posture"] = map[string]any{
		"context_tokens": 16384,
		"slots":          1,
	}
	withWarmup(mPoly)
	fake.write("status.json", status(mPoly))

	gotTarget := make(chan PrefixWarmupTarget, 1)
	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		ProgressInterval: time.Second,
		WarmupPrefix: func(_ context.Context, target PrefixWarmupTarget) (bool, error) {
			gotTarget <- target
			return true, nil
		},
	})
	t.Cleanup(library.Close)

	library.Refresh(context.Background())
	select {
	case target := <-gotTarget:
		if target.ContextTokens != 16384 {
			t.Fatalf("target.ContextTokens = %d, want 16384", target.ContextTokens)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prefix warmup target")
	}
}

func TestPrefixWarmupMacOSUnifiedDualEngine(t *testing.T) {
	fake := newFakeTool(t)

	mPoly := model("inkling-2-mini-q4-poly:UD-Q4_K_XL", "loaded")
	mPoly["engine"] = "polystrata"
	mPoly["engine_label"] = "PolyStrata 0.2.20-poly.9 · Metal"
	mPoly["fit"] = "unified"
	mPoly["pool"] = "unified"
	mPoly["concurrency"] = 1
	mPoly["context_tokens"] = 204800
	mPoly["endpoint"] = map[string]any{
		"base_url":      "http://127.0.0.1:18201/v1",
		"gateway_model": "Inkling-2-Mini",
	}

	mLlama := model("inkling-2-mini:UD-Q4_K_M", "loaded")
	mLlama["engine"] = "llama.cpp"
	mLlama["engine_label"] = "llama.cpp b12588 · Metal"
	mLlama["fit"] = "unified"
	mLlama["pool"] = "unified"
	mLlama["concurrency"] = 1

	withWarmup(mPoly)
	doc := status(mPoly, mLlama)
	doc["host"].(map[string]any)["platform"] = "darwin"
	doc["host"].(map[string]any)["arch"] = "arm64"
	doc["host"].(map[string]any)["gpus"] = []any{}
	doc["pools"] = []any{
		map[string]any{"id": "unified", "kind": "unified", "total_bytes": 50 << 30, "used_bytes": 26 << 30, "holders": []any{}},
	}
	fake.write("status.json", doc)

	warmed := make(chan PrefixWarmupTarget, 2)
	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		ProgressInterval: time.Second,
		WarmupPrefix: func(_ context.Context, target PrefixWarmupTarget) (bool, error) {
			warmed <- target
			return true, nil
		},
	})
	t.Cleanup(library.Close)

	library.Refresh(context.Background())
	select {
	case target := <-warmed:
		if target.ModelID != "inkling-2-mini-q4-poly:UD-Q4_K_XL" || target.Plan == nil || target.ContextTokens != 204800 {
			t.Fatalf("unexpected macOS unified warmup target = %+v", target)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for macOS unified PolyStrata prefix warmup")
	}

	waitFor(t, "macOS unified warmup settled", func() bool {
		library.mu.Lock()
		defer library.mu.Unlock()
		_, polyDone := library.prefixWarmed["inkling-2-mini-q4-poly:UD-Q4_K_XL"]
		_, llamaDone := library.prefixWarmed["inkling-2-mini:UD-Q4_K_M"]
		return len(library.prefixWarmups) == 0 && polyDone && !llamaDone
	})
}

func TestKitWarmupTargetBeginIdleStep(t *testing.T) {
	fake := newFakeTool(t)
	mPoly := model("qwen4:Q4", "loaded")
	mPoly["engine"] = "polystrata"
	mPoly["concurrency"] = 1
	mPoly["pi_model"] = "localmodels-lib-qwen4/qwen4"
	withWarmup(mPoly)
	fake.write("status.json", status(mPoly))

	gotTargetCh := make(chan PrefixWarmupTarget, 2)
	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		ProgressInterval: time.Second,
		WarmupPrefix: func(_ context.Context, target PrefixWarmupTarget) (bool, error) {
			gotTargetCh <- target
			return true, nil
		},
	})
	t.Cleanup(library.Close)

	library.Refresh(context.Background())
	var target PrefixWarmupTarget
	select {
	case target = <-gotTargetCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prefix warmup target")
	}
	if target.Plan == nil || target.Plan.Steps[0].Effort != "low" {
		t.Fatalf("target = %+v, want apiKey=key-123 default=low efforts=[low high xhigh]", target)
	}
	if target.BeginIdleStep == nil {
		t.Fatal("target.BeginIdleStep is nil")
	}

	release := library.AcquireUse("localmodels-lib-qwen4/qwen4")
	type beginResult struct {
		stepCtx     context.Context
		isPreempted func() bool
		releaseStep func()
		err         error
	}
	unblocked := make(chan beginResult, 1)
	go func() {
		stepCtx, isPreempted, releaseStep, err := target.BeginIdleStep(t.Context(), t.Context())
		unblocked <- beginResult{stepCtx: stepCtx, isPreempted: isPreempted, releaseStep: releaseStep, err: err}
	}()
	select {
	case res := <-unblocked:
		if res.releaseStep != nil {
			res.releaseStep()
		}
		t.Fatalf("BeginIdleStep returned early while lease active: %v", res.err)
	case <-time.After(80 * time.Millisecond):
	}
	release()
	var res beginResult
	select {
	case res = <-unblocked:
		if res.err != nil {
			t.Fatalf("BeginIdleStep after lease release returned %v, want nil", res.err)
		}
		res.releaseStep()
	case <-time.After(5 * time.Second):
		t.Fatal("BeginIdleStep did not wake after AcquireUse lease release")
	}

	// BeginIdleStep immediately cancels stepCtx and marks preempted when a lease is acquired mid-step.
	waitCtx, cancelWait := context.WithTimeout(t.Context(), time.Second)
	stepCtx, isPreempted, releaseStep, err := target.BeginIdleStep(t.Context(), waitCtx)
	cancelWait()
	if err != nil {
		t.Fatalf("BeginIdleStep when idle: %v", err)
	}
	defer releaseStep()
	if stepCtx.Err() != nil {
		t.Fatalf("stepCtx cancelled after waitCtx cancel: %v", stepCtx.Err())
	}
	release2 := library.AcquireUse("localmodels-lib-qwen4/qwen4")
	defer release2()
	select {
	case <-stepCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("BeginIdleStep stepCtx was not cancelled on AcquireUse")
	}
	if !isPreempted() {
		t.Fatal("BeginIdleStep isPreempted = false after AcquireUse, want true")
	}

	// StopAll fence: reconcilePrefixWarmups with stale stopGen must not launch warmups.
	library.mu.Lock()
	staleStopGen := library.stopGen
	library.stopGen++
	clear(library.prefixWarmed)
	library.mu.Unlock()
	snap := library.Snapshot()
	library.reconcilePrefixWarmups(snap, staleStopGen)
	select {
	case extra := <-gotTargetCh:
		t.Fatalf("stale stopGen launched warmup for %+v", extra)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestRoomWarmupCredentialsAndReload(t *testing.T) {
	useTestKit(t)
	fake := newFakeTool(t)
	library := New(Options{
		Tool:         &fake.tool,
		Environment:  map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PATH": os.Getenv("PATH")},
		JobDirectory: filepath.Join(t.TempDir(), "jobs"),
	})
	t.Cleanup(library.Close)
	var reload atomic.Bool
	fake.serveRuntime(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/runtimes/"+testModel+"/room-warmup" || r.Header.Get(kitInstanceHeader) != testLoadID {
			t.Error("wrong Kit warmup target")
		}
		if reload.Load() {
			library.mu.Lock()
			delete(library.runtimeByModel, testModel)
			library.mu.Unlock()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model_id": testModel, "instance_id": testLoadID, "probed": true, "reason": "ready", "request": map[string]any{"headers": map[string]string{}, "extra_body": map[string]any{"fixture_pin": map[string]bool{"preload": true}}}})
	})
	base := "http://127.0.0.1:18899/v1"
	row := model(testModel, "loaded")
	row["engine"] = "polystrata"
	row["endpoint"] = map[string]any{"base_url": base}
	servingFixture(row)
	fake.write("status.json", status(row))
	library.Refresh(t.Context())

	if got := library.ProbeRoomWarmup(t.Context(), testModel); got.Request == nil {
		t.Fatal("missing plan for the live instance")
	}
	reload.Store(true)
	if got := library.ProbeRoomWarmup(t.Context(), testModel); got.Probed || got.Request != nil {
		t.Fatal("a stale instance authorized prefill")
	}
}

func TestLibraryRoomWarmupTarget(t *testing.T) {
	fake := newFakeTool(t)
	mPoly := model("poly-room", "loaded")
	mPoly["engine"] = "polystrata"
	mPoly["endpoint"] = map[string]any{"base_url": "http://127.0.0.1:18899/v1", "gateway_model": "localmodels-library/poly-room"}
	servingFixture(mPoly)
	doc := status(mPoly)
	doc["host"].(map[string]any)["ram_total_bytes"] = uint64(16 * 1024 * 1024 * 1024)
	fake.write("status.json", doc)

	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		ProgressInterval: time.Second,
	})
	t.Cleanup(library.Close)

	library.Refresh(context.Background())
	for _, name := range []string{testPiModel, "poly-room"} {
		o := library.roomWarmupTarget(name)
		if o.baseURL != "http://127.0.0.1:18899/v1" {
			t.Fatalf("unexpected target %v", o)
		}
	}
	if o := library.roomWarmupTarget("localmodels/other"); o.instanceID != "" {
		t.Fatal("matched unloaded model")
	}
}

func TestLibraryBeforeModelTeardownCalledBeforeUnloadAndClose(t *testing.T) {
	fake := newFakeTool(t)
	mPoly := model("poly-teardown", "loaded")
	mPoly["engine"] = "polystrata"
	mPoly["endpoint"] = map[string]any{"base_url": "http://127.0.0.1:18901/v1", "gateway_model": "localmodels-library/poly-teardown"}
	servingFixture(mPoly)
	fake.write("status.json", status(mPoly))

	var (
		library           *Library
		teardownCalls     atomic.Int32
		sawLoadedEndpoint atomic.Bool
	)
	record := &recorder{}
	library = New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		RuntimeChanged:   record.runtimeChanged,
		ProgressInterval: time.Second,
		BeforeModelTeardown: func() {
			// Verify the callback runs outside Library.mu and before the unload
			// refreshes the model away from loaded state.
			if library != nil {
				if o := library.roomWarmupTarget("poly-teardown"); o.baseURL == "http://127.0.0.1:18901/v1" {
					sawLoadedEndpoint.Store(true)
				}
			}
			teardownCalls.Add(1)
		},
	})
	t.Cleanup(library.Close)

	library.Refresh(context.Background())
	if teardownCalls.Load() != 0 {
		t.Fatalf("teardownCalls after healthy refresh = %d, want 0", teardownCalls.Load())
	}

	idle, _ := json.Marshal(status(model("poly-teardown", "idle")))
	fake.script("unload", fakeScript{Lines: []fakeLine{{Line: resultLine("poly-teardown")}}, StatusAfter: idle})
	if refusal, answered := library.Act(context.Background(), Action{Name: ActionUnload, Model: "poly-teardown"}, soon()); refusal != nil || !answered {
		t.Fatalf("unload refused=%+v answered=%t", refusal, answered)
	}
	if teardownCalls.Load() < 1 {
		t.Fatalf("BeforeModelTeardown calls on unload = %d, want >= 1", teardownCalls.Load())
	}
	if !sawLoadedEndpoint.Load() {
		t.Fatal("BeforeModelTeardown did not observe loaded endpoint before unload completed (or failed lock re-entry)")
	}

	beforeClose := teardownCalls.Load()
	library.Close()
	if teardownCalls.Load() <= beforeClose {
		t.Fatalf("BeforeModelTeardown was not invoked on Close (before=%d after=%d)", beforeClose, teardownCalls.Load())
	}
}

func reconcileTestWarmups(lib *Library, snapshot *wire.LocalModelsSnapshot, gen uint64) {
	lib.mu.Lock()
	for i := range snapshot.Models {
		m := &snapshot.Models[i]
		if m.State == "loaded" {
			m.Endpoint = &wire.LocalModelEndpoint{BaseURL: "http://127.0.0.1:4000/v1"}
			if lib.runtimeByModel == nil {
				lib.runtimeByModel = make(map[string]runtimeObservation)
			}
			lib.runtimeByModel[m.ID] = runtimeObservation{piModel: m.PiModel, instanceID: "test-load", baseURL: m.Endpoint.BaseURL, warmup: &PrefixWarmupPlan{Steps: []PrefixWarmupStep{{}}}}
		}
	}
	lib.mu.Unlock()
	lib.reconcilePrefixWarmups(snapshot, gen)
}

func TestPrefixWarmupInvalidationCallbacks(t *testing.T) {
	t.Run("library reload, offline unload, cancel, and cancelAll notify after unlocking while Close preserves pins", func(t *testing.T) {
		var mu sync.Mutex
		var invalidated []string
		var lib *Library
		record := func(piModel string) {
			if lib != nil {
				// Re-entering Library via Snapshot verifies Library.mu was released
				// before invoking the callback without racing other goroutines on TryLock.
				_ = lib.Snapshot()
			}
			mu.Lock()
			invalidated = append(invalidated, piModel)
			mu.Unlock()
		}
		takeInvalidated := func() []string {
			mu.Lock()
			defer mu.Unlock()
			out := append([]string(nil), invalidated...)
			invalidated = nil
			return out
		}

		warmed := make(chan string, 4)
		lib = New(Options{
			WarmupPrefix: func(_ context.Context, target PrefixWarmupTarget) (bool, error) {
				warmed <- target.PiModel
				return true, nil
			},
			OnPrefixWarmupInvalidated: record,
		})

		const (
			modelA = "qwen4-24k"
			piA    = "localmodels-lib-qwen4/Qwen4-24K"
			modelB = "qwen4-offline-unloaded"
			piB    = "localmodels-lib-qwen4/Qwen4-Offline"
		)
		loadedSnap := &wire.LocalModelsSnapshot{
			Available:   true,
			ToolVersion: "1.0.0",
			Models: []wire.LocalModel{
				{
					ID:            modelA,
					PiModel:       piA,
					State:         "loaded",
					Engine:        "polystrata",
					ContextTokens: 24 * 1024,
				},
				{
					ID:            modelB,
					PiModel:       piB,
					State:         "idle",
					Engine:        "polystrata",
					ContextTokens: 24 * 1024,
				},
			},
		}
		reconcileTestWarmups(lib, loadedSnap, 0)
		select {
		case got := <-warmed:
			if got != piA {
				t.Fatalf("warmed = %q, want %q", got, piA)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for initial warmup")
		}
		waitFor(t, "initial warmup recorded", func() bool {
			lib.mu.Lock()
			defer lib.mu.Unlock()
			_, ok := lib.prefixWarmed[modelA]
			return ok && len(lib.prefixWarmupInFlight[modelA]) == 0
		})
		// First reconcile evicts stale persisted pins for offline-unloaded models (modelB)
		// without evicting the still-loaded modelA.
		if got := takeInvalidated(); len(got) != 1 || got[0] != piB {
			t.Fatalf("initial reconcile invalidated = %q, want [%q]", got, piB)
		}

		// Context posture reload (24K -> 128K) invalidates prior warmed pin before re-warming.
		reloadedSnap := &wire.LocalModelsSnapshot{
			Available:   true,
			ToolVersion: "1.0.0",
			Models: []wire.LocalModel{
				{
					ID:            modelA,
					PiModel:       piA,
					State:         "loaded",
					Engine:        "polystrata",
					ContextTokens: 128 * 1024,
				},
			},
		}
		reconcileTestWarmups(lib, reloadedSnap, 0)
		select {
		case <-warmed:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for reload warmup")
		}
		if got := takeInvalidated(); len(got) != 1 || got[0] != piA {
			t.Fatalf("reload invalidated = %q, want [%q]", got, piA)
		}

		// Explicit cancelPrefixWarmup invalidates the model's PiModel.
		waitFor(t, "reload warmup recorded", func() bool {
			lib.mu.Lock()
			defer lib.mu.Unlock()
			_, ok := lib.prefixWarmed[modelA]
			return ok && len(lib.prefixWarmupInFlight[modelA]) == 0
		})
		lib.cancelPrefixWarmup(modelA)
		if got := takeInvalidated(); len(got) != 1 || got[0] != piA {
			t.Fatalf("cancelPrefixWarmup invalidated = %q, want [%q]", got, piA)
		}

		// cancelAllPrefixWarmups (used by StopAll and !snapshot.Available) emits empty piModel.
		lib.cancelAllPrefixWarmups()
		if got := takeInvalidated(); len(got) != 1 || got[0] != "" {
			t.Fatalf("cancelAllPrefixWarmups invalidated = %q, want [\"\"]", got)
		}

		// Process teardown via Close must NOT invalidate persisted pins because
		// running PolyStrata model processes outlive Daemon restarts.
		lib.Close()
		if got := takeInvalidated(); len(got) != 0 {
			t.Fatalf("Library.Close invalidated = %q, want none", got)
		}
	})

	t.Run("reload invalidates prior pin before launching replacement warmup", func(t *testing.T) {
		const (
			modelA = "qwen4-24k"
			piA    = "localmodels-lib-qwen4/Qwen4-24K"
		)
		initialEntries := []native.PiSkillEntry{{Name: "alpha", Hint: "Initial hint"}}
		replacementEntries := []native.PiSkillEntry{{Name: "alpha", Hint: "Replacement hint"}}
		cache := native.NewPinnedMinimalSkillsCache()

		var warmupCount atomic.Int32
		replacementDone := make(chan struct{}, 1)
		lib := New(Options{
			WarmupPrefix: func(_ context.Context, target PrefixWarmupTarget) (bool, error) {
				n := warmupCount.Add(1)
				gen := cache.Reserve(target.PiModel)
				if n == 1 {
					cache.Commit(target.PiModel, gen, initialEntries)
					return true, nil
				}
				cache.Commit(target.PiModel, gen, replacementEntries)
				select {
				case replacementDone <- struct{}{}:
				default:
				}
				return true, nil
			},
			OnPrefixWarmupInvalidated: func(piModel string) {
				// Pause briefly so any premature replacement goroutine launched before
				// invalidation would race ahead and be wiped by this Invalidate call.
				time.Sleep(20 * time.Millisecond)
				if piModel == "" {
					cache.InvalidateAll()
					return
				}
				cache.Invalidate(piModel)
			},
		})
		defer lib.Close()

		initialSnap := &wire.LocalModelsSnapshot{
			Available:   true,
			ToolVersion: "1.0.0",
			Models: []wire.LocalModel{
				{
					ID:            modelA,
					PiModel:       piA,
					State:         "loaded",
					Engine:        "polystrata",
					ContextTokens: 24 * 1024,
				},
			},
		}
		reconcileTestWarmups(lib, initialSnap, 0)
		waitFor(t, "initial warmup settled", func() bool {
			lib.mu.Lock()
			defer lib.mu.Unlock()
			_, ok := lib.prefixWarmed[modelA]
			return ok
		})
		if got := cache.Get(piA); !reflect.DeepEqual(got, initialEntries) {
			t.Fatalf("initial cache = %#v, want %#v", got, initialEntries)
		}

		// Reload the same PiModel with a changed fingerprint (32K posture):
		// OnPrefixWarmupInvalidated must complete BEFORE the replacement warm-up
		// goroutine starts so the replacement commit is never wiped.
		reloadedSnap := &wire.LocalModelsSnapshot{
			Available:   true,
			ToolVersion: "1.0.0",
			Models: []wire.LocalModel{
				{
					ID:            modelA,
					PiModel:       piA,
					State:         "loaded",
					Engine:        "polystrata",
					ContextTokens: 32 * 1024,
				},
			},
		}
		reconcileTestWarmups(lib, reloadedSnap, 0)
		select {
		case <-replacementDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for replacement warmup")
		}
		waitFor(t, "replacement warmup settled", func() bool {
			lib.mu.Lock()
			defer lib.mu.Unlock()
			fp, ok := lib.prefixWarmed[modelA]
			return ok && fp.ContextTokens == 32*1024
		})
		if got := cache.Get(piA); !reflect.DeepEqual(got, replacementEntries) {
			t.Fatalf("replacement pin wiped by late invalidation: got=%#v want=%#v", got, replacementEntries)
		}
	})
}

func TestPrefixWarmupSerializesSupersededGoroutines(t *testing.T) {
	const (
		modelA = "qwen4-24k"
		piA    = "localmodels-lib-qwen4/Qwen4-24K"
	)

	g1Entered := make(chan struct{})
	releaseG1 := make(chan struct{})
	g3Entered := make(chan struct{})

	var (
		inWarmup        atomic.Int32
		maxConcurrent   atomic.Int32
		g1Exited        atomic.Bool
		g3SawG1Exited   atomic.Bool
		seenContextsMu  sync.Mutex
		seenContextToks []uint64
	)

	lib := New(Options{
		WarmupPrefix: func(_ context.Context, target PrefixWarmupTarget) (bool, error) {
			cur := inWarmup.Add(1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inWarmup.Add(-1)

			seenContextsMu.Lock()
			seenContextToks = append(seenContextToks, target.ContextTokens)
			seenContextsMu.Unlock()

			switch target.ContextTokens {
			case 24 * 1024:
				close(g1Entered)
				<-releaseG1
				g1Exited.Store(true)
				return false, context.Canceled
			case 64 * 1024:
				g3SawG1Exited.Store(g1Exited.Load())
				close(g3Entered)
				return true, nil
			default:
				t.Errorf("canceled intermediate warmup unexpectedly entered WarmupPrefix (ContextTokens=%d)", target.ContextTokens)
				return false, context.Canceled
			}
		},
	})
	defer lib.Close()

	snapFor := func(ctxTokens uint64) *wire.LocalModelsSnapshot {
		return &wire.LocalModelsSnapshot{
			Available:   true,
			ToolVersion: "1.0.0",
			Models: []wire.LocalModel{
				{
					ID:            modelA,
					PiModel:       piA,
					State:         "loaded",
					Engine:        "polystrata",
					ContextTokens: ctxTokens,
				},
			},
		}
	}

	// Start G1 (24K) and hold it unwinding inside WarmupPrefix.
	reconcileTestWarmups(lib, snapFor(24*1024), 0)
	select {
	case <-g1Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for G1 to enter WarmupPrefix")
	}

	// Supersede G1 with G2 (32K): G2 must wait for G1 rather than entering WarmupPrefix.
	reconcileTestWarmups(lib, snapFor(32*1024), 0)
	waitFor(t, "G2 tracked in flight while waiting on G1", func() bool {
		lib.mu.Lock()
		defer lib.mu.Unlock()
		return len(lib.prefixWarmupInFlight[modelA]) == 2
	})

	// Supersede G2 with G3 (64K) while G1 is still unwinding: G2 exits immediately
	// on ctx cancellation, yet G3 must still wait until G1 finishes exiting.
	reconcileTestWarmups(lib, snapFor(64*1024), 0)
	waitFor(t, "canceled G2 exited while G1 and G3 remain tracked", func() bool {
		lib.mu.Lock()
		defer lib.mu.Unlock()
		return len(lib.prefixWarmupInFlight[modelA]) == 2
	})
	select {
	case <-g3Entered:
		t.Fatal("G3 entered WarmupPrefix before G1 finished unwinding")
	case <-time.After(50 * time.Millisecond):
	}

	// Release G1; G3 must only enter after G1 has completely exited WarmupPrefix.
	close(releaseG1)
	select {
	case <-g3Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for G3 to enter WarmupPrefix after G1 exited")
	}
	waitFor(t, "G3 warmed and prefixWarmupInFlight cleaned up", func() bool {
		lib.mu.Lock()
		defer lib.mu.Unlock()
		fp, ok := lib.prefixWarmed[modelA]
		return ok && fp.ContextTokens == 64*1024 && len(lib.prefixWarmupInFlight) == 0
	})

	if !g3SawG1Exited.Load() {
		t.Fatal("G3 entered WarmupPrefix before G1 exited")
	}
	if got := maxConcurrent.Load(); got != 1 {
		t.Fatalf("maxConcurrent WarmupPrefix = %d, want 1", got)
	}
	seenContextsMu.Lock()
	gotContexts := append([]uint64(nil), seenContextToks...)
	seenContextsMu.Unlock()
	wantContexts := []uint64{24 * 1024, 64 * 1024}
	if !reflect.DeepEqual(gotContexts, wantContexts) {
		t.Fatalf("WarmupPrefix context sequence = %v, want %v", gotContexts, wantContexts)
	}
}

func TestPrefixWarmupCancelFailsClosedBeforeFirstRefresh(t *testing.T) {
	var mu sync.Mutex
	var invalidated []string
	lib := New(Options{
		OnPrefixWarmupInvalidated: func(piModel string) {
			mu.Lock()
			invalidated = append(invalidated, piModel)
			mu.Unlock()
		},
	})
	defer lib.Close()

	take := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), invalidated...)
		invalidated = nil
		return out
	}

	// Before the first Refresh populates l.current, cancelPrefixWarmup cannot
	// resolve modelID to its PiModel and must fail closed with "".
	lib.cancelPrefixWarmup("qwen4-24k")
	if got := take(); !reflect.DeepEqual(got, []string{""}) {
		t.Fatalf("cold-startup cancelPrefixWarmup invalidated = %q, want [\"\"]", got)
	}

	// Once l.current is populated, cancelPrefixWarmup narrows invalidation to
	// the model's exact PiModel selector.
	const piModel = "localmodels-lib-qwen4/Qwen4-24K"
	lib.mu.Lock()
	lib.current = &wire.LocalModelsSnapshot{
		Available: true,
		Models: []wire.LocalModel{
			{ID: "qwen4-24k", PiModel: piModel, State: "loaded"},
		},
	}
	lib.mu.Unlock()

	lib.cancelPrefixWarmup("qwen4-24k")
	if got := take(); !reflect.DeepEqual(got, []string{piModel}) {
		t.Fatalf("post-refresh cancelPrefixWarmup invalidated = %q, want [%q]", got, piModel)
	}
}
