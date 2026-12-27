import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";

import { afterEach, describe, expect, it, vi } from "vitest";

import {
  applyTeamHubDocumentPreviewEnv,
  binarySupportsDocumentPreviewListener,
  collectReservedInstancePorts,
  collectReservedInstancePortsDetailed,
  prepareDocumentPreviewSettings,
  reclaimableDocumentPreviewPort,
  resolveTeamHubDocumentPreviewEnv,
  teamHubTargetSupportsDocumentPreviewListener,
} from "./native-document-preview.js";
import {
  inspectNativeProcess,
  startNativeProcess,
  stopNativeProcess,
  windowsOrphans,
} from "./native-process.js";
import {
  atomicPrivate,
  composeProject,
  instanceRoot,
  privateDirectory,
  type Instance,
} from "./instance.js";
import { freePort } from "./ports.js";

const tempDirs: string[] = [];

afterEach(async () => {
  await Promise.all(
    tempDirs.splice(0).map((dir) => rm(dir, { recursive: true, force: true })),
  );
});

describe("native document preview compatibility", () => {
  it("detects TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS across chunk boundaries in TeamHub binaries", async () => {
    const dir = await mkdtemp(path.join(tmpdir(), "linger-preview-bin-"));
    tempDirs.push(dir);
    const newer = path.join(dir, "teamhub-new");
    const older = path.join(dir, "teamhub-old");
    // Place the marker right across the 256 KiB chunk boundary.
    const prefix = Buffer.alloc(256 * 1024 - 10, 0x41);
    const marker = Buffer.from("TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS", "utf8");
    const suffix = Buffer.alloc(1024, 0x42);
    await writeFile(newer, Buffer.concat([prefix, marker, suffix]));
    await writeFile(
      older,
      Buffer.from("TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN only"),
    );

    expect(await binarySupportsDocumentPreviewListener(newer)).toBe(true);
    expect(await binarySupportsDocumentPreviewListener(older)).toBe(false);
    expect(
      await binarySupportsDocumentPreviewListener(path.join(dir, "missing")),
    ).toBe(false);
  });

  it("matches source-native manifest selection and ignores stale build output when source will rebuild", async () => {
    const dir = await mkdtemp(path.join(tmpdir(), "linger-preview-repo-"));
    tempDirs.push(dir);
    const legacyRepo = path.join(dir, "legacy");
    const modernRepo = path.join(dir, "modern");
    await mkdir(
      path.join(legacyRepo, "apps", "teamhub", "internal", "config"),
      { recursive: true },
    );
    // Plant a stale newer build output in `.simplexai-runtime/teamhub/` without
    // a matching prebuilt manifest: `source-native.mjs` will rebuild from the
    // downgraded source checkout, so detection MUST follow `config.go` (false).
    const exe = process.platform === "win32" ? ".exe" : "";
    await mkdir(path.join(legacyRepo, ".simplexai-runtime", "teamhub"), {
      recursive: true,
    });
    await writeFile(
      path.join(legacyRepo, ".simplexai-runtime", "teamhub", `teamhub${exe}`),
      Buffer.from("stale TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS"),
    );
    await writeFile(
      path.join(
        legacyRepo,
        "apps",
        "teamhub",
        "internal",
        "config",
        "config.go",
      ),
      'package config\nconst origin = "TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN"\n',
    );

    await mkdir(
      path.join(modernRepo, "apps", "teamhub", "internal", "config"),
      { recursive: true },
    );
    await writeFile(
      path.join(
        modernRepo,
        "apps",
        "teamhub",
        "internal",
        "config",
        "config.go",
      ),
      'package config\nconst addr = "TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS"\n',
    );

    expect(
      await teamHubTargetSupportsDocumentPreviewListener({ repo: legacyRepo }),
    ).toBe(false);
    expect(
      await teamHubTargetSupportsDocumentPreviewListener({ repo: modernRepo }),
    ).toBe(true);

    // When a matching prebuilt manifest exists for the current target, inspect
    // the prebuilt binary named in the manifest instead of source.
    const prebuiltDir = path.join(legacyRepo, ".simplexai-runtime", "prebuilt");
    await mkdir(prebuiltDir, { recursive: true });
    await writeFile(
      path.join(prebuiltDir, `teamhub${exe}`),
      Buffer.from("TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS"),
    );
    await writeFile(
      path.join(prebuiltDir, "manifest.json"),
      JSON.stringify({
        target: `${process.platform}-${process.arch}`,
        binaries: {
          teamhub: { file: `teamhub${exe}`, sha256: "0".repeat(64) },
        },
      }),
    );
    expect(
      await teamHubTargetSupportsDocumentPreviewListener({ repo: legacyRepo }),
    ).toBe(true);
    expect(await teamHubTargetSupportsDocumentPreviewListener({})).toBe(false);
  });

  it("falls back TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN to the Web origin when rolling back to an older backend against new-format native.env", () => {
    const newNativeEnv = {
      WEB_PUBLIC_ORIGIN: "http://localhost:3100",
      TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS: "127.0.0.1:41234",
      TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN: "http://127.0.0.1:41234",
    };

    expect(
      resolveTeamHubDocumentPreviewEnv(
        newNativeEnv,
        "http://localhost:3100",
        true,
      ),
    ).toEqual({
      TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS: "127.0.0.1:41234",
      TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN: "http://127.0.0.1:41234",
    });

    expect(
      resolveTeamHubDocumentPreviewEnv(
        newNativeEnv,
        "http://localhost:3100",
        false,
      ),
    ).toEqual({
      TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN: "http://localhost:3100",
    });

    const applied = applyTeamHubDocumentPreviewEnv(
      { ...newNativeEnv, EXTRA: "1" },
      newNativeEnv,
      "http://localhost:3100",
      false,
    );
    expect(applied.previewOrigin).toBe("http://localhost:3100");
    expect(applied.env.TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS).toBeUndefined();
    expect(applied.env.TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN).toBe(
      "http://localhost:3100",
    );
    expect(applied.env.EXTRA).toBe("1");
  });

  it("relocates a saved preview port when a stopped sibling instance reserved it", async () => {
    const home = await mkdtemp(path.join(tmpdir(), "linger-preview-sib-"));
    tempDirs.push(home);
    const sharedPort = await freePort(new Set());
    const desktopRoot = instanceRoot({ name: "desktop", home });
    const siblingRoot = instanceRoot({ name: "sibling", home });
    await privateDirectory(desktopRoot);
    await privateDirectory(siblingRoot);

    const makeInstance = (
      name: string,
      root: string,
      port: number,
    ): Instance => ({
      schemaVersion: 1,
      name,
      mode: "source-native",
      root,
      project: composeProject(root, name),
      origin: `http://localhost:${port}`,
      port,
      releaseDir: path.join(home, "repo"),
      computerConfig: path.join(root, "computer", "config.json"),
      computerExecutable: "/bin/true",
    });

    const desktopInst = makeInstance("desktop", desktopRoot, 3100);
    // Stopped sibling owns `sharedPort` as its pinned Web port.
    const siblingInst = makeInstance("sibling", siblingRoot, sharedPort);
    await atomicPrivate(
      path.join(desktopRoot, "instance.json"),
      JSON.stringify(desktopInst),
    );
    await atomicPrivate(
      path.join(siblingRoot, "instance.json"),
      JSON.stringify(siblingInst),
    );
    // Desktop's saved sidecar still points at `sharedPort` (free on loopback
    // because the sibling is stopped).
    await atomicPrivate(
      path.join(desktopRoot, "document-preview.env"),
      `TEAMHUB_DOCUMENT_PREVIEW_PORT=${sharedPort}\n`,
    );

    const reserved = await collectReservedInstancePorts(desktopInst, {
      excludeOwnDocumentPreview: true,
    });
    expect(reserved.has(sharedPort)).toBe(true);

    const warnings: string[] = [];
    const prepared = await prepareDocumentPreviewSettings(
      desktopRoot,
      reserved,
      {
        onMoved: (msg) => warnings.push(msg),
      },
    );
    expect(prepared.httpPort).not.toBe(sharedPort);
    expect(warnings).toHaveLength(1);
  });

  it("relocates a saved preview port even while a legacy TeamHub is running, and excludes sibling-owned preview ports from Windows orphan cleanup", async () => {
    const home = await mkdtemp(path.join(tmpdir(), "linger-preview-win-"));
    tempDirs.push(home);
    const sharedPort = await freePort(new Set());
    const desktopRoot = instanceRoot({ name: "desktop", home });
    const siblingRoot = instanceRoot({ name: "sibling", home });
    await privateDirectory(desktopRoot);
    await privateDirectory(siblingRoot);

    const makeInstance = (
      name: string,
      root: string,
      port: number,
    ): Instance => ({
      schemaVersion: 1,
      name,
      mode: "source-native",
      root,
      project: composeProject(root, name),
      origin: `http://localhost:${port}`,
      port,
      releaseDir: path.join(home, "repo"),
      computerConfig: path.join(root, "computer", "config.json"),
      computerExecutable: "/bin/true",
    });

    const desktopInst = makeInstance("desktop", desktopRoot, 3100);
    const siblingInst = makeInstance("sibling", siblingRoot, sharedPort);
    await atomicPrivate(
      path.join(desktopRoot, "instance.json"),
      JSON.stringify(desktopInst),
    );
    await atomicPrivate(
      path.join(siblingRoot, "instance.json"),
      JSON.stringify(siblingInst),
    );
    await atomicPrivate(
      path.join(desktopRoot, "document-preview.env"),
      `TEAMHUB_DOCUMENT_PREVIEW_PORT=${sharedPort}\n`,
    );

    // 1. Start a live supervised "teamhub" process (modeling a running legacy
    // TeamHub that does not own `sharedPort`) and verify prepareDocumentPreviewSettings
    // still checks sibling reservations before returning the saved port.
    await startNativeProcess({
      root: desktopRoot,
      name: "teamhub",
      executable: process.execPath,
      args: ["-e", "setInterval(() => {}, 1000)"],
      cwd: desktopRoot,
      env: process.env,
    });
    try {
      expect((await inspectNativeProcess(desktopRoot, "teamhub")).running).toBe(
        true,
      );
      const reserved = await collectReservedInstancePorts(desktopInst, {
        excludeOwnDocumentPreview: true,
      });
      expect(reserved.has(sharedPort)).toBe(true);
      const warnings: string[] = [];
      const prepared = await prepareDocumentPreviewSettings(
        desktopRoot,
        reserved,
        {
          onMoved: (msg) => warnings.push(msg),
        },
      );
      expect(prepared.httpPort).not.toBe(sharedPort);
      expect(warnings).toHaveLength(1);
    } finally {
      await stopNativeProcess(desktopRoot, "teamhub").catch(() => undefined);
    }

    // 2. Restore the colliding saved sidecar (modeling direct stop without
    // re-running prepareSourceConfiguration) and verify Windows orphan cleanup
    // never selects the sibling service's PID under the shared home.
    await atomicPrivate(
      path.join(desktopRoot, "document-preview.env"),
      `TEAMHUB_DOCUMENT_PREVIEW_PORT=${sharedPort}\n`,
    );
    const reclaimPort = await reclaimableDocumentPreviewPort(desktopInst);
    expect(reclaimPort).toBeUndefined();

    const winHome = "C:\\Users\\dev\\.linger";
    const winDesktopRoot = `${winHome}\\instances\\desktop`;
    const winSiblingRoot = `${winHome}\\instances\\sibling`;
    const snapshot = {
      processes: [
        {
          pid: 100,
          parent: 1,
          created: 10,
          command: "node.exe installer.mjs",
        },
        {
          pid: 500,
          parent: 1,
          created: 20,
          command: `node.exe native-process-worker.mjs ${winSiblingRoot}\\native\\processes\\web.abc.job`,
        },
        {
          pid: 501,
          parent: 500,
          created: 21,
          command: `${winHome}\\repo\\apps\\web\\server.exe --port ${sharedPort}`,
        },
      ],
      listeners: new Map<number, number>([[sharedPort, 501]]),
    };
    const safePorts = [
      3100,
      ...(reclaimPort !== undefined ? [reclaimPort] : []),
    ];
    expect(
      windowsOrphans(snapshot, [], {
        root: winDesktopRoot,
        ports: safePorts,
        paths: [winHome, winDesktopRoot, `${winHome}\\repo`],
        self: 100,
      }),
    ).toEqual([]);
    // Control check: passing the raw sibling-owned port would have selected
    // the sibling's listener and supervisor for termination.
    expect(
      windowsOrphans(snapshot, [], {
        root: winDesktopRoot,
        ports: [3100, sharedPort],
        paths: [winHome, winDesktopRoot, `${winHome}\\repo`],
        self: 100,
      }),
    ).toEqual([501, 500]);
  });

  it("fails closed in reclaimableDocumentPreviewPort when sibling metadata or sidecars cannot be read or validated", async () => {
    const home = await mkdtemp(
      path.join(tmpdir(), "linger-preview-failclosed-"),
    );
    tempDirs.push(home);
    const desktopPort = await freePort(new Set());
    const previewPort = await freePort(new Set([desktopPort]));
    const siblingPort = await freePort(new Set([desktopPort, previewPort]));
    const desktopRoot = instanceRoot({ name: "desktop", home });
    const siblingRoot = instanceRoot({ name: "sibling", home });
    await privateDirectory(desktopRoot);
    await privateDirectory(siblingRoot);

    const makeInstance = (
      name: string,
      root: string,
      port: number,
    ): Instance => ({
      schemaVersion: 1,
      name,
      mode: "source-native",
      root,
      project: composeProject(root, name),
      origin: `http://localhost:${port}`,
      port,
      releaseDir: path.join(home, "repo"),
      computerConfig: path.join(root, "computer", "config.json"),
      computerExecutable: "/bin/true",
    });

    const desktopInst = makeInstance("desktop", desktopRoot, desktopPort);
    const siblingInst = makeInstance("sibling", siblingRoot, siblingPort);
    await atomicPrivate(
      path.join(desktopRoot, "instance.json"),
      JSON.stringify(desktopInst),
    );
    await atomicPrivate(
      path.join(desktopRoot, "document-preview.env"),
      `TEAMHUB_DOCUMENT_PREVIEW_PORT=${previewPort}\n`,
    );
    await atomicPrivate(
      path.join(siblingRoot, "instance.json"),
      JSON.stringify(siblingInst),
    );

    // 1. Clean sibling discovery returns desktop's uncontested preview port.
    const clean = await collectReservedInstancePortsDetailed(desktopInst, {
      excludeOwnDocumentPreview: true,
    });
    expect(clean.incomplete).toBe(false);
    expect(clean.ports.has(siblingPort)).toBe(true);
    expect(await reclaimableDocumentPreviewPort(desktopInst)).toBe(previewPort);

    // 2. Corrupt sibling document-preview.env marks discovery incomplete -> fail closed.
    await atomicPrivate(
      path.join(siblingRoot, "document-preview.env"),
      "TEAMHUB_DOCUMENT_PREVIEW_PORT=not-a-port\n",
    );
    const badSidecar = await collectReservedInstancePortsDetailed(desktopInst, {
      excludeOwnDocumentPreview: true,
    });
    expect(badSidecar.incomplete).toBe(true);
    expect(await reclaimableDocumentPreviewPort(desktopInst)).toBeUndefined();

    // 3. Remove corrupt sidecar, corrupt sibling instance.json -> fail closed
    // both during orphan reclamation AND during prepareDocumentPreviewSettings
    // when the saved port is occupied (relocates without killing the listener).
    await rm(path.join(siblingRoot, "document-preview.env"), { force: true });
    await atomicPrivate(path.join(siblingRoot, "instance.json"), "{corrupt");
    const badSibling = await collectReservedInstancePortsDetailed(desktopInst, {
      excludeOwnDocumentPreview: true,
    });
    expect(badSibling.incomplete).toBe(true);
    expect(await reclaimableDocumentPreviewPort(desktopInst)).toBeUndefined();

    const holder = createServer();
    await new Promise<void>((resolve, reject) => {
      holder.once("error", reject);
      holder.listen(previewPort, "127.0.0.1", () => resolve());
    });
    try {
      const reclaimSpy = vi.fn(async () => [] as number[]);
      const warnings: string[] = [];
      const prepared = await prepareDocumentPreviewSettings(
        desktopRoot,
        badSibling.ports,
        {
          incompleteDiscovery: badSibling.incomplete,
          reclaimOrphans: reclaimSpy,
          onMoved: (msg) => warnings.push(msg),
        },
      );
      expect(prepared.httpPort).not.toBe(previewPort);
      expect(warnings).toHaveLength(1);
      expect(reclaimSpy).not.toHaveBeenCalled();
      expect(holder.listening).toBe(true);

      // Control check: with complete discovery (incompleteDiscovery: false),
      // an occupied unreserved saved port DOES invoke orphan reclamation first.
      await atomicPrivate(
        path.join(desktopRoot, "document-preview.env"),
        `TEAMHUB_DOCUMENT_PREVIEW_PORT=${previewPort}\n`,
      );
      const controlReclaim = vi.fn(async () => [] as number[]);
      const controlPrepared = await prepareDocumentPreviewSettings(
        desktopRoot,
        new Set([desktopPort]),
        {
          incompleteDiscovery: false,
          reclaimOrphans: controlReclaim,
        },
      );
      expect(controlReclaim).toHaveBeenCalledTimes(1);
      expect(controlPrepared.httpPort).not.toBe(previewPort);
    } finally {
      await new Promise<void>((resolve) => holder.close(() => resolve()));
    }
  });
});
