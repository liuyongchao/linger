import { afterEach, expect, it, vi } from "vitest";
import { mkdtemp, rm, writeFile, mkdir } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import {
  installNativeRuntime,
  inspectRuntime,
  prepareRuntime,
  runtimeEnvironmentFromDescriptors,
  runtimeBinding,
} from "./managed-runtimes.js";
import * as kit from "./localmodels-tool.js";
import { saveRuntimeProfile, readRuntimeProfile } from "./runtime-profile.js";
import { atomicPrivate, privateDirectory } from "./instance.js";
const roots: string[] = [];
afterEach(async () => {
  vi.restoreAllMocks();
  vi.unstubAllEnvs();
  await Promise.all(
    roots.splice(0).map((root) => rm(root, { recursive: true, force: true })),
  );
});
async function fixture() {
  const home = await mkdtemp(path.join(tmpdir(), "runtime-delegate-"));
  roots.push(home);
  return {
    home,
    source: "local" as const,
    signal: new AbortController().signal,
    onEvent: vi.fn(),
  };
}
it("uses the upstream-selected profile even when the launcher inherited another profile", () => {
  vi.stubEnv("CODEX_HOME", "/external/inherited");
  const descriptor = {
    executable: "/chosen/codex",
    installed: true,
    authenticated: true,
    authMode: null,
    argvPrefix: [],
    loginCommand: null,
    runtime: "codex" as const,
    environment: { CODEX_HOME: "/selected/profile" },
  };
  expect(runtimeEnvironmentFromDescriptors([descriptor]).CODEX_HOME).toBe(
    "/selected/profile",
  );
});

it.each(["incompatible", "not_installed"] as const)(
  "keeps the managed account when repairing a %s Codex runtime across an update",
  async (status) => {
    const options = await fixture();
    await saveRuntimeProfile(options.home, "codex", { "auth.json": "{}" });
    const profile = (await readRuntimeProfile(options.home, "codex"))!;
    const localmodels = vi.spyOn(kit, "runLocalmodels");
    const onDescriptor = vi.fn();
    await prepareRuntime(
      "codex",
      {
        ...options,
        source: "subscription",
        reuseInstalledIfCompatible: true,
        onDescriptor,
      },
      {
        probeRuntimes: async () => [
          {
            type: "codex",
            status,
            installed: status === "incompatible",
            authenticated: false,
            version: "0.1.0",
          },
        ],
        installWithDaemon: async ({ env }) => {
          expect(env?.CODEX_HOME).toBe(profile.directory);
          return {
            installed: true,
            authenticated: true,
            executable: process.execPath,
            version: "0.171.0",
          };
        },
      },
    );
    expect(onDescriptor).toHaveBeenCalledWith(
      expect.objectContaining({
        executable: process.execPath,
        configFingerprint: profile.fingerprint,
        computer: { authFile: path.join(profile.directory, "auth.json") },
      }),
    );
    expect(
      runtimeEnvironmentFromDescriptors([onDescriptor.mock.calls[0]![0]])
        .CODEX_HOME,
    ).toBe(profile.directory);
    expect(localmodels).not.toHaveBeenCalled();
  },
);

it("repairs an incompatible subscription runtime with the native installer and no Kit", async () => {
  const options = await fixture();
  const localmodels = vi.spyOn(kit, "runLocalmodels");
  const installWithDaemon = vi.fn(async (_input: unknown) => ({
    installed: true,
    authenticated: true,
    executable: "/managed/claude",
  }));
  const result = await prepareRuntime(
    "claude",
    { ...options, reuseInstalled: true },
    {
      installWithDaemon,
      probeRuntimes: async () => [
        {
          type: "claude",
          status: "incompatible",
          installed: true,
          authenticated: false,
          version: "2.1.100",
        },
      ],
    },
  );
  expect(result.state).toBe("ready");
  expect(installWithDaemon).toHaveBeenCalledOnce();
  expect(installWithDaemon.mock.calls[0]?.[0]).not.toHaveProperty("tool");
  expect(localmodels).not.toHaveBeenCalled();
});

