import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import type {
  BotAuthorization,
  BotRequest,
  BotState,
  DirectoryItem,
} from "@/features/settings/wechat-bot-api";
import { TeamHubError } from "@/features/teamhub/teamhub-error";
import {
  TeamHubRuntimeProvider,
  type TeamHubRuntime,
} from "@/features/teamhub/teamhub-runtime";
import type { TeamHubMessage } from "@/features/teamhub/teamhub-types";

import { WeChatAuthorization } from "./wechat-authorization";

const group: DirectoryItem = {
  id: "1@chatroom",
  kind: "group",
  name: "Book club",
};
const second: DirectoryItem = {
  id: "2@chatroom",
  kind: "group",
  name: "Hiking",
};
const friend: DirectoryItem = {
  id: "wxid_1",
  kind: "contact",
  name: "Chris",
  remark: "CJ",
  nickname: "Chris",
};
const routine = {
  id: "daily",
  room_id: "room",
  mention_actor_id: "peer",
  enabled: true,
  name: "Afternoon digest",
  instruction: "Use the wechat-digest Skill",
  revision: 10,
  cadence: { kind: "daily", timezone: "Asia/Shanghai", hour: 15, minute: 0 },
};
const proposal: BotAuthorization = {
  id: "draft",
  state: "pending",
  proposal: { mode: "digest", names: [group.name] },
};
function available(...authorizations: BotAuthorization[]): BotState {
  return { available: true, enabled: true, authorizations };
}

function setup(
  respond: (body: BotRequest) => BotState,
  items: DirectoryItem[] = [
    group,
    friend,
    { ...second, last_active_at: "2026-02-15T14:24:00Z" },
  ],
) {
  const calls: BotRequest[] = [];
  const api = {
    POST: async (path: string, { body }: { body: BotRequest }) => {
      expect(path).toBe("/v0/wechat-bot");
      calls.push(body);
      if (body.action === "avatars")
        return { data: { available: true, avatars: {} } };
      if (body.action === "directory")
        return { data: { available: true, items } };
      return { data: respond(body) };
    },
    GET: async (path: string) => {
      expect(path).toBe("/v0/rooms/{roomId}/routines");
      return {
        data: {
          items: [
            routine,
            {
              ...routine,
              id: "other-task",
              name: "Weather",
              instruction: "Forecast",
            },
            {
              ...routine,
              id: "other",
              name: "Other",
              mention_actor_id: "other",
            },
          ],
          page: { has_more: false },
        },
      };
    },
  };
  const runtime = { client: { api } } as unknown as TeamHubRuntime;
  const queries = new QueryClient();
  const element = (author?: string) => (
    <QueryClientProvider client={queries}>
      <TeamHubRuntimeProvider runtime={runtime}>
        <WeChatAuthorization
          agentId="peer"
          tenantId="tenant"
          roomId="room"
          messages={
            author
              ? [
                  {
                    id: "reply",
                    author: { id: author },
                    message_kind: "conversation",
                  } as TeamHubMessage,
                ]
              : []
          }
        />
      </TeamHubRuntimeProvider>
    </QueryClientProvider>
  );
  const view = render(element());
  return { calls, reply: (actor: string) => view.rerender(element(actor)) };
}
function click(name: string) {
  fireEvent.click(screen.getByRole("button", { name }));
}
const approve = "Confirm authorization";
const flexible = /Allow changes on my request/;
const activeDigest: BotAuthorization = {
  id: "grant",
  state: "active",
  routine_id: routine.id,
  routine_revision: "10",
  targets: [group, second],
  proposal: { mode: "digest", time: "15:00", timezone: "Asia/Shanghai" },
};

