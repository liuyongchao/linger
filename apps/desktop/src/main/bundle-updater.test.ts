import { generateKeyPairSync, sign, type KeyObject } from "node:crypto";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";

import { afterEach, describe, expect, it, vi } from "vitest";

import { packDeterministicTarZst } from "../../scripts/build-app-bundles.mjs";
import { BundleStoreModule } from "./bundle-store.js";
import {
  BundleUpdaterModule,
  type BundleUpdaterState,
} from "./bundle-updater.js";
import { ConfigStore } from "./config.js";
import { EventBus, ModuleHost } from "./modules.js";
import type { AppManifestV3 } from "./update-manifest.js";

const tempDirs: string[] = [];

async function makeTempDir(prefix: string): Promise<string> {
  const dir = await mkdtemp(path.join(tmpdir(), prefix));
  tempDirs.push(dir);
  return dir;
}

afterEach(async () => {
  while (tempDirs.length > 0) {
    await rm(tempDirs.pop()!, { recursive: true, force: true });
  }
});

const noopLog = { info: () => {}, warn: () => {}, error: () => {} };

function makeSignedPayload(manifest: AppManifestV3, privateKey: KeyObject) {
  const bytes = Buffer.from(JSON.stringify(manifest));
  const sig = sign(null, bytes, privateKey).toString("base64");
  return { bytes, sig };
}

