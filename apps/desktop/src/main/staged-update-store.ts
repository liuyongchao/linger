import { createHash, randomUUID } from "node:crypto";
import { createReadStream } from "node:fs";
import {
  lstat,
  mkdir,
  readFile,
  readdir,
  rm,
  writeFile,
} from "node:fs/promises";
import path from "node:path";
import type { Readable } from "node:stream";

import { renameRetrying } from "@linger/local-installation/fs-retry";

import type { Logger } from "./log.js";
import { UpdateError } from "./update-download.js";
import { compareVersions, type UpdatePackage } from "./update-manifest.js";

export const STAGED_METADATA_FILE = "staged-update.json";
export const STAGED_PREFIX = ".Linger-update-";
export const WINDOWS_RM_RETRY = { maxRetries: 10, retryDelay: 200 } as const;

export type StagedUpdateInstallTarget =
  | { readonly kind: "app-bundle"; readonly appBundle: string }
  | { readonly kind: "windows-setup"; readonly installDir?: string }
  | { readonly kind: "download" };

export type StagedUpdate =
  | {
      readonly mode: "app-bundle";
      readonly path: string;
      readonly version: string;
      readonly pkg: UpdatePackage;
    }
  | {
      readonly mode: "windows-archive";
      readonly path: string;
      readonly installDir: string;
      readonly version: string;
      readonly pkg: UpdatePackage;
    }
  | {
      readonly mode: "windows-setup";
      readonly path: string;
      readonly version: string;
      readonly pkg: UpdatePackage;
    };

export interface PersistedStagedUpdate {
  readonly schema: 1;
  readonly mode: StagedUpdate["mode"];
  readonly version: string;
  readonly path: string;
  readonly targetBundle?: string;
  readonly installDir?: string;
  readonly pkg: UpdatePackage;
}

const STAGED_METADATA_SCHEMA = 1;
const STAGED_METADATA_MAX_BYTES = 64 * 1024;
const SHA256_HEX_RE = /^[0-9a-f]{64}$/;

export function rmOptionsForPlatform(
  platform: string,
  recursive = false,
): {
  readonly force: true;
  readonly recursive?: true;
  readonly maxRetries?: number;
  readonly retryDelay?: number;
} {
  return {
    force: true,
    ...(recursive ? { recursive: true } : {}),
    ...(platform === "win32" ? WINDOWS_RM_RETRY : {}),
  };
}

export function normalizeCleanupPath(platform: string, target: string): string {
  const resolved = path.resolve(target);
  return platform === "win32" ? resolved.toLowerCase() : resolved;
}

export function stagedRootPath(staged: StagedUpdate): string {
  return staged.mode === "windows-setup"
    ? staged.path
    : path.dirname(staged.path);
}

export function stagedMetadataPath(downloadDirectory: string): string {
  return path.join(downloadDirectory, STAGED_METADATA_FILE);
}

export async function verifyPackageStream(
  source: Readable,
  pkg: UpdatePackage,
): Promise<void> {
  const hash = createHash("sha256");
  let received = 0;
  for await (const chunk of source) {
    const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk);
    received += buf.length;
    if (received > pkg.size)
      throw new UpdateError("Update package is larger than announced");
    hash.update(buf);
  }
  if (received !== pkg.size || hash.digest("hex") !== pkg.sha256)
    throw new UpdateError("Update package does not match its checksum");
}

export async function verifyStagedWindowsApp(appDir: string): Promise<void> {
  const resourcesDir = path.join(appDir, "resources");
  const computerDir = path.join(resourcesDir, "computer");
  const exePath = path.join(appDir, "Linger.exe");
  const helperPath = path.join(computerDir, "linger-computer-daemon.exe");
  const [appStat, resStat, compStat, exeStat, helperStat] = await Promise.all([
    lstat(appDir).catch(() => undefined),
    lstat(resourcesDir).catch(() => undefined),
    lstat(computerDir).catch(() => undefined),
    lstat(exePath).catch(() => undefined),
    lstat(helperPath).catch(() => undefined),
  ]);
  if (!appStat?.isDirectory())
    throw new UpdateError("Update package has no Linger folder");
  if (!resStat?.isDirectory() || !compStat?.isDirectory())
    throw new UpdateError("Update package has an invalid helper directory");
  if (!exeStat?.isFile())
    throw new UpdateError("Update package has no Linger.exe");
  if (!helperStat?.isFile())
    throw new UpdateError("Update package has no update helper");
}

export async function clearStagedMetadata(options: {
  readonly downloadDirectory: string;
  readonly platform: string;
}): Promise<void> {
  await rm(
    stagedMetadataPath(options.downloadDirectory),
    rmOptionsForPlatform(options.platform),
  ).catch(() => undefined);
}

