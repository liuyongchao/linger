import { afterEach, describe, expect, it } from "vitest";
import type {
  ActiveOperation,
  AgentToDaemonEnvelope,
  OperationStart,
  RunnerHello,
} from "@linger/wire-contracts/runner-gateway/types";
import type { RunnerGatewayConnection } from "../../../src/agent/runner-gateway/runner-gateway.js";
import { createTestRunnerGateway } from "../test-support/runner-gateway.js";
import {
  acceptReadyConnection,
  authenticatedPrincipal,
  defaultAgentPlacement,
  event,
  hello,
  orphanActiveOperation,
  RecordingPeer,
  runTarget,
} from "./runner-gateway-fixtures.js";

const connections: RunnerGatewayConnection[] = [];
afterEach(() => {
  for (const connection of connections.splice(0)) connection.disconnect();
});

class InventoryPeer extends RecordingPeer {
  reconciled = 0;
  override async send(frame: AgentToDaemonEnvelope): Promise<void> {
    if (frame.type === "runner.reconciled") this.reconciled++;
    await super.send(frame);
  }
}

function greeting(version = "0.80.0"): RunnerHello {
  return {
    ...hello(),
    daemon_version: version,
    runtimes: ["freehand"],
    runtime_diagnostics: [
      {
        type: "freehand",
        status: "ready",
        protocol: "acp",
        checked_at: new Date().toISOString(),
        models: [
          {
            id: "freehand-default",
            label: "FreeHand configured model",
            allowed_reasoning_effort: [],
          },
        ],
      },
    ],
  };
}

function inventory(peer: RecordingPeer, operations: ActiveOperation[] = []) {
  const welcome = peer.sent.find((frame) => frame.type === "runner.welcome");
  if (welcome?.type !== "runner.welcome") throw new Error("Missing welcome");
  return {
    type: "runner.active_operations" as const,
    protocol_version: "2" as const,
    runner_id: welcome.runner_id,
    connection_epoch: welcome.connection_epoch,
    active_operations: operations,
  };
}

async function acknowledgeRunner(
  connection: RunnerGatewayConnection,
  peer: RecordingPeer,
): Promise<void> {
  const command = peer.sent.find(
    (frame) => frame.type === "agent_runner.ensure",
  );
  if (command?.type !== "agent_runner.ensure")
    throw new Error("Missing ensure");
  await connection.receive({
    type: "agent_runner.state",
    state: "ready",
    protocol_version: "2",
    command_id: command.command_id,
    runner_id: command.runner_id,
    tenant_id: command.tenant_id,
    registration_id: command.registration_id,
    assignment_revision: command.assignment_revision,
    agent_id: command.agent_id,
    connection_epoch: command.connection_epoch,
    runner_revision: command.runner_revision,
    runner_pid: 100,
  });
}

function active(start: OperationStart): ActiveOperation {
  return {
    ...orphanActiveOperation(),
    protocol_version: start.protocol_version,
    host_access: start.host_access,
    tenant_id: start.tenant_id,
    runner_id: start.runner_id,
    registration_id: start.registration_id,
    assignment_revision: start.assignment_revision,
    execution_context_key: start.execution_context_key,
    runtime_instance_id: start.runtime_instance_id,
    context_view_ref: start.context_view_ref,
    agent_id: start.agent_id,
    operation_id: start.operation_id,
    connection_epoch: start.connection_epoch,
    runner_revision: start.runner_revision,
    generation: start.generation,
    execution_lease_id: start.execution_lease_id,
    workspace_grant_id: start.workspace_grant_id,
    runtime_type: start.runtime_type,
    last_emitted_seq: 1,
    last_acked_seq: 0,
  };
}

