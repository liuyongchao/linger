package localmodels

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/kitfixture"
)

func TestLoadedPiModelInstance(t *testing.T) {
	fake := newFakeTool(t)
	library := newEnsureLibrary(t, fake, 0)
	direct := NormalizeLocalPiModel(testPiModel)
	reload := func(state, url string) *PiModelInstance {
		t.Helper()
		row := model(testModel, state)
		if url != "" {
			row["endpoint"] = map[string]any{"base_url": url}
		}
		fake.write("status.json", status(row))
		library.Refresh(t.Context())
		return library.LoadedPiModel(direct)
	}
	if got := library.LoadedPiModel(direct); got != nil {
		t.Fatal("unknown selector matched")
	}
	original := reload("loaded", "")
	if original == nil || library.LoadedPiModel(testPiModel) != original || reload("loaded", "") != original {
		t.Fatal("a status refresh or legacy selector changed load identity")
	}
	for _, name := range []string{"localmodels-lib-unowned/model", "localmodels-byok/model", "cloud/model", ""} {
		if library.LoadedPiModel(name) != nil {
			t.Fatalf("unowned selector %q matched", name)
		}
	}
	if reload("idle", "") != nil {
		t.Fatal("idle model matched")
	}
	reloaded := reload("loaded", "")
	if reloaded == nil || reloaded == original {
		t.Fatal("reload at the same endpoint reused load identity")
	}
	moved := reload("loaded", "http://127.0.0.1:18101/v1")
	if moved == nil || moved == reloaded {
		t.Fatal("changed endpoint reused load identity")
	}
	library.markModelsUnloaded(map[string]struct{}{testModel: {}})
	if library.LoadedPiModel(direct) != nil {
		t.Fatal("unload retained instance")
	}
}

func observeCacheModel(lib *Library, id string) *PiModelInstance {
	selector := localPiProviderPrefix + id + "/model"
	lib.mu.Lock()
	lib.observePiModelLocked(id, selector, "http://127.0.0.1:18101/v1")
	lib.mu.Unlock()
	return lib.LoadedPiModel(selector)
}

func TestKitCacheLifecycle(t *testing.T) {
	fake := newFakeTool(t)
	fake.tool.Python = kitfixture.Python(t)
	module := filepath.Join(fake.tool.ModuleDirectory, "localmodels")
	if err := os.MkdirAll(module, 0o700); err != nil {
		t.Fatal(err)
	}
	code := `import json, os, sys, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
class Cache(BaseHTTPRequestHandler):
    def do_GET(self):
        model = self.path.split("/")[3]
        if model == "exit":
            os._exit(1)
        if model == "hang":
            time.sleep(5)
        doc = dict(schema="localmodels.conversation-cache/v1", model_id=model, present=model == "hit", future=1)
        if model == "mismatch": doc["model_id"]="other"
        if model == "large": doc["other"]="x"*4097
        if model == "wrong-schema": doc["schema"]="v2"
        if model == "null": doc["present"]=None
        if model == "string": doc["present"]="false"
        self.send_response(500 if model=="error" else 200)
        self.end_headers()
        self.wfile.write(json.dumps(doc).encode())
ThreadingHTTPServer.request_queue_size=64
server=ThreadingHTTPServer(("127.0.0.1",0),Cache)
threading.Thread(target=server.serve_forever,daemon=True).start()
print(json.dumps(dict(schema="localmodels.model-server/v1",token="x"*40,management_token="y"*40,chat=True,audio=True,capacity=True,port=server.server_port)),flush=True)
sys.stdin.read()
`
	for name, body := range map[string]string{"__init__.py": "", "model_server.py": code} {
		if err := os.WriteFile(filepath.Join(module, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lib := New(Options{Tool: &fake.tool, IdleUnloadTTL: -1, Environment: map[string]string{"PATH": os.Getenv("PATH")}})
	t.Cleanup(lib.Close)
	instances := make(map[string]*PiModelInstance)
	unloaded := make(map[string]struct{})
	for _, id := range []string{"hit", "miss", "mismatch", "wrong-schema", "string", "null", "error", "exit", "large", "hang"} {
		instances[id] = observeCacheModel(lib, id)
		unloaded[id] = struct{}{}
	}
	lookup := func(id string, known bool) {
		t.Helper()
		got, ok := lib.HasConversationCache(t.Context(), instances[id])
		if ok != known || got != (id == "hit" && known) {
			t.Errorf("%s: present=%t known=%t", id, got, ok)
		}
	}
	lib.mu.Lock()
	lib.syncKitProcessLocked()
	lib.mu.Unlock()
	lib.wg.Wait()
	first := lib.kitProcess
	if first == nil {
		t.Fatal("model discovery did not start the server")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, ok := lib.HasConversationCache(ctx, instances["hit"]); ok {
		t.Fatal("cancelled lookup returned evidence")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { lookup("hit", true) })
		wg.Go(func() { lookup("miss", true) })
	}
	wg.Wait()
	if first != lib.kitProcess {
		t.Fatal("concurrent lookups did not share the server")
	}
	lib.toolHandle.Swap(&fake.tool)
	lookup("miss", true)
	select {
	case <-first.done:
	default:
		t.Fatal("Kit replacement retained the old process")
	}
	for _, id := range []string{"mismatch", "wrong-schema", "string", "null", "error", "exit", "large", "hang"} {
		lookup(id, false)
		if id == "exit" {
			select {
			case <-lib.kitProcess.done:
			case <-time.After(3 * time.Second):
				t.Fatal("server did not exit")
			}
		}
		lookup("hit", true)
	}
	lib.kitGate <- struct{}{}
	lib.markModelsUnloaded(unloaded)
	<-lib.kitGate
	lib.wg.Wait()
	if lib.kitProcess != nil {
		t.Fatal("idle library kept the server")
	}
	lookup("hit", false)
	if lib.kitProcess != nil {
		t.Fatal("retired load started another server")
	}
	next := observeCacheModel(lib, "hit")
	lookup("hit", false)
	instances["hit"] = next
	lookup("hit", true)
	server := lib.kitProcess
	lib.resetStateAfterStop(fake.state)
	lib.wg.Wait()
	select {
	case <-server.done:
	default:
		t.Fatal("stop retained the cache server")
	}
	lib.Close()
	lookup("miss", false)
}

func TestLoadedPiModelInstanceFromRuntimeIndex(t *testing.T) {
	fake := newFakeTool(t)
	library := newEnsureLibrary(t, fake, 0)
	library.backgroundRefresh = func() {}
	deploy := filepath.Join(t.TempDir(), "deployments", "model-18100")
	key := filepath.Join(deploy, "api-key")
	if err := os.MkdirAll(deploy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("test-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeRuntimeIndex(t, fake.state, map[string]any{
		"schema": runtimeIndexSchemaV1,
		"models": []any{map[string]any{
			"id": testModel, "state": "loaded", "pi_model": NormalizeLocalPiModel(testPiModel),
			"base_url": "http://127.0.0.1:18100/v1", "api_key_file": key,
		}},
	})
	if err := library.EnsureLoaded(t.Context(), testPiModel); err != nil {
		t.Fatal(err)
	}
	instance := library.LoadedPiModel(testPiModel)
	if instance == nil || len(recordedCalls(fake)) != 0 {
		t.Fatal("disk fast path did not establish load identity")
	}
	row := model(testModel, "loaded")
	servingFixture(row)
	fake.write("status.json", status(row))
	library.Refresh(t.Context())
	if library.LoadedPiModel(testPiModel) != instance {
		t.Fatal("refresh after disk fast path changed load identity")
	}
}
