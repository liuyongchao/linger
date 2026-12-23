import { ViewIcon, ViewOffIcon } from "@hugeicons/core-free-icons";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, type ReactNode, useId, useState } from "react";

import { Button } from "@/components/ui/button";
import { FormFeedback } from "@/components/ui/form-feedback";
import { Icon } from "@/components/ui/icon";
import { Spinner } from "@/components/ui/spinner";
import { localComputersQueryKey } from "@/features/local-computer/local-computer-queries";
import { RuntimeLogo } from "@/features/local-computer/runtime-logo";
import { settingsCardClassName } from "@/features/settings/settings-ui";
import { TeamHubError } from "@/features/teamhub/teamhub-error";
import { useTeamHubRuntime } from "@/features/teamhub/teamhub-runtime";
import { commonMessages } from "@/i18n/common.messages";
import type { Translate } from "@/i18n/language";
import { useT } from "@/i18n/use-translation";

import {
  type CcdtComputerStatus,
  type CcdtConnectionInput,
  type CcdtConnectionView,
  ccdtQueryKey,
  ccdtQueryOptions,
  deleteCcdtConnection,
  saveCcdtConnection,
  setCcdtComputer,
  testCcdtConnection,
} from "./ccdt-queries";
import { localModelsMessages as m } from "./local-models.messages";

const emptyForm: CcdtConnectionInput = {
  fingerprint: "",
  server_url: "",
  token: "",
};

function failureCopy(error: unknown, t: Translate) {
  if (error instanceof TeamHubError) {
    if (error.code === "CCDT_STORAGE_UNAVAILABLE")
      return t(m.ccdtStorageUnavailable);
    if (
      error.code === "INVALID_CCDT_CONNECTION" ||
      error.code === "INVALID_REQUEST"
    )
      return t(m.ccdtInvalid);
    if (error.message) return error.message;
  }
  return t(m.ccdtRequestFailed);
}

/**
 * Settings › Models › CCDT: the CC Desk Tunnel service the owner's Computers
 * sign in to with the ccdt bundled in Linger, entered once for all of them.
 */
