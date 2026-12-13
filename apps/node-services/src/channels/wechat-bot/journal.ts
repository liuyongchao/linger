import { timingSafeEqual } from "node:crypto";

import { isRecord } from "@linger/service-kit";
import { sha256Hex } from "@linger/service-kit/node";
import type { components } from "@linger/wire-contracts/node-services-internal/types";
import type { components as Hub } from "@linger/wire-contracts/teamhub-internal/types";
import type postgres from "postgres";

import type { BotConfig } from "./config.js";
import type { NativeClient, HistoryRequest } from "./native.js";
import {
  admitted,
  BotFault,
  parsePolicy,
  requireValue,
  sourceKey,
  type EventRecord,
  type Policy,
} from "./policy.js";

type Wire = components["schemas"];
type Reply = Hub["schemas"]["WeChatBotReply"];
export type Lane = "turn" | "send";
type State =
  | "queued"
  | "ready"
  | "claimed"
  | "published"
  | "delivering"
  | "delivered"
  | "uncertain"
  | "failed";
export interface Job {
  state: State;
  source_key: string;
  event: EventRecord & { group_context?: string };
  chat_id: string;
  message_id: string;
  run_id: string | null;
  published_message_id: string | null;
  files:
    | Reply["files"]
    | { files: Reply["files"]; additional_replies: Reply[] };
  final_text: string;
  expired: boolean;
}

interface Binding {
  connected: boolean;
  enabled: boolean;
  revision: string;
  event_cursor: string;
  policy: Policy;
}

function manifest(value: unknown): Wire["WeChatBotFile"][] {
  requireValue(Array.isArray(value) && value.length <= 32);
  return value.map((file: unknown) => {
    requireValue(
      isRecord(file) &&
        typeof file.name === "string" &&
        file.name.length > 0 &&
        file.name.length <= 255 &&
        !/[\\/\r\n]/u.test(file.name) &&
        typeof file.sha256 === "string" &&
        /^[a-f0-9]{64}$/u.test(file.sha256) &&
        (file.delivery === "auto" || file.delivery === "file"),
    );
    return { name: file.name, sha256: file.sha256, delivery: file.delivery };
  });
}

function replyManifest(
  result: Hub["schemas"]["WeChatBotCompletion"],
): Job["files"] {
  const ids = new Set<string>();
  function checked(reply: Reply): Reply {
    const { published_message_id: id, text } = reply;
    const files = manifest(reply.files);
    requireValue(
      typeof id === "string" &&
        id.trim() &&
        !ids.has(id) &&
        typeof text === "string" &&
        (text.trim() || files.length),
    );
    ids.add(id);
    return { published_message_id: id, text, files };
  }
  const { files } = checked(result);
  if (result.additional_replies === undefined) return files;
  requireValue(
    Array.isArray(result.additional_replies) &&
      result.additional_replies.length,
  );
  return { files, additional_replies: result.additional_replies.map(checked) };
}

function validateDay(day: unknown): asserts day is string {
  requireValue(
    typeof day === "string" &&
      /^\d{4}-\d\d-\d\d$/u.test(day) &&
      Number.isFinite(Date.parse(day)) &&
      new Date(day).toISOString().startsWith(day),
  );
}

async function historyPage(
  sql: postgres.TransactionSql,
  chat: string,
  day: string,
  after = "0",
) {
  requireValue(typeof after === "string" && /^\d{1,18}$/u.test(after));
  const rows = await sql<{ seq: string; record: Record<string, unknown> }[]>`
    SELECT seq::text, (event - 'group_context') || jsonb_build_object('received_at',received_at,'intake_paused',intake_paused,
      'channel','linger','should_forward',state <> 'archived') AS record
    FROM wechat_bot_events WHERE chat_id=${chat} AND event_day=${day} AND seq>${after}::bigint
    ORDER BY wechat_bot_events.seq LIMIT 101`;
  return {
    records: rows.slice(0, 100).map((row) => row.record),
    next: rows.length > 100 ? rows[99]!.seq : undefined,
  };
}