describe("FreeHand reconnect inventory", () => {
  it.each(["0.79.0", "0.80.0", "dev"])(
    "negotiates inventory at the Computer floor %s",
    async (version) => {
      const gateway = createTestRunnerGateway();
      const peer = new InventoryPeer();
      const connection = await gateway.acceptConnection(
        authenticatedPrincipal(),
        { ...hello(), daemon_version: version },
        peer,
      );
      connections.push(connection);
      if (version === "0.79.0") {
        expect(peer.reconciled).toBe(1);
        return;
      }
      expect(peer.reconciled).toBe(0);
      await connection.receive(inventory(peer));
      expect(peer.reconciled).toBe(1);
      await expect(connection.receive(inventory(peer))).rejects.toThrow(
        "Unexpected active Operation inventory",
      );
    },
  );

  it.each(["inventory-first", "runners-first"])(
    "preserves unacknowledged acceptance and orphan cancellation: %s",
    async (order) => {
      const gateway = createTestRunnerGateway();
      const placement = defaultAgentPlacement({
        runtime: { type: "freehand", model: "freehand-default" },
      });
      const firstPeer = new InventoryPeer();
      const first = await acceptReadyConnection(
        gateway,
        firstPeer,
        greeting(),
        placement,
      );
      connections.push(first);
      const target = runTarget();
      const operation = await gateway.startOperation({
        ...target,
        request: { ...target.request, runtime: { type: "freehand" } },
      });
      void operation.result.catch(() => undefined);
      const start = firstPeer.sent.find(
        (frame) => frame.type === "operation.start",
      );
      if (start?.type !== "operation.start") throw new Error("Missing start");
      first.disconnect();
      const peer = new InventoryPeer();
      const connection = await gateway.acceptConnection(
        authenticatedPrincipal(),
        greeting(),
        peer,
      );
      connections.push(connection);
      const orphan = {
        ...orphanActiveOperation(),
        runtime_type: "freehand" as const,
      };
      const publish = () =>
        connection.receive(inventory(peer, [active(start), orphan]));
      const ready = () => acknowledgeRunner(connection, peer);
      await (order === "inventory-first" ? publish() : ready());
      expect(peer.reconciled).toBe(0);
      expect(
        peer.sent.some(
          (frame) =>
            frame.type === "operation.start" || frame.type === "cancel",
        ),
      ).toBe(false);
      await (order === "inventory-first" ? ready() : publish());
      expect(peer.reconciled).toBe(1);
      expect(
        peer.sent.find((frame) => frame.type === "operation.start"),
      ).toEqual(start);
      expect(peer.sent).toContainEqual(
        expect.objectContaining({
          type: "cancel",
          operation_id: orphan.operation_id,
          runtime_type: "freehand",
        }),
      );
      await connection.receive(
        event(start, 1, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
      );
      await connection.receive(
        event(start, 2, {
          type: "operation.completed",
          result: {
            type: "run",
            final_response: "done",
            session: { thread_id: "owned-session" },
          },
        }),
      );
      await expect(operation.result).resolves.toMatchObject({
        type: "run",
        final_response: "done",
      });
    },
  );

  it.each(["stale-epoch", "tenant", "runner", "runtime", "duplicate"])(
    "rejects an invalid inventory: %s",
    async (invalid) => {
      const gateway = createTestRunnerGateway();
      const peer = new InventoryPeer();
      const connection = await gateway.acceptConnection(
        authenticatedPrincipal(),
        greeting(),
        peer,
      );
      connections.push(connection);
      const operation = {
        ...orphanActiveOperation(),
        runtime_type: "freehand" as const,
      };
      const frame = inventory(peer, [operation]);
      if (invalid === "stale-epoch") frame.connection_epoch++;
      if (invalid === "tenant") operation.tenant_id = "tenant-other";
      if (invalid === "runner") operation.runner_id = "runner-other";
      if (invalid === "runtime")
        frame.active_operations[0] = { ...operation, runtime_type: "codex" };
      if (invalid === "duplicate") frame.active_operations.push(operation);
      await expect(connection.receive(frame)).rejects.toThrow();
      expect(peer.reconciled).toBe(0);
    },
  );
});
