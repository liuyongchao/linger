import { useQuery } from "@tanstack/react-query";
import { useId, useMemo, useState } from "react";

import { Button } from "@/components/ui/button";
import { FormFeedback } from "@/components/ui/form-feedback";
import { Select, SelectItem } from "@/components/ui/select";
import {
  requestBot,
  type DirectoryItem,
} from "@/features/settings/wechat-bot-api";
import { useTeamHubRuntime } from "@/features/teamhub/teamhub-runtime";
import type { TeamHubRoutine } from "@/features/teamhub/teamhub-types";
import { commonMessages as common } from "@/i18n/common.messages";
import { useT } from "@/i18n/use-translation";

import { roomRoutinesQueryOptions } from "../room-queries";
import type { ApprovalProps } from "./wechat-authorization";
import { weChatAuthorizationMessages as m } from "./wechat-authorization.messages";
import {
  displayName,
  matchTargets,
  MAX_RECIPIENTS,
  targetIdentity,
} from "./wechat-recipient";
import { WeChatTargets } from "./wechat-targets";

export function WeChatApprovalForm(props: ApprovalProps) {
  const { tenantId, roomId, agentId, pending, enabled, write, writing, error } =
    props;
  const t = useT();
  const { client } = useTeamHubRuntime();
  const directory = useQuery({
    queryKey: [
      "teamhub",
      tenantId,
      roomId,
      "wechat-recent",
      pending.id,
      useId(),
    ],
    queryFn: async ({ signal }) => {
      const result = await requestBot(
        client.api,
        { action: "directory", recent: true },
        signal,
      );
      if (!result.available) throw new Error();
      return result.items ?? [];
    },
    enabled,
    retry: false,
    gcTime: 0,
    staleTime: Infinity,
    refetchOnWindowFocus: false,
  });
  const routines = useQuery({
    ...roomRoutinesQueryOptions(client, tenantId, roomId),
    enabled,
    retry: false,
    refetchOnWindowFocus: false,
  });
  const dismiss = (
    <Button
      size="compact"
      data-voice-risk="confirm"
      disabled={writing}
      onClick={() => write({ action: "dismiss", authorization_id: pending.id })}
    >
      {t(m.dismiss)}
    </Button>
  );
  if (
    !enabled ||
    !directory.data ||
    !routines.data ||
    directory.isError ||
    routines.isError
  ) {
    const failed = directory.isError || routines.isError;
    return (
      <div className="space-y-2 py-1 text-sm">
        {error ? <FormFeedback tone="danger">{error}</FormFeedback> : null}
        {!enabled ? (
          <FormFeedback tone="warning">{t(m.paused)}</FormFeedback>
        ) : failed ? (
          <>
            <FormFeedback tone="danger">{t(m.unavailable)}</FormFeedback>
            <Button
              size="compact"
              onClick={() => {
                if (directory.isError) void directory.refetch();
                if (routines.isError) void routines.refetch();
              }}
            >
              {t(common.retry)}
            </Button>
          </>
        ) : (
          <p role="status">{t(common.loading)}</p>
        )}
        {dismiss}
      </div>
    );
  }
  return (
    <Review
      {...props}
      dismiss={dismiss}
      directory={directory.data}
      daily={routines.data.items.filter(
        (routine) =>
          routine.room_id === roomId &&
          routine.mention_actor_id === agentId &&
          routine.cadence?.kind === "daily" &&
          !routine.listener,
      )}
    />
  );
}

function clock(routine: TeamHubRoutine) {
  return [routine.cadence?.hour, routine.cadence?.minute]
    .map((value) => String(value ?? 0).padStart(2, "0"))
    .join(":");
}

function routineName(routine: TeamHubRoutine) {
  return displayName(routine.name) || clock(routine);
}

