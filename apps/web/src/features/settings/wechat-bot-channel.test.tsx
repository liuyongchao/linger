import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { TeamHubError } from "@/features/teamhub/teamhub-error";
import {
  TeamHubRuntimeProvider,
  type TeamHubRuntime,
} from "@/features/teamhub/teamhub-runtime";

import { useWeChatBotChannel } from "./wechat-bot-channel";
import type { BotState, BotRequest, WakePolicy } from "./wechat-bot-api";

const policy: WakePolicy = {
  dmPolicy: "allowlist",
  allowFrom: ["wx-a"],
  groupPolicy: "allowlist",
  groupAllowFrom: [],
  groups: {
    "*": { enabled: false, requireMention: true, allowFrom: ["wx-b"] },
    "1@chatroom": { enabled: true, groupPolicy: "open" },
  },
};
const paused: BotState = {
  available: true,
  connected: true,
  enabled: false,
  policy,
  revision: "r1",
};
const running = { ...paused, enabled: true, revision: "r2" };
const items = [
  { id: "wx-a", name: "Alice", kind: "contact" },
  { id: "wx-b", name: "Ben", kind: "contact" },
  { id: "1@chatroom", name: "Riders", kind: "group" },
  { id: "2@chatroom", name: "Hikers", kind: "group" },
] as const;

function Channel() {
  const bot = useWeChatBotChannel();
  return (
    <>
      <div hidden={bot.expanded}>{bot.card}</div>
      {bot.view}
      {bot.dialog}
    </>
  );
}

async function setup(
  handler: (body: BotRequest) => BotState | Promise<BotState>,
) {
  const calls: BotRequest[] = [];
  const api = {
    POST: vi.fn(async (path: string, { body }: { body: BotRequest }) => {
      expect(path).toBe("/v0/wechat-bot");
      calls.push(body);
      return { data: await handler(body) };
    }),
  };
  const runtime = { client: { api } } as unknown as TeamHubRuntime;
  const queries = new QueryClient();
  const element = (
    <QueryClientProvider client={queries}>
      <TeamHubRuntimeProvider runtime={runtime}>
        <Channel />
      </TeamHubRuntimeProvider>
    </QueryClientProvider>
  );
  const view = render(element);
  const toggle = await screen.findByRole("switch", { name: "Use WeChat Bot" });
  return {
    calls,
    toggle,
    view,
    rerender: () =>
      view.rerender(
        <QueryClientProvider client={queries}>
          <TeamHubRuntimeProvider runtime={runtime}>
            <Channel />
          </TeamHubRuntimeProvider>
        </QueryClientProvider>,
      ),
  };
}
function click(name: string) {
  fireEvent.click(screen.getByRole("button", { name }));
}
async function choose(label: string, name: string) {
  fireEvent.click(screen.getByRole("combobox", { name: label }));
  fireEvent.click(await screen.findByRole("option", { name }));
}
function defaults(body: BotRequest): BotState {
  if (body.action === "avatars") return { available: true, avatars: {} };
  if (body.action === "directory")
    return { available: true, items: [...items] };
  return paused;
}

function pendingStatus() {
  let resolve!: (state: BotState) => void;
  let reject!: (error: Error) => void;
  const promise = new Promise<BotState>((complete, fail) => {
    resolve = complete;
    reject = fail;
  });
  return { promise, resolve, reject };
}

afterEach(() => vi.useRealTimers());

