import type { DirectoryItem } from "@/features/settings/wechat-bot-api";

export const MAX_RECIPIENTS = 32;

export function displayName(value: string) {
  return /@chatroom|wxid_/i.test(value) ? "" : value.trim();
}

function labels(item: DirectoryItem) {
  const names = [item.remark, item.name, item.nickname].map((value) =>
    displayName(value ?? ""),
  );
  return [...new Set(names.filter((name) => name && name !== item.id))];
}

export function chatLabel(item: DirectoryItem) {
  return labels(item)[0] ?? "";
}

export function targetIdentity({ id, name, kind }: DirectoryItem) {
  return { id, name, kind };
}

export type Recipient = DirectoryItem & {
  aliases: string[];
  activity: number;
};

// A namesake anywhere in the directory prevents preselection. Identify
// matches across aliases once, before filtering by recency or page.
export function matchTargets(
  directory: DirectoryItem[],
  names: string[],
  digest: boolean,
) {
  const items: Recipient[] = [];
  const requested = new Map<string, string[]>();
  for (const name of names) requested.set(name.trim(), []);
  const suggested = new Set<string>();
  for (const item of directory) {
    if (digest && item.kind !== "group") continue;
    const aliases = labels(item);
    if (!aliases.length) continue;
    for (const alias of aliases) {
      const matches = requested.get(alias);
      if (!matches) continue;
      matches.push(item.id);
      suggested.add(item.id);
    }
    items.push({
      ...item,
      aliases,
      activity: Date.parse(item.last_active_at ?? "") || 0,
    });
  }
  const selected = new Set<string>();
  const ambiguous: string[] = [];
  const missing: string[] = [];
  for (const [name, ids] of requested) {
    if (ids.length === 1) selected.add(ids[0]!);
    else (ids.length ? ambiguous : missing).push(name);
  }
  items.sort(
    (a, b) =>
      Number(suggested.has(b.id)) - Number(suggested.has(a.id)) ||
      b.activity - a.activity,
  );
  return { items, selected, ambiguous, missing };
}
