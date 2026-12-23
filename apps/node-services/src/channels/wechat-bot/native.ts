import { readFileSync } from "node:fs";

import { isRecord, sleep } from "@linger/service-kit";
import { readBoundedBytes } from "@linger/service-kit/channel-bridge";
import { sha256Hex } from "@linger/service-kit/node";
import type { components } from "@linger/wire-contracts/node-services-internal/types";
import { Agent } from "undici";

import type { BotConfig } from "./config.js";
import { normalizeMessage, requireValue, type EventRecord } from "./policy.js";

type DirectoryItem = components["schemas"]["WeChatBotDirectoryItem"];
export class NativeRequestFailed extends Error {
  constructor(readonly status: number) {
    super("Native request failed");
  }
}
class TemporaryNativeFailure extends NativeRequestFailed {}
export interface HistoryRequest {
  scope: string;
  group: string;
  day: string;
  after: string;
}

interface HistoryCursor {
  scope: string;
  cursor: string;
  boundary: string;
  expires: number;
  oldest: number;
}

export interface OutgoingFile {
  name: string;
  kind: "file" | "image";
  bytes: Uint8Array<ArrayBuffer>;
}

function segment(value: unknown): string {
  requireValue(
    typeof value === "string" &&
      !!value.trim() &&
      value !== "." &&
      value !== "..",
  );
  return encodeURIComponent(value);
}

function recentItem(
  item: Record<string, unknown>,
  id: string,
  kind: DirectoryItem["kind"],
  previous?: DirectoryItem,
): DirectoryItem | undefined {
  const label = (value: unknown) =>
    typeof value === "string" && value.trim() && value.trim() !== id
      ? value.trim()
      : undefined;
  const remark = label(item.remark) ?? previous?.remark;
  const nickname = label(item.nickname) ?? previous?.nickname;
  const name = remark ?? nickname ?? label(item.displayName) ?? previous?.name;
  if (!name) return;
  const at = isRecord(item.lastMessage)
    ? item.lastMessage.createdAt
    : undefined;
  const timestamp = typeof at === "string" ? Date.parse(at) : NaN;
  return {
    id,
    name,
    kind,
    ...(nickname && { nickname }),
    ...(remark && { remark }),
    ...(Number.isFinite(timestamp) && {
      last_active_at: new Date(timestamp).toISOString(),
    }),
  };
}

export class NativeClient {
  readonly #base: string;
  readonly #account: string;
  readonly #migrated: BotConfig["migrated_wake"];
  readonly #authorization: string;
  readonly #dispatcher: Agent;
  readonly #fetch: typeof fetch;
  readonly #signal: AbortSignal;
  readonly #days: Intl.DateTimeFormat;
  readonly #cursors = new Map<string, HistoryCursor>();

