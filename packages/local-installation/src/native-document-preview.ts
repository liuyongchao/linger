import { existsSync, readFileSync } from "node:fs";
import { open, readdir } from "node:fs/promises";
import path from "node:path";
import { parseEnv } from "node:util";

import {
  atomicPrivate,
  loadInstance,
  readPrivate,
  type Instance,
} from "./instance.js";
import { parseLiveKitSettings } from "./native-livekit.js";
import {
  inspectNativeProcess,
  reclaimNativeOrphans,
} from "./native-process.js";
import { parseRustXNGSettings } from "./native-rustxng.js";
import { freePort, portFree } from "./ports.js";

// The dedicated read-only HTTP port TeamHub binds for isolated Document
// previews. Persisted in owner-only `document-preview.env` beside
// `instance.json` (following the LiveKit / RustXNG pattern) so `instance.json`
// keeps its original 5-port schema and older Desktop/installer releases can
// still load the instance without failing schema validation.
export interface DocumentPreviewSettings {
  httpPort: number;
}

const settingsFile = (root: string) => path.join(root, "document-preview.env");

const DEDICATED_PREVIEW_ENV_MARKER = Buffer.from(
  "TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS",
  "utf8",
);
const BINARY_SCAN_CHUNK_BYTES = 256 * 1024;

function parseSettings(text: string): DocumentPreviewSettings | undefined {
  const values = parseEnv(text);
  const httpPort = Number(values.TEAMHUB_DOCUMENT_PREVIEW_PORT);
  if (!Number.isSafeInteger(httpPort) || httpPort < 1024 || httpPort > 65535) {
    return undefined;
  }
  return { httpPort };
}

/** The instance's dedicated document preview port, when configured. */
export async function readDocumentPreviewSettings(
  root: string,
): Promise<DocumentPreviewSettings | undefined> {
  const text = await readPrivate(settingsFile(root));
  return text === undefined ? undefined : parseSettings(text);
}

export interface ReservedInstancePortsResult {
  readonly ports: Set<number>;
  readonly incomplete: boolean;
  readonly error?: Error;
}

async function readCheckedSidecar<T>(
  filePath: string,
  label: string,
  parse: (text: string) => T | undefined,
): Promise<{ readonly value?: T; readonly error?: Error }> {
  let raw: string | undefined;
  try {
    raw = await readPrivate(filePath);
  } catch (error) {
    return {
      error:
        error instanceof Error
          ? error
          : new Error(`${label} settings file is unreadable.`),
    };
  }
  if (raw === undefined) {
    return {};
  }
  try {
    const value = parse(raw);
    if (value === undefined) {
      return {
        error: new Error(`${label} settings file is unreadable or invalid.`),
      };
    }
    return { value };
  } catch (error) {
    return {
      error:
        error instanceof Error
          ? error
          : new Error(`${label} settings file is unreadable or invalid.`),
    };
  }
}

/**
 * Collects every port reserved by all native instances stored under `home`
 * (including standalone installations when no `desktop` instance exists),
 * optionally excluding the document preview port of one named instance.
 * Reports `incomplete: true` if directory listing, any instance metadata, or
 * any existing sidecar file cannot be read or validated.
 */
