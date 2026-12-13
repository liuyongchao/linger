import { isRecord } from "@linger/service-kit";
import { sha256Hex } from "@linger/service-kit/node";
import type { components } from "@linger/wire-contracts/node-services-internal/types";

export type Policy = components["schemas"]["WeChatBotWakePolicy"];
type Mode = Policy["dmPolicy"];
type Rule = Policy["groups"][string];

export class BotFault extends Error {
  constructor(readonly status: 400 | 403 | 409 | 503 = 400) {
    super("Invalid or unavailable WeChat Bot operation");
  }
}

export function requireValue(condition: unknown): asserts condition {
  if (!condition) throw new BotFault();
}

function mode(value: unknown): Mode {
  requireValue(
    value === "disabled" || value === "allowlist" || value === "open",
  );
  return value;
}

function normalize(id: string): string {
  return id
    .trim()
    .replace(/^(?:agent-)?wechat:/iu, "")
    .trim();
}

function members(value: unknown): string[] {
  requireValue(Array.isArray(value) && value.length <= 2048);
  return [
    ...new Set(
      value.map((raw: unknown) => {
        requireValue(typeof raw === "string");
        const id = normalize(raw);
        requireValue(id.length >= 1 && id.length <= 256 && !/[\s:]/u.test(id));
        return id;
      }),
    ),
  ];
}

export function parsePolicy(value: unknown): Policy {
  requireValue(
    isRecord(value) &&
      isRecord(value.groups) &&
      Object.keys(value).every((key) =>
        [
          "dmPolicy",
          "allowFrom",
          "groupPolicy",
          "groupAllowFrom",
          "groups",
        ].includes(key),
      ) &&
      Object.keys(value.groups).length <= 512,
  );
  const groups: Policy["groups"] = {};
  for (const [raw, rule] of Object.entries(value.groups)) {
    const id = normalize(raw);
    requireValue(
      (id === "*" || /^[\w.-]+@chatroom$/u.test(id)) &&
        id.length <= 256 &&
        !Object.hasOwn(groups, id) &&
        isRecord(rule) &&
        Object.keys(rule).every((key) =>
          [
            "groupPolicy",
            "allowFrom",
            "enabled",
            "requireMention",
            "allowDigestPreview",
          ].includes(key),
        ),
    );
    const parsed: Rule = {};
    requireValue(id !== "*" || rule.allowDigestPreview === undefined);
    for (const key of [
      "enabled",
      "requireMention",
      "allowDigestPreview",
    ] as const) {
      const setting = rule[key];
      if (setting !== undefined) {
        requireValue(typeof setting === "boolean");
        parsed[key] = setting;
      }
    }
    if (rule.groupPolicy !== undefined)
      parsed.groupPolicy = mode(rule.groupPolicy);
    if (rule.allowFrom !== undefined)
      parsed.allowFrom = members(rule.allowFrom);
    groups[id] = parsed;
  }
  return {
    dmPolicy: mode(value.dmPolicy),
    allowFrom: members(value.allowFrom),
    groupPolicy: mode(value.groupPolicy),
    groupAllowFrom: members(value.groupAllowFrom),
    groups,
  };
}

export interface MigratedWake {
  sender: string;
  bot: string;
  aliases: string[];
  commands: Record<string, string[]>;
}

export interface EventRecord {
  msg_id: string;
  msg_type: number;
  from_user: string;
  to_user: string;
  room_id: string;
  chat_name: string;
  content: string;
  timestamp: number;
  at_list: string[];
  is_group: boolean;
  is_self: boolean;
  raw: {
    provider: "agent_wechat";
    data: {
      native_wake_mention: boolean;
      native_trigger_eligible: boolean;
      serverId?: string;
    } & Record<string, unknown>;
  };
  quote?: { message_id: string; server_id: string };
}

function triggerEligible(msg: Record<string, unknown>): boolean {
  if (
    msg.direction !== "incoming" ||
    !msg.senderId ||
    typeof msg.type !== "number" ||
    ![1, 3, 34, 42, 43, 47, 48, 49, 66, 67].includes(msg.type)
  )
    return false;
  if (
    msg.type === 49 &&
    [62, 74, 131, 2000, 2001, 2002, 2011].includes(Number(msg.appMessageType))
  )
    return false;
  const summary = msg.summary ?? {};
  if (
    !isRecord(summary) ||
    ["transfer", "red_packet", "split_bill", "file_upload"].includes(
      String(summary.kind),
    )
  )
    return false;
  if ([42, 66, 67].includes(msg.type)) return summary.kind === "contact_card";
  if (msg.type === 48 && !msg.location) return false;
  return (
    (msg.type !== 1 && msg.type !== 48) ||
    (typeof msg.body === "string" && !!msg.body)
  );
}

