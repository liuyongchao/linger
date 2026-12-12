import {
  ArrowLeft01Icon,
  ArrowRight01Icon,
  CheckmarkCircle02Icon,
  RefreshIcon,
} from "@hugeicons/core-free-icons";
import { useQuery } from "@tanstack/react-query";
import { useId, useState } from "react";

import { Button } from "@/components/ui/button";
import { Icon } from "@/components/ui/icon";
import { ModalDialog } from "@/components/ui/modal-dialog";
import { useTeamHubRuntime } from "@/features/teamhub/teamhub-runtime";
import { commonMessages as common } from "@/i18n/common.messages";
import { useT } from "@/i18n/use-translation";
import { cn } from "@/lib/cn";

import { channelsMessages as m } from "./channels.messages";
import { requestBot, type DirectoryItem } from "./wechat-bot-api";

const PAGE_SIZE = 10;

export function BotPager({
  current,
  last,
  onPage,
}: {
  current: number;
  last: number;
  onPage: (page: number) => void;
}) {
  const t = useT();
  return (
    <div className="flex items-center gap-2 text-xs text-muted-foreground">
      <Button
        aria-label={t(m.botPrevious)}
        disabled={!current}
        size="compactIcon"
        tone="ghost"
        onClick={() => onPage(current - 1)}
      >
        <Icon icon={ArrowLeft01Icon} size={16} />
      </Button>
      {t(m.botPage, { current: current + 1, pages: last + 1 })}
      <Button
        aria-label={t(m.botNext)}
        disabled={current === last}
        size="compactIcon"
        tone="ghost"
        onClick={() => onPage(current + 1)}
      >
        <Icon icon={ArrowRight01Icon} size={16} />
      </Button>
    </div>
  );
}

export function useBotAvatars(ids: string[]) {
  const { client } = useTeamHubRuntime();
  const instance = useId();
  const key = ["teamhub", "wechat-bot-avatars", instance, ids];
  async function read(
    refresh: boolean,
    signal: AbortSignal,
  ): Promise<Record<string, string>> {
    const value = await requestBot(
      client.api,
      { action: "avatars", ids, refresh },
      signal,
    );
    if (!value.available) throw new Error();
    return value.avatars ?? {};
  }
  // Native refreshes can exhaust their deadline or return only some IDs.
  // Keep visible portraits available while the account operation runs.
  const cached = useQuery({
    queryKey: [...key, "cached"],
    enabled: ids.length > 0,
    gcTime: 0,
    retry: false,
    queryFn: ({ signal }) => read(false, signal),
  });
  const fresh = useQuery({
    queryKey: [...key, "fresh"],
    enabled: ids.length > 0 && cached.isFetched,
    gcTime: 0,
    retry: false,
    queryFn: ({ signal }) => read(true, signal),
  });
  return {
    data: { ...cached.data, ...fresh.data },
    isFetching: cached.isFetching || fresh.isFetching,
    isError: cached.isError && fresh.isError,
    refetch: () => Promise.all([cached.refetch(), fresh.refetch()]),
  };
}

export function BotAvatar({ name, src }: { name: string; src?: string }) {
  const [failed, setFailed] = useState<string>();
  return (
    <span
      aria-hidden
      className="flex size-8 shrink-0 items-center justify-center overflow-hidden rounded-lg bg-muted text-sm font-medium text-muted-foreground"
    >
      {src &&
      src !== failed &&
      /^data:image\/(?:png|jpeg|webp);base64,[a-zA-Z0-9+/]+=*$/.test(src) ? (
        <img
          alt=""
          className="size-full object-cover"
          onError={() => setFailed(src)}
          src={src}
        />
      ) : (
        Array.from(name)[0]
      )}
    </span>
  );
}

export function BotMembers({
  ids,
  names,
  onEdit,
  label,
}: {
  ids: string[];
  names: Map<string, string>;
  onEdit: () => void;
  label: string;
}) {
  const t = useT();
  const shown = ids.slice(0, 4);
  const avatars = useBotAvatars(shown.filter((id) => id !== "*"));
  return (
    <div className="flex flex-wrap items-center gap-2 pt-2">
      {shown.map((id) => {
        const name = id === "*" ? t(m.botEveryone) : (names.get(id) ?? id);
        return (
          <span
            key={id}
            className="inline-flex min-w-0 max-w-44 items-center gap-2 rounded-xl bg-muted/50 p-1 pr-3 text-xs"
          >
            <BotAvatar name={name} src={avatars.data?.[id]} />
            <span className="truncate">{name}</span>
          </span>
        );
      })}
      {ids.length > shown.length ? (
        <span className="text-xs text-muted-foreground">
          {t(m.botMore, { count: ids.length - shown.length })}
        </span>
      ) : null}
      <Button aria-label={label} onClick={onEdit} size="compact">
        {t(m.botChooseContacts)}
      </Button>
    </div>
  );
}

