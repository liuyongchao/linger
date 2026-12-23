import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { TeamHubRuntimeProvider } from "@/features/teamhub/teamhub-runtime";
import { createTestTeamHubRuntime } from "@/test/teamhub-test-runtime";

import { CcdtPanel } from "./ccdt-panel";
import type { CcdtConnectionView } from "./ccdt-queries";

const tenantId = "tenant-northstar";
const ccdtPath = "/v0/tenants/{tenantId}/ccdt-connection";
const ccdtComputerPath =
  "/v0/tenants/{tenantId}/ccdt-connection/computers/{computerId}";

function connection(configured = true): CcdtConnectionView {
  return {
    computers: [
      {
        computer_id: "computer-office",
        display_name: "Office PC",
        model_count: 13,
        state: "ready",
        version: "0.3.30",
      },
      {
        computer_id: "computer-lab",
        display_name: "Lab PC",
        model_count: 0,
        state: "disabled",
      },
    ],
    configured,
    fingerprint: "AA:BB",
    revision: 3,
    server_url: "wss://ccdt.example.test/ws",
    storage_available: true,
  };
}

function renderPanel(view: CcdtConnectionView) {
  const runtime = createTestTeamHubRuntime();
  runtime.server.on("GET", ccdtPath, () => view);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={queryClient}>
      <TeamHubRuntimeProvider runtime={runtime}>
        <CcdtPanel tenantId={tenantId} />
      </TeamHubRuntimeProvider>
    </QueryClientProvider>,
  );
  return runtime;
}

describe("CcdtPanel computer switches", () => {
  afterEach(cleanup);

  it("shows one switch per Computer, on unless CCDT is switched off for it", async () => {
    renderPanel(connection());
    const office = await screen.findByRole("switch", {
      name: "Use CCDT on Office PC",
    });
    const lab = screen.getByRole("switch", { name: "Use CCDT on Lab PC" });
    expect(office).toBeChecked();
    expect(lab).not.toBeChecked();
    const labRow = lab.closest("[data-ccdt-computer]") as HTMLElement;
    expect(within(labRow).getByText("Off")).toBeInTheDocument();
  });

  it("signs a Computer out when its switch is turned off", async () => {
    const runtime = renderPanel(connection());
    runtime.server.on("PUT", ccdtComputerPath, ({ params }) => ({
      computer_id: params.computerId,
      display_name: "Office PC",
      model_count: 0,
      state: "disabled",
    }));
    const office = await screen.findByRole("switch", {
      name: "Use CCDT on Office PC",
    });
    fireEvent.click(office);
    await waitFor(() => expect(office).not.toBeChecked());
    const [sent] = runtime.server.requestsTo("PUT", ccdtComputerPath);
    expect(new URL(sent!.url).pathname).toBe(
      `/v0/tenants/${tenantId}/ccdt-connection/computers/computer-office`,
    );
    expect(await sent!.clone().json()).toEqual({ enabled: false });
  });

  it("keeps showing the switch, busy, while the Computer answers", async () => {
    const runtime = renderPanel(connection());
    let answer: (value: unknown) => void = () => {};
    runtime.server.on(
      "PUT",
      ccdtComputerPath,
      () => new Promise((resolve) => (answer = resolve)),
    );
    const lab = await screen.findByRole("switch", {
      name: "Use CCDT on Lab PC",
    });
    fireEvent.click(lab);
    await waitFor(() => expect(lab).toHaveAttribute("aria-busy", "true"));
    expect(lab).toBeDisabled();
    answer({
      computer_id: "computer-lab",
      display_name: "Lab PC",
      model_count: 13,
      state: "ready",
    });
    await waitFor(() => expect(lab).toHaveAttribute("aria-busy", "false"));
    expect(lab).toBeChecked();
  });

  it("signs a Computer back in when its switch is turned on", async () => {
    const runtime = renderPanel(connection());
    runtime.server.on("PUT", ccdtComputerPath, ({ params }) => ({
      computer_id: params.computerId,
      display_name: "Lab PC",
      model_count: 13,
      state: "ready",
      version: "0.3.30",
    }));
    const lab = await screen.findByRole("switch", {
      name: "Use CCDT on Lab PC",
    });
    fireEvent.click(lab);
    await waitFor(() => expect(lab).toBeChecked());
    const [sent] = runtime.server.requestsTo("PUT", ccdtComputerPath);
    expect(await sent!.clone().json()).toEqual({ enabled: true });
  });

  it("keeps the switches off-limits until a connection is saved", async () => {
    renderPanel({ ...connection(false), computers: connection().computers });
    const office = await screen.findByRole("switch", {
      name: "Use CCDT on Office PC",
    });
    expect(office).toBeDisabled();
  });
});

describe("CcdtPanel disconnect", () => {
  afterEach(cleanup);

  it("keeps the buttons in place and asks for confirmation below them", async () => {
    const runtime = renderPanel(connection());
    runtime.server.on("DELETE", ccdtPath, () => ({
      computers: [],
      configured: false,
      storage_available: true,
    }));
    const disconnect = await screen.findByRole("button", {
      name: "Disconnect",
    });
    const bar = disconnect.parentElement as HTMLElement;
    const before = within(bar)
      .getAllByRole("button")
      .map((button) => button.textContent);
    fireEvent.click(disconnect);
    const confirm = await screen.findByRole("button", {
      name: "Disconnect now",
    });
    // The row of buttons did not change, and the confirmation sits apart.
    expect(
      within(bar)
        .getAllByRole("button")
        .map((button) => button.textContent),
    ).toEqual(before);
    expect(bar.contains(confirm)).toBe(false);
    expect(runtime.server.requestsTo("DELETE", ccdtPath)).toHaveLength(0);
    fireEvent.click(confirm);
    await waitFor(() =>
      expect(runtime.server.requestsTo("DELETE", ccdtPath)).toHaveLength(1),
    );
  });

  it("closes the confirmation on Cancel without disconnecting", async () => {
    const runtime = renderPanel(connection());
    fireEvent.click(await screen.findByRole("button", { name: "Disconnect" }));
    fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
    await waitFor(() =>
      expect(
        screen.queryByRole("button", { name: "Disconnect now" }),
      ).not.toBeInTheDocument(),
    );
    expect(runtime.server.requestsTo("DELETE", ccdtPath)).toHaveLength(0);
  });
});
