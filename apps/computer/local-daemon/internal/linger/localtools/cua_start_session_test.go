package localtools

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/mcpproxy"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
)

func newStartSessionTestClient(t *testing.T, handler func(method string, params json.RawMessage) (json.RawMessage, error)) (*mcpClient, *atomic.Bool) {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	stopped := &atomic.Bool{}
	done := make(chan struct{})
	exited := make(chan struct{})
	c := &mcpClient{
		pending:   map[uint64]chan rpcReply{},
		stdin:     stdinW,
		stdout:    stdoutR,
		writeSlot: make(chan struct{}, 1),
		done:      done,
		exited:    exited,
		stop: func() {
			stopped.Store(true)
			_ = stdinR.Close()
			_ = stdoutW.Close()
		},
	}
	go c.read()
	go func() {
		defer close(exited)
		defer func() { _ = stdoutW.Close() }()
		scanner := bufio.NewScanner(stdinR)
		scanner.Buffer(make([]byte, 64*1024), maxMCPBytes)
		for scanner.Scan() {
			var req struct {
				ID     uint64          `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(scanner.Bytes(), &req) != nil || req.ID == 0 {
				continue
			}
			res, err := handler(req.Method, req.Params)
			resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
			if err != nil {
				resp["error"] = map[string]any{"code": -32000, "message": err.Error()}
			} else {
				resp["result"] = res
			}
			line, _ := json.Marshal(resp)
			if _, writeErr := stdoutW.Write(append(line, '\n')); writeErr != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = stdinW.Close()
		_ = stdinR.Close()
		_ = stdoutW.Close()
		_ = stdoutR.Close()
		<-done
	})
	return c, stopped
}

func testCuaPathWithCursorTheme(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	themeDir := filepath.Join(dir, "cursor-themes")
	if err := os.MkdirAll(themeDir, 0o700); err != nil {
		t.Fatalf("mkdir cursor-themes: %v", err)
	}
	if err := os.WriteFile(filepath.Join(themeDir, lingerCursorThemeFile), []byte(`{"id":"`+lingerCursorThemeID+`"}`), 0o600); err != nil {
		t.Fatalf("write theme file: %v", err)
	}
	return filepath.Join(dir, "cua-driver")
}

func TestCuaStartSessionMatchesDriver0841Schema(t *testing.T) {
	t.Run("with_cursor_theme_sends_object_and_omits_capture_scope", func(t *testing.T) {
		var mu sync.Mutex
		var seen []map[string]any
		client, _ := newStartSessionTestClient(t, func(method string, params json.RawMessage) (json.RawMessage, error) {
			if method != "tools/call" {
				t.Fatalf("unexpected method %q", method)
			}
			var call struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(params, &call); err != nil {
				t.Fatalf("unmarshal call: %v", err)
			}
			if call.Name != "start_session" {
				t.Fatalf("unexpected tool %q", call.Name)
			}
			mu.Lock()
			seen = append(seen, call.Arguments)
			mu.Unlock()
			return json.Marshal(map[string]any{
				"structuredContent": map[string]any{
					"session": call.Arguments["session"],
					"active":  true,
				},
			})
		})

		m := &Manager{options: Options{CuaPath: testCuaPathWithCursorTheme(t)}}
		op := &operation{manager: m}
		c := &cuaSession{op: op, client: client, label: "op-schema-1"}
		if err := c.startSession(t.Context(), "auto"); err != nil {
			t.Fatalf("startSession: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 1 {
			t.Fatalf("start_session call count = %d, want 1", len(seen))
		}
		args := seen[0]
		if _, hasCaptureScope := args["capture_scope"]; hasCaptureScope {
			t.Fatalf("capture_scope must not be sent to cua-driver, got %#v", args)
		}
		if args["session"] != "op-schema-1" {
			t.Fatalf("session = %#v, want op-schema-1", args["session"])
		}
		theme, ok := args["cursor_theme"].(map[string]any)
		if !ok || theme["theme_id"] != lingerCursorThemeID {
			t.Fatalf("cursor_theme = %#v, want object with theme_id=%q", args["cursor_theme"], lingerCursorThemeID)
		}
		motion, ok := args["cursor_motion"].(map[string]any)
		if !ok || motion["style"] != "signature_arc" {
			t.Fatalf("cursor_motion = %#v, want signature_arc object", args["cursor_motion"])
		}
	})

	t.Run("with_cursor_theme_fallback_retries_session_only", func(t *testing.T) {
		var mu sync.Mutex
		var seen []map[string]any
		client, _ := newStartSessionTestClient(t, func(method string, params json.RawMessage) (json.RawMessage, error) {
			var call struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(params, &call); err != nil {
				t.Fatalf("unmarshal call: %v", err)
			}
			mu.Lock()
			seen = append(seen, call.Arguments)
			attempt := len(seen)
			mu.Unlock()
			if attempt == 1 {
				return json.Marshal(map[string]any{
					"isError": true,
					"structuredContent": map[string]any{
						"refusal": map[string]any{
							"code":    "invalid_arguments",
							"message": "unknown argument cursor_theme",
						},
					},
				})
			}
			return json.Marshal(map[string]any{
				"structuredContent": map[string]any{
					"session": call.Arguments["session"],
					"active":  true,
				},
			})
		})

		m := &Manager{options: Options{CuaPath: testCuaPathWithCursorTheme(t)}}
		op := &operation{manager: m}
		c := &cuaSession{op: op, client: client, label: "op-schema-2"}
		if err := c.startSession(t.Context(), "auto"); err != nil {
			t.Fatalf("startSession fallback: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 2 {
			t.Fatalf("start_session call count = %d, want 2", len(seen))
		}
		if _, hasCaptureScope := seen[1]["capture_scope"]; hasCaptureScope {
			t.Fatalf("fallback must not send capture_scope, got %#v", seen[1])
		}
		if _, hasTheme := seen[1]["cursor_theme"]; hasTheme {
			t.Fatalf("fallback must not send cursor_theme, got %#v", seen[1])
		}
		if len(seen[1]) != 1 || seen[1]["session"] != "op-schema-2" {
			t.Fatalf("fallback args = %#v, want only {session: op-schema-2}", seen[1])
		}
	})

	t.Run("without_cursor_theme_sends_only_session", func(t *testing.T) {
		var seen map[string]any
		client, _ := newStartSessionTestClient(t, func(method string, params json.RawMessage) (json.RawMessage, error) {
			var call struct {
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(params, &call); err != nil {
				t.Fatalf("unmarshal call: %v", err)
			}
			seen = call.Arguments
			return json.Marshal(map[string]any{
				"structuredContent": map[string]any{
					"session": call.Arguments["session"],
					"active":  true,
				},
			})
		})

		m := &Manager{options: Options{CuaPath: filepath.Join(t.TempDir(), "cua-driver")}}
		op := &operation{manager: m}
		c := &cuaSession{op: op, client: client, label: "op-schema-3"}
		if err := c.startSession(t.Context(), "desktop"); err != nil {
			t.Fatalf("startSession desktop: %v", err)
		}
		if len(seen) != 1 || seen["session"] != "op-schema-3-desktop" {
			t.Fatalf("args = %#v, want only {session: op-schema-3-desktop}", seen)
		}
	})
}

func TestCuaStartSessionInvalidArgumentsRefusalDoesNotLockUnknown(t *testing.T) {
	t.Run("refusal_rolls_back_started_and_allows_retry_and_clean_close", func(t *testing.T) {
		var mu sync.Mutex
		refuseStart := true
		startCalls := 0
		endCalls := 0
		client, _ := newStartSessionTestClient(t, func(method string, params json.RawMessage) (json.RawMessage, error) {
			var call struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(params, &call); err != nil {
				t.Fatalf("unmarshal call: %v", err)
			}
			switch call.Name {
			case "start_session":
				mu.Lock()
				startCalls++
				shouldRefuse := refuseStart
				mu.Unlock()
				if shouldRefuse {
					return json.Marshal(map[string]any{
						"isError": true,
						"structuredContent": map[string]any{
							"refusal": map[string]any{
								"code":    "invalid_arguments",
								"message": "invalid arguments for start_session: unknown argument capture_scope",
							},
						},
					})
				}
				return json.Marshal(map[string]any{
					"structuredContent": map[string]any{
						"session": call.Arguments["session"],
						"active":  true,
					},
				})
			case "list_windows":
				return json.Marshal(map[string]any{
					"content": []map[string]string{{"type": "text", "text": `{"windows":[]}`}},
					"structuredContent": map[string]any{
						"windows": []any{},
					},
				})
			case "end_session":
				mu.Lock()
				endCalls++
				mu.Unlock()
				return json.Marshal(map[string]any{
					"structuredContent": map[string]any{
						"session": call.Arguments["session"],
						"active":  false,
					},
				})
			default:
				t.Fatalf("unexpected tool %q", call.Name)
				return nil, nil
			}
		})

		journal, err := openJournal(filepath.Join(t.TempDir(), "journal.json"))
		if err != nil {
			t.Fatalf("openJournal: %v", err)
		}
		m := &Manager{
			options:    Options{CuaPath: testCuaPathWithCursorTheme(t)},
			journal:    journal,
			operations: map[*operation]bool{},
		}
		t.Cleanup(func() { _ = m.closeIdleCua(false) })
		op := &operation{
			manager:  m,
			spec:     provider.OperationSpec{AgentID: "agent-1"},
			identity: mcpproxy.OperationIdentity{OperationID: "op-refusal-1"},
			cancel:   func() {},
		}
		m.operations[op] = true
		c := &cuaSession{
			op:           op,
			client:       client,
			label:        "op-refusal-1",
			permitted:    true,
			permittedAt:  time.Now(),
			desktopCheck: func() error { return nil },
		}
		op.cua = c

		_, err = c.call(t.Context(), "list_windows", json.RawMessage(`{}`))
		if err == nil {
			t.Fatal("expected refusal error on first list_windows")
		}
		if !errors.Is(err, errNotSent) {
			t.Fatalf("refusal error = %v, want wrapped errNotSent", err)
		}
		if errors.Is(err, errUnconfirmedSession) {
			t.Fatalf("refusal error must not wrap errUnconfirmedSession: %v", err)
		}
		c.mu.Lock()
		startedAfterRefusal := c.started
		unknownAfterRefusal := c.unknown
		c.mu.Unlock()
		if startedAfterRefusal {
			t.Fatal("c.started must roll back to false after invalid_arguments refusal")
		}
		if unknownAfterRefusal != nil {
			t.Fatal("c.unknown must remain nil after invalid_arguments refusal")
		}
		op.mu.Lock()
		opUnknown := op.unknown
		op.mu.Unlock()
		if opUnknown {
			t.Fatal("op.unknown must remain false after invalid_arguments refusal")
		}

		// Subsequent call must succeed instead of failing with COMPUTER_ACTION_UNKNOWN.
		mu.Lock()
		refuseStart = false
		mu.Unlock()
		if _, err := c.call(t.Context(), "list_windows", json.RawMessage(`{}`)); err != nil {
			t.Fatalf("second list_windows after refusal failed: %v", err)
		}
		if err := op.close(); err != nil {
			t.Fatalf("op.close after clean recovery: %v", err)
		}
		mu.Lock()
		gotEndCalls := endCalls
		gotStartCalls := startCalls
		mu.Unlock()
		if gotStartCalls < 3 || gotEndCalls != 1 {
			t.Fatalf("unexpected call counts: start=%d end=%d", gotStartCalls, gotEndCalls)
		}
	})

	t.Run("ambiguous_first_attempt_keeps_started_even_if_fallback_refuses", func(t *testing.T) {
		var mu sync.Mutex
		attempt := 0
		client, _ := newStartSessionTestClient(t, func(method string, params json.RawMessage) (json.RawMessage, error) {
			mu.Lock()
			attempt++
			n := attempt
			mu.Unlock()
			if n == 1 {
				// Non-refusal ambiguous reply: driver may have created session state.
				return json.Marshal(map[string]any{
					"structuredContent": map[string]any{
						"session": "op-ambig-1",
						"active":  false,
					},
				})
			}
			return json.Marshal(map[string]any{
				"isError": true,
				"structuredContent": map[string]any{
					"refusal": map[string]any{
						"code":    "invalid_arguments",
						"message": "bad args",
					},
				},
			})
		})

		m := &Manager{options: Options{CuaPath: testCuaPathWithCursorTheme(t)}}
		op := &operation{manager: m}
		c := &cuaSession{op: op, client: client, label: "op-ambig-1"}
		err := c.startSession(t.Context(), "auto")
		if !errors.Is(err, errUnconfirmedSession) {
			t.Fatalf("startSession err = %v, want errUnconfirmedSession", err)
		}
		c.mu.Lock()
		started := c.started
		c.mu.Unlock()
		if !started {
			t.Fatal("c.started must remain true to retain cleanup authority when first attempt was ambiguous")
		}
	})

	t.Run("first_attempt_eof_preserves_outcome_unknown_without_fallback", func(t *testing.T) {
		stdinR, stdinW := io.Pipe()
		stdoutR, stdoutW := io.Pipe()
		done := make(chan struct{})
		exited := make(chan struct{})
		client := &mcpClient{
			pending:   map[uint64]chan rpcReply{},
			stdin:     stdinW,
			stdout:    stdoutR,
			writeSlot: make(chan struct{}, 1),
			done:      done,
			exited:    exited,
			stop:      func() { _ = stdinR.Close(); _ = stdoutW.Close() },
		}
		go client.read()
		go func() {
			defer close(exited)
			scanner := bufio.NewScanner(stdinR)
			if scanner.Scan() {
				// Drop stdout EOF without replying to simulate driver crash mid-start_session.
				_ = stdoutW.Close()
			}
		}()
		t.Cleanup(func() {
			_ = stdinW.Close()
			_ = stdinR.Close()
			_ = stdoutW.Close()
			_ = stdoutR.Close()
			<-done
		})

		m := &Manager{options: Options{CuaPath: testCuaPathWithCursorTheme(t)}}
		op := &operation{manager: m}
		c := &cuaSession{op: op, client: client, label: "op-eof-1"}
		err := c.startSession(t.Context(), "auto")
		if !errors.Is(err, errOutcomeUnknown) {
			t.Fatalf("startSession EOF err = %v, want wrapped errOutcomeUnknown", err)
		}
		c.mu.Lock()
		started := c.started
		c.mu.Unlock()
		if !started {
			t.Fatal("c.started must remain true after transport EOF")
		}
	})
}

func TestOperationCloseDrainedUnknownCuaDoesNotReportCleanupUnconfirmed(t *testing.T) {
	t.Run("drained_unknown_cua_closes_cleanly_without_pooling", func(t *testing.T) {
		endCalls := 0
		client, stopped := newStartSessionTestClient(t, func(method string, params json.RawMessage) (json.RawMessage, error) {
			var call struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(params, &call); err != nil {
				t.Fatalf("unmarshal call: %v", err)
			}
			if call.Name != "end_session" {
				t.Fatalf("unexpected tool %q during close", call.Name)
			}
			endCalls++
			return json.Marshal(map[string]any{
				"structuredContent": map[string]any{
					"session": call.Arguments["session"],
					"active":  false,
				},
			})
		})

		journal, err := openJournal(filepath.Join(t.TempDir(), "journal.json"))
		if err != nil {
			t.Fatalf("openJournal: %v", err)
		}
		receipt, err := journal.begin(t.Context(), actionIdentity{AgentID: "agent-1", OperationID: "op-drain-1", Session: "op-drain-1"})
		if err != nil {
			t.Fatalf("journal begin: %v", err)
		}
		m := &Manager{
			journal:    journal,
			operations: map[*operation]bool{},
		}
		op := &operation{
			manager:  m,
			spec:     provider.OperationSpec{AgentID: "agent-1"},
			identity: mcpproxy.OperationIdentity{OperationID: "op-drain-1"},
			cancel:   func() {},
		}
		m.operations[op] = true
		c := &cuaSession{
			op:      op,
			client:  client,
			label:   "op-drain-1",
			started: true,
			unknown: receipt,
		}
		op.cua = c
		op.markUnknown()

		if err := op.close(); err != nil {
			t.Fatalf("op.close after confirmed end_session failed: %v", err)
		}
		if endCalls != 1 {
			t.Fatalf("end_session calls = %d, want 1", endCalls)
		}
		if c.isPooled() {
			t.Fatal("cua session with prior unknown state must not be returned to idle pool")
		}
		if !stopped.Load() {
			t.Fatal("non-pooled cua client was not closed")
		}
		m.mu.Lock()
		retained := m.operations[op]
		m.mu.Unlock()
		if retained {
			t.Fatal("cleanly drained operation was unexpectedly retained")
		}
	})

	t.Run("pooled_drained_cua_with_prior_op_unknown_closes_cleanly", func(t *testing.T) {
		client, _ := newStartSessionTestClient(t, func(method string, params json.RawMessage) (json.RawMessage, error) {
			var call struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(params, &call); err != nil {
				t.Fatalf("unmarshal call: %v", err)
			}
			return json.Marshal(map[string]any{
				"structuredContent": map[string]any{
					"session": call.Arguments["session"],
					"active":  false,
				},
			})
		})
		m := &Manager{operations: map[*operation]bool{}}
		t.Cleanup(func() { _ = m.closeIdleCua(false) })
		op := &operation{
			manager:  m,
			spec:     provider.OperationSpec{AgentID: "agent-1"},
			identity: mcpproxy.OperationIdentity{OperationID: "op-drain-pooled"},
			cancel:   func() {},
		}
		m.operations[op] = true
		c := &cuaSession{
			op:      op,
			client:  client,
			label:   "op-drain-pooled",
			started: true,
		}
		op.cua = c
		// Simulate an operation whose c.unknown was cleared during service recovery
		// while op.unknown remained set, allowing closeAndPool to pool the client.
		op.markUnknown()

		if err := op.close(); err != nil {
			t.Fatalf("op.close with cleanly drained pooled cua failed: %v", err)
		}
		if !c.isPooled() {
			t.Fatal("expected clean cua session to be pooled")
		}
	})

	t.Run("drained_unknown_linux_closes_cleanly", func(t *testing.T) {
		journal, err := openJournal(filepath.Join(t.TempDir(), "journal.json"))
		if err != nil {
			t.Fatalf("openJournal: %v", err)
		}
		receipt, err := journal.begin(t.Context(), actionIdentity{AgentID: "agent-1", OperationID: "op-linux-drain", Session: "op-linux-drain"})
		if err != nil {
			t.Fatalf("journal begin: %v", err)
		}
		client, stopped := newStartSessionTestClient(t, func(string, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{}`), nil
		})
		m := &Manager{journal: journal, operations: map[*operation]bool{}}
		op := &operation{
			manager:      m,
			spec:         provider.OperationSpec{AgentID: "agent-1"},
			identity:     mcpproxy.OperationIdentity{OperationID: "op-linux-drain"},
			linux:        client,
			linuxUnknown: receipt,
			cancel:       func() {},
		}
		m.operations[op] = true
		op.markUnknown()

		if err := op.close(); err != nil {
			t.Fatalf("op.close with cleanly drained linux session failed: %v", err)
		}
		if !stopped.Load() {
			t.Fatal("unknown linux client was not closed")
		}
	})

	t.Run("fail_closed_when_drain_fails", func(t *testing.T) {
		client, _ := newStartSessionTestClient(t, func(method string, params json.RawMessage) (json.RawMessage, error) {
			return json.Marshal(map[string]any{
				"isError": true,
				"structuredContent": map[string]any{
					"code": "session_cleanup_failed",
				},
			})
		})
		journal, err := openJournal(filepath.Join(t.TempDir(), "journal.json"))
		if err != nil {
			t.Fatalf("openJournal: %v", err)
		}
		receipt, err := journal.begin(t.Context(), actionIdentity{AgentID: "agent-1", OperationID: "op-drain-fail", Session: "op-drain-fail"})
		if err != nil {
			t.Fatalf("journal begin: %v", err)
		}
		m := &Manager{journal: journal, operations: map[*operation]bool{}}
		op := &operation{
			manager:  m,
			spec:     provider.OperationSpec{AgentID: "agent-1"},
			identity: mcpproxy.OperationIdentity{OperationID: "op-drain-fail"},
			cancel:   func() {},
		}
		m.operations[op] = true
		c := &cuaSession{
			op:      op,
			client:  client,
			label:   "op-drain-fail",
			started: true,
			unknown: receipt,
		}
		op.cua = c
		op.markUnknown()

		if err := op.close(); !errors.Is(err, mcpproxy.ErrCleanupUnconfirmed) {
			t.Fatalf("op.close err = %v, want ErrCleanupUnconfirmed", err)
		}
		m.mu.Lock()
		retained := m.operations[op]
		m.mu.Unlock()
		if !retained {
			t.Fatal("operation with failed drain must remain retained")
		}
	})

	t.Run("fail_closed_when_unknown_without_cua_or_linux", func(t *testing.T) {
		m := &Manager{operations: map[*operation]bool{}}
		op := &operation{
			manager: m,
			spec:    provider.OperationSpec{AgentID: "agent-1"},
			cancel:  func() {},
		}
		m.operations[op] = true
		op.markUnknown()

		if err := op.close(); !errors.Is(err, mcpproxy.ErrCleanupUnconfirmed) {
			t.Fatalf("op.close without cua/linux err = %v, want ErrCleanupUnconfirmed", err)
		}
	})
}
