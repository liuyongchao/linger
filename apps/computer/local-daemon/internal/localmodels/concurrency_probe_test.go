package localmodels

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func uint64Ptr(v uint64) *uint64 { return &v }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestKitProbeServesImmediatelyAndDefersWarmup(t *testing.T) {
	fake := newFakeTool(t)
	published := &recorder{}
	lib := newLibrary(t, fake, published, time.Second)
	warmed := make(chan string, 2)
	lib.warmupPrefix = func(ctx context.Context, target PrefixWarmupTarget) (bool, error) {
		warmed <- target.ModelID
		return true, nil
	}
	row := model(testModel, "loaded")
	withWarmup(row)
	row["concurrency"] = 2
	after, _ := json.Marshal(status(row))
	key := strings.Repeat("d", 64)
	row["runtime"].(map[string]any)["probe_key"] = key
	fake.write("status.json", status(row))
	release := make(chan struct{})
	var calls atomic.Int32
	fake.serveRuntime(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/runtimes/"+testModel+"/capacity" || r.Header.Get(kitInstanceHeader) != testLoadID {
			t.Error("wrong capacity target")
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fake.write("status.json", json.RawMessage(after))
		_ = json.NewEncoder(w).Encode(map[string]any{"model_id": testModel, "instance_id": testLoadID, "probe_usage": [][2]int{{12, 3}}})
	})
	for range 2 {
		got := modelState(lib.Refresh(t.Context()), testModel)
		if got == nil || got.State != "loaded" || got.Endpoint == nil || got.Concurrency == nil || *got.Concurrency != 1 || got.ConcurrencyProbing != nil || len(warmed) > 0 {
			t.Fatalf("bad pending state %+v", got)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := lib.EnsureLoaded(ctx, testPiModel); err != nil {
		t.Fatalf("first chat waited for capacity: %v", err)
	}
	close(release)
	// Refresh can start warm-up before publishing the measured capacity.
	waitFor(t, "probe refresh and prefill", func() bool {
		got := modelState(published.last(), testModel)
		return len(warmed) == 1 && got != nil && got.State == "loaded" && got.Endpoint != nil &&
			got.Concurrency != nil && *got.Concurrency == 2 && got.ConcurrencyProbing == nil
	})
	count := calls.Load()
	if count != 1 {
		t.Fatalf("got %d probes", count)
	}
}

func TestKitProbeUnknownAndReload(t *testing.T) {
	fake := newFakeTool(t)
	published := &recorder{}
	lib := newLibrary(t, fake, published, time.Second)
	release := make(chan struct{}, 1)
	fake.serveRuntime(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	row := model(testModel, "loaded")
	row["concurrency"] = 4
	servingFixture(row)["probe_key"] = strings.Repeat("f", 64)
	for _, id := range []string{testLoadID, strings.Repeat("b", 32)} {
		row["instance_id"] = id
		fake.write("status.json", status(row))
		if got := modelState(lib.Refresh(t.Context()), testModel); got == nil || got.State != "loaded" || got.Concurrency == nil || *got.Concurrency != 1 {
			t.Fatalf("not pending %+v", got)
		}
		release <- struct{}{}
		// Wait for publication, not just process exit. The completion refresh
		// must consume the old row before we replace it with the next load.
		waitFor(t, "inconclusive probe refresh", func() bool {
			lib.mu.Lock()
			defer lib.mu.Unlock()
			return lib.probes[testModel] == nil
		})
		if got := modelState(lib.Refresh(t.Context()), testModel); got == nil || got.State != "loaded" || got.Concurrency == nil || *got.Concurrency != 1 {
			t.Fatalf("not conservative %+v", got)
		}
	}
}

func TestKitProbeCancelledOnUnload(t *testing.T) {
	fake := newFakeTool(t)
	lib := newLibrary(t, fake, &recorder{}, time.Second)
	row := model(testModel, "loaded")
	servingFixture(row)["probe_key"] = strings.Repeat("f", 64)
	fake.write("status.json", status(row))
	var started atomic.Bool
	fake.serveRuntime(func(w http.ResponseWriter, r *http.Request) {
		started.Store(true)
		<-r.Context().Done()
	})
	lib.Refresh(t.Context())
	waitFor(t, "probe running", started.Load)
	fake.write("status.json", status(model(testModel, "idle")))
	lib.Refresh(t.Context())
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if len(lib.probes) != 0 || len(lib.probeAttempts) != 0 || len(lib.runtimeByModel) != 0 {
		t.Fatal("unload retained probe or runtime")
	}
}
