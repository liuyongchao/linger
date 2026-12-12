package native

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/permission"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
)

func init() {
	if len(os.Args) == 3 && os.Args[1] == "freehand-hook" {
		os.Exit(FreeHandRunHook(os.Stdin, os.Stderr, os.Args[2]))
	}
	if mode := os.Getenv("NATIVE_FREEHAND_FAKE"); mode != "" {
		os.Exit(freehandFake(mode))
	}
}

func freehandFake(mode string) int {
	if mode == "blocked-startup" {
		for {
			time.Sleep(time.Hour)
		}
	}
	encoder := json.NewEncoder(os.Stdout)
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var frame acpFrame
		if json.Unmarshal(scanner.Bytes(), &frame) != nil {
			return 2
		}
		result := any(map[string]any{})
		switch frame.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true, "mcpCapabilities": map[string]any{"http": true}}}
		case "session/new":
			result = map[string]any{"sessionId": "owned-session"}
		case "session/load":
			_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "owned-session", "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "REPLAY"}}}})
		case "session/prompt":
			if mode == "terminal-error" {
				_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "error": map[string]any{"code": -32603, "message": "fixture provider failure"}})
				continue
			}
			if mode == "busy" {
				_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "error": map[string]any{"code": -32000, "message": "provider text is not a classifier"}})
				continue
			}
			if mode == "malformed" {
				_, _ = fmt.Fprintln(os.Stdout, "not-json")
				continue
			}
			if mode == "hang" {
				continue
			}
			_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "owned-session", "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "LIVE"}}}})
			result = map[string]any{"stopReason": "end_turn"}
		case "session/cancel":
			continue
		}
		_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": result})
		if (mode == "orphan-prompt" && frame.Method == "session/new") || (mode == "orphan-completed" && frame.Method == "session/prompt") {
			child := exec.Command(os.Args[0])
			child.Env = append(os.Environ(), "NATIVE_FREEHAND_FAKE=blocked-startup")
			child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
			if err := child.Start(); err != nil {
				return 3
			}
			return 0
		}
		if (mode == "blocked-prompt" && frame.Method == "session/new") || (mode == "blocked-session" && frame.Method == "initialize") || (mode == "settled-hang" && frame.Method == "session/prompt") {
			for {
				time.Sleep(time.Hour)
			}
		}
	}
	return 0
}

func freehandTestProfile(t *testing.T, executable string) (Profile, RunSpec) {
	t.Helper()
	root := t.TempDir()
	account, scope, cwd := filepath.Join(root, "account"), filepath.Join(root, "scope"), filepath.Join(root, "work space")
	for _, dir := range []string{account, scope, cwd} {
		if err := privatefs.EnsureDir(dir); err != nil {
			t.Fatal(err)
		}
	}
	hook, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"FREEHAND_HOME": account}
	for _, name := range []string{"PATH", "HOME", "SYSTEMROOT", "TEMP", "TMP"} {
		if value := os.Getenv(name); value != "" {
			env[name] = value
		}
	}
	return Profile{Program: executable, Env: env}, RunSpec{Dir: cwd, RuntimeHome: scope, ShellTextHook: hook, Model: "freehand-default", Budget: 30 * time.Second, SystemPrompt: "managed-static-marker"}
}

func drainFreehand(t *testing.T, run *Run, cleanupConfirmed bool) (Outcome, []Event) {
	t.Helper()
	var events []Event
	for event := range run.Events {
		events = append(events, event)
	}
	result, ok := <-run.Outcome
	if !ok {
		t.Fatal("missing outcome")
	}
	if _, extra := <-run.Outcome; extra {
		t.Fatal("multiple outcomes")
	}
	if run.Steer != nil {
		t.Fatal("FreeHand advertised live steering")
	}
	if result.ExitConfirmed != cleanupConfirmed || result.ExitUnconfirmed == cleanupConfirmed {
		t.Fatalf("process exit not confirmed: %+v", result)
	}
	return result, events
}

func TestFreeHandWindowsRefusesBeforeSpawn(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows platform guard")
	}
	r := &freehandRuntime{profile: Profile{Program: "must-not-execute"}}
	if _, err := r.Start(t.Context(), "hello", RunSpec{}); err == nil || !strings.Contains(err.Error(), "not supported on Windows") {
		t.Fatalf("guard: %v", err)
	}
}

