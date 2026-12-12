import { readFileSync } from "node:fs";

import { isRecord } from "@linger/service-kit";

import { resolveConfiguredPath } from "../../paths.js";
import {
  parsePolicy,
  requireValue,
  type Policy,
  type MigratedWake,
} from "./policy.js";

function migratedWake(value: unknown): MigratedWake | undefined {
  if (value === undefined) return;
  requireValue(isRecord(value));
  const { sender, bot, aliases, commands } = value;
  const names = (items: unknown): items is string[] =>
    Array.isArray(items) &&
    items.length <= 128 &&
    items.every(
      (item: unknown) =>
        typeof item === "string" && !!item.trim() && item.length <= 256,
    );
  requireValue(
    typeof sender === "string" &&
      !!sender.trim() &&
      sender !== "*" &&
      typeof bot === "string" &&
      !!bot.trim() &&
      names(aliases) &&
      isRecord(commands),
  );
  const groups: Record<string, string[]> = {};
  for (const [room, items] of Object.entries(commands)) {
    requireValue(/^[\w.-]+@chatroom$/u.test(room) && names(items));
    groups[room] = items;
  }
  return { sender, bot, aliases, commands: groups };
}

export interface BotConfig {
  migrated_wake?: MigratedWake;
  tenant_id: string;
  account_id: string;
  human_id: string;
  room_id: string;
  agent_id: string;
  runtime_agent_id: string;
  shared_room_id: string;
  native_account_id: string;
  native_base_url: string;
  native_token: string;
  native_ca_file: string;
  key_sha256: string;
  initial_cursor: string;
  initial_policy: Policy;
  initial_connected: boolean;
  initial_enabled: boolean;
  initial_seen_message_ids: string[];
  time_zone: string;
}

export function readBotConfig(file: string): BotConfig {
  const value: unknown = JSON.parse(
    readFileSync(file, "utf8").replace(/^\uFEFF/u, ""),
  );
  requireValue(isRecord(value));
  const input = value;
  function field(key: string, def?: string): string {
    const item = input[key] ?? def;
    requireValue(
      typeof item === "string" &&
        item.length <= 8192 &&
        !/[\r\n]/u.test(item) &&
        (!!item.trim() || def === ""),
    );
    return item.trim();
  }
  const url = new URL(field("native_base_url"));
  requireValue(
    url.protocol === "https:" &&
      !url.username &&
      !url.password &&
      url.pathname === "/" &&
      !url.search &&
      !url.hash,
  );
  const time_zone = field("time_zone", "Asia/Shanghai");
  new Intl.DateTimeFormat("en", { timeZone: time_zone });
  const key_sha256 = field("key_sha256");
  requireValue(/^[a-f0-9]{64}$/u.test(key_sha256));
  const initial_connected = input.initial_connected ?? false;
  const initial_enabled = input.initial_enabled ?? false;
  requireValue(
    typeof initial_enabled === "boolean" &&
      typeof initial_connected === "boolean" &&
      (!initial_enabled || initial_connected),
  );
  const seen = input.initial_seen_message_ids ?? [];
  requireValue(
    Array.isArray(seen) &&
      seen.every((id: unknown) => typeof id === "string" && !!id.trim()),
  );
  return {
    tenant_id: field("tenant_id"),
    migrated_wake: migratedWake(input.migrated_wake),
    account_id: field("account_id"),
    human_id: field("human_id"),
    room_id: field("room_id"),
    agent_id: field("agent_id"),
    runtime_agent_id: field("runtime_agent_id"),
    shared_room_id: field("shared_room_id", ""),
    native_account_id: field("native_account_id"),
    native_base_url: url.origin,
    native_token: field("native_token"),
    native_ca_file: resolveConfiguredPath(field("native_ca_file")),
    key_sha256,
    initial_cursor: field("initial_cursor"),
    initial_policy: parsePolicy(
      input.initial_policy ?? {
        dmPolicy: "disabled",
        allowFrom: [],
        groupPolicy: "disabled",
        groupAllowFrom: [],
        groups: {},
      },
    ),
    initial_enabled,
    initial_connected,
    initial_seen_message_ids: seen,
    time_zone,
  };
}