export function BotPicker({
  kind,
  items,
  selected,
  loading,
  failed,
  onRefresh,
  onDone,
  onClose,
}: {
  kind: DirectoryItem["kind"];
  items: DirectoryItem[];
  selected: string[];
  loading: boolean;
  failed: boolean;
  onRefresh: () => void;
  onDone: (ids: string[]) => void;
  onClose: () => void;
}) {
  const t = useT();
  const group = kind === "group";
  const [ids, setIds] = useState(selected);
  const [search, setSearch] = useState("");
  const [page, setPage] = useState(0);
  const term = search.trim().toLowerCase();
  const checked = new Set(ids);
  const directory = new Map<string, string>();
  for (const item of items) {
    if (item.kind === kind) directory.set(item.id, item.name);
  }
  const options = group
    ? [...directory.keys()].filter((id) => !checked.has(id))
    : [...new Set([...selected, ...directory.keys(), ...ids])];
  const nameOf = (id: string) =>
    id === "*" ? t(m.botEveryone) : (directory.get(id) ?? id);
  const matches = options.filter(
    (id) =>
      !term ||
      nameOf(id).toLowerCase().includes(term) ||
      id.toLowerCase().includes(term),
  );
  const last = Math.max(0, Math.ceil(matches.length / PAGE_SIZE) - 1);
  const current = Math.min(page, last);
  const visible = matches.slice(current * PAGE_SIZE, (current + 1) * PAGE_SIZE);
  const avatars = useBotAvatars(visible.filter((id) => id !== "*"));
  const manual = search.trim();
  const valid =
    manual.length <= 256 &&
    (group ? /^[\w.-]+@chatroom$/.test(manual) : /^[\w.-]+$/.test(manual));
  function choose(id: string) {
    if (group) onDone([id]);
    else
      setIds((previous) =>
        previous.includes(id)
          ? previous.filter((x) => x !== id)
          : [...previous, id],
      );
  }

  return (
    <ModalDialog
      size="sm"
      title={t(group ? m.botAddGroup : m.botChooseContacts)}
      onClose={onClose}
      footer={
        <>
          {last > 0 ? (
            <div className="mr-auto">
              <BotPager current={current} last={last} onPage={setPage} />
            </div>
          ) : null}
          <Button onClick={onClose}>{t(common.cancel)}</Button>
          {!group ? (
            <Button tone="primary" onClick={() => onDone(ids)}>
              {t(common.done)}
            </Button>
          ) : null}
        </>
      }
    >
      <div className="flex flex-col gap-3 px-5 py-4">
        <div className="flex items-center gap-2">
          <input
            type="search"
            aria-label={t(common.search)}
            data-autofocus=""
            className="ui-field-control min-w-0 flex-1 px-3 text-sm"
            placeholder={t(group ? m.botFindGroup : m.botFindContact)}
            value={search}
            onChange={(e) => {
              setSearch(e.target.value);
              setPage(0);
            }}
          />
          <Button
            aria-label={t(m.botRefresh)}
            title={t(m.botRefresh)}
            size="icon"
            disabled={loading || avatars.isFetching}
            onClick={() => {
              onRefresh();
              if (visible.some((id) => id !== "*")) void avatars.refetch();
            }}
          >
            <Icon icon={RefreshIcon} size={16} />
          </Button>
        </div>
        {failed || avatars.isError ? (
          <p role="alert" className="text-xs text-destructive">
            {t(m.botDirectoryError)}
          </p>
        ) : null}
        <div className="max-h-[min(50dvh,30rem)] overflow-y-auto">
          {visible.map((id) => {
            const name = nameOf(id);
            const chosen = checked.has(id);
            return (
              <button
                key={id}
                type="button"
                className={cn(
                  "flex w-full items-center gap-3 rounded-xl px-2 py-2 text-left hover:bg-accent focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring",
                  chosen && "bg-muted/50",
                )}
                aria-pressed={group ? undefined : chosen}
                onClick={() => choose(id)}
              >
                <BotAvatar name={name} src={avatars.data?.[id]} />
                <span className="min-w-0 flex-1">
                  <span className="block truncate text-sm font-medium text-foreground">
                    {name}
                  </span>
                  {id !== name ? (
                    <span className="block truncate text-xs text-muted-foreground">
                      {id}
                    </span>
                  ) : null}
                </span>
                {!group && chosen ? (
                  <Icon icon={CheckmarkCircle02Icon} size={16} />
                ) : null}
              </button>
            );
          })}
          {!visible.length ? (
            <p className="py-4 text-center text-sm text-muted-foreground">
              {t(loading ? common.loading : m.botNoMatches)}
            </p>
          ) : null}
        </div>
        {valid &&
        !matches.length &&
        !options.includes(manual) &&
        !selected.includes(manual) ? (
          <Button
            onClick={() => {
              choose(manual);
              setSearch("");
              setPage(0);
            }}
          >
            {t(m.botAddId, { id: manual })}
          </Button>
        ) : null}
      </div>
    </ModalDialog>
  );
}