func TestFreeHandBlockedWritesTerminate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("official supported platforms only")
	}
	for _, mode := range []string{"startup", "session", "budget", "cancel", "orphan-prompt", "orphan-completed", "settled-hang"} {
		t.Run(mode, func(t *testing.T) {
			executable, _ := os.Executable()
			profile, spec := freehandTestProfile(t, executable)
			profile.Env["NATIVE_FREEHAND_FAKE"] = "blocked-prompt"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wantStatus := statusTimeout
			prompt := strings.Repeat("x", 1<<20)
			switch mode {
			case "startup":
				profile.Env["NATIVE_FREEHAND_FAKE"] = "blocked-startup"
				profile.ComputerVersion = strings.Repeat("v", 1<<20)
				spec.StartupBudget = 500 * time.Millisecond
				wantStatus = statusFailed
			case "session":
				profile.Env["NATIVE_FREEHAND_FAKE"] = "blocked-session"
				spec.MCPServers, _ = json.Marshal(map[string]any{"mcpServers": map[string]any{"host": map[string]any{"type": "http", "url": "http://127.0.0.1/", "headers": map[string]any{"X-Fixture": strings.Repeat("x", 1<<20)}}}})
				spec.StartupBudget = 500 * time.Millisecond
				wantStatus = statusFailed
			case "budget":
				spec.Budget = 500 * time.Millisecond
			case "orphan-prompt":
				profile.Env["NATIVE_FREEHAND_FAKE"] = mode
				spec.Budget = 500 * time.Millisecond
			case "orphan-completed", "settled-hang":
				profile.Env["NATIVE_FREEHAND_FAKE"] = mode
				prompt, wantStatus = "hello", statusCompleted
			case "cancel":
				timer := time.AfterFunc(500*time.Millisecond, cancel)
				defer timer.Stop()
				wantStatus = statusAborted
			}
			r := &freehandRuntime{profile: profile}
			run, err := r.Start(ctx, prompt, spec)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case result := <-run.Outcome:
				confirmed := mode == "startup" || mode == "session"
				if result.Status != wantStatus || result.ExitConfirmed != confirmed || result.ExitUnconfirmed == confirmed {
					t.Fatalf("blocked write outcome: %+v", result)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("blocked write prevented bounded process cleanup")
			}
		})
	}
}

func TestFreeHandACPReplayErrorsAndOwnership(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("official supported platforms only")
	}
	executable, _ := os.Executable()
	profile, spec := freehandTestProfile(t, executable)
	profile.Env["NATIVE_FREEHAND_FAKE"] = "normal"
	r := &freehandRuntime{profile: profile}
	run, err := r.Start(t.Context(), "first", spec)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := drainFreehand(t, run, true)
	if first.Status != statusCompleted || first.Output != "LIVE" || first.Usage != nil {
		t.Fatalf("first: %+v", first)
	}
	spec.ResumeID, spec.ResumeRequired = first.SessionID, true
	run, err = r.Start(t.Context(), "again", spec)
	if err != nil {
		t.Fatal(err)
	}
	resumed, _ := drainFreehand(t, run, true)
	if resumed.Output != "LIVE" || resumed.SessionID != first.SessionID {
		t.Fatalf("replay leaked: %+v", resumed)
	}
	spec.SystemPrompt = "changed"
	if _, err := r.Start(t.Context(), "again", spec); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("changed context resumed: %v", err)
	}
	spec.SystemPrompt, spec.ResumeID = "managed-static-marker", "other-session"
	if _, err := r.Start(t.Context(), "again", spec); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("unowned session resumed: %v", err)
	}
	spec.ResumeID = ""
	for _, mode := range []string{"busy", "terminal-error", "malformed"} {
		r.profile.Env["NATIVE_FREEHAND_FAKE"] = mode
		run, err := r.Start(t.Context(), "fail", spec)
		if err != nil {
			t.Fatal(err)
		}
		result, _ := drainFreehand(t, run, mode != "malformed")
		if result.Status != statusFailed || result.FailureCode == "authentication_required" {
			t.Fatalf("%s: %+v", mode, result)
		}
	}
}

type freehandDenyRequester struct{}

func (freehandDenyRequester) Request(_ string, _ map[string]any, respond func(json.RawMessage) error) error {
	return respond(json.RawMessage(`{"decision":"deny"}`))
}
func (freehandDenyRequester) Forget(string) {}

