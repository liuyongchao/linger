import { describe, expect, it, vi } from "vitest";

import { translator } from "../i18n/language.js";
import zhCN from "../i18n/locales/zh-CN.json" with { type: "json" };
import { AppLifecycle } from "./app-window.js";
import {
  buildQuitConfirmDialogOptions,
  createQuitConfirmationCoordinator,
} from "./quit-update-apply.js";

describe("buildQuitConfirmDialogOptions", () => {
  it("renders standard quit-and-stop copy when no waiting shell update is pending", () => {
    const en = buildQuitConfirmDialogOptions({ t: translator("en") });
    expect(en).toEqual({
      type: "warning",
      buttons: ["Quit and Stop Tasks", "Cancel"],
      defaultId: 1,
      cancelId: 1,
      message: "Quit Linger and stop the running tasks?",
      detail:
        "Until you open Linger again, tasks from your phone or the web can't run on this computer.",
    });

    const zh = buildQuitConfirmDialogOptions({ t: translator("zh-CN") });
    expect(zh).toEqual({
      type: "warning",
      buttons: [zhCN.dialogs.quitAndStop, zhCN.dialogs.cancel],
      defaultId: 1,
      cancelId: 1,
      message: zhCN.dialogs.quitConfirm,
      detail: zhCN.dialogs.quitConfirmDetail,
    });
  });

  it("renders localized quit-and-update copy in EN and zh-CN when a waiting shell update will apply on quit", () => {
    const en = buildQuitConfirmDialogOptions({
      waitingShellVersion: "0.2.8",
      t: translator("en"),
    });
    expect(en).toEqual({
      type: "warning",
      buttons: ["Quit and Install Update", "Cancel"],
      defaultId: 1,
      cancelId: 1,
      message: "Quit Linger, stop running tasks, and install v0.2.8?",
      detail:
        "Linger will finish installing v0.2.8 as it quits so the new version opens next time. Until you open Linger again, tasks from your phone or the web can't run on this computer.",
    });

    const zh = buildQuitConfirmDialogOptions({
      waitingShellVersion: "0.2.8",
      t: translator("zh-CN"),
    });
    expect(zh).toEqual({
      type: "warning",
      buttons: [zhCN.dialogs.quitAndUpdate, zhCN.dialogs.cancel],
      defaultId: 1,
      cancelId: 1,
      message: zhCN.dialogs.quitAndUpdateConfirm.replace("{version}", "0.2.8"),
      detail: zhCN.dialogs.quitAndUpdateConfirmDetail.replace(
        "{version}",
        "0.2.8",
      ),
    });
  });
});