export async function writeStagedMetadata(options: {
  readonly downloadDirectory: string;
  readonly platform: string;
  readonly staged: StagedUpdate;
  readonly targetBundle?: string;
  readonly isCurrent: () => boolean;
  readonly trackActivePath: (target: string) => () => void;
  readonly log?: Logger;
}): Promise<void> {
  const { downloadDirectory, platform, staged } = options;
  const metadataPath = stagedMetadataPath(downloadDirectory);
  const tmpPath = path.join(
    downloadDirectory,
    `.${STAGED_METADATA_FILE}.${randomUUID()}.tmp`,
  );
  const untrackTmp = options.trackActivePath(tmpPath);
  const payload: PersistedStagedUpdate = {
    schema: STAGED_METADATA_SCHEMA,
    mode: staged.mode,
    version: staged.version,
    path: staged.path,
    ...(staged.mode === "app-bundle" && options.targetBundle
      ? { targetBundle: options.targetBundle }
      : {}),
    ...(staged.mode === "windows-archive"
      ? { installDir: staged.installDir }
      : {}),
    pkg: staged.pkg,
  };
  try {
    await mkdir(downloadDirectory, { recursive: true, mode: 0o700 });
    await writeFile(tmpPath, `${JSON.stringify(payload, null, 2)}\n`, {
      mode: 0o600,
    });
    if (!options.isCurrent()) {
      await rm(tmpPath, rmOptionsForPlatform(platform)).catch(() => undefined);
      return;
    }
    await renameRetrying(tmpPath, metadataPath, {
      platform: platform as NodeJS.Platform,
    });
    if (!options.isCurrent()) {
      await clearStagedMetadata({ downloadDirectory, platform });
    }
  } catch (error) {
    await rm(tmpPath, rmOptionsForPlatform(platform)).catch(() => undefined);
    options.log?.warn("update.staged_metadata_write_failed", {
      version: staged.version,
      error: String(error),
    });
    throw error instanceof UpdateError
      ? error
      : new UpdateError(
          `Couldn't persist staged update metadata: ${String(error)}`,
        );
  } finally {
    untrackTmp();
  }
}

export function parsePersistedStagedUpdate(options: {
  readonly raw: unknown;
  readonly currentVersion: string;
  readonly downloadDirectory: string;
  readonly platform: string;
  readonly install: StagedUpdateInstallTarget;
}): StagedUpdate | undefined {
  const { raw, currentVersion, downloadDirectory, platform, install } = options;
  if (!raw || typeof raw !== "object") return undefined;
  const record = raw as Record<string, unknown>;
  if (record.schema !== STAGED_METADATA_SCHEMA) return undefined;
  const mode = record.mode;
  const version = record.version;
  const stagedPath = record.path;
  const pkgRaw = record.pkg;
  if (
    typeof version !== "string" ||
    typeof stagedPath !== "string" ||
    !stagedPath ||
    !pkgRaw ||
    typeof pkgRaw !== "object"
  ) {
    return undefined;
  }
  try {
    if (compareVersions(version, currentVersion) <= 0) {
      return undefined;
    }
  } catch {
    return undefined;
  }
  const pkgRecord = pkgRaw as Record<string, unknown>;
  if (
    typeof pkgRecord.file !== "string" ||
    !pkgRecord.file ||
    typeof pkgRecord.sha256 !== "string" ||
    !SHA256_HEX_RE.test(pkgRecord.sha256) ||
    typeof pkgRecord.size !== "number" ||
    !Number.isSafeInteger(pkgRecord.size) ||
    pkgRecord.size <= 0
  ) {
    return undefined;
  }
  const pkg: UpdatePackage = {
    file: pkgRecord.file,
    sha256: pkgRecord.sha256,
    size: pkgRecord.size,
  };
  const isWindows = platform === "win32";
  const expectedWrapper = isWindows
    ? `${STAGED_PREFIX}${version}`.toLowerCase()
    : `${STAGED_PREFIX}${version}`;
  const matchesStagedWrapper = (dirName: string): boolean =>
    (isWindows ? dirName.toLowerCase() : dirName) === expectedWrapper;
  const normalizedDownloadDir = normalizeCleanupPath(
    platform,
    downloadDirectory,
  );
  if (!path.isAbsolute(stagedPath)) return undefined;
  const resolvedStagedPath = path.resolve(stagedPath);

  if (mode === "app-bundle") {
    if (install.kind !== "app-bundle") return undefined;
    if (
      typeof record.targetBundle !== "string" ||
      normalizeCleanupPath(platform, record.targetBundle) !==
        normalizeCleanupPath(platform, install.appBundle)
    ) {
      return undefined;
    }
    if (path.basename(resolvedStagedPath) !== path.basename(install.appBundle))
      return undefined;
    const wrapper = path.dirname(resolvedStagedPath);
    if (!matchesStagedWrapper(path.basename(wrapper))) return undefined;
    const wrapperParent = normalizeCleanupPath(platform, path.dirname(wrapper));
    const bundleParent = normalizeCleanupPath(
      platform,
      path.dirname(install.appBundle),
    );
    if (
      wrapperParent !== normalizedDownloadDir &&
      wrapperParent !== bundleParent
    ) {
      return undefined;
    }
    return { mode: "app-bundle", path: resolvedStagedPath, version, pkg };
  }

  if (mode === "windows-archive") {
    if (install.kind !== "windows-setup" || !install.installDir)
      return undefined;
    if (
      typeof record.installDir !== "string" ||
      normalizeCleanupPath(platform, record.installDir) !==
        normalizeCleanupPath(platform, install.installDir)
    ) {
      return undefined;
    }
    if (path.basename(resolvedStagedPath).toLowerCase() !== "linger")
      return undefined;
    const wrapper = path.dirname(resolvedStagedPath);
    if (!matchesStagedWrapper(path.basename(wrapper))) return undefined;
    const wrapperParent = normalizeCleanupPath(platform, path.dirname(wrapper));
    const installParent = normalizeCleanupPath(
      platform,
      path.dirname(install.installDir),
    );
    if (wrapperParent !== installParent) return undefined;
    return {
      mode: "windows-archive",
      path: resolvedStagedPath,
      installDir: install.installDir,
      version,
      pkg,
    };
  }

  if (mode === "windows-setup") {
    if (install.kind !== "windows-setup") return undefined;
    if (
      normalizeCleanupPath(platform, path.dirname(resolvedStagedPath)) !==
      normalizedDownloadDir
    ) {
      return undefined;
    }
    if (path.basename(resolvedStagedPath) === STAGED_METADATA_FILE)
      return undefined;
    return { mode: "windows-setup", path: resolvedStagedPath, version, pkg };
  }

  return undefined;
}