it("reuses a compatible subscription across updates without reading the Kit pin", async () => {
  const options = await fixture();
  const kitPin = vi.spyOn(kit, "pinnedToolSource");
  const stateDir = path.join(options.home, "runtime", "localmodels", "state");
  const codexHome = path.join(options.home, "profiles", "codex");
  const claudeDir = path.join(options.home, "profiles", "claude");
  // model-source.json is read only as a private file, as localmodels writes it.
  await privateDirectory(stateDir);
  await atomicPrivate(
    path.join(stateDir, "model-source.json"),
    JSON.stringify({
      schema: "localmodels.model-source/v1",
      mode: "subscription",
      runtime: "codex",
      runtime_model: "",
      model_label: null,
      gateway_url: null,
      environment: {
        CODEX_HOME: codexHome,
        CLAUDE_CONFIG_DIR: claudeDir,
      },
    }),
  );

  const localmodels = vi.spyOn(kit, "runLocalmodels");
  const resolveEnv = vi.fn(async () => ({ CODEX_HOME: "/should-not-run" }));
  const descriptors: unknown[] = [];
  const events: string[] = [];
  const outcome = await prepareRuntime(
    "codex",
    {
      ...options,
      reuseInstalledIfCompatible: true,
      resolveEnv,
      onDescriptor: (descriptor) => descriptors.push(descriptor),
      onEvent: (event) => {
        if (event.message) events.push(event.message);
      },
    },
    {
      probeRuntimes: vi.fn(async () => [
        {
          type: "codex" as const,
          status: "ready" as const,
          installed: true,
          authenticated: true,
          version: "codex-cli 0.171.0",
          executable: "/managed/codex",
        },
      ]),
    },
  );

  expect(outcome.code).toBe(0);
  expect(localmodels).not.toHaveBeenCalled();
  expect(kitPin).not.toHaveBeenCalled();
  expect(resolveEnv).not.toHaveBeenCalled();
  expect(events.some((line) => line.includes("Reusing installed codex"))).toBe(
    true,
  );
  expect(descriptors).toEqual([
    expect.objectContaining({
      runtime: "codex",
      executable: "/managed/codex",
      installed: true,
      authenticated: true,
      environment: { CODEX_HOME: codexHome },
    }),
  ]);
});

it.each([
  [
    "below_baseline",
    {
      type: "codex" as const,
      status: "ready" as const,
      installed: true,
      authenticated: true,
      version: "0.165.0",
      requiredVersion: "0.166.0",
      executable: "/managed/codex",
    },
  ],
  [
    "unparseable_version",
    {
      type: "codex" as const,
      status: "ready" as const,
      installed: true,
      authenticated: true,
      version: "dev-build",
      requiredVersion: "0.166.0",
      executable: "/managed/codex",
    },
  ],
  [
    "incompatible_status",
    {
      type: "codex" as const,
      status: "incompatible" as const,
      installed: true,
      authenticated: false,
      version: "0.171.0",
      executable: "/managed/codex",
    },
  ],
  ["daemon_unavailable", null],
])(
  "prepareRuntime with reuseInstalledIfCompatible uses the native installer and resolves lazy env when %s",
  async (_label, observation) => {
    const options = await fixture();
    const localmodels = vi.spyOn(kit, "runLocalmodels");
    const installWithDaemon = vi.fn(async (_input: unknown) => ({
      installed: true,
      authenticated: true,
      executable: "/managed/codex",
    }));
    const resolveEnv = vi.fn(async () => ({
      CODEX_HOME: "/lazy/codex-home",
    }));

    const outcome = await prepareRuntime(
      "codex",
      {
        ...options,
        reuseInstalledIfCompatible: true,
        resolveEnv,
      },
      {
        installWithDaemon,
        probeRuntimes: vi
          .fn()
          .mockResolvedValueOnce(observation ? [observation] : null)
          .mockResolvedValue([
            {
              type: "codex" as const,
              status: "ready" as const,
              installed: true,
              authenticated: true,
              version: "0.171.0",
              executable: "/managed/codex",
            },
          ]),
      },
    );

    expect(outcome.code).toBe(0);
    expect(resolveEnv).toHaveBeenCalledTimes(1);
    expect(localmodels).not.toHaveBeenCalled();
    expect(installWithDaemon.mock.calls[0]![0]).toMatchObject({
      env: { CODEX_HOME: "/lazy/codex-home" },
    });
  },
);

