import { execFile, spawn as spawnProcess } from "node:child_process";
import { randomUUID } from "node:crypto";
import { constants, createReadStream } from "node:fs";
import {
  access,
  copyFile,
  cp,
  lstat,
  mkdir,
  readdir,
  rename,
  rm,
  stat,
  writeFile,
} from "node:fs/promises";
import path from "node:path";
import { promisify } from "node:util";

import type { ComputerDaemonModule } from "./computer-daemon.js";
import { allowLoopbackUpdateFeed, configuredUpdateFeedUrl } from "./config.js";
import { unpackArchive } from "./local-server.js";
import type { Module, ModuleContext } from "./modules.js";
import {
  applyWaitingStagedUpdateOnQuit,
  waitingApplyVersionForStaged,
  type QuitApplyResult,
} from "./quit-update-apply.js";
import {
  STAGED_METADATA_FILE,
  STAGED_PREFIX,
  clearStagedMetadata,
  normalizeCleanupPath,
  restorePersistedStagedUpdate,
  rmOptionsForPlatform,
  stagedMetadataPath,
  stagedRootPath,
  verifyPackageStream,
  verifyStagedWindowsApp,
  writeStagedMetadata,
  type StagedUpdate,
} from "./staged-update-store.js";
import {
  UpdateError,
  RequiredKitUpdateError,
  downloadUpdatePackage,
  partFilePath,
  type ShellDownloadProgress,
} from "./update-download.js";
import {
  classifyUpdateError,
  wrapFetchError,
  type UpdateFailureCode,
  type UpdateFailurePhase,
} from "./update-error.js";
import { updateFetch } from "./update-fetch.js";
import {
  DEFAULT_FEED_URL,
  ManifestError,
  UPDATE_PUBLIC_KEY,
  archivePackageFor,
  compareVersions,
  feedUrls,
  isAllowedUpdateFeedUrl,
  packageFor,
  packageUrl,
  releasePageUrl,
  shellArchivePackageFor,
  shellPackageFor,
  verifyManifest,
  type AppManifestV3,
  type UpdatePackage,
} from "./update-manifest.js";

export type UpdateState =
  | { readonly kind: "idle" }
  | { readonly kind: "checking" }
  | { readonly kind: "downloading"; readonly version: string }
  | { readonly kind: "ready"; readonly version: string }
  // Restart was chosen while tasks ran; it happens once they finish.
  | { readonly kind: "waiting"; readonly version: string }
  | { readonly kind: "installing"; readonly version: string }
  // A newer release this installation cannot apply itself; `url` is its
  // release page.
  | {
      readonly kind: "available";
      readonly version: string;
      readonly url: string;
    }
  | {
      readonly kind: "failed";
      readonly error: string;
      readonly phase?: UpdateFailurePhase;
      readonly errorCode?: UpdateFailureCode;
    };

export type AnnouncedUpdate = Extract<
  UpdateState,
  { kind: "ready" | "available" }
>;

export { UpdateError, type ShellDownloadProgress };

// How this installation takes a newer release.
export type UpdateInstall =
  // macOS: the installed Linger.app, swapped for the release's app archive.
  | { readonly kind: "app-bundle"; readonly appBundle: string }
  // Windows, installed by the setup program: background-extracts the portable
  // archive into a sibling directory when available, falling back to running
  // the setup program silently over the installation.
  | { readonly kind: "windows-setup"; readonly installDir?: string }
  // Linux and the portable Windows folder: the person downloads the release.
  | { readonly kind: "download" };

export interface UpdaterOptions {
  readonly version: string;
  readonly platform: string;
  readonly arch: string;
  // Without one (development) the updater asks no feed.
  readonly install: UpdateInstall | undefined;
  // Downloads and macOS update stages and replaced bundles live here until cleaned up.
  readonly downloadDirectory: string;
  // Directory where Windows apply helper logs are preserved across restarts
  // (e.g. <userData>/logs for DiagnosticsModule).
  readonly logDirectory: string;
  // Stops modules, including the daemon, and relaunches the app from
  // the app bundle, which by then holds the new version and its daemon.
  // On macOS, callers cold-launch the bundle through LaunchServices after this
  // process exits so macOS assigns a fresh TCC context to the new binary.
  readonly restart: () => Promise<void>;
  // Stops modules and quits without relaunching: the setup program, already
  // running, replaces the files and starts the new version.
  readonly quit: () => Promise<void>;
  readonly openExternal: (url: string) => Promise<void>;
  // Tells the person once per version that an update is ready or available.
  readonly announce?: (state: AnnouncedUpdate) => void;
  // Pre-stages update runtime assets (such as localmodelsTool) from an
  // unpacked bundle before announcing the update ready; only an unmet local inference prerequisite blocks ready.
  readonly prepareUpdate?: (
    stagedPath: string,
    signal: AbortSignal,
  ) => Promise<void>;
  // Defaults to updateFetch, not the global fetch.
  readonly fetch?: (url: URL, init?: RequestInit) => Promise<Response>;
  // Unpacks the archive into `directory`: on macOS the staging folder holding
  // the app bundle, on Windows the staged app folder itself.
  readonly extract?: (archive: string, directory: string) => Promise<void>;
  readonly spawn?: SpawnSetup;
  readonly publicKey?: string;
  readonly checkDelayMs?: number;
  readonly checkIntervalMs?: number;
  readonly retryDelayMs?: number;
  readonly cleanupDelayMs?: number;
  readonly spawnRetryDelayMs?: number;
  readonly downloadMaxAttempts?: number;
  readonly downloadRetryDelayMs?: number;
  // When true, BundleUpdaterModule is the single decision source via signed
  // Schema 3 `app-manifest.json`; background Shell polling skips independent
  // `manifest.json` checks so compatible shells never trigger full downloads.
  readonly isManagedByBundleUpdater?: () => Promise<boolean> | boolean;
}

export interface SetupProcess {
  once(event: "spawn", listener: () => void): unknown;
  once(event: "error", listener: (error: Error) => void): unknown;
  unref(): void;
}
export type SpawnSetup = (
  file: string,
  args: readonly string[],
  options: {
    detached: true;
    stdio: "ignore";
    windowsHide?: boolean;
    cwd?: string;
  },
) => SetupProcess;

// installer.nsi: /update shows only its progress page and the questions about
// a locked file, then closes; /relaunch starts Linger after.
export const SETUP_ARGS = ["/update", "/relaunch"] as const;

export { STAGED_METADATA_FILE, type QuitApplyResult };

const CHECK_DELAY_MS = 60_000;
const CHECK_INTERVAL_MS = 60 * 60_000;
// A dropped connection should not cost a whole check interval.
const RETRY_DELAY_MS = 5 * 60_000;
const CLEANUP_DELAY_MS = 60_000;
const POST_BUSY_CLEANUP_DELAY_MS = 5_000;
const OLD_PREFIX = ".Linger-old-";
const WINDOWS_APPLY_COMMAND = "apply-windows-update";
const SPAWN_RETRY_CODES = new Set(["EBUSY", "EPERM", "EACCES"]);
const SPAWN_MAX_ATTEMPTS = 10;
const SPAWN_RETRY_DELAY_MS = 200;
const PROGRESS_THROTTLE_MS = 200;

const run = promisify(execFile);

// /usr/bin/tar keeps the symlinks and code signatures inside the bundle.
const untar = async (archive: string, directory: string): Promise<void> => {
  await run("/usr/bin/tar", ["-xzf", archive, "-C", directory]);
};

