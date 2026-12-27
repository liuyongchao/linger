import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const state = await vi.hoisted(async () => {
  const { EventEmitter } = await import("node:events");
  let headlessSwitch = "";
  let trayShouldThrow = false;
  const trays: MockTray[] = [];

  class MockTray extends EventEmitter {
    readonly setToolTip = vi.fn();
    readonly setImage = vi.fn();
    readonly setContextMenu = vi.fn();
    readonly destroy = vi.fn();
    constructor() {
      super();
      if (trayShouldThrow) throw new Error("Tray init failed");
      trays.push(this);
    }
  }

  return {
    EventEmitter,
    trays,
    MockTray,
    setHeadless(value: boolean) {
      headlessSwitch = value ? "headless" : "";
    },
    setTrayShouldThrow(value: boolean) {
      trayShouldThrow = value;
    },
    getOzonePlatform() {
      return headlessSwitch;
    },
  };
});

vi.mock("electron", () => ({
  app: {
    commandLine: {
      getSwitchValue: (name: string) =>
        name === "ozone-platform" ? state.getOzonePlatform() : "",
    },
  },
  Menu: {
    buildFromTemplate: vi.fn((template: unknown) => ({ template })),
  },
  Tray: state.MockTray,
  dialog: { showMessageBox: vi.fn() },
  nativeImage: {
    createEmpty: () => ({
      addRepresentation: vi.fn(),
      setTemplateImage: vi.fn(),
    }),
  },
  nativeTheme: Object.assign(new state.EventEmitter(), {
    shouldUseDarkColors: false,
  }),
}));

vi.mock("./tray-icon.js", () => ({
  renderTrayIcon: () => Buffer.alloc(16),
  renderComputerUseBadgeIcon: () => Buffer.alloc(16),
}));

import { translator } from "../i18n/language.js";
import type { LinuxTrayHostStatus } from "./linux-tray-probe.js";
import { EventBus } from "./modules.js";
import { silentLog, stubModule, testHost } from "./test-support.js";
import { TrayModule } from "./tray.js";

function createTrayHost(probeLinuxTray?: () => Promise<LinuxTrayHostStatus>) {
  const tray = new TrayModule({
    quit: vi.fn(),
    ...(probeLinuxTray ? { probeLinuxTray } : {}),
  });
  const host = testHost(
    [
      {
        ...stubModule("ComputerDaemon"),
        computerUseApps: () => [],
      } as never,
      {
        ...stubModule("Status"),
        current: () => ({ tone: "ready", label: "Ready" }),
      } as never,
      {
        ...stubModule("PowerGuard"),
        alwaysOn: () => false,
      } as never,
      {
        ...stubModule("WindowManager"),
        show: vi.fn(),
      } as never,
      {
        ...stubModule("Enrollment"),
      } as never,
      {
        ...stubModule("SetupWindow"),
        showApp: vi.fn(),
      } as never,
      {
        ...stubModule("Updater"),
        state: () => ({ kind: "idle" }),
      } as never,
      {
        ...stubModule("Diagnostics"),
        uploadUrl: () => undefined,
      } as never,
      {
        ...stubModule("Language"),
        t: (message: { en: string }) => message.en,
      } as never,
      tray,
    ],
    {},
    new EventBus(),
  );
  return { host, tray };
}