export async function verifyRestoredStagedUpdate(
  staged: StagedUpdate,
): Promise<boolean> {
  if (staged.mode === "app-bundle") {
    const wrapper = path.dirname(staged.path);
    const [wrapperStat, appStat] = await Promise.all([
      lstat(wrapper).catch(() => undefined),
      lstat(staged.path).catch(() => undefined),
    ]);
    if (!wrapperStat?.isDirectory() || !appStat?.isDirectory()) return false;
    const entries = await readdir(staged.path).catch(() => undefined);
    return Array.isArray(entries) && entries.length > 0;
  }
  if (staged.mode === "windows-archive") {
    const wrapper = path.dirname(staged.path);
    const wrapperStat = await lstat(wrapper).catch(() => undefined);
    if (!wrapperStat?.isDirectory()) return false;
    try {
      await verifyStagedWindowsApp(staged.path);
      return true;
    } catch {
      return false;
    }
  }
  const fileStat = await lstat(staged.path).catch(() => undefined);
  if (!fileStat?.isFile() || fileStat.size !== staged.pkg.size) return false;
  try {
    await verifyPackageStream(createReadStream(staged.path), staged.pkg);
    return true;
  } catch {
    return false;
  }
}

export async function restorePersistedStagedUpdate(options: {
  readonly currentVersion: string;
  readonly downloadDirectory: string;
  readonly platform: string;
  readonly install: StagedUpdateInstallTarget | undefined;
  readonly log?: Logger;
}): Promise<StagedUpdate | undefined> {
  const { currentVersion, downloadDirectory, platform, install, log } = options;
  if (!install || install.kind === "download") return undefined;
  const metadataPath = stagedMetadataPath(downloadDirectory);
  const metaStat = await lstat(metadataPath).catch(() => undefined);
  if (!metaStat) return undefined;
  const discard = async (reason: string): Promise<undefined> => {
    log?.info("update.staged_restore_discarded", { reason });
    await clearStagedMetadata({ downloadDirectory, platform });
    return undefined;
  };
  if (!metaStat.isFile() || metaStat.size > STAGED_METADATA_MAX_BYTES) {
    return discard("invalid_metadata_file");
  }
  let raw: unknown;
  try {
    raw = JSON.parse(await readFile(metadataPath, "utf8"));
  } catch {
    return discard("corrupt_metadata_json");
  }
  const parsed = parsePersistedStagedUpdate({
    raw,
    currentVersion,
    downloadDirectory,
    platform,
    install,
  });
  if (!parsed) {
    return discard("metadata_mismatch_or_obsolete");
  }
  if (!(await verifyRestoredStagedUpdate(parsed))) {
    return discard("staged_artifact_invalid");
  }
  log?.info("update.staged_restored", {
    version: parsed.version,
    mode: parsed.mode,
  });
  return parsed;
}