describe("Private WeChat consent", () => {
  it("does not query chats, poll or open a dialog for an unrelated room", async () => {
    const { calls, reply } = setup(() => ({ available: false }));
    await waitFor(() =>
      expect(calls).toEqual([{ action: "authorizations", room_id: "room" }]),
    );
    reply("peer");
    fireEvent.focus(window);
    expect(calls).toHaveLength(1);
    expect(screen.queryByRole("dialog")).toBeNull();
  });
  it("opens on the agent reply and requires one explicit approval for two groups and the visible Routine revision", async () => {
    let pending = false;
    const { calls, reply } = setup((body) =>
      body.action === "authorizations" && pending
        ? available(proposal)
        : available(),
    );
    await waitFor(() => expect(calls).toHaveLength(1));
    pending = true;
    reply("human");
    expect(calls).toHaveLength(1);
    reply("peer");
    expect(
      await screen.findByRole("checkbox", { name: /Book club/ }),
    ).toBeChecked();
    expect(screen.queryByText("CJ")).toBeNull();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryByRole("searchbox")).toBeNull();
    expect(screen.queryByText("Hiking")).toBeNull();
    click("Edit");
    expect(screen.getByRole("combobox")).toHaveTextContent(routine.name);
    click("Done");
    click("Change chats");
    expect(screen.getByText(/Reuse/)).toBeInTheDocument();
    expect(calls).toContainEqual({ action: "directory", recent: true });
    expect(calls.some((row) => row.action === "authorize")).toBe(false);
    expect(document.body.textContent).not.toMatch(/@chatroom|wxid_/);
    fireEvent.click(screen.getByRole("checkbox", { name: /Hiking/ }));
    click(approve);
    await screen.findByText(/authorization saved/);
    expect(calls.filter((row) => row.action === "authorize")).toEqual([
      {
        action: "authorize",
        room_id: "room",
        authorization_id: proposal.id,
        routine_id: routine.id,
        routine_revision: "10",
        targets: [group, second],
        proposal: { mode: "digest", time: "15:00", timezone: "Asia/Shanghai" },
      },
    ]);
  });
  it("opens on foreground, retains selected people across search and submits only exact edited text and recipient identities", async () => {
    let pending = false;
    const { calls } = setup((body) =>
      body.action === "authorizations" && pending
        ? available({
            ...proposal,
            proposal: {
              mode: "text",
              time: "08:00",
              names: ["CJ"],
              text: "Hello",
            },
          })
        : available(),
    );
    await waitFor(() => expect(calls).toHaveLength(1));
    pending = true;
    fireEvent.focus(window);
    expect(
      await screen.findByRole("checkbox", { name: /CJ.*Private.*Chris/ }),
    ).toBeChecked();
    expect(screen.getByText("Hello")).toBeInTheDocument();
    click("Change chats");
    fireEvent.change(screen.getByRole("searchbox"), {
      target: { value: group.name },
    });
    fireEvent.click(screen.getByRole("checkbox", { name: /Book club/ }));
    click("Edit");
    fireEvent.change(screen.getByLabelText("Daily at"), {
      target: { value: "07:35" },
    });
    fireEvent.change(screen.getByLabelText("Message"), {
      target: { value: "Hello!\nHave fun." },
    });
    click(approve);
    await screen.findByText(/authorization saved/);
    expect(calls.find((row) => row.action === "authorize")).toEqual({
      action: "authorize",
      room_id: "room",
      authorization_id: "draft",
      proposal: {
        mode: "text",
        time: "07:35",
        timezone: "Asia/Shanghai",
        text: "Hello!\nHave fun.",
      },
      targets: [{ id: friend.id, kind: friend.kind, name: friend.name }, group],
    });
  });
  it("upgrades the selected daily Routine only after the owner reviews the recipients and opts in", async () => {
    const { calls } = setup((body) =>
      body.action === "authorizations"
        ? available(
            {
              ...proposal,
              proposal: {
                mode: "digest",
                routine_id: routine.id,
                time: "17:30",
              },
            },
            activeDigest,
          )
        : available(),
    );
    const restore = await screen.findByRole("button", {
      name: "Use current recipients",
    });
    expect(screen.getByText(/Reuse/)).toHaveTextContent(routine.name);
    expect(screen.getByText(/Every day at 17:30/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: approve })).toBeDisabled();
    fireEvent.click(restore);
    expect(screen.getByRole("checkbox", { name: /Book club/ })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: /Hiking/ })).toBeChecked();
    const option = screen.getByRole("checkbox", { name: flexible });
    expect(option).not.toBeChecked();
    fireEvent.click(option);
    expect(calls.some((row) => row.action === "authorize")).toBe(false);
    click(approve);
    await screen.findByText(/authorization saved/);
    expect(calls.find((row) => row.action === "authorize")).toEqual({
      action: "authorize",
      room_id: "room",
      authorization_id: proposal.id,
      routine_id: routine.id,
      routine_revision: "10",
      targets: [second, group],
      proposal: {
        mode: "digest",
        time: "17:30",
        timezone: "Asia/Shanghai",
        flexible: true,
      },
    });
  });
  it("never restores a different chat with the same name or inherits an earlier opt-in", async () => {
    const { calls } = setup(
      () =>
        available(proposal, {
          ...activeDigest,
          proposal: { ...activeDigest.proposal, flexible: true },
        }),
      [group, { ...second, id: "new@chatroom" }],
    );
    const option = await screen.findByRole("checkbox", { name: flexible });
    expect(option).not.toBeChecked();
    expect(
      screen.queryByRole("button", { name: "Use current recipients" }),
    ).toBeNull();
    expect(document.body.textContent).not.toMatch(/@chatroom|wxid_/);
    fireEvent.click(option);
    click("Change chats");
    fireEvent.click(screen.getByRole("checkbox", { name: /Hiking/ }));
    expect(option).not.toBeChecked();
    click(approve);
    await waitFor(() =>
      expect(calls.find((row) => row.action === "authorize")?.proposal).toEqual(
        activeDigest.proposal,
      ),
    );
  });
  it("preserves exact text and ignores any proposal hint that requests flexible delivery", async () => {
    const { calls } = setup(() =>
      available({
        ...proposal,
        proposal: {
          mode: "text",
          time: "07:30",
          names: ["CJ"],
          text: "Hello!",
          flexible: true,
        },
      }),
    );
    const option = await screen.findByRole("checkbox", { name: flexible });
    expect(option).not.toBeChecked();
    fireEvent.click(option);
    click(approve);
    await waitFor(() =>
      expect(calls.find((row) => row.action === "authorize")).toMatchObject({
        targets: [{ id: friend.id, name: friend.name, kind: friend.kind }],
        proposal: {
          mode: "text",
          time: "07:30",
          timezone: "Asia/Shanghai",
          text: "Hello!",
          flexible: true,
        },
      }),
    );
  });
  it("offers recent chats inline without waiting for a name or selecting on the owner's behalf", async () => {
    const { calls } = setup(() =>
      available({
        ...proposal,
        proposal: { mode: "text", time: "08:00", text: "Hi" },
      }),
    );
    const contact = await screen.findByRole("checkbox", {
      name: /CJ.*Private.*Chris/,
    });
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(contact.closest(".card-box")).not.toBeNull();
    expect(contact).not.toBeChecked();
    expect(screen.getByRole("button", { name: approve })).toBeDisabled();
    fireEvent.click(contact);
    fireEvent.click(screen.getByRole("checkbox", { name: /Book club/ }));
    expect(screen.getByRole("button", { name: approve })).toBeEnabled();
    expect(calls.some((row) => row.action === "authorize")).toBe(false);
  });
  it("does not guess duplicate names or silently omit a missing chat", async () => {
    const { calls } = setup(
      () =>
        available({
          ...proposal,
          proposal: {
            mode: "text",
            time: "08:00",
            text: "Hello",
            names: ["CJ", "Missing", group.name],
          },
        }),
      [
        group,
        friend,
        { ...friend, id: "wxid_2" },
        { ...second, name: second.id },
      ],
    );
    const choices = await screen.findAllByRole("checkbox", { name: /CJ/ });
    expect(choices).toHaveLength(2);
    for (const box of choices) expect(box).not.toBeChecked();
    expect(screen.getByText(/No exact match for Missing/)).toBeInTheDocument();
    expect(document.body.textContent).not.toMatch(/@chatroom|wxid_/);
    fireEvent.click(choices[0]!);
    expect(screen.getByRole("button", { name: approve })).toBeDisabled();
    fireEvent.click(
      screen.getByRole("checkbox", { name: "Use only the chats I selected" }),
    );
    expect(screen.getByRole("button", { name: approve })).toBeEnabled();
    click("Collapse");
    click("Review");
    await screen.findByRole("button", { name: approve });
    click("Decline");
    await waitFor(() =>
      expect(calls).toContainEqual({
        action: "dismiss",
        room_id: "room",
        authorization_id: "draft",
      }),
    );
    expect(calls.some((row) => row.action === "authorize")).toBe(false);
  });
  it("shows conflicts without disclosing backend IDs or assuming a grant", async () => {
    setup((body) => {
      if (body.action === "authorize")
        throw new TeamHubError({
          code: "conflict",
          message: "1@chatroom",
          status: 409,
        });
      return available(proposal);
    });
    await screen.findByRole("button", { name: approve });
    click(approve);
    await screen.findByText(/request changed/);
    expect(document.body.textContent).not.toMatch(
      /@chatroom|authorization saved/,
    );
  });
  it("shows delivery state and revokes just the chosen recipient after confirmation", async () => {
    const review: BotAuthorization = {
      ...proposal,
      proposal: { mode: "manage" },
    };
    const active: BotAuthorization = {
      ...activeDigest,
      proposal: { ...activeDigest.proposal, flexible: true },
      outcomes: [{ target_id: group.id, state: "uncertain" }],
    };
    const { calls } = setup((body) =>
      body.action === "revoke"
        ? available(review, { ...active, targets: [second] })
        : available(review, active),
    );
    await screen.findByText("Delivery unconfirmed");
    expect(screen.getByText("Daily and on request")).toBeInTheDocument();
    click("Revoke for Book club");
    expect(calls.some((row) => row.action === "revoke")).toBe(false);
    click("Revoke");
    await waitFor(() => expect(screen.queryByText("Book club")).toBeNull());
    expect(calls).toContainEqual({
      action: "revoke",
      room_id: "room",
      authorization_id: "grant",
      targets: [group],
    });
    expect(screen.getByText("Hiking")).toBeInTheDocument();
    expect(calls.some((row) => row.action === "directory")).toBe(false);
  });
});