it("uses the Codex the daemon finds on a fresh install instead of installing a private copy", async () => {
  const options = await fixture();
  const localmodels = vi.spyOn(kit, "runLocalmodels");
  const probeRuntimes = vi.fn(async () => [
    {
      type: "codex" as const,
      status: "ready" as const,
      installed: true,
      authenticated: true,
      version: "0.171.0",
      requiredVersion: "0.166.0",
      executable: "/usr/local/bin/codex",
    },
  ]);
  const outcome = await prepareRuntime("codex", options, {
    probeRuntimes,
  });
  expect(outcome.state).toBe("ready");
  expect(localmodels).not.toHaveBeenCalled();
  expect(probeRuntimes).toHaveBeenCalledTimes(1);
  expect(
    (outcome.details as { executable?: string } | undefined)?.executable,
  ).toBe("/usr/local/bin/codex");
});

it("asks for sign-in, without installing, when the daemon finds Claude Code signed out", async () => {
  const options = await fixture();
  const localmodels = vi.spyOn(kit, "runLocalmodels");
  const probeRuntimes = vi.fn(async () => [
    {
      type: "claude" as const,
      status: "authentication_required" as const,
      installed: true,
      authenticated: false,
      version: "2.1.310 (Claude Code)",
      requiredVersion: "2.1.282",
      executable: "/usr/local/bin/claude",
    },
  ]);
  const outcome = await prepareRuntime("claude", options, {
    probeRuntimes,
  });
  expect(outcome.code).toBe(4);
  expect((outcome.details as { code?: string }).code).toBe(
    "RUNTIME_AUTH_REQUIRED",
  );
  expect(localmodels).not.toHaveBeenCalled();
});

it("uses a discovered Pi without the Kit when BYOK has no bundled Pi", async () => {
  const options = await fixture();
  const localmodels = vi.spyOn(kit, "runLocalmodels");
  const result = await installNativeRuntime(
    "pi",
    { ...options, source: "byok" },
    {
      probeRuntimes: async () => [
        {
          type: "pi",
          installed: true,
          authenticated: true,
          status: "ready",
          executable: "/managed/pi",
        },
      ],
    },
  );
  expect(result.code).toBe(0);
  expect(localmodels).not.toHaveBeenCalled();
});

it("probes host codex directly via daemon when only another runtime has a managed harness", async () => {
  const options = await fixture();
  const managedClaude = path.join(
    options.home,
    "runtime",
    "harness",
    "tools",
    "claude",
    "2.1.310",
    "claude",
  );
  await mkdir(path.dirname(managedClaude), { recursive: true });
  await writeFile(managedClaude, "#!/bin/sh\n", { mode: 0o755 });

  const localmodels = vi.spyOn(kit, "runLocalmodels");
  const probeRuntimes = vi.fn(
    async (probeOptions?: { readonly runtimes?: readonly string[] }) => {
      if (probeOptions?.runtimes?.includes("codex")) {
        return [
          {
            type: "codex" as const,
            status: "ready" as const,
            installed: true,
            authenticated: true,
            version: "0.171.0",
            requiredVersion: "0.166.0",
            executable: "/opt/homebrew/bin/codex",
          },
        ];
      }
      return [
        {
          type: "claude" as const,
          status: "authentication_required" as const,
          installed: true,
          authenticated: false,
          version: "2.1.310",
          requiredVersion: "2.1.282",
          executable: managedClaude,
        },
      ];
    },
  );

  // Switching to host codex must not spawn localmodels just because claude has a managed harness.
  const codex = await inspectRuntime("codex", options, {
    probeRuntimes,
  });
  expect(codex).toMatchObject({
    runtime: "codex",
    installed: true,
    ready: true,
    executable: "/opt/homebrew/bin/codex",
  });
  expect(localmodels).not.toHaveBeenCalled();

  // Existing private executables are passed directly to the daemon.
  const claude = await inspectRuntime("claude", options, {
    probeRuntimes,
  });
  expect(claude).toMatchObject({
    runtime: "claude",
    installed: true,
    ready: false,
    executable: managedClaude,
  });
  expect(localmodels).not.toHaveBeenCalled();
});

it("rejects a failed Pi probe even when an explicit path is set", async () => {
  const opts = await fixture();
  const { prepareByokNativeRuntime } = await import("./byok-source.js");
  await expect(
    prepareByokNativeRuntime(
      "pi",
      {
        ...opts,
        source: "byok",
        env: { LINGER_PI_PATH: path.join(opts.home, "missing") },
      },
      {
        probeRuntimes: async () => [
          {
            type: "pi",
            status: "error",
            installed: true,
            authenticated: false,
          },
        ],
      },
    ),
  ).resolves.toMatchObject({
    state: "failed",
    message: expect.stringContaining("could not prepare pi"),
  });
});

