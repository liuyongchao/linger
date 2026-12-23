import { sleep } from "@linger/service-kit";
import { sha256Hex, type JsonLogger } from "@linger/service-kit/node";
import type { components } from "@linger/wire-contracts/teamhub-internal/types";

import {
  DispatchRejected,
  type HttpChannelsTeamHubClient,
} from "../teamhub-client.js";
import type { BotConfig } from "./config.js";
import type { Job, Journal, Lane } from "./journal.js";
import {
  NativeRequestFailed,
  type NativeClient,
  type OutgoingFile,
} from "./native.js";
import { BotFault, requireValue } from "./policy.js";

type Dispatch = components["schemas"]["WeChatBotInternalRequest"];
type Result = components["schemas"]["WeChatBotInternalResponse"];
type Failure = NonNullable<Dispatch["failure"]>;

function parts(job: Job, result?: Result) {
  if (job.native_message_id === null) {
    if (job.event.mode === "text") return [job.final_text];
    requireValue(job.final_text === "" && Array.isArray(job.files));
  }
  requireValue(result);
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
      if (job.native_message_id === null)
        requireValue(
          manifest.delivery === "auto" &&
            /\.png$/iu.test(file.name) &&
            file.media_type === "image/png" &&
            bytes.subarray(0, 8).toString("hex") === "89504e470d0a1a0a",
        );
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

// Identifiers only: chat text and names stay out of logs.
function jobFields(job: Job) {
  return {
    source_key: job.source_key,
    message_id: job.message_id,
    run_id: job.run_id,
  };
}

export class Worker {
  readonly #journal: Journal;
  readonly #native: NativeClient;
  readonly #hub: Pick<HttpChannelsTeamHubClient, "dispatchWeChatBot">;
  readonly #logger: JsonLogger;
  readonly #config: BotConfig;
  readonly #signal: AbortSignal;
  readonly #deferred: Partial<Record<Lane, string>> = {};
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
    const job = await this.#journal.next(lane, this.#deferred[lane]);
    delete this.#deferred[lane];
    if (!job) return;
    if (!(await this.#journal.permitted(job))) {
      await this.#abandon(job, "not_permitted");
      return;
    }
    const c = this.#config;
    const identity = this.#identity(job);
    if (job.native_message_id === null) {
      if (job.event.mode === "text") {
        requireValue(lane === "send");
        return this.#deliverParts(job);
      }
      if (lane === "turn") {
        // TeamHub atomically binds the real wake, defers when busy and retires
        // terminal Runs. No inferred completion or fabricated incoming event.
        const reply = await this.#dispatch(job, {
          ...identity,
          action: "scheduled_wake",
          text: "",
        });
        if (job.state === "queued" && reply?.message_id === "")
          this.#deferred.turn = job.seq;
        return;
      }
    } else if (job.state === "ready" || job.state === "claimed") {
      if (job.expired) {
        await this.#abandon(job, "expired");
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
    } else if (job.state === "queued") {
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
      action: job.native_message_id === null ? "scheduled_result" : "result",
      message_id: job.message_id,
      run_id: job.run_id!,
      published_message_id: job.published_message_id!,
      files: Array.isArray(job.files) ? job.files : job.files?.files,
      text: job.final_text,
      ...(job.native_message_id !== null && c.shared_room_id
        ? { shared_room_id: c.shared_room_id }
        : {}),
    };
    const result = await this.#dispatch(job, request);
    if (!result) return;
    return this.#deliverParts(job, result);
  }

  #identity(job: Job) {
    const c = this.#config;
    return {
      tenant_id: c.tenant_id,
      account_id: c.account_id,
      human_id: c.human_id,
      agent_id: c.agent_id,
      runtime_agent_id: c.runtime_agent_id,
      room_id: c.room_id,
      source_key: job.source_key,
    };
  }

  // Ends a job that cannot be delivered. Once a send has started, its arrival
  // is unknown whatever stopped it.
  async #abandon(job: Job, cause: Failure, error?: unknown) {
    const started = job.state === "delivering";
    await this.#journal.advance(job, started ? "uncertain" : "failed");
    const failure = started ? "send_unconfirmed" : cause;
    this.#logger.log("warn", "channels.wechat_bot_delivery_incomplete", {
      state: job.state,
      reason: failure,
      ...(error instanceof BotFault || error instanceof NativeRequestFailed
        ? { status: error.status }
        : {}),
      ...jobFields(job),
    });
    await this.#announce(job, failure);
  }

  // Scheduled pushes answer no incoming message, so there is no reply to report.
  async #announce(job: Job, failure: Failure, code?: string) {
    if (job.native_message_id === null) return;
    try {
      await this.#hub.dispatchWeChatBot(
        {
          ...this.#identity(job),
          action: "delivery_failed",
          text: "",
          failure,
          ...(code && /^[a-z_]{1,64}$/u.test(code)
            ? { failure_code: code }
            : {}),
        },
        this.#signal,
      );
    } catch (error) {
      this.#logger.log("warn", "channels.wechat_bot_failure_notice_failed", {
        ...(error instanceof DispatchRejected
          ? { status: error.status, reason: error.reason }
          : {}),
        ...jobFields(job),
      });
    }
  }

  async #deliverParts(job: Job, result?: Result) {
    try {
      const outgoing = parts(job, result);
      if (job.state === "published")
        await this.#journal.advance(job, "delivering");
      for (const [index, part] of outgoing.entries())
        await this.#send(job, index, part);
      await this.#journal.advance(job, "delivered");
    } catch (error) {
      if (!this.#signal.aborted) {
        await this.#abandon(job, "content_unsendable", error);
      }
      throw error;
    }
  }

  async #dispatch(job: Job, request: Dispatch) {
    try {
      return await this.#hub.dispatchWeChatBot(request, this.#signal);
    } catch (error) {
      if (!(error instanceof DispatchRejected)) {
        if (request.action === "scheduled_result")
          this.#deferred.send = job.seq;
        if (request.action === "scheduled_wake" && job.state === "queued")
          this.#deferred.turn = job.seq;
        throw error;
      }
      await this.#journal.advance(
        job,
        job.state === "delivering" ? "uncertain" : "failed",
      );
      this.#logger.log("warn", "channels.wechat_bot_dispatch_rejected", {
        operation: request.action,
        status: error.status,
        reason: error.reason,
        ...jobFields(job),
      });
      await this.#announce(
        job,
        job.state === "uncertain" ? "send_unconfirmed" : "check_rejected",
        error.reason,
      );
      return;
    }
  }

  async #send(job: Job, index: number, part: string | OutgoingFile) {
    const key = job.source_key;
    const stored = await this.#journal.reservePart(key, index);
    if (stored?.confirmed) return;
    const target = job.native_message_id === null ? job.chat_id : job.event;
    const destination =
      typeof target === "string" ? target : target.room_id || target.from_user;
    const kind = typeof part === "string" ? "text" : "media";
    if (stored?.native_id) {
      await this.#native.confirm(stored.native_id, destination, kind);
    } else {
      const wait = await this.#journal.cooldown();
      if (wait) await sleep(wait, this.#signal);
      const check = async () => {
        if (!(await this.#journal.permitted(job))) throw new BotFault(403);
      };
      await check();
      await this.#journal.intend(key, index);
      const submitted = await this.#native.submit(
        target,
        part,
        "wx-channel-" + sha256Hex(key + ":" + index),
        job.native_message_id === null ? check : undefined,
      );
      await this.#journal.receipt(key, index, submitted.id);
      await this.#native.confirm(submitted.id, destination, kind, submitted);
    }
    await this.#journal.confirmed(key, index);
  }
}
