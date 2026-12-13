import { sleep } from "@linger/service-kit";
import { sha256Hex, type JsonLogger } from "@linger/service-kit/node";
import type { components } from "@linger/wire-contracts/teamhub-internal/types";

import {
  DispatchRejected,
  type HttpChannelsTeamHubClient,
} from "../teamhub-client.js";
import type { BotConfig } from "./config.js";
import type { Job, Journal, Lane } from "./journal.js";
import type { NativeClient, OutgoingFile } from "./native.js";
import { admitted, BotFault, requireValue } from "./policy.js";

type Dispatch = components["schemas"]["WeChatBotInternalRequest"];
type Result = components["schemas"]["WeChatBotInternalResponse"];

function parts(job: Job, result: Result) {
  const files = result.files ?? [];
  requireValue(
    result.message_id === job.published_message_id && Array.isArray(files),
  );
  const output: (string | OutgoingFile)[] = [];
  let total = 0;
  let index = 0;
  function append(text: string, attachments: Dispatch["files"]) {
    if (text) output.push(text);
    requireValue(attachments);
    for (const manifest of attachments) {
      const file = files[index++];
      requireValue(file);
      const bytes = Buffer.from(file.data_base64, "base64");
      total += bytes.byteLength;
      requireValue(
        total <= 24 * 1024 * 1024 &&
          file.name === manifest.name &&
          file.sha256 === manifest.sha256 &&
          sha256Hex(bytes) === manifest.sha256,
      );
      output.push({
        name: file.name,
        bytes,
        kind:
          manifest.delivery === "auto" && file.media_type.startsWith("image/")
            ? "image"
            : "file",
      });
    }
  }
  if (Array.isArray(job.files)) append(job.final_text, job.files);
  else {
    append(job.final_text, job.files.files);
    for (const reply of job.files.additional_replies)
      append(reply.text, reply.files);
  }
  requireValue(output.length && index === files.length);
  return output;
}

export class Worker {
  readonly #journal: Journal;
  readonly #native: NativeClient;
  readonly #hub: Pick<HttpChannelsTeamHubClient, "dispatchWeChatBot">;
  readonly #logger: JsonLogger;
  readonly #config: BotConfig;
  readonly #signal: AbortSignal;
  #healthy = false;
  constructor(
    journal: Journal,
    native: NativeClient,
    hub: Pick<HttpChannelsTeamHubClient, "dispatchWeChatBot">,
    config: BotConfig,
    logger: JsonLogger,
    signal: AbortSignal,
  ) {
    this.#journal = journal;
    this.#native = native;
    this.#hub = hub;
    this.#config = config;
    this.#logger = logger;
    this.#signal = signal;
  }

  get healthy() {
    return this.#healthy;
  }

  async run() {
    await Promise.all([
      this.#loop("receive", 2000),
      this.#loop("turn", 500),
      this.#loop("send", 500),
    ]);
  }

