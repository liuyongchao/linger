package native

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/ccdtlink"
)

// ccdtACPFixture is a `ccdt acp` that never answers the request named by
// FIXTURE_HANG and, like a wedged process, ignores its stdin closing.
func ccdtACPFixture() int {
	record := func(path, line string) {
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintln(file, line)
			_ = file.Close()
		}
	}
	const options = `"configOptions":[{"id":"model","currentValue":"default","options":[{"value":"default"},{"value":"opus"}]}]`
	lines := bufio.NewScanner(os.Stdin)
	for lines.Scan() {
		var frame struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Prompt []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			} `json:"params"`
		}
		if json.Unmarshal(lines.Bytes(), &frame) != nil {
			return 3
		}
		entry := frame.Method
		for _, part := range frame.Params.Prompt {
			quoted, _ := json.Marshal(part.Text)
			entry += " " + string(quoted)
		}
		record(os.Getenv("FIXTURE_LOG"), entry)
		if frame.Method == os.Getenv("FIXTURE_HANG") {
			for range 600 {
				record(os.Getenv("FIXTURE_BEAT"), ".")
				time.Sleep(100 * time.Millisecond)
			}
			return 0
		}
		result := `{}`
		switch frame.Method {
		case "initialize":
			result = `{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}`
		case "session/new":
			result = `{"sessionId":"fresh",` + options + `}`
		case "session/load":
			result = `{` + options + `}`
		case "session/prompt":
			result = `{"stopReason":"end_turn"}`
		}
		fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", frame.ID, result)
	}
	return 0
}

const ccdtSavedSession = `{"provider":"ccdt","agent_id":"agent","context_key":"room","session_id":"old"}`

type ccdtStartHarness struct {
	t         *testing.T
	env       map[string]string
	log, beat string
}

// newCCDTStartHarness lets ccdtRuntime launch this test binary as ccdt.
func newCCDTStartHarness(t *testing.T) *ccdtStartHarness {
	t.Helper()
	state := t.TempDir()
	if err := os.MkdirAll(filepath.Join(state, "ccdt"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "ccdt", "status.json"), []byte(`{"server_url":"wss://fixture.invalid/ws","state":"ready"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	manager, err := ccdtlink.Open(state, nil)
	if err != nil {
		t.Fatal(err)
	}
	ccdtlink.SetDefault(manager)
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	request, load := ccdtRequestLimit, ccdtLoadLimit
	ccdtRequestLimit, ccdtLoadLimit = 2*time.Second, 2*time.Second
	t.Cleanup(func() {
		ccdtlink.SetDefault(nil)
		ccdtRequestLimit, ccdtLoadLimit = request, load
	})
	dir := t.TempDir()
	h := &ccdtStartHarness{t: t, log: filepath.Join(dir, "log"), beat: filepath.Join(dir, "beat")}
	h.env = map[string]string{
		fixtureEnvKey:      "ccdt-acp",
		ccdtlink.ScriptEnv: program,
		ccdtlink.NodeEnv:   program,
		"FIXTURE_LOG":      h.log,
		"FIXTURE_BEAT":     h.beat,
		"SystemRoot":       os.Getenv("SystemRoot"),
	}
	return h
}

// start runs one turn and drains it. It fails the test when Start keeps
// waiting on ccdt.
func (h *ccdtStartHarness) start(ctx context.Context, hang, resume string) error {
	h.t.Helper()
	h.env["FIXTURE_HANG"] = hang
	_ = os.Remove(h.log)
	_ = os.Remove(h.beat)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	runtime := &ccdtRuntime{profile: Profile{Env: h.env, AgentID: "agent", ContextKey: "room"}}
	returned := make(chan error, 1)
	go func() {
		run, err := runtime.Start(ctx, "do the thing", RunSpec{Dir: h.t.TempDir(), Model: "opus", ResumeID: resume})
		if err == nil {
			for range run.Events {
			}
			if outcome := <-run.Outcome; outcome.Status != statusCompleted {
				err = errors.New(outcome.Error)
			}
		}
		returned <- err
	}()
	select {
	case err := <-returned:
		return err
	case <-time.After(20 * time.Second):
		cancel()
		<-returned
		h.t.Fatalf("Start was still waiting for ccdt to answer %s", hang)
		return nil
	}
}

func (h *ccdtStartHarness) asked() string {
	data, _ := os.ReadFile(h.log)
	return string(data)
}

func (h *ccdtStartHarness) assertProcessEnded() {
	h.t.Helper()
	before, err := os.ReadFile(h.beat)
	if err != nil {
		h.t.Fatalf("the fixture never hung: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	if after, _ := os.ReadFile(h.beat); len(after) != len(before) {
		h.t.Fatal("ccdt is still running")
	}
}

func TestCCDTStartGivesUpOnAnUnansweredRequest(t *testing.T) {
	for _, step := range []struct{ name, hang, resume string }{
		{"connect", "initialize", ""},
		{"connect before resuming", "initialize", ccdtSavedSession},
		{"new session", "session/new", ""},
		{"choose the model", "session/set_config_option", ""},
		{"choose the model after resuming", "session/set_config_option", ccdtSavedSession},
	} {
		t.Run(step.name, func(t *testing.T) {
			h := newCCDTStartHarness(t)
			err := h.start(t.Context(), step.hang, step.resume)
			// The old session is still good: only loading it may drop it.
			if !errors.Is(err, ErrCCDTUnresponsive) || errors.Is(err, ErrSessionNotFound) {
				t.Fatalf("error = %v", err)
			}
			if strings.Contains(h.asked(), "session/prompt") {
				t.Fatalf("the message was sent: %s", h.asked())
			}
			h.assertProcessEnded()
		})
	}
}

func TestCCDTStartReplacesASessionThatDoesNotLoad(t *testing.T) {
	h := newCCDTStartHarness(t)
	err := h.start(t.Context(), "session/load", ccdtSavedSession)
	if !errors.Is(err, ErrSessionNotFound) || !errors.Is(err, ErrCCDTUnresponsive) {
		t.Fatalf("error = %v", err)
	}
	if strings.Contains(h.asked(), "session/prompt") {
		t.Fatalf("the message was sent: %s", h.asked())
	}
	h.assertProcessEnded()

	// The Agent Service answers session_not_found with a fresh session.
	if err := h.start(t.Context(), "", ""); err != nil {
		t.Fatal(err)
	}
	asked := h.asked()
	if !strings.Contains(asked, "session/new") || strings.Count(asked, "session/prompt") != 1 || strings.Count(asked, "do the thing") != 1 {
		t.Fatalf("asked: %s", asked)
	}
	if !strings.Contains(asked, "previous session did not load") {
		t.Fatalf("the Agent was not told the context is gone: %s", asked)
	}

	if err := h.start(t.Context(), "", ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h.asked(), "previous session did not load") {
		t.Fatalf("told twice: %s", h.asked())
	}
}

func TestCCDTStartReportsAStopAsAStop(t *testing.T) {
	h := newCCDTStartHarness(t)
	ccdtRequestLimit = time.Minute
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for ctx.Err() == nil && !strings.Contains(h.asked(), "session/new") {
			time.Sleep(50 * time.Millisecond)
		}
		cancel()
	}()
	err := h.start(ctx, "session/new", "")
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrCCDTUnresponsive) {
		t.Fatalf("error = %v", err)
	}
}
