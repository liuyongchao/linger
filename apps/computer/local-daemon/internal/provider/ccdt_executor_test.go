package provider

import (
	"context"
	"fmt"
	"testing"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

type ccdtFixtureBackend struct {
	t        *testing.T
	identity string
	sessions map[string]string
}

func (b ccdtFixtureBackend) Start(_ context.Context, _ string, spec native.RunSpec) (*native.Run, error) {
	b.t.Helper()
	previous := b.sessions[b.identity]
	if spec.ResumeID != previous {
		b.t.Fatalf("%s resumed %q, want %q", b.identity, spec.ResumeID, previous)
	}
	session := "fixture-" + b.identity
	b.sessions[b.identity] = session
	return finishedRun(native.Outcome{Status: "completed", SessionID: session, Output: b.identity}), nil
}

type unansweringBackend struct{ err error }

func (b unansweringBackend) Start(context.Context, string, native.RunSpec) (*native.Run, error) {
	return nil, b.err
}

func TestCCDTStartTimeoutFailureCodes(t *testing.T) {
	for _, item := range []struct {
		name, want string
		err        error
	}{
		{"request", "network_error", fmt.Errorf("CCDT session/new: %w", native.ErrCCDTUnresponsive)},
		{"saved session", "session_not_found", fmt.Errorf("%w: %w", native.ErrSessionNotFound, native.ErrCCDTUnresponsive)},
	} {
		t.Run(item.name, func(t *testing.T) {
			executor := Executor{NewBackend: func(string, native.Profile) (native.Runtime, error) {
				return unansweringBackend{err: item.err}, nil
			}}
			execution, err := executor.Start(t.Context(), OperationSpec{
				OperationKind: "run.start", Provider: "ccdt", ExecutablePath: "fixture-only",
				WorkingDirectory: t.TempDir(), TaskID: "fixture-task", Prompt: "synthetic input",
				TenantID: "tenant-fixture", OwnerActorID: "owner-fixture", AgentID: "agent", ScopeID: "room",
			}, func(context.Context, protocol.Event) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if result := <-execution.Result; result.Status != "failed" || result.FailureCode != item.want {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

func TestCCDTFixtureRoutesIndependentAgentsAndConversations(t *testing.T) {
	sessions := map[string]string{}
	var routed []string
	executor := Executor{NewBackend: func(kind string, profile native.Profile) (native.Runtime, error) {
		identity := kind + ":" + profile.AgentID + ":" + profile.ContextKey
		routed = append(routed, identity)
		return ccdtFixtureBackend{t: t, identity: identity, sessions: sessions}, nil
	}}
	for _, item := range []struct{ provider, agent, conversation string }{
		{"ccdt", "agent-a", "conversation-one"},
		{"claude", "agent-b", "conversation-one"},
		{"ccdt", "agent-a", "conversation-one"},
		{"ccdt", "agent-a", "conversation-two"},
		{"claude", "agent-b", "conversation-one"},
		{"claude", "agent-a", "conversation-one"},
	} {
		identity := item.provider + ":" + item.agent + ":" + item.conversation
		execution, err := executor.Start(t.Context(), OperationSpec{
			OperationKind: "run.start", Provider: item.provider, ExecutablePath: "fixture-only",
			WorkingDirectory: t.TempDir(), TaskID: "fixture-task", Prompt: "synthetic input",
			TenantID: "tenant-fixture", OwnerActorID: "owner-fixture", AgentID: item.agent,
			ScopeID: item.conversation, ResumeSessionID: sessions[identity],
		}, func(context.Context, protocol.Event) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		result := <-execution.Result
		if result.Status != "completed" || result.SessionID != "fixture-"+identity {
			t.Fatalf("route %s: %+v", identity, result)
		}
	}
	if len(routed) != 6 || len(sessions) != 4 {
		t.Fatalf("unexpected retry, fallback or shared session: routes=%v sessions=%v", routed, sessions)
	}
}