export function CcdtPanel({ tenantId }: { tenantId: string }) {
  const { client } = useTeamHubRuntime();
  const t = useT();
  const queryClient = useQueryClient();
  const view = useQuery(ccdtQueryOptions(client, tenantId));
  const [editing, setEditing] = useState(false);
  const [confirmingDisconnect, setConfirmingDisconnect] = useState(false);

  const settle = (next: CcdtConnectionView) => {
    queryClient.setQueryData(ccdtQueryKey(tenantId), next);
    // The Computers report CCDT's new state and models a moment later.
    const refresh = () =>
      void queryClient.invalidateQueries({
        queryKey: localComputersQueryKey(tenantId),
      });
    refresh();
    window.setTimeout(refresh, 4_000);
  };
  const save = useMutation({
    mutationFn: (body: CcdtConnectionInput) =>
      saveCcdtConnection(client, tenantId, body),
    onSuccess: (next) => {
      settle(next);
      setEditing(false);
    },
  });
  const test = useMutation({
    mutationFn: () => testCcdtConnection(client, tenantId),
    onSuccess: settle,
  });
  const disconnect = useMutation({
    mutationFn: () => deleteCcdtConnection(client, tenantId),
    onSuccess: (next) => {
      settle(next);
      setConfirmingDisconnect(false);
    },
  });
  const switchComputer = useMutation({
    mutationFn: ({
      computerId,
      enabled,
    }: {
      computerId: string;
      enabled: boolean;
    }) => setCcdtComputer(client, tenantId, computerId, enabled),
    onSuccess: (next) => {
      queryClient.setQueryData(
        ccdtQueryKey(tenantId),
        (current: CcdtConnectionView | undefined) =>
          current && {
            ...current,
            computers: current.computers.map((computer) =>
              computer.computer_id === next.computer_id ? next : computer,
            ),
          },
      );
      void queryClient.invalidateQueries({
        queryKey: localComputersQueryKey(tenantId),
      });
    },
  });
  const busy = save.isPending || test.isPending || disconnect.isPending;

  if (view.isPending) {
    return (
      <div className="flex items-center gap-2 text-sm text-muted-foreground">
        <Spinner size={14} />
        {t(m.ccdtLoading)}
      </div>
    );
  }
  if (view.isError || !view.data) {
    return (
      <FormFeedback tone="danger">
        {failureCopy(view.error, t)}{" "}
        <button
          className="font-medium underline underline-offset-2"
          onClick={() => void view.refetch()}
          type="button"
        >
          {t(commonMessages.retry)}
        </button>
      </FormFeedback>
    );
  }
  const data = view.data;
  const showForm = !data.configured || editing;

  return (
    <div className="flex flex-col gap-6" data-ccdt-panel="">
      <p className="text-sm text-muted-foreground">{t(m.ccdtExplanation)}</p>
      {data.storage_available === false ? (
        <FormFeedback tone="warning">
          {t(m.ccdtStorageUnavailable)}
        </FormFeedback>
      ) : null}

      {showForm ? (
        <CcdtForm
          busy={busy}
          error={save.isError ? failureCopy(save.error, t) : undefined}
          initial={
            data.configured
              ? {
                  fingerprint: data.fingerprint ?? "",
                  server_url: data.server_url ?? "",
                  token: "",
                }
              : emptyForm
          }
          onCancel={
            data.configured
              ? () => {
                  setEditing(false);
                  save.reset();
                }
              : undefined
          }
          onSubmit={(input) => save.mutate(input)}
          saving={save.isPending}
        />
      ) : (
        <div>
          <div className={settingsCardClassName}>
            <SummaryRow label={t(m.ccdtServerUrl)}>
              <span className="font-mono text-[13px] [overflow-wrap:anywhere]">
                {data.server_url}
              </span>
            </SummaryRow>
            <SummaryRow label={t(m.ccdtFingerprint)}>
              <span className="font-mono text-[13px] [overflow-wrap:anywhere]">
                {data.fingerprint}
              </span>
            </SummaryRow>
            <SummaryRow label={t(m.ccdtToken)}>
              <span className="text-sm text-muted-foreground">
                {t(m.ccdtTokenSaved)}
              </span>
            </SummaryRow>
          </div>
          <div className="mt-3 flex min-h-7 flex-wrap items-center justify-end gap-2 px-1">
            <Button
              aria-expanded={confirmingDisconnect}
              disabled={busy}
              onClick={() => setConfirmingDisconnect((open) => !open)}
              size="compact"
              tone="ghost"
            >
              {t(m.ccdtDisconnect)}
            </Button>
            <Button
              disabled={busy}
              onClick={() => {
                save.reset();
                setConfirmingDisconnect(false);
                setEditing(true);
              }}
              size="compact"
              tone="subtle"
            >
              {t(m.ccdtEdit)}
            </Button>
            <Button
              disabled={busy}
              loading={test.isPending}
              onClick={() => {
                setConfirmingDisconnect(false);
                test.mutate();
              }}
              size="compact"
              tone="primary"
            >
              {t(m.ccdtTest)}
            </Button>
          </div>
          {confirmingDisconnect ? (
            <div
              className="mt-2 flex flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-lg bg-muted/50 px-3 py-2"
              role="group"
            >
              <span className="min-w-0 flex-1 text-xs text-muted-foreground">
                {t(m.ccdtDisconnectConfirm)}
              </span>
              <span className="flex shrink-0 items-center gap-2">
                <Button
                  disabled={busy}
                  onClick={() => setConfirmingDisconnect(false)}
                  size="compact"
                  tone="ghost"
                >
                  {t(commonMessages.cancel)}
                </Button>
                <Button
                  loading={disconnect.isPending}
                  onClick={() => disconnect.mutate()}
                  size="compact"
                  tone="danger"
                >
                  {t(m.ccdtDisconnectConfirmAction)}
                </Button>
              </span>
            </div>
          ) : null}
          {test.isError || disconnect.isError ? (
            <div className="mt-2 px-1">
              <FormFeedback tone="danger">
                {failureCopy(test.error ?? disconnect.error, t)}
              </FormFeedback>
            </div>
          ) : null}
        </div>
      )}

      {busy ? (
        <p className="text-xs text-muted-foreground" role="status">
          {t(m.ccdtWorking)}
        </p>
      ) : null}

      <section aria-label={t(m.ccdtComputers)}>
        <h3 className="mb-2 px-1 text-sm font-medium text-foreground">
          {t(m.ccdtComputers)}
        </h3>
        {data.computers.length === 0 ? (
          <p className="px-1 text-sm text-muted-foreground">
            {t(m.ccdtNoComputers)}
          </p>
        ) : (
          <div className={settingsCardClassName}>
            {data.computers.map((computer) => (
              <ComputerRow
                computer={computer}
                key={computer.computer_id}
                onSwitch={(enabled) =>
                  switchComputer.mutate({
                    computerId: computer.computer_id,
                    enabled,
                  })
                }
                switchDisabled={busy || !data.configured}
                switchPending={
                  switchComputer.isPending &&
                  switchComputer.variables?.computerId === computer.computer_id
                }
              />
            ))}
          </div>
        )}
      </section>
    </div>
  );
}

