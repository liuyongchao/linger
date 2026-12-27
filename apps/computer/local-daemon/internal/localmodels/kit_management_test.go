package localmodels

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The actual supervised Kit reads isolated state. No weights or engines are needed.
func TestKitManagementAcrossSetupAndDaemon(t *testing.T) {
	tool, env := lifecycleKit(t)
	if !tool.hasManagement() {
		t.Skip("Kit predates HTTP management")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	doc, err := InspectSetup(ctx, *tool, env, SetupInspectOptions{})
	if err != nil || !doc.OK || !doc.IncludeModels || !json.Valid(doc.Library) {
		t.Fatalf("setup inspect: %v, %+v", err, doc.Error)
	}
	const missing = "not-in-the-catalog:ZZ"
	check, err := CheckSetupModel(ctx, *tool, env, missing, false)
	if err != nil || check.Code != "MODEL_UNKNOWN" {
		t.Fatalf("setup check: %v, %+v", err, check)
	}
	lib := New(Options{Tool: tool, Environment: env, IdleUnloadTTL: -1})
	defer lib.Close()
	c, err := lib.modelClient(ctx, tool, lib.toolHandle.Generation())
	if err != nil || c == nil || c.management == "" || c.management == c.token {
		t.Fatal("missing private Kit management credential", err)
	}
	if _, _, err := c.runManagement(ctx, libraryActions, map[string]string{"action": "load", "model": "--help"}); err == nil {
		t.Fatal("invalid action accepted")
	}
	var buf strings.Builder
	result, err := streamLibraryAction(ctx, lib, Action{Name: ActionLoad, Model: missing}, &buf)
	if err != nil || result == nil || result.Event != "error" || result.Code != "MODEL_UNKNOWN" {
		t.Fatalf("worker failure: %+v %v %s", result, err, buf.String())
	}
	deadline, _ := ctx.Deadline()
	if refusal, answered := lib.Act(ctx, Action{Name: ActionDownload, Model: missing}, deadline); !answered || refusal == nil || refusal.Code != "MODEL_UNKNOWN" {
		t.Fatalf("download refusal: %+v, answered=%v", refusal, answered)
	}
	gpu := false
	speech := NewSpeech(SpeechOptions{Library: lib, Environment: env})
	defer speech.Close()
	tts := NewTts(TtsOptions{Library: lib, Environment: env})
	defer tts.Close()
	if refusal, ok := speech.Act(ctx, SpeechAction{Name: SpeechActionConfigure, UseGPU: &gpu, IncludeGPUEngine: &gpu}, deadline); !ok || refusal != nil {
		t.Fatalf("speech configure: %+v", refusal)
	}
	if refusal, ok := tts.Act(ctx, TtsAction{Name: TtsActionConfigure, UseGPU: &gpu, IncludeGPUEngine: &gpu}, deadline); !ok || refusal != nil {
		t.Fatalf("TTS configure: %+v", refusal)
	}
	// Web clients may send any setting with any action, but the Kit rejects those the verb does not use.
	keep := int64(900)
	for _, name := range []string{SpeechActionLoad, SpeechActionDownload} {
		if refusal, ok := speech.Act(ctx, SpeechAction{Name: name, Model: missing, UseGPU: &gpu, KeepLoadedSeconds: &keep, Language: "en", IncludeGPUEngine: &gpu}, deadline); !ok || refusal == nil || refusal.Code == CodeToolFailed {
			t.Errorf("speech %s: %+v", name, refusal)
		}
		if refusal, ok := tts.Act(ctx, TtsAction{Name: name, Model: missing, UseGPU: &gpu, KeepLoadedSeconds: &keep, Language: "en", IncludeGPUEngine: &gpu}, deadline); !ok || refusal == nil || refusal.Code == CodeToolFailed {
			t.Errorf("TTS %s: %+v", name, refusal)
		}
	}
	if refusal, ok := speech.Act(ctx, SpeechAction{Name: SpeechActionUnload, Model: missing}, deadline); !ok || refusal != nil {
		t.Errorf("speech unload: %+v", refusal)
	}
	if refusal, ok := tts.Act(ctx, TtsAction{Name: TtsActionUnload, Model: missing}, deadline); !ok || refusal != nil {
		t.Errorf("TTS unload: %+v", refusal)
	}
}

func TestKitManagementReconnectOnlyReadsEvents(t *testing.T) {
	var posts, reads int
	var key string
	const owner = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+owner {
			t.Error("wrong credential")
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == libraryActions:
			posts++
			key = r.Header.Get("X-LocalModels-Request")
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprintf(w, "{\"job_id\":%q}", key)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/jobs/"+key+"/events":
			reads++
			_, _ = fmt.Fprintln(w, "{\"data\":1}")
			if reads > 1 {
				_, _ = fmt.Fprintln(w, "{\"data\":2}\n{\"exit_code\":7}")
			}
		default:
			t.Errorf("unexpected call %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client, err := NewKitClient(srv.URL, strings.Repeat("b", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err = client.startJob(t.Context(), libraryActions, Action{}); err == nil {
		t.Fatal("independent connection accepted management")
	}
	client.management = owner
	job, err := client.startJob(t.Context(), libraryActions, Action{Name: ActionLoad, Model: "example"})
	if err != nil {
		t.Fatal(err)
	}
	var got string
	code, err := job.follow(t.Context(), func(data []byte) { got += string(data) })
	if err != nil || code != 7 || got != "12" || posts != 1 || reads != 2 {
		t.Fatalf("exit %d, events %q, posts %d, reads %d: %v", code, got, posts, reads, err)
	}
}

func TestKitManagementModelLifecycle(t *testing.T) {
	tool, env := lifecycleKit(t)
	if !tool.hasManagement() {
		t.Skip("Kit predates HTTP management")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	env["LOCALMODELS_DEBUG"] = "simulate:download_ms=150,load_ms=20,vram_gb=24"
	lib := oneShotLibrary(tool, env, "")
	defer lib.Close()
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if _, err := lib.StopAll(cleanup, StopOptions{}); err != nil {
			t.Error(err)
		}
	}()
	// The setup worker simulates the GPU used for downloads. The server's
	// status endpoint can report the real host, including a CPU-only runner.
	setup, err := InspectSetup(ctx, *tool, env, SetupInspectOptions{})
	var snapshot struct {
		Debug  struct{ Mode string }
		Models []struct {
			ID            string
			Fit           string
			DownloadBytes int64 `json:"download_bytes"`
			Availability  struct{ Downloadable bool }
		}
	}
	if err != nil || !setup.OK || !setup.IncludeModels || json.Unmarshal(setup.Library, &snapshot) != nil || snapshot.Debug.Mode != "simulate" {
		t.Fatal("missing simulated Kit library", err)
	}
	// Simulated downloads still size the files on disk. Windows may zero-fill
	// them, so use the smallest loadable model regardless of catalog order.
	var model string
	var smallest int64
	for _, item := range snapshot.Models {
		if !item.Availability.Downloadable || item.Fit == "none" || item.DownloadBytes <= 0 {
			continue
		}
		if smallest == 0 || item.DownloadBytes < smallest {
			model, smallest = item.ID, item.DownloadBytes
		}
	}
	if model == "" {
		t.Fatal("no simulated model")
	}
	var events strings.Builder
	result, err := streamLibraryAction(ctx, lib, Action{Name: ActionDownload, Model: model}, &events)
	if err != nil || result == nil || result.Event != "result" || result.State != "loaded" || !strings.Contains(events.String(), "\"progress\"") {
		t.Fatalf("download: %+v %v %s", result, err, events.String())
	}
	raw, code, err := lib.runOnce(ctx, Action{Name: ActionRefresh})
	var managed libraryStatus
	if err != nil || code != 0 || json.Unmarshal(raw, &managed) != nil || managed.Debug == nil || managed.Debug.Mode != "simulate" || len(managed.Models) == 0 {
		t.Fatal("missing managed library status", err)
	}
	for _, name := range []string{ActionUnload, ActionLoad, ActionUnload, ActionRemove} {
		data, code, err := lib.runOnce(ctx, Action{Name: name, Model: model})
		if err != nil || code != 0 || !json.Valid(data) {
			t.Fatalf("%s: code=%d err=%v %s", name, code, err, data)
		}
	}
}