export async function collectHomeReservedPortsDetailed(
  home: string,
  options?: { readonly excludeDocumentPreviewForInstance?: string },
): Promise<ReservedInstancePortsResult> {
  const reserved = new Set<number>();
  let incomplete = false;
  let firstError: Error | undefined;
  const noteIncomplete = (error: unknown, fallbackMessage: string): void => {
    incomplete = true;
    if (!firstError) {
      firstError = error instanceof Error ? error : new Error(fallbackMessage);
    }
  };

  const instancesDir = path.join(path.resolve(home), "instances");
  let entries: string[] = [];
  try {
    entries = await readdir(instancesDir);
  } catch (error) {
    if ((error as NodeJS.ErrnoException)?.code !== "ENOENT") {
      noteIncomplete(error, "Instances directory is unreadable.");
    }
  }
  for (const name of entries) {
    if (!/^[a-z][a-z0-9-]{0,39}$/.test(name)) {
      continue;
    }
    let inst: Instance | undefined;
    try {
      inst = await loadInstance({ name, home });
    } catch (error) {
      noteIncomplete(
        error,
        `Instance ${name} metadata is unreadable or invalid.`,
      );
      continue;
    }
    if (!inst) continue;
    reserved.add(inst.port);
    for (const port of Object.values(inst.source?.ports ?? {})) {
      reserved.add(port);
    }
    const skipPreview = options?.excludeDocumentPreviewForInstance === name;
    const [preview, livekit, rustxng] = await Promise.all([
      skipPreview
        ? Promise.resolve<{
            readonly value?: DocumentPreviewSettings;
            readonly error?: Error;
          }>({})
        : readCheckedSidecar(
            settingsFile(inst.root),
            "Document preview",
            parseSettings,
          ),
      readCheckedSidecar(
        path.join(inst.root, "livekit.env"),
        "LiveKit",
        parseLiveKitSettings,
      ),
      readCheckedSidecar(
        path.join(inst.root, "rustxng.env"),
        "RustXNG",
        parseRustXNGSettings,
      ),
    ]);
    if (preview.error) noteIncomplete(preview.error, preview.error.message);
    if (livekit.error) noteIncomplete(livekit.error, livekit.error.message);
    if (rustxng.error) noteIncomplete(rustxng.error, rustxng.error.message);
    if (preview.value) reserved.add(preview.value.httpPort);
    if (livekit.value) {
      reserved.add(livekit.value.httpPort).add(livekit.value.rtcPort);
    }
    if (rustxng.value) reserved.add(rustxng.value.httpPort);
  }
  return {
    ports: reserved,
    incomplete,
    ...(firstError ? { error: firstError } : {}),
  };
}

/**
 * Collects every port reserved by this instance and all sibling instances
 * under the same home (including LiveKit, RustXNG, and saved document preview
 * sidecars), reporting `incomplete: true` if any directory listing, sibling
 * instance metadata, or sidecar file exists but cannot be read or validated.
 * Callers preparing `instance`'s own document preview port or computing
 * internal blocked ports pass `excludeOwnDocumentPreview: true`.
 */
export async function collectReservedInstancePortsDetailed(
  instance: Instance,
  options?: { readonly excludeOwnDocumentPreview?: boolean },
): Promise<ReservedInstancePortsResult> {
  const instancesDir = path.dirname(instance.root);
  const home = path.dirname(instancesDir);
  const result = await collectHomeReservedPortsDetailed(home, {
    ...(options?.excludeOwnDocumentPreview
      ? { excludeDocumentPreviewForInstance: instance.name }
      : {}),
  });
  result.ports.add(instance.port);
  for (const port of Object.values(instance.source?.ports ?? {})) {
    result.ports.add(port);
  }
  return result;
}

/**
 * Collects every port reserved by this instance and all sibling instances
 * under the same home (including LiveKit, RustXNG, and saved document preview
 * sidecars). Callers preparing `instance`'s own document preview port pass
 * `excludeOwnDocumentPreview: true` so the preview port does not conflict with
 * itself while still respecting sibling reservations and other local services.
 */
export async function collectReservedInstancePorts(
  instance: Instance,
  options?: { readonly excludeOwnDocumentPreview?: boolean },
): Promise<Set<number>> {
  const { ports } = await collectReservedInstancePortsDetailed(
    instance,
    options,
  );
  return ports;
}

/**
 * Returns this instance's saved document preview port only when sibling
 * reservation discovery completed cleanly and no sibling instance or other
 * local service reserves that port, preventing Windows orphan reclamation
 * during stop from targeting a sibling service's listener.
 */
export async function reclaimableDocumentPreviewPort(
  instance: Instance,
): Promise<number | undefined> {
  const settings = await readDocumentPreviewSettings(instance.root).catch(
    () => undefined,
  );
  if (!settings) return undefined;
  const { ports, incomplete } = await collectReservedInstancePortsDetailed(
    instance,
    { excludeOwnDocumentPreview: true },
  );
  if (incomplete || ports.has(settings.httpPort)) return undefined;
  return settings.httpPort;
}