function CcdtForm({
  busy,
  error,
  initial,
  onCancel,
  onSubmit,
  saving,
}: {
  busy: boolean;
  error?: string;
  initial: CcdtConnectionInput;
  onCancel?: () => void;
  onSubmit: (input: CcdtConnectionInput) => void;
  saving: boolean;
}) {
  const t = useT();
  const ids = useId();
  const [form, setForm] = useState(initial);
  const [tokenVisible, setTokenVisible] = useState(false);
  const serverUrl = form.server_url.trim();
  const urlInvalid = serverUrl !== "" && !/^wss:\/\/\S+$/u.test(serverUrl);
  const complete =
    !urlInvalid &&
    serverUrl !== "" &&
    form.fingerprint.trim() !== "" &&
    form.token.trim() !== "";

  function submit(event: FormEvent) {
    event.preventDefault();
    if (!complete) return;
    onSubmit({
      fingerprint: form.fingerprint.trim(),
      server_url: serverUrl,
      token: form.token.trim(),
    });
  }

  return (
    <form aria-label={t(m.modeCcdt)} onSubmit={submit}>
      <div className={settingsCardClassName}>
        <FieldRow htmlFor={`${ids}-url`} label={t(m.ccdtServerUrl)}>
          <input
            aria-invalid={urlInvalid || undefined}
            autoComplete="off"
            className="ui-field-control ui-field-quiet w-full text-sm"
            disabled={busy}
            id={`${ids}-url`}
            inputMode="url"
            onChange={(event) =>
              setForm({ ...form, server_url: event.target.value })
            }
            placeholder="wss://example.com:8787"
            spellCheck={false}
            value={form.server_url}
          />
          {urlInvalid ? (
            <p className="mt-1.5 text-xs text-app-danger">
              {t(m.ccdtServerUrlInvalid)}
            </p>
          ) : null}
        </FieldRow>
        <FieldRow htmlFor={`${ids}-fingerprint`} label={t(m.ccdtFingerprint)}>
          <input
            autoComplete="off"
            className="ui-field-control ui-field-quiet w-full font-mono text-[13px]"
            disabled={busy}
            id={`${ids}-fingerprint`}
            onChange={(event) =>
              setForm({ ...form, fingerprint: event.target.value })
            }
            placeholder="AB:CD:EF:…"
            spellCheck={false}
            value={form.fingerprint}
          />
        </FieldRow>
        <FieldRow htmlFor={`${ids}-token`} label={t(m.ccdtToken)}>
          <div className="relative">
            <input
              autoComplete="new-password"
              className="ui-field-control ui-field-quiet w-full pr-9 text-sm"
              disabled={busy}
              id={`${ids}-token`}
              onChange={(event) =>
                setForm({ ...form, token: event.target.value })
              }
              placeholder={onCancel ? t(m.ccdtTokenReenter) : undefined}
              type={tokenVisible ? "text" : "password"}
              value={form.token}
            />
            {form.token ? (
              <button
                aria-label={t(
                  tokenVisible ? m.byokMaskApiKey : m.byokShowApiKey,
                )}
                aria-pressed={tokenVisible}
                className="absolute inset-y-0 right-1 my-auto grid size-7 place-items-center rounded-md text-muted-foreground transition-colors duration-150 hover:text-foreground"
                disabled={busy}
                onClick={() => setTokenVisible((visible) => !visible)}
                type="button"
              >
                <Icon icon={tokenVisible ? ViewOffIcon : ViewIcon} size={14} />
              </button>
            ) : null}
          </div>
        </FieldRow>
      </div>
      <div className="mt-3 flex min-h-7 items-center justify-end gap-2 px-1">
        <div className="min-w-0 flex-1">
          {error ? <FormFeedback tone="danger">{error}</FormFeedback> : null}
        </div>
        {onCancel ? (
          <Button
            disabled={busy}
            onClick={onCancel}
            size="compact"
            tone="ghost"
          >
            {t(commonMessages.cancel)}
          </Button>
        ) : null}
        <Button
          disabled={busy || !complete}
          loading={saving}
          size="compact"
          tone="primary"
          type="submit"
        >
          {t(m.ccdtSaveAndConnect)}
        </Button>
      </div>
    </form>
  );
}

