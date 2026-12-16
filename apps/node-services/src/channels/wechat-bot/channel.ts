import { isRecord, sleep } from "@linger/service-kit";
import type { JsonLogger } from "@linger/service-kit/node";
import type { components } from "@linger/wire-contracts/node-services-internal/types";
import postgres from "postgres";

import type { ChannelsConfig } from "../config.js";
import { HttpChannelsTeamHubClient } from "../teamhub-client.js";
import { readBotConfig, type BotConfig } from "./config.js";
import { Journal } from "./journal.js";
import { NativeClient } from "./native.js";
import { BotFault, requireValue } from "./policy.js";
import { Worker } from "./worker.js";

type Wire = components["schemas"];

interface Session {
  journal: Journal;
  native: NativeClient;
  worker: Worker;
  binding: BotConfig;
}

export async function command(
  value: unknown,
  session?: Session,
): Promise<Wire["WeChatBotNodeResponse"]> {
  requireValue(
    isRecord(value) &&
      isRecord(value.request) &&
      (value.kind === "agent" || value.kind === "owner"),
  );
  const input = value as Wire["WeChatBotNodeRequest"];
  const c = session?.binding;
  if (input.kind === "agent") {
    if (
      !session ||
      !c ||
      input.tenant_id !== c.tenant_id ||
      input.room_id !== c.room_id ||
      input.agent_id !== c.runtime_agent_id
    )
      throw new BotFault(403);
    return session.journal.agent(input, session.native);
  }
  const { request } = input;
  if (
    !session ||
    !c ||
    input.tenant_id !== c.tenant_id ||
    input.account_id !== c.account_id ||
    input.human_id !== c.human_id
  ) {
    if (request.action === "status") return { available: false };
    throw new BotFault(403);
  }
  const { journal, native, worker } = session;
  let settings = await journal.binding();
  if (
    request.action !== "connect" &&
    request.action !== "status" &&
    !settings.connected
  )
    throw new BotFault(403);
  switch (request.action) {
    case "connect":
    case "control":
    case "policy":
      await journal.edit(request);
      settings = await journal.binding();
      break;
    case "directory":
      return {
        available: true,
        items: await native.directory(request.recent === true),
      };
    case "avatars":
      requireValue(
        Array.isArray(request.ids) &&
          request.ids.length <= 16 &&
          request.ids.every(
            (id) =>
              typeof id === "string" &&
              /^[A-Za-z0-9_@.-]{1,256}$/u.test(id) &&
              id !== "." &&
              id !== "..",
          ),
      );
      return {
        available: true,
        avatars: await native.avatars(request.ids, request.refresh !== false),
      };
    case "status":
      break;
    default:
      throw new BotFault();
  }
  if (!settings.connected) return { available: true, connected: false };
  return {
    available: true,
    connected: true,
    enabled: settings.enabled,
    revision: settings.revision,
    policy: settings.policy,
    healthy: worker.healthy,
  };
}

export class WeChatBot {
  readonly #config: ChannelsConfig;
  readonly #logger: JsonLogger;
  readonly #fetch: typeof fetch;
  readonly #stop = new AbortController();
  #running?: Promise<void>;
  #session?: Session;

  constructor(
    config: ChannelsConfig,
    logger: JsonLogger,
    fetchImpl: typeof fetch = fetch,
  ) {
    this.#config = config;
    this.#logger = logger;
    this.#fetch = fetchImpl;
  }

  start() {
    if (this.#config.wechatBot) this.#running ??= this.#supervise();
  }

  stop() {
    this.#stop.abort();
    return this.#running;
  }

  command(value: unknown) {
    return command(value, this.#session);
  }

  async #supervise() {
    let retry = false;
    while (!this.#stop.signal.aborted) {
      try {
        await this.#sessionLoop();
      } catch {
        if (!retry)
          this.#logger.log("warn", "channels.wechat_bot_start_failed", {});
      }
      if (this.#stop.signal.aborted) return;
      retry = true;
      await sleep(5000, this.#stop.signal).catch(() => undefined);
    }
  }

  async #sessionLoop() {
    const {
      wechatBot,
      teamHubCredential,
      managementCredential,
      teamHubBaseUrl,
    } = this.#config;
    requireValue(
      wechatBot &&
        wechatBot.databaseUrl &&
        teamHubCredential &&
        managementCredential,
    );
    const binding = readBotConfig(wechatBot.configFile);
    const disconnected = new AbortController();
    const signal = AbortSignal.any([disconnected.signal, this.#stop.signal]);
    const hub = new HttpChannelsTeamHubClient({
      baseUrl: teamHubBaseUrl,
      credential: teamHubCredential,
      fetchImpl: this.#fetch,
    });
    const db = postgres(wechatBot.databaseUrl, { max: 3, connect_timeout: 5 });
    // The session lock connection never returns to a rotating query pool.
    const leader = postgres(wechatBot.databaseUrl, {
      max: 1,
      idle_timeout: 0,
      max_lifetime: 0,
      connect_timeout: 5,
      onclose: () => disconnected.abort(),
    });
    let native: NativeClient | undefined;
    try {
      const [row] =
        await leader`SELECT pg_try_advisory_lock(hashtextextended('linger.wechat_bot',0)) AS active`;
      if (!row?.active) throw new BotFault(409);
      native = new NativeClient(binding, signal, this.#fetch);
      const journal = new Journal(db, binding);
      await journal.initialize();
      signal.throwIfAborted();
      const worker = new Worker(
        journal,
        native,
        hub,
        binding,
        this.#logger,
        signal,
      );
      this.#session = { journal, native, worker, binding };
      this.#logger.log("info", "channels.wechat_bot_started", {});
      await worker.run();
    } finally {
      this.#session = undefined;
      disconnected.abort();
      await Promise.allSettled([db.end({ timeout: 3 }), native?.close()]);
      await leader.end({ timeout: 3 });
    }
  }
}