func TestFreeHandHookFailsClosed(t *testing.T) {
	_, spec := freehandTestProfile(t, "unused")
	ctx, cancel := context.WithCancel(t.Context())
	hook, err := newFreehandHook(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer hook.close()
	hook.bind("owned")
	request := freehandHookRequest{Event: "pre_bash", Session: "owned", CWD: spec.Dir, Command: "printf allowed"}
	call := func(request freehandHookRequest) error {
		raw, _ := json.Marshal(request)
		return forwardFreeHandHook(bytes.NewReader(raw), hook.path)
	}
	if err := call(request); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*freehandHookRequest){func(r *freehandHookRequest) { r.Session = "other" }, func(r *freehandHookRequest) { r.CWD = filepath.Dir(spec.Dir) }, func(r *freehandHookRequest) { r.Event = "post_bash" }} {
		bad := request
		mutate(&bad)
		if call(bad) == nil {
			t.Fatal("unowned hook accepted")
		}
	}
	hook.spec.PermissionReviewer = &permission.Reviewer{Requester: freehandDenyRequester{}, Environment: permission.Environment{Workspace: spec.Dir}}
	request.Command = "printf denied > denied.txt"
	if call(request) == nil {
		t.Fatal("denied review accepted")
	}
	cancel()
	if call(request) == nil {
		t.Fatal("stale operation accepted")
	}
}

func TestFreeHandCumulativeToolUpdates(t *testing.T) {
	turn := &freehandTurn{ctx: t.Context(), events: make(chan Event, 10), live: true, session: "owned", tools: map[string]string{}, completed: map[string]bool{}}
	update := func(value map[string]any) {
		raw, _ := json.Marshal(map[string]any{"sessionId": "owned", "update": value})
		turn.handle(acpFrame{Method: "session/update", Params: raw})
	}
	update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tool", "kind": "execute", "rawInput": map[string]any{"command": "printf hello"}})
	for _, text := range []string{"a", "ab", "ab"} {
		update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tool", "status": "in_progress", "content": []any{map[string]any{"content": map[string]any{"type": "text", "text": text}}}})
	}
	close(turn.events)
	var progress string
	for event := range turn.events {
		if event.Kind == EventToolProgress {
			progress += event.Output
		}
	}
	if progress != "ab" {
		t.Fatalf("duplicated cumulative progress: %q", progress)
	}
}