function FieldRow({
  children,
  htmlFor,
  label,
}: {
  children: ReactNode;
  htmlFor: string;
  label: string;
}) {
  return (
    <div className="flex min-h-14 flex-col gap-3 px-4 py-2.5 sm:flex-row sm:items-center sm:justify-between">
      <label
        className="block min-w-0 text-sm font-medium text-foreground"
        htmlFor={htmlFor}
      >
        {label}
      </label>
      <div className="w-full shrink-0 sm:w-[26rem]">{children}</div>
    </div>
  );
}

function SummaryRow({
  children,
  label,
}: {
  children: ReactNode;
  label: string;
}) {
  return (
    <div className="flex min-h-14 flex-col gap-1 px-4 py-2.5 sm:flex-row sm:items-center sm:justify-between sm:gap-3">
      <span className="text-sm font-medium text-foreground">{label}</span>
      <div className="min-w-0 sm:max-w-[26rem] sm:text-right">{children}</div>
    </div>
  );
}

const stateTone: Record<CcdtComputerStatus["state"], string> = {
  cleared: "bg-muted-foreground/40",
  disabled: "bg-muted-foreground/40",
  failed: "bg-app-danger",
  offline: "bg-muted-foreground/40",
  ready: "bg-[var(--app-status-success-text)]",
  unsupported: "bg-[var(--app-status-warning-text)]",
};

function ComputerRow({
  computer,
  onSwitch,
  switchDisabled,
  switchPending,
}: {
  computer: CcdtComputerStatus;
  onSwitch: (enabled: boolean) => void;
  switchDisabled: boolean;
  switchPending: boolean;
}) {
  const t = useT();
  const label = {
    cleared: t(m.ccdtStateCleared),
    disabled: t(m.ccdtStateDisabled),
    failed: t(m.ccdtStateFailed),
    offline: t(m.ccdtStateOffline),
    ready: t(m.ccdtStateReady, { count: computer.model_count }),
    unsupported: t(m.ccdtStateUnsupported),
  }[computer.state];
  return (
    <div
      className="flex min-h-14 items-start gap-3 px-4 py-2.5"
      data-ccdt-computer={computer.computer_id}
    >
      <RuntimeLogo className="mt-0.5" size={18} type="ccdt" />
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          <span className="text-sm font-medium text-foreground">
            {computer.display_name}
          </span>
          {computer.version ? (
            <span className="text-xs text-muted-foreground">
              ccdt {computer.version}
            </span>
          ) : null}
        </div>
        {computer.error ? (
          <p className="mt-1 text-xs text-app-danger [overflow-wrap:anywhere]">
            {computer.error.message}
          </p>
        ) : null}
      </div>
      <span className="flex shrink-0 items-center gap-1.5 text-xs text-muted-foreground">
        <span
          aria-hidden
          className={`size-1.5 rounded-full ${stateTone[computer.state]}`}
        />
        {label}
      </span>
      {switchPending ? <Spinner className="mt-1" size={12} /> : null}
      <input
        aria-busy={switchPending}
        aria-label={t(m.ccdtComputerSwitch, { name: computer.display_name })}
        checked={computer.state !== "disabled"}
        className="agent-connector-switch mt-0.5 [&:not(:checked)]:!bg-muted-foreground/35"
        disabled={switchDisabled || switchPending}
        onChange={(event) => onSwitch(event.target.checked)}
        role="switch"
        type="checkbox"
      />
    </div>
  );
}
