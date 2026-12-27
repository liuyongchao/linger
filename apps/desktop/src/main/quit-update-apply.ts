import type { Translate } from "../i18n/language.js";
import { dialogMessages } from "./dialogs.messages.js";
import type { Logger } from "./log.js";
import type { StagedUpdate } from "./staged-update-store.js";
import { UpdateError } from "./update-download.js";
import { ManifestError } from "./update-manifest.js";

export type QuitApplyResult = "applied" | "deferred-external" | "none";

export interface QuitConfirmDialogOptions {
  readonly type: "warning";
  readonly buttons: [string, string];
  readonly defaultId: 1;
  readonly cancelId: 1;
  readonly message: string;
  readonly detail: string;
}

/**
 * Returns the staged shell version that can be atomically applied during an
 * explicit quit (macOS app-bundle swap or Windows archive helper) when the
 * user previously requested the update and entered `waiting`.
 */
export function waitingApplyVersionForStaged(
  stateKind: string,
  staged: StagedUpdate | undefined,
): string | undefined {
  if (stateKind !== "waiting" || !staged) return undefined;
  if (staged.mode !== "app-bundle" && staged.mode !== "windows-archive") {
    return undefined;
  }
  return staged.version;
}

/**
 * Builds the localized quit confirmation dialog options, surfacing the
 * quit-and-update copy whenever quitting will also finish installing a
 * pending `waiting` shell update.
 */
export function buildQuitConfirmDialogOptions({
  waitingShellVersion,
  t,
}: {
  readonly waitingShellVersion?: string;
  readonly t: Translate;
}): QuitConfirmDialogOptions {
  return {
    type: "warning",
    buttons: [
      t(
        waitingShellVersion
          ? dialogMessages.quitAndUpdate
          : dialogMessages.quitAndStop,
      ),
      t(dialogMessages.cancel),
    ],
    defaultId: 1,
    cancelId: 1,
    message: waitingShellVersion
      ? t(dialogMessages.quitAndUpdateConfirm, {
          version: waitingShellVersion,
        })
      : t(dialogMessages.quitConfirm),
    detail: waitingShellVersion
      ? t(dialogMessages.quitAndUpdateConfirmDetail, {
          version: waitingShellVersion,
        })
      : t(dialogMessages.quitConfirmDetail),
  };
}

export type QuitConfirmationRequirement =
  | { readonly needed: false }
  | { readonly needed: true; readonly waitingShellVersion?: string };

export interface QuitConfirmationCoordinatorOptions {
  readonly shouldBypass: () => boolean;
  readonly isQuitting: () => boolean;
  readonly getConfirmationRequest: () => QuitConfirmationRequirement;
  readonly confirmDialog: (options: {
    readonly waitingShellVersion?: string;
  }) => Promise<boolean>;
  readonly proceedWithConfirmedQuit: () => void;
  readonly scheduleDeferred?: (fn: () => void) => void;
  readonly onError?: (error: unknown) => void;
}

export interface QuitConfirmationCoordinator {
  /**
   * Guards Electron's `before-quit` event so OS-level quit triggers on macOS
   * (`Cmd+Q`, Application Menu -> Quit, Dock -> Quit, `Cmd+Tab -> Q`) pass
   * through the same confirmation dialog as tray and window-close quits.
   *
   * Returns `true` when teardown should start immediately, or `false` when a
   * confirmation prompt has been scheduled/is active (caller must not call
   * `lifecycle.beginQuit()`).
   */
  handleBeforeQuit(): boolean;
  requestInteractiveQuit(): Promise<void>;
}

export function createQuitConfirmationCoordinator(
  options: QuitConfirmationCoordinatorOptions,
): QuitConfirmationCoordinator {
  const schedule = options.scheduleDeferred ?? ((fn) => setImmediate(fn));
  let inFlight: Promise<void> | undefined;
  let scheduled = false;

  const requestInteractiveQuit = (): Promise<void> => {
    if (options.isQuitting()) return Promise.resolve();
    if (options.shouldBypass()) {
      options.proceedWithConfirmedQuit();
      return Promise.resolve();
    }
    const req = options.getConfirmationRequest();
    if (!req.needed) {
      options.proceedWithConfirmedQuit();
      return Promise.resolve();
    }
    if (inFlight) return inFlight;
    const execute = async (): Promise<void> => {
      try {
        const confirmed = await options.confirmDialog({
          ...(req.waitingShellVersion !== undefined
            ? { waitingShellVersion: req.waitingShellVersion }
            : {}),
        });
        if (!confirmed || options.isQuitting()) return;
        options.proceedWithConfirmedQuit();
      } catch (error) {
        options.onError?.(error);
      }
    };
    const run = execute().finally(() => {
      if (inFlight === run) inFlight = undefined;
    });
    inFlight = run;
    return run;
  };

  const handleBeforeQuit = (): boolean => {
    if (options.isQuitting() || options.shouldBypass()) {
      return true;
    }
    const req = options.getConfirmationRequest();
    if (!req.needed) {
      return true;
    }
    if (!inFlight && !scheduled) {
      scheduled = true;
      schedule(() => {
        scheduled = false;
        void requestInteractiveQuit();
      });
    }
    return false;
  };

  return { handleBeforeQuit, requestInteractiveQuit };
}

/**
 * Orchestrates applying a `waiting` shell update during explicit quit once
 * local models, daemon tasks, and local services have stopped. Never throws so
 * shutdown finishes cleanly while keeping valid staged artifacts intact on
 * failure for next-launch recovery.
 */
export async function applyWaitingStagedUpdateOnQuit(options: {
  readonly stateKind: string;
  readonly staged: StagedUpdate | undefined;
  readonly relaunch?: boolean;
  readonly applyMacBundle: () => Promise<void>;
  readonly applyWindowsArchive: (opts: {
    readonly relaunch: boolean;
  }) => Promise<void>;
  readonly getCurrentStaged: () => StagedUpdate | undefined;
  readonly setState: (
    next:
      | { readonly kind: "installing"; readonly version: string }
      | { readonly kind: "ready"; readonly version: string }
      | { readonly kind: "idle" },
  ) => void;
  readonly log?: Logger;
}): Promise<QuitApplyResult> {
  const { stateKind, staged, log } = options;
  if (stateKind !== "waiting" || !staged) return "none";
  if (staged.mode !== "app-bundle" && staged.mode !== "windows-archive") {
    return "none";
  }
  options.setState({ kind: "installing", version: staged.version });
  log?.info("update.quit_applying", {
    version: staged.version,
    mode: staged.mode,
  });
  try {
    if (staged.mode === "windows-archive") {
      await options.applyWindowsArchive({
        relaunch: options.relaunch ?? false,
      });
      log?.info("update.quit_applied", {
        version: staged.version,
        mode: staged.mode,
      });
      return "deferred-external";
    }
    await options.applyMacBundle();
    log?.info("update.quit_applied", {
      version: staged.version,
      mode: staged.mode,
    });
    return "applied";
  } catch (error) {
    const message =
      error instanceof UpdateError || error instanceof ManifestError
        ? error.message
        : String(error);
    log?.warn("update.quit_apply_failed", {
      version: staged.version,
      mode: staged.mode,
      error: message,
    });
    const remaining = options.getCurrentStaged();
    options.setState(
      remaining
        ? { kind: "ready", version: remaining.version }
        : { kind: "idle" },
    );
    return "none";
  }
}
