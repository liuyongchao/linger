import { isRecord, requestUrlText } from "@linger/service-kit";
import { createJsonLogger, sha256Hex } from "@linger/service-kit/node";
import postgres from "postgres";
import {
  afterAll,
  beforeAll,
  beforeEach,
  describe,
  expect,
  it,
  vi,
} from "vitest";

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
  const history = vi.fn<() => Promise<Response>>();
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
    if (path === "/v1/accounts/native/threads/room%40chatroom/messages")
      return history();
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
    await worker.deliver("turn");
    expect((await journal.next())?.state).toBe("queued");
    await worker.deliver("turn");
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
    await worker.deliver("send");
    await worker.deliver("send");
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
    await worker.deliver("turn");
    expect(dispatchWeChatBot).toHaveBeenLastCalledWith(
      expect.objectContaining({
        action: "resolve",
        message_id: "input",
        source_key: "auto",
      }),
      stop.signal,
    );
    expect((await journal.next())?.state).toBe("ready");
    await worker.deliver("turn");
    expect(send).toHaveBeenCalledTimes(count);
    expect(await journal.next()).toMatchObject({
      state: "published",
      run_id: "automatic",
      final_text: "ordinary reply",
    });
    await journal.initialize();
    await worker.deliver("send");
    await worker.deliver("send");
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
    const attempts = [400, 400, 403, 503, 409, 400, 403];
    const announced: string[] = [];
    const hub = new HttpChannelsTeamHubClient({
      baseUrl: "https://hub.invalid",
      credential: "test",
      fetchImpl: async (_url, init) => {
        const request = JSON.parse(init?.body as string) as { action: string };
        if (request.action !== "delivery_failed")
          return new Response(null, { status: attempts.shift() });
        announced.push(request.action);
        return Response.json({ message_id: "noticed" });
      },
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
    await recovery.deliver("turn");
    expect((await journal.next())?.state).toBe("ready");
    await recovery.deliver("turn");
    expect(await journal.next()).toBeUndefined();
    await sql`INSERT INTO wechat_bot_events(native_message_id,chat_id,event,source_key,state)
      VALUES ('bad-post','room@chatroom',${JSON.stringify(event)}::text::jsonb,'bad-post','queued'),
      ('bad-result','room@chatroom',${JSON.stringify(event)}::text::jsonb,'bad-result','published')`;
    await expect(recovery.deliver("turn")).rejects.toThrow();
    await recovery.deliver("turn");
    expect((await journal.next())?.source_key).toBe("bad-post");
    await recovery.deliver("turn");
    expect((await journal.next())?.source_key).toBe("bad-result");
    await recovery.deliver("send");
    expect(await journal.next()).toBeUndefined();
    expect(attempts).toHaveLength(0);
    expect(announced).toHaveLength(3);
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
    await worker.deliver("send");
    expect(await journal.reservePart("recovered", 0)).toMatchObject({
      confirmed: true,
    });
    await seed("lost");
    await expect(worker.deliver("send")).rejects.toMatchObject({ status: 409 });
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
    await worker.deliver("turn");
    expect(await journal.next()).toBeUndefined();
    expect(send).toHaveBeenCalledTimes(count);
  });

  it("queues identical mentions independently while sending and resumes only the unconfirmed parts", async () => {
    await sql`TRUNCATE wechat_bot_receipts, wechat_bot_events, wechat_bot_binding`;
    await journal.initialize();
    await owner({ action: "connect", key: "key" });
    await owner({ action: "control", enabled: true, revision: "2" });
    const inbound = (id: string, senderId: string, serverId: string) =>
      normalizeMessage(
        { ...source, id, senderId, serverId },
        id,
        source.threadId,
      );
    const a = inbound("ask-a", "alice", "9223372036854775801");
    const b = inbound("ask-b", "bob", "9223372036854775802");
    const first = sourceKey(a);
    const second = sourceKey(b);
    await journal.ingest("c0", "a", a);
    await journal.ingest("a", "b", b);
    await journal.ingest("b", "again", a);
    const post = vi
      .fn()
      .mockResolvedValueOnce({ message_id: "input-a" })
      .mockResolvedValueOnce({
        message_id: "input-a",
        completion: {
          run_id: "run-a",
          published_message_id: "a-1",
          text: "first",
          files: [],
          additional_replies: [
            { published_message_id: "a-2", text: "second", files: [] },
            { published_message_id: "a-3", text: "third", files: [] },
          ],
        },
      })
      .mockResolvedValueOnce(undefined)
      .mockResolvedValueOnce({ message_id: "input-b" })
      .mockResolvedValueOnce({
        message_id: "input-b",
        completion: {
          run_id: "run-b",
          published_message_id: "b-1",
          text: "other sender",
          files: [],
        },
      })
      .mockResolvedValueOnce({ message_id: "a-1", files: [] })
      .mockResolvedValueOnce({ message_id: "b-1", files: [] });
    const makeWorker = () =>
      new Worker(
        journal,
        native,
        { dispatchWeChatBot: post },
        config,
        logger,
        stop.signal,
      );
    const queue = makeWorker();
    await queue.deliver("turn");
    const ready = (await journal.next("turn"))!;
    const duplicate = { published_message_id: "a-1", text: "same", files: [] };
    await expect(
      journal.complete(ready, {
        message_id: "input-a",
        completion: {
          ...duplicate,
          run_id: "run-a",
          additional_replies: [duplicate],
        },
      }),
    ).rejects.toThrow();
    expect(await journal.next("send")).toBeUndefined();
    await queue.deliver("turn");
    expect(post.mock.calls[1]![0]).toMatchObject({
      action: "resolve",
      multiple: true,
      message_id: "input-a",
    });
    const published = (await journal.next("send"))!;
    expect(published.source_key).toBe(first);
    await journal.advance(published, "delivering");
    await journal.intend(first, 0);
    await journal.receipt(first, 0, "pending");
    await journal.confirmed(first, 0);
    await journal.intend(first, 1);
    await journal.receipt(first, 1, "pending");
    await queue.deliver("turn");
    expect(await journal.next("turn")).toMatchObject({
      source_key: second,
      state: "queued",
    });
    await queue.deliver("turn");
    await queue.deliver("turn");
    expect(await journal.next("turn")).toBeUndefined();
    const inputs = post.mock.calls
      .map(([req]) => req)
      .filter((req) => req.action === "post");
    expect(inputs.map((req) => req.source_key)).toEqual([
      first,
      second,
      second,
    ]);
    expect(inputs[0].text).not.toBe(inputs[1].text);
    expect(inputs[1].text).toBe(inputs[2].text);
    expect(inputs.every((req) => req.text.endsWith("\ntext"))).toBe(true);

    await journal.initialize();
    const resumed = makeWorker();
    const count = send.mock.calls.length;
    await sql`UPDATE wechat_bot_binding SET last_send_at=NULL`;
    await resumed.deliver("send");
    expect(await journal.reservePart(first, 1)).toMatchObject({
      confirmed: true,
    });
    await sql`UPDATE wechat_bot_binding SET last_send_at=NULL`;
    await resumed.deliver("send");
    expect(send.mock.calls.slice(count).map(([body]) => body)).toEqual([
      {
        threadId: source.threadId,
        text: "third",
        quote: { messageId: a.msg_id, serverId: a.quote!.server_id },
      },
      {
        threadId: source.threadId,
        text: "other sender",
        quote: { messageId: b.msg_id, serverId: b.quote!.server_id },
      },
    ]);
    expect(await journal.next()).toBeUndefined();
    expect((await journal.binding()).event_cursor).toBe("again");
    expect(
      (
        await sql`SELECT state FROM wechat_bot_events WHERE native_message_id IN ('ask-a','ask-b') ORDER BY seq`
      ).map((row) => row.state),
    ).toEqual(["delivered", "delivered"]);
  });

  it("previews only an explicitly authorized day and cannot claim, publish, or cross groups", async () => {
    await sql`TRUNCATE wechat_bot_receipts, wechat_bot_events, wechat_bot_binding`;
    await journal.initialize();
    const group = source.threadId;
    const day = "2026-11-11";
    const request = { action: "preview", group, day };
    const preview = (fields = {}) =>
      agent({ ...request, ...fields }, "direct", ["owner-input"]);
    const setRule = async (rule: object) =>
      owner({
        action: "policy",
        revision: (await journal.binding()).revision,
        policy: {
          ...config.initial_policy,
          groups: { "*": { groupPolicy: "open" }, [group]: rule },
        },
      });
    const control = async (enabled: boolean) =>
      owner({
        action: "control",
        enabled,
        revision: (await journal.binding()).revision,
      });
    await owner({ action: "connect", key: "key" });
    await control(true);
    const incoming = { ...event, at_list: ["recipient"] };
    await journal.ingest("c0", "c1", incoming);
    await sql`UPDATE wechat_bot_events SET message_id='forwarded',run_id='channel',state='delivered' WHERE native_message_id='one'`;
    await journal.ingest("c1", "c2", {
      ...incoming,
      room_id: "second@chatroom",
      msg_id: "foreign",
    });
    await journal.ingest("c2", "c3", {
      ...incoming,
      timestamp: incoming.timestamp - 86400,
      msg_id: "earlier",
    });
    await expect(preview()).rejects.toMatchObject({ status: 403 });
    await setRule({ allowDigestPreview: true });
    const snapshot = async () =>
      sql`SELECT * FROM wechat_bot_events ORDER BY seq`;
    const before = await snapshot();
    const binding = await journal.binding();
    expect(await preview()).toEqual({
      status: "preview",
      event: incoming,
      records: [
        expect.objectContaining({ msg_id: incoming.msg_id, room_id: group }),
      ],
    });
    expect(await snapshot()).toEqual(before);
    expect(await journal.binding()).toEqual(binding);
    for (const ids of [["forwarded"], ["owner-input", "forwarded"], []]) {
      await expect(agent(request, "direct", ids)).rejects.toMatchObject({
        status: 403,
      });
    }
    for (const fields of [
      { day: "2026-11-31" },
      { after: "-1" },
      { group: "*" },
      { source_key: key },
    ]) {
      await expect(preview(fields)).rejects.toMatchObject({ status: 400 });
    }
    await expect(preview({ group: "second@chatroom" })).rejects.toMatchObject({
      status: 403,
    });
    await expect(preview({ day: "2026-11-09" })).rejects.toMatchObject({
      status: 403,
    });
    await expect(
      agent(
        {
          action: "publish",
          source_key: key,
          text: "preview",
          message_id: "answer",
          files: [],
        },
        "direct",
        ["owner-input"],
      ),
    ).rejects.toMatchObject({ status: 403 });
    await control(false);
    await expect(preview()).rejects.toMatchObject({ status: 403 });
    await control(true);
    await setRule({
      allowDigestPreview: true,
      groupPolicy: "allowlist",
      allowFrom: ["other"],
    });
    await expect(preview()).rejects.toMatchObject({ status: 403 });
    await setRule({ allowDigestPreview: true, enabled: false });
    await expect(preview()).rejects.toMatchObject({ status: 403 });
    await setRule({ allowDigestPreview: true });
    await journal.ingest("c3", "c4", {
      ...incoming,
      msg_id: "ambiguous",
      at_list: ["recipient", "other"],
    });
    await expect(preview()).rejects.toMatchObject({ status: 403 });
    await journal.ingest("c4", "c5", { ...incoming, msg_id: "recent" });
    await sql`INSERT INTO wechat_bot_events(native_message_id,chat_id,event_day,event,state)
      SELECT 'history-'||n,${group},${day}::date,${JSON.stringify({ ...event, is_self: true, at_list: [] })}::text::jsonb,'archived' FROM generate_series(1,99) AS n`;
    const first = await preview();
    expect(first).toMatchObject({
      status: "preview",
      event: { msg_id: "recent" },
      next: expect.any(String),
    });
    expect("records" in first && first.records).toHaveLength(100);
    const after = "next" in first ? first.next : undefined;
    const last = await preview({ after });
    expect("records" in last && last.records).toHaveLength(2);
    await setRule({});
    await expect(preview({ after })).rejects.toMatchObject({ status: 403 });
  });

  it("checks the source before and after a Native read without advancing intake or claiming another job", async () => {
    await sql`TRUNCATE wechat_bot_receipts, wechat_bot_events, wechat_bot_binding`;
    await journal.initialize();
    await owner({ action: "connect", key: "key" });
    await owner({
      action: "control",
      enabled: true,
      revision: (await journal.binding()).revision,
    });
    const group = source.threadId;
    const day = "2026-11-11";
    const after = "native:v1";
    const preview = { action: "preview", group, day, after };
    const archive = { action: "archive", source_key: key, day, after };
    const read = () => agent(preview, "owner-run", ["owner-input"]);
    const grant = async (allowDigestPreview: boolean) =>
      owner({
        action: "policy",
        revision: (await journal.binding()).revision,
        policy: {
          ...config.initial_policy,
          groups: { [group]: { allowDigestPreview } },
        },
      });
    const incoming = { ...event, at_list: ["recipient"] };
    await journal.ingest("c0", "c1", incoming);
    await sql`UPDATE wechat_bot_events SET state='ready',message_id='message',expires_at=now()+interval '10 minutes' WHERE source_key=${key}`;
    await expect(read()).rejects.toMatchObject({ status: 403 });
    await expect(agent(archive)).rejects.toMatchObject({ status: 403 });
    await agent({ action: "claim" });
    await grant(true);
    await expect(agent(archive, "wrong-run")).rejects.toMatchObject({
      status: 403,
    });
    await expect(
      agent({ ...archive, group: "other@chatroom" }),
    ).rejects.toMatchObject({ status: 403 });
    await expect(
      agent({ ...archive, day: "2026-11-12" }),
    ).rejects.toMatchObject({ status: 403 });
    await expect(agent(preview)).rejects.toMatchObject({ status: 403 });
    expect(history).not.toHaveBeenCalled();
    const snapshot = () => sql`SELECT * FROM wechat_bot_events ORDER BY seq`;
    const before = await snapshot();
    const page = () =>
      Response.json({
        coverage: { partial: false },
        nextCursor: "secret",
        asOfEventCursor: "boundary",
        viewExpiresAt: Math.floor(Date.now() / 1000) + 60,
        items: [{ ...source, accountId: "native", id: "missing" }],
      });
    history.mockImplementation(async () => page());
    const direct = await read();
    const records = [
      expect.objectContaining({ msg_id: "missing", room_id: group }),
    ];
    expect(direct).toMatchObject({
      status: "preview",
      event: incoming,
      records,
      next: expect.any(String),
    });
    expect(await agent(archive)).toMatchObject({ status: "archive", records });
    await expect(
      agent({ ...archive, after: "next" in direct ? direct.next : "" }),
    ).rejects.toThrow();
    expect(history).toHaveBeenCalledTimes(2);
    history.mockImplementationOnce(async () => {
      await grant(false);
      return page();
    });
    await expect(read()).rejects.toMatchObject({ status: 403 });
    expect(await journal.binding()).toMatchObject({ event_cursor: "c1" });
    expect(await snapshot()).toEqual(before);
  });

  describe("owner-authorized daily deliveries", () => {
    const group = "room@chatroom";
    const daily = "  exact daily message\nsecond line  ";
    const configWithProfile: BotConfig = {
      ...config,
      migrated_wake: {
        sender: "previous",
        bot: "bot-account",
        aliases: [],
        commands: {},
      },
      initial_connected: true,
      initial_enabled: true,
    };
    const due = new Date("2026-11-10T18:30:00Z");
    const png = Buffer.from("89504e470d0a1a0a00000000", "hex");
    const card = {
      name: "report.png",
      delivery: "auto",
      sha256: sha256Hex(png),
    };
    const submitted: unknown[] = [];
    const hub = vi.fn<HttpChannelsTeamHubClient["dispatchWeChatBot"]>();
    const onUpload = vi.fn<() => Promise<void>>();
    const transport = new NativeClient(
      configWithProfile,
      stop.signal,
      async (url, init) => {
        const path = new URL(requestUrlText(url)).pathname;
        if (path.endsWith("/sends/pending"))
          return Response.json({
            id: "pending",
            state: "succeeded",
            destination: group,
          });
        if (path.endsWith("/uploads")) {
          await onUpload();
          return Response.json({ id: "image" });
        }
        if (!path.endsWith("/sends") || typeof init?.body !== "string")
          throw new Error("Unexpected Native operation");
        const payload: unknown = JSON.parse(init.body);
        submitted.push({
          key: new Headers(init.headers).get("idempotency-key"),
          payload,
        });
        if (isRecord(payload) && "text" in payload)
          return Response.json({ id: "sent", state: "server_accepted" });
        return Response.json({
          id: "photo",
          kind: "send",
          state: "succeeded",
          accountId: "native",
          phase: "completed",
          threadId: group,
          sourceId: "image",
          serverMessageId: "123",
          result: { profileProjection: "complete", messageIds: ["saved"] },
        });
      },
    );
    const executor = () =>
      new Worker(
        journal,
        transport,
        { dispatchWeChatBot: hub },
        configWithProfile,
        logger,
        stop.signal,
      );
    beforeAll(async () => {
      await sql`ALTER TABLE wechat_bot_events ALTER COLUMN native_message_id DROP NOT NULL`;
      // TeamHub owns the authorization view. Supply its current rows explicitly.
      await sql`CREATE TABLE wechat_bot_authorized_jobs (
        source_key text PRIMARY KEY, mode text, target_id text, target_name text, fixed_text text, due_at timestamptz)`;
    });
    afterAll(async () => {
      await transport.close();
    });
    beforeEach(async () => {
      await sql`TRUNCATE wechat_bot_receipts, wechat_bot_events, wechat_bot_binding, wechat_bot_authorized_jobs`;
      journal = new Journal(sql, configWithProfile);
      await journal.initialize();
      submitted.length = 0;
      history.mockReset();
      hub.mockReset();
      onUpload.mockReset();
    });

    async function schedule(
      id: string,
      destination: string,
      mode: "text" | "digest" = "text",
      at = due,
    ) {
      const key = sha256Hex(id);
      const event = {
        origin: "routine",
        mode,
        grant_id: "confirmed",
        routine_id: "daily",
        due_at: at.toISOString(),
        target_name: "Office",
      };
      const text = mode === "text" ? daily : "";
      await sql`INSERT INTO wechat_bot_events(native_message_id,chat_id,event,source_key,state,expires_at,files,final_text)
        VALUES(NULL,${destination},${JSON.stringify(event)}::text::jsonb,${key},${mode === "text" ? "published" : "queued"},now()+interval '1 hour','[]',${text})`;
      await sql`INSERT INTO wechat_bot_authorized_jobs VALUES(${key},${mode},${destination},'Office',${text},${at})`;
      return key;
    }

    it("sends only the approved literal once per recipient and slot, independent of the Agent", async () => {
      const groupKey = await schedule("one", group);
      const contactKey = await schedule("two", "friend");
      const nextKey = await schedule(
        "tomorrow",
        group,
        "text",
        new Date(due.valueOf() + 86400000),
      );
      for (const item of [groupKey, contactKey, nextKey]) {
        await sql`UPDATE wechat_bot_binding SET last_send_at=NULL`;
        await executor().deliver("send");
        expect(await journal.reservePart(item, 0)).toMatchObject({
          confirmed: true,
        });
      }
      await executor().deliver("send");
      expect(submitted).toEqual(
        [groupKey, contactKey, nextKey].map((sourceKey, index) => ({
          key: "wx-channel-" + sha256Hex(sourceKey + ":0"),
          payload: { threadId: index === 1 ? "friend" : group, text: daily },
        })),
      );
      expect(hub).not.toHaveBeenCalled();
      expect(await journal.binding()).toMatchObject({ event_cursor: "c0" });
    });

    it("skips stale and changed grants, recovers known receipts and quarantines lost ones", async () => {
      const revoked = await schedule("revoked", group);
      await sql`DELETE FROM wechat_bot_authorized_jobs WHERE source_key=${revoked}`;
      const edited = await schedule("edited", "other");
      await sql`UPDATE wechat_bot_authorized_jobs SET fixed_text='changed' WHERE source_key=${edited}`;
      const known = await schedule("known", group);
      const lost = await schedule("lost", group);
      await sql`UPDATE wechat_bot_events SET state='delivering' WHERE source_key IN (${known},${lost})`;
      await journal.intend(known, 0);
      await journal.receipt(known, 0, "pending");
      await journal.intend(lost, 0);
      for (let i = 0; i < 3; i++) await executor().deliver("send");
      await expect(executor().deliver("send")).rejects.toMatchObject({
        status: 409,
      });
      expect(
        await sql`SELECT state FROM wechat_bot_events WHERE native_message_id IS NULL ORDER BY seq`,
      ).toEqual([
        { state: "failed" },
        { state: "failed" },
        { state: "delivered" },
        { state: "uncertain" },
      ]);
      expect(submitted).toEqual([]);
    });

    it("keeps busy wakes pending without accepting empty ordinary results or posting a substitute", async () => {
      const key = await schedule("waiting", group, "digest");
      const requests: unknown[] = [];
      const busy = new HttpChannelsTeamHubClient({
        baseUrl: "https://hub.invalid",
        credential: "fixture",
        fetchImpl: async (_url, init) => {
          if (typeof init?.body !== "string")
            throw new Error("Missing request");
          requests.push(JSON.parse(init.body));
          return Response.json({ message_id: "" });
        },
      });
      const check = new Worker(
        journal,
        transport,
        busy,
        configWithProfile,
        logger,
        stop.signal,
      );
      await check.deliver("turn");
      const request = {
        tenant_id: "tenant",
        account_id: "account",
        human_id: "human",
        agent_id: "agent",
        runtime_agent_id: "runtime",
        room_id: "private",
        source_key: key,
        text: "",
      };
      expect(await journal.next()).toMatchObject({
        state: "queued",
        message_id: null,
      });
      await sql`UPDATE wechat_bot_events SET state='ready',message_id='message' WHERE source_key=${key}`;
      await check.deliver("turn");
      await agent({ action: "scheduled_claim" });
      await check.deliver("turn");
      expect(requests).toEqual(
        Array(3).fill({ ...request, action: "scheduled_wake" }),
      );
      for (const action of [
        "post",
        "resolve",
        "result",
        "scheduled_result",
      ] as const)
        await expect(
          busy.dispatchWeChatBot({ ...request, action }, stop.signal),
        ).rejects.toThrow();
      await sql`UPDATE wechat_bot_events SET expires_at=now() WHERE source_key=${key}`;
      await check.deliver("turn");
      expect(await journal.next()).toBeUndefined();
      expect(submitted).toEqual([]);
    });

    async function wake() {
      const key = await schedule("digest", group, "digest");
      hub.mockImplementationOnce(async (request) => {
        expect(request).toMatchObject({
          action: "scheduled_wake",
          source_key: key,
          text: "",
        });
        await sql`UPDATE wechat_bot_events SET state='ready',message_id='message' WHERE source_key=${key}`;
        return { message_id: "message" };
      });
      await executor().deliver("turn");
      return key;
    }

    it("confines a scheduled wake to one group, day, current profile and verified PNGs", async () => {
      const key = await wake();
      const claim = { action: "scheduled_claim" };
      expect(await agent({ action: "claim" })).toEqual({ status: "none" });
      await expect(
        agent(claim, "run", ["message", "another"]),
      ).rejects.toMatchObject({ status: 403 });
      expect(await agent(claim)).toEqual({
        source_key: key,
        message_id: "message",
        status: "claimed",
        scheduled: {
          group,
          name: "Office",
          day: "2026-11-11",
          timestamp: due.valueOf() / 1000,
          profile_id: "bot-account",
        },
      });
      const archive = {
        action: "scheduled_archive",
        source_key: key,
        day: "2026-11-11",
      };
      await sql`INSERT INTO wechat_bot_events(native_message_id,chat_id,event_day,event,state)
        VALUES ('included',${group},'2026-11-11','{"msg_id":"included"}','archived'),
               ('other','different@chatroom','2026-11-11','{"msg_id":"other"}','archived')`;
      expect(await agent(archive)).toMatchObject({
        status: "archive",
        records: [{ msg_id: "included" }],
      });
      for (const overrides of [
        { day: "2026-11-10" },
        { source_key: "other" },
        { group },
        { action: "archive" },
      ])
        await expect(agent({ ...archive, ...overrides })).rejects.toThrow();
      await expect(agent(archive, "other")).rejects.toThrow();
      const publish = {
        action: "scheduled_publish",
        source_key: key,
        message_id: "reply",
        text: "",
        files: [card],
      };
      for (const overrides of [
        { text: "injected" },
        { files: [] },
        { files: [{ ...card, delivery: "file" }] },
        { files: [{ ...card, name: "a.jpg" }] },
        { action: "publish" },
      ])
        await expect(agent({ ...publish, ...overrides })).rejects.toThrow();
      await agent(publish);
      await agent(publish);
      expect(await agent(claim)).toMatchObject({
        status: "published",
        published_message_id: "reply",
      });
      hub.mockResolvedValueOnce({
        message_id: "reply",
        files: [
          {
            ...card,
            media_type: "image/png",
            data_base64: png.toString("base64"),
          },
        ],
      });
      await executor().deliver("send");
      expect(hub.mock.calls[1]?.[0]).toMatchObject({
        action: "scheduled_result",
        source_key: key,
        run_id: "run",
        text: "",
      });
      expect(hub.mock.calls[1]?.[0]).not.toHaveProperty("shared_room_id");
      expect(submitted).toEqual([
        {
          key: "wx-channel-" + sha256Hex(key + ":0"),
          payload: {
            threadId: group,
            kind: "image",
            sourceId: "image",
            imageQuality: "original",
          },
        },
      ]);
    });

    it("lets another recipient progress during a transient digest retry and rejects disguised images", async () => {
      const key = await wake();
      await agent({ action: "scheduled_claim" });
      const invalid = Buffer.from("not an image");
      const file = { ...card, sha256: sha256Hex(invalid) };
      await agent({
        action: "scheduled_publish",
        source_key: key,
        message_id: "reply",
        text: "",
        files: [file],
      });
      await schedule("independent", "contact");
      const retry = executor();
      hub
        .mockRejectedValueOnce(new Error("Temporary timeout"))
        .mockResolvedValueOnce({
          message_id: "reply",
          files: [
            {
              ...file,
              media_type: "image/png",
              data_base64: invalid.toString("base64"),
            },
          ],
        });
      await expect(retry.deliver("send")).rejects.toThrow("Temporary timeout");
      await retry.deliver("send");
      await expect(retry.deliver("send")).rejects.toThrow();
      expect(submitted).toEqual([
        expect.objectContaining({
          payload: { threadId: "contact", text: daily },
        }),
      ]);
      expect(await journal.next()).toBeUndefined();
    });

    it("rechecks the grant after reading Native history and before sending a completed upload", async () => {
      const key = await wake();
      await agent({ action: "scheduled_claim" });
      const revoke = async () => {
        await sql`DELETE FROM wechat_bot_authorized_jobs WHERE source_key=${key}`;
      };
      history.mockImplementationOnce(async () => {
        await revoke();
        return Response.json({
          coverage: { partial: false },
          nextCursor: null,
          asOfEventCursor: "view",
          viewExpiresAt: Math.floor(Date.now() / 1000) + 600,
          items: [{ ...source, accountId: "native" }],
        });
      });
      const read = {
        action: "scheduled_archive",
        source_key: key,
        day: "2026-11-11",
        after: "native:v1",
      };
      await expect(agent(read)).rejects.toMatchObject({ status: 403 });
      await expect(agent({ action: "scheduled_claim" })).rejects.toMatchObject({
        status: 403,
      });
      await sql`INSERT INTO wechat_bot_authorized_jobs VALUES(${key},'digest',${group},'Office','',${due})`;
      await agent({
        action: "scheduled_publish",
        source_key: key,
        message_id: "reply",
        text: "",
        files: [card],
      });
      hub.mockResolvedValueOnce({
        message_id: "reply",
        files: [
          {
            ...card,
            media_type: "image/png",
            data_base64: png.toString("base64"),
          },
        ],
      });
      onUpload.mockImplementationOnce(revoke);
      await expect(executor().deliver("send")).rejects.toMatchObject({
        status: 403,
      });
      expect(submitted).toEqual([]);
    });
  });
});