export function normalizeMessage(
  message: unknown,
  id: string,
  expectedThread: string,
  migrated?: MigratedWake,
): EventRecord {
  requireValue(isRecord(message) && message.id === id && !!id);
  const thread = message.threadId || expectedThread;
  requireValue(
    typeof thread === "string" &&
      !!thread &&
      (!expectedThread || thread === expectedThread),
  );
  const isGroup = thread.endsWith("@chatroom");
  const self =
    message.isSelf === true ||
    message.is_self === true ||
    ["outgoing", "out", "send"].includes(String(message.direction));
  const mentions = isRecord(message.mentions) ? message.mentions : {};
  const at = Array.isArray(mentions.userIds)
    ? mentions.userIds.filter((v): v is string => typeof v === "string")
    : [];
  if (message.isMentioned === true) at.push("mentioned");
  const sender = typeof message.senderId === "string" ? message.senderId : "";
  const type =
    typeof message.type === "number" && Number.isSafeInteger(message.type)
      ? message.type
      : 0;
  const name =
    [message.threadName, message.chatName, message.title]
      .find((s): s is string => typeof s === "string" && !!s.trim())
      ?.trim() ?? "";
  const text =
    [message.body, message.text].find(
      (s): s is string => typeof s === "string" && !!s,
    ) ?? "";
  const timestamp =
    Math.floor(
      Date.parse(
        typeof message.createdAt === "string" ? message.createdAt : "",
      ) / 1000,
    ) || 0;
  const server = message.serverId ?? message.server_id;
  const serverId =
    typeof server === "string" || Number.isSafeInteger(server)
      ? String(server).trim()
      : "";
  return {
    msg_id: id,
    msg_type: type,
    from_user: sender,
    to_user: isGroup ? "" : thread,
    room_id: isGroup ? thread : "",
    chat_name: name,
    content: text,
    timestamp,
    at_list: at,
    is_group: isGroup,
    is_self: self,
    ...(serverId ? { quote: { message_id: id, server_id: serverId } } : {}),
    raw: {
      provider: "agent_wechat",
      data: {
        msgId: id,
        msgType: type,
        from_user: sender,
        to_user: isGroup ? "" : thread,
        from_group: isGroup ? thread : "",
        chat_name: name,
        content: text,
        timestamp,
        atlist: at,
        is_self: self,
        native_trigger_eligible: triggerEligible(message),
        ...(isGroup &&
        migrated &&
        sender === migrated.sender &&
        (at.includes(migrated.bot) ||
          message.isMentioned === true ||
          migrated.aliases.some((alias) => text.includes(alias)) ||
          migrated.commands[thread]?.includes(text.trim()))
          ? { migrated_wake: true }
          : {}),
        native_wake_mention:
          mentions.state === "known" &&
          (mentions.self === true || mentions.all === true),
        ...(serverId ? { serverId } : {}),
      },
    },
  };
}

export function sourceKey(event: EventRecord): string {
  // Retain the original channel's JSON separator for idempotency across cutovers.
  return sha256Hex(
    "[" +
      JSON.stringify(event.room_id || event.from_user) +
      ", " +
      JSON.stringify(event.msg_id) +
      "]",
  );
}

export function admitted(policy: Policy, event: EventRecord): boolean {
  const sender = normalize(event.from_user);
  if (
    !sender ||
    event.is_self ||
    event.raw.data.native_trigger_eligible !== true
  )
    return false;
  const permits = (access: Mode, ids: string[]) =>
    access === "open" ||
    (access === "allowlist" && (ids.includes("*") || ids.includes(sender)));
  if (!event.is_group) return permits(policy.dmPolicy, policy.allowFrom);
  const group = policy.groups[event.room_id] ?? {};
  const defaults = policy.groups["*"] ?? {};
  const override = group.allowFrom ?? defaults.allowFrom;
  const ids = override?.length
    ? override
    : policy.groupAllowFrom.length
      ? policy.groupAllowFrom
      : policy.allowFrom;
  return (
    (group.enabled ?? defaults.enabled) !== false &&
    permits(
      group.groupPolicy ?? defaults.groupPolicy ?? policy.groupPolicy,
      ids,
    ) &&
    ((group.requireMention ?? defaults.requireMention) === false ||
      event.raw.data.native_wake_mention === true ||
      (group.requireMention === undefined &&
        defaults.requireMention === undefined &&
        event.raw.data.migrated_wake === true))
  );
}
