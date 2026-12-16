import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";

import { requestUrlText } from "@linger/service-kit";
import { sha256Hex } from "@linger/service-kit/node";
import { describe, expect, it } from "vitest";

import { command } from "../../src/channels/wechat-bot/channel.js";
import { readBotConfig } from "../../src/channels/wechat-bot/config.js";
import { NativeClient } from "../../src/channels/wechat-bot/native.js";
import {
  admitted,
  normalizeMessage,
  parsePolicy,
  sourceKey,
} from "../../src/channels/wechat-bot/policy.js";

function fixture(patch: Record<string, unknown> = {}) {
  const directory = mkdtempSync(path.join(tmpdir(), "channel-config-"));
  try {
    const filename = path.join(directory, "fixture.json");
    writeFileSync(
      filename,
      JSON.stringify({
        tenant_id: "tenant",
        account_id: "owner",
        human_id: "human",
        agent_id: "actor",
        runtime_agent_id: "agent",
        room_id: "room",
        native_account_id: "wx",
        native_base_url: "https://native.invalid",
        native_token: "fixture",
        native_ca_file: import.meta.filename,
        key_sha256: sha256Hex("key"),
        initial_cursor: "first",
        ...patch,
      }),
    );
    return readBotConfig(filename);
  } finally {
    rmSync(directory, { recursive: true });
  }
}

const member = {
  id: "message",
  threadId: "group@chatroom",
  senderId: "person",
  direction: "incoming",
  type: 1,
  body: "hello",
  createdAt: "2026-10-21T13:00:00Z",
};
const group = (patch: Record<string, unknown> = {}) =>
  normalizeMessage({ ...member, ...patch }, member.id, "");
const policy = parsePolicy({
  dmPolicy: "allowlist",
  allowFrom: ["agent-wechat:person"],
  groupPolicy: "allowlist",
  groupAllowFrom: [],
  groups: { "*": { enabled: false }, "group@chatroom": { enabled: true } },
});

describe("Native access", () => {
  it("keeps migrated group triggers scoped to the original sender and room", () => {
    const migrated = {
      sender: member.senderId,
      bot: "bot",
      aliases: ["@guide"],
      commands: { [member.threadId]: ["/report"] },
    };
    const config = fixture({ migrated_wake: migrated });
    const event = (data: Record<string, unknown>) =>
      normalizeMessage(
        { ...member, ...data },
        member.id,
        "",
        config.migrated_wake,
      );
    for (const patch of [
      { body: "text @guide" },
      { body: " /report " },
      { mentions: { userIds: ["bot"] } },
      { isMentioned: true },
    ]) {
      expect(admitted(policy, event(patch))).toBe(true);
      expect(
        admitted({ ...policy, groupPolicy: "disabled" }, event(patch)),
      ).toBe(false);
      expect(
        admitted(
          {
            ...policy,
            groups: { [member.threadId]: { requireMention: true } },
          },
          event(patch),
        ),
      ).toBe(false);
      expect(
        admitted(
          { ...policy, groupPolicy: "open" },
          event({ ...patch, senderId: "other" }),
        ),
      ).toBe(false);
      expect(admitted(policy, event({ ...patch, direction: "outgoing" }))).toBe(
        false,
      );
    }
    expect(
      admitted(
        { ...policy, groups: {} },
        event({ threadId: "other@chatroom", body: "/report" }),
      ),
    ).toBe(false);
    expect(admitted(policy, event({ body: "/report extra" }))).toBe(false);
    expect(admitted(policy, group({ body: "text @guide" }))).toBe(false);
    expect(() =>
      fixture({ migrated_wake: { ...migrated, aliases: [""] } }),
    ).toThrow();
    expect(() =>
      fixture({ migrated_wake: { ...migrated, sender: "*" } }),
    ).toThrow();
  });

  it("hides unconfigured accounts and rejects credentials without a session", async () => {
    expect(
      await command({ kind: "owner", request: { action: "status" } }),
    ).toEqual({ available: false });
    await expect(
      command({ kind: "owner", request: { action: "connect", key: "key" } }),
    ).rejects.toMatchObject({ status: 403 });
    expect(fixture()).toMatchObject({
      initial_enabled: false,
      initial_connected: false,
      initial_policy: { dmPolicy: "disabled", groupPolicy: "disabled" },
    });
    expect(() =>
      fixture({ native_base_url: "http://native.invalid" }),
    ).toThrow();
    expect(() => fixture({ initial_cursor: "" })).toThrow();
    expect(() => fixture({ initial_enabled: true })).toThrow();
    expect(() =>
      parsePolicy({ ...policy, groups: { not_a_group: {} } }),
    ).toThrow();
    expect(() =>
      parsePolicy({ ...policy, groups: { "*": { enabled: "false" } } }),
    ).toThrow();
    expect(() =>
      parsePolicy({ ...policy, groups: { "*": { allowDigestPreview: true } } }),
    ).toThrow();
  });

  it("honors sender, group and mention overrides with structured facts only", () => {
    const mention = { mentions: { state: "known", self: true } };
    expect(admitted(policy, group({ threadId: "person" }))).toBe(true);
    expect(
      admitted(policy, group({ threadId: "person", senderId: "else" })),
    ).toBe(false);
    expect(admitted(policy, group(mention))).toBe(true);
    expect(
      admitted(policy, group({ ...mention, threadId: "other@chatroom" })),
    ).toBe(false);
    expect(admitted(policy, group({ body: "@agent", isMentioned: true }))).toBe(
      false,
    );
    expect(
      admitted(policy, group({ mentions: { state: "unknown", self: true } })),
    ).toBe(false);
    expect(
      admitted(policy, group({ mentions: { state: "known", all: true } })),
    ).toBe(true);
    expect(
      admitted(
        { ...policy, groups: { "*": { requireMention: false } } },
        group(),
      ),
    ).toBe(true);
    for (const patch of [
      { isSelf: true },
      { direction: "outgoing" },
      { type: 10000 },
      { type: 49, appMessageType: 2002 },
      { summary: { kind: "red_packet" } },
      { type: 42, summary: {} },
      { type: 48 },
      { body: "" },
    ]) {
      expect(admitted(policy, group({ ...mention, ...patch }))).toBe(false);
    }
    expect(sourceKey(group())).toBe(sha256Hex('["group@chatroom", "message"]'));
  });
});

