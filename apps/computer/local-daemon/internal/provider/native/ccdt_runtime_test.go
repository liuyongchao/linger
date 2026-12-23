package native

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestCCDTIsAnIndependentRuntime(t *testing.T) {
	ccdt, err := Open("ccdt", Profile{})
	if err != nil {
		t.Fatalf("open CCDT: %v", err)
	}
	if ccdt == nil {
		t.Fatal("CCDT adapter is absent")
	}
	claude, err := Open("claude", Profile{})
	if err != nil {
		t.Fatalf("open existing Claude: %v", err)
	}
	if ccdt == claude {
		t.Fatal("CCDT must not reuse another runtime instance")
	}
	if !Supports("ccdt") || !Supports("claude") {
		t.Fatal("both runtimes must remain independently selectable")
	}
}

func TestCCDTStartFailsWithoutAProgramOrAValidSession(t *testing.T) {
	backend, err := Open("ccdt", Profile{Program: "linger-test-missing-ccdt", AgentID: "agent-a", ContextKey: "ctx"})
	if err != nil {
		t.Fatal(err)
	}
	if run, err := backend.Start(t.Context(), "prompt", RunSpec{ResumeID: "not-a-checkpoint"}); run != nil || !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("bad checkpoint: run=%v error=%v", run, err)
	}
	if run, err := backend.Start(t.Context(), "prompt", RunSpec{ResumeRequired: true}); run != nil || !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("required resume: run=%v error=%v", run, err)
	}
	if run, err := backend.Start(t.Context(), "prompt", RunSpec{Dir: t.TempDir()}); run != nil || err == nil || !strings.Contains(err.Error(), "CCDT is not configured") {
		t.Fatalf("unconfigured CCDT: run=%v error=%v", run, err)
	}
}

func TestCCDTPermissionFollowsTheReview(t *testing.T) {
	for _, allow := range []bool{true, false} {
		var wire bytes.Buffer
		client := newCCDTACPClient(&wire, "agent-a", "ctx")
		client.sessionID = "session-a"
		client.review = func(string, bool, map[string]any) bool { return allow }
		client.handle(acpFrame{ID: json.RawMessage(`"p-1"`), Method: "session/request_permission", Params: json.RawMessage(`{"sessionId":"session-a","toolCall":{"kind":"execute","rawInput":{"command":"dir"}},"options":[{"optionId":"yes","kind":"allow_once"},{"optionId":"no","kind":"reject_once"}]}`)})
		want := `"optionId":"no"`
		if allow {
			want = `"optionId":"yes"`
		}
		if !strings.Contains(wire.String(), want) {
			t.Fatalf("allow=%v: %s", allow, wire.String())
		}
	}
}
