import { describe, expect, it, vi } from "vitest";
import type { InstallerEvent } from "./events.js";
import {
  DAEMON_RUNTIME_SETUP_SCHEMA,
  installRuntimeWithDaemon,
  spawnDaemonRuntimeLogin,
} from "./daemon-runtime-setup.js";

describe("installRuntimeWithDaemon", () => {
  it("delegates FreeHand installation to the daemon without a localmodels kit", async () => {
    const run = vi.fn(async (_executable, args, options) => {
      expect(args).toEqual([
        "runtime-setup",
        "install",
        "--runtime",
        "freehand",
        "--harness-root",
        "/managed/runtime/harness",
        "--jsonl",
      ]);
      options?.onStdout?.(
        JSON.stringify({
          schema: DAEMON_RUNTIME_SETUP_SCHEMA,
          event: "result",
          installed: true,
          authenticated: false,
          executable: "/managed/freehand",
          version: "0.1.5",
        }) + "\n",
      );
      return { code: 0, stdout: "", stderr: "" };
    });
    expect(
      await installRuntimeWithDaemon({
        runtime: "freehand",
        platform: "linux",
        daemonExecutable: "/daemon",
        harnessRoot: "/managed/runtime/harness",
        run,
      }),
    ).toMatchObject({
      installed: true,
      authenticated: false,
      version: "0.1.5",
    });
    expect(run).toHaveBeenCalledOnce();
  });

  it("rejects Windows FreeHand install and login before invoking the daemon", async () => {
    const run = vi.fn();
    await expect(
      installRuntimeWithDaemon({
        runtime: "freehand",
        platform: "win32",
        harnessRoot: "C:\\managed",
        run,
      }),
    ).rejects.toMatchObject({ code: "RUNTIME_PLATFORM_UNSUPPORTED" });
    expect(() =>
      spawnDaemonRuntimeLogin({ runtime: "freehand", platform: "win32" }),
    ).toThrow("FreeHand is not supported on Windows.");
    expect(run).not.toHaveBeenCalled();
  });
  it("delegates install to daemon runtime-setup and streams byte progress", async () => {
    const events: InstallerEvent[] = [];
    const seenArgs: string[][] = [];

    const result = await installRuntimeWithDaemon({
      runtime: "antigravity",
      harnessRoot: "/tmp/linger/runtime/harness",
      daemonExecutable: "/opt/linger/linger-computer-daemon",
      tool: {
        python: "/opt/localmodels/bin/python3",
        moduleDirectory: "/opt/localmodels/kit",
        stateDirectory: "/tmp/linger/runtime/localmodels/state",
        baseDirectory: "/tmp/linger/runtime/localmodels/models",
      },
      nodeExecutable: "/opt/node/bin/node",
      platform: "darwin",
      onEvent: (event) => events.push(event),
      run: async (_exe, args, opts) => {
        seenArgs.push([...args]);
        expect(opts?.capture).toBe(false);
        expect(opts?.onOutput).toBeUndefined();
        opts?.onStdout?.(
          JSON.stringify({
            schema: DAEMON_RUNTIME_SETUP_SCHEMA,
            event: "status",
            status: {
              runtime: "antigravity",
              phase: "installing",
              progress: { completed: 512, total: 1024 },
            },
          }) + "\n",
        );
        opts?.onStdout?.(
          JSON.stringify({
            schema: DAEMON_RUNTIME_SETUP_SCHEMA,
            event: "result",
            status: { runtime: "antigravity", phase: "installed" },
            executable:
              "/tmp/linger/runtime/harness/tools/antigravity/1.5.20/agy",
            version: "1.5.20",
            installed: true,
            authenticated: false,
          }) + "\n",
        );
        return { code: 0, stdout: "", stderr: "" };
      },
    });

    expect(seenArgs[0]).toEqual([
      "runtime-setup",
      "install",
      "--runtime",
      "antigravity",
      "--harness-root",
      "/tmp/linger/runtime/harness",
      "--jsonl",
      "--python",
      "/opt/localmodels/bin/python3",
      "--module-dir",
      "/opt/localmodels/kit",
      "--state-dir",
      "/tmp/linger/runtime/localmodels/state",
      "--base-dir",
      "/tmp/linger/runtime/localmodels/models",
      "--node",
      "/opt/node/bin/node",
    ]);
    expect(result).toEqual({
      installed: true,
      authenticated: false,
      executable: "/tmp/linger/runtime/harness/tools/antigravity/1.5.20/agy",
      version: "1.5.20",
      status: { runtime: "antigravity", phase: "installed" },
    });
    expect(events).toHaveLength(1);
    expect(events[0]).toMatchObject({
      kind: "stage",
      stage: "runtime",
      progress: {
        unit: "bytes",
        completed: 512,
        total: 1024,
        subject: "harness",
        name: "antigravity",
      },
    });
  });

  it("propagates structured error code when daemon runtime-setup fails", async () => {
    await expect(
      installRuntimeWithDaemon({
        runtime: "codex",
        harnessRoot: "/tmp/linger/runtime/harness",
        daemonExecutable: "/opt/linger/linger-computer-daemon",
        platform: "linux",
        run: async (_exe, _args, opts) => {
          opts?.onStdout?.(
            JSON.stringify({
              schema: DAEMON_RUNTIME_SETUP_SCHEMA,
              event: "error",
              code: "RUNTIME_SETUP_BUSY",
              message: "Another runtime installation is already running.",
              retryable: true,
            }) + "\n",
          );
          return { code: 1, stdout: "", stderr: "" };
        },
      }),
    ).rejects.toMatchObject({
      code: "RUNTIME_SETUP_BUSY",
      message: "Another runtime installation is already running.",
    });
  });

  it("returns null without spawning the daemon for Linger-managed Pi", async () => {
    let called = false;
    const result = await installRuntimeWithDaemon({
      runtime: "pi",
      harnessRoot: "/tmp/linger/runtime/harness",
      daemonExecutable: "/opt/linger/linger-computer-daemon",
      platform: "darwin",
      run: async () => {
        called = true;
        return { code: 0, stdout: "", stderr: "" };
      },
    });
    expect(result).toBeNull();
    expect(called).toBe(false);
  });
});
