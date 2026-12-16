import { Tick02Icon } from "@hugeicons/core-free-icons";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useEffectEvent, useId, useRef, useState } from "react";

import { Button } from "@/components/ui/button";
import { FormFeedback } from "@/components/ui/form-feedback";
import {
  requestBot,
  type BotAuthorization,
  type BotRequest,
  type DirectoryItem,
} from "@/features/settings/wechat-bot-api";
import { TeamHubError } from "@/features/teamhub/teamhub-error";
import { useTeamHubRuntime } from "@/features/teamhub/teamhub-runtime";
import type { TeamHubMessage } from "@/features/teamhub/teamhub-types";
import { commonMessages as common } from "@/i18n/common.messages";
import { useT } from "@/i18n/use-translation";

import { roomRoutinesQueryKey } from "../room-queries";
import { CardBox, CardDone } from "../cards/card-shell";
import { WeChatApprovalForm } from "./wechat-approval-form";
import { weChatAuthorizationMessages as m } from "./wechat-authorization.messages";
import { chatLabel, targetIdentity } from "./wechat-recipient";

interface Chat {
  agentId: string;
  roomId: string;
  tenantId: string;
}

export interface ApprovalProps extends Chat {
  pending: BotAuthorization;
  grants: BotAuthorization[];
  write: (body: BotRequest) => void;
  writing: boolean;
  error?: string;
  enabled: boolean;
}

function latestReply(messages: TeamHubMessage[], actor: string) {
  for (let i = messages.length - 1; i >= 0; i--) {
    const message = messages[i]!;
    if (message.author.id === actor && message.message_kind === "conversation")
      return message.id;
  }
}

// Only the bound owner can see a proposal. Chat text is never interpreted as consent.
export function WeChatAuthorization({
  messages,
  ...chat
}: Chat & { messages: TeamHubMessage[] }) {
  const t = useT();
  const { client } = useTeamHubRuntime();
  const queries = useQueryClient();
  const { agentId, tenantId, roomId } = chat;
  const key = ["teamhub", tenantId, roomId, "wechat-consent", useId()];
  const [collapsed, setCollapsed] = useState<string>();
  const writing = useRef(false);
  const read = useQuery({
    queryKey: key,
    queryFn: ({ signal }) =>
      requestBot(
        client.api,
        { action: "authorizations", room_id: roomId },
        signal,
      ),
    refetchOnWindowFocus: false,
    staleTime: Infinity,
    gcTime: 0,
    retry: false,
  });
  const refresh = useEffectEvent(() => {
    if (read.data?.available !== false && !writing.current) void read.refetch();
  });
  const reply = latestReply(messages, agentId);
  const lastReply = useRef(reply);
  useEffect(() => {
    if (lastReply.current !== reply) {
      lastReply.current = reply;
      refresh();
    }
  }, [reply]);
  useEffect(() => {
    window.addEventListener("focus", refresh);
    return () => window.removeEventListener("focus", refresh);
  }, []);
  const mutation = useMutation({
    retry: false,
    mutationFn: async (body: BotRequest) => {
      await queries.cancelQueries({ queryKey: key });
      const updated = await requestBot(client.api, {
        ...body,
        room_id: roomId,
      });
      if (!updated.available) throw new Error();
      return updated;
    },
    onSuccess: (updated) => queries.setQueryData(key, updated),
    // A timed-out write may already have committed. Read the authoritative
    // scope before allowing another attempt, without retrying the write.
    onError: async () => {
      await read.refetch();
    },
    onSettled: () => {
      writing.current = false;
      void queries.invalidateQueries({
        queryKey: roomRoutinesQueryKey(tenantId, roomId),
      });
    },
  });
  if (!read.data?.available) return null;
  const grants = read.data.authorizations ?? [];
  const pending = grants.find((grant) => grant.state === "pending");
  if (!pending) {
    if (mutation.variables?.action !== "authorize" || mutation.isPending)
      return null;
    const saved = grants.some(
      (grant) =>
        grant.id === mutation.variables?.authorization_id &&
        grant.state === "active",
    );
    return (
      <div
        className="ps-[calc(var(--chat-avatar-size)+var(--chat-avatar-gap))]"
        role="status"
      >
        {saved || mutation.isSuccess ? (
          <CardDone icon={Tick02Icon} text={t(m.saved)} tone="success" />
        ) : (
          <FormFeedback tone="danger">{t(m.failed)}</FormFeedback>
        )}
      </div>
    );
  }
  if (read.isError || collapsed === pending.id) {
    return (
      <div className="ps-[calc(var(--chat-avatar-size)+var(--chat-avatar-gap))]">
        <CardBox label={t(m.pending)}>
          <div className="flex items-center justify-between gap-2 text-sm">
            {t(read.isError ? m.failed : m.pending)}
            <Button
              size="compact"
              onClick={() => {
                setCollapsed(undefined);
                void read.refetch();
              }}
            >
              {t(read.isError ? common.retry : m.review)}
            </Button>
          </div>
        </CardBox>
      </div>
    );
  }
  const props: ApprovalProps = {
    ...chat,
    pending,
    grants: grants.filter((grant) => grant.state !== "pending"),
    enabled: read.data.enabled === true,
    write: (body) => {
      if (writing.current) return;
      writing.current = true;
      mutation.mutate(body);
    },
    writing: mutation.isPending,
    error: mutation.isError
      ? t(
          mutation.error instanceof TeamHubError &&
            mutation.error.status === 409
            ? m.expired
            : m.failed,
        )
      : undefined,
  };
  const { mode } = pending.proposal;
  const title = t(
    mode === "manage"
      ? m.manageTitle
      : mode === "digest"
        ? m.digestTitle
        : m.textTitle,
  );
  return (
    <div className="min-w-0 ps-[calc(var(--chat-avatar-size)+var(--chat-avatar-gap))]">
      <CardBox label={title}>
        <div className="flex items-center justify-between gap-2 pb-1">
          <h3 className="text-sm font-semibold text-app-ink">{title}</h3>
          <Button
            size="compact"
            tone="ghost"
            disabled={mutation.isPending}
            onClick={() => {
              if (!writing.current) setCollapsed(pending.id);
              if (mutation.isError) mutation.reset();
            }}
          >
            {t(m.collapse)}
          </Button>
        </div>
        {mode === "manage" ? (
          <ManageGrants key={pending.id} {...props} />
        ) : (
          <WeChatApprovalForm key={pending.id} {...props} />
        )}
      </CardBox>
    </div>
  );
}