describe("WeChat Bot server control", () => {
  it("keeps one focus listener across unrelated renders and removes it on unmount", async () => {
    const add = vi.spyOn(window, "addEventListener");
    const remove = vi.spyOn(window, "removeEventListener");
    try {
      const { view, rerender } = await setup(defaults);
      const listeners = () =>
        add.mock.calls.filter(([name]) => String(name) === "focus");
      const original = listeners();
      expect(original.length).toBeGreaterThan(0);
      rerender();
      expect(listeners()).toEqual(original);
      view.unmount();
      for (const [, listener] of original)
        expect(
          remove.mock.calls.filter(
            ([event, fn]) => String(event) === "focus" && fn === listener,
          ),
        ).toHaveLength(1);
    } finally {
      add.mockRestore();
      remove.mockRestore();
    }
  });

  it("disables unavailable status and retries on focus without enabling intake", async () => {
    let state: BotState = { ...paused, enabled: undefined };
    const { calls, toggle } = await setup(() => state);
    expect(toggle).toBeDisabled();
    expect(toggle).toHaveAccessibleDescription(/Cannot confirm/);
    state = running;
    fireEvent.focus(window);
    await waitFor(() => expect(toggle).toBeChecked());
    expect(toggle).toBeEnabled();
    expect(calls).toEqual([{ action: "status" }, { action: "status" }]);
  });

  it("displays acknowledged writes only and reads back an uncertain write", async () => {
    const pending = pendingStatus();
    let state = paused;
    const { calls, toggle } = await setup((body) =>
      body.action === "control" ? pending.promise : state,
    );
    fireEvent.click(toggle);
    await waitFor(() =>
      expect(calls.at(-1)).toEqual({
        action: "control",
        revision: "r1",
        enabled: true,
      }),
    );
    expect(toggle).not.toBeChecked();
    expect(toggle).toBeDisabled();
    fireEvent.focus(window);
    expect(calls).toHaveLength(2);
    state = running;
    pending.reject(new Error("timeout"));
    await waitFor(() => expect(toggle).toBeChecked());
    expect(toggle).toBeEnabled();
    expect(calls).toEqual([
      { action: "status" },
      { action: "control", revision: "r1", enabled: true },
      { action: "status" },
    ]);
    expect(screen.getByRole("alert")).toBeVisible();
  });

  it("prevents an older foreground read from rolling back a newer write", async () => {
    const late = pendingStatus();
    let count = 0;
    const { calls, toggle } = await setup((body) =>
      body.action === "control"
        ? running
        : ++count === 1
          ? paused
          : late.promise,
    );
    fireEvent.focus(window);
    await waitFor(() => expect(calls).toHaveLength(2));
    fireEvent.click(toggle);
    await waitFor(() => expect(toggle).toBeChecked());
    await act(async () => late.resolve(paused));
    expect(toggle).toBeChecked();
  });

  it("refreshes on Back and preserves authenticated access while paused", async () => {
    let current = paused;
    const { toggle } = await setup((body) =>
      body.action === "status" ? current : defaults(body),
    );
    click("WeChat Bot");
    expect(screen.getByText("Paused")).toBeVisible();
    current = running;
    click("Back to channels");
    await waitFor(() => expect(toggle).toBeChecked());
    click("WeChat Bot");
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("polls for changes, hides the entry on revoked access and cleans up on unmount", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    let state = paused;
    const { calls, view, toggle } = await setup(() => state);
    state = running;
    await act(async () => vi.advanceTimersByTimeAsync(30_000));
    await waitFor(() => expect(toggle).toBeChecked());
    state = { available: false };
    fireEvent.focus(window);
    await waitFor(() => expect(toggle).not.toBeInTheDocument());
    view.unmount();
    await act(async () => vi.advanceTimersByTimeAsync(60_000));
    expect(calls).toHaveLength(3);
  });
});

describe("WeChat Bot wake rules", () => {
  it("edits the wildcard independently and supports removing one override", async () => {
    const { calls } = await setup(defaults);
    click("WeChat Bot");
    click("Edit rule for Default group rule");
    await choose("Allow this group", "Allow");
    await choose("Mention in group", "No @mention needed");
    click("Done");
    fireEvent.click(
      await screen.findByRole("button", { name: "Edit rule for Riders" }),
    );
    click("Remove rule");
    click("Save");
    await waitFor(() =>
      expect(calls.find((c) => c.action === "policy")?.policy?.groups).toEqual({
        "*": { enabled: true, requireMention: false, allowFrom: ["wx-b"] },
      }),
    );
  });

  it("fetches names and avatars in pages and keeps IDs not present in the current directory", async () => {
    const directory = Array.from({ length: 25 }, (_, i) => ({
      id: "contact_" + i,
      name: "Nickname " + i,
      kind: "contact" as const,
    }));
    const { calls } = await setup((body) =>
      body.action === "directory"
        ? { available: true, items: directory }
        : defaults(body),
    );
    click("WeChat Bot");
    click("Choose private contacts");
    const dialog = screen.getByRole("dialog");
    expect(
      await within(dialog).findByRole("button", { name: /wx-a/ }),
    ).toHaveAttribute("aria-pressed", "true");
    fireEvent.click(
      await within(dialog).findByRole("button", { name: "Next page" }),
    );
    expect(
      await within(dialog).findByRole("button", { name: /Nickname 14/ }),
    ).toBeVisible();
    fireEvent.change(within(dialog).getByRole("searchbox"), {
      target: { value: "contact_24" },
    });
    fireEvent.click(
      await within(dialog).findByRole("button", { name: /Nickname 24/ }),
    );
    click("Done");
    click("Save");
    await waitFor(() =>
      expect(
        calls.find((c) => c.action === "policy")?.policy?.allowFrom,
      ).toEqual(["wx-a", "contact_24"]),
    );
    const requested = calls
      .filter((c) => c.action === "avatars")
      .map((c) => c.ids ?? []);
    expect(requested.every((ids) => ids.length <= 10)).toBe(true);
    expect(requested.some((ids) => ids.includes("contact_23"))).toBe(false);
  });

  it("shows cached portraits during refresh and keeps missing and timed-out entries", async () => {
    const cached = "data:image/png;base64,AAAA";
    const fresh = "data:image/png;base64,BBBB";
    const pending = pendingStatus();
    let fail = false;
    await setup((body) => {
      if (body.action !== "avatars") return defaults(body);
      if (!body.refresh)
        return { available: true, avatars: { "wx-a": cached, "wx-b": cached } };
      if (fail) throw new Error("Timeout");
      return pending.promise;
    });
    click("WeChat Bot");
    click("Choose private contacts");
    const dialog = within(screen.getByRole("dialog"));
    const alice = await dialog.findByRole("button", { name: /Alice/ });
    const ben = await dialog.findByRole("button", { name: /Ben/ });
    const refresh = dialog.getByRole("button", {
      name: "Refresh names and avatars",
    });
    await waitFor(() =>
      expect(ben.querySelector("img")).toHaveAttribute("src", cached),
    );
    expect(refresh).toBeDisabled();
    pending.resolve({ available: true, avatars: { "wx-a": fresh } });
    await waitFor(() =>
      expect(alice.querySelector("img")).toHaveAttribute("src", fresh),
    );
    expect(ben.querySelector("img")).toHaveAttribute("src", cached);
    fail = true;
    fireEvent.click(refresh);
    await waitFor(() => expect(refresh).toBeEnabled());
    expect(alice.querySelector("img")).toHaveAttribute("src", fresh);
    expect(ben.querySelector("img")).toHaveAttribute("src", cached);
  });

  it("refreshes only rendered identities and persists selected IDs with explicit overrides", async () => {
    let saved: BotRequest | undefined;
    let photo = "data:image/png;base64,AAAA";
    const { calls } = await setup((body) => {
      if (body.action === "avatars")
        return {
          available: true,
          avatars: { "wx-b": photo, "wx-a": "https://example.invalid/a" },
        };
      if (body.action === "policy") {
        saved = body;
        return { ...paused, policy: body.policy, revision: "r3" };
      }
      return defaults(body);
    });
    click("WeChat Bot");
    click("Choose private contacts");
    const dialog = screen.getByRole("dialog", { name: "Choose contacts" });
    const contact = await within(dialog).findByRole("button", { name: /Ben/ });
    await waitFor(() =>
      expect(contact.querySelector("img")).toHaveAttribute("src", photo),
    );
    expect(document.querySelector('img[src^="http"]')).toBeNull();
    photo = "data:image/png;base64,BBBB";
    click("Refresh names and avatars");
    await waitFor(() =>
      expect(contact.querySelector("img")).toHaveAttribute("src", photo),
    );
    fireEvent.click(contact);
    click("Done");
    click("Add group");
    fireEvent.click(await screen.findByRole("button", { name: /Hikers/ }));
    await choose("Mention in group", "No @mention needed");
    await choose("Who can wake the bot", "Selected contacts");
    fireEvent.click(
      within(screen.getByRole("dialog")).getByRole("button", {
        name: "Choose group members",
      }),
    );
    fireEvent.click(await screen.findByRole("button", { name: /Alice/ }));
    click("Done");
    click("Done");
    click("Save");
    await waitFor(() =>
      expect(saved).toEqual({
        action: "policy",
        revision: "r1",
        policy: {
          ...policy,
          allowFrom: ["wx-a", "wx-b"],
          groups: {
            ...policy.groups,
            "2@chatroom": {
              enabled: true,
              requireMention: false,
              groupPolicy: "allowlist",
              allowFrom: ["wx-a"],
            },
          },
        },
      }),
    );
    const batches = calls.filter((c) => c.action === "avatars");
    expect(batches.every((c) => c.ids && c.ids.length <= 10)).toBe(true);
    expect(batches.some((c) => c.refresh && c.ids?.includes("wx-b"))).toBe(
      true,
    );
    expect(
      batches.some((c) => c.refresh === false && c.ids?.includes("wx-b")),
    ).toBe(true);
    expect(calls.some((c) => c.action === "control")).toBe(false);
  });

  it("preserves the default member list when editing a group and handles an explicit empty override", async () => {
    let saved: BotRequest | undefined;
    await setup((body) => {
      if (body.action === "policy") saved = body;
      return defaults(body);
    });
    click("WeChat Bot");
    fireEvent.click(
      await screen.findByRole("button", { name: "Edit rule for Riders" }),
    );
    fireEvent.click(
      within(screen.getByRole("dialog")).getByRole("button", {
        name: "Choose group members",
      }),
    );
    click("Done");
    click("Done");
    click("Save");
    await waitFor(() =>
      expect(saved?.policy?.groups["1@chatroom"]).toEqual({
        ...policy.groups["1@chatroom"],
        allowFrom: [],
      }),
    );
    expect(saved?.policy?.groups["*"]).toEqual(policy.groups["*"]);
  });

  it("retains a conflicting draft without silently rebasing or overwriting the server", async () => {
    let state = paused;
    const { calls } = await setup((body) => {
      if (body.action === "status") return state;
      if (body.action === "policy") {
        state = running;
        throw new TeamHubError({
          status: 409,
          code: "CONFLICT",
          message: "stale",
        });
      }
      return defaults(body);
    });
    click("WeChat Bot");
    await choose("Private chats", "Nobody");
    click("Save");
    expect(await screen.findByText(/Settings changed elsewhere/)).toBeVisible();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    expect(
      screen.getByRole("combobox", { name: "Private chats" }),
    ).toHaveTextContent("Nobody");
    click("Discard changes");
    expect(
      screen.getByRole("combobox", { name: "Private chats" }),
    ).toHaveTextContent("Selected contacts");
    expect(calls.filter((c) => c.action === "policy")).toHaveLength(1);
  });
});
