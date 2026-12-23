import { createJsonLogger } from "@linger/service-kit/node";
import { describe, expect, it } from "vitest";

import { HttpChannelsTeamHubClient } from "../../src/channels/teamhub-client.js";
import type { BotConfig } from "../../src/channels/wechat-bot/config.js";
import type { Job, Journal } from "../../src/channels/wechat-bot/journal.js";
import type { NativeClient } from "../../src/channels/wechat-bot/native.js";
import { Worker } from "../../src/channels/wechat-bot/worker.js";

const config = {
  tenant_id: "tenant",
  account_id: "account",
  human_id: "human",
  agent_id: "agent",
  runtime_agent_id: "runtime",
  room_id: "private",
  shared_room_id: "",
} as BotConfig;

function harness(
  patch: Partial<Job>,
  options: { permitted?: boolean; submit?: () => Promise<unknown> } = {},
) {
  const job = {
    seq: "1",
    source_key: "source",
    native_message_id: "native",
    message_id: "input",
    run_id: "run",
    published_message_id: "output",
    final_text: "secret chat body",
    files: [],
    chat_id: "team@chatroom",
    event: { room_id: "team@chatroom", from_user: "sender" },
    state: "published",
    expired: false,
    ...patch,
  } as unknown as Job;
  const journal = {
    next: async () => job,
    permitted: async () => options.permitted ?? true,
    advance: async (target: Job, state: Job["state"]) => {
      target.state = state;
    },
    reservePart: async () => undefined,
    cooldown: async () => 0,
    intend: async () => undefined,
    receipt: async () => undefined,
    confirmed: async () => undefined,
  } as unknown as Journal;
  const native = {
    submit: options.submit ?? (async () => ({ id: "sent", receipt: {} })),
    confirm: async () => undefined,
  } as unknown as NativeClient;
  const requests: Record<string, unknown>[] = [];
  let resultStatus = 200;
  const hub = new HttpChannelsTeamHubClient({
    baseUrl: "http://teamhub.invalid",
    credential: "secret-token",
    fetchImpl: async (_url, init) => {
      const request = JSON.parse(init?.body as string) as Record<
        string,
        unknown
      >;
      requests.push(request);
      if (request.action === "result" && resultStatus !== 200)
        return Response.json(
          { error: { code: "reply_text_mismatch", message: "refused" } },
          { status: resultStatus },
        );
      return Response.json({ message_id: "output", files: [] });
    },
  });
  const lines: string[] = [];
  const logger = createJsonLogger({
    service: "test",
    write: (line) => lines.push(String(line)),
  });
  const worker = new Worker(
    journal,
    native,
    hub,
    config,
    logger,
    new AbortController().signal,
  );
  return {
    job,
    worker,
    requests,
    reject: () => (resultStatus = 403),
    logs: () =>
      lines.map((line) => JSON.parse(line) as Record<string, unknown>),
    raw: () => lines.join(""),
    notices: () =>
      requests.filter((request) => request.action === "delivery_failed"),
  };
}

const identifiers = {
  source_key: "source",
  message_id: "input",
  run_id: "run",
};

describe("WeChat reply failures", () => {
  it("logs why TeamHub refused a reply and reports it once", async () => {
    const test = harness({});
    test.reject();

    await test.worker.deliver("send");

    expect(test.job.state).toBe("failed");
    expect(test.logs()).toContainEqual(
      expect.objectContaining({
        event: "channels.wechat_bot_dispatch_rejected",
        operation: "result",
        status: 403,
        reason: "reply_text_mismatch",
        ...identifiers,
      }),
    );
    expect(test.notices()).toEqual([
      expect.objectContaining({
        source_key: "source",
        failure: "check_rejected",
        failure_code: "reply_text_mismatch",
        text: "",
      }),
    ]);
    expect(test.raw()).not.toMatch(/secret/u);
  });

  it("says nothing about a reply that was sent", async () => {
    const test = harness({});

    await test.worker.deliver("send");

    expect(test.job.state).toBe("delivered");
    expect(test.notices()).toEqual([]);
    expect(test.logs()).toEqual([]);
  });

  it("reports a send whose arrival is unknown", async () => {
    const test = harness(
      {},
      { submit: () => Promise.reject(new Error("socket closed")) },
    );

    await expect(test.worker.deliver("send")).rejects.toThrow();

    expect(test.job.state).toBe("uncertain");
    expect(test.notices()).toEqual([
      expect.objectContaining({ failure: "send_unconfirmed" }),
    ]);
    expect(test.logs()).toContainEqual(
      expect.objectContaining({
        event: "channels.wechat_bot_delivery_incomplete",
        state: "uncertain",
        reason: "send_unconfirmed",
        ...identifiers,
      }),
    );
  });

  it.each([
    ["not_permitted", {}, { permitted: false }],
    ["expired", { state: "ready", expired: true }, {}],
  ] as const)(
    "reports a reply dropped as %s",
    async (reason, patch, options) => {
      const test = harness(patch, options);

      await test.worker.deliver("turn");

      expect(test.job.state).toBe("failed");
      expect(test.notices()).toEqual([
        expect.objectContaining({ failure: reason }),
      ]);
      expect(test.logs()).toContainEqual(
        expect.objectContaining({ reason, ...identifiers }),
      );
    },
  );
});