/**
 * Reserves and persists TeamHub's loopback document preview port in
 * owner-only `document-preview.env` so upgrades, restarts, and sibling
 * instances never collide and `instance.json` stays backward-compatible.
 */
export async function prepareDocumentPreviewSettings(
  root: string,
  reserved: Set<number>,
  options?: {
    readonly repo?: string;
    readonly fallbackPort?: number;
    readonly incompleteDiscovery?: boolean;
    readonly reclaimOrphans?: typeof reclaimNativeOrphans;
    readonly onMoved?: (message: string) => void;
  },
): Promise<DocumentPreviewSettings> {
  const saved = await readDocumentPreviewSettings(root);
  const hadSidecar = saved !== undefined;
  const existing =
    saved ??
    (options?.fallbackPort &&
    Number.isSafeInteger(options.fallbackPort) &&
    options.fallbackPort >= 1024 &&
    options.fallbackPort <= 65535
      ? { httpPort: options.fallbackPort }
      : undefined);
  let settings: DocumentPreviewSettings;
  if (!existing) {
    settings = { httpPort: await freePort(reserved) };
  } else if (reserved.has(existing.httpPort)) {
    // Check cross-instance and local service reservations BEFORE assuming a
    // running TeamHub owns this port: a running legacy TeamHub does not bind a
    // preview port, so an older installer may have assigned it to a sibling.
    settings = { httpPort: await freePort(reserved) };
    options?.onMoved?.(
      `Port ${existing.httpPort} is reserved by another service; Linger's teamhub uses port ${settings.httpPort} instead.\n`,
    );
  } else if ((await inspectNativeProcess(root, "teamhub")).running) {
    if (!hadSidecar) {
      await atomicPrivate(
        settingsFile(root),
        `TEAMHUB_DOCUMENT_PREVIEW_PORT=${existing.httpPort}\n`,
      );
    }
    return existing;
  } else if (await portFree(existing.httpPort)) {
    if (!hadSidecar) {
      await atomicPrivate(
        settingsFile(root),
        `TEAMHUB_DOCUMENT_PREVIEW_PORT=${existing.httpPort}\n`,
      );
    }
    return existing;
  } else if (options?.incompleteDiscovery) {
    // Sibling reservation discovery was incomplete (for example unreadable or
    // corrupt sibling metadata): never reclaim an occupied port under the
    // shared home; relocate cleanly to an unused port instead.
    settings = { httpPort: await freePort(reserved) };
    options.onMoved?.(
      `Port ${existing.httpPort} is in use by another program; Linger's teamhub uses port ${settings.httpPort} instead.\n`,
    );
  } else {
    // Reclaim an orphaned earlier TeamHub holding this port before relocating.
    const reclaim = options?.reclaimOrphans ?? reclaimNativeOrphans;
    await reclaim(root, {
      ports: [existing.httpPort],
      paths: [
        path.resolve(root, "../.."),
        root,
        ...(options?.repo ? [options.repo] : []),
      ],
    });
    if (await portFree(existing.httpPort)) {
      if (!hadSidecar) {
        await atomicPrivate(
          settingsFile(root),
          `TEAMHUB_DOCUMENT_PREVIEW_PORT=${existing.httpPort}\n`,
        );
      }
      return existing;
    }
    settings = { httpPort: await freePort(reserved) };
    options?.onMoved?.(
      `Port ${existing.httpPort} is in use by another program; Linger's teamhub uses port ${settings.httpPort} instead.\n`,
    );
  }
  await atomicPrivate(
    settingsFile(root),
    `TEAMHUB_DOCUMENT_PREVIEW_PORT=${settings.httpPort}\n`,
  );
  return settings;
}

/**
 * Updates `TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS` and
 * `TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN` in `<root>/native.env` when a
 * release switch or baseline restore relocates an occupied preview port.
 */