it("keeps the host login for orphan files and incomplete managed profiles", async () => {
  const { home } = await fixture();
  const dir = path.join(home, "runtime/harness/runtime/codex");
  await privateDirectory(dir);
  await atomicPrivate(path.join(dir, "config.toml"), "fixture=true");
  expect((await runtimeBinding(home, "codex")).environment).toEqual({});
  await atomicPrivate(
    path.join(dir, "localmodels-auth.json"),
    JSON.stringify({
      schema: "localmodels.runtime-auth-owned/v1",
      files: { "auth.json": "a".repeat(64) },
    }),
  );
  expect((await runtimeBinding(home, "codex")).environment).toEqual({});
  await atomicPrivate(path.join(dir, "auth.json"), "{}");
  expect((await runtimeBinding(home, "codex")).environment).toEqual({
    CODEX_HOME: dir,
  });
});

it.each([
  ["win32", "aarch64-pc-windows-msvc", "codex.exe"],
  ["darwin", "aarch64-apple-darwin", "codex"],
] as const)(
  "leaves managed Codex discovery on %s to the daemon",
  async (platform, target, name) => {
    const { home } = await fixture();
    const tools = path.join(home, "runtime/harness/tools/codex");
    await privateDirectory(path.join(tools, "0.172.0"));
    const bin = path.join(tools, "0.171.0/package/vendor", target, "bin");
    await privateDirectory(bin);
    const executable = path.join(bin, name);
    await atomicPrivate(executable, "fixture");
    expect(await runtimeBinding(home, "codex", platform, {})).toMatchObject({
      installed: false,
      executable: null,
    });
  },
);

it.each(["local", "byok"] as const)(
  "uses one daemon probe for %s Pi and leaves old managed paths to the daemon",
  async (source) => {
    const options = await fixture();
    const executable = path.join(options.home, "tools", "pi");
    const old = path.join(
      options.home,
      "runtime",
      "harness",
      "tools",
      "pi",
      "1.2.0",
      "bin",
      "pi",
    );
    const state = path.join(options.home, "runtime", "localmodels", "state");
    await privateDirectory(state);
    await privateDirectory(path.dirname(old));
    await atomicPrivate(old, "legacy");
    await atomicPrivate(
      path.join(state, "model-source.json"),
      JSON.stringify({
        schema: "localmodels.model-source/v1",
        runtime_paths: { pi: old },
      }),
    );
    const probeRuntimes = vi.fn(async () => [
      {
        type: "pi" as const,
        status: "ready" as const,
        installed: true,
        authenticated: true,
        executable,
        version: "1.5.2",
      },
    ]);
    const installWithDaemon = vi.fn();
    const kitCommand = vi.spyOn(kit, "runLocalmodels");
    const kitInstall = vi.spyOn(kit, "ensureLocalmodelsTool");
    const result = await prepareRuntime(
      "pi",
      { ...options, source, env: {} },
      { probeRuntimes, installWithDaemon },
    );
    expect(result).toMatchObject({ code: 0, details: { executable } });
    expect(probeRuntimes).toHaveBeenCalledOnce();
    expect(probeRuntimes).toHaveBeenCalledWith(
      expect.objectContaining({
        includeBundled: true,
        harnessRoot: path.join(options.home, "runtime", "harness"),
      }),
    );
    expect(probeRuntimes).not.toHaveBeenCalledWith(
      expect.objectContaining({ configuredPaths: expect.anything() }),
    );
    expect(installWithDaemon).not.toHaveBeenCalled();
    expect(kitInstall).not.toHaveBeenCalled();
    expect(kitCommand).not.toHaveBeenCalled();
  },
);
it("fails closed when the daemon cannot verify Pi", async () => {
  const options = await fixture();
  const kitCommand = vi.spyOn(kit, "runLocalmodels");
  const result = await prepareRuntime("pi", options, {
    probeRuntimes: async () => null,
  });
  expect(result).toMatchObject({ code: 5, state: "failed" });
  expect(kitCommand).not.toHaveBeenCalled();
});
