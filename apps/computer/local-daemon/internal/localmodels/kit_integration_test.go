package localmodels

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/kitfixture"
)

// Use real Kit processes and isolated load records. Only the engines are doubles.
func TestKitHTTPAcrossDeployments(t *testing.T) {
	python, module := kitfixture.Paths(t)
	home := t.TempDir()
	tool := &Tool{Python: python, ModuleDirectory: module, StateDirectory: filepath.Join(home, "state"), BaseDirectory: filepath.Join(home, "models")}
	if !tool.hasModule("model_audio.py") {
		t.Skip("Kit predates the audio HTTP contract")
	}
	env := map[string]string{"PATH": os.Getenv("PATH"), "HOME": home, "USERPROFILE": home, "LOCALMODELS_DEBUG": "simulate"}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	const id = "inkling-2-mini-iq3xxs:UD-IQ3_XXS"
	const alias = "kit-test"
	wav := makeTinyWav(22050, 16)
	upstream := testKitEngines(t, alias, wav)
	defer upstream.Close()
	writeTestKitDeployment(t, tool, env, upstream, id, alias)

	local := New(Options{Tool: tool, StateDirectory: tool.StateDirectory, Environment: env, IdleUnloadTTL: -1})
	defer local.Close()
	client, err := local.modelClient(ctx, tool, local.toolHandle.Generation())
	if err != nil || !client.audio {
		t.Fatalf("missing parent audio handshake: %v", err)
	}
	independent := independentTestKit(t, ctx, tool, env)
	if _, err := independent.get(ctx, "/v1/library/status", "", maxStatusOutputBytes); err == nil {
		t.Fatal("private status exposed")
	}
	state := t.TempDir()
	remote := New(Options{StateDirectory: state})
	defer remote.Close()
	source := NewModelSource(ModelSourceOptions{StateDirectory: state, OneShot: true})
	defer source.Close()
	apply := ModelSourceApply{Mode: "local", LocalModelID: id, RemoteKit: independent}
	status, err := source.Apply(ctx, apply)
	if err != nil {
		t.Fatal(err)
	}
	if remote.remoteAudioSelector() != "" {
		t.Fatal("chat enabled remote audio")
	}
	chatOnly := NewSpeech(SpeechOptions{Library: remote})
	defer chatOnly.Close()
	encoded := base64.StdEncoding.EncodeToString(wav)
	if _, err := chatOnly.Transcribe(ctx, SpeechTranscribeRequest{AudioWavBase64: encoded}); err == nil {
		t.Fatal("chat-only selection forwarded audio")
	}
	apply.RemoteAudio = true
	if _, err := source.Apply(ctx, apply); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(ManagedPiDir(state), "models.json")); err != nil {
		t.Fatal(err)
	}
	if err := remote.EnsureLoaded(ctx, status.RuntimeModel); err != nil {
		t.Fatal(err)
	}
	for _, pair := range []struct {
		name string
		lib  *Library
		c    *KitClient
	}{{"parent", local, client}, {"independent", remote, independent}} {
		t.Run(pair.name, func(t *testing.T) {
			models, err := pair.c.Runtimes(ctx)
			if err != nil || len(models) != 1 || models[0].Resources.Window != 32768 {
				t.Fatalf("runtime list: %v count=%d", err, len(models))
			}
			if _, err := pair.c.request(ctx, http.MethodPost, "/v1/chat/completions", models[0].InstanceID, []byte(fmt.Sprintf(`{"model":%q}`, id)), 4096); err != nil {
				t.Fatal(err)
			}
			direct := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Errorf("bypassed Kit HTTP for %s", req.URL.Path)
				return nil, http.ErrNotSupported
			})}
			speech := NewSpeech(SpeechOptions{Library: pair.lib, HTTPClient: direct})
			defer speech.Close()
			tts := NewTts(TtsOptions{Library: pair.lib, HTTPClient: direct})
			defer tts.Close()
			asr, synth := speech.Refresh(ctx), tts.Refresh(ctx)
			if !asr.Available || !synth.Available {
				t.Fatal("missing audio snapshots")
			}
			for _, flag := range []*bool{asr.Remote, synth.Remote} {
				if (flag != nil && *flag) != (pair.lib == remote) {
					t.Fatal("incorrect audio ownership")
				}
			}
			if !speech.RefreshRuntime(ctx).Available || !tts.RefreshRuntime(ctx).Available {
				t.Fatal("audio runtime refresh failed")
			}
			if pair.lib == remote {
				if len(synth.Models) != 1 || len(synth.Models[0].Voices) == 0 {
					t.Fatal("remote catalog lacks installed voices")
				}
				if refusal, _ := speech.Act(ctx, SpeechAction{Name: SpeechActionUnload}, time.Time{}); refusal == nil {
					t.Fatal("accepted a remote lifecycle action")
				}
			}
			transcribed, err := speech.Transcribe(ctx, SpeechTranscribeRequest{AudioWavBase64: encoded})
			if err != nil || transcribed.Text != "transcript" {
				t.Fatalf("ASR: %v", err)
			}
			req := TtsSynthesizeRequest{Input: "sample"}
			result, err := tts.Synthesize(ctx, req)
			if err != nil || result.SampleRate != 22050 || result.AudioWavBase64 != encoded || result.Voice != "zf_001" {
				t.Fatalf("TTS: %v", err)
			}
			var pcm []byte
			_, err = tts.SynthesizeStream(ctx, req, func(meta TtsStreamMeta, data []byte) error {
				if meta.SampleRate != 22050 || len(data)%2 != 0 {
					t.Error("invalid PCM frame")
				}
				pcm = append(pcm, data...)
				return nil
			})
			if err != nil || !bytes.Equal(pcm, []byte{1, 2, 3, 4}) {
				t.Fatalf("PCM: %v", err)
			}
			ws, err := dialTestTranscription(ctx, pair.c)
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
			if err := ws.WriteMessage(websocket.BinaryMessage, pcm); err != nil {
				t.Fatal(err)
			}
			_, got, err := ws.ReadMessage()
			if err != nil || !bytes.Equal(got, pcm) {
				t.Fatalf("streaming ASR: %v", err)
			}
		})
	}
	// A teardown requested while two audio calls are in flight is retried
	// exactly when the last call releases the supervised connection.
	releaseOne, releaseLast := local.holdKit(), local.holdKit()
	local.mu.Lock()
	local.syncKitProcessLocked()
	local.mu.Unlock()
	waitFor(t, "deferred Kit retirement", func() bool {
		local.mu.Lock()
		defer local.mu.Unlock()
		return local.kitStopDeferred && !local.kitSyncPending
	})
	releaseOne()
	select {
	case <-client.done:
		t.Fatal("retired Kit while audio was still active")
	default:
	}
	releaseLast()
	waitFor(t, "Kit exit after audio", func() bool {
		select {
		case <-client.done:
			return true
		default:
			return false
		}
	})

	if !local.Refresh(ctx).Available || len(local.Specs()) != 1 {
		t.Fatal("missing supervised chat binding")
	}
	first := local.Specs()[0]
	path := filepath.Join(tool.StateDirectory, "library", "models", strings.ReplaceAll(id, ":", "_")+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		// Another load inherits the exact same address and model alias.
		record["loaded_at"] = fmt.Sprintf("2026-01-01T00:00:0%dZ", i)
		if err := writePrivateJSON(path, record); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			if err := local.EnsureLoaded(ctx, first.PiModel); err != nil {
				t.Fatal(err)
			}
		} else if !local.IsLoadedHealthy(ctx, first.PiModel) {
			t.Fatal("non-waking check lost the replaced load")
		}
		next := local.Specs()
		entry := readManagedPiModels(ManagedPiDir(tool.StateDirectory))[first.Provider]
		if len(next) != 1 || next[0].runtime.instanceID == first.runtime.instanceID || entry.Headers[kitInstanceHeader] != next[0].runtime.instanceID {
			t.Fatal("retained a stale instance on a reused endpoint")
		}
		first = next[0]
	}
	if err := os.Remove(connectionPath(state, independent.remoteProvider(id))); err != nil {
		t.Fatal(err)
	}
	if _, err := chatOnly.Transcribe(ctx, SpeechTranscribeRequest{AudioWavBase64: encoded}); err == nil {
		t.Fatal("used Pi credentials after removing the explicit audio connection")
	}
}

