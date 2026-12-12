import type { ComputerRelease } from "../../../src/agent/runner-gateway/computer-release.js";
import type {
  ActiveOperation,
  AgentToDaemonEnvelope,
  RunnerWelcome,
} from "@linger/wire-contracts/runner-gateway/types";
import {
  RunnerGateway,
  type RunnerGatewayConnection,
  type RunnerGatewayOptions,
} from "../../../src/agent/runner-gateway/runner-gateway.js";
import {
  createTestLocalComputerRegistry,
  type TestLocalComputerRegistry,
} from "./local-computer-registry.js";

export { testRegistrationId } from "./local-computer-registry.js";

const testReleaseTargets = {
  "linux-x64": {
    app: {
      file: `app-linux-x64-${"a".repeat(64)}.tar.gz`,
      sha256: "a".repeat(64),
      size: 10,
    },
    deps: {
      file: `deps-linux-x64-${"d".repeat(64)}.tar.gz`,
      sha256: "d".repeat(64),
      size: 20,
    },
  },
};
/** The Computer release test gateways ship unless a test passes `computerRelease: undefined`. */
export const testComputerRelease: ComputerRelease = {
  root: "/nonexistent/computer-release",
  version: "0.40.0",
  targets: testReleaseTargets,
  installerTemplate: "",
  uninstallerTemplate: "",
  windowsInstallerTemplate: "",
  windowsUninstallerTemplate: "",
};

const testRegistries = new WeakMap<RunnerGateway, TestLocalComputerRegistry>();

/**
 * Production reads Computers and placements from TeamHub. Test gateways read
 * them from a test registry and accept every Daemon Identity proof.
 */
export const createTestRunnerGateway = (
  options: Partial<RunnerGatewayOptions> & {
    readonly computerRegistry?: TestLocalComputerRegistry;
  } = {},
): RunnerGateway => {
  const computerRegistry =
    options.computerRegistry ?? createTestLocalComputerRegistry();
  const gateway = new RunnerGateway({
    ...options,
    computerRegistry,
    computerRelease:
      "computerRelease" in options
        ? options.computerRelease
        : testComputerRelease,
    computerDaemonIdentityVerifier: options.computerDaemonIdentityVerifier ?? {
      verify: () => {},
    },
  });
  testRegistries.set(gateway, computerRegistry);
  return gateway;
};

/** The registry a test gateway reads Computers and placements from. */
export const testRegistryOf = (
  gateway: RunnerGateway,
): TestLocalComputerRegistry => {
  const registry = testRegistries.get(gateway);
  if (!registry) throw new Error("Not a test Runner Gateway");
  return registry;
};

/** Completes the negotiated inventory exchange for an idle fixture Computer. */
export async function acceptNegotiatedConnection(
  gateway: RunnerGateway,
  ...[principal, hello, peer]: Parameters<RunnerGateway["acceptConnection"]>
): ReturnType<RunnerGateway["acceptConnection"]> {
  let welcome: RunnerWelcome | undefined;
  const connection = await gateway.acceptConnection(principal, hello, {
    send: async (frame) => {
      if (frame.type === "runner.welcome") welcome = frame;
      await peer.send(frame);
    },
    close: (code, reason) => peer.close(code, reason),
  });
  await acknowledgeActiveOperations(connection, {
    sent: welcome ? [welcome] : [],
  });
  return connection;
}

const acknowledgedActiveOperations = new WeakSet<RunnerGatewayConnection>();

export async function acknowledgeActiveOperations(
  connection: RunnerGatewayConnection,
  peer: { readonly sent: readonly AgentToDaemonEnvelope[] },
  operations: ActiveOperation[] = [],
): Promise<void> {
  if (acknowledgedActiveOperations.has(connection)) return;
  const welcome = peer.sent.find((frame) => frame.type === "runner.welcome");
  if (
    welcome?.type === "runner.welcome" &&
    welcome.service_features?.includes("freehand_runtime")
  ) {
    await connection.receive({
      type: "runner.active_operations",
      protocol_version: "2",
      runner_id: welcome.runner_id,
      connection_epoch: welcome.connection_epoch,
      active_operations: operations,
    });
    acknowledgedActiveOperations.add(connection);
  }
}