  constructor(
    config: BotConfig,
    signal: AbortSignal,
    fetchImpl: typeof fetch = fetch,
  ) {
    this.#account = config.native_account_id;
    this.#days = new Intl.DateTimeFormat("sv-SE", {
      timeZone: config.time_zone,
    });
    this.#migrated = config.migrated_wake;
    this.#base =
      config.native_base_url +
      "/v1/accounts/" +
      segment(config.native_account_id);
    this.#authorization = "Bearer " + config.native_token;
    this.#dispatcher = new Agent({
      connect: { ca: readFileSync(config.native_ca_file) },
    });
    this.#fetch = fetchImpl;
    this.#signal = signal;
  }

  close() {
    return this.#dispatcher.destroy();
  }

  async #request(
    path: string,
    body?: FormData | Record<string, unknown>,
    key?: string,
    signal?: AbortSignal,
  ) {
    const headers = new Headers({ authorization: this.#authorization });
    if (key) headers.set("idempotency-key", key);
    if (body && !(body instanceof FormData))
      headers.set("content-type", "application/json");
    const options: RequestInit & { dispatcher: Agent } = {
      method: body ? "POST" : "GET",
      headers,
      dispatcher: this.#dispatcher,
      redirect: "error",
      body: body instanceof FormData ? body : JSON.stringify(body),
      signal: AbortSignal.any([
        this.#signal,
        signal ?? AbortSignal.timeout(key ? 120_000 : 20_000),
      ]),
    };
    const response = await this.#fetch(this.#base + path, options);
    if (!response.ok) {
      await response.body?.cancel();
      if (
        response.status >= 500 ||
        response.status === 429 ||
        response.status === 408
      )
        throw new TemporaryNativeFailure(response.status);
      throw new NativeRequestFailed(response.status);
    }
    return response;
  }

  async #json(
    path: string,
    body?: FormData | Record<string, unknown>,
    key?: string,
    signal?: AbortSignal,
  ) {
    const bytes = await readBoundedBytes(
      await this.#request(path, body, key, signal),
      2 * 1024 * 1024,
    );
    requireValue(bytes);
    // Native can return 64-bit server IDs as JSON numbers. Never round a quote.
    const value: unknown = JSON.parse(
      new TextDecoder().decode(bytes),
      (_: string, item: unknown, ctx?: { source?: string }) =>
        typeof item === "number" &&
        !Number.isSafeInteger(item) &&
        /^\d+$/u.test(ctx?.source ?? "")
          ? ctx?.source
          : item,
    );
    requireValue(isRecord(value));
    return value;
  }

  async events(cursor: string) {
    const page = await this.#json("/events?limit=100&after=" + segment(cursor));
    const events = page.items ?? page.events;
    requireValue(Array.isArray(events) && events.length <= 100);
    return events.map((event: unknown) => {
      requireValue(
        isRecord(event) && typeof event.cursor === "string" && event.cursor,
      );
      const kind = event.type ?? event.kind;
      requireValue(typeof kind === "string" && kind);
      if (!["message.committed", "message", "message.created"].includes(kind))
        return { cursor: event.cursor };
      requireValue(isRecord(event.data));
      const id = event.data.messageId ?? event.data.id;
      requireValue(typeof id === "string" && id);
      return {
        cursor: event.cursor,
        id,
        thread:
          typeof event.data.threadId === "string" ? event.data.threadId : "",
      };
    });
  }

  async message(id: string, thread: string): Promise<EventRecord> {
    const message = await this.#json("/messages/" + segment(id));
    requireValue(
      message.accountId === undefined || message.accountId === this.#account,
    );
    return normalizeMessage(message, id, thread, this.#migrated);
  }

  async history({ scope, group, day, after }: HistoryRequest) {
    const prior = this.#cursors.get(after);
    requireValue(
      after === "native:v1" ||
        (prior?.scope === scope && prior.expires > Date.now() / 1000),
    );
    const query = new URLSearchParams({ limit: "100" });
    if (prior) query.set("cursor", prior.cursor);
    const page = await this.#json(
      "/threads/" + segment(group) + "/messages?" + query.toString(),
    );
    const {
      items,
      coverage,
      asOfEventCursor: boundary,
      viewExpiresAt: expires,
      nextCursor: cursor,
    } = page;
    requireValue(
      Array.isArray(items) &&
        items.length <= 100 &&
        isRecord(coverage) &&
        coverage.partial === false &&
        validId(boundary) &&
        typeof expires === "number" &&
        expires > Date.now() / 1000 &&
        (!prior ||
          (boundary === prior.boundary && expires === prior.expires)) &&
        (cursor === null ||
          (validId(cursor) &&
            cursor.length <= 8192 &&
            cursor !== prior?.cursor &&
            items.length > 0)),
    );
    const records: Record<string, unknown>[] = [];
    let oldest = prior?.oldest ?? Infinity;
    let past = false;
    for (const item of items) {
      requireValue(isRecord(item) && validId(item.id));
      if (item.deleted === true) continue;
      requireValue(
        item.accountId === this.#account &&
          item.threadId === group &&
          typeof item.createdAt === "string" &&
          /(?:Z|[+-]\d\d:\d\d)$/u.test(item.createdAt),
      );
      const event = normalizeMessage(item, item.id, group, this.#migrated);
      requireValue(event.timestamp > 0 && event.timestamp <= oldest);
      oldest = event.timestamp;
      const local = this.#days.format(oldest * 1000);
      if (local < day) past = true;
      if (local === day) records.push({ ...event });
    }
    if (!cursor || past) return { records };

    // Keep Native pagination and event cursors inside this channel session.
    const next = "native:v1:" + sha256Hex(JSON.stringify([scope, cursor]));
    this.#cursors.set(next, { scope, cursor, boundary, expires, oldest });
    if (this.#cursors.size > 1024)
      this.#cursors.delete(this.#cursors.keys().next().value!);
    return { records, next };
  }

  async directory(recent = false): Promise<DirectoryItem[]> {
    const items = new Map<string, DirectoryItem>();
    const excluded = new Set<string>();
    const signal = AbortSignal.timeout(15_000);
    for (const path of ["/contacts", "/threads"]) {
      const contacts = path === "/contacts";
      let cursor = "";
      const seen = new Set<string>();
      do {
        requireValue(!seen.has(cursor) && seen.size < 256);
        seen.add(cursor);
        const page = await this.#json(
          path + "?limit=100" + (cursor ? "&cursor=" + segment(cursor) : ""),
          undefined,
          undefined,
          signal,
        );
        requireValue(Array.isArray(page.items));
        for (const item of page.items) {
          if (
            !isRecord(item) ||
            item.deleted === true ||
            (item.accountId !== undefined && item.accountId !== this.#account)
          )
            continue;
          const id = (contacts ? item.username : item.peerId) || item.id;
          if (typeof id !== "string" || !id) continue;
          const group = id.endsWith("@chatroom");
          if (contacts && group) continue;
          if (recent) {
            const category = isRecord(item.classification)
              ? item.classification.category
              : undefined;
            if (
              excluded.has(id) ||
              id === this.#migrated?.bot ||
              item.blocked === true ||
              item.relation === "non_contact" ||
              (category !== undefined &&
                category !== "unknown" &&
                category !== (group ? "group" : "openim")) ||
              (!contacts && item.kind !== (group ? "group" : "direct"))
            ) {
              excluded.add(id);
              items.delete(id);
              continue;
            }
            const entry = recentItem(
              item,
              id,
              group ? "group" : "contact",
              items.get(id),
            );
            if (entry) items.set(id, entry);
            continue;
          }
          if (!contacts && !group) continue;
          const name =
            [item.remark, item.displayName, item.nickname].find(
              (s): s is string => typeof s === "string" && !!s.trim(),
            ) ?? id;
          items.set(id, { kind: group ? "group" : "contact", id, name });
        }
        cursor = typeof page.nextCursor === "string" ? page.nextCursor : "";
      } while (cursor);
    }
    const result = [...items.values()];
    return recent
      ? result.sort((a, b) =>
          (b.last_active_at ?? "").localeCompare(a.last_active_at ?? ""),
        )
      : result;
  }

  async avatars(ids: string[], refresh: boolean) {
    const signal = AbortSignal.timeout(12_000);
    const results = await Promise.allSettled(
      [...new Set(ids)].map(async (id) => {
        const path = "/avatars/" + segment(id);
        if (refresh) {
          let op = await this.#json(path + "/refresh", {}, undefined, signal);
          const key = segment(op.id);
          requireValue(
            op.accountId === undefined || op.accountId === this.#account,
          );
          while (op.state !== "succeeded") {
            if (
              [
                "failed",
                "cancelled",
                "expired",
                "rejected",
                "needs_review",
              ].includes(String(op.state))
            )
              throw new Error("Avatar refresh failed");
            await sleep(350, AbortSignal.any([this.#signal, signal]));
            op = await this.#json(
              "/account-operations/" + key,
              undefined,
              undefined,
              signal,
            );
            requireValue(
              segment(op.id) === key &&
                (op.accountId === undefined || op.accountId === this.#account),
            );
          }
        }
        const response = await this.#request(
          path,
          undefined,
          undefined,
          signal,
        );
        const type = response.headers
          .get("content-type")
          ?.split(";")[0]
          ?.trim();
        const bytes = await readBoundedBytes(response, 192 * 1024);
        requireValue(
          bytes?.length &&
            type &&
            ["image/jpeg", "image/png", "image/webp"].includes(type),
        );
        return [
          id,
          "data:" + type + ";base64," + Buffer.from(bytes).toString("base64"),
        ] as const;
      }),
    );
    return Object.fromEntries(
      results.flatMap((result) =>
        result.status === "fulfilled" ? [result.value] : [],
      ),
    );
  }

  async submit(
    target: EventRecord | string,
    part: string | OutgoingFile,
    key: string,
    beforeSend?: () => Promise<void>,
  ) {
    const threadId =
      typeof target === "string" ? target : target.room_id || target.from_user;
    let body: Record<string, unknown>;
    if (typeof part === "string") {
      const quote = typeof target === "string" ? undefined : target.quote;
      body = {
        threadId,
        text: part,
        ...(quote
          ? {
              quote: { messageId: quote.message_id, serverId: quote.server_id },
            }
          : {}),
      };
    } else {
      const form = new FormData();
      form.set(
        "file",
        new Blob([part.bytes], { type: "application/octet-stream" }),
        part.name,
      );
      const upload = await this.#json("/uploads", form, key + "-upload");
      const sourceId =
        upload.id ||
        upload.sourceId ||
        (isRecord(upload.source) && upload.source.id);
      requireValue(typeof sourceId === "string" && sourceId);
      body = {
        threadId,
        sourceId,
        kind: part.kind,
        ...(part.kind === "image" ? { imageQuality: "original" } : {}),
      };
    }
    // A scheduled grant can be revoked while uploading the image.
    await beforeSend?.();
    const receipt = await this.#json("/sends", body, key);
    requireValue(typeof receipt.id === "string" && receipt.id);
    return { id: receipt.id, receipt, sourceId: body.sourceId };
  }

  async confirm(
    id: string,
    destination: string,
    kind: "text" | "media",
    submitted?: { receipt: Record<string, unknown>; sourceId: unknown },
  ) {
    const signal = AbortSignal.timeout(300_000);
    const path = (kind === "media" ? "/jobs/" : "/sends/") + segment(id);
    const poll = async () => {
      for (let attempt = 0; ; attempt++) {
        try {
          return await this.#json(path, undefined, undefined, signal);
        } catch (error) {
          if (
            attempt >= 2 ||
            !(
              error instanceof TemporaryNativeFailure ||
              error instanceof TypeError
            )
          )
            throw error;
          await sleep(1000, AbortSignal.any([this.#signal, signal]));
        }
      }
    };
    let current = submitted?.receipt ?? (await poll());
    let sourceId = submitted?.sourceId;
    let serverId: string | undefined;
    while (true) {
      requireValue(
        current.id === id &&
          (current.accountId === undefined ||
            current.accountId === this.#account),
      );
      const state = current.state ?? current.status;
      requireValue(typeof state === "string");
      if (kind === "text") {
        requireValue(
          current.kind === undefined &&
            current.threadId === undefined &&
            (current.destination === undefined ||
              current.destination === destination),
        );
        // A NativeSendIntent has no media phase. Older servers return just id/state.
        if (state === "server_accepted" || state === "succeeded") return;
        requireValue(
          ["queued", "submitting", "accepted", "sent"].includes(state),
        );
        if (state === "accepted" || state === "sent") {
          requireValue(
            current.accountId === this.#account &&
              current.destination === destination,
          );
          if (current.serverId != null) {
            requireValue(
              validId(current.serverId) &&
                (!serverId || serverId === current.serverId),
            );
            serverId = current.serverId;
          }
          if (serverId && validId(current.localMessageId)) return;
        }
      } else {
        requireValue(
          current.accountId === this.#account &&
            current.threadId === destination &&
            current.kind === "send" &&
            validId(current.sourceId) &&
            (!sourceId || sourceId === current.sourceId),
        );
        sourceId = current.sourceId;
        requireValue(
          ["queued", "running", "accepted", "completed", "succeeded"].includes(
            state,
          ),
        );
        if (current.serverMessageId != null) {
          requireValue(
            validId(current.serverMessageId) &&
              (!serverId || serverId === current.serverMessageId),
          );
          serverId = current.serverMessageId;
        }
        // Native marks a job completed before the local message is durably projected.
        if (
          state !== "queued" &&
          state !== "running" &&
          current.phase === "completed"
        ) {
          const result = isRecord(current.result) ? current.result : {};
          requireValue(
            result.profileProjection !== "unknown" &&
              result.profileProjection !== "not_applicable",
          );
          if (serverId && result.profileProjection === "complete") {
            requireValue(
              Array.isArray(result.messageIds) &&
                result.messageIds.length === 1 &&
                validId(result.messageIds[0]),
            );
            return;
          }
        }
      }
      await sleep(1000, AbortSignal.any([this.#signal, signal]));
      current = await poll();
    }
  }
}

function validId(value: unknown): value is string {
  return typeof value === "string" && !!value.trim();
}
