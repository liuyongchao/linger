package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/transport"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
)

func TestFreeHandDiagnosticsRequireNegotiation(t *testing.T) {
	input := json.RawMessage(`[{"type":"codex","status":"ready","protocol":"app-server","models":[]},{"type":"freehand","status":"ready","protocol":"acp","models":[{"id":"freehand-default"}]}]`)
	for _, negotiated := range []bool{false, true} {
		filtered, _ := filterGatewayDiagnosticsJSON(input, true, true, true, negotiated)
		if strings.Contains(string(filtered), "freehand") != negotiated || !strings.Contains(string(filtered), "codex") {
			t.Fatalf("negotiated=%v: %s", negotiated, filtered)
		}
	}
	hello, _ := filterGatewayDiagnosticsJSON(input, false, false, false)
	if strings.Contains(string(hello), "freehand") {
		t.Fatalf("hello disclosed unnegotiated enum: %s", hello)
	}
}

func TestFreeHandActiveOperationsWaitForNegotiation(t *testing.T) {
	for _, negotiated := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "capable"}[negotiated], func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			device, err := transport.GenerateIdentity()
			if err != nil {
				t.Fatal(err)
			}
			ledger := newTestLedger(t)
			identity := OperationIdentity{
				ProtocolVersion: "2", HostAccess: "trusted", OperationKind: "run.start",
				ExecutionContextKey: "context-1", RuntimeInstanceID: "runtime-1", ContextViewRef: string(testContextViewRef),
				TenantID: "tenant-1", RunnerID: "computer-1", RegistrationID: "reg-freehand", AssignmentRevision: 1,
				AgentID: "agent-1", OperationID: "op-freehand", ConnectionEpoch: 1, RunnerRevision: 1,
				Generation: 1, ExecutionLeaseID: "lease-1", WorkspaceGrantID: "grant-1", RuntimeType: "freehand",
			}
			if _, err := ledger.Begin(ctx, identity); err != nil {
				t.Fatal(err)
			}
			if _, err := ledger.Append(ctx, identity, protocol.Event{Type: protocol.EventOperationAccepted, RuntimeType: identity.RuntimeType, OperationID: identity.OperationID}); err != nil {
				t.Fatal(err)
			}
			codex := identity
			codex.OperationID, codex.RuntimeType = "op-codex", "codex"
			codex.RegistrationID = "reg-codex"
			if _, err := ledger.Begin(ctx, codex); err != nil {
				t.Fatal(err)
			}
			d, err := newTestDaemon(t, Options{ComputerID: "computer-1", IdentityStore: fakeStore{value: device}, ControlPlane: fakeControlPlane{stream: &fakeStream{}}, OperationResolver: fakeOperationResolver{}, Ledger: ledger})
			if err != nil {
				t.Fatal(err)
			}
			hello, revision, err := d.connectionHello(ctx, device)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(hello.ActiveOperations), "freehand") || !strings.Contains(string(hello.ActiveOperations), "op-codex") {
				t.Fatalf("legacy hello inventory: %s", hello.ActiveOperations)
			}
			if _, err := ledger.Complete(ctx, identity, protocol.Event{Type: protocol.EventOperationCompleted, RuntimeType: identity.RuntimeType, OperationID: identity.OperationID}); err != nil {
				t.Fatal(err)
			}
			stream := &fakeStream{}
			welcome := protocol.Command{Type: protocol.CommandRunnerWelcome, ConnectionEpoch: 2, ReconcileOperationIDs: []string{identity.OperationID}}
			if negotiated {
				welcome.ServiceFeatures = []string{"freehand_runtime"}
			}
			if err := d.acceptRunnerWelcome(ctx, ctx, stream, welcome, revision); err != nil {
				t.Fatal(err)
			}
			events := stream.snapshotEvents()
			if negotiated {
				if len(events) < 3 || events[0].Type != protocol.EventRunnerActiveOperations || events[0].ConnectionEpoch != 2 || !strings.Contains(string(events[0].Payload), "op-freehand") {
					t.Fatalf("missing exact pre-terminal inventory before replay: %+v", events)
				}
				if events[1].Type != protocol.EventOperationAccepted || events[2].Type != protocol.EventOperationCompleted {
					t.Fatalf("retained events were not replayed after inventory: %+v", events)
				}
			} else if len(events) != 0 {
				t.Fatalf("legacy service received FreeHand frames: %+v", events)
			}
			d.deliverRecordedOperationEvent(ctx, protocol.Event{Type: protocol.EventOperationAccepted, RuntimeType: "freehand"})
			if !negotiated && len(stream.snapshotEvents()) != 0 {
				t.Fatal("legacy service received a live FreeHand event")
			}
			d.deliverRecordedOperationEvent(ctx, protocol.Event{Type: protocol.EventOperationAccepted, RuntimeType: "codex"})
			events = stream.snapshotEvents()
			if len(events) == 0 || events[len(events)-1].RuntimeType != "codex" {
				t.Fatal("other runtime delivery was blocked")
			}
		})
	}
}
