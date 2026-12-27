import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import net from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import { parseEnv } from "node:util";

import { afterEach, describe, expect, it, vi } from "vitest";

import { composeProject, instanceRoot, type Instance } from "./instance.js";
import { readDocumentPreviewSettings } from "./native-document-preview.js";
import { freePort } from "./ports.js";
import {
  inspectNativeProcess,
  startNativeProcess,
  stopNativeProcess,
} from "./native-process.js";
import {
  BUNDLE_RUNTIME_SCHEMA,
  parseNativeRuntime,
  resolveBundleRuntimeEnv,
} from "./native-runtime.js";
import {
  planBundleNativeCommand,
  resolveBundleReleaseDescriptor,
  resolveColdStartTeamHubEnv,
  restoreBaselineNativeRelease,
  switchNativeRelease,
} from "./native-source.js";
import {
  parseLocalReleaseDescriptor,
  parseReleasePointer,
  readJsonIfExists,
  resolveSafeHomePath,
  writeJsonAtomic,
  type LocalReleaseDescriptor,
} from "./release-descriptor.js";
import { parseTeamhubBinaries } from "./teamhub-binaries.js";

const tempDirs: string[] = [];

afterEach(async () => {
  while (tempDirs.length > 0) {
    await rm(tempDirs.pop()!, { recursive: true, force: true });
  }
});