// The portable zip holds one top-level Linger folder; unpackArchive strips
// it and falls back to the built-in extractor where tar.exe cannot read it.
const unpackWindowsApp = (
  archive: string,
  directory: string,
  platform: string,
): Promise<void> =>
  unpackArchive(archive, directory, new AbortController().signal, {
    platform: platform as NodeJS.Platform,
  });

function isExdev(error: unknown): boolean {
  return (error as NodeJS.ErrnoException | undefined)?.code === "EXDEV";
}

function isPermissionDenied(error: unknown): boolean {
  const code = (error as NodeJS.ErrnoException | undefined)?.code;
  return code === "EACCES" || code === "EPERM";
}

// Self-update without Squirrel: a signed manifest in the newest GitHub
// Release (or a feed with the same layout), a sha256-checked package from
// that same release, and an install that waits for running tasks. Sign-in and
// the computer identity live outside the installed app, so they carry over.
function resolveShellReleasePageUrl(
  selectedPkgUrl: string | undefined,
  feed: string,
  shellVersion: string,
  releaseNotesUrl?: string,
): string {
  if (selectedPkgUrl) {
    try {
      const parsed = new URL(selectedPkgUrl);
      const match = /^(.*\/releases)\/download\/([^/]+)\/[^/]+$/.exec(
        parsed.pathname,
      );
      if (match) {
        return `${parsed.origin}${match[1]}/tag/${match[2]}`;
      }
    } catch {
      // Fall back to explicit releaseNotesUrl or feed release page.
    }
  }
  return releaseNotesUrl ?? releasePageUrl(feed, shellVersion);
}

export class UpdaterModule implements Module {
  readonly name = "Updater";
  readonly dependsOn = ["Config", "ComputerDaemon"];
  readonly #options: UpdaterOptions;
  #ctx: ModuleContext | undefined;
  #state: UpdateState = { kind: "idle" };
  // The unpacked app bundle (macOS), unpacked portable folder (Windows
  // archive), or downloaded setup program (Windows fallback).
  #staged: StagedUpdate | undefined;
  #timer: NodeJS.Timeout | undefined;
  #cleanupTimer: NodeJS.Timeout | undefined;
  #cleanupOnce: Promise<void> | undefined;
  #cleanupRunning = false;
  #restorePromise: Promise<void> | undefined;
  #checking: Promise<void> | undefined;
  #activeCheckBackground = false;
  #manualPromotionSeq = 0;
  #downloadAbort: AbortController | undefined;
  #prepareAbort: AbortController | undefined;
  #downloadProgress: ShellDownloadProgress | undefined;
  #lastProgressEmitAt = 0;
  #lastProgressPercent = -1;
  #generation = 0;
  #consecutiveCheckFailures = 0;
  #lastCheckFailure: string | undefined;
  #suppressedCheckFailures = 0;
  readonly #activePaths = new Set<string>();
  readonly #announced = new Set<string>();
  readonly #unsubscribe: (() => void)[] = [];

  constructor(options: UpdaterOptions) {
    this.#options = options;
  }