// TeamHub verifies the owner's structured Agent reference. A preview never
// claims a delivery job, even if the requested group has a pending event.
async function previewMention(
  sql: postgres.TransactionSql,
  binding: Binding,
  { run_id, message_ids, request }: Wire["WeChatBotNodeAgentRequest"],
) {
  const { group, day } = request;
  validateDay(day);
  requireValue(
    typeof group === "string" &&
      group.length <= 256 &&
      /^[\w.-]+@chatroom$/u.test(group) &&
      Object.keys(request).every((field) =>
        ["action", "group", "day", "after"].includes(field),
      ),
  );
  const policy = parsePolicy(binding.policy);
  if (
    !binding.enabled ||
    policy.groups[group]?.allowDigestPreview !== true ||
    message_ids.length !== 1
  )
    throw new BotFault(403);

  // Use the most recent actual mention of the account on this local day.
  // An ambiguous or revoked mention must not silently select an older identity.
  const [row] = await sql<{ event: EventRecord }[]>`
    SELECT event - 'group_context' AS event FROM wechat_bot_events
    WHERE chat_id=${group} AND event_day=${day} AND NOT intake_paused
      AND event #> '{raw,data,native_wake_mention}' = 'true'::jsonb
      AND event->'is_self' = 'false'::jsonb
      AND NOT EXISTS (SELECT 1 FROM wechat_bot_events
                      WHERE message_id=${message_ids[0]!} OR run_id=${run_id})
    ORDER BY seq DESC LIMIT 1`;
  const mention = row?.event;
  if (
    !mention?.is_group ||
    mention.room_id !== group ||
    !admitted(policy, mention) ||
    !Array.isArray(mention.at_list)
  )
    throw new BotFault(403);
  const targets = new Set(mention.at_list.filter((id) => id !== "mentioned"));
  const [target] = targets;
  if (
    targets.size !== 1 ||
    !target ||
    /^(?:all|notifyall)$/iu.test(target) ||
    /[@\s,]/u.test(target)
  )
    throw new BotFault(403);
  return mention;
}

interface NativeRead {
  history: HistoryRequest;
  response: Wire["WeChatBotAgentResponse"];
}

export class Journal {
  readonly #db: postgres.Sql;
  readonly #config: BotConfig;
  readonly #days: Intl.DateTimeFormat;