function Review({
  pending,
  grants,
  write,
  writing,
  error,
  directory,
  daily,
  dismiss,
}: ApprovalProps & {
  directory: DirectoryItem[];
  daily: TeamHubRoutine[];
  dismiss: React.ReactNode;
}) {
  const t = useT();
  const { proposal } = pending;
  const digest = proposal.mode === "digest";
  const timezone = proposal.timezone || "Asia/Shanghai";
  const [time, setTime] = useState(proposal.time ?? (digest ? "15:00" : ""));
  const [text, setText] = useState(proposal.text ?? "");
  const [editing, setEditing] = useState(false);
  const [flexible, setFlexible] = useState(false);
  const flexibleHint = useId();
  // Pin the revision the owner saw, even during a Room event or refetch.
  const [choice, setChoice] = useState(() => {
    const same = daily.filter((row) => {
      if (
        !row.enabled ||
        (!proposal.routine_id && clock(row) !== time) ||
        row.cadence?.timezone !== timezone
      )
        return false;
      const grant = grants.find(
        (item) => item.routine_id === row.id && item.state === "active",
      );
      if (grant) return grant.proposal.mode === proposal.mode;
      // Legacy daily digests predate grants. Time alone cannot identify one.
      return digest && /\bwechat-digest\b/i.test(row.instruction);
    });
    if (proposal.routine_id)
      return same.find((row) => row.id === proposal.routine_id);
    return digest && same.length === 1 ? same[0] : null;
  });
  const stale =
    choice !== null &&
    !daily.some(
      (row) => row.id === choice?.id && row.revision === choice.revision,
    );
  const matches = useMemo(
    () => matchTargets(directory, proposal.names ?? [], digest),
    [directory, proposal.names, digest],
  );
  const [selected, setSelected] = useState(matches.selected);
  const [acknowledged, setAcknowledged] = useState(false);
  const current =
    choice && !stale
      ? grants.find(
          (grant) =>
            grant.state === "active" &&
            grant.routine_id === choice.id &&
            grant.routine_revision === String(choice.revision) &&
            grant.proposal.mode === proposal.mode,
        )?.targets
      : undefined;
  const canRestore =
    current?.length &&
    current.every((target) =>
      matches.items.some(
        (item) =>
          item.id === target.id &&
          item.kind === target.kind &&
          item.name === target.name,
      ),
    );
  function selectRecipients(next: Set<string>) {
    setSelected(next);
    setAcknowledged(false);
    setFlexible(false);
  }
  const unconfirmed =
    matches.missing.length > 0 ||
    matches.ambiguous.length > 0 ||
    [...matches.selected].some((id) => !selected.has(id));
  const names = (values: string[]) =>
    values
      .map((value) => displayName(value) || t(m.unavailableName))
      .join(", ");
  const recipients = matches.items.filter((item) => selected.has(item.id));
  const ready =
    recipients.length > 0 &&
    recipients.length <= MAX_RECIPIENTS &&
    Boolean(time && (digest || text.trim())) &&
    !stale &&
    (!unconfirmed || acknowledged);
  function confirm() {
    if (!ready) return;
    write({
      action: "authorize",
      authorization_id: pending.id,
      proposal: {
        mode: proposal.mode,
        time,
        timezone,
        ...(flexible ? { flexible: true } : {}),
        ...(digest ? {} : { text }),
      },
      targets: recipients.map(targetIdentity),
      ...(choice
        ? { routine_id: choice.id, routine_revision: String(choice.revision) }
        : {}),
    });
  }
  return (
    <div className="space-y-3 text-sm">
      <fieldset disabled={writing} className="min-w-0 space-y-2">
        <div className="flex flex-wrap items-center justify-between gap-1">
          <span className="font-medium tabular-nums">
            {t(m.schedule, { time, zone: timezone })}
          </span>
          <Button
            type="button"
            size="compact"
            tone="ghost"
            aria-expanded={editing}
            onClick={() => setEditing(!editing)}
          >
            {t(editing ? common.done : common.edit)}
          </Button>
        </div>
        {!digest && !editing && (
          <p className="whitespace-pre-wrap break-words rounded-lg bg-muted px-3 py-2">
            {text}
          </p>
        )}
        <p className="text-xs leading-relaxed text-app-muted">
          {t(digest ? m.digestDescription : m.textDescription)}
        </p>
        {editing && (
          <div className="space-y-2">
            <div className="flex flex-wrap items-center gap-2">
              <span className="w-16 text-muted-foreground">{t(m.time)}</span>
              <input
                className="ui-field-control h-9 w-32 px-3 text-sm tabular-nums"
                type="time"
                required
                aria-label={t(m.time)}
                value={time}
                onChange={(event) => setTime(event.target.value)}
              />
              <span className="text-xs text-muted-foreground">{timezone}</span>
            </div>
            {daily.length || choice !== null ? (
              <div className="space-y-1.5">
                <div className="flex items-center gap-2">
                  <span className="w-16 shrink-0 text-muted-foreground">
                    {t(m.routine)}
                  </span>
                  <Select
                    className="min-w-0 flex-1"
                    aria-label={t(m.routine)}
                    value={stale ? "" : (choice?.id ?? "new")}
                    placeholder={t(m.chooseRoutine)}
                    onValueChange={(id) => {
                      setChoice(
                        id === "new"
                          ? null
                          : daily.find((row) => row.id === id),
                      );
                      setFlexible(false);
                    }}
                  >
                    <SelectItem value="new">{t(m.newRoutine)}</SelectItem>
                    {daily.map((item) => (
                      <SelectItem key={item.id} value={item.id}>
                        {routineName(item)} · {clock(item)} (
                        {item.cadence?.timezone})
                      </SelectItem>
                    ))}
                  </Select>
                </div>
              </div>
            ) : null}
            {!digest ? (
              <label className="block space-y-1.5">
                <span className="text-muted-foreground">{t(m.message)}</span>
                <textarea
                  value={text}
                  onChange={(event) => {
                    setText(event.target.value);
                    setFlexible(false);
                  }}
                  maxLength={2000}
                  className="ui-field-control block min-h-20 w-full resize-y px-3 py-2 text-sm"
                  rows={3}
                  required
                />
              </label>
            ) : null}
          </div>
        )}
        {stale ? (
          <FormFeedback tone="warning">{t(m.changedRoutine)}</FormFeedback>
        ) : choice ? (
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <p className="text-xs leading-relaxed text-app-muted">
              {t(m.replaceRoutine, { name: routineName(choice) })}
            </p>
            {canRestore && current ? (
              <Button
                type="button"
                size="compact"
                tone="ghost"
                onClick={() =>
                  selectRecipients(new Set(current.map((item) => item.id)))
                }
              >
                {t(m.currentRecipients)}
              </Button>
            ) : null}
          </div>
        ) : null}
        <div className="space-y-2 border-t border-border pt-2">
          {matches.ambiguous.length ? (
            <FormFeedback tone="warning">
              {t(m.matches, { names: names(matches.ambiguous) })}
            </FormFeedback>
          ) : null}
          {matches.missing.length ? (
            <FormFeedback tone="warning">
              {t(m.missing, { names: names(matches.missing) })}
            </FormFeedback>
          ) : null}
          <WeChatTargets
            digest={digest}
            named={matches.selected.size > 0 && !unconfirmed}
            items={matches.items}
            recipients={recipients}
            selected={selected}
            onSelect={selectRecipients}
          />
          {unconfirmed ? (
            <label className="flex items-center gap-2 text-sm">
              <input
                type="checkbox"
                className="size-4 accent-primary"
                checked={acknowledged}
                onChange={(event) => setAcknowledged(event.target.checked)}
              />
              {t(m.partial)}
            </label>
          ) : null}
        </div>
        <div className="space-y-1 border-t border-border pt-3">
          <label className="flex items-center gap-2 font-medium">
            <input
              type="checkbox"
              className="size-4 shrink-0 accent-primary"
              aria-describedby={flexibleHint}
              data-voice-risk="confirm"
              disabled={recipients.length === 0 || stale}
              checked={flexible}
              onChange={(event) => setFlexible(event.target.checked)}
            />
            {t(m.flexible)}
          </label>
          <p
            id={flexibleHint}
            className="ps-6 text-xs leading-relaxed text-app-muted"
          >
            {t(m.flexibleHint)}
          </p>
        </div>
        {error ? <FormFeedback tone="danger">{error}</FormFeedback> : null}
      </fieldset>
      <div className="flex flex-wrap items-center justify-end gap-2">
        <span
          aria-live="polite"
          className="mr-auto text-xs text-muted-foreground"
        >
          {t(m.selected, { count: recipients.length })}
        </span>
        {dismiss}
        <Button
          tone="primary"
          size="compact"
          loading={writing}
          disabled={!ready}
          data-voice-risk="confirm"
          onClick={confirm}
        >
          {t(m.approve)}
        </Button>
      </div>
    </div>
  );
}