describe("TrayModule availability", () => {
  const originalPlatform = Object.getOwnPropertyDescriptor(
    process,
    "platform",
  )!;

  beforeEach(() => {
    state.trays.length = 0;
    state.setHeadless(false);
    state.setTrayShouldThrow(false);
  });

  afterEach(() => {
    Object.defineProperty(process, "platform", originalPlatform);
  });

  it("reports unavailable when Tray construction fails or ozone is headless", async () => {
    state.setHeadless(true);
    const headlessHost = createTrayHost();
    await headlessHost.host.start();
    expect(await headlessHost.tray.checkAvailable()).toBe(false);
    await headlessHost.host.stop("quit");

    state.setHeadless(false);
    state.setTrayShouldThrow(true);
    const failedHost = createTrayHost();
    await failedHost.host.start();
    expect(await failedHost.tray.checkAvailable()).toBe(false);
    await failedHost.host.stop("quit");
  });

  it("probes live on demand on Linux instead of caching startup state", async () => {
    Object.defineProperty(process, "platform", { value: "linux" });
    let status: LinuxTrayHostStatus = "watcher_absent";
    const probe = vi.fn(async () => status);
    const warn = vi.spyOn(silentLog, "warn");
    const { host, tray } = createTrayHost(probe);
    await host.start();
    // Startup must not run a one-shot probe.
    expect(probe).not.toHaveBeenCalled();

    expect(await tray.checkAvailable()).toBe(false);
    expect(probe).toHaveBeenCalledTimes(1);
    expect(warn).toHaveBeenCalledWith("tray.linux_host_unavailable", {
      reason: "watcher_absent",
    });

    // Panel / AppIndicator extension registers later -> live probe reflects it.
    status = "registered";
    expect(await tray.checkAvailable()).toBe(true);
    expect(probe).toHaveBeenCalledTimes(2);

    // Panel stops later -> live probe reflects it.
    status = "host_not_registered";
    expect(await tray.checkAvailable()).toBe(false);
    expect(probe).toHaveBeenCalledTimes(3);

    status = "session_bus_address_missing";
    expect(await tray.checkAvailable()).toBe(false);
    expect(warn).toHaveBeenCalledWith("tray.linux_host_unavailable", {
      reason: status,
    });

    probe.mockRejectedValueOnce(new Error("Probe failed"));
    expect(await tray.checkAvailable()).toBe(false);
    expect(warn).toHaveBeenCalledWith("tray.linux_host_unavailable", {
      reason: "probe_failed",
    });
    warn.mockRestore();
    await host.stop("quit");
  });

  it("probes live even if called before Tray.start() finishes", async () => {
    Object.defineProperty(process, "platform", { value: "linux" });
    const probe = vi.fn(async () => "registered" as const);
    const { tray } = createTrayHost(probe);
    expect(await tray.checkAvailable()).toBe(true);
    expect(probe).toHaveBeenCalledOnce();
  });

  it("does not run the Linux D-Bus probe on macOS or Windows", async () => {
    for (const platform of ["darwin", "win32"] as const) {
      Object.defineProperty(process, "platform", { value: platform });
      const probe = vi.fn(async () => "watcher_absent" as const);
      const { host, tray } = createTrayHost(probe);
      await host.start();
      expect(await tray.checkAvailable()).toBe(true);
      expect(probe).not.toHaveBeenCalled();
      await host.stop("quit");
    }
  });

  it("hides stale local V2 updates and blocks orchestrator applyStaged after local -> remote server.changed", async () => {
    let localMode = true;
    const shellInstall = vi.fn(async () => {});
    const shellCheck = vi.fn(async () => {});
    const applyStaged = vi.fn(async () => true);
    const bundleCheck = vi.fn(async () => {});
    const bus = new EventBus();
    const tray = new TrayModule({
      quit: vi.fn(),
      isLocalMode: async () => localMode,
    });
    const host = testHost(
      [
        {
          ...stubModule("ComputerDaemon"),
          computerUseApps: () => [],
        } as never,
        {
          ...stubModule("Status"),
          current: () => ({ tone: "ready", label: "Ready" }),
        } as never,
        {
          ...stubModule("PowerGuard"),
          alwaysOn: () => false,
        } as never,
        {
          ...stubModule("WindowManager"),
          show: vi.fn(),
        } as never,
        {
          ...stubModule("Enrollment"),
        } as never,
        {
          ...stubModule("SetupWindow"),
          showApp: vi.fn(),
        } as never,
        {
          ...stubModule("Updater"),
          state: () => ({ kind: "idle" }),
          install: shellInstall,
          check: shellCheck,
          openDownloadPage: vi.fn(async () => {}),
        } as never,
        {
          ...stubModule("BundleUpdater"),
          state: () => ({
            kind: "staged",
            version: "0.2.9",
            changedModules: ["web"],
          }),
          lastCheckSucceeded: () => true,
          shouldManageUpdates: () => localMode,
          check: bundleCheck,
        } as never,
        {
          ...stubModule("ReleaseOrchestrator"),
          state: () => ({
            kind: "ready",
            version: "0.2.9",
            diff: {
              changedModules: ["web"],
              nodeDepsChanged: false,
              scope: "web",
              action: "reload-page",
              requiresDrain: false,
            },
          }),
          applyStaged,
        } as never,
        {
          ...stubModule("Diagnostics"),
          uploadUrl: () => undefined,
        } as never,
        {
          ...stubModule("Language"),
          t: translator("en"),
        } as never,
        tray,
      ],
      {},
      bus,
    );
    await host.start();
    try {
      const mockTray = state.trays.at(-1)!;
      const latestTemplate = () =>
        (
          mockTray.setContextMenu.mock.calls.at(-1)?.[0] as {
            template: Array<{ label?: string; click?: () => void }>;
          }
        )?.template ?? [];

      await vi.waitFor(() => {
        expect(
          latestTemplate().some((item) => item.label === "Update Services"),
        ).toBe(true);
      });
      const localInstallItem = latestTemplate().find(
        (item) => item.label === "Update Services",
      )!;

      // Switch local -> remote in the same process.
      localMode = false;
      bus.emit("server.changed", "https://team.example.com");
      await vi.waitFor(() => {
        expect(
          latestTemplate().some((item) => item.label === "Update Services"),
        ).toBe(false);
      });

      // Even if a stale menu click fires after switching to remote, orchestrator.applyStaged must not run.
      localInstallItem.click?.();
      await vi.waitFor(() => {
        expect(shellInstall).toHaveBeenCalledOnce();
      });
      expect(applyStaged).not.toHaveBeenCalled();
    } finally {
      await host.stop("quit");
    }
  });
});