  constructor(db: postgres.Sql, config: BotConfig) {
    this.#db = db;
    this.#config = config;
    this.#days = new Intl.DateTimeFormat("sv-SE", {
      timeZone: config.time_zone,
    });
  }

  async initialize() {
    const c = this.#config;
    await this.#db.begin(async (sql) => {
      const inserted = await sql`INSERT INTO wechat_bot_binding
        (tenant_id,account_id,human_id,room_id,agent_id,runtime_agent_id,shared_room_id,native_account_id,
        connected,enabled,policy,event_cursor)
        VALUES (${c.tenant_id},${c.account_id},${c.human_id},${c.room_id},${c.agent_id},${c.runtime_agent_id},
          ${c.shared_room_id},${c.native_account_id},${c.initial_connected},${c.initial_enabled},
          ${JSON.stringify(c.initial_policy)}::text::jsonb,${c.initial_cursor})
        ON CONFLICT DO NOTHING RETURNING singleton`;
      if (inserted.length && c.initial_seen_message_ids.length) {
        await sql`INSERT INTO wechat_bot_events(native_message_id,state)
          SELECT unnest(${sql.array(c.initial_seen_message_ids)}::text[]),'archived'
          ON CONFLICT DO NOTHING`;
      }
      const matching =
        await sql`SELECT room_id, agent_id, runtime_agent_id, shared_room_id FROM wechat_bot_binding
        WHERE tenant_id=${c.tenant_id} AND account_id=${c.account_id} AND human_id=${c.human_id}
        AND native_account_id=${c.native_account_id} FOR UPDATE`;
      const row = matching[0];
      if (!row) throw new BotFault(409);
      if (
        row.room_id !== c.room_id ||
        row.agent_id !== c.agent_id ||
        row.runtime_agent_id !== c.runtime_agent_id ||
        row.shared_room_id !== c.shared_room_id
      ) {
        const changed =
          await sql`UPDATE wechat_bot_binding SET room_id=${c.room_id}, agent_id=${c.agent_id},
          runtime_agent_id=${c.runtime_agent_id}, shared_room_id=${c.shared_room_id}, revision=revision+1
          WHERE NOT enabled AND NOT EXISTS (SELECT 1 FROM wechat_bot_events WHERE state NOT IN ('archived','delivered','failed'))
          RETURNING singleton`;
        if (!changed.length) throw new BotFault(409);
      }
    });
  }

  async binding(): Promise<Binding> {
    const [row] = await this.#db<
      Binding[]
    >`SELECT connected,enabled,revision::text,event_cursor,policy FROM wechat_bot_binding`;
    if (!row) throw new BotFault(503);
    return { ...row, policy: parsePolicy(row.policy) };
  }

  async edit(request: Wire["WeChatBotOwnerRequest"]) {
    const sql = this.#db;
    if (request.action === "connect") {
      if (
        typeof request.key !== "string" ||
        !timingSafeEqual(
          Buffer.from(sha256Hex(request.key), "hex"),
          Buffer.from(this.#config.key_sha256, "hex"),
        )
      )
        throw new BotFault(403);
      await sql`UPDATE wechat_bot_binding SET connected=true,revision=revision+1 WHERE NOT connected`;
      return;
    }
    requireValue(typeof request.revision === "string");
    if (request.action === "control")
      requireValue(typeof request.enabled === "boolean");
    else requireValue(request.action === "policy");
    const update =
      request.action === "control"
        ? sql`enabled=${request.enabled!}`
        : sql`policy=${JSON.stringify(parsePolicy(request.policy))}::text::jsonb`;
    const rows =
      await sql`UPDATE wechat_bot_binding SET ${update},revision=revision+1
      WHERE connected AND revision::text=${request.revision} RETURNING revision`;
    if (!rows.length) throw new BotFault(409);
  }

  async seen(id: string) {
    const rows = await this
      .#db`SELECT 1 FROM wechat_bot_events WHERE native_message_id=${id}`;
    return rows.length > 0;
  }

  async ingest(after: string, cursor: string, event?: EventRecord) {
    // Locking the binding couples pause, policy and the checkpoint with durable admission.
    await this.#db.begin(async (sql) => {
      const [row] = await sql<
        Binding[]
      >`UPDATE wechat_bot_binding SET event_cursor=${cursor}
        WHERE event_cursor=${after} RETURNING connected,enabled,policy`;
      if (!row) throw new BotFault(409);
      if (!event) return;
      const queued =
        row.enabled &&
        row.connected &&
        admitted(parsePolicy(row.policy), event);
      const day = this.#days.format(
        event.timestamp ? event.timestamp * 1000 : Date.now(),
      );
      // A pre-upgrade post can still need a byte-identical replay after a lost response.
      const record: Job["event"] = { ...event };
      if (queued && event.is_group) {
        const group = sha256Hex(event.room_id).slice(0, 12);
        const sender = sha256Hex(
          JSON.stringify([event.room_id, event.from_user]),
        ).slice(0, 12);
        record.group_context = `[WeChat group=${group} sender=${sender}]`;
      }
      await sql`INSERT INTO wechat_bot_events(native_message_id,chat_id,event_day,event,intake_paused,source_key,state)
        VALUES (${event.msg_id},${event.room_id || event.to_user},${day},${JSON.stringify(record)}::text::jsonb,
          ${!row.enabled},${sourceKey(event)},${queued ? "queued" : "archived"})
        ON CONFLICT (native_message_id) DO NOTHING`;
    });
  }

  async agent(
    input: Wire["WeChatBotNodeAgentRequest"],
    native: Pick<NativeClient, "history">,
  ): Promise<Wire["WeChatBotAgentResponse"]> {
    const result = await this.#resolve(input);
    if (!("history" in result)) return result;

    // Release the binding lock during I/O. A revoked grant or a new mention
    // invalidates the page even when the original request was authorized.
    const page = await native.history(result.history);
    const current = await this.#resolve(input);
    if (
      !("history" in current) ||
      current.history.scope !== result.history.scope
    )
      throw new BotFault(403);
    return { ...current.response, ...page };
  }

  async #resolve(
    input: Wire["WeChatBotNodeAgentRequest"],
  ): Promise<Wire["WeChatBotAgentResponse"] | NativeRead> {
    const { run_id, message_ids, request } = input;
    requireValue(
      typeof run_id === "string" &&
        run_id.trim() &&
        Array.isArray(message_ids) &&
        message_ids.every((id) => typeof id === "string" && id),
    );
    return this.#db.begin(async (sql) => {
      const [binding] = await sql<
        Binding[]
      >`SELECT connected,enabled,revision::text,policy FROM wechat_bot_binding FOR SHARE`;
      if (!binding?.connected) throw new BotFault(403);
      const after = request.after;
      const native = typeof after === "string" && after.startsWith("native:");
      const read = async (
        group: string,
        source: EventRecord,
        response: Wire["WeChatBotAgentResponse"],
      ) => {
        const { day } = request;
        validateDay(day);
        if (!native)
          return {
            ...response,
            ...(await historyPage(sql, group, day, after)),
          };
        if (
          !source.is_group ||
          group !== source.room_id ||
          !/^[\w.-]+@chatroom$/u.test(group) ||
          !source.timestamp ||
          day !== this.#days.format(source.timestamp * 1000)
        )
          throw new BotFault(403);
        const scope = sha256Hex(
          JSON.stringify([
            binding.revision,
            run_id,
            message_ids,
            request.action,
            source.msg_id,
            group,
            day,
          ]),
        );
        return { history: { scope, group, day, after }, response };
      };
      if (request.action === "preview") {
        const mention = await previewMention(sql, binding, input);
        return read(mention.room_id, mention, {
          status: "preview",
          event: { ...mention },
        });
      }
      const jobs = await sql<
        Job[]
      >`SELECT *,expires_at <= now() AS expired FROM wechat_bot_events
        WHERE message_id=ANY(${sql.array(message_ids)}::text[]) AND state IN ('ready','claimed','published','delivering','delivered','uncertain')
        AND (run_id IS NULL OR run_id=${run_id}) LIMIT 2 FOR UPDATE`;
      const job = jobs[0];
      if (!job && request.action === "claim")
        return { status: "none" as const };
      if (
        !job ||
        jobs.length !== 1 ||
        !admitted(parsePolicy(binding.policy), job.event) ||
        (job.expired && !job.published_message_id)
      )
        throw new BotFault(403);
      const key = job.source_key;
      if (request.action === "claim") {
        if (job.state === "ready") {
          await sql`UPDATE wechat_bot_events SET state='claimed',run_id=${run_id} WHERE source_key=${key}`;
        }
        const event = { ...job.event };
        delete event.group_context;
        return {
          status: job.published_message_id
            ? ("published" as const)
            : ("claimed" as const),
          source_key: key,
          message_id: job.message_id,
          event,
          published_message_id: job.published_message_id ?? undefined,
        };
      }
      if (request.source_key !== key || job.run_id !== run_id)
        throw new BotFault(403);
      if (request.action === "archive") {
        if (native && (job.state !== "claimed" || request.group !== undefined))
          throw new BotFault(403);
        return read(job.chat_id, job.event, { status: "archive" });
      }
      requireValue(
        request.action === "publish" &&
          typeof request.message_id === "string" &&
          request.message_id.trim() &&
          typeof request.text === "string",
      );
      const files = manifest(request.files);
      requireValue(request.text.trim() || files.length);
      const saved =
        await sql`UPDATE wechat_bot_events SET published_message_id=${request.message_id},
        final_text=${request.text},files=${JSON.stringify(files)}::text::jsonb,
        state=CASE WHEN state='claimed' THEN 'published' ELSE state END WHERE source_key=${key}
        AND (state='claimed' OR (published_message_id=${request.message_id} AND final_text=${request.text}
          AND files=${JSON.stringify(files)}::text::jsonb)) RETURNING published_message_id`;
      if (!saved.length) throw new BotFault(409);
      return {
        status: "published" as const,
        published_message_id: request.message_id,
      };
    });
  }

  async next(lane?: Lane) {
    const sql = this.#db;
    const states =
      lane === "turn"
        ? sql`state IN ('queued','ready','claimed')`
        : lane === "send"
          ? sql`state IN ('published','delivering')`
          : sql`state IN ('queued','ready','claimed','published','delivering')`;
    const [job] = await sql<
      Job[]
    >`SELECT *,expires_at <= now() AS expired FROM wechat_bot_events
      WHERE ${states} ORDER BY seq LIMIT 1`;
    return job;
  }

  async complete(job: Job, reply: Hub["schemas"]["WeChatBotInternalResponse"]) {
    const result = reply.completion;
    requireValue(reply.message_id === job.message_id);
    if (!result) return;
    const files = replyManifest(result);
    requireValue(
      typeof result.run_id === "string" &&
        result.run_id.trim() &&
        (!job.run_id || result.run_id === job.run_id),
    );
    // An explicit Skill may claim or publish while TeamHub resolves the Run.
    // Do not replace its receipt or its original-file delivery preference.
    await this
      .#db`UPDATE wechat_bot_events SET state='published',run_id=${result.run_id},
      published_message_id=${result.published_message_id},final_text=${result.text},
      files=${JSON.stringify(files)}::text::jsonb
      WHERE source_key=${job.source_key} AND message_id=${job.message_id}
      AND state=${job.state} AND state IN ('ready','claimed') AND expires_at>now()
      AND (run_id IS NULL OR run_id=${result.run_id})`;
  }

  async advance(job: Job, state: State, messageId?: string) {
    const sql = this.#db;
    const message = messageId
      ? sql`, message_id=${messageId}, expires_at=now()+interval '40 minutes'`
      : sql``;
    const result =
      await sql`UPDATE wechat_bot_events SET state=${state} ${message}
      WHERE source_key=${job.source_key} AND state=${job.state} RETURNING state`;
    if (!result.length) throw new BotFault(409);
    job.state = state;
  }

  async reservePart(key: string, part: number) {
    const sql = this.#db;
    const [row] = await sql<
      { confirmed: boolean; native_id: string | null }[]
    >`SELECT confirmed,native_id FROM wechat_bot_receipts
      WHERE source_key=${key} AND part=${part}`;
    if (row && !row.native_id) throw new BotFault(409);
    return row;
  }

  async cooldown() {
    const [row] = await this.#db<{ delay: number }[]>`SELECT
      greatest(0,extract(epoch from last_send_at + interval '5 seconds' - now()) * 1000)::integer AS delay
      FROM wechat_bot_binding`;
    return row?.delay ?? 0;
  }

  async intend(key: string, part: number) {
    await this
      .#db`INSERT INTO wechat_bot_receipts(source_key,part) VALUES (${key},${part})`;
  }

  async receipt(key: string, part: number, id: string) {
    await this.#db.begin(async (sql) => {
      await sql`UPDATE wechat_bot_receipts SET native_id=${id} WHERE source_key=${key} AND part=${part}`;
      await sql`UPDATE wechat_bot_binding SET last_send_at=clock_timestamp()`;
    });
  }

  async confirmed(key: string, part: number) {
    await this
      .#db`UPDATE wechat_bot_receipts SET confirmed=true WHERE source_key=${key} AND part=${part}`;
  }
}