  async #loop(action: "receive" | Lane, delay: number) {
    let failures = 0;
    while (!this.#signal.aborted) {
      try {
        if (action === "receive") await this.receive();
        else await this.deliver(action);
        failures = 0;
      } catch {
        if (this.#signal.aborted) break;
        if (action === "receive") this.#healthy = false;
        if (!failures)
          this.#logger.log("warn", "channels.wechat_bot_unavailable", {
            operation: action,
          });
        failures = Math.min(failures + 1, 6);
      }
      await sleep(Math.min(30_000, delay * 2 ** failures), this.#signal).catch(
        () => undefined,
      );
    }
  }

  async receive() {
    const binding = await this.#journal.binding();
    if (!binding.connected) return;
    let after = binding.event_cursor;
    for (const item of await this.#native.events(after)) {
      this.#signal.throwIfAborted();
      const event =
        item.id && !(await this.#journal.seen(item.id))
          ? await this.#native.message(item.id, item.thread)
          : undefined;
      await this.#journal.ingest(after, item.cursor, event);
      after = item.cursor;
    }
    this.#healthy = true;
  }

  async deliver(lane: Lane) {
    const job = await this.#journal.next(lane);
    if (!job) return;
    if (!admitted((await this.#journal.binding()).policy, job.event)) {
      await this.#journal.advance(
        job,
        job.state === "delivering" ? "uncertain" : "failed",
      );
      return;
    }
    const c = this.#config;
    const identity = {
      tenant_id: c.tenant_id,
      account_id: c.account_id,
      human_id: c.human_id,
      agent_id: c.agent_id,
      runtime_agent_id: c.runtime_agent_id,
      room_id: c.room_id,
      source_key: job.source_key,
    };
    if (job.state === "ready" || job.state === "claimed") {
      if (job.expired) {
        await this.#journal.advance(job, "failed");
        return;
      }
      const reply = await this.#dispatch(job, {
        ...identity,
        action: "resolve",
        multiple: true,
        message_id: job.message_id,
        text: "",
      });
      if (reply) await this.#journal.complete(job, reply);
      return;
    }
    if (job.state === "queued") {
      let text = job.event.content.trim()
        ? job.event.content
        : JSON.stringify({
            type: job.event.msg_type,
            source_event: job.event.raw,
          });
      if (job.event.group_context) text = job.event.group_context + "\n" + text;
      const reply = await this.#dispatch(job, {
        ...identity,
        action: "post",
        text,
      });
      if (reply) await this.#journal.advance(job, "ready", reply.message_id);
      return;
    }
    const request: Dispatch = {
      ...identity,
      action: "result",
      message_id: job.message_id,
      run_id: job.run_id!,
      published_message_id: job.published_message_id!,
      files: Array.isArray(job.files) ? job.files : job.files?.files,
      text: job.final_text,
      ...(c.shared_room_id ? { shared_room_id: c.shared_room_id } : {}),
    };
    const result = await this.#dispatch(job, request);
    if (!result) return;
    try {
      const outgoing = parts(job, result);
      if (job.state === "published")
        await this.#journal.advance(job, "delivering");
      for (const [index, part] of outgoing.entries())
        await this.#send(job, index, part);
      await this.#journal.advance(job, "delivered");
    } catch (error) {
      if (!this.#signal.aborted) {
        await this.#journal.advance(
          job,
          job.state === "delivering" ? "uncertain" : "failed",
        );
        this.#logger.log("warn", "channels.wechat_bot_delivery_incomplete", {
          state: job.state,
        });
      }
      throw error;
    }
  }

  async #dispatch(job: Job, request: Dispatch) {
    try {
      return await this.#hub.dispatchWeChatBot(request, this.#signal);
    } catch (error) {
      if (!(error instanceof DispatchRejected)) throw error;
      await this.#journal.advance(
        job,
        job.state === "delivering" ? "uncertain" : "failed",
      );
      this.#logger.log("warn", "channels.wechat_bot_dispatch_rejected", {
        operation: request.action,
      });
      return;
    }
  }

  async #send(job: Job, index: number, part: string | OutgoingFile) {
    const key = job.source_key;
    const stored = await this.#journal.reservePart(key, index);
    if (stored?.confirmed) return;
    const destination = job.event.room_id || job.event.from_user;
    const kind = typeof part === "string" ? "text" : "media";
    if (stored?.native_id) {
      await this.#native.confirm(stored.native_id, destination, kind);
    } else {
      const wait = await this.#journal.cooldown();
      if (wait) await sleep(wait, this.#signal);
      if (!admitted((await this.#journal.binding()).policy, job.event))
        throw new BotFault(403);
      await this.#journal.intend(key, index);
      const submitted = await this.#native.submit(
        job.event,
        part,
        "wx-channel-" + sha256Hex(key + ":" + index),
      );
      await this.#journal.receipt(key, index, submitted.id);
      await this.#native.confirm(submitted.id, destination, kind, submitted);
    }
    await this.#journal.confirmed(key, index);
  }
}