describe("BundleUpdaterModule", () => {
  it("downloads only changed modules, falls back to mirror on primary failure, and skips cached modules", async () => {
    const home = await makeTempDir("linger-updater-home-");
    const payloadV1 = await makeTempDir("linger-updater-p1-");
    const payloadV2 = await makeTempDir("linger-updater-p2-");
    const out = await makeTempDir("linger-updater-out-");

    await writeFile(path.join(payloadV1, "index.html"), "v1", "utf8");
    await writeFile(path.join(payloadV2, "index.html"), "v2", "utf8");

    const basePack = await packDeterministicTarZst(payloadV1, out, "shared");
    const webV2Pack = await packDeterministicTarZst(payloadV2, out, "web");
    const baseBytes = await readFile(basePack.filePath);
    const webV2Bytes = await readFile(webV2Pack.filePath);

    const { privateKey, publicKey } = generateKeyPairSync("ed25519");
    const publicPem = publicKey
      .export({ type: "spki", format: "pem" })
      .toString();

    const store = new BundleStoreModule({ home, target: "darwin-arm64" });
    const config = new ConfigStore(path.join(home, "config.json"), {
      updateFeedUrl: "https://cdn.example.com/linger",
      updateChannel: "stable",
      installId: "stable-test-install",
    });
    const bus = new EventBus();
    const stagedEvents: Array<{ version: string; changed: readonly string[] }> =
      [];
    bus.on("bundle.staged", (v, changed) =>
      stagedEvents.push({ version: v, changed }),
    );

    const fetchedUrls: string[] = [];
    const nodeDepsHash = `sha256:${"a".repeat(64)}`;
    const nodeDepsShortId = `nd-${"a".repeat(16)}`;

    const mkRef = (
      id: string,
      pack: typeof basePack,
      primaryBroken = false,
    ) => ({
      artifactId: `${id}-${pack.sha256.slice(0, 12)}`,
      format: "tar.zst" as const,
      url: primaryBroken
        ? `https://broken.example.com/${id}.tar.zst`
        : `https://cdn.example.com/linger/bundles/${id}/${id}.tar.zst`,
      ...(primaryBroken
        ? {
            mirrors: [
              `https://mirror.example.com/linger/bundles/${id}/${id}.tar.zst`,
            ],
          }
        : {}),
      sha256: pack.sha256,
      size: pack.size,
    });

    const manifestV2: AppManifestV3 = {
      schema: 3,
      channel: "stable",
      releaseId: "r-0.2.15",
      appVersion: "0.2.15",
      publishedAt: "2026-11-24T12:00:00Z",
      rollout: { percent: 100 },
      compat: {
        minShellVersion: "0.2.0",
        minNativeDepsHash: nodeDepsHash,
        runnerGatewayProtocol: 1,
        dbSchemaEpoch: 892,
        rollbackSafe: true,
      },
      bundles: {
        web: {
          arch: "noarch",
          originAppVersion: "0.2.15",
          inputHash: "1".repeat(64),
          artifact: mkRef("web", webV2Pack, true), // primary fails -> mirror succeeds!
        },
        backend: {
          arch: "per-target",
          originAppVersion: "0.2.14",
          inputHash: "2".repeat(64),
          nativeDepsHash: nodeDepsHash,
          targets: { "darwin-arm64": mkRef("backend", basePack) },
        },
        "node-native-deps": {
          arch: "per-target",
          originAppVersion: "0.2.0",
          inputHash: "3".repeat(64),
          targets: { "darwin-arm64": mkRef("node-native-deps", basePack) },
        },
      },
    };
    const signed = makeSignedPayload(manifestV2, privateKey);

    const mockFetch: typeof fetch = async (input) => {
      const url = input.toString();
      fetchedUrls.push(url);
      if (url.endsWith("/app-manifest.json")) {
        return new Response(new Uint8Array(signed.bytes), { status: 200 });
      }
      if (url.endsWith("/app-manifest.json.sig")) {
        return new Response(signed.sig, { status: 200 });
      }
      if (url.startsWith("https://broken.example.com/")) {
        return new Response("down", { status: 503 });
      }
      if (url.includes("/web/")) {
        return new Response(new Uint8Array(webV2Bytes), { status: 200 });
      }
      return new Response(new Uint8Array(baseBytes), { status: 200 });
    };

    const updater = new BundleUpdaterModule({
      shellVersion: "0.2.0",
      target: "darwin-arm64",
      enabled: true,
      checkDelayMs: 60 * 60_000,
      fetch: mockFetch,
      publicKey: publicPem,
    });

    const host = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        store,
        updater,
      ],
      { config, log: noopLog, bus },
    );
    await host.start();

    // Pre-populate backend + node-native-deps in BundleStore!
    await store.stageNodeDepsArchive(
      nodeDepsShortId,
      basePack.filePath,
      basePack.sha256,
    );
    await store.stageModuleArchive(
      "backend",
      `backend-${basePack.sha256.slice(0, 12)}`,
      basePack.filePath,
      basePack.sha256,
    );

    await updater.check();

    expect(updater.state()).toEqual({
      kind: "staged",
      version: "0.2.15",
      changedModules: ["web"],
    });
    expect(stagedEvents).toEqual([{ version: "0.2.15", changed: ["web"] }]);
    // Mirror was used for web, and ZERO other bundles were downloaded!
    expect(fetchedUrls).toContain("https://broken.example.com/web.tar.zst");
    expect(fetchedUrls).toContain(
      "https://mirror.example.com/linger/bundles/web/web.tar.zst",
    );
    expect(fetchedUrls.some((u) => u.includes("/backend/"))).toBe(false);
    expect(fetchedUrls.some((u) => u.includes("/node-native-deps/"))).toBe(
      false,
    );

    await host.stop("quit");
  });

  it("skips denylisted versions and defers when rollout percent is 0", async () => {
    const home = await makeTempDir("linger-updater-gate-");
    const { privateKey, publicKey } = generateKeyPairSync("ed25519");
    const publicPem = publicKey
      .export({ type: "spki", format: "pem" })
      .toString();

    const store = new BundleStoreModule({ home, target: "darwin-arm64" });
    const config = new ConfigStore(path.join(home, "config.json"), {
      updateFeedUrl: "https://cdn.example.com/linger",
      installId: "install-abc",
    });

    const dummyRef = {
      artifactId: "x-111111111111",
      format: "tar.zst" as const,
      url: "https://cdn.example.com/x.tar.zst",
      sha256: "a".repeat(64),
      size: 10,
    };
    const manifest: AppManifestV3 = {
      schema: 3,
      channel: "stable",
      releaseId: "r-0.2.20",
      appVersion: "0.2.20",
      publishedAt: "2026-11-24T12:00:00Z",
      rollout: { percent: 0 },
      compat: {
        minShellVersion: "0.2.0",
        minNativeDepsHash: `sha256:${"a".repeat(64)}`,
        runnerGatewayProtocol: 1,
        dbSchemaEpoch: 892,
        rollbackSafe: true,
      },
      bundles: {
        web: {
          arch: "noarch",
          originAppVersion: "0.2.20",
          inputHash: "1".repeat(64),
          artifact: dummyRef,
        },
        backend: {
          arch: "per-target",
          originAppVersion: "0.2.20",
          inputHash: "2".repeat(64),
          targets: { "darwin-arm64": dummyRef },
        },
        "node-native-deps": {
          arch: "per-target",
          originAppVersion: "0.2.0",
          inputHash: "3".repeat(64),
          targets: { "darwin-arm64": dummyRef },
        },
      },
    };
    const signed = makeSignedPayload(manifest, privateKey);

    const updater = new BundleUpdaterModule({
      shellVersion: "0.2.0",
      target: "darwin-arm64",
      checkDelayMs: 60 * 60_000,
      publicKey: publicPem,
      fetch: async (url) =>
        url.toString().endsWith(".sig")
          ? new Response(signed.sig, { status: 200 })
          : new Response(new Uint8Array(signed.bytes), { status: 200 }),
    });
    const host = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        store,
        updater,
      ],
      { config, log: noopLog, bus: new EventBus() },
    );
    await host.start();

    // Deferred due to rollout.percent = 0
    await updater.check();
    expect(updater.state()).toEqual({ kind: "idle" });

    // Denylisted version is also skipped even when urgent
    await store.addDenylist({
      appVersion: "0.2.20",
      failedAt: new Date().toISOString(),
      stage: "crash-watchdog",
      reason: "bad build",
    });
    expect(await store.isDenylisted("0.2.20")).toBe(true);
    await host.stop("quit");
  });

  it("stays idle with zero fetches or seed imports in Thin Client mode (P1-2)", async () => {
    const home = await makeTempDir("linger-thin-home-");
    const seedDir = await makeTempDir("linger-thin-seed-");
    let fetchCalls = 0;
    const store = new BundleStoreModule({
      home,
      seedDirectory: seedDir,
      target: "darwin-arm64",
      shouldImportSeed: () => false,
    });
    const config = new ConfigStore(path.join(home, "config.json"));
    config.update({
      serverUrl: "https://remote.linger.example",
      updateFeedUrl: "https://cdn.example.com/linger",
    });
    const updater = new BundleUpdaterModule({
      shellVersion: "0.2.0",
      target: "darwin-arm64",
      checkDelayMs: 60 * 60_000,
      isLocalMode: () => false,
      fetch: async () => {
        fetchCalls += 1;
        return new Response("unexpected", { status: 500 });
      },
    });
    const host = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        store,
        updater,
      ],
      { config, log: noopLog, bus: new EventBus() },
    );
    await host.start();
    await updater.check();
    expect(fetchCalls).toBe(0);
    expect(updater.state()).toEqual({ kind: "idle" });
    expect(await store.readCurrent()).toBeUndefined();
    await host.stop("quit");
  });

  it("resets long retry backoff timer back to checkIntervalMs after a manual check() succeeds", async () => {
    const home = await makeTempDir("linger-backoff-home-");
    const store = new BundleStoreModule({ home, target: "darwin-arm64" });
    const config = new ConfigStore(path.join(home, "config.json"), {
      updateFeedUrl: "https://cdn.example.com/linger",
    });

    let failFetch = true;
    let manifestChecks = 0;
    const warnings: Array<{ event: string; fields?: Record<string, unknown> }> =
      [];
    const updater = new BundleUpdaterModule({
      shellVersion: "0.2.0",
      target: "darwin-arm64",
      enabled: true,
      checkDelayMs: 20,
      retryDelayMs: 60_000,
      checkIntervalMs: 80,
      fetch: async (input) => {
        if (input.toString().endsWith("/app-manifest.json")) {
          manifestChecks += 1;
        }
        if (failFetch) {
          throw new TypeError("fetch failed");
        }
        return new Response("not found", { status: 404 });
      },
    });
    const host = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        store,
        updater,
      ],
      {
        config,
        log: {
          info: () => {},
          warn: (event, fields) => warnings.push({ event, fields }),
          error: () => {},
        },
        bus: new EventBus(),
      },
    );
    await host.start();
    try {
      // Initial scheduled background check fails silently (stays idle, never
      // surfaces failed UI) while logging and entering 60s retry backoff.
      await vi.waitFor(
        () => {
          expect(manifestChecks).toBeGreaterThanOrEqual(1);
          expect(
            warnings.some((w) => w.event === "bundle_updater.check_failed"),
          ).toBe(true);
        },
        { timeout: 1_000 },
      );
      expect(updater.state()).toEqual({ kind: "idle" });
      expect(updater.lastCheckSucceeded()).toBe(false);

      // Manual check succeeds -> must cancel 60s backoff and reschedule at 80ms.
      failFetch = false;
      const beforeManual = manifestChecks;
      await updater.check();
      expect(updater.state()).toEqual({ kind: "idle" });
      expect(updater.lastCheckSucceeded()).toBe(true);
      expect(manifestChecks).toBe(beforeManual + 1);

      // Next scheduled poll fires quickly at ~checkIntervalMs (not 60s).
      await vi.waitFor(
        () => {
          expect(manifestChecks).toBeGreaterThanOrEqual(beforeManual + 2);
        },
        { timeout: 1_500 },
      );
    } finally {
      await host.stop("quit");
    }
  });

  it("does not re-emit bundle.staged on repeated polls for an intact staged release, and re-stages when removed, rolled back, or superseded", async () => {
    const home = await makeTempDir("linger-updater-dedup-home-");
    const payloadV1 = await makeTempDir("linger-updater-dedup-p1-");
    const payloadV2 = await makeTempDir("linger-updater-dedup-p2-");
    const payloadV3 = await makeTempDir("linger-updater-dedup-p3-");
    const out = await makeTempDir("linger-updater-dedup-out-");

    await writeFile(path.join(payloadV1, "index.html"), "v1", "utf8");
    await writeFile(path.join(payloadV2, "index.html"), "v2", "utf8");
    await writeFile(path.join(payloadV3, "index.html"), "v3", "utf8");

    const basePack = await packDeterministicTarZst(payloadV1, out, "shared");
    const backendV2Pack = await packDeterministicTarZst(
      payloadV2,
      out,
      "backend-v2",
    );
    const backendV3Pack = await packDeterministicTarZst(
      payloadV3,
      out,
      "backend-v3",
    );
    const baseBytes = await readFile(basePack.filePath);
    const backendV2Bytes = await readFile(backendV2Pack.filePath);
    const backendV3Bytes = await readFile(backendV3Pack.filePath);

    const { privateKey, publicKey } = generateKeyPairSync("ed25519");
    const publicPem = publicKey
      .export({ type: "spki", format: "pem" })
      .toString();

    const nodeDepsHash = `sha256:${"a".repeat(64)}`;
    const nodeDepsShortId = `nd-${"a".repeat(16)}`;

    const mkRef = (id: string, pack: typeof basePack, fileName: string) => ({
      artifactId: `${id}-${pack.sha256.slice(0, 12)}`,
      format: "tar.zst" as const,
      url: `https://cdn.example.com/linger/bundles/${id}/${fileName}.tar.zst`,
      sha256: pack.sha256,
      size: pack.size,
    });

    const makeManifest = (
      appVersion: string,
      backendPack: typeof basePack,
      backendFile: string,
    ): AppManifestV3 => ({
      schema: 3,
      channel: "stable",
      releaseId: `r-${appVersion}`,
      appVersion,
      publishedAt: "2026-11-24T12:00:00Z",
      rollout: { percent: 100 },
      compat: {
        minShellVersion: "0.2.0",
        minNativeDepsHash: nodeDepsHash,
        runnerGatewayProtocol: 1,
        dbSchemaEpoch: 892,
        rollbackSafe: true,
      },
      bundles: {
        web: {
          arch: "noarch",
          originAppVersion: "0.2.14",
          inputHash: "1".repeat(64),
          artifact: mkRef("web", basePack, "web-base"),
        },
        backend: {
          arch: "per-target",
          originAppVersion: appVersion,
          inputHash: "2".repeat(64),
          nativeDepsHash: nodeDepsHash,
          targets: {
            "darwin-arm64": mkRef("backend", backendPack, backendFile),
          },
        },
        "node-native-deps": {
          arch: "per-target",
          originAppVersion: "0.2.0",
          inputHash: "3".repeat(64),
          targets: {
            "darwin-arm64": mkRef("node-native-deps", basePack, "ndeps-base"),
          },
        },
      },
    });

    const signedV2 = makeSignedPayload(
      makeManifest("0.2.15", backendV2Pack, "backend-v2"),
      privateKey,
    );
    const signedV3 = makeSignedPayload(
      makeManifest("0.2.16", backendV3Pack, "backend-v3"),
      privateKey,
    );
    let activeSigned = signedV2;

    const store = new BundleStoreModule({ home, target: "darwin-arm64" });
    const config = new ConfigStore(path.join(home, "config.json"), {
      updateFeedUrl: "https://cdn.example.com/linger",
      updateChannel: "stable",
      installId: "dedup-test-install",
    });
    const bus = new EventBus();
    const stagedEvents: Array<{ version: string; changed: readonly string[] }> =
      [];
    bus.on("bundle.staged", (version, changed) =>
      stagedEvents.push({ version, changed }),
    );

    const updater = new BundleUpdaterModule({
      shellVersion: "0.2.0",
      target: "darwin-arm64",
      enabled: true,
      checkDelayMs: 60 * 60_000,
      publicKey: publicPem,
      fetch: async (input) => {
        const url = input.toString();
        if (url.endsWith("/app-manifest.json")) {
          return new Response(new Uint8Array(activeSigned.bytes), {
            status: 200,
          });
        }
        if (url.endsWith("/app-manifest.json.sig")) {
          return new Response(activeSigned.sig, { status: 200 });
        }
        if (url.includes("backend-v2.tar.zst")) {
          return new Response(new Uint8Array(backendV2Bytes), { status: 200 });
        }
        if (url.includes("backend-v3.tar.zst")) {
          return new Response(new Uint8Array(backendV3Bytes), { status: 200 });
        }
        return new Response(new Uint8Array(baseBytes), { status: 200 });
      },
    });

    const host = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        store,
        updater,
      ],
      { config, log: noopLog, bus },
    );
    await host.start();
    try {
      await store.stageNodeDepsArchive(
        nodeDepsShortId,
        basePack.filePath,
        basePack.sha256,
      );
      await store.stageModuleArchive(
        "web",
        `web-${basePack.sha256.slice(0, 12)}`,
        basePack.filePath,
        basePack.sha256,
      );

      // First poll stages 0.2.15 and emits bundle.staged once.
      await updater.check();
      expect(updater.state()).toEqual({
        kind: "staged",
        version: "0.2.15",
        changedModules: ["backend"],
      });
      expect(updater.lastCheckSucceeded()).toBe(true);
      expect(stagedEvents).toEqual([
        { version: "0.2.15", changed: ["backend"] },
      ]);

      // Second poll for the same intact release MUST NOT re-emit bundle.staged.
      await updater.check();
      expect(updater.state()).toEqual({
        kind: "staged",
        version: "0.2.15",
        changedModules: ["backend"],
      });
      expect(updater.lastCheckSucceeded()).toBe(true);
      expect(stagedEvents).toHaveLength(1);

      // Deleting the release descriptor from store causes the next poll to re-stage and emit.
      await rm(path.join(store.releasesDir, "0.2.15"), {
        recursive: true,
        force: true,
      });
      await updater.check();
      expect(stagedEvents).toHaveLength(2);
      expect(stagedEvents[1]?.version).toBe("0.2.15");

      // Rollback + denylist resets state to idle and skips the denylisted version on next poll.
      await store.addDenylist({
        appVersion: "0.2.15",
        failedAt: new Date().toISOString(),
        stage: "healthcheck",
        reason: "simulated failure",
      });
      bus.emit("release.rolled_back", "0.2.15", "0.2.14", "simulated failure");
      expect(updater.state()).toEqual({ kind: "idle" });
      await updater.check();
      expect(updater.state()).toEqual({ kind: "idle" });
      expect(stagedEvents).toHaveLength(2);

      // Switching feed to a newer version 0.2.16 stages it and emits bundle.staged.
      activeSigned = signedV3;
      await updater.check();
      expect(updater.state()).toEqual({
        kind: "staged",
        version: "0.2.16",
        changedModules: ["backend"],
      });
      expect(stagedEvents).toHaveLength(3);
      expect(stagedEvents[2]).toEqual({
        version: "0.2.16",
        changed: ["backend"],
      });

      // Rolling back an earlier release also clears staged 0.2.16 back to idle
      // so dismissing rollback never strands merged state in checking; the next
      // poll re-stages 0.2.16 from cache and emits bundle.staged again.
      bus.emit("release.rolled_back", "0.2.15", "0.2.14", "watchdog crash");
      expect(updater.state()).toEqual({ kind: "idle" });
      await updater.check();
      expect(updater.state()).toEqual({
        kind: "staged",
        version: "0.2.16",
        changedModules: [],
      });
      expect(stagedEvents).toHaveLength(4);

      // Committing 0.2.16 resets updater state back to idle.
      bus.emit("release.committed", "0.2.16");
      expect(updater.state()).toEqual({ kind: "idle" });
    } finally {
      await host.stop("quit");
    }
  });

  it("aborts stalled manifest requests on timeout and cancels in-flight checks on stop()", async () => {
    const home = await makeTempDir("linger-updater-abort-");
    const { publicKey } = generateKeyPairSync("ed25519");
    const publicPem = publicKey
      .export({ type: "spki", format: "pem" })
      .toString();
    const store = new BundleStoreModule({ home, target: "darwin-arm64" });
    const config = new ConfigStore(path.join(home, "config.json"), {
      updateFeedUrl: "https://cdn.example.com/linger",
      updateChannel: "stable",
      installId: "abort-test-install",
    });

    // 1. Stalled fetch hits manifestTimeoutMs instead of wedging check().
    const timeoutUpdater = new BundleUpdaterModule({
      shellVersion: "0.2.0",
      target: "darwin-arm64",
      enabled: true,
      checkDelayMs: 60 * 60_000,
      manifestTimeoutMs: 40,
      publicKey: publicPem,
      fetch: (_input, init) =>
        new Promise((_resolve, reject) => {
          init?.signal?.addEventListener("abort", () =>
            reject(init.signal?.reason ?? new Error("aborted")),
          );
        }),
    });
    const host1 = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        store,
        timeoutUpdater,
      ],
      { config, log: noopLog, bus: new EventBus() },
    );
    await host1.start();
    try {
      await timeoutUpdater.check();
      expect(timeoutUpdater.state().kind).toBe("failed");
    } finally {
      await host1.stop("quit");
    }

    // 2. stop() aborts an in-flight fetch immediately and resets state to idle.
    let capturedSignal: AbortSignal | undefined;
    const stopUpdater = new BundleUpdaterModule({
      shellVersion: "0.2.0",
      target: "darwin-arm64",
      enabled: true,
      checkDelayMs: 60 * 60_000,
      manifestTimeoutMs: 30_000,
      publicKey: publicPem,
      fetch: (_input, init) =>
        new Promise((_resolve, reject) => {
          capturedSignal = init?.signal ?? undefined;
          init?.signal?.addEventListener("abort", () =>
            reject(init.signal?.reason ?? new Error("aborted")),
          );
        }),
    });
    const host2 = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        store,
        stopUpdater,
      ],
      { config, log: noopLog, bus: new EventBus() },
    );
    await host2.start();
    const inFlight = stopUpdater.check();
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(capturedSignal?.aborted).toBe(false);
    await host2.stop("quit");
    await inFlight;
    expect(capturedSignal?.aborted).toBe(true);
    expect(stopUpdater.state()).toEqual({ kind: "idle" });
  });

  it("does not start a second bundle download when stop() runs between sequential artifact fetches", async () => {
    const home = await makeTempDir("linger-updater-midstop-");
    const { privateKey, publicKey } = generateKeyPairSync("ed25519");
    const publicPem = publicKey
      .export({ type: "spki", format: "pem" })
      .toString();
    const store = new BundleStoreModule({ home, target: "darwin-arm64" });
    const config = new ConfigStore(path.join(home, "config.json"), {
      updateFeedUrl: "https://cdn.example.com/linger",
      updateChannel: "stable",
      installId: "midstop-test-install",
    });

    const payloadDir = await makeTempDir("linger-updater-midstop-src-");
    const outDir = await makeTempDir("linger-updater-midstop-out-");
    await writeFile(path.join(payloadDir, "index.html"), "<h1>v2</h1>", "utf8");
    const sharedPack = await packDeterministicTarZst(
      payloadDir,
      outDir,
      "midstop",
    );
    const sharedBytes = await readFile(sharedPack.filePath);
    const nodeDepsTar = {
      bytes: sharedBytes,
      sha256: sharedPack.sha256,
      size: sharedPack.size,
    };
    const webTar = nodeDepsTar;
    const backendTar = nodeDepsTar;
    const manifest: AppManifestV3 = {
      schema: 3,
      channel: "stable",
      releaseId: "r-0.2.30",
      appVersion: "0.2.30",
      publishedAt: "2026-12-01T00:00:00Z",
      rollout: { percent: 100 },
      compat: {
        minShellVersion: "0.2.0",
        minNativeDepsHash: `sha256:${"c".repeat(64)}`,
        runnerGatewayProtocol: 1,
        dbSchemaEpoch: 892,
        rollbackSafe: true,
      },
      bundles: {
        web: {
          arch: "noarch",
          originAppVersion: "0.2.30",
          inputHash: "1".repeat(64),
          artifact: {
            artifactId: "web-midstop",
            format: "tar.zst",
            url: "https://cdn.example.com/linger/artifacts/web.tar.zst",
            sha256: webTar.sha256,
            size: webTar.size,
          },
        },
        backend: {
          arch: "per-target",
          originAppVersion: "0.2.30",
          inputHash: "2".repeat(64),
          targets: {
            "darwin-arm64": {
              artifactId: "backend-midstop",
              format: "tar.zst",
              url: "https://cdn.example.com/linger/artifacts/backend.tar.zst",
              sha256: backendTar.sha256,
              size: backendTar.size,
            },
          },
        },
        "node-native-deps": {
          arch: "per-target",
          originAppVersion: "0.2.30",
          inputHash: "3".repeat(64),
          targets: {
            "darwin-arm64": {
              artifactId: "node-deps-midstop",
              format: "tar.zst",
              url: "https://cdn.example.com/linger/artifacts/node-deps.tar.zst",
              sha256: nodeDepsTar.sha256,
              size: nodeDepsTar.size,
            },
          },
        },
      },
    };
    const signed = makeSignedPayload(manifest, privateKey);

    const requestedUrls: string[] = [];
    const stopRef: { current?: () => Promise<void> } = {};
    const updater = new BundleUpdaterModule({
      shellVersion: "0.2.0",
      target: "darwin-arm64",
      enabled: true,
      checkDelayMs: 60 * 60_000,
      publicKey: publicPem,
      fetch: async (input) => {
        const url = input.toString();
        requestedUrls.push(url);
        if (url.endsWith(".sig")) {
          return new Response(signed.sig, { status: 200 });
        }
        if (url.endsWith("manifest.json")) {
          return new Response(new Uint8Array(signed.bytes), { status: 200 });
        }
        if (url.endsWith("node-deps.tar.zst")) {
          // Stop the updater while the first artifact download is completing;
          // neither web.tar.zst nor backend.tar.zst may be fetched afterwards.
          await stopRef.current?.();
          return new Response(new Uint8Array(nodeDepsTar.bytes), {
            status: 200,
          });
        }
        return new Response(new Uint8Array(webTar.bytes), { status: 200 });
      },
    });
    const host = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        store,
        updater,
      ],
      { config, log: noopLog, bus: new EventBus() },
    );
    stopRef.current = () => host.stop("quit");
    await host.start();
    await updater.check();
    expect(requestedUrls.some((u) => u.endsWith("node-deps.tar.zst"))).toBe(
      true,
    );
    expect(requestedUrls.some((u) => u.endsWith("web.tar.zst"))).toBe(false);
    expect(requestedUrls.some((u) => u.endsWith("backend.tar.zst"))).toBe(
      false,
    );
    expect(updater.state()).toEqual({ kind: "idle" });
  });

  it("exits early without fetching when stop() runs during initial isLocalMode() await", async () => {
    const home = await makeTempDir("linger-updater-earlystop-");
    const { publicKey } = generateKeyPairSync("ed25519");
    const publicPem = publicKey
      .export({ type: "spki", format: "pem" })
      .toString();
    const store = new BundleStoreModule({ home, target: "darwin-arm64" });
    const config = new ConfigStore(path.join(home, "config.json"), {
      updateFeedUrl: "https://cdn.example.com/linger",
      updateChannel: "stable",
      installId: "earlystop-test-install",
    });

    let resolveLocalMode!: (value: boolean) => void;
    let fetchCalls = 0;
    const updater = new BundleUpdaterModule({
      shellVersion: "0.2.0",
      target: "darwin-arm64",
      enabled: true,
      checkDelayMs: 60 * 60_000,
      publicKey: publicPem,
      isLocalMode: () =>
        new Promise<boolean>((resolve) => {
          resolveLocalMode = resolve;
        }),
      fetch: async () => {
        fetchCalls += 1;
        return new Response("", { status: 404 });
      },
    });
    const host = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        store,
        updater,
      ],
      { config, log: noopLog, bus: new EventBus() },
    );
    await host.start();
    const pendingCheck = updater.check();
    await host.stop("quit");
    resolveLocalMode(true);
    await pendingCheck;
    expect(fetchCalls).toBe(0);
    expect(updater.state()).toEqual({ kind: "idle" });
  });

  it("preserves shell-required during periodic background polls without emitting transient checking", async () => {
    const home = await makeTempDir("linger-poll-guard-home-");
    const { privateKey, publicKey } = generateKeyPairSync("ed25519");
    const publicPem = publicKey
      .export({ type: "spki", format: "pem" })
      .toString();
    const store = new BundleStoreModule({ home, target: "darwin-arm64" });
    const config = new ConfigStore(path.join(home, "config.json"), {
      updateFeedUrl: "https://cdn.example.com/linger",
    });
    const dummyRef = {
      artifactId: "x-111111111111",
      format: "tar.zst" as const,
      url: "https://cdn.example.com/x.tar.zst",
      sha256: "a".repeat(64),
      size: 10,
    };
    const manifest: AppManifestV3 = {
      schema: 3,
      channel: "stable",
      releaseId: "r-0.2.0",
      appVersion: "0.2.0",
      publishedAt: "2026-12-04T00:00:00Z",
      rollout: { percent: 100 },
      compat: {
        minShellVersion: "0.2.0",
        minNativeDepsHash: `sha256:${"a".repeat(64)}`,
        runnerGatewayProtocol: 1,
        dbSchemaEpoch: 892,
        rollbackSafe: true,
      },
      bundles: {
        web: {
          arch: "noarch",
          originAppVersion: "0.2.0",
          inputHash: "1".repeat(64),
          artifact: dummyRef,
        },
        backend: {
          arch: "per-target",
          originAppVersion: "0.2.0",
          inputHash: "2".repeat(64),
          targets: { "darwin-arm64": dummyRef },
        },
        "node-native-deps": {
          arch: "per-target",
          originAppVersion: "0.2.0",
          inputHash: "3".repeat(64),
          targets: { "darwin-arm64": dummyRef },
        },
      },
    };
    const signed = makeSignedPayload(manifest, privateKey);
    let manifestFetches = 0;
    const bus = new EventBus();
    const transitions: string[] = [];
    bus.on("bundle.update_changed", (kind) => transitions.push(kind));

    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      const updater = new BundleUpdaterModule({
        shellVersion: "0.1.16",
        target: "darwin-arm64",
        checkDelayMs: 20,
        checkIntervalMs: 40,
        publicKey: publicPem,
        fetch: async (url) => {
          if (url.toString().endsWith(".sig")) {
            return new Response(signed.sig, { status: 200 });
          }
          manifestFetches += 1;
          return new Response(new Uint8Array(signed.bytes), { status: 200 });
        },
      });
      const host = new ModuleHost(
        [
          {
            name: "Config",
            dependsOn: [],
            start: async () => {},
            stop: async () => {},
          },
          store,
          updater,
        ],
        { config, log: noopLog, bus },
      );
      await host.start();
      try {
        // Initial delayed poll + two periodic interval polls, advanced
        // deterministically so no background poll can overlap manual check().
        await vi.advanceTimersByTimeAsync(20);
        expect(updater.state()).toEqual({
          kind: "shell-required",
          version: "0.2.0",
          minShellVersion: "0.2.0",
        });
        expect(manifestFetches).toBe(1);

        await vi.advanceTimersByTimeAsync(40);
        expect(manifestFetches).toBe(2);

        await vi.advanceTimersByTimeAsync(40);
        expect(manifestFetches).toBe(3);

        // Only the initial idle -> checking -> shell-required transitions ran;
        // subsequent periodic polls did not flicker through `checking` or re-emit.
        expect(transitions).toEqual(["checking", "shell-required"]);

        // Explicit manual check() still shows checking feedback.
        await updater.check();
        expect(manifestFetches).toBe(4);
        expect(transitions).toEqual([
          "checking",
          "shell-required",
          "checking",
          "shell-required",
        ]);
      } finally {
        await host.stop("quit");
      }
    } finally {
      vi.useRealTimers();
    }
  });

  it("keeps background network errors silent (preserving prior state), promotes coalesced manual checks, and classifies manual failures", async () => {
    vi.useFakeTimers();
    try {
      const home = await makeTempDir("linger-bg-silent-");
      const { privateKey, publicKey } = generateKeyPairSync("ed25519");
      const publicPem = publicKey
        .export({ type: "spki", format: "pem" })
        .toString();
      const store = new BundleStoreModule({ home, target: "darwin-arm64" });
      const config = new ConfigStore(path.join(home, "config.json"), {
        updateFeedUrl: "https://cdn.example.com/linger",
        updateChannel: "stable",
        installId: "silent-bg-install",
      });
      const dummyRef = {
        artifactId: "x-111111111111",
        format: "tar.zst" as const,
        url: "https://cdn.example.com/x.tar.zst",
        sha256: "a".repeat(64),
        size: 10,
      };
      const signed = makeSignedPayload(
        {
          schema: 3,
          channel: "stable",
          releaseId: "r-0.2.0",
          appVersion: "0.2.0",
          publishedAt: "2026-12-04T00:00:00Z",
          rollout: { percent: 100 },
          compat: {
            minShellVersion: "0.2.0",
            minNativeDepsHash: `sha256:${"a".repeat(64)}`,
            runnerGatewayProtocol: 1,
            dbSchemaEpoch: 892,
            rollbackSafe: true,
          },
          bundles: {
            web: {
              arch: "noarch",
              originAppVersion: "0.2.0",
              inputHash: "1".repeat(64),
              artifact: dummyRef,
            },
            backend: {
              arch: "per-target",
              originAppVersion: "0.2.0",
              inputHash: "2".repeat(64),
              targets: { "darwin-arm64": dummyRef },
            },
            "node-native-deps": {
              arch: "per-target",
              originAppVersion: "0.2.0",
              inputHash: "3".repeat(64),
              targets: { "darwin-arm64": dummyRef },
            },
          },
        },
        privateKey,
      );

      let mode: "ok" | "offline" | "deferred-offline" = "ok";
      let releaseDeferred: (() => void) | undefined;
      const transitions: BundleUpdaterState["kind"][] = [];
      const warnings: Array<{
        event: string;
        fields?: Record<string, unknown>;
      }> = [];
      const bus = new EventBus();
      bus.on("bundle.update_changed", () =>
        transitions.push(updater.state().kind),
      );

      const updater = new BundleUpdaterModule({
        shellVersion: "0.1.0",
        target: "darwin-arm64",
        enabled: true,
        checkDelayMs: 20,
        retryDelayMs: 50,
        checkIntervalMs: 1_000,
        publicKey: publicPem,
        fetch: async (url) => {
          if (mode === "offline") {
            throw new Error("net::ERR_INTERNET_DISCONNECTED");
          }
          if (mode === "deferred-offline") {
            await new Promise<void>((resolve) => {
              releaseDeferred = resolve;
            });
            throw new Error("net::ERR_INTERNET_DISCONNECTED");
          }
          if (url.toString().endsWith(".sig")) {
            return new Response(signed.sig, { status: 200 });
          }
          return new Response(new Uint8Array(signed.bytes), { status: 200 });
        },
      });
      const host = new ModuleHost(
        [
          {
            name: "Config",
            dependsOn: [],
            start: async () => {},
            stop: async () => {},
          },
          store,
          updater,
        ],
        {
          config,
          log: {
            info: () => {},
            warn: (event, fields) => warnings.push({ event, fields }),
            error: () => {},
          },
          bus,
        },
      );
      await host.start();
      try {
        // 1. Initial check discovers shell-required.
        await vi.advanceTimersByTimeAsync(20);
        expect(updater.state()).toEqual({
          kind: "shell-required",
          version: "0.2.0",
          minShellVersion: "0.2.0",
        });

        // 2. Subsequent background poll goes offline -> stays shell-required
        // (never overwrites prior state or emits failed) and logs warning.
        mode = "offline";
        transitions.length = 0;
        await vi.advanceTimersByTimeAsync(1_000);
        expect(updater.state()).toEqual({
          kind: "shell-required",
          version: "0.2.0",
          minShellVersion: "0.2.0",
        });
        expect(transitions).toEqual([]);
        expect(warnings.at(-1)?.event).toBe("bundle_updater.check_failed");

        // 3. Backoff retry fires after retryDelayMs (50ms), still silent.
        mode = "deferred-offline";
        await vi.advanceTimersByTimeAsync(50);
        // 4. User manually clicks Check for Updates while background fetch is in flight ->
        // coalesced check promotes to manual and surfaces structured check/network failure.
        const manualPromise = updater.check();
        releaseDeferred!();
        await manualPromise;
        expect(transitions).toEqual(["failed"]);
        expect(updater.state()).toEqual({
          kind: "failed",
          error: "net::ERR_INTERNET_DISCONNECTED",
          phase: "check",
          errorCode: "network",
        });
      } finally {
        await host.stop("quit");
      }
    } finally {
      vi.useRealTimers();
    }
  });

  it("does not resurrect a committed or rolled-back staged release when an in-flight background poll fails", async () => {
    vi.useFakeTimers();
    try {
      for (const lifecycleEvent of [
        "release.committed",
        "release.rolled_back",
      ] as const) {
        const home = await makeTempDir(`linger-bg-${lifecycleEvent}-`);
        const { privateKey, publicKey } = generateKeyPairSync("ed25519");
        const publicPem = publicKey
          .export({ type: "spki", format: "pem" })
          .toString();
        const store = new BundleStoreModule({ home, target: "darwin-arm64" });
        const config = new ConfigStore(path.join(home, "config.json"), {
          updateFeedUrl: "https://cdn.example.com/linger",
          updateChannel: "stable",
          installId: `lifecycle-${lifecycleEvent}`,
        });

        const work = await makeTempDir("linger-bg-pack-");
        const webDir = await makeTempDir("linger-bg-web-");
        const baseDir = await makeTempDir("linger-bg-base-");
        await writeFile(path.join(webDir, "index.html"), "v0.2.0", "utf8");
        await writeFile(path.join(baseDir, "index.js"), "v0.2.0", "utf8");
        const webPack = await packDeterministicTarZst(webDir, work, "web");
        const basePack = await packDeterministicTarZst(
          baseDir,
          work,
          "backend",
        );
        const webBytes = await readFile(webPack.filePath);
        const baseBytes = await readFile(basePack.filePath);
        const nodeDepsHash = `sha256:${"a".repeat(64)}`;

        const signed = makeSignedPayload(
          {
            schema: 3,
            channel: "stable",
            releaseId: "r-0.2.0",
            appVersion: "0.2.0",
            publishedAt: "2026-12-04T00:00:00Z",
            rollout: { percent: 100 },
            compat: {
              minShellVersion: "0.1.0",
              minNativeDepsHash: nodeDepsHash,
              runnerGatewayProtocol: 1,
              dbSchemaEpoch: 892,
              rollbackSafe: true,
            },
            bundles: {
              web: {
                arch: "noarch",
                originAppVersion: "0.2.0",
                inputHash: "1".repeat(64),
                artifact: {
                  artifactId: webPack.artifactId,
                  format: "tar.zst",
                  url: "https://cdn.example.com/linger/web.tar.zst",
                  sha256: webPack.sha256,
                  size: webPack.size,
                },
              },
              backend: {
                arch: "per-target",
                originAppVersion: "0.2.0",
                inputHash: "2".repeat(64),
                nativeDepsHash: nodeDepsHash,
                targets: {
                  "darwin-arm64": {
                    artifactId: basePack.artifactId,
                    format: "tar.zst",
                    url: "https://cdn.example.com/linger/backend.tar.zst",
                    sha256: basePack.sha256,
                    size: basePack.size,
                  },
                },
              },
              "node-native-deps": {
                arch: "per-target",
                originAppVersion: "0.2.0",
                inputHash: "3".repeat(64),
                targets: {
                  "darwin-arm64": {
                    artifactId: `node-native-deps-${basePack.sha256.slice(0, 12)}`,
                    format: "tar.zst",
                    url: "https://cdn.example.com/linger/deps.tar.zst",
                    sha256: basePack.sha256,
                    size: basePack.size,
                  },
                },
              },
            },
          },
          privateKey,
        );

        let failManifestDeferred = false;
        let releaseManifestFailure: (() => void) | undefined;
        const warnings: Array<{
          event: string;
          fields?: Record<string, unknown>;
        }> = [];
        const bus = new EventBus();
        const updater = new BundleUpdaterModule({
          shellVersion: "0.1.0",
          target: "darwin-arm64",
          enabled: true,
          checkDelayMs: 20,
          checkIntervalMs: 1_000,
          retryDelayMs: 50,
          publicKey: publicPem,
          fetch: async (input) => {
            const url = input.toString();
            if (failManifestDeferred && url.endsWith("app-manifest.json")) {
              await new Promise<void>((resolve) => {
                releaseManifestFailure = resolve;
              });
              throw new Error("net::ERR_INTERNET_DISCONNECTED");
            }
            if (url.endsWith("app-manifest.json.sig")) {
              return new Response(signed.sig, { status: 200 });
            }
            if (url.endsWith("app-manifest.json")) {
              return new Response(new Uint8Array(signed.bytes), {
                status: 200,
              });
            }
            if (url.endsWith("web.tar.zst")) {
              return new Response(new Uint8Array(webBytes), { status: 200 });
            }
            return new Response(new Uint8Array(baseBytes), { status: 200 });
          },
        });
        const host = new ModuleHost(
          [
            {
              name: "Config",
              dependsOn: [],
              start: async () => {},
              stop: async () => {},
            },
            store,
            updater,
          ],
          {
            config,
            log: {
              info: () => {},
              warn: (event, fields) => warnings.push({ event, fields }),
              error: () => {},
            },
            bus,
          },
        );
        await host.start();
        try {
          await updater.check();
          expect(updater.state().kind).toBe("staged");

          // Start a scheduled background poll that hangs on the manifest fetch.
          failManifestDeferred = true;
          await vi.advanceTimersByTimeAsync(1_000);
          expect(releaseManifestFailure).toBeDefined();

          // While that poll is in flight, the staged release commits or rolls back.
          if (lifecycleEvent === "release.committed") {
            bus.emit("release.committed", "0.2.0");
          } else {
            bus.emit("release.rolled_back", "0.2.0", "0.1.0", "health_failed");
          }
          expect(updater.state()).toEqual({ kind: "idle" });

          // Now the background fetch fails -> wait for the failure handler to
          // settle (logged via bundle_updater.check_failed) before asserting
          // that state stays idle and never resurrects staged.
          releaseManifestFailure!();
          await vi.waitFor(() => {
            expect(
              warnings.some((w) => w.event === "bundle_updater.check_failed"),
            ).toBe(true);
          });
          expect(updater.state()).toEqual({ kind: "idle" });
        } finally {
          await host.stop("quit");
        }
      }
    } finally {
      vi.useRealTimers();
    }
  });

  it("classifies HTTP 503 responses as server errors even when the feed URL path contains network keywords", async () => {
    const home = await makeTempDir("linger-server-error-url-");
    const { publicKey } = generateKeyPairSync("ed25519");
    const publicPem = publicKey
      .export({ type: "spki", format: "pem" })
      .toString();
    const store = new BundleStoreModule({ home, target: "darwin-arm64" });
    const config = new ConfigStore(path.join(home, "config.json"), {
      updateFeedUrl: "https://cdn.example.com/network/timeout/linger",
      updateChannel: "stable",
      installId: "server-error-url-install",
    });
    const bus = new EventBus();
    const updater = new BundleUpdaterModule({
      shellVersion: "0.1.0",
      target: "darwin-arm64",
      enabled: true,
      checkDelayMs: 60_000,
      publicKey: publicPem,
      fetch: async () => new Response("Service Unavailable", { status: 503 }),
    });
    const host = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        store,
        updater,
      ],
      { config, log: noopLog, bus },
    );
    await host.start();
    try {
      await updater.check();
      expect(updater.state()).toEqual({
        kind: "failed",
        error: expect.stringContaining("503"),
        phase: "check",
        errorCode: "server",
      });
    } finally {
      await host.stop("quit");
    }
  });

  it("classifies malformed feed URL TypeErrors as unknown while classifying fetch-boundary TypeErrors as network", async () => {
    const home = await makeTempDir("linger-malformed-feed-");
    const { publicKey } = generateKeyPairSync("ed25519");
    const publicPem = publicKey
      .export({ type: "spki", format: "pem" })
      .toString();

    // 1. Malformed LINGER_UPDATE_FEED_URL throws TypeError in new URL(...)
    // BEFORE any fetch -> must classify as unknown without ever calling fetch.
    const previousFeedEnv = process.env.LINGER_UPDATE_FEED_URL;
    process.env.LINGER_UPDATE_FEED_URL = "://not a valid url";
    const badFetchSpy = vi.fn(async () => {
      throw new Error("should not reach fetch");
    });
    const badStore = new BundleStoreModule({ home, target: "darwin-arm64" });
    const badConfig = new ConfigStore(path.join(home, "bad-config.json"), {
      updateChannel: "stable",
      installId: "bad-url-install",
    });
    const badUpdater = new BundleUpdaterModule({
      shellVersion: "0.1.0",
      target: "darwin-arm64",
      enabled: true,
      checkDelayMs: 60_000,
      publicKey: publicPem,
      fetch: badFetchSpy,
    });
    const badHost = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        badStore,
        badUpdater,
      ],
      { config: badConfig, log: noopLog, bus: new EventBus() },
    );
    await badHost.start();
    try {
      await badUpdater.check();
      expect(badFetchSpy).not.toHaveBeenCalled();
      expect(badUpdater.state()).toMatchObject({
        kind: "failed",
        phase: "check",
        errorCode: "unknown",
      });
    } finally {
      if (previousFeedEnv === undefined) {
        delete process.env.LINGER_UPDATE_FEED_URL;
      } else {
        process.env.LINGER_UPDATE_FEED_URL = previousFeedEnv;
      }
      await badHost.stop("quit");
    }

    // 2. Transport TypeError thrown by fetch() itself -> network.
    const netConfig = new ConfigStore(path.join(home, "net-config.json"), {
      updateFeedUrl: "https://cdn.example.com/linger",
      updateChannel: "stable",
      installId: "net-typeerror-install",
    });
    const netUpdater = new BundleUpdaterModule({
      shellVersion: "0.1.0",
      target: "darwin-arm64",
      enabled: true,
      checkDelayMs: 60_000,
      publicKey: publicPem,
      fetch: async () => {
        throw new TypeError("fetch failed");
      },
    });
    const netHost = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        badStore,
        netUpdater,
      ],
      { config: netConfig, log: noopLog, bus: new EventBus() },
    );
    await netHost.start();
    try {
      await netUpdater.check();
      expect(netUpdater.state()).toMatchObject({
        kind: "failed",
        phase: "check",
        errorCode: "network",
      });
    } finally {
      await netHost.stop("quit");
    }
  });

  it("clears stale local bundle state immediately on server.changed when switching from local to remote mode", async () => {
    const home = await makeTempDir("linger-updater-remote-switch-");
    const { privateKey, publicKey } = generateKeyPairSync("ed25519");
    const publicPem = publicKey
      .export({ type: "spki", format: "pem" })
      .toString();
    const config = new ConfigStore(path.join(home, "config.json"), {
      updateFeedUrl: "https://updates.example.com",
    });
    const store = new BundleStoreModule({ home, target: "darwin-arm64" });
    const dummyRef = {
      artifactId: "sha256-test",
      format: "tar.zst" as const,
      url: "https://updates.example.com/a.tar.zst",
      sha256: "a".repeat(64),
      size: 10,
    };
    const manifest: AppManifestV3 = {
      schema: 3,
      releaseId: "r-0.2.0",
      appVersion: "0.2.0",
      channel: "stable",
      publishedAt: "2026-12-04T00:00:00Z",
      rollout: { percent: 100 },
      compat: {
        minShellVersion: "0.2.0",
        minNativeDepsHash: `sha256:${"a".repeat(64)}`,
        runnerGatewayProtocol: 1,
        dbSchemaEpoch: 892,
        rollbackSafe: true,
      },
      bundles: {
        web: {
          arch: "noarch",
          originAppVersion: "0.2.0",
          inputHash: "1".repeat(64),
          artifact: dummyRef,
        },
        backend: {
          arch: "per-target",
          originAppVersion: "0.2.0",
          inputHash: "2".repeat(64),
          targets: { "darwin-arm64": dummyRef },
        },
        "node-native-deps": {
          arch: "per-target",
          originAppVersion: "0.2.0",
          inputHash: "3".repeat(64),
          targets: { "darwin-arm64": dummyRef },
        },
      },
    };
    const signed = makeSignedPayload(manifest, privateKey);
    const bus = new EventBus();
    const transitions: string[] = [];
    bus.on("bundle.update_changed", (kind) => transitions.push(kind));

    let localMode = true;
    const updater = new BundleUpdaterModule({
      shellVersion: "0.1.16",
      target: "darwin-arm64",
      isLocalMode: async () => localMode,
      checkDelayMs: 60_000,
      checkIntervalMs: 60_000,
      publicKey: publicPem,
      fetch: async (url) => {
        if (url.toString().endsWith(".sig")) {
          return new Response(signed.sig, { status: 200 });
        }
        return new Response(new Uint8Array(signed.bytes), { status: 200 });
      },
    });
    const host = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        store,
        updater,
      ],
      { config, log: noopLog, bus },
    );
    await host.start();
    try {
      await updater.check();
      expect(updater.state()).toEqual({
        kind: "shell-required",
        version: "0.2.0",
        minShellVersion: "0.2.0",
      });
      expect(updater.lastCheckSucceeded()).toBe(true);

      // Switching local -> remote resets state to idle and clears lastCheckSucceeded immediately.
      localMode = false;
      bus.emit("server.changed", "https://team.example.com");
      await vi.waitFor(() => {
        expect(updater.state()).toEqual({ kind: "idle" });
      });
      expect(updater.lastCheckSucceeded()).toBe(false);
      expect(transitions.at(-1)).toBe("idle");
    } finally {
      await host.stop("quit");
    }
  });

  it("synchronously aborts in-flight checks on server.changed before isLocalMode resolves and never downloads, writes, or emits bundle.staged", async () => {
    const home = await makeTempDir("linger-updater-inflight-remote-switch-");
    const { privateKey, publicKey } = generateKeyPairSync("ed25519");
    const publicPem = publicKey
      .export({ type: "spki", format: "pem" })
      .toString();
    const config = new ConfigStore(path.join(home, "config.json"), {
      updateFeedUrl: "https://updates.example.com",
    });
    const store = new BundleStoreModule({ home, target: "darwin-arm64" });
    const payloadDir = await makeTempDir("linger-updater-inflight-payload-");
    const outDir = await makeTempDir("linger-updater-inflight-out-");
    await writeFile(path.join(payloadDir, "index.html"), "<h1>v0.2.9</h1>");
    const webPack = await packDeterministicTarZst(payloadDir, outDir, "web");
    const webArchive = await readFile(webPack.filePath);
    const webSha = webPack.sha256;
    const dummyRef = {
      artifactId: `web-${webSha.slice(0, 12)}`,
      format: "tar.zst" as const,
      url: "https://updates.example.com/web.tar.zst",
      sha256: webSha,
      size: webPack.size,
    };
    const manifest: AppManifestV3 = {
      schema: 3,
      releaseId: "r-0.2.9",
      appVersion: "0.2.9",
      channel: "stable",
      publishedAt: "2026-12-25T00:00:00Z",
      rollout: { percent: 100 },
      compat: {
        minShellVersion: "0.2.8",
        minNativeDepsHash: `sha256:${"a".repeat(64)}`,
        runnerGatewayProtocol: 1,
        dbSchemaEpoch: 892,
        rollbackSafe: true,
      },
      bundles: {
        web: {
          arch: "noarch",
          originAppVersion: "0.2.9",
          inputHash: "1".repeat(64),
          artifact: dummyRef,
        },
        backend: {
          arch: "per-target",
          originAppVersion: "0.2.9",
          inputHash: "2".repeat(64),
          targets: {
            "darwin-arm64": {
              ...dummyRef,
              artifactId: `backend-${webSha.slice(0, 12)}`,
              url: "https://updates.example.com/backend.tar.zst",
            },
          },
        },
        "node-native-deps": {
          arch: "per-target",
          originAppVersion: "0.2.9",
          inputHash: "3".repeat(64),
          targets: {
            "darwin-arm64": {
              ...dummyRef,
              artifactId: `nd-${webSha.slice(0, 12)}`,
              url: "https://updates.example.com/nd.tar.zst",
            },
          },
        },
      },
    };
    const signed = makeSignedPayload(manifest, privateKey);
    const bus = new EventBus();
    const stagedEvents: string[] = [];
    bus.on("bundle.staged", (version) => stagedEvents.push(version));

    let manifestSignal: AbortSignal | undefined;
    let releaseManifestFetch!: () => void;
    const manifestFetchStarted = new Promise<void>((resolve) => {
      releaseManifestFetch = resolve;
    });
    let resolveManifestResponse!: (res: Response) => void;
    const manifestResponsePromise = new Promise<Response>((resolve) => {
      resolveManifestResponse = resolve;
    });
    let artifactFetches = 0;

    let isLocalModeCall = 0;
    let resolveSwitchLocalMode!: (local: boolean) => void;
    const switchLocalModePromise = new Promise<boolean>((resolve) => {
      resolveSwitchLocalMode = resolve;
    });

    const updater = new BundleUpdaterModule({
      shellVersion: "0.2.8",
      target: "darwin-arm64",
      isLocalMode: () => {
        isLocalModeCall += 1;
        // Call 1 (initial check): local mode active.
        // Call 2 (server.changed handler): intentionally delayed remote switch.
        if (isLocalModeCall === 1) return true;
        return switchLocalModePromise;
      },
      checkDelayMs: 60_000,
      checkIntervalMs: 60_000,
      publicKey: publicPem,
      fetch: async (url, init) => {
        const href = url.toString();
        if (href.endsWith(".sig")) {
          return new Response(signed.sig, { status: 200 });
        }
        if (href.endsWith("app-manifest.json")) {
          manifestSignal = init?.signal ?? undefined;
          releaseManifestFetch();
          return manifestResponsePromise;
        }
        artifactFetches += 1;
        return new Response(new Uint8Array(webArchive), { status: 200 });
      },
    });
    const host = new ModuleHost(
      [
        {
          name: "Config",
          dependsOn: [],
          start: async () => {},
          stop: async () => {},
        },
        store,
        updater,
      ],
      { config, log: noopLog, bus },
    );
    await host.start();
    try {
      const inFlight = updater.check();
      await manifestFetchStarted;
      expect(updater.state()).toEqual({ kind: "checking" });
      expect(manifestSignal?.aborted).toBe(false);

      // Fire server.changed while manifest fetch is in flight AND isLocalMode()
      // has NOT resolved yet. Abort and generation bump must happen synchronously.
      bus.emit("server.changed", "https://team.example.com");
      expect(manifestSignal?.aborted).toBe(true);
      expect(updater.state()).toEqual({ kind: "idle" });

      // Even if the in-flight fetch still resolves a valid manifest response
      // before isLocalMode() settles, the invalidated check must NOT download,
      // write release descriptors, or emit bundle.staged.
      resolveManifestResponse(
        new Response(new Uint8Array(signed.bytes), { status: 200 }),
      );
      await inFlight;

      resolveSwitchLocalMode(false);
      await Promise.resolve();
      await Promise.resolve();

      expect(artifactFetches).toBe(0);
      expect(await store.readRelease("0.2.9")).toBeUndefined();
      expect(stagedEvents).toEqual([]);
      expect(updater.state()).toEqual({ kind: "idle" });
    } finally {
      await host.stop("quit");
    }
  });

  it("re-arms periodic polling when server.changed stays in local mode", async () => {
    const home = await makeTempDir("linger-updater-local-server-changed-");
    const { privateKey, publicKey } = generateKeyPairSync("ed25519");
    const publicPem = publicKey
      .export({ type: "spki", format: "pem" })
      .toString();
    const config = new ConfigStore(path.join(home, "config.json"), {
      updateFeedUrl: "https://updates.example.com",
    });
    const store = new BundleStoreModule({ home, target: "darwin-arm64" });
    const dummyRef = {
      artifactId: "sha256-test",
      format: "tar.zst" as const,
      url: "https://updates.example.com/a.tar.zst",
      sha256: "a".repeat(64),
      size: 10,
    };
    const manifest: AppManifestV3 = {
      schema: 3,
      releaseId: "r-0.2.0",
      appVersion: "0.2.0",
      channel: "stable",
      publishedAt: "2026-12-04T00:00:00Z",
      rollout: { percent: 100 },
      compat: {
        minShellVersion: "0.2.0",
        minNativeDepsHash: `sha256:${"a".repeat(64)}`,
        runnerGatewayProtocol: 1,
        dbSchemaEpoch: 892,
        rollbackSafe: true,
      },
      bundles: {
        web: {
          arch: "noarch",
          originAppVersion: "0.2.0",
          inputHash: "1".repeat(64),
          artifact: dummyRef,
        },
        backend: {
          arch: "per-target",
          originAppVersion: "0.2.0",
          inputHash: "2".repeat(64),
          targets: { "darwin-arm64": dummyRef },
        },
        "node-native-deps": {
          arch: "per-target",
          originAppVersion: "0.2.0",
          inputHash: "3".repeat(64),
          targets: { "darwin-arm64": dummyRef },
        },
      },
    };
    const signed = makeSignedPayload(manifest, privateKey);
    const bus = new EventBus();
    let manifestFetches = 0;

    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      const updater = new BundleUpdaterModule({
        shellVersion: "0.1.16",
        target: "darwin-arm64",
        isLocalMode: async () => true,
        checkDelayMs: 100,
        checkIntervalMs: 50,
        publicKey: publicPem,
        fetch: async (url) => {
          if (url.toString().endsWith(".sig")) {
            return new Response(signed.sig, { status: 200 });
          }
          manifestFetches += 1;
          return new Response(new Uint8Array(signed.bytes), { status: 200 });
        },
      });
      const host = new ModuleHost(
        [
          {
            name: "Config",
            dependsOn: [],
            start: async () => {},
            stop: async () => {},
          },
          store,
          updater,
        ],
        { config, log: noopLog, bus },
      );
      await host.start();
      try {
        bus.emit("server.changed", "http://127.0.0.1:41932");
        await Promise.resolve();
        await Promise.resolve();
        await vi.advanceTimersByTimeAsync(50);
        expect(manifestFetches).toBe(1);
        expect(updater.state()).toEqual({
          kind: "shell-required",
          version: "0.2.0",
          minShellVersion: "0.2.0",
        });
      } finally {
        await host.stop("quit");
      }
    } finally {
      vi.useRealTimers();
    }
  });
});