export async function syncNativeEnvDocumentPreview(
  root: string,
  settings: DocumentPreviewSettings,
): Promise<void> {
  const envFile = path.join(root, "native.env");
  const existing = await readPrivate(envFile);
  if (existing === undefined) return;
  const previewEnv = documentPreviewEnvironment(settings);
  const lines = existing.split(/\r?\n/);
  const updated: string[] = [];
  let wroteAddr = false;
  let wroteOrigin = false;
  for (const line of lines) {
    if (line.startsWith("TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS=")) {
      updated.push(
        `TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS=${previewEnv.TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS}`,
      );
      wroteAddr = true;
    } else if (line.startsWith("TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN=")) {
      updated.push(
        `TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN=${previewEnv.TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN}`,
      );
      wroteOrigin = true;
    } else if (line.length > 0) {
      updated.push(line);
    }
  }
  if (!wroteAddr) {
    updated.push(
      `TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS=${previewEnv.TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS}`,
    );
  }
  if (!wroteOrigin) {
    updated.push(
      `TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN=${previewEnv.TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN}`,
    );
  }
  await atomicPrivate(envFile, `${updated.join("\n")}\n`);
}

/** The environment TeamHub reads to serve isolated Document previews. */
export function documentPreviewEnvironment(settings: DocumentPreviewSettings): {
  readonly TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS: string;
  readonly TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN: string;
} {
  return {
    TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS: `127.0.0.1:${settings.httpPort}`,
    TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN: `http://127.0.0.1:${settings.httpPort}`,
  };
}

/**
 * Streams a TeamHub executable in bounded chunks to detect whether it includes
 * `TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS` support. Used during V2 release
 * switches and rollbacks so an older TeamHub binary that ignores the dedicated
 * preview listener falls back to the main Web origin instead of signing URLs
 * pointing at an unbound port.
 */
export async function binarySupportsDocumentPreviewListener(
  binaryPath: string,
): Promise<boolean> {
  let handle;
  try {
    handle = await open(binaryPath, "r");
  } catch {
    return false;
  }
  const overlap = DEDICATED_PREVIEW_ENV_MARKER.length - 1;
  const buf = Buffer.allocUnsafe(BINARY_SCAN_CHUNK_BYTES + overlap);
  let carry = 0;
  try {
    for (;;) {
      const { bytesRead } = await handle.read(
        buf,
        carry,
        BINARY_SCAN_CHUNK_BYTES,
        null,
      );
      if (bytesRead === 0) return false;
      const total = carry + bytesRead;
      if (buf.subarray(0, total).includes(DEDICATED_PREVIEW_ENV_MARKER)) {
        return true;
      }
      carry = Math.min(overlap, total);
      buf.copy(buf, 0, total - carry, total);
    }
  } finally {
    await handle.close();
  }
}

function resolveManifestPrebuiltTeamHubBinary(
  repo: string,
  target: string,
): string | undefined {
  const directory = path.join(repo, ".simplexai-runtime", "prebuilt");
  let manifest: {
    target?: unknown;
    binaries?: Record<string, { file?: unknown }>;
  };
  try {
    manifest = JSON.parse(
      readFileSync(path.join(directory, "manifest.json"), "utf8"),
    ) as typeof manifest;
  } catch {
    return undefined;
  }
  if (manifest.target !== target) return undefined;
  const entry = manifest.binaries?.teamhub;
  if (
    !entry ||
    typeof entry.file !== "string" ||
    !/^[\w-]+(?:\.exe)?$/.test(entry.file)
  ) {
    return undefined;
  }
  const binaryPath = path.join(directory, entry.file);
  return existsSync(binaryPath) ? binaryPath : undefined;
}

