import { Tick02Icon } from "@hugeicons/core-free-icons";
import { useMemo, useState } from "react";

import { Button } from "@/components/ui/button";
import { Icon } from "@/components/ui/icon";
import { FormFeedback } from "@/components/ui/form-feedback";
import { SegmentedTabs } from "@/components/ui/segmented-tabs";
import type { DirectoryItem } from "@/features/settings/wechat-bot-api";
import {
  BotAvatar,
  BotPager,
  useBotAvatars,
} from "@/features/settings/wechat-bot-directory";
import { formatLocale } from "@/i18n/language";
import { useTranslation } from "@/i18n/use-translation";
import { cn } from "@/lib/cn";

import { weChatAuthorizationMessages as m } from "./wechat-authorization.messages";
import { MAX_RECIPIENTS, type Recipient } from "./wechat-recipient";

const PAGE_SIZE = 8;

export function WeChatTargets({
  digest,
  named,
  items,
  recipients,
  selected,
  onSelect,
}: {
  digest: boolean;
  named: boolean;
  items: Recipient[];
  recipients: Recipient[];
  selected: Set<string>;
  onSelect: (next: Set<string>) => void;
}) {
  const { language, t } = useTranslation();
  const [filter, setFilter] = useState<"all" | DirectoryItem["kind"]>("all");
  const [search, setSearch] = useState("");
  const [page, setPage] = useState(0);
  const [expanded, setExpanded] = useState(false);
  const namedOnly = named && !expanded;
  const term = search.trim().toLowerCase();
  const matches = items.filter(
    (item) =>
      (filter === "all" || item.kind === filter) &&
      (!term ||
        item.aliases.some((label) => label.toLowerCase().includes(term))),
  );
  const visible = namedOnly
    ? recipients
    : matches.slice(page * PAGE_SIZE, (page + 1) * PAGE_SIZE);
  const avatars = useBotAvatars(visible.map((item) => item.id));
  const stamp = useMemo(
    () =>
      new Intl.DateTimeFormat(formatLocale(language), {
        month: "short",
        day: "numeric",
        hour: "2-digit",
        minute: "2-digit",
      }),
    [language],
  );
  const kind = (item: DirectoryItem) =>
    t(item.kind === "group" ? m.group : m.contact);
  const toggle = (id: string) => {
    setExpanded(true);
    const next = new Set(selected);
    if (next.has(id)) next.delete(id);
    else if (next.size < MAX_RECIPIENTS) next.add(id);
    onSelect(next);
  };
  const title = t(
    namedOnly ? m.recipients : digest ? m.recentGroups : m.recent,
  );
  const placeholder = t(digest ? m.findGroup : m.find);
  return (
    <section aria-label={title} className="space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="text-sm font-medium">{title}</h3>
        {namedOnly && (
          <Button
            type="button"
            tone="ghost"
            size="compact"
            onClick={() => setExpanded(true)}
          >
            {t(m.changeRecipients)}
          </Button>
        )}
        {!namedOnly && !digest && (
          <SegmentedTabs
            label={t(m.select)}
            value={filter}
            items={[
              { id: "all", label: t(m.all) },
              { id: "group", label: t(m.groups) },
              { id: "contact", label: t(m.contacts) },
            ]}
            onChange={(next) => {
              setFilter(next);
              setPage(0);
            }}
          />
        )}
      </div>
      {!namedOnly && (
        <input
          type="search"
          aria-label={placeholder}
          placeholder={placeholder}
          className="ui-field-control h-9 w-full px-3 text-sm"
          value={search}
          onChange={(event) => {
            setSearch(event.target.value);
            setPage(0);
          }}
        />
      )}
      <div className="max-h-[min(32dvh,16rem)] overflow-y-auto" key={page}>
        {visible.map((item) => {
          const chosen = selected.has(item.id);
          const name = item.aliases[0]!;
          const when = item.activity;
          return (
            <button
              key={item.id}
              type="button"
              role="checkbox"
              aria-checked={chosen}
              onClick={() => toggle(item.id)}
              disabled={!chosen && selected.size >= MAX_RECIPIENTS}
              className={cn(
                "question-choice",
                chosen && "question-choice-selected",
              )}
            >
              <BotAvatar name={name} src={avatars.data[item.id]} />
              <span className="min-w-0 flex-1">
                <span className="block truncate font-medium">{name}</span>
                <span className="block truncate text-xs text-muted-foreground">
                  {[kind(item), ...item.aliases.slice(1)].join(" · ")}
                </span>
              </span>
              {when && !namedOnly ? (
                <time
                  className="text-xs text-muted-foreground"
                  dateTime={item.last_active_at}
                >
                  {stamp.format(when)}
                </time>
              ) : null}
              {chosen ? (
                <Icon
                  className="question-choice-check"
                  icon={Tick02Icon}
                  size={16}
                />
              ) : null}
            </button>
          );
        })}
        {!visible.length ? (
          <p className="py-4 text-center text-sm text-muted-foreground">
            {t(m.noMatches)}
          </p>
        ) : null}
      </div>
      {!namedOnly && matches.length > PAGE_SIZE ? (
        <BotPager
          current={page}
          last={Math.ceil(matches.length / PAGE_SIZE) - 1}
          onPage={setPage}
        />
      ) : null}
      {selected.size >= MAX_RECIPIENTS ? (
        <FormFeedback tone="info">{t(m.limit)}</FormFeedback>
      ) : null}
      {!namedOnly && selected.size ? (
        <div className="flex max-h-20 flex-wrap gap-1.5 overflow-auto">
          {recipients.map((item) => (
            <button
              className="inline-flex max-w-full items-center gap-1 rounded-md bg-muted px-2 py-1 text-xs hover:bg-accent"
              key={item.id}
              type="button"
              data-voice-risk="never"
              onClick={() => toggle(item.id)}
            >
              <span className="truncate">
                {kind(item)} · {item.aliases[0]}
              </span>
              <span aria-hidden="true">×</span>
            </button>
          ))}
        </div>
      ) : null}
    </section>
  );
}