describe("Native account-scoped transport", () => {
  const query = {
    after: "native:v1",
    group: member.threadId,
    day: "2026-10-21",
    scope: "owner-preview",
  };
  const row = { ...member, accountId: "wx" };
  const view = {
    coverage: { partial: false },
    viewExpiresAt: Math.floor(Date.now() / 1000) + 1800,
    asOfEventCursor: "private-boundary",
    nextCursor: null,
    items: [row],
  };

  it("reads the authorized local day across empty pages, without releasing Native cursors", async () => {
    const calls: (string | null)[] = [];
    const client = new NativeClient(
      fixture(),
      new AbortController().signal,
      async (url, init) => {
        const target = new URL(requestUrlText(url));
        expect(init?.method).toBe("GET");
        expect(target.pathname).toBe(
          "/v1/accounts/wx/threads/group%40chatroom/messages",
        );
        const cursor = target.searchParams.get("cursor");
        calls.push(cursor);
        if (!cursor)
          return Response.json({
            ...view,
            nextCursor: "private-1",
            items: [
              { ...row, createdAt: "2026-10-21T16:00:00+00:00" },
              { id: "deleted", deleted: true },
            ],
          });
        if (cursor === "private-1")
          return Response.json({
            ...view,
            nextCursor: "private-2",
            items: [row],
          });
        return Response.json({
          ...view,
          nextCursor: "unneeded",
          items: [
            {
              ...row,
              id: "midnight",
              direction: "outgoing",
              createdAt: "2026-10-20T16:00:00Z",
            },
            { ...row, id: "old", createdAt: "2026-10-20T15:59:59Z" },
          ],
        });
      },
    );
    try {
      const first = await client.history(query);
      expect(first).toEqual({
        records: [],
        next: expect.stringMatching(/^native:v1:[a-f0-9]{64}$/u),
      });
      const page = { ...query, after: first.next! };
      await expect(
        client.history({ ...page, scope: "different-run" }),
      ).rejects.toThrow();
      await expect(
        client.history({ ...page, after: "native:v1:private-1" }),
      ).rejects.toThrow();
      const second = await client.history(page);
      expect(second.records).toEqual([group()]);
      expect(JSON.stringify(second)).not.toContain("private-");
      const last = await client.history({ ...query, after: second.next! });
      expect(last).toEqual({
        records: [
          expect.objectContaining({ msg_id: "midnight", is_self: true }),
        ],
      });
      expect(calls).toEqual([null, "private-1", "private-2"]);
    } finally {
      await client.close();
    }
  });

  it("rejects partial, stale, out-of-order or foreign history and malformed timestamps", async () => {
    let response: unknown;
    const client = new NativeClient(
      fixture(),
      new AbortController().signal,
      async () => Response.json(response),
    );
    try {
      for (const patch of [
        { coverage: { partial: true } },
        { coverage: null },
        { viewExpiresAt: 0 },
        { items: [{ ...row, accountId: "another" }] },
        { items: [{ ...row, threadId: "other@chatroom" }] },
        { items: [{ ...row, createdAt: null }] },
        { items: [{ ...row, createdAt: "2026-10-21T00:00:00" }] },
        { items: [{ ...row, createdAt: "2026-10-20T00:00:00Z" }, row] },
        { items: [], nextCursor: "loop" },
      ]) {
        response = { ...view, ...patch };
        await expect(client.history(query)).rejects.toThrow();
      }
      response = { ...view, nextCursor: "first" };
      const first = await client.history(query);
      const next = { ...query, after: first.next! };
      await expect(client.history(next)).rejects.toThrow();
      response = { ...view, asOfEventCursor: "other-view" };
      await expect(client.history(next)).rejects.toThrow();
    } finally {
      await client.close();
    }
  });

  it("checks cursor, message and thread identity, keeps quote IDs exact, sends original bytes with stable keys", async () => {
    const requests: string[] = [];
    const client = new NativeClient(
      fixture(),
      new AbortController().signal,
      async (url, init) => {
        const target = new URL(requestUrlText(url));
        expect(target.origin).toBe("https://native.invalid");
        expect(init?.redirect).toBe("error");
        const headers = new Headers(init?.headers);
        expect(headers.get("authorization")).toBe("Bearer fixture");
        const key = headers.get("idempotency-key");
        if (target.pathname.endsWith("/events")) {
          expect(target.searchParams.get("after")).toBe("first");
          return Response.json({
            items: [{ type: "message", data: { id: "lost" } }],
          });
        }
        if (target.pathname.endsWith("/messages/message"))
          return new Response(
            JSON.stringify(member).replace(
              /\}$/u,
              ',"serverId":9999999999999999999}',
            ),
          );
        if (target.pathname.endsWith("/uploads")) {
          expect(init?.body).toBeInstanceOf(FormData);
          const bytes = (init!.body as FormData).get("file") as File;
          expect(bytes.name).toBe("poster.png");
          expect(await bytes.text()).toBe("file contents");
          expect(key).toBe("media-upload");
          return Response.json({ id: "source" });
        }
        expect(target.pathname).toBe("/v1/accounts/wx/sends");
        requests.push(key ?? "");
        const body = JSON.parse(init?.body as string);
        if (key === "reply")
          expect(body).toEqual({
            threadId: member.threadId,
            text: "reply",
            quote: { messageId: "message", serverId: "9999999999999999999" },
          });
        else
          expect(body).toEqual({
            threadId: member.threadId,
            kind: "image",
            sourceId: "source",
            imageQuality: "original",
          });
        return Response.json({ id: "sent", state: "server_accepted" });
      },
    );
    try {
      await expect(client.events("first")).rejects.toThrow();
      await expect(client.message("message", "different")).rejects.toThrow();
      const event = await client.message("message", member.threadId);
      await client.submit(event, "reply", "reply");
      await client.submit(
        event,
        {
          name: "poster.png",
          kind: "image",
          bytes: new TextEncoder().encode("file contents"),
        },
        "media",
      );
      expect(requests).toEqual(["reply", "media"]);
    } finally {
      await client.close();
    }
  });

  it("joins recent personal and group threads to contact labels without sharing message text", async () => {
    const direct = {
      peerId: "a",
      kind: "direct",
      accountId: "wx",
      displayName: "Old name",
      lastMessage: { createdAt: "2026-12-16T11:00:00+08:00", text: "private" },
    };
    const client = new NativeClient(
      fixture(),
      new AbortController().signal,
      async (url) => {
        const target = new URL(requestUrlText(url));
        if (target.pathname.endsWith("/contacts"))
          return Response.json({
            items: [
              {
                username: "a",
                remark: "Office",
                nickname: "A",
                relation: "friend",
              },
              { username: "g@chatroom", relation: "non_contact" },
              { username: "b", nickname: "B", relation: "friend" },
              { username: "blocked", nickname: "Blocked", blocked: true },
              {
                username: "business",
                nickname: "Official",
                classification: { category: "business" },
              },
              { username: "wxid_123", displayName: "wxid_123" },
            ],
          });
        return Response.json(
          target.searchParams.has("cursor")
            ? {
                items: [
                  direct,
                  {
                    ...direct,
                    peerId: "unlisted",
                    displayName: "D",
                    lastMessage: null,
                  },
                ],
              }
            : {
                items: [
                  {
                    peerId: "g@chatroom",
                    displayName: "Office",
                    kind: "group",
                    lastMessage: { createdAt: "2026-12-16T02:00:00Z" },
                  },
                  { ...direct, peerId: "system", kind: "system" },
                  { ...direct, peerId: "different", accountId: "other" },
                  { ...direct, peerId: "blocked" },
                  { ...direct, peerId: "invalid@chatroom" },
                  { ...direct, peerId: "deleted", deleted: true },
                ],
                nextCursor: "page2",
              },
        );
      },
    );
    try {
      expect(await client.directory(true)).toEqual([
        {
          id: "a",
          kind: "contact",
          name: "Office",
          remark: "Office",
          nickname: "A",
          last_active_at: "2026-12-16T03:00:00.000Z",
        },
        {
          id: "g@chatroom",
          kind: "group",
          name: "Office",
          last_active_at: "2026-12-16T02:00:00.000Z",
        },
        { id: "b", kind: "contact", name: "B", nickname: "B" },
        { id: "unlisted", kind: "contact", name: "D" },
      ]);
    } finally {
      await client.close();
    }
  });

  it("pages contacts and groups, refreshes avatars and discards unsafe images", async () => {
    let revision = 0;
    const client = new NativeClient(
      fixture(),
      new AbortController().signal,
      async (url, init) => {
        const target = new URL(requestUrlText(url));
        if (target.pathname.endsWith("/contacts"))
          return Response.json(
            target.searchParams.has("cursor")
              ? { items: [{ username: "b", displayName: "B" }] }
              : {
                  items: [
                    { username: "a", remark: "A" },
                    { id: "removed", deleted: true, version: "v" },
                  ],
                  nextCursor: "page2",
                },
          );
        if (target.pathname.endsWith("/threads"))
          return Response.json({
            items: [
              { peerId: "g@chatroom", displayName: "Group" },
              { peerId: "another@chatroom", accountId: "other" },
              { peerId: "a" },
            ],
          });
        if (target.pathname.endsWith("/refresh")) {
          expect(init?.method).toBe("POST");
          revision++;
          return Response.json({ id: "avatar", state: "succeeded" });
        }
        return new Response(String(revision), {
          headers: {
            "content-type": target.pathname.endsWith("/a")
              ? "image/jpeg"
              : "image/svg+xml",
          },
        });
      },
    );
    try {
      expect(await client.directory()).toEqual([
        { id: "a", name: "A", kind: "contact" },
        { id: "b", name: "B", kind: "contact" },
        { id: "g@chatroom", name: "Group", kind: "group" },
      ]);
      expect(await client.avatars(["a"], true)).toEqual({
        a: "data:image/jpeg;base64,MQ==",
      });
      expect(await client.avatars(["a", "b"], true)).toEqual({
        a: "data:image/jpeg;base64,Mw==",
      });
    } finally {
      await client.close();
    }
  });
});