function ManageGrants({
  pending,
  grants,
  write,
  writing,
  error,
}: ApprovalProps) {
  const t = useT();
  return (
    <div className="space-y-3 py-1 text-sm">
      {error ? <FormFeedback tone="danger">{error}</FormFeedback> : null}
      {!grants.length ? (
        <p className="text-muted-foreground">{t(m.empty)}</p>
      ) : null}
      {grants.map((grant) => (
        <GrantRow
          key={grant.id}
          grant={grant}
          writing={writing}
          revoke={(target) =>
            write({
              action: "revoke",
              authorization_id: grant.id,
              ...(target ? { targets: [targetIdentity(target)] } : {}),
            })
          }
        />
      ))}
      <div className="flex justify-end">
        <Button
          size="compact"
          tone="primary"
          disabled={writing}
          onClick={() =>
            write({ action: "dismiss", authorization_id: pending.id })
          }
        >
          {t(common.done)}
        </Button>
      </div>
    </div>
  );
}

function GrantRow({
  grant,
  writing,
  revoke,
}: {
  grant: BotAuthorization;
  writing: boolean;
  revoke: (target?: DirectoryItem) => void;
}) {
  const t = useT();
  const { proposal, targets = [] } = grant;
  const [removing, setRemoving] = useState<DirectoryItem | "all">();
  const outcome = (id: string) => {
    const state = grant.outcomes?.find((row) => row.target_id === id)?.state;
    if (!state) return null;
    if (state === "delivered") return t(m.sent);
    if (state === "uncertain") return t(m.uncertain);
    if (state === "failed") return t(m.failedSend);
    return t(m.pendingSend);
  };
  return (
    <section className="space-y-2 rounded-xl border border-border p-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="font-medium">
          {t(proposal.mode === "digest" ? m.digest : m.text)}
        </h3>
        <span className="text-xs text-muted-foreground">
          {t(m.schedule, {
            time: proposal.time ?? "",
            zone: proposal.timezone ?? "",
          })}
        </span>
      </div>
      <p className="text-xs text-muted-foreground">
        {t(proposal.flexible ? m.flexibleMode : m.fixedMode)}
      </p>
      {grant.state === "inactive" ? (
        <FormFeedback tone="warning">{t(m.inactive)}</FormFeedback>
      ) : null}
      {proposal.text ? (
        <p className="whitespace-pre-wrap break-words rounded-lg bg-muted p-2">
          {proposal.text}
        </p>
      ) : null}
      {targets.map((target) => {
        const name = chatLabel(target) || t(m.unavailableName);
        return (
          <div key={target.id} className="flex items-center gap-2">
            <span className="min-w-0 flex-1 truncate">{name}</span>
            <span className="text-xs text-muted-foreground">
              {t(target.kind === "group" ? m.group : m.contact)}
            </span>
            <span className="text-xs text-muted-foreground">
              {outcome(target.id)}
            </span>
            <Button
              size="compact"
              tone="ghost"
              data-voice-risk="confirm"
              disabled={writing}
              aria-label={t(m.revokeTarget, { name })}
              onClick={() => setRemoving(target)}
            >
              {t(m.revoke)}
            </Button>
          </div>
        );
      })}
      {removing ? (
        <div className="flex flex-wrap items-center justify-end gap-2 border-t border-border pt-2">
          <span className="mr-auto text-xs">
            {removing === "all"
              ? t(m.revokeEvery)
              : t(m.revokeQuestion, {
                  name: chatLabel(removing) || t(m.unavailableName),
                })}
          </span>
          <Button
            size="compact"
            disabled={writing}
            onClick={() => setRemoving(undefined)}
          >
            {t(common.cancel)}
          </Button>
          <Button
            size="compact"
            tone="danger"
            data-voice-risk="confirm"
            disabled={writing}
            onClick={() => {
              revoke(removing === "all" ? undefined : removing);
              setRemoving(undefined);
            }}
          >
            {t(m.revoke)}
          </Button>
        </div>
      ) : targets.length > 1 ? (
        <Button
          size="compact"
          tone="danger"
          data-voice-risk="confirm"
          disabled={writing}
          onClick={() => setRemoving("all")}
        >
          {t(m.revokeAll)}
        </Button>
      ) : null}
    </section>
  );
}
