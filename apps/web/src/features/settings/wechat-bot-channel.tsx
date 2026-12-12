import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useEffectEvent, useId, useRef, useState } from "react";

import { FormFeedback } from "@/components/ui/form-feedback";
import { ModalDialog } from "@/components/ui/modal-dialog";
import { useProviderKeyForm } from "@/features/apps/provider-key-form";
import { ChannelBrandIcon } from "@/features/rooms/channel-icon";
import { TeamHubError } from "@/features/teamhub/teamhub-error";
import { useTeamHubRuntime } from "@/features/teamhub/teamhub-runtime";
import { useT } from "@/i18n/use-translation";

import { ChannelCard } from "./channel-card";
import { channelsMessages as m } from "./channels.messages";
import { SettingsCard } from "./settings-ui";
import { requestBot, type BotRequest } from "./wechat-bot-api";
import { WeChatBotSettings } from "./wechat-bot-settings";

export function useWeChatBotChannel() {
  const t = useT();
  const { client } = useTeamHubRuntime();
  const queries = useQueryClient();
  const instance = useId();
  const queryKey = ["teamhub", "wechat-bot", instance];
  const [page, setPage] = useState<"list" | "key" | "rules">("list");
  const [writing, setWriting] = useState(false);
  const [failed, setFailed] = useState(false);
  const active = useRef<AbortController | null>(null);

  const status = useQuery({
    queryKey,
    queryFn: ({ signal }) =>
      requestBot(client.api, { action: "status" }, signal),
    enabled: !writing && page !== "key",
    retry: false,
    gcTime: 0,
    staleTime: 15_000,
    refetchInterval: (query) => (query.state.data?.available ? 30_000 : false),
    refetchOnWindowFocus: "always",
  });
  const denied =
    status.error instanceof TeamHubError &&
    [401, 403, 404].includes(status.error.status);
  const state = denied ? undefined : status.data;
  const connected = state?.connected === true;
  const expanded = Boolean(state?.available && connected && page === "rules");
  const ready =
    !status.isError &&
    typeof state?.enabled === "boolean" &&
    Boolean(state.revision && state.policy);

  const refresh = useEffectEvent(() => {
    if (!active.current && page !== "key" && !status.isFetching)
      void status.refetch();
  });
  useEffect(() => {
    window.addEventListener("focus", refresh);
    return () => {
      window.removeEventListener("focus", refresh);
      active.current?.abort();
      active.current = null;
    };
  }, [client.api]);

  async function write(body: BotRequest) {
    if (active.current) throw new Error(t(m.actionFailed));
    const controller = new AbortController();
    active.current = controller;
    setWriting(true);
    setFailed(false);
    try {
      // Never let an earlier status response roll back a confirmed mutation.
      await queries.cancelQueries({ queryKey });
      const updated = await requestBot(client.api, body, controller.signal);
      if (
        !updated.available ||
        !updated.connected ||
        !updated.revision ||
        !updated.policy ||
        typeof updated.enabled !== "boolean"
      )
        throw new Error(t(m.botControlUnavailable));
      await queries.cancelQueries({ queryKey });
      controller.signal.throwIfAborted();
      queries.setQueryData(queryKey, updated);
    } catch (error) {
      if (!controller.signal.aborted && body.action !== "connect") {
        // The write may have committed before a timeout. Never send a rollback.
        if (body.action === "control") setFailed(true);
        await status.refetch();
      }
      throw error;
    } finally {
      if (active.current === controller) {
        active.current = null;
        setWriting(false);
      }
    }
  }

  const hint = !connected
    ? t(m.botConnectHint)
    : !ready
      ? t(m.botControlUnavailable)
      : t(m.botIntakeHint);
  return {
    expanded,
    card: state?.available ? (
      <SettingsCard>
        <ChannelCard
          title={t(m.travelName)}
          icon={<ChannelBrandIcon channel="wechat" size={32} />}
          collapsible={connected}
          opensPage
          enabled={connected && state.enabled === true}
          expanded={expanded}
          onToggleExpanded={() => {
            if (!writing) {
              setPage("rules");
              void status.refetch();
            }
          }}
          switchLabel={t(m.useWeChatBot)}
          switchHint={hint}
          switchDisabled={
            writing || page === "key" || status.isError || (connected && !ready)
          }
          onToggle={() => {
            if (!connected) setPage("key");
            else if (ready)
              void write({
                action: "control",
                revision: state.revision,
                enabled: !state.enabled,
              }).catch(() => undefined);
          }}
          notice={
            failed || status.isError || (connected && !ready) ? (
              <FormFeedback tone="danger">
                {t(failed ? m.actionFailed : m.botControlUnavailable)}
              </FormFeedback>
            ) : state.healthy === false && connected ? (
              <FormFeedback tone="warning">{t(m.botOffline)}</FormFeedback>
            ) : null
          }
        />
      </SettingsCard>
    ) : null,
    view:
      expanded && state ? (
        <WeChatBotSettings
          state={state}
          ready={ready}
          saving={writing}
          reload={() => {
            void status.refetch();
          }}
          onBack={() => {
            setPage("list");
            void status.refetch();
          }}
          onSave={(revision, policy) =>
            write({ action: "policy", revision, policy })
          }
        />
      ) : null,
    dialog:
      page === "key" && state?.available ? (
        <WeChatBotKeyDialog
          onClose={() => {
            if (!active.current) {
              setPage("list");
              void status.refetch();
            }
          }}
          save={(key) => write({ action: "connect", key })}
          onSaved={() => setPage("rules")}
        />
      ) : null,
  };
}

function WeChatBotKeyDialog({
  onClose,
  onSaved,
  save,
}: {
  onClose: () => void;
  onSaved: () => void;
  save: (key: string) => Promise<void>;
}) {
  const t = useT();
  const keyForm = useProviderKeyForm({
    label: t(m.botKey),
    onCancel: onClose,
    onSaved,
    save,
    describeError: (error) =>
      t(
        error instanceof TeamHubError && error.status === 403
          ? m.botKeyRejected
          : m.botUnavailable,
      ),
  });
  return (
    <ModalDialog
      closeOnBackdrop
      footer={keyForm.actions}
      onClose={onClose}
      size="sm"
      title={
        <span className="flex items-center gap-2.5">
          <ChannelBrandIcon channel="wechat" size={24} />
          {t(m.botConnectTitle)}
        </span>
      }
    >
      <div className="px-5 py-4 text-sm text-app-body">{keyForm.fields}</div>
    </ModalDialog>
  );
}