describe("Native send receipts", () => {
  const text = {
    id: "send_1",
    accountId: "wx",
    destination: member.threadId,
    state: "accepted",
    serverId: "123",
    localMessageId: "local-1",
  };
  const media = {
    id: "job_1",
    accountId: "wx",
    threadId: member.threadId,
    kind: "send",
    sourceId: "upload",
    state: "accepted",
    phase: "completed",
    serverMessageId: "124",
    result: { profileProjection: "complete", messageIds: ["local-2"] },
  };
  const submission = (receipt: Record<string, unknown>, sourceId?: string) => ({
    receipt,
    sourceId,
  });

  it("acknowledges a phase-less text intent and recovers an existing send without submitting again", async () => {
    const polls: string[] = [];
    const client = new NativeClient(
      fixture(),
      new AbortController().signal,
      async (url) => {
        polls.push(new URL(requestUrlText(url)).pathname);
        return Response.json({ ...text, state: "sent" });
      },
    );
    try {
      await client.confirm(text.id, member.threadId, "text", submission(text));
      await client.confirm(
        text.id,
        member.threadId,
        "text",
        submission({ id: text.id, state: "server_accepted" }),
      );
      await client.confirm(text.id, member.threadId, "text");
      expect(polls).toEqual(["/v1/accounts/wx/sends/send_1"]);
    } finally {
      await client.close();
    }
  });

  it("retries a transient receipt read without sending twice", async () => {
    const reads: string[] = [];
    const client = new NativeClient(
      fixture(),
      new AbortController().signal,
      async (url, init) => {
        reads.push(init?.method + " " + new URL(requestUrlText(url)).pathname);
        if (reads.length === 1) return new Response(null, { status: 503 });
        return Response.json({ ...text, state: "sent" });
      },
    );
    try {
      await client.confirm(text.id, member.threadId, "text");
      expect(reads).toEqual([
        "GET /v1/accounts/wx/sends/send_1",
        "GET /v1/accounts/wx/sends/send_1",
      ]);
    } finally {
      await client.close();
    }
  });

  it("polls only the submitted job until the accepted media has a projected local ID", async () => {
    const polls: string[] = [];
    const client = new NativeClient(
      fixture(),
      new AbortController().signal,
      async (url) => {
        polls.push(new URL(requestUrlText(url)).pathname);
        return Response.json(media);
      },
    );
    try {
      await client.confirm(
        media.id,
        member.threadId,
        "media",
        submission(
          { ...media, result: { profileProjection: "pending" } },
          media.sourceId,
        ),
      );
      expect(polls).toEqual(["/v1/accounts/wx/jobs/job_1"]);
    } finally {
      await client.close();
    }
  });

  it("rejects negative receipts and account, destination, part and job mismatches", async () => {
    const client = new NativeClient(
      fixture(),
      new AbortController().signal,
      async () => {
        throw new Error("Unexpected poll");
      },
    );
    try {
      for (const invalid of [
        { state: "failed" },
        { state: "needs_review" },
        { id: "another" },
        { accountId: "foreign" },
        { destination: "other" },
        { kind: "send" },
        { serverId: 123 },
      ]) {
        await expect(
          client.confirm(
            text.id,
            member.threadId,
            "text",
            submission({ ...text, ...invalid }),
          ),
        ).rejects.toMatchObject({ status: 400 });
      }
      for (const invalid of [
        { state: "cancelled" },
        { state: "expired" },
        { kind: "download" },
        { threadId: "other" },
        { accountId: "foreign" },
        { sourceId: "elsewhere" },
        { result: { profileProjection: "unknown" } },
        { result: { profileProjection: "complete", messageIds: [] } },
      ]) {
        await expect(
          client.confirm(
            media.id,
            member.threadId,
            "media",
            submission({ ...media, ...invalid }, media.sourceId),
          ),
        ).rejects.toMatchObject({ status: 400 });
      }
    } finally {
      await client.close();
    }
  });

  it("does not accept a changed server ID while waiting for local text evidence", async () => {
    const client = new NativeClient(
      fixture(),
      new AbortController().signal,
      async () => Response.json({ ...text, serverId: "another" }),
    );
    try {
      await expect(
        client.confirm(
          text.id,
          member.threadId,
          "text",
          submission({ ...text, localMessageId: null }),
        ),
      ).rejects.toMatchObject({ status: 400 });
    } finally {
      await client.close();
    }
  });
});