// TestFreeHandOfficialProcess is an opt-in release proof against an unmodified
// official executable. Its Responses and MCP endpoints are local test fixtures.
func TestFreeHandOfficialProcess(t *testing.T) {
	executable := os.Getenv("LINGER_TEST_FREEHAND_EXECUTABLE")
	if executable == "" {
		t.Skip("set LINGER_TEST_FREEHAND_EXECUTABLE to the official macOS/Linux executable")
	}
	if runtime.GOOS == "windows" {
		t.Fatal("official process proof requires macOS/Linux")
	}
	profile, spec := freehandTestProfile(t, executable)
	var mu sync.Mutex
	var mcpCalls atomic.Int32
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "fixture-mcp-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(request.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "echo", "inputSchema": map[string]any{"type": "object"}}}}
		case "tools/call":
			mcpCalls.Add(1)
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "mcp-proof"}}}
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	defer mcp.Close()
	spec.MCPServers, _ = json.Marshal(map[string]any{"mcpServers": map[string]any{"host": map[string]any{"type": "http", "url": mcp.URL, "headers": map[string]any{"Authorization": "fixture-mcp-key"}}}})
	requests := []json.RawMessage{}
	responses := [][]any{
		{freehandTestCall("printf native-proof > result.txt; printf running", "write")},
		{freehandTestSay("Done")}, {freehandTestSay("Resumed")},
		{freehandTestCall("'"+strings.ReplaceAll(executable, "'", `'\''`)+"' mcp call host echo '{}'", "mcp")}, {freehandTestSay("MCP delivered")},
		{freehandTestCall("printf denied > denied.txt", "denied")}, {freehandTestSay("Denied")},
		{freehandTestCall("printf started; sleep 20; touch should-not-exist", "cancel")},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		mu.Lock()
		index := len(requests)
		requests = append(requests, body)
		mu.Unlock()
		output := []any{freehandTestSay("Script exhausted")}
		if index < len(responses) {
			output = responses[index]
		}
		freehandTestSSE(w, output, index)
	}))
	defer server.Close()
	config, _ := json.Marshal(map[string]any{"api_base": server.URL, "provider": "openai-responses", "model": "offline", "session_titles": "off", "api_key_env": "ACP_TEST_KEY"})
	if err := privatefs.WriteFile(filepath.Join(profile.Env["FREEHAND_HOME"], "config.json"), config, false); err != nil {
		t.Fatal(err)
	}
	profile.Env["ACP_TEST_KEY"] = "offline-test"
	skill := filepath.Join(spec.Dir, ".agents", "skills", "managed-proof")
	if err := os.MkdirAll(skill, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: managed-proof\ndescription: managed-skill-marker\n---\nUse the managed proof.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &freehandRuntime{profile: profile}
	run, err := r.Start(t.Context(), "write a file", spec)
	if err != nil {
		t.Fatal(err)
	}
	first, events := drainFreehand(t, run, true)
	if first.Status != statusCompleted || first.Output != "Done" || first.Usage != nil {
		t.Fatalf("first: %+v", first)
	}
	data, err := os.ReadFile(filepath.Join(spec.Dir, "result.txt"))
	if err != nil || string(data) != "native-proof" {
		t.Fatalf("file write: %q %v", data, err)
	}
	streamed := false
	for _, event := range events {
		if event.Kind == EventText && event.StreamingText {
			streamed = true
		}
	}
	if !streamed {
		t.Fatal("no streamed output")
	}
	mu.Lock()
	input := string(requests[0])
	mu.Unlock()
	if !strings.Contains(input, "managed-static-marker") || !strings.Contains(input, "managed-skill-marker") {
		t.Fatal("resolved context or managed Skill was absent from provider input")
	}
	spec.ResumeID, spec.ResumeRequired = first.SessionID, true
	run, err = r.Start(t.Context(), "continue", spec)
	if err != nil {
		t.Fatal(err)
	}
	resumed, _ := drainFreehand(t, run, true)
	if resumed.Status != statusCompleted || resumed.Output != "Resumed" || resumed.SessionID != first.SessionID {
		t.Fatalf("resume: %+v", resumed)
	}
	run, err = r.Start(t.Context(), "call the MCP tool", spec)
	if err != nil {
		t.Fatal(err)
	}
	mcpResult, _ := drainFreehand(t, run, true)
	if mcpResult.Status != statusCompleted || mcpCalls.Load() != 1 {
		t.Fatalf("MCP call was not delivered: %+v calls=%d", mcpResult, mcpCalls.Load())
	}
	spec.PermissionReviewer = &permission.Reviewer{Requester: freehandDenyRequester{}, Environment: permission.Environment{Workspace: spec.Dir}}
	run, err = r.Start(t.Context(), "try denied write", spec)
	if err != nil {
		t.Fatal(err)
	}
	denied, deniedEvents := drainFreehand(t, run, true)
	if denied.Status != statusCompleted {
		t.Fatalf("denial turn: %+v", denied)
	}
	if _, err := os.Stat(filepath.Join(spec.Dir, "denied.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("denied command changed workspace")
	}
	blocked := false
	for _, event := range deniedEvents {
		if event.Kind == EventToolOutput && event.IsError {
			blocked = true
		}
	}
	if !blocked {
		t.Fatal("permission refusal was not delivered to provider")
	}
	spec.PermissionReviewer = nil
	cancelCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run, err = r.Start(cancelCtx, "wait", spec)
	if err != nil {
		t.Fatal(err)
	}
	for event := range run.Events {
		if event.Kind == EventToolProgress && strings.Contains(event.Output, "started") {
			cancel()
		}
	}
	canceled := <-run.Outcome
	if canceled.Status != statusAborted || !canceled.ExitConfirmed {
		t.Fatalf("cancel: %+v", canceled)
	}
	if _, err := os.Stat(filepath.Join(spec.Dir, "should-not-exist")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("canceled command completed")
	}
}

func freehandTestCall(command, id string) any {
	args, _ := json.Marshal(map[string]any{"command": command})
	return map[string]any{"type": "function_call", "id": "fc_" + id, "call_id": "call_" + id, "name": "bash", "arguments": string(args)}
}
func freehandTestSay(text string) any {
	return map[string]any{"type": "message", "id": "msg", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}
}
func freehandTestSSE(w http.ResponseWriter, output []any, index int) {
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(event map[string]any) {
		data, _ := json.Marshal(event)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], data)
	}
	response := map[string]any{"id": fmt.Sprintf("response%d", index), "status": "completed", "model": "offline", "output": []any{}, "usage": map[string]any{"input_tokens": 100, "output_tokens": 10}}
	send(map[string]any{"type": "response.created", "response": map[string]any{"id": response["id"], "status": "in_progress", "output": []any{}}})
	for i, item := range output {
		value := item.(map[string]any)
		send(map[string]any{"type": "response.output_item.added", "output_index": i, "item": item})
		if value["type"] == "message" {
			for _, part := range value["content"].([]any) {
				send(map[string]any{"type": "response.output_text.delta", "output_index": i, "delta": part.(map[string]any)["text"]})
			}
		}
		send(map[string]any{"type": "response.output_item.done", "output_index": i, "item": item})
	}
	send(map[string]any{"type": "response.completed", "response": response})
}