describe("V2 local-installation release descriptors & decoupled bundles", () => {
  it("parses V2 runtime & teamhub manifests without sourceArchiveSha256", () => {
    const rt = parseNativeRuntime({
      schema: BUNDLE_RUNTIME_SCHEMA,
      target: "darwin-arm64",
      artifactId: "node-services-a1b2c3d4e5f6",
      nativeDepsHash: `sha256:${"a".repeat(64)}`,
      files: {
        "dist/main.js": { bytes: 100, sha256: "b".repeat(64) },
      },
    });
    expect(rt.artifactId).toBe("node-services-a1b2c3d4e5f6");
    expect(rt.sourceArchiveSha256).toBeUndefined();

    const th = parseTeamhubBinaries({
      target: "darwin-arm64",
      artifactId: "teamhub-darwin-arm64-a1b2c3d4e5f6",
      goVersion: "1.26.0",
      binaries: {
        teamhub: { file: "teamhub", sha256: "c".repeat(64), bytes: 10 },
        migrate: { file: "migrate", sha256: "d".repeat(64), bytes: 10 },
        account: { file: "account", sha256: "e".repeat(64), bytes: 10 },
      },
    });
    expect(th.artifactId).toBe("teamhub-darwin-arm64-a1b2c3d4e5f6");
    expect(th.sourceArchiveSha256).toBeUndefined();
  });

  it("writes/reads release descriptors atomically, blocks path escapes, and plans bundle commands", async () => {
    const home = await mkdtemp(path.join(tmpdir(), "linger-li-"));
    tempDirs.push(home);

    expect(() => resolveSafeHomePath(home, "../escape")).toThrow(
      "Unsafe relative path",
    );
    expect(() => resolveSafeHomePath(home, "/etc/passwd")).toThrow(
      "Unsafe relative path",
    );

    const mk = (mod: string) => ({
      artifactId: `${mod}-111111111111`,
      originAppVersion: "0.2.15",
      sha256: "a".repeat(64),
      path: `store/${mod}/${mod}-111111111111`,
    });
    const descriptor: LocalReleaseDescriptor = {
      schema: 1,
      appVersion: "0.2.15",
      channel: "stable",
      installedAt: "2026-11-24T12:00:00Z",
      source: "incremental-update",
      compat: {
        minShellVersion: "0.2.0",
        minNativeDepsHash: `sha256:${"a".repeat(64)}`,
        runnerGatewayProtocol: 1,
        dbSchemaEpoch: 892,
        rollbackSafe: true,
      },
      infra: {
        node: "infra/node/v26",
        postgres: "infra/postgres/pg17",
        voiceTools: "infra/voice-tools/lk1",
        nodeDeps: "infra/node-deps/nd-aaaaaaaaaaaaaaaa",
      },
      modules: {
        web: mk("web"),
        backend: mk("backend"),
      },
    };

    const file = path.join(home, "releases/0.2.15/release.json");
    await writeJsonAtomic(file, descriptor);
    const loaded = await readJsonIfExists(file, parseLocalReleaseDescriptor);
    expect(loaded?.appVersion).toBe("0.2.15");

    // Validates optional shell/store source and inputHash on hybrid descriptors.
    const hybrid = parseLocalReleaseDescriptor({
      ...descriptor,
      modules: {
        web: {
          ...descriptor.modules.web,
          source: "store",
          inputHash: "f".repeat(64),
        },
        backend: {
          ...descriptor.modules.backend,
          artifactId: "shell-baseline",
          path: "shell/backend",
          source: "shell",
          inputHash: "e".repeat(64),
        },
      },
    });
    expect(hybrid.modules.backend.source).toBe("shell");
    expect(hybrid.modules.web.inputHash).toBe("f".repeat(64));
    expect(() =>
      parseLocalReleaseDescriptor({
        ...descriptor,
        modules: {
          ...descriptor.modules,
          backend: { ...descriptor.modules.backend, source: "invalid" },
        },
      }),
    ).toThrow("Invalid module entry");

    // Validates optional localmodels / localmodels-python module entries while keeping them optional.
    const withLocalmodels = parseLocalReleaseDescriptor({
      ...descriptor,
      modules: {
        ...descriptor.modules,
        localmodels: {
          artifactId: "shell-baseline",
          originAppVersion: "0.2.15",
          sha256: "c".repeat(64),
          path: "shell/localmodels",
          inputHash: "d".repeat(64),
          source: "shell",
          version: "0.2.0",
        },
        "localmodels-python": {
          artifactId: "localmodels-python-darwin-arm64-111111111111",
          originAppVersion: "0.2.15",
          sha256: "e".repeat(64),
          path: "store/localmodels-python/localmodels-python-darwin-arm64-111111111111",
          inputHash: "f".repeat(64),
          source: "store",
          version: "3.12.16-r20261026.h82f48b18154f",
        },
      },
    });
    expect(withLocalmodels.modules.localmodels?.version).toBe("0.2.0");
    expect(withLocalmodels.modules["localmodels-python"]?.source).toBe("store");
    expect(() =>
      parseLocalReleaseDescriptor({
        ...descriptor,
        modules: {
          ...descriptor.modules,
          localmodels: {
            artifactId: "shell-baseline",
            originAppVersion: "0.2.15",
            sha256: "not-hex",
            path: "shell/localmodels",
          },
        },
      }),
    ).toThrow("Invalid module entry 'localmodels'");

    const ptrFile = path.join(home, "state/current.json");
    await writeJsonAtomic(ptrFile, {
      appVersion: "0.2.15",
      releaseFile: "releases/0.2.15/release.json",
      updatedAt: "2026-11-24T12:00:00Z",
    });
    expect(
      (await readJsonIfExists(ptrFile, parseReleasePointer))?.appVersion,
    ).toBe("0.2.15");

    const nodeEnv = resolveBundleRuntimeEnv({
      nodeDepsDir: path.join(home, "infra/node-deps/nd-aaaaaaaaaaaaaaaa"),
    });
    expect(nodeEnv.NODE_PATH).toContain("nd-aaaaaaaaaaaaaaaa");

    const webCmd = planBundleNativeCommand("web", home, descriptor, {
      platform: "darwin",
      webControlToken: "tok123",
    });
    expect(webCmd.command).toBe(path.join(home, "infra/node/v26/bin/node"));
    expect(webCmd.args[0]).toBe(
      path.join(home, "store/web/web-111111111111/static-host.mjs"),
    );
    expect(webCmd.env.LINGER_WEB_CONTROL_TOKEN).toBe("tok123");
    expect(webCmd.env.LINGER_WEB_ARTIFACT_ID).toBe("web-111111111111");

    const thCmd = planBundleNativeCommand("teamhub", home, descriptor, {
      platform: "win32",
    });
    expect(thCmd.command).toBe(
      path.join(home, "store/backend/backend-111111111111/teamhub/teamhub.exe"),
    );
    expect(thCmd.env.GIN_MODE).toBe("release");

    const fallbackDeps = path.join(
      home,
      "repo/.simplexai-runtime/offline/node-services",
    );
    const nsCmd = planBundleNativeCommand("node-services", home, descriptor, {
      platform: "darwin",
      fallbackNodeDepsDir: fallbackDeps,
    });
    expect(nsCmd.args[0]).toBe("--import");
    expect(nsCmd.args[1]).toMatch(/^file:\/\/\/.*v2-esm-resolve\.mjs$/);
    expect(nsCmd.args[2]).toBe("--conditions=linger-production");
    expect(nsCmd.args[3]).toBe(
      path.join(
        home,
        "store/backend/backend-111111111111/node-services/dist/supervisor.js",
      ),
    );
    expect(nsCmd.env.LINGER_NODE_DEPS_DIR).toBe(
      path.join(home, "infra/node-deps/nd-aaaaaaaaaaaaaaaa"),
    );
    expect(nsCmd.env.LINGER_FALLBACK_NODE_DEPS_DIR).toBe(fallbackDeps);
    expect(nsCmd.env.NODE_PATH?.split(path.delimiter).slice(0, 2)).toEqual([
      path.join(home, "infra/node-deps/nd-aaaaaaaaaaaaaaaa", "node_modules"),
      path.join(fallbackDeps, "node_modules"),
    ]);
    expect(nsCmd.env.LINGER_VOICE_RUNTIME_DIR).toBe(
      path.join(
        home,
        "store/backend/backend-111111111111/node-services/voice-runtime",
      ),
    );
    expect(nsCmd.env.NODE_OPTIONS).toContain(`--import=${nsCmd.args[1]}`);

    // Windows drive-letter hook paths MUST be converted to valid file:/// URLs
    // in both `--import` argv and `NODE_OPTIONS` so Node 26 ESM loader never
    // fails with ERR_UNSUPPORTED_ESM_URL_SCHEME ("Received protocol 'c:'").
    const winNsCmd = planBundleNativeCommand(
      "node-services",
      home,
      descriptor,
      {
        platform: "win32",
        esmResolveHookPath:
          "C:\\Users\\linger qa\\.linger\\store\\backend\\backend-111111111111\\node-services\\dist\\v2-esm-resolve.mjs",
      },
    );
    expect(winNsCmd.args[0]).toBe("--import");
    expect(winNsCmd.args[1]).toBe(
      "file:///C:/Users/linger%20qa/.linger/store/backend/backend-111111111111/node-services/dist/v2-esm-resolve.mjs",
    );
    expect(winNsCmd.env.NODE_OPTIONS).toBe(
      "--import=file:///C:/Users/linger%20qa/.linger/store/backend/backend-111111111111/node-services/dist/v2-esm-resolve.mjs",
    );
  });

  it("switchNativeRelease restarts web onto the new bundle LINGER_WEB_ROOT while keeping postgres untouched", async () => {
    const home = await mkdtemp(path.join(tmpdir(), "linger-switch-web-"));
    tempDirs.push(home);
    const root = instanceRoot({ name: "desktop", home });
    const repo = path.join(home, "repo");
    const offlineWebDir = path.join(
      repo,
      ".simplexai-runtime",
      "offline",
      "web",
    );
    await mkdir(root, { recursive: true });
    await mkdir(offlineWebDir, { recursive: true });

    const observedFile = path.join(home, "web-observed.json");
    // Simulate esbuild-bundled offline static-host.mjs that stays alive and logs LINGER_WEB_ROOT, HOST, API keys, and PATH.
    const voiceBin = path.join(
      home,
      "tools",
      "native",
      "components",
      "voice-sha",
      "bin",
    );
    await mkdir(voiceBin, { recursive: true });
    const exe = process.platform === "win32" ? ".exe" : "";
    await writeFile(path.join(voiceBin, `ffmpeg${exe}`), "", "utf8");
    await writeFile(path.join(voiceBin, `ffprobe${exe}`), "", "utf8");
    await writeFile(
      path.join(root, "livekit.env"),
      "LIVEKIT_HTTP_PORT=7880\nLIVEKIT_RTC_PORT=7881\nLIVEKIT_API_KEY=lkkey12345678\nLIVEKIT_API_SECRET=lksec12345678901234567890123456789012\n",
      { mode: 0o600 },
    );
    await writeFile(
      path.join(root, "user.env"),
      "COMPOSIO_API_KEY=comp-019\nXAI_API_KEY=xai-019\nSONIOX_API_KEY=soniox-019\n",
      { mode: 0o600 },
    );
    await writeFile(
      path.join(offlineWebDir, "static-host.mjs"),
      `import { writeFileSync } from "node:fs";
writeFileSync(${JSON.stringify(observedFile)}, JSON.stringify({
  webRoot: process.env.LINGER_WEB_ROOT,
  artifactId: process.env.LINGER_WEB_ARTIFACT_ID,
  host: process.env.HOST,
  composio: process.env.COMPOSIO_API_KEY,
  xai: process.env.XAI_API_KEY,
  soniox: process.env.SONIOX_API_KEY,
  previewOrigin: process.env.TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN,
  path: process.env.PATH,
  pid: process.pid,
}));
setInterval(() => {}, 60_000);
`,
      "utf8",
    );

    // Stage V2 web bundle whose static-host.mjs imports unbundled "sirv" (no local node_modules).
    const webDir = path.join(home, "store", "web", "web-222222222222");
    const webDistDir = path.join(webDir, "dist");
    await mkdir(webDistDir, { recursive: true });
    await writeFile(
      path.join(webDistDir, "index.html"),
      "<html>v2</html>",
      "utf8",
    );
    await writeFile(
      path.join(webDir, "static-host.mjs"),
      'import sirv from "sirv";\nconsole.log(sirv);\n',
      "utf8",
    );

    const descriptor: LocalReleaseDescriptor = {
      schema: 1,
      appVersion: "0.1.10-v2test.1",
      channel: "stable",
      installedAt: "2026-11-25T10:00:00Z",
      source: "incremental-update",
      compat: {
        minShellVersion: "0.1.10",
        minNativeDepsHash: `sha256:${"a".repeat(64)}`,
        runnerGatewayProtocol: 1,
        dbSchemaEpoch: 892,
        rollbackSafe: true,
      },
      infra: {
        node: "infra/node/v26",
        postgres: "infra/postgres/pg17",
        voiceTools: "infra/voice-tools/lk1",
        nodeDeps: "infra/node-deps/nd-aaaaaaaaaaaaaaaa",
      },
      modules: {
        web: {
          artifactId: "web-222222222222",
          originAppVersion: "0.1.10-v2test.1",
          sha256: "2".repeat(64),
          path: "store/web/web-222222222222",
        },
        backend: {
          artifactId: "backend-111111111111",
          originAppVersion: "0.1.10-v2test.0",
          sha256: "1".repeat(64),
          path: "store/backend/backend-111111111111",
        },
      },
    };
    await writeJsonAtomic(
      path.join(home, "releases", "0.1.10-v2test.1", "release.json"),
      descriptor,
    );

    const instance: Instance = {
      schemaVersion: 1,
      name: "desktop",
      mode: "source-native",
      root,
      project: composeProject(root, "desktop"),
      origin: "http://localhost:3100",
      port: 3100,
      releaseDir: repo,
      computerConfig: path.join(root, "computer.json"),
      computerExecutable: "/bin/true",
      source: {
        repo,
        ports: {
          web: 3100,
          teamhub: 3101,
          nodeServices: 3102,
          document: 3103,
          postgres: 3104,
        },
      },
    };

    try {
      // Start a live dummy postgres process to prove switchNativeRelease never restarts it.
      await startNativeProcess({
        root,
        name: "postgres",
        executable: process.execPath,
        args: ["-e", "setInterval(() => {}, 60000)"],
        cwd: home,
        env: process.env,
        settings: "pg-v1",
      });
      const pgBefore = await inspectNativeProcess(root, "postgres");
      expect(pgBefore.running).toBe(true);
      expect(pgBefore.pid).toBeDefined();

      const result = await switchNativeRelease(instance, {
        home,
        appVersion: "0.1.10-v2test.1",
        services: ["web"],
      });

      expect(result.restarted).toEqual(["web"]);
      expect(result.webArtifactId).toBe("web-222222222222");

      // Postgres PID stayed 100% untouched!
      const pgAfter = await inspectNativeProcess(root, "postgres");
      expect(pgAfter.running).toBe(true);
      expect(pgAfter.pid).toBe(pgBefore.pid);

      // Web started cleanly with LINGER_WEB_ROOT, artifactId, loopback HOST, preserved 0.1.9 user.env keys, and cached voiceTools PATH!
      await vi.waitFor(
        async () => {
          const observed = JSON.parse(await readFile(observedFile, "utf8")) as {
            webRoot: string;
            artifactId: string;
            host: string;
            composio: string;
            xai: string;
            soniox: string;
            previewOrigin: string;
            path: string;
          };
          expect(observed.webRoot).toBe(webDistDir);
          expect(observed.artifactId).toBe("web-222222222222");
          expect(observed.host).toBe("127.0.0.1,::1");
          expect(observed.composio).toBe("comp-019");
          expect(observed.xai).toBe("xai-019");
          expect(observed.soniox).toBe("soniox-019");
          expect(observed.previewOrigin).toBe("http://localhost:3100");
          expect(observed.path.split(path.delimiter)[0]).toBe(voiceBin);
        },
        { timeout: 3_000 },
      );
    } finally {
      await stopNativeProcess(root, "web").catch(() => undefined);
      await stopNativeProcess(root, "postgres").catch(() => undefined);
    }
  }, 15_000);

  it("restoreBaselineNativeRelease restarts selected services from .simplexai-runtime baseline while keeping postgres untouched", async () => {
    const home = await mkdtemp(path.join(tmpdir(), "linger-restore-baseline-"));
    tempDirs.push(home);
    const root = instanceRoot({ name: "desktop", home });
    const repo = path.join(home, "repo");
    const offlineWebDir = path.join(
      repo,
      ".simplexai-runtime",
      "offline",
      "web",
    );
    const offlineNsDist = path.join(
      repo,
      ".simplexai-runtime",
      "offline",
      "node-services",
      "dist",
    );
    await mkdir(root, { recursive: true });
    await mkdir(offlineWebDir, { recursive: true });
    await mkdir(offlineNsDist, { recursive: true });

    const observedWeb = path.join(home, "baseline-web.json");
    const observedNs = path.join(home, "baseline-ns.json");
    await writeFile(
      path.join(offlineWebDir, "static-host.mjs"),
      `import { writeFileSync } from "node:fs";
writeFileSync(${JSON.stringify(observedWeb)}, JSON.stringify({
  mode: "baseline-web",
  webRoot: process.env.LINGER_WEB_ROOT ?? null,
  artifactId: process.env.LINGER_WEB_ARTIFACT_ID ?? null,
}));
setInterval(() => {}, 60_000);
`,
      "utf8",
    );
    await writeFile(
      path.join(offlineNsDist, "supervisor.js"),
      `import { writeFileSync } from "node:fs";
writeFileSync(${JSON.stringify(observedNs)}, JSON.stringify({
  mode: "baseline-ns",
  depsDir: process.env.LINGER_NODE_DEPS_DIR ?? null,
  fallbackDir: process.env.LINGER_FALLBACK_NODE_DEPS_DIR ?? null,
}));
setInterval(() => {}, 60_000);
`,
      "utf8",
    );

    const instance: Instance = {
      schemaVersion: 1,
      name: "desktop",
      mode: "source-native",
      root,
      project: composeProject(root, "desktop"),
      origin: "http://localhost:3200",
      port: 3200,
      releaseDir: repo,
      computerConfig: path.join(root, "computer.json"),
      computerExecutable: "/bin/true",
      source: {
        repo,
        ports: {
          web: 3200,
          teamhub: 3201,
          nodeServices: 3202,
          document: 3203,
          postgres: 3204,
        },
      },
    };

    try {
      await startNativeProcess({
        root,
        name: "postgres",
        executable: process.execPath,
        args: ["-e", "setInterval(() => {}, 60000)"],
        cwd: home,
        env: process.env,
        settings: "pg-baseline",
      });
      const pgBefore = await inspectNativeProcess(root, "postgres");
      expect(pgBefore.running).toBe(true);

      const restored = await restoreBaselineNativeRelease(instance, {
        home,
        services: ["node-services", "web"],
      });
      expect(restored).toEqual({
        appVersion: "baseline",
        restarted: ["node-services", "web"],
      });

      const pgAfter = await inspectNativeProcess(root, "postgres");
      expect(pgAfter.running).toBe(true);
      expect(pgAfter.pid).toBe(pgBefore.pid);

      await vi.waitFor(
        async () => {
          const web = JSON.parse(await readFile(observedWeb, "utf8")) as {
            mode: string;
            webRoot: string | null;
            artifactId: string | null;
          };
          const ns = JSON.parse(await readFile(observedNs, "utf8")) as {
            mode: string;
            depsDir: string | null;
            fallbackDir: string | null;
          };
          expect(web).toEqual({
            mode: "baseline-web",
            webRoot: null,
            artifactId: null,
          });
          expect(ns).toEqual({
            mode: "baseline-ns",
            depsDir: null,
            fallbackDir: null,
          });
        },
        { timeout: 3_000 },
      );
    } finally {
      await stopNativeProcess(root, "web").catch(() => undefined);
      await stopNativeProcess(root, "node-services").catch(() => undefined);
      await stopNativeProcess(root, "postgres").catch(() => undefined);
    }
  }, 15_000);

  it("switchNativeRelease falls back TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN to Web origin when rolling back to an older TeamHub binary with new-format native.env", async () => {
    if (process.platform === "win32") return;
    const home = await mkdtemp(path.join(tmpdir(), "linger-switch-rollback-"));
    tempDirs.push(home);
    const root = instanceRoot({ name: "desktop", home });
    const repo = path.join(home, "repo");
    const oldBackendDir = path.join(home, "store", "backend", "backend-old");
    const newBackendDir = path.join(home, "store", "backend", "backend-new");
    const webDir = path.join(home, "store", "web", "web-1");
    await mkdir(path.join(oldBackendDir, "teamhub"), { recursive: true });
    await mkdir(path.join(newBackendDir, "teamhub"), { recursive: true });
    await mkdir(webDir, { recursive: true });
    await mkdir(root, { recursive: true });

    const observedFile = path.join(home, "observed-teamhub.json");
    const nodePath = process.execPath;
    const makeFakeTeamhub = (withDedicatedSupport: boolean) => `#!/bin/sh
# ${withDedicatedSupport ? "TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS" : "legacy-teamhub"}
exec "${nodePath}" -e '
const fs = require("node:fs");
const addrKey = "TEAMHUB_DOCUMENT_" + "PREVIEW_HTTP_ADDRESS";
const originKey = "TEAMHUB_DOCUMENT_" + "PREVIEW_PUBLIC_ORIGIN";
fs.writeFileSync(${JSON.stringify(observedFile)}, JSON.stringify({
  addr: process.env[addrKey] ?? null,
  origin: process.env[originKey] ?? null,
}));
setInterval(() => {}, 60000);
'
`;
    const oldBin = path.join(oldBackendDir, "teamhub", "teamhub");
    const newBin = path.join(newBackendDir, "teamhub", "teamhub");
    await writeFile(oldBin, makeFakeTeamhub(false), { mode: 0o755 });
    await writeFile(newBin, makeFakeTeamhub(true), { mode: 0o755 });

    const initialPreviewPort = await freePort(
      new Set([3100, 3101, 3102, 3103, 3104]),
    );
    await writeFile(
      path.join(root, "native.env"),
      [
        "WEB_PUBLIC_ORIGIN=http://localhost:3100",
        `TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS=127.0.0.1:${initialPreviewPort}`,
        `TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN=http://127.0.0.1:${initialPreviewPort}`,
      ].join("\n") + "\n",
      { mode: 0o600 },
    );

    const makeDescriptor = (
      appVersion: string,
      artifactId: string,
      relPath: string,
    ): LocalReleaseDescriptor => ({
      schema: 1,
      appVersion,
      channel: "stable",
      installedAt: "2026-12-23T10:00:00Z",
      source: "incremental-update",
      compat: {
        minShellVersion: "0.2.8",
        minNativeDepsHash: `sha256:${"a".repeat(64)}`,
        runnerGatewayProtocol: 1,
        dbSchemaEpoch: 933,
        rollbackSafe: true,
      },
      infra: {
        node: "infra/node/v26",
        postgres: "infra/postgres/pg17",
        voiceTools: "infra/voice-tools/lk1",
        nodeDeps: "infra/node-deps/nd-aaaaaaaaaaaaaaaa",
      },
      modules: {
        web: {
          artifactId: "web-1",
          originAppVersion: appVersion,
          sha256: "2".repeat(64),
          path: "store/web/web-1",
        },
        backend: {
          artifactId,
          originAppVersion: appVersion,
          sha256: "1".repeat(64),
          path: relPath,
        },
      },
    });
    await writeJsonAtomic(
      path.join(home, "releases", "0.2.7", "release.json"),
      makeDescriptor("0.2.7", "backend-old", "store/backend/backend-old"),
    );
    await writeJsonAtomic(
      path.join(home, "releases", "0.2.8", "release.json"),
      makeDescriptor("0.2.8", "backend-new", "store/backend/backend-new"),
    );

    const instance: Instance = {
      schemaVersion: 1,
      name: "desktop",
      mode: "source-native",
      root,
      project: composeProject(root, "desktop"),
      origin: "http://localhost:3100",
      port: 3100,
      releaseDir: repo,
      computerConfig: path.join(root, "computer.json"),
      computerExecutable: "/bin/true",
      source: {
        repo,
        ports: {
          web: 3100,
          teamhub: 3101,
          nodeServices: 3102,
          document: 3103,
          postgres: 3104,
        },
      },
    };

    try {
      // Newer backend receives both dedicated preview listener address and isolated origin.
      await switchNativeRelease(instance, {
        home,
        appVersion: "0.2.8",
        services: ["teamhub"],
      });
      await vi.waitFor(
        async () => {
          expect(JSON.parse(await readFile(observedFile, "utf8"))).toEqual({
            addr: `127.0.0.1:${initialPreviewPort}`,
            origin: `http://127.0.0.1:${initialPreviewPort}`,
          });
        },
        { timeout: 3_000 },
      );

      // Rollback to older backend omits TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS
      // and restores TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN to the Web origin.
      await rm(observedFile, { force: true });
      await switchNativeRelease(instance, {
        home,
        appVersion: "0.2.7",
        services: ["teamhub"],
      });
      await vi.waitFor(
        async () => {
          expect(JSON.parse(await readFile(observedFile, "utf8"))).toEqual({
            addr: null,
            origin: "http://localhost:3100",
          });
        },
        { timeout: 3_000 },
      );

      // While rolled back to legacy 0.2.7, occupy the dynamically allocated
      // preview port. Switching back to supporting 0.2.8 must detect the
      // conflict, relocate to a free port, and persist both `document-preview.env`
      // and `native.env`.
      const blocker = net.createServer((socket) => socket.end());
      const blockedPort = initialPreviewPort;
      await new Promise<void>((resolve, reject) => {
        blocker.once("error", reject);
        blocker.listen({ port: blockedPort, host: "127.0.0.1" }, resolve);
      });
      try {
        await rm(observedFile, { force: true });
        await switchNativeRelease(instance, {
          home,
          appVersion: "0.2.8",
          services: ["teamhub"],
        });
        await vi.waitFor(
          async () => {
            const observed = JSON.parse(
              await readFile(observedFile, "utf8"),
            ) as { addr: string | null; origin: string | null };
            expect(observed.addr).toMatch(/^127\.0\.0\.1:\d+$/);
            expect(observed.addr).not.toBe(`127.0.0.1:${blockedPort}`);
            expect(observed.origin).toBe(`http://${observed.addr}`);
          },
          { timeout: 3_000 },
        );
        const relocated = await readDocumentPreviewSettings(root);
        expect(relocated?.httpPort).toBeTypeOf("number");
        expect(relocated!.httpPort).not.toBe(blockedPort);
        const updatedNativeEnv = parseEnv(
          await readFile(path.join(root, "native.env"), "utf8"),
        );
        expect(updatedNativeEnv.TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS).toBe(
          `127.0.0.1:${relocated!.httpPort}`,
        );
        expect(updatedNativeEnv.TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN).toBe(
          `http://127.0.0.1:${relocated!.httpPort}`,
        );
      } finally {
        await new Promise<void>((resolve) => blocker.close(() => resolve()));
      }

      // Cold startup/resume after rollback (when state/current.json points to
      // the older 0.2.7 bundle) preserves the fallback against new native.env.
      await writeJsonAtomic(path.join(home, "state", "current.json"), {
        appVersion: "0.2.7",
        releaseFile: "releases/0.2.7/release.json",
        updatedAt: "2026-12-23T10:05:00Z",
      });
      const rolledBackRelease = await resolveBundleReleaseDescriptor(home);
      const parsedNativeEnv = {
        WEB_PUBLIC_ORIGIN: "http://localhost:3100",
        TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS: "127.0.0.1:41234",
        TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN: "http://127.0.0.1:41234",
      };
      const coldStart = await resolveColdStartTeamHubEnv({
        home,
        activeBundleRelease: rolledBackRelease,
        repo,
        origin: instance.origin,
        baseEnv: { ...parsedNativeEnv },
        parsedNativeEnv,
      });
      expect(coldStart.supportsDedicatedPreview).toBe(false);
      expect(coldStart.previewOrigin).toBe("http://localhost:3100");
      expect(
        coldStart.env.TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS,
      ).toBeUndefined();
      expect(coldStart.env.TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN).toBe(
        "http://localhost:3100",
      );

      // Source-based baseline fallback sets LOCAL_ENV_FILE explicitly (exercising
      // the real `scripts/with-local-env.mjs` loader without a checkout `.env`)
      // and inspects `config.go` instead of assuming dedicated listener support.
      const realWithLocalEnv = path.resolve(
        import.meta.dirname,
        "../../../scripts/with-local-env.mjs",
      );
      await mkdir(path.join(repo, "scripts"), { recursive: true });
      await writeFile(
        path.join(repo, ".env.example"),
        "WEB_PUBLIC_ORIGIN=\nTEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS=\nTEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN=\n",
        "utf8",
      );
      await writeFile(
        path.join(repo, "scripts", "env-inventory.json"),
        JSON.stringify({ indirect: {}, unlisted: {} }),
        "utf8",
      );
      await mkdir(path.join(repo, "apps", "teamhub", "internal", "config"), {
        recursive: true,
      });
      await writeFile(
        path.join(repo, "apps", "teamhub", "internal", "config", "config.go"),
        'package config\nconst origin = "TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN"\n',
        "utf8",
      );
      await writeFile(
        path.join(repo, "scripts", "source-native.mjs"),
        `import { writeFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
const { localEnvironment } = await import(pathToFileURL(${JSON.stringify(realWithLocalEnv)}).href);
const loaded = localEnvironment(${JSON.stringify(repo)});
writeFileSync(${JSON.stringify(observedFile)}, JSON.stringify({
  localEnvFile: loaded.LOCAL_ENV_FILE,
  addr: loaded["TEAMHUB_DOCUMENT_" + "PREVIEW_HTTP_ADDRESS"] || null,
  origin: loaded.TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN ?? null,
}));
setInterval(() => {}, 60_000);
`,
        "utf8",
      );
      await rm(observedFile, { force: true });
      await restoreBaselineNativeRelease(instance, {
        home,
        services: ["teamhub"],
      });
      await vi.waitFor(
        async () => {
          expect(JSON.parse(await readFile(observedFile, "utf8"))).toEqual({
            localEnvFile: path.join(root, "native.env"),
            addr: null,
            origin: "http://localhost:3100",
          });
        },
        { timeout: 3_000 },
      );

      // Source cold startup against a legacy checkout blanks
      // TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS so `scripts/with-local-env.mjs`
      // does not re-inject the saved address from `native.env`.
      const sourceColdStart = await resolveColdStartTeamHubEnv({
        home,
        repo,
        origin: instance.origin,
        baseEnv: {
          ...parsedNativeEnv,
          LOCAL_ENV_FILE: path.join(root, "native.env"),
        },
        parsedNativeEnv,
      });
      expect(sourceColdStart.supportsDedicatedPreview).toBe(false);
      expect(sourceColdStart.env.TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS).toBe(
        "",
      );
      expect(sourceColdStart.env.TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN).toBe(
        "http://localhost:3100",
      );
      const { localEnvironment } = (await import(
        path.resolve(import.meta.dirname, "../../../scripts/with-local-env.mjs")
      )) as {
        localEnvironment: (dir: string) => Record<string, string | undefined>;
      };
      const prevEnv = { ...process.env };
      try {
        process.env.LOCAL_ENV_FILE = path.join(root, "native.env");
        process.env.TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS =
          sourceColdStart.env.TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS;
        process.env.TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN =
          sourceColdStart.env.TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN;
        const merged = localEnvironment(repo);
        expect(merged.TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS).toBe("");
        expect(merged.TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN).toBe(
          "http://localhost:3100",
        );
      } finally {
        for (const key of [
          "LOCAL_ENV_FILE",
          "TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS",
          "TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN",
        ]) {
          if (prevEnv[key] === undefined) delete process.env[key];
          else process.env[key] = prevEnv[key];
        }
      }
    } finally {
      await stopNativeProcess(root, "teamhub").catch(() => undefined);
    }
  }, 15_000);
});