  async start(ctx: ModuleContext): Promise<void> {
    this.#ctx = ctx;
    const generation = ++this.#generation;
    clearTimeout(this.#timer);
    this.#timer = undefined;
    clearTimeout(this.#cleanupTimer);
    this.#cleanupTimer = undefined;
    this.#checking = undefined;
    if (this.#state.kind === "checking" || this.#state.kind === "downloading") {
      this.#state = this.#staged
        ? { kind: "ready", version: this.#staged.version }
        : { kind: "idle" };
    }
    if (!this.#cleanupRunning) this.#cleanupOnce = undefined;
    for (const off of this.#unsubscribe.splice(0)) off();
    if (!this.#options.install) return;
    if (!this.#staged && this.#state.kind === "idle") {
      const restore = this.#restoreStaged(generation);
      this.#restorePromise = restore;
      try {
        await restore;
      } finally {
        if (this.#restorePromise === restore) this.#restorePromise = undefined;
      }
      if (this.#generation !== generation) return;
    }
    const fallbackDelay = Math.max(
      0,
      this.#options.cleanupDelayMs ?? CLEANUP_DELAY_MS,
    );
    this.#scheduleCleanup(generation, fallbackDelay);
    this.#unsubscribe.push(
      ctx.bus.on("local-server.busy", (busy) => {
        if (this.#generation !== generation || this.#cleanupOnce) return;
        if (busy) {
          clearTimeout(this.#cleanupTimer);
          this.#cleanupTimer = undefined;
          return;
        }
        this.#scheduleCleanup(
          generation,
          Math.min(POST_BUSY_CLEANUP_DELAY_MS, fallbackDelay),
        );
      }),
    );
    const schedule = (delay: number): void => {
      if (this.#generation !== generation) return;
      this.#timer = setTimeout(() => {
        if (this.#generation !== generation) return;
        void this.#runScheduledCheck(generation).finally(() => {
          if (this.#generation !== generation) return;
          schedule(
            this.#state.kind === "failed" || this.#consecutiveCheckFailures > 0
              ? this.#nextRetryDelayMs()
              : (this.#options.checkIntervalMs ?? CHECK_INTERVAL_MS),
          );
        });
      }, delay);
      this.#timer.unref?.();
    };
    schedule(this.#options.checkDelayMs ?? CHECK_DELAY_MS);
  }

  async #runScheduledCheck(generation: number): Promise<void> {
    if (this.#options.isManagedByBundleUpdater) {
      const managed = await Promise.resolve(
        this.#options.isManagedByBundleUpdater(),
      ).catch(() => false);
      if (this.#generation !== generation || managed) return;
    }
    await this.#runCheck(true);
  }

  // Stops timers, background downloads, and runtime.activity listeners at the
  // start of `before-quit` so tasks finishing during shutdown cannot race
  // `applyWaitingOnQuit()` by triggering an automatic restart-install.
  prepareQuit(): void {
    this.#generation += 1;
    clearTimeout(this.#timer);
    this.#timer = undefined;
    clearTimeout(this.#cleanupTimer);
    this.#cleanupTimer = undefined;
    this.#downloadAbort?.abort();
    this.#downloadAbort = undefined;
    this.#checking = undefined;
    this.#activeCheckBackground = false;
    this.#downloadProgress = undefined;
    this.#prepareAbort?.abort();
    this.#prepareAbort = undefined;
    for (const off of this.#unsubscribe.splice(0)) off();
  }

  async stop(): Promise<void> {
    this.prepareQuit();
  }

  state(): UpdateState {
    return this.#state;
  }

  lastCheckFailed(): boolean {
    return this.#consecutiveCheckFailures > 0;
  }

  /**
   * Promotes an already in-flight background check to manual so a caller that
   * joined after delegation started surfaces check failures instead of staying
   * silent.
   */
  promoteActiveCheck(): void {
    this.#manualPromotionSeq += 1;
    if (this.#checking && this.#activeCheckBackground) {
      this.#activeCheckBackground = false;
    }
  }

  canSelfUpdate(): boolean {
    return (
      this.#options.install?.kind === "app-bundle" ||
      this.#options.install?.kind === "windows-setup"
    );
  }

  downloadProgress(): ShellDownloadProgress | undefined {
    return this.#downloadProgress;
  }

  // Fetches and verifies the manifest, then downloads a newer package. Only
  // one check runs at a time. When an update is already staged (`ready`), a
  // background re-check still inspects the feed so users who delay restarting
  // jump straight to the newest release without losing the staged build.
  check(options?: { readonly background?: boolean }): Promise<void> {
    return this.#runCheck(options?.background ?? false);
  }

  // Downloads and stages (or marks available for download-only installs) a
  // full Shell package directly from a verified Schema 3 `app-manifest.json`
  // `shell` block when `BundleUpdaterModule` decides a Shell upgrade is needed.
  async applyVerifiedShell(
    shell: NonNullable<AppManifestV3["shell"]>,
    options: {
      readonly releaseNotesUrl?: string;
      readonly background?: boolean;
    } = {},
  ): Promise<void> {
    if (!this.#options.install) return;
    const generation = this.#generation;
    const promotionSeqAtEntry = this.#manualPromotionSeq;
    while (this.#checking) {
      const pending = this.#checking;
      await pending;
      if (this.#generation !== generation) return;
      const current = this.#state;
      if (
        (current.kind === "ready" ||
          current.kind === "waiting" ||
          current.kind === "installing" ||
          current.kind === "available") &&
        compareVersions(current.version, shell.version) >= 0
      ) {
        return;
      }
      if (this.#checking === pending) break;
    }
    const isBackground =
      (options.background ?? false) &&
      this.#manualPromotionSeq === promotionSeqAtEntry;
    return this.#enqueueCheck(isBackground, () =>
      this.#runSingleCheck(isBackground, async (scope) => {
        const { feed, install } = scope;
        const pkg = shellPackageFor(
          shell,
          this.#options.platform,
          this.#options.arch,
        );
        const archivePkg =
          install.kind === "windows-setup" && install.installDir
            ? shellArchivePackageFor(
                shell,
                this.#options.platform,
                this.#options.arch,
              )
            : undefined;
        const selectedPkg = archivePkg ?? pkg;
        const allowLoopback = allowLoopbackUpdateFeed();
        const downloadUrls: URL[] = [];
        if (selectedPkg) {
          for (const rawUrl of [
            selectedPkg.url,
            ...(selectedPkg.mirrors ?? []),
          ]) {
            const parsed = new URL(rawUrl);
            if (!isAllowedUpdateFeedUrl(parsed, { allowLoopback })) {
              throw new UpdateError("The update package URL must use https");
            }
            downloadUrls.push(parsed);
          }
        }
        await this.#applyResolvedPackage({
          ...scope,
          version: shell.version,
          selectedPkg: selectedPkg
            ? {
                file: selectedPkg.file,
                sha256: selectedPkg.sha256,
                size: selectedPkg.size,
              }
            : undefined,
          useWindowsArchive: Boolean(
            archivePkg &&
            install.kind === "windows-setup" &&
            install.installDir,
          ),
          downloadUrls,
          releasePage: resolveShellReleasePageUrl(
            selectedPkg?.url,
            feed,
            shell.version,
            options.releaseNotesUrl,
          ),
        });
      }),
    );
  }

  #runCheck(background: boolean): Promise<void> {
    return this.#enqueueCheck(background, () =>
      this.#runSingleCheck(background, async (scope) => {
        const {
          ctx,
          feed,
          install,
          downloadAbort,
          keepPriorReady,
          checkStopped,
          priorStagedRef,
        } = scope;
        const allowLoopback = allowLoopbackUpdateFeed();
        if (!isAllowedUpdateFeedUrl(new URL(feed), { allowLoopback })) {
          throw new UpdateError("The update feed must use https");
        }
        const urls = feedUrls(feed);
        const [bytes, signature] = await Promise.all([
          this.#get(urls.manifest, downloadAbort.signal),
          this.#get(urls.signature, downloadAbort.signal),
        ]);
        if (checkStopped()) return;
        // The newest release was published without a manifest: nothing to
        // offer until one is. Keep an already verified staged update intact so
        // a transient upload gap does not discard a ready restart.
        if (!bytes || !signature) {
          this.#clearCheckFailures();
          ctx.log.info("update.no_manifest", { feed });
          if (
            keepPriorReady() &&
            (await this.#stagedExists(priorStagedRef.current!))
          ) {
            return;
          }
          if (checkStopped()) return;
          const hadStaged = this.#staged !== undefined;
          this.#staged = undefined;
          if (hadStaged) await this.#clearStagedMetadata();
          this.#setState({ kind: "idle" });
          return;
        }
        const manifest = verifyManifest(
          bytes,
          signature.toString("utf8"),
          this.#options.publicKey ?? UPDATE_PUBLIC_KEY,
        );
        const pkg = packageFor(
          manifest,
          this.#options.platform,
          this.#options.arch,
        );
        const archivePkg =
          install.kind === "windows-setup" && install.installDir
            ? archivePackageFor(
                manifest,
                this.#options.platform,
                this.#options.arch,
              )
            : undefined;
        const selectedPkg = archivePkg ?? pkg;
        await this.#applyResolvedPackage({
          ...scope,
          version: manifest.version,
          selectedPkg,
          useWindowsArchive: Boolean(
            archivePkg &&
            install.kind === "windows-setup" &&
            install.installDir,
          ),
          downloadUrls: selectedPkg
            ? [packageUrl(feed, manifest.version, selectedPkg.file)]
            : [],
          releasePage: releasePageUrl(feed, manifest.version),
        });
      }),
    );
  }

  #enqueueCheck(background: boolean, run: () => Promise<void>): Promise<void> {
    if (!this.#options.install) return Promise.resolve();
    if (this.#checking) {
      if (!background && this.#activeCheckBackground) {
        this.#activeCheckBackground = false;
      }
      return this.#checking;
    }
    const generation = this.#generation;
    const runAfterRestore = async (): Promise<void> => {
      if (this.#restorePromise) {
        await this.#restorePromise;
        if (this.#generation !== generation) return;
      }
      const state = this.#state;
      const settled =
        state.kind === "idle" ||
        state.kind === "failed" ||
        state.kind === "available" ||
        state.kind === "ready";
      if (!settled) return;
      await run();
    };
    const state = this.#state;
    const settled =
      state.kind === "idle" ||
      state.kind === "failed" ||
      state.kind === "available" ||
      state.kind === "ready";
    if (!this.#restorePromise && !settled) return Promise.resolve();
    this.#activeCheckBackground = background;
    const checking = runAfterRestore();
    this.#checking = checking;
    void checking.finally(() => {
      if (this.#checking === checking) {
        this.#checking = undefined;
        this.#activeCheckBackground = false;
      }
    });
    return checking;
  }

  // Clears a prior check/download failure once a coordinated V2 check succeeds
  // with a compatible manifest (never discards an active or ready shell update).
  clearFailure(): void {
    if (this.#state.kind !== "failed") return;
    this.#clearCheckFailures();
    this.#setState({ kind: "idle" });
  }

  // Opens the Shell download page for `minShellVersion` when the V2
  // BundleUpdater reports a newer Shell is required and the Shell updater
  // does not yet have an actionable installer available/staged.
  async openDownloadPage(minShellVersion: string): Promise<void> {
    const feed =
      configuredUpdateFeedUrl(this.#ctx?.config.get() ?? {}) ??
      DEFAULT_FEED_URL;
    await this.#options.openExternal(releasePageUrl(feed, minShellVersion));
  }

  // "Restart to Update" or "Download". With tasks running, the restart
  // waits for them.
  async install(): Promise<void> {
    const state = this.#state;
    if (state.kind === "available") {
      await this.#options.openExternal(state.url);
      return;
    }
    if (state.kind !== "ready" && state.kind !== "waiting") return;
    const runtime = this.#ctx!.get<ComputerDaemonModule>("ComputerDaemon");
    if (runtime.running() > 0) {
      if (state.kind === "waiting") return;
      this.#downloadAbort?.abort();
      this.#prepareAbort?.abort();
      this.#setState({ kind: "waiting", version: state.version });
      const off = this.#ctx!.bus.on("runtime.activity", (running) => {
        if (running !== 0) return;
        off();
        void this.install();
      });
      this.#unsubscribe.push(off);
      return;
    }
    this.#downloadAbort?.abort();
    this.#prepareAbort?.abort();
    this.#setState({ kind: "installing", version: state.version });
    this.#ctx!.log.info("update.installing", { version: state.version });
    try {
      if (this.#staged?.mode === "windows-archive") {
        await this.#runWindowsArchiveApply();
        await this.#options.quit();
      } else if (this.#options.install?.kind === "windows-setup") {
        await this.#runSetup();
        await this.#options.quit();
      } else {
        await this.#swap();
        await this.#options.restart();
      }
    } catch (error) {
      this.#fail("update.install_failed", error);
    }
  }

  waitingApplyVersionOnQuit(): string | undefined {
    return waitingApplyVersionForStaged(this.#state.kind, this.#staged);
  }

  applyWaitingOnQuit(
    options: { readonly relaunch?: boolean } = {},
  ): Promise<QuitApplyResult> {
    return applyWaitingStagedUpdateOnQuit({
      stateKind: this.#state.kind,
      staged: this.#staged,
      ...(options.relaunch !== undefined ? { relaunch: options.relaunch } : {}),
      applyMacBundle: () => this.#swap(),
      applyWindowsArchive: (opts) => this.#runWindowsArchiveApply(opts),
      getCurrentStaged: () => this.#staged,
      setState: (next) => {
        this.#state = next;
      },
      ...(this.#ctx?.log ? { log: this.#ctx.log } : {}),
    });
  }

  async #runSingleCheck(
    background: boolean,
    fn: (scope: {
      readonly generation: number;
      readonly ctx: ModuleContext;
      readonly install: UpdateInstall;
      readonly feed: string;
      readonly priorStagedRef: { current: StagedUpdate | undefined };
      readonly downloadAbort: AbortController;
      readonly installTookOver: () => boolean;
      readonly keepPriorReady: () => boolean;
      readonly checkStopped: () => boolean;
    }) => Promise<void>,
  ): Promise<void> {
    const generation = this.#generation;
    const ctx = this.#ctx!;
    const install = this.#options.install!;
    const feed = configuredUpdateFeedUrl(ctx.config.get()) ?? DEFAULT_FEED_URL;
    const previousState = this.#state;
    const priorStagedRef: { current: StagedUpdate | undefined } = {
      current: this.#state.kind === "ready" ? this.#staged : undefined,
    };
    const installTookOver = (): boolean =>
      priorStagedRef.current !== undefined &&
      (this.#state.kind !== "ready" || this.#staged !== priorStagedRef.current);
    const keepPriorReady = (): boolean =>
      priorStagedRef.current !== undefined &&
      this.#state.kind === "ready" &&
      this.#staged === priorStagedRef.current;
    // Periodic polls keep an available or previously failed state steady
    // instead of flickering through transient `checking` while refreshing.
    const preserveDuringPoll =
      background &&
      (previousState.kind === "available" ||
        previousState.kind === "ready" ||
        previousState.kind === "failed");
    if (!priorStagedRef.current && !preserveDuringPoll) {
      this.#setState({ kind: "checking" });
    }
    this.#downloadAbort?.abort();
    const downloadAbort = new AbortController();
    this.#downloadAbort = downloadAbort;
    const checkStopped = (): boolean =>
      this.#generation !== generation ||
      downloadAbort.signal.aborted ||
      installTookOver();
    try {
      await fn({
        generation,
        ctx,
        install,
        feed,
        priorStagedRef,
        downloadAbort,
        installTookOver,
        keepPriorReady,
        checkStopped,
      });
    } catch (error) {
      if (checkStopped()) return;
      const phase: UpdateFailurePhase =
        this.#state.kind === "downloading" ? "install" : "check";
      this.#failCheck(error, {
        preserveReady: keepPriorReady(),
        silent: this.#activeCheckBackground,
        previousState,
        phase,
      });
    } finally {
      if (this.#downloadAbort === downloadAbort) {
        this.#downloadAbort = undefined;
      }
    }
  }

  async #applyResolvedPackage({
    generation,
    ctx,
    install,
    version,
    selectedPkg,
    useWindowsArchive,
    downloadUrls,
    releasePage,
    priorStagedRef,
    downloadAbort,
    installTookOver,
    checkStopped,
  }: {
    readonly generation: number;
    readonly ctx: ModuleContext;
    readonly install: UpdateInstall;
    readonly version: string;
    readonly selectedPkg: UpdatePackage | undefined;
    readonly useWindowsArchive: boolean;
    readonly downloadUrls: readonly URL[];
    readonly releasePage: string;
    readonly priorStagedRef: { current: StagedUpdate | undefined };
    readonly downloadAbort: AbortController;
    readonly installTookOver: () => boolean;
    readonly checkStopped: () => boolean;
  }): Promise<void> {
    if (priorStagedRef.current) {
      const stillPresent = await this.#stagedExists(priorStagedRef.current);
      if (this.#generation !== generation || installTookOver()) return;
      const versionCmp = compareVersions(
        version,
        priorStagedRef.current.version,
      );
      const digestMatches =
        !selectedPkg ||
        (selectedPkg.sha256 === priorStagedRef.current.pkg.sha256 &&
          selectedPkg.size === priorStagedRef.current.pkg.size);
      if (!stillPresent) {
        this.#staged = undefined;
        priorStagedRef.current = undefined;
        this.#setState({ kind: "checking" });
        await this.#clearStagedMetadata();
        if (this.#generation !== generation) return;
      } else if (
        !selectedPkg ||
        versionCmp < 0 ||
        (versionCmp === 0 && digestMatches)
      ) {
        this.#clearCheckFailures();
        return;
      } else if (versionCmp === 0 && !digestMatches) {
        const mismatched = priorStagedRef.current;
        this.#staged = undefined;
        priorStagedRef.current = undefined;
        this.#setState({ kind: "checking" });
        await this.#clearStagedMetadata();
        await this.#removeStaged(mismatched);
        if (this.#generation !== generation) return;
      }
    }
    const priorStaged = priorStagedRef.current;
    if (compareVersions(version, this.#options.version) <= 0 || !selectedPkg) {
      this.#clearCheckFailures();
      this.#setState({ kind: "idle" });
      return;
    }
    if (install.kind === "download") {
      this.#clearCheckFailures();
      if (
        this.#state.kind === "available" &&
        this.#state.version === version &&
        this.#state.url === releasePage
      ) {
        return;
      }
      ctx.log.info("update.available", { version });
      this.#announce({
        kind: "available",
        version,
        url: releasePage,
      });
      return;
    }
    if (this.#generation !== generation || installTookOver()) return;
    if (install.kind === "app-bundle") {
      await access(path.dirname(install.appBundle), constants.W_OK);
      if (this.#generation !== generation || installTookOver()) return;
    }
    if (!priorStaged) this.#setState({ kind: "downloading", version });
    let file = path.join(this.#options.downloadDirectory, selectedPkg.file);
    if (
      priorStaged &&
      this.#normalizeCleanupPath(file) ===
        this.#normalizeCleanupPath(priorStaged.path)
    ) {
      file = path.join(
        this.#options.downloadDirectory,
        `${version}-${selectedPkg.file}`,
      );
    }
    const partFile = partFilePath(file, selectedPkg);
    const checkActiveUntrackers: (() => void)[] = [];
    const trackCheckPath = (target: string): void => {
      checkActiveUntrackers.push(this.#trackActivePath(target));
    };
    // Protect a matching in-progress .part file across the one-time startup
    // sweep while still letting stale unverified files be cleaned up.
    trackCheckPath(partFile);
    let staged: StagedUpdate | undefined;
    let replaced: StagedUpdate | undefined;
    let committed = false;
    try {
      await this.#runCleanupOnce();
      if (checkStopped()) return;
      trackCheckPath(file);
      let lastDownloadError: unknown;
      let downloaded = false;
      for (const candidateUrl of downloadUrls) {
        try {
          await downloadUpdatePackage({
            url: candidateUrl,
            file,
            partFile,
            pkg: selectedPkg,
            platform: this.#options.platform,
            signal: downloadAbort.signal,
            fetch: this.#options.fetch,
            maxAttempts: this.#options.downloadMaxAttempts,
            retryDelayMs: this.#options.downloadRetryDelayMs,
            rmOptions: this.#rmOptions(),
            onProgress: (bytesDownloaded, bytesTotal, force) =>
              this.#reportDownloadProgress(
                version,
                bytesDownloaded,
                bytesTotal,
                force,
              ),
          });
          downloaded = true;
          break;
        } catch (error) {
          lastDownloadError = error;
          if (checkStopped()) return;
        }
      }
      if (!downloaded) {
        throw lastDownloadError ?? new UpdateError("No update package URL");
      }
      if (checkStopped()) {
        await rm(file, this.#rmOptions()).catch(() => undefined);
        return;
      }
      if (install.kind === "app-bundle") {
        let stagedPath: string;
        try {
          stagedPath = await this.#extract(file, version, trackCheckPath);
        } finally {
          await rm(file, { force: true });
        }
        staged = {
          mode: "app-bundle",
          path: stagedPath,
          version,
          pkg: selectedPkg,
        };
      } else if (
        useWindowsArchive &&
        install.kind === "windows-setup" &&
        install.installDir
      ) {
        let stagedPath: string;
        try {
          stagedPath = await this.#extractWindowsArchive(
            file,
            version,
            install.installDir,
            trackCheckPath,
          );
        } finally {
          await rm(file, this.#rmOptions()).catch((error) => {
            ctx.log.warn("update.cleanup_failed", { error: String(error) });
          });
        }
        staged = {
          mode: "windows-archive",
          path: stagedPath,
          installDir: install.installDir,
          version,
          pkg: selectedPkg,
        };
      } else {
        staged = {
          mode: "windows-setup",
          path: file,
          version,
          pkg: selectedPkg,
        };
      }
      if (this.#generation !== generation || installTookOver()) return;
      if (
        (staged.mode === "app-bundle" || staged.mode === "windows-archive") &&
        this.#options.prepareUpdate
      ) {
        this.#prepareAbort?.abort();
        const prepareAbort = new AbortController();
        this.#prepareAbort = prepareAbort;
        try {
          await this.#options.prepareUpdate(staged.path, prepareAbort.signal);
        } catch (error) {
          if (
            error instanceof RequiredKitUpdateError &&
            !prepareAbort.signal.aborted
          )
            throw error;
          if (!prepareAbort.signal.aborted)
            ctx.log.warn("update.prepare_failed", {
              version,
              error: String(error),
            });
        } finally {
          if (this.#prepareAbort === prepareAbort)
            this.#prepareAbort = undefined;
        }
        if (
          this.#generation !== generation ||
          prepareAbort.signal.aborted ||
          installTookOver()
        )
          return;
      }
      await this.#writeStagedMetadata(
        staged,
        () => this.#generation === generation && !installTookOver(),
      );
      if (this.#generation !== generation || installTookOver()) return;
      replaced = priorStaged;
      this.#staged = staged;
      committed = true;
    } finally {
      if (staged && !committed) {
        await this.#removeStaged(staged, this.#staged);
      }
      for (const untrack of checkActiveUntrackers) untrack();
    }
    if (this.#generation !== generation || this.#staged !== staged) return;
    this.#clearCheckFailures();
    ctx.log.info(
      "update.ready",
      replaced ? { version, replaced_version: replaced.version } : { version },
    );
    this.#announce({ kind: "ready", version });
    if (replaced) {
      await this.#removeStaged(replaced, staged);
    }
  }

  // Follows redirects: GitHub sends release files from another host. The
  // signature and the checksums, not the host, decide what is trusted.
  // Undefined when the file does not exist.
  async #get(url: URL, signal: AbortSignal): Promise<Buffer | undefined> {
    let response: Response;
    try {
      response = await (this.#options.fetch ?? updateFetch)(url, {
        signal,
      });
    } catch (error) {
      throw wrapFetchError(error);
    }
    if (response.status === 404) return undefined;
    if (!response.ok)
      throw new UpdateError(`${url.pathname} returned ${response.status}`, {
        status: response.status,
        failureCode: "server",
      });
    return Buffer.from(await response.arrayBuffer());
  }

  #reportDownloadProgress(
    version: string,
    bytesDownloaded: number,
    bytesTotal: number,
    force: boolean,
  ): void {
    if (
      this.#state.kind !== "downloading" ||
      this.#state.version !== version ||
      bytesTotal <= 0
    ) {
      return;
    }
    const clamped = Math.max(0, Math.min(bytesTotal, bytesDownloaded));
    if (
      !force &&
      this.#downloadProgress?.version === version &&
      this.#downloadProgress.bytesDownloaded === clamped &&
      this.#downloadProgress.bytesTotal === bytesTotal
    ) {
      return;
    }
    this.#downloadProgress = {
      version,
      bytesDownloaded: clamped,
      bytesTotal,
    };
    const now = Date.now();
    const pct = Math.floor((clamped / bytesTotal) * 100);
    if (
      force ||
      clamped >= bytesTotal ||
      now - this.#lastProgressEmitAt >= PROGRESS_THROTTLE_MS ||
      pct > this.#lastProgressPercent
    ) {
      this.#lastProgressEmitAt = now;
      this.#lastProgressPercent = pct;
      this.#ctx?.bus.emit("update.progress");
    }
  }

  // Checks the setup program again, since it waited on disk, then starts it
  // detached so it outlives this app, which it replaces. Keep persisted staged
  // metadata on disk until the new version boots so a failed or canceled setup
  // recovers on next launch without forcing a full re-download.
  async #runSetup(): Promise<void> {
    const staged = this.#staged;
    if (!staged) throw new UpdateError("No update is ready");
    try {
      await verifyPackageStream(createReadStream(staged.path), staged.pkg);
    } catch (error) {
      this.#staged = undefined;
      await this.#clearStagedMetadata();
      throw error;
    }
    const child = (this.#options.spawn ?? (spawnProcess as SpawnSetup))(
      staged.path,
      SETUP_ARGS,
      { detached: true, stdio: "ignore" },
    );
    await new Promise<void>((resolve, reject) => {
      child.once("spawn", resolve);
      child.once("error", reject);
    });
    child.unref();
    this.#staged = undefined;
  }

  // Copies the staged daemon binary outside both installDir and stagedDir so
  // the helper holds no handle inside either directory while swapping them.
  async #runWindowsArchiveApply(
    options: { readonly relaunch?: boolean } = {},
  ): Promise<void> {
    const staged = this.#staged;
    if (staged?.mode !== "windows-archive")
      throw new UpdateError("No update is ready");
    const sourceHelper = path.join(
      staged.path,
      "resources",
      "computer",
      "linger-computer-daemon.exe",
    );
    const nonce = randomUUID();
    const helperPath = path.join(
      this.#options.downloadDirectory,
      `update-helper-${nonce}.exe`,
    );
    const configPath = path.join(
      this.#options.downloadDirectory,
      `update-apply-${nonce}.json`,
    );
    const logDirectory = this.#options.logDirectory;
    const logPath = path.join(
      logDirectory,
      `update-apply-${staged.version}.log`,
    );
    const untrackHelper = this.#trackActivePath(helperPath);
    const untrackConfig = this.#trackActivePath(configPath);
    let spawned = false;
    try {
      await mkdir(this.#options.downloadDirectory, {
        recursive: true,
        mode: 0o700,
      });
      await mkdir(logDirectory, { recursive: true, mode: 0o700 });
      try {
        await verifyStagedWindowsApp(staged.path);
      } catch (error) {
        this.#staged = undefined;
        await this.#clearStagedMetadata();
        throw error;
      }
      await copyFile(sourceHelper, helperPath);
      await writeFile(
        configPath,
        JSON.stringify({
          parentPid: process.pid,
          installDir: staged.installDir,
          stagedDir: staged.path,
          version: staged.version,
          logPath,
          ...(options.relaunch !== undefined
            ? { relaunch: options.relaunch }
            : {}),
        }),
        { mode: 0o600 },
      );
      const spawnFn = this.#options.spawn ?? (spawnProcess as SpawnSetup);
      const retryDelayMs =
        this.#options.spawnRetryDelayMs ?? SPAWN_RETRY_DELAY_MS;
      let child: SetupProcess | undefined;
      for (let attempt = 1; attempt <= SPAWN_MAX_ATTEMPTS; attempt++) {
        try {
          const candidate = spawnFn(
            helperPath,
            [WINDOWS_APPLY_COMMAND, configPath],
            // Windows refuses to rename a directory that is a process's
            // cwd, and Linger.exe usually runs with installDir as its cwd.
            {
              detached: true,
              stdio: "ignore",
              windowsHide: true,
              cwd: this.#options.downloadDirectory,
            },
          );
          await new Promise<void>((resolve, reject) => {
            candidate.once("spawn", resolve);
            candidate.once("error", reject);
          });
          child = candidate;
          break;
        } catch (error) {
          const code = (error as NodeJS.ErrnoException | undefined)?.code;
          if (
            !code ||
            !SPAWN_RETRY_CODES.has(code) ||
            attempt === SPAWN_MAX_ATTEMPTS
          )
            throw error;
          await new Promise<void>((resolve) =>
            setTimeout(resolve, retryDelayMs),
          );
        }
      }
      child!.unref();
      spawned = true;
    } finally {
      if (!spawned) {
        await rm(helperPath, this.#rmOptions()).catch(() => undefined);
        await rm(configPath, this.#rmOptions()).catch(() => undefined);
        untrackHelper();
        untrackConfig();
      }
    }
    // Keep persisted staged metadata on disk after spawning the detached helper:
    // if the helper succeeds, the upgraded app discards the obsolete metadata on
    // startup; if the helper fails or rolls back after this process exits, the
    // old version recovers the intact staged folder on next launch without
    // re-downloading.
    this.#staged = undefined;
  }

  // Unpacks the Windows portable zip next to the installed folder so the swap
  // helper replaces installDir with two renames on the same volume.
  async #extractWindowsArchive(
    archive: string,
    version: string,
    installDir: string,
    trackPath: (target: string) => void,
  ): Promise<string> {
    const parent = path.dirname(installDir);
    const stagedParent = path.join(parent, `${STAGED_PREFIX}${version}`);
    trackPath(stagedParent);
    await rm(stagedParent, this.#rmOptions(true));
    await mkdir(stagedParent, { recursive: true });
    try {
      const app = path.join(stagedParent, "Linger");
      if (this.#options.extract) await this.#options.extract(archive, app);
      else await unpackWindowsApp(archive, app, this.#options.platform);
      await verifyStagedWindowsApp(app);
      return app;
    } catch (error) {
      await rm(stagedParent, this.#rmOptions(true)).catch((cleanupError) => {
        this.#ctx?.log.warn("update.cleanup_failed", {
          error: String(cleanupError),
        });
      });
      throw error instanceof UpdateError
        ? error
        : new UpdateError(`Couldn't unpack the update: ${String(error)}`);
    }
  }

  async #macosStagingParent(appBundle: string): Promise<string> {
    const bundleParent = path.dirname(appBundle);
    await access(bundleParent, constants.W_OK);
    await mkdir(this.#options.downloadDirectory, {
      recursive: true,
      mode: 0o700,
    });
    const [downloadStat, bundleParentStat] = await Promise.all([
      stat(this.#options.downloadDirectory),
      stat(bundleParent),
    ]);
    return downloadStat.dev === bundleParentStat.dev
      ? this.#options.downloadDirectory
      : bundleParent;
  }

  // Unpacks in downloadDirectory when it shares a volume with the installed
  // bundle so /Applications stays clean, falling back to the bundle's parent
  // directory when the two live on different filesystems.
  async #extract(
    archive: string,
    version: string,
    trackPath: (target: string) => void,
  ): Promise<string> {
    const appBundle = this.#appBundle();
    const parent = await this.#macosStagingParent(appBundle);
    const staged = path.join(parent, `${STAGED_PREFIX}${version}`);
    trackPath(staged);
    await rm(staged, { recursive: true, force: true });
    await mkdir(staged, { mode: 0o700 });
    try {
      await (this.#options.extract ?? untar)(archive, staged);
      const app = path.join(staged, path.basename(appBundle));
      const appStat = await lstat(app).catch(() => undefined);
      if (!appStat?.isDirectory())
        throw new UpdateError("Update package has no app");
      return app;
    } catch (error) {
      await rm(staged, { recursive: true, force: true });
      throw error instanceof UpdateError
        ? error
        : new UpdateError(`Couldn't unpack the update: ${String(error)}`);
    }
  }

  // The running process keeps its open files, so the bundle can be renamed
  // under it. On standard macOS APFS layouts, downloadDirectory and
  // /Applications share one data volume so both renames stay outside
  // /Applications; root- or admin-owned bundles whose cross-directory move
  // returns EACCES/EPERM fall back to a same-directory backup, cross-volume
  // mounts fall back to staging and swapping inside the bundle's parent
  // directory, and a failed second rename always restores the replaced bundle.
  async #swap(): Promise<void> {
    const bundle = this.#appBundle();
    const staged = this.#staged;
    if (staged?.mode !== "app-bundle")
      throw new UpdateError("No update is ready");
    const bundleParent = path.dirname(bundle);
    const stagedWrapper = path.dirname(staged.path);
    const [wrapperStat, stagedStat] = await Promise.all([
      path.resolve(stagedWrapper) !== path.resolve(bundleParent)
        ? lstat(stagedWrapper).catch(() => undefined)
        : Promise.resolve({ isDirectory: () => true }),
      lstat(staged.path).catch(() => undefined),
    ]);
    if (!wrapperStat?.isDirectory() || !stagedStat?.isDirectory()) {
      this.#staged = undefined;
      await this.#clearStagedMetadata();
      throw new UpdateError(
        "Staged update is missing; check for updates again.",
      );
    }
    const stagedInBundleParent =
      path.resolve(path.dirname(stagedWrapper)) === path.resolve(bundleParent);
    if (stagedInBundleParent) {
      await this.#swapInDirectory(bundle, staged.path, bundleParent);
    } else {
      await mkdir(this.#options.downloadDirectory, {
        recursive: true,
        mode: 0o700,
      });
      try {
        await this.#swapInDirectory(
          bundle,
          staged.path,
          this.#options.downloadDirectory,
          bundleParent,
        );
      } catch (error) {
        if (!isExdev(error)) throw error;
        await this.#swapCrossVolume(bundle, staged.path, staged.version);
      }
    }
    this.#staged = undefined;
    await this.#clearStagedMetadata();
    await rm(stagedWrapper, { recursive: true, force: true }).catch(
      (cleanupError) => {
        this.#ctx?.log.warn("update.cleanup_failed", {
          error: String(cleanupError),
        });
      },
    );
  }