/**
 * Determines whether a TeamHub launch target (either a concrete binary path
 * or a source checkout launched through `scripts/source-native.mjs`) supports
 * `TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS`.
 *
 * Matches `scripts/source-native.mjs`: a source checkout only executes a
 * prebuilt binary when `.simplexai-runtime/prebuilt/manifest.json` matches the
 * host target and names an existing `teamhub` binary; otherwise the launcher
 * rebuilds from `apps/teamhub` source (ignoring any stale build output in
 * `.simplexai-runtime/teamhub/`), so inspect `config.go` directly.
 */
export async function teamHubTargetSupportsDocumentPreviewListener(target: {
  readonly binaryPath?: string;
  readonly repo?: string;
  readonly platform?: NodeJS.Platform;
  readonly arch?: string;
}): Promise<boolean> {
  if (target.binaryPath) {
    return binarySupportsDocumentPreviewListener(target.binaryPath);
  }
  if (!target.repo) return false;
  const targetTriple = `${target.platform ?? process.platform}-${target.arch ?? process.arch}`;
  const prebuiltPath = resolveManifestPrebuiltTeamHubBinary(
    target.repo,
    targetTriple,
  );
  if (prebuiltPath) {
    return binarySupportsDocumentPreviewListener(prebuiltPath);
  }
  const configSourcePath = path.join(
    target.repo,
    "apps",
    "teamhub",
    "internal",
    "config",
    "config.go",
  );
  if (existsSync(configSourcePath)) {
    return binarySupportsDocumentPreviewListener(configSourcePath);
  }
  return false;
}

/**
 * Selects the document preview environment variables for a TeamHub launch
 * according to whether the target TeamHub binary supports the dedicated
 * preview listener. When rolling back to an older TeamHub binary against a
 * new-format `native.env`, omits `TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS` and
 * falls back `TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN` to the main Web origin.
 */
export function resolveTeamHubDocumentPreviewEnv(
  parsedNativeEnv: Readonly<Record<string, string | undefined>>,
  fallbackWebOrigin: string,
  supportsDedicatedListener: boolean,
): {
  readonly TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS?: string;
  readonly TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN: string;
} {
  const configuredAddress =
    parsedNativeEnv.TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS?.trim() || undefined;
  const configuredOrigin =
    parsedNativeEnv.TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN?.trim() || undefined;
  const webOrigin =
    parsedNativeEnv.WEB_PUBLIC_ORIGIN?.trim() || fallbackWebOrigin;

  if (supportsDedicatedListener && configuredAddress) {
    return {
      TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS: configuredAddress,
      TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN:
        configuredOrigin || `http://${configuredAddress}`,
    };
  }

  // When the target binary lacks dedicated listener support, avoid advertising
  // the local dedicated listener's origin (which would point to an unbound port).
  const dedicatedLocalOrigin = configuredAddress
    ? `http://${configuredAddress}`
    : undefined;
  const safeOrigin =
    configuredOrigin && configuredOrigin !== dedicatedLocalOrigin
      ? configuredOrigin
      : webOrigin;
  return {
    TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN: safeOrigin,
  };
}

/**
 * Applies capability-aware document preview environment variables to a TeamHub
 * launch environment and explicitly removes
 * `TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS` when the target binary or checkout
 * lacks dedicated preview listener support.
 */
export function applyTeamHubDocumentPreviewEnv(
  baseEnv: NodeJS.ProcessEnv,
  parsedNativeEnv: Readonly<Record<string, string | undefined>>,
  fallbackWebOrigin: string,
  supportsDedicatedListener: boolean,
): {
  readonly env: NodeJS.ProcessEnv;
  readonly previewOrigin: string;
} {
  const previewEnv = resolveTeamHubDocumentPreviewEnv(
    parsedNativeEnv,
    fallbackWebOrigin,
    supportsDedicatedListener,
  );
  const merged: NodeJS.ProcessEnv = {
    ...baseEnv,
    ...previewEnv,
  };
  if (!previewEnv.TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS) {
    delete merged.TEAMHUB_DOCUMENT_PREVIEW_HTTP_ADDRESS;
  }
  return {
    env: merged,
    previewOrigin: previewEnv.TEAMHUB_DOCUMENT_PREVIEW_PUBLIC_ORIGIN,
  };
}