// Use the real independent handler on an ephemeral port without reserving a fixed test port.
func independentTestKit(t *testing.T, ctx context.Context, tool *Tool, env map[string]string) *KitClient {
	t.Helper()
	cmd := tool.commandArgs(env, []string{"-P", "-s", "-S", "-c", `
from localmodels.model_server import ModelServer
import sys
with ModelServer(sys.argv[1], "x"*43, parent=False) as server:
    print(server.server_port,flush=True)
    server.serve_forever()
`, tool.BaseDirectory})
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	t.Cleanup(func() { stop(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	var port int
	if _, err := fmt.Fscan(pipe, &port); err != nil {
		t.Fatal(err)
	}
	c, err := NewKitClient(fmt.Sprintf("http://127.0.0.1:%d", port), strings.Repeat("x", 43))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func testKitEngines(t *testing.T, alias string, wav []byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		key := "engine"
		switch {
		case strings.HasPrefix(r.URL.Path, kitASR), r.URL.Path == "/v1/speech/status":
			key = "speech"
		case strings.HasPrefix(r.URL.Path, kitTTS), r.URL.Path == "/v1/tts/status", r.URL.Path == "/v1/audio/voices":
			key = "tts"
		}
		if (key != "engine" || r.Method == http.MethodPost) && r.Header.Get("Authorization") != "Bearer "+key+"-key" {
			t.Errorf("wrong credential scope at %s", r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/health", "/v1/health":
			_, _ = fmt.Fprint(w, `{"status":"ok"}`)
		case "/v1/speech/status":
			_, _ = fmt.Fprint(w, `{"running":true,"state":"loaded","active_model":"qwen3-asr-0.6b","requested_device":"gpu","effective_device":"metal"}`)
		case "/v1/tts/status":
			_, _ = fmt.Fprint(w, `{"running":true,"state":"loaded","active_model":"kokoro-v1.0-int8","requested_device":"gpu","effective_device":"metal"}`)
		case "/v1/audio/voices":
			_, _ = fmt.Fprint(w, `{"source":"worker","voices":[{"id":"zf_001","name":"sample"}]}`)
		case kitASR:
			part, _, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			defer part.Close()
			data, _ := io.ReadAll(part)
			if !bytes.Equal(data, wav) {
				t.Error("changed multipart payload")
			}
			_, _ = fmt.Fprint(w, `{"text":"transcript","model":"qwen3-asr-0.6b","segments":[]}`)
		case kitASR + "/stream":
			var upgrade websocket.Upgrader
			conn, err := upgrade.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			if mt, data, err := conn.ReadMessage(); err == nil {
				_ = conn.WriteMessage(mt, data)
			}
		case kitTTS:
			var body struct {
				Stream bool
				Input  string
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Input != "sample" {
				t.Error("invalid synthesis payload")
			}
			w.Header().Set("X-Audio-Sample-Rate", "22050")
			w.Header().Set("X-TTS-Voice", "zf_001")
			if body.Stream {
				w.Header().Set("Content-Type", "audio/pcm")
				_, _ = w.Write([]byte{1, 2, 3})
				w.(http.Flusher).Flush()
				_, _ = w.Write([]byte{4})
			} else {
				w.Header().Set("Content-Type", "audio/wav")
				_, _ = w.Write(wav)
			}
		case "/v1/chat/completions":
			var body struct{ Model string }
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != alias {
				t.Error("Kit did not translate the alias")
			}
			_, _ = fmt.Fprint(w, `{"choices":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func writeTestKitDeployment(t *testing.T, tool *Tool, env map[string]string, upstream *httptest.Server, id, alias string) {
	t.Helper()
	// The fake sidecars run inside this test binary. Bind their receipts to its real identity.
	raw, err := tool.commandArgs(env, []string{"-P", "-s", "-S", "-c", `
import json, sys
from localmodels import __version__, process_identity
print(json.dumps({"tool_version": __version__, "process_identity": process_identity.inspect(int(sys.argv[1]))}))
`, fmt.Sprint(os.Getpid())}).Output()
	var receipt map[string]any
	if err != nil || json.Unmarshal(raw, &receipt) != nil || receipt["process_identity"] == nil {
		t.Fatalf("test sidecar receipt: %v", err)
	}
	receipt["pid"], receipt["base_url"] = os.Getpid(), upstream.URL
	for _, kind := range []string{"engine", "speech", "tts"} {
		dir := filepath.Join(tool.StateDirectory, kind)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		key := filepath.Join(dir, "api-key")
		if err := os.WriteFile(key, []byte(kind+"-key"), 0600); err != nil {
			t.Fatal(err)
		}
		if kind != "engine" {
			receipt["key_file"] = key
			if err := writePrivateJSON(filepath.Join(dir, "runtime.json"), receipt); err != nil {
				t.Fatal(err)
			}
		}
	}
	type obj = map[string]any
	plan := obj{
		"schema": "localmodels.plan/v1", "name": "test", "host": "local",
		"created_at": "", "facts_collected_at": "", "hostname": "localhost",
		"model": obj{
			"id": id, "display_name": "Test", "repo": "test", "quant": "UD-IQ3_XXS",
			"model_id": "inkling-2-mini-iq3xxs", "validated": true, "download_bytes": 1,
		},
		"engine": obj{"source": "release", "build": "test", "binary": "/test"},
		"files":  []any{}, "warnings": []any{}, "placement": obj{},
		"launch":   obj{"window": 32768, "slots": 1},
		"endpoint": obj{"base_url": upstream.URL + "/v1", "model": alias},
		"service": obj{
			"name": "test", "kind": "process", "deploy_dir": filepath.Join(tool.StateDirectory, "engine"),
			"port": upstream.Listener.Addr().(*net.TCPAddr).Port, "bind": "127.0.0.1",
			"argv": []string{}, "env": obj{},
		},
	}
	record := obj{
		"schema": "localmodels.library-model/v2", "id": id, "catalog_id": "inkling-2-mini-iq3xxs",
		"quant": "UD-IQ3_XXS", "pool": "unified", "state": "loaded",
		"updated_at": "2026-01-01T00:00:00Z", "plan": plan,
	}
	if err := writePrivateJSON(filepath.Join(tool.StateDirectory, "library", "models", strings.ReplaceAll(id, ":", "_")+".json"), record); err != nil {
		t.Fatal(err)
	}
}

func dialTestTranscription(ctx context.Context, c *KitClient) (*websocket.Conn, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	target := "ws" + strings.TrimPrefix(c.origin, "http") + kitASR + "/stream"
	stream, resp, err := dialer.DialContext(ctx, target, http.Header{"Authorization": {"Bearer " + c.token}})
	if err != nil && resp != nil {
		_ = resp.Body.Close()
	}
	return stream, err
}
