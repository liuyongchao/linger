import { requestUrlText } from "@linger/service-kit";
import { createJsonLogger, sha256Hex } from "@linger/service-kit/node";
import postgres from "postgres";
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";

import { HttpChannelsTeamHubClient } from "../../src/channels/teamhub-client.js";
import { command } from "../../src/channels/wechat-bot/channel.js";
import type { BotConfig } from "../../src/channels/wechat-bot/config.js";
import { Journal } from "../../src/channels/wechat-bot/journal.js";
import { NativeClient } from "../../src/channels/wechat-bot/native.js";
import {
  normalizeMessage,
  sourceKey,
} from "../../src/channels/wechat-bot/policy.js";
import { Worker } from "../../src/channels/wechat-bot/worker.js";

const database = process.env.MEMORY_SOURCE_TEST_DATABASE_URL;
describe.runIf(Boolean(database))("Native WeChat durable channel", () => {
  let sql: postgres.Sql;
  const config: BotConfig = {
    tenant_id: "tenant",
    account_id: "account",
    human_id: "human",
    agent_id: "agent",
    runtime_agent_id: "runtime",
    room_id: "private",
    shared_room_id: "shared",
    native_account_id: "native",
    native_base_url: "https://native.invalid",
    native_token: "fixture",
    native_ca_file: import.meta.filename,
    key_sha256: sha256Hex("key"),
    initial_cursor: "c0",
    initial_connected: false,
    initial_enabled: false,
    initial_seen_message_ids: ["old"],
    time_zone: "Asia/Shanghai",
    initial_policy: {
      dmPolicy: "allowlist",
      allowFrom: ["sender"],
      groupPolicy: "open",
      groupAllowFrom: [],
      groups: { "*": { enabled: false }, "room@chatroom": { enabled: true } },
    },
  };
  const stop = new AbortController();
  const send = vi.fn(async (_input: unknown) =>
    Response.json({
      id: "sent",
      state: "accepted",
      accountId: "native",
      destination: "room@chatroom",
      serverId: "123",
      localMessageId: "stored",
    }),
  );
  const native = new NativeClient(config, stop.signal, async (url, init) => {
    const path = new URL(requestUrlText(url)).pathname;
    if (path.endsWith("/events"))
      return Response.json({
        items: [
          {
            type: "message.committed",
            cursor: "c1",
            data: { messageId: "old" },
          },
          { type: "presence", cursor: "c2" },
          {
            type: "message.committed",
            cursor: "c3",
            data: { messageId: "one", threadId: "room@chatroom" },
          },
        ],
      });
    if (path.endsWith("/messages/one")) return Response.json(source);
    if (path.endsWith("/sends")) return send(JSON.parse(init?.body as string));
    if (path.endsWith("/sends/pending"))
      return Response.json({
        id: "pending",
        state: "sent",
        accountId: "native",
        destination: "room@chatroom",
        serverId: "456",
        localMessageId: "stored-2",
      });
    throw new Error("Unexpected request");
  });
  const source = {
    id: "one",
    type: 1,
    body: "text",
    direction: "incoming",
    senderId: "sender",
    threadId: "room@chatroom",
    createdAt: "2026-11-10T18:00:00Z",
    mentions: { state: "known", self: true },
  };
  const event = normalizeMessage(source, "one", source.threadId);
  const key = sourceKey(event);
  const logger = createJsonLogger({ service: "test", write: () => {} });
  const dispatchWeChatBot = vi
    .fn()
    .mockResolvedValueOnce(undefined)
    .mockResolvedValueOnce({ message_id: "message" })
    .mockResolvedValue({ message_id: "reply", files: [] });
  let journal: Journal;
  let worker: Worker;
  function invoke(value: unknown) {
    return command(value, { journal, worker, binding: config, native });
  }
  function owner(request: unknown, account_id = "account") {
    return invoke({
      kind: "owner",
      tenant_id: "tenant",
      human_id: "human",
      account_id,
      request,
    });
  }
  function agent(request: unknown, run_id = "run", message_ids = ["message"]) {
    return invoke({
      kind: "agent",
      tenant_id: "tenant",
      agent_id: "runtime",
      room_id: "private",
      run_id,
      message_ids,
      request,
    });
  }
  const rebind = () =>
    new Journal(sql, {
      ...config,
      agent_id: "next",
      room_id: "new-room",
      runtime_agent_id: "new-agent",
    }).initialize();
  beforeAll(async () => {
    const url = new URL(database!);
    if (
      url.pathname !== "/memory_source_test" ||
      !["127.0.0.1", "localhost"].includes(url.hostname)
    )
      throw new Error("Use a disposable local database");
    sql = postgres(database!, {
      connection: { search_path: "wechat_bot_test" },
      onnotice: () => undefined,
    });
    await sql`CREATE SCHEMA wechat_bot_test`;
    await sql`CREATE TABLE wechat_bot_binding (LIKE public.wechat_bot_binding INCLUDING ALL)`;
    await sql`CREATE TABLE wechat_bot_events (LIKE public.wechat_bot_events INCLUDING ALL)`;
    await sql`CREATE TABLE wechat_bot_receipts (LIKE public.wechat_bot_receipts INCLUDING ALL)`;
    journal = new Journal(sql, config);
    await journal.initialize();
    worker = new Worker(
      journal,
      native,
      { dispatchWeChatBot },
      config,
      logger,
      stop.signal,
    );
  });
  afterAll(async () => {
    stop.abort();
    await native.close();
    if (!sql) return;
    await sql`DROP SCHEMA wechat_bot_test CASCADE`;
    await sql.end();
  });

  it("serializes admission and the cursor, scopes result publication and drains after pause", async () => {
    expect(await owner({ action: "status" }, "other")).toEqual({
      available: false,
    });
    await expect(
      owner({ action: "connect", key: "wrong" }),
    ).rejects.toMatchObject({ status: 403 });
    expect(await owner({ action: "connect", key: "key" })).toMatchObject({
      connected: true,
      enabled: false,
      revision: "2",
    });
    await owner({ action: "control", enabled: true, revision: "2" });
    await expect(rebind()).rejects.toMatchObject({ status: 409 });
    await expect(
      owner({ action: "control", enabled: false, revision: "2" }),
    ).rejects.toMatchObject({ status: 409 });
    await worker.receive();
    expect((await journal.binding()).event_cursor).toBe("c3");
    await owner({ action: "control", enabled: false, revision: "3" });
    await expect(rebind()).rejects.toMatchObject({ status: 409 });
    const paused = { ...event, msg_id: "two" };
    await journal.ingest("c3", "c4", paused);
    await journal.ingest("c4", "c5", {
      ...event,
      msg_id: "other",
      room_id: "other@chatroom",
    });
    await worker.deliver();
    expect((await journal.next())?.state).toBe("queued");
    await worker.deliver();
    expect(await agent({ action: "claim" }, "other", ["unrelated"])).toEqual({
      status: "none",
    });
    expect(await agent({ action: "claim" })).toMatchObject({
      status: "claimed",
      source_key: key,
      message_id: "message",
      event: { from_user: "sender", msg_id: "one", room_id: "room@chatroom" },
    });
    const archive = { action: "archive", day: "2026-11-11", source_key: key };
    await expect(agent(archive, "other")).rejects.toMatchObject({
      status: 403,
    });
    expect(await agent(archive)).toMatchObject({
      records: [
        { msg_id: "one", intake_paused: false },
        { msg_id: "two", intake_paused: true },
      ],
    });
    const publish = {
      action: "publish",
      message_id: "reply",
      text: "answer",
      files: [],
      source_key: key,
    };
    await agent(publish);
    await agent(publish);
    await expect(agent({ ...publish, text: "modified" })).rejects.toMatchObject(
      { status: 409 },
    );
    await worker.deliver();
    await worker.deliver();
    expect(dispatchWeChatBot).toHaveBeenLastCalledWith(
      expect.objectContaining({
        action: "result",
        run_id: "run",
        message_id: "message",
        published_message_id: "reply",
        shared_room_id: "shared",
      }),
      stop.signal,
    );
    expect(send).toHaveBeenCalledExactlyOnceWith({
      threadId: "room@chatroom",
      text: "answer",
    });
    expect(await journal.reservePart(key, 0)).toMatchObject({
      confirmed: true,
      native_id: "sent",
    });
    await owner({ action: "control", enabled: true, revision: "4" });
    await journal.ingest("c5", "c6", paused);
    await journal.initialize();
    expect(await journal.next()).toBeUndefined();
    expect(await journal.binding()).toMatchObject({
      enabled: true,
      revision: "5",
      event_cursor: "c6",
      policy: config.initial_policy,
    });
    await owner({ action: "control", enabled: false, revision: "5" });
    await rebind();
    await expect(
      new Journal(sql, { ...config, account_id: "other" }).initialize(),
    ).rejects.toMatchObject({ status: 409 });
    await journal.initialize();
  });

  it("waits for a completed ordinary reply and resumes the persisted result exactly once", async () => {
    await sql`UPDATE wechat_bot_binding SET last_send_at=now()-interval '6 seconds'`;
    await sql`INSERT INTO wechat_bot_events(native_message_id,chat_id,event,source_key,state,message_id,expires_at)
      VALUES ('auto','room@chatroom',${JSON.stringify(event)}::text::jsonb,'auto','ready','input',now()+interval '1 minute')`;
    const count = send.mock.calls.length;
    const completion = {
      run_id: "automatic",
      published_message_id: "output",
      text: "ordinary reply",
      files: [],
    };
    dispatchWeChatBot
      .mockResolvedValueOnce({ message_id: "input" })
      .mockResolvedValueOnce({ message_id: "input", completion })
      .mockResolvedValueOnce({ message_id: "output", files: [] });
    await worker.deliver();
    expect(dispatchWeChatBot).toHaveBeenLastCalledWith(
      expect.objectContaining({
        action: "resolve",
        message_id: "input",
        source_key: "auto",
      }),
      stop.signal,
    );
    expect((await journal.next())?.state).toBe("ready");
    await worker.deliver();
    expect(send).toHaveBeenCalledTimes(count);
    expect(await journal.next()).toMatchObject({
      state: "published",
      run_id: "automatic",
      final_text: "ordinary reply",
    });
    await journal.initialize();
    await worker.deliver();
    await worker.deliver();
    expect(send).toHaveBeenCalledTimes(count + 1);
    expect(await journal.next()).toBeUndefined();
    expect(await journal.reservePart("auto", 0)).toMatchObject({
      confirmed: true,
    });
  });

  it("never overwrites a concurrent Skill receipt with an ordinary reply", async () => {
    await sql`INSERT INTO wechat_bot_events(native_message_id,chat_id,event,source_key,state,message_id,expires_at)
      VALUES ('race','room@chatroom',${JSON.stringify(event)}::text::jsonb,'race','ready','race-input',now()+interval '1 minute')`;
    const snapshot = await journal.next();
    const receipt = {
      message_id: "race-input",
      completion: {
        run_id: "race-run",
        published_message_id: "wrong",
        text: "stale",
        files: [],
      },
    };
    await expect(
      journal.complete(snapshot!, { ...receipt, message_id: "other" }),
    ).rejects.toThrow();
    await agent({ action: "claim" }, "race-run", ["race-input"]);
    const claimed = await journal.next();
    await expect(
      journal.complete(claimed!, {
        ...receipt,
        completion: { ...receipt.completion, run_id: "other" },
      }),
    ).rejects.toThrow();
    await agent(
      {
        action: "publish",
        source_key: "race",
        message_id: "skill-reply",
        text: "skill",
        files: [],
      },
      "race-run",
      ["race-input"],
    );
    await journal.complete(snapshot!, receipt);
    await journal.complete(claimed!, receipt);
    const published = await journal.next();
    expect(published).toMatchObject({
      state: "published",
      published_message_id: "skill-reply",
      final_text: "skill",
    });
    await journal.advance(published!, "delivered");
  });

  it("keeps awaiting a Skill on old TeamHub but retires rejected turns and dispatches", async () => {
    const attempts = [400, 403, 503, 409, 400, 403];
    const hub = new HttpChannelsTeamHubClient({
      baseUrl: "https://hub.invalid",
      credential: "test",
      fetchImpl: async () => new Response(null, { status: attempts.shift() }),
    });
    const recovery = new Worker(
      journal,
      native,
      hub,
      config,
      logger,
      stop.signal,
    );
    await sql`INSERT INTO wechat_bot_events(native_message_id,chat_id,event,source_key,state,message_id,expires_at)
      VALUES ('old-hub','room@chatroom',${JSON.stringify(event)}::text::jsonb,'old-hub','ready','old-input',now()+interval '1 minute')`;
    await recovery.deliver();
    expect((await journal.next())?.state).toBe("ready");
    await recovery.deliver();
    expect(await journal.next()).toBeUndefined();
    await sql`INSERT INTO wechat_bot_events(native_message_id,chat_id,event,source_key,state)
      VALUES ('bad-post','room@chatroom',${JSON.stringify(event)}::text::jsonb,'bad-post','queued'),
      ('bad-result','room@chatroom',${JSON.stringify(event)}::text::jsonb,'bad-result','published')`;
    await expect(recovery.deliver()).rejects.toThrow();
    await recovery.deliver();
    expect((await journal.next())?.source_key).toBe("bad-post");
    await recovery.deliver();
    expect((await journal.next())?.source_key).toBe("bad-result");
    await recovery.deliver();
    expect(await journal.next()).toBeUndefined();
    expect(attempts).toHaveLength(0);
  });

  it("fails closed on lost receipts and revocation, and resumes a known receipt without a second send", async () => {
    await journal.initialize();
    await sql`UPDATE wechat_bot_binding SET enabled=true`;
    const seed = async (id: string) => {
      await sql`INSERT INTO wechat_bot_events(native_message_id,chat_id,event,source_key,state,message_id,run_id,published_message_id,files,final_text)
        VALUES (${id},'room@chatroom',${JSON.stringify(event)}::text::jsonb,${id},'delivering',${id},${id},${id},'[]','already sent')`;
      await journal.intend(id, 0);
      dispatchWeChatBot.mockResolvedValueOnce({ message_id: id, files: [] });
    };
    const count = send.mock.calls.length;
    await seed("recovered");
    await journal.receipt("recovered", 0, "pending");
    await worker.deliver();
    expect(await journal.reservePart("recovered", 0)).toMatchObject({
      confirmed: true,
    });
    await seed("lost");
    await expect(worker.deliver()).rejects.toMatchObject({ status: 409 });
    expect(send).toHaveBeenCalledTimes(count);
    await sql`UPDATE wechat_bot_binding SET enabled=false`;
    await expect(rebind()).rejects.toMatchObject({ status: 409 });
    await sql`UPDATE wechat_bot_binding SET enabled=true`;
    await journal.ingest((await journal.binding()).event_cursor, "next", {
      ...event,
      msg_id: "fresh",
    });
    const rev = (await journal.binding()).revision;
    await owner({
      action: "policy",
      revision: rev,
      policy: { ...config.initial_policy, groupPolicy: "disabled" },
    });
    await worker.deliver();
    expect(await journal.next()).toBeUndefined();
    expect(send).toHaveBeenCalledTimes(count);
  });
});