describe("createQuitConfirmationCoordinator", () => {
  it("intercepts OS before-quit (Cmd+Q / Dock Quit) during waiting state, honors Cancel, and proceeds on Confirm without double-prompting", async () => {
    const deferred: (() => void)[] = [];
    const quitCalls: number[] = [];
    const lifecycle = new AppLifecycle({
      quit: () => quitCalls.push(1),
    });
    lifecycle.markStarted(() => {});

    let resolveDialog: ((confirmed: boolean) => void) | undefined;
    const confirmDialog = vi.fn(
      () =>
        new Promise<boolean>((resolve) => {
          resolveDialog = resolve;
        }),
    );

    const coordinator = createQuitConfirmationCoordinator({
      shouldBypass: () => lifecycle.shouldBypassQuitConfirmation(),
      isQuitting: () => lifecycle.isQuitting(),
      getConfirmationRequest: () => ({
        needed: true,
        waitingShellVersion: "0.2.9",
      }),
      confirmDialog,
      proceedWithConfirmedQuit: () => lifecycle.confirmQuit(),
      scheduleDeferred: (fn) => {
        deferred.push(fn);
      },
    });

    // Rapid double Cmd+Q before deferred tick only schedules one prompt and blocks teardown.
    expect(coordinator.handleBeforeQuit()).toBe(false);
    expect(coordinator.handleBeforeQuit()).toBe(false);
    expect(deferred).toHaveLength(1);
    expect(confirmDialog).not.toHaveBeenCalled();

    deferred.shift()!();
    expect(confirmDialog).toHaveBeenCalledTimes(1);
    expect(confirmDialog).toHaveBeenLastCalledWith({
      waitingShellVersion: "0.2.9",
    });

    // Another Cmd+Q while dialog is still open is deduplicated.
    expect(coordinator.handleBeforeQuit()).toBe(false);
    expect(confirmDialog).toHaveBeenCalledTimes(1);

    // User clicks Cancel: app stays alive and does not call app.quit().
    resolveDialog!(false);
    await Promise.resolve();
    await Promise.resolve();
    expect(quitCalls).toHaveLength(0);
    expect(lifecycle.shouldBypassQuitConfirmation()).toBe(false);
    expect(lifecycle.isQuitting()).toBe(false);

    // Next Cmd+Q prompts again.
    expect(coordinator.handleBeforeQuit()).toBe(false);
    expect(deferred).toHaveLength(1);
    deferred.shift()!();
    expect(confirmDialog).toHaveBeenCalledTimes(2);

    // User confirms: confirmQuit() triggers app.quit(), and the resulting
    // before-quit passes straight through with explicit "quit" stop reason.
    resolveDialog!(true);
    await Promise.resolve();
    await Promise.resolve();
    expect(quitCalls).toHaveLength(1);
    expect(lifecycle.shouldBypassQuitConfirmation()).toBe(true);
    expect(coordinator.handleBeforeQuit()).toBe(true);
    expect(confirmDialog).toHaveBeenCalledTimes(2);
    expect(lifecycle.beginQuit()).toBe("quit");
  });

  it("proceeds immediately without prompting on idle Cmd+Q or programmatic quits", () => {
    const confirmDialog = vi.fn(async () => true);

    // Idle state (no running task, no waiting update): Cmd+Q exits directly.
    const idleLifecycle = new AppLifecycle({ quit: vi.fn() });
    idleLifecycle.markStarted(() => {});
    const idleCoordinator = createQuitConfirmationCoordinator({
      shouldBypass: () => idleLifecycle.shouldBypassQuitConfirmation(),
      isQuitting: () => idleLifecycle.isQuitting(),
      getConfirmationRequest: () => ({ needed: false }),
      confirmDialog,
      proceedWithConfirmedQuit: () => idleLifecycle.confirmQuit(),
    });
    expect(idleCoordinator.handleBeforeQuit()).toBe(true);
    expect(confirmDialog).not.toHaveBeenCalled();

    // Programmatic CLI --quit / --quit --keep-services / requestRestart / requestUpdateQuit
    // always bypass confirmation even when waiting/busy.
    for (const trigger of [
      (lc: AppLifecycle) => lc.handleSecondInstance(["Linger", "--quit"]),
      (lc: AppLifecycle) =>
        lc.handleSecondInstance(["Linger", "--quit", "--keep-services"]),
      (lc: AppLifecycle) => lc.requestRestart(),
      (lc: AppLifecycle) => lc.requestUpdateQuit(),
    ]) {
      const lc = new AppLifecycle({ quit: vi.fn() });
      lc.markStarted(() => {});
      trigger(lc);
      const coord = createQuitConfirmationCoordinator({
        shouldBypass: () => lc.shouldBypassQuitConfirmation(),
        isQuitting: () => lc.isQuitting(),
        getConfirmationRequest: () => ({
          needed: true,
          waitingShellVersion: "0.2.9",
        }),
        confirmDialog,
        proceedWithConfirmedQuit: () => lc.confirmQuit(),
      });
      expect(coord.handleBeforeQuit()).toBe(true);
    }
    expect(confirmDialog).not.toHaveBeenCalled();
  });

  it("lets a concurrent programmatic restart proceed while a Cmd+Q prompt is open and ignores a late confirmation", async () => {
    const quit = vi.fn();
    const lifecycle = new AppLifecycle({ quit });
    lifecycle.markStarted(() => {});
    let resolveDialog: ((confirmed: boolean) => void) | undefined;
    const deferred: (() => void)[] = [];

    const coordinator = createQuitConfirmationCoordinator({
      shouldBypass: () => lifecycle.shouldBypassQuitConfirmation(),
      isQuitting: () => lifecycle.isQuitting(),
      getConfirmationRequest: () => ({
        needed: true,
        waitingShellVersion: "0.2.9",
      }),
      confirmDialog: () =>
        new Promise<boolean>((resolve) => {
          resolveDialog = resolve;
        }),
      proceedWithConfirmedQuit: () => lifecycle.confirmQuit(),
      scheduleDeferred: (fn) => deferred.push(fn),
    });

    expect(coordinator.handleBeforeQuit()).toBe(false);
    deferred.shift()!();

    // Task finishes while dialog is open -> updater triggers restart.
    lifecycle.requestRestart();
    expect(coordinator.handleBeforeQuit()).toBe(true);
    expect(lifecycle.beginQuit()).toBe("update");
    expect(lifecycle.shouldRelaunch()).toBe(true);
    expect(quit).toHaveBeenCalledTimes(1);

    // Late confirmation resolves after shutdown already began: ignored cleanly.
    resolveDialog!(true);
    await Promise.resolve();
    await Promise.resolve();
    expect(quit).toHaveBeenCalledTimes(1);
  });

  it("shares confirmation state with tray requestInteractiveQuit without re-prompting in before-quit", async () => {
    const quit = vi.fn();
    const lifecycle = new AppLifecycle({ quit });
    lifecycle.markStarted(() => {});
    const confirmDialog = vi.fn(async () => true);

    const coordinator = createQuitConfirmationCoordinator({
      shouldBypass: () => lifecycle.shouldBypassQuitConfirmation(),
      isQuitting: () => lifecycle.isQuitting(),
      getConfirmationRequest: () => ({
        needed: true,
        waitingShellVersion: "0.2.9",
      }),
      confirmDialog,
      proceedWithConfirmedQuit: () => lifecycle.confirmQuit(),
    });

    await coordinator.requestInteractiveQuit();
    expect(confirmDialog).toHaveBeenCalledTimes(1);
    expect(quit).toHaveBeenCalledTimes(1);
    expect(coordinator.handleBeforeQuit()).toBe(true);
    expect(lifecycle.beginQuit()).toBe("quit");
  });
});