  async #swapInDirectory(
    bundle: string,
    stagedApp: string,
    backupDir: string,
    fallbackBackupDir?: string,
  ): Promise<void> {
    let old = path.join(backupDir, `${OLD_PREFIX}${Date.now()}`);
    let untrackOld = this.#trackActivePath(old);
    try {
      await rename(bundle, old);
    } catch (error) {
      untrackOld();
      if (!fallbackBackupDir || !isPermissionDenied(error)) throw error;
      old = path.join(fallbackBackupDir, `${OLD_PREFIX}${Date.now()}`);
      untrackOld = this.#trackActivePath(old);
      try {
        await rename(bundle, old);
      } catch (fallbackError) {
        untrackOld();
        throw fallbackError;
      }
    }
    try {
      await rename(stagedApp, bundle);
    } catch (error) {
      await rename(old, bundle);
      untrackOld();
      throw error;
    }
  }

  async #swapCrossVolume(
    bundle: string,
    stagedApp: string,
    version: string,
  ): Promise<void> {
    const bundleParent = path.dirname(bundle);
    const fallbackWrapper = path.join(
      bundleParent,
      `${STAGED_PREFIX}${version}-${randomUUID().slice(0, 8)}`,
    );
    const untrackFallback = this.#trackActivePath(fallbackWrapper);
    try {
      await rm(fallbackWrapper, { recursive: true, force: true });
      await mkdir(fallbackWrapper, { mode: 0o700 });
      const fallbackApp = path.join(fallbackWrapper, path.basename(bundle));
      if (
        this.#options.platform === "darwin" &&
        process.platform === "darwin" &&
        !this.#options.extract
      ) {
        await run("/usr/bin/ditto", [stagedApp, fallbackApp]);
      } else {
        await cp(stagedApp, fallbackApp, {
          recursive: true,
          verbatimSymlinks: true,
        });
      }
      await this.#swapInDirectory(bundle, fallbackApp, bundleParent);
    } finally {
      await rm(fallbackWrapper, { recursive: true, force: true }).catch(
        () => undefined,
      );
      untrackFallback();
    }
  }

  #appBundle(): string {
    const install = this.#options.install;
    if (install?.kind !== "app-bundle")
      throw new UpdateError("This installation has no app bundle");
    return install.appBundle;
  }

  #normalizeCleanupPath(target: string): string {
    return normalizeCleanupPath(this.#options.platform, target);
  }

  #trackActivePath(target: string): () => void {
    const normalized = this.#normalizeCleanupPath(target);
    this.#activePaths.add(normalized);
    return () => {
      this.#activePaths.delete(normalized);
    };
  }

  async #stagedExists(staged: StagedUpdate): Promise<boolean> {
    const entry = await lstat(staged.path).catch(() => undefined);
    return staged.mode === "windows-setup"
      ? entry?.isFile() === true
      : entry?.isDirectory() === true;
  }

  async #removeStaged(
    staged: StagedUpdate,
    keep?: StagedUpdate,
  ): Promise<void> {
    const target = stagedRootPath(staged);
    if (
      keep &&
      this.#normalizeCleanupPath(stagedRootPath(keep)) ===
        this.#normalizeCleanupPath(target)
    ) {
      return;
    }
    await rm(target, this.#rmOptions(staged.mode !== "windows-setup")).catch(
      (error) => {
        this.#ctx?.log.warn("update.cleanup_failed", { error: String(error) });
      },
    );
  }

  #writeStagedMetadata(
    staged: StagedUpdate,
    isCurrent: () => boolean = () => this.#staged === staged,
  ): Promise<void> {
    return writeStagedMetadata({
      downloadDirectory: this.#options.downloadDirectory,
      platform: this.#options.platform,
      staged,
      ...(staged.mode === "app-bundle"
        ? { targetBundle: this.#appBundle() }
        : {}),
      isCurrent,
      trackActivePath: (target) => this.#trackActivePath(target),
      ...(this.#ctx?.log ? { log: this.#ctx.log } : {}),
    });
  }

  #clearStagedMetadata(): Promise<void> {
    return clearStagedMetadata({
      downloadDirectory: this.#options.downloadDirectory,
      platform: this.#options.platform,
    });
  }

  async #restoreStaged(generation: number): Promise<void> {
    const restored = await restorePersistedStagedUpdate({
      currentVersion: this.#options.version,
      downloadDirectory: this.#options.downloadDirectory,
      platform: this.#options.platform,
      install: this.#options.install,
      ...(this.#ctx?.log ? { log: this.#ctx.log } : {}),
    });
    if (!restored || this.#generation !== generation || this.#staged) return;
    this.#staged = restored;
    this.#setState({ kind: "ready", version: restored.version });
  }

  #protectedCleanupPaths(): Set<string> {
    const protectedPaths = new Set<string>(this.#activePaths);
    const staged = this.#staged;
    if (staged) {
      protectedPaths.add(this.#normalizeCleanupPath(staged.path));
      protectedPaths.add(this.#normalizeCleanupPath(stagedRootPath(staged)));
      protectedPaths.add(
        this.#normalizeCleanupPath(
          stagedMetadataPath(this.#options.downloadDirectory),
        ),
      );
    }
    return protectedPaths;
  }

  #isProtectedCleanupPath(candidate: string): boolean {
    const normalized = this.#normalizeCleanupPath(candidate);
    const prefixSlash = normalized.endsWith("/")
      ? normalized
      : `${normalized}/`;
    const prefixBackslash = normalized.endsWith("\\")
      ? normalized
      : `${normalized}\\`;
    for (const protectedPath of this.#protectedCleanupPaths()) {
      if (
        protectedPath === normalized ||
        protectedPath.startsWith(prefixSlash) ||
        protectedPath.startsWith(prefixBackslash)
      ) {
        return true;
      }
    }
    return false;
  }

  #scheduleCleanup(generation: number, delayMs: number): void {
    clearTimeout(this.#cleanupTimer);
    this.#cleanupTimer = undefined;
    if (this.#generation !== generation || this.#cleanupOnce) return;
    this.#cleanupTimer = setTimeout(() => {
      this.#cleanupTimer = undefined;
      if (this.#generation !== generation) return;
      void this.#runCleanupOnce();
    }, delayMs);
    this.#cleanupTimer.unref?.();
  }

  #runCleanupOnce(): Promise<void> {
    clearTimeout(this.#cleanupTimer);
    this.#cleanupTimer = undefined;
    if (!this.#cleanupOnce) {
      this.#cleanupRunning = true;
      this.#cleanupOnce = (async () => {
        if (this.#restorePromise) await this.#restorePromise;
        await this.#cleanup();
      })().finally(() => {
        this.#cleanupRunning = false;
      });
    }
    return this.#cleanupOnce;
  }

  #rmOptions(recursive = false): {
    readonly force: true;
    readonly recursive?: true;
    readonly maxRetries?: number;
    readonly retryDelay?: number;
  } {
    return rmOptionsForPlatform(this.#options.platform, recursive);
  }

  // Leftovers from an earlier update: downloads, the replaced bundle and
  // unused stages in downloadDirectory as well as legacy .Linger-old-* and
  // .Linger-update-* entries beside the installed app. Active downloads and
  // any currently staged update stay untouched.
  async #cleanup(): Promise<void> {
    const seen = new Set<string>();
    const leftovers: string[] = [];
    const collect = (candidate: string): void => {
      const normalized = this.#normalizeCleanupPath(candidate);
      if (seen.has(normalized) || this.#isProtectedCleanupPath(candidate)) {
        return;
      }
      seen.add(normalized);
      leftovers.push(candidate);
    };
    try {
      for (const name of await readdir(this.#options.downloadDirectory)) {
        collect(path.join(this.#options.downloadDirectory, name));
      }
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== "ENOENT")
        this.#ctx?.log.warn("update.cleanup_failed", { error: String(error) });
    }
    try {
      const install = this.#options.install;
      const swapParent =
        install?.kind === "app-bundle"
          ? path.dirname(install.appBundle)
          : install?.kind === "windows-setup" && install.installDir
            ? path.dirname(install.installDir)
            : undefined;
      if (swapParent) {
        const isWindows = this.#options.platform === "win32";
        const oldPrefix = isWindows ? OLD_PREFIX.toLowerCase() : OLD_PREFIX;
        const stagedPrefix = isWindows
          ? STAGED_PREFIX.toLowerCase()
          : STAGED_PREFIX;
        for (const name of await readdir(swapParent)) {
          const normalized = isWindows ? name.toLowerCase() : name;
          if (
            normalized.startsWith(oldPrefix) ||
            normalized.startsWith(stagedPrefix)
          )
            collect(path.join(swapParent, name));
        }
      }
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== "ENOENT")
        this.#ctx?.log.warn("update.cleanup_failed", { error: String(error) });
    }
    for (const leftover of leftovers) {
      if (this.#isProtectedCleanupPath(leftover)) continue;
      try {
        await rm(leftover, this.#rmOptions(true));
      } catch (error) {
        this.#ctx?.log.warn("update.cleanup_failed", {
          error: String(error),
        });
      }
    }
  }

  // Sets the state and tells the person once per version.
  #announce(state: AnnouncedUpdate): void {
    this.#setState(state);
    if (this.#announced.has(state.version)) return;
    this.#announced.add(state.version);
    this.#options.announce?.(state);
  }

  #nextRetryDelayMs(): number {
    const base = this.#options.retryDelayMs ?? RETRY_DELAY_MS;
    const cap = Math.max(
      0,
      base,
      this.#options.checkIntervalMs ?? CHECK_INTERVAL_MS,
    );
    if (base <= 0) return 0;
    const exponent = Math.min(
      Math.max(0, this.#consecutiveCheckFailures - 1),
      30,
    );
    return Math.min(base * 2 ** exponent, cap);
  }

  #clearCheckFailures(): void {
    this.#consecutiveCheckFailures = 0;
    this.#lastCheckFailure = undefined;
    this.#suppressedCheckFailures = 0;
  }

  // Deduplicates repeated identical check errors so an offline or blocked
  // environment does not flood desktop logs across backoff retries. Background
  // checks stay completely silent in UI/tray state and preserve the last known
  // state while backing off.
  #failCheck(
    error: unknown,
    options: {
      readonly preserveReady: boolean;
      readonly silent: boolean;
      readonly previousState: UpdateState;
      readonly phase: UpdateFailurePhase;
    },
  ): void {
    const message =
      error instanceof UpdateError || error instanceof ManifestError
        ? error.message
        : String(error);
    this.#consecutiveCheckFailures += 1;
    if (message !== this.#lastCheckFailure) {
      this.#ctx!.log.warn("update.check_failed", {
        error: message,
        retry_ms: this.#nextRetryDelayMs(),
        ...(this.#suppressedCheckFailures > 0
          ? { suppressed_failures: this.#suppressedCheckFailures }
          : {}),
      });
      this.#lastCheckFailure = message;
      this.#suppressedCheckFailures = 0;
    } else {
      this.#suppressedCheckFailures += 1;
    }
    if (options.preserveReady) return;
    if (options.silent) {
      // Valid ready stages are preserved above via `options.preserveReady`; if
      // the staged installer vanished and cleared `#staged`, never resurrect a
      // stale `ready` state.
      const restored: UpdateState =
        options.previousState.kind === "checking" ||
        options.previousState.kind === "downloading" ||
        options.previousState.kind === "ready"
          ? { kind: "idle" }
          : options.previousState;
      if (this.#state !== restored) {
        this.#setState(restored);
      }
      return;
    }
    this.#setState({
      kind: "failed",
      error: message,
      phase: options.phase,
      errorCode: classifyUpdateError(error),
    });
  }

  #fail(event: string, error: unknown): void {
    const message =
      error instanceof UpdateError || error instanceof ManifestError
        ? error.message
        : String(error);
    this.#ctx!.log.warn(event, { error: message });
    this.#setState({
      kind: "failed",
      error: message,
      phase: "install",
      errorCode: classifyUpdateError(error),
    });
  }

  #setState(state: UpdateState): void {
    this.#state = state;
    if (
      state.kind !== "downloading" ||
      this.#downloadProgress?.version !== state.version
    ) {
      this.#downloadProgress = undefined;
      this.#lastProgressEmitAt = 0;
      this.#lastProgressPercent = -1;
    }
    this.#ctx?.bus.emit("update.changed", state.kind);
  }
}

// The bundle that contains this executable on macOS, e.g.
// /Applications/Linger.app for /Applications/Linger.app/Contents/MacOS/Linger.
export function appBundleOf(execPath: string): string | undefined {
  const bundle = path.resolve(execPath, "../../..");
  return bundle.endsWith(".app") ? bundle : undefined;
}

// How a packaged app at execPath takes updates. A Windows installation from
// the setup program has its uninstaller beside Linger.exe (installer.nsi);
// the portable folder has none.
export function updateInstallFor(
  platform: string,
  execPath: string,
  exists: (file: string) => boolean,
): UpdateInstall {
  if (platform === "darwin") {
    const appBundle = appBundleOf(execPath);
    if (appBundle) return { kind: "app-bundle", appBundle };
  }
  if (platform === "win32") {
    const installDir = path.win32.dirname(execPath);
    if (exists(path.win32.join(installDir, "Uninstall Linger.exe")))
      return { kind: "windows-setup", installDir };
  }
  return { kind: "download" };
}
