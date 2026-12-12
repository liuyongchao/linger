import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { describe, expect, it, vi } from "vitest";

import { TeamHubError } from "@/features/teamhub/teamhub-error";
import {
  TeamHubRuntimeProvider,
  type TeamHubRuntime,
} from "@/features/teamhub/teamhub-runtime";

import { ChannelsSettingsPage } from "./channels-settings-page";

function renderPage(
  api: Record<string, ReturnType<typeof vi.fn>>,
  initialEntry = "/settings/channels",
) {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const runtime = {
    client: { api },
  } as unknown as TeamHubRuntime;
  return render(
    <MemoryRouter initialEntries={[initialEntry]}>
      <QueryClientProvider client={queryClient}>
        <TeamHubRuntimeProvider runtime={runtime}>
          <ChannelsSettingsPage />
        </TeamHubRuntimeProvider>
      </QueryClientProvider>
    </MemoryRouter>,
  );
}

describe("ChannelsSettingsPage", () => {
  it("opens native wake rules from the shared key dialog on a hosted Web client", async () => {
    let connected = false;
    const POST = vi.fn(
      async (
        path: string,
        options: { body: { action: string; key?: string } },
      ) => {
        expect(path).toBe("/v0/wechat-bot");
        if (options.body.action === "connect") {
          if (options.body.key !== "fixture-key")
            throw new TeamHubError({
              status: 403,
              code: "FORBIDDEN",
              message: "private",
            });
          connected = true;
        }
        return {
          data: {
            available: true,
            connected,
            enabled: false,
            revision: "r1",
            items: [],
            policy: {
              dmPolicy: "disabled",
              allowFrom: [],
              groupPolicy: "disabled",
              groupAllowFrom: [],
              groups: {},
            },
          },
        };
      },
    );
    renderPage({
      GET: vi.fn(async () => ({ data: { available: true, bindings: [] } })),
      POST,
    });
    const toggle = await screen.findByRole("switch", {
      name: "Use WeChat Bot",
    });
    expect(toggle).not.toBeChecked();
    expect(toggle).toHaveClass("agent-connector-switch");
    expect(screen.getByRole("switch", { name: "Use WeChat" })).toBeVisible();
    expect(screen.queryByRole("button", { name: "WeChat Bot" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Connect" })).toBeNull();
    fireEvent.click(toggle);
    const dialog = screen.getByRole("dialog", { name: "Connect WeChat Bot" });
    function submit(key: string) {
      fireEvent.change(screen.getByLabelText("Management key"), {
        target: { value: key },
      });
      fireEvent.submit(dialog.querySelector("form")!);
    }
    submit("bad");
    expect(
      await screen.findByText("The management key was rejected."),
    ).toBeVisible();
    expect(screen.queryByText("private")).toBeNull();
    submit("fixture-key");
    expect(
      await screen.findByRole("heading", { name: "Wake rules" }),
    ).toBeVisible();
    expect(screen.queryByRole("heading", { name: "Channels" })).toBeNull();
    expect(document.querySelector("iframe")).toBeNull();
    expect(POST.mock.calls.map(([, options]) => options.body)).toEqual([
      { action: "status" },
      { action: "connect", key: "bad" },
      { action: "connect", key: "fixture-key" },
      { action: "directory" },
    ]);
    fireEvent.click(screen.getByRole("button", { name: "Back to channels" }));
    expect(
      screen.getByRole("switch", { name: "Use WeChat Bot" }),
    ).not.toBeChecked();
    fireEvent.click(screen.getByRole("button", { name: "WeChat Bot" }));
    expect(screen.getByRole("heading", { name: "Wake rules" })).toBeVisible();
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("keeps the independent WeChat card when the bot is not provisioned", async () => {
    const POST = vi.fn(async () => ({ data: { available: false } }));
    renderPage({
      GET: vi.fn(async () => ({ data: { available: true, bindings: [] } })),
      POST,
    });
    await waitFor(() =>
      expect(screen.getByRole("switch", { name: "Use WeChat" })).toBeEnabled(),
    );
    expect(screen.queryByRole("switch", { name: "Use WeChat Bot" })).toBeNull();
    expect(POST).toHaveBeenCalledTimes(1);
  });

  it("shows both WeChat and iMessage cards together on desktop and lets users pair WeChat via QR", async () => {
    vi.stubGlobal("lingerDesktop", {
      imessage: {
        getStatus: vi.fn(async () => ({
          enabled: true,
          handles: ["me@icloud.com"],
          runtime: "ready",
          fullDisk: "granted",
          messagesAutomation: "granted",
          iMessageSignedIn: "yes",
          iMessageAccount: "mac@icloud.com",
          ready: true,
          bridge: "running",
        })),
        onStatus: vi.fn(() => () => {}),
        set: vi.fn(),
        act: vi.fn(),
      },
    });
    const api = {
      GET: vi.fn(async () => ({
        data: {
          available: true,
          supported_providers: ["wechat"],
          bindings: [],
        },
      })),
      POST: vi.fn(async () => ({
        data: {
          pairing_id: "pair_1",
          provider: "wechat",
          status: "waiting_scan",
          qr_code_url: "https://ilinkai.weixin.qq.com/qr/test",
        },
      })),
      PATCH: vi.fn(),
      DELETE: vi.fn(),
    };
    try {
      renderPage(api);
      expect(
        await screen.findByRole("heading", { name: "Channels" }),
      ).toBeVisible();
      expect(screen.getByText("WeChat")).toBeVisible();
      expect(
        await screen.findByRole("switch", { name: "Use iMessage" }),
      ).toBeChecked();
      expect(screen.getByText("mac@icloud.com")).toBeVisible();

      const expand = screen.getAllByRole("button", {
        name: /iMessage/i,
        expanded: false,
      })[0]!;
      fireEvent.click(expand);
      expect(expand).toHaveAttribute("aria-expanded", "true");
      expect(screen.getByText("me@icloud.com")).toBeInTheDocument();

      expect(screen.queryByRole("button", { name: "Connect" })).toBeNull();
      expect(screen.queryAllByRole("button", { name: /WeChat/i })).toEqual([]);

      const weChatSwitch = screen.getByRole("switch", { name: "Use WeChat" });
      expect(weChatSwitch).not.toBeChecked();
      await waitFor(() => expect(weChatSwitch).toBeEnabled());
      fireEvent.click(weChatSwitch);
      expect(
        await screen.findByRole("dialog", { name: "Connect WeChat" }),
      ).toBeVisible();
      expect(
        await screen.findByRole("img", { name: "WeChat pairing QR code" }),
      ).toBeVisible();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("shows connected WeChat details and supports toggling and disconnecting", async () => {
    let enabled = true;
    const api = {
      GET: vi.fn(async () => ({
        data: {
          available: true,
          supported_providers: ["wechat"],
          bindings: [
            {
              id: "imc_1",
              provider: "wechat",
              enabled,
              runtime_status: enabled ? "connected" : "disconnected",
              remote_user_id: "u_123@im.wechat",
            },
          ],
        },
      })),
      POST: vi.fn(),
      PATCH: vi.fn(async () => {
        enabled = false;
        return {
          data: {
            id: "imc_1",
            provider: "wechat",
            enabled: false,
            runtime_status: "disconnected",
            remote_user_id: "u_123@im.wechat",
          },
        };
      }),
      DELETE: vi.fn(async () => ({})),
    };

    renderPage(api);
    expect(await screen.findByText("Connected")).toBeVisible();
    const toggle = screen.getByRole("switch", { name: "Use WeChat" });
    expect(toggle).toBeChecked();

    const expand = screen.getAllByRole("button", {
      name: /WeChat/i,
      expanded: false,
    })[0]!;
    fireEvent.click(expand);
    expect(expand).toHaveAttribute("aria-expanded", "true");

    fireEvent.click(screen.getByRole("button", { name: "Disconnect" }));
    await waitFor(() =>
      expect(api.DELETE).toHaveBeenCalledWith("/v0/channels/{provider}", {
        params: { path: { provider: "wechat" } },
      }),
    );

    fireEvent.click(toggle);
    await waitFor(() =>
      expect(api.PATCH).toHaveBeenCalledWith("/v0/channels/{provider}", {
        params: { path: { provider: "wechat" } },
        body: { enabled: false },
      }),
    );
    // Paused WeChat collapses on toggle-off but keeps its expand trigger so
    // Account ID, Reconnect, and Disconnect remain accessible while paused.
    await waitFor(() =>
      expect(
        screen.getAllByRole("button", { name: /WeChat/i, expanded: false }),
      ).not.toHaveLength(0),
    );
    fireEvent.click(
      screen.getAllByRole("button", { name: /WeChat/i, expanded: false })[0]!,
    );
    expect(screen.getByRole("button", { name: "Disconnect" })).toBeVisible();
  });

  it("auto-expands WeChat card on error, surfaces toggle errors when paused, and keeps verify-code form alive on invalid code", async () => {
    const api = {
      GET: vi.fn(async () => ({
        data: {
          available: true,
          supported_providers: ["wechat"],
          bindings: [
            {
              id: "imc_paused",
              provider: "wechat",
              enabled: false,
              runtime_status: "disconnected",
              remote_user_id: "u_paused@im.wechat",
            },
          ],
        },
      })),
      POST: vi.fn(async (path: string) => {
        if (path === "/v0/channels/{provider}/pairings") {
          return {
            data: {
              pairing_id: "pair_verify",
              provider: "wechat",
              status: "need_verify_code",
              qr_code_url: "https://ilinkai.weixin.qq.com/qr/verify",
            },
          };
        }
        return {
          data: {
            pairing_id: "pair_verify",
            provider: "wechat",
            status: "need_verify_code",
            qr_code_url: "https://ilinkai.weixin.qq.com/qr/verify",
          },
        };
      }),
      PATCH: vi.fn(async () => {
        throw new TeamHubError({
          code: "INTERNAL",
          message: "Failed",
          status: 500,
        });
      }),
      DELETE: vi.fn(),
    };

    renderPage(api);
    const toggle = await screen.findByRole("switch", { name: "Use WeChat" });
    await waitFor(() => expect(toggle).toBeEnabled());
    // Expand while paused to access Reconnect.
    const expand = screen.getAllByRole("button", {
      name: /WeChat/i,
      expanded: false,
    })[0]!;
    fireEvent.click(expand);
    expect(expand).toHaveAttribute("aria-expanded", "true");
    fireEvent.click(toggle);
    expect(
      await screen.findByText("Could not update channel. Try again."),
    ).toBeVisible();

    // Open Reconnect modal in need_verify_code state and submit a wrong code:
    // QR and verify-code form stay visible with inline error feedback.
    fireEvent.click(screen.getByRole("button", { name: "Reconnect" }));
    const codeInput = await screen.findByPlaceholderText("Verification code");
    fireEvent.change(codeInput, { target: { value: "000000" } });
    fireEvent.click(screen.getByRole("button", { name: "Verify" }));
    expect(
      await screen.findByText("Invalid verification code. Try again."),
    ).toBeVisible();
    expect(
      screen.getByRole("img", { name: "WeChat pairing QR code" }),
    ).toBeVisible();
  });

  it("hides stale QR code when polling fails with 404 and stops polling", async () => {
    vi.useFakeTimers();
    try {
      let pollCalls = 0;
      const api = {
        GET: vi.fn((path: string) => {
          if (path === "/v0/channels/pairings/{pairingId}") {
            pollCalls += 1;
            return Promise.reject(
              new TeamHubError({
                code: "NOT_FOUND",
                message: "Pairing not found",
                status: 404,
              }),
            );
          }
          return Promise.resolve({
            data: {
              available: true,
              supported_providers: ["wechat"],
              bindings: [],
            },
          });
        }),
        POST: vi.fn(async () => ({
          data: {
            pairing_id: "pair_live",
            provider: "wechat",
            status: "waiting_scan",
            qr_code_url: "https://ilinkai.weixin.qq.com/qr/live",
          },
        })),
        PATCH: vi.fn(),
        DELETE: vi.fn(),
      };

      renderPage(api);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      fireEvent.click(screen.getByRole("switch", { name: "Use WeChat" }));
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(
        screen.getByRole("img", { name: "WeChat pairing QR code" }),
      ).toBeVisible();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(1_600);
      });
      expect(pollCalls).toBe(1);
      // Dead QR code is hidden on failure so users cannot scan an expired/failed code.
      expect(
        screen.queryByRole("img", { name: "WeChat pairing QR code" }),
      ).toBeNull();
      expect(
        screen.getByText("Pairing failed. Refresh the QR code to try again."),
      ).toBeVisible();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(10_000);
      });
      expect(pollCalls).toBe(1);
    } finally {
      vi.useRealTimers();
    }
  });
});
