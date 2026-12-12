import {
  Add01Icon,
  ArrowLeft01Icon,
  UserGroupIcon,
} from "@hugeicons/core-free-icons";
import { useQuery } from "@tanstack/react-query";
import { useId, useState } from "react";

import { Button } from "@/components/ui/button";
import { FormFeedback } from "@/components/ui/form-feedback";
import { Icon } from "@/components/ui/icon";
import { ModalDialog } from "@/components/ui/modal-dialog";
import { Select, SelectItem } from "@/components/ui/select";
import { ChannelBrandIcon } from "@/features/rooms/channel-icon";
import { TeamHubError } from "@/features/teamhub/teamhub-error";
import { useTeamHubRuntime } from "@/features/teamhub/teamhub-runtime";
import { commonMessages as common } from "@/i18n/common.messages";
import { useT } from "@/i18n/use-translation";

import { channelsMessages as m } from "./channels.messages";
import {
  SettingRow,
  SettingsCard,
  SettingsPage,
  SettingsSection,
  SettingsStatusBadge,
} from "./settings-ui";
import {
  requestBot,
  type BotState,
  type GroupRule,
  type WakePolicy,
} from "./wechat-bot-api";
import {
  BotAvatar,
  BotMembers,
  BotPager,
  BotPicker,
  useBotAvatars,
} from "./wechat-bot-directory";

type Mode = WakePolicy["dmPolicy"];
type Editor =
  | "private"
  | "senders"
  | "group-picker"
  | { group: string; rule: GroupRule; choosing?: boolean };

function AccessMode({
  label,
  mode,
  onChange,
  inherit = false,
}: {
  label: string;
  mode?: Mode;
  inherit?: boolean;
  onChange: (mode: Mode | undefined) => void;
}) {
  const t = useT();
  return (
    <Select
      aria-label={label}
      value={mode ?? "inherit"}
      align="right"
      variant="pill"
      onValueChange={(value) =>
        onChange(value === "inherit" ? undefined : (value as Mode))
      }
    >
      {inherit ? (
        <SelectItem value="inherit">{t(m.botInherit)}</SelectItem>
      ) : null}
      <SelectItem value="disabled">{t(m.botNobody)}</SelectItem>
      <SelectItem value="allowlist">{t(m.botSelected)}</SelectItem>
      <SelectItem value="open">{t(m.botEveryone)}</SelectItem>
    </Select>
  );
}

function RuleChoice({
  label,
  value,
  yes,
  no,
  inherit,
  onChange,
}: {
  label: string;
  value?: boolean;
  yes: string;
  no: string;
  inherit: boolean;
  onChange: (value: boolean | undefined) => void;
}) {
  const t = useT();
  return (
    <SettingRow label={label}>
      <Select
        aria-label={label}
        value={
          value === undefined && inherit
            ? "inherit"
            : value === false
              ? "no"
              : "yes"
        }
        variant="pill"
        align="right"
        onValueChange={(next) =>
          onChange(next === "inherit" ? undefined : next === "yes")
        }
      >
        {inherit ? (
          <SelectItem value="inherit">{t(m.botInherit)}</SelectItem>
        ) : null}
        <SelectItem value="yes">{yes}</SelectItem>
        <SelectItem value="no">{no}</SelectItem>
      </Select>
    </SettingRow>
  );
}

function GroupEditor({
  group,
  rule,
  names,
  onChange,
  onChoose,
  onApply,
  onRemove,
  onClose,
}: {
  group: string;
  rule: GroupRule;
  names: Map<string, string>;
  onChange: (rule: GroupRule) => void;
  onChoose: () => void;
  onApply: () => void;
  onRemove?: () => void;
  onClose: () => void;
}) {
  const t = useT();
  const specific = group !== "*";
  const title = specific ? (names.get(group) ?? group) : t(m.botOtherGroups);
  return (
    <ModalDialog
      title={title}
      size="md"
      onClose={onClose}
      footer={
        <>
          {onRemove ? (
            <Button
              className="mr-auto"
              tone="danger"
              data-voice-risk="never"
              onClick={onRemove}
            >
              {t(m.botRemoveRule)}
            </Button>
          ) : null}
          <Button onClick={onClose}>{t(common.cancel)}</Button>
          <Button tone="primary" onClick={onApply}>
            {t(common.done)}
          </Button>
        </>
      }
    >
      <div className="px-5 py-4">
        <SettingsCard>
          <RuleChoice
            label={t(m.botWakeGroup)}
            yes={t(m.botAllow)}
            no={t(m.botBlock)}
            inherit={specific}
            value={rule.enabled}
            onChange={(enabled) => onChange({ ...rule, enabled })}
          />
          <RuleChoice
            label={t(m.botMention)}
            yes={t(m.botMentionRequired)}
            no={t(m.botMentionOptional)}
            inherit={specific}
            value={rule.requireMention}
            onChange={(requireMention) => onChange({ ...rule, requireMention })}
          />
          <SettingRow label={t(m.botAllowedMembers)}>
            <AccessMode
              label={t(m.botAllowedMembers)}
              mode={rule.groupPolicy}
              inherit
              onChange={(groupPolicy) => onChange({ ...rule, groupPolicy })}
            />
          </SettingRow>
          <SettingRow
            label={t(m.botMemberList)}
            description={t(
              rule.allowFrom === undefined && specific
                ? m.botUsesWildcard
                : m.botUsesGroupDefaults,
            )}
            footer={
              <BotMembers
                names={names}
                ids={rule.allowFrom ?? []}
                onEdit={onChoose}
                label={t(m.botChooseMembers)}
              />
            }
          >
            {specific && rule.allowFrom !== undefined ? (
              <Button
                tone="ghost"
                size="compact"
                onClick={() => onChange({ ...rule, allowFrom: undefined })}
              >
                {t(m.botInherit)}
              </Button>
            ) : null}
          </SettingRow>
        </SettingsCard>
      </div>
    </ModalDialog>
  );
}

function GroupRows({
  policy,
  names,
  onEdit,
}: {
  policy: WakePolicy;
  names: Map<string, string>;
  onEdit: (id: string) => void;
}) {
  const t = useT();
  const [page, setPage] = useState(0);
  const groups = policy.groups;
  const ids = Object.keys(groups).filter((id) => id !== "*");
  const last = Math.max(0, Math.ceil(ids.length / 10) - 1);
  const current = Math.min(page, last);
  const shown = ids.slice(current * 10, (current + 1) * 10);
  const avatars = useBotAvatars(shown);
  const defaults = groups["*"];
  return (
    <SettingsCard>
      {["*", ...shown].map((id) => {
        const other = id === "*";
        const rule = groups[id];
        const label = other ? t(m.botOtherGroups) : (names.get(id) ?? id);
        const enabled = rule?.enabled ?? defaults?.enabled ?? true;
        const mention =
          rule?.requireMention ?? defaults?.requireMention ?? true;
        const mode =
          rule?.groupPolicy ?? defaults?.groupPolicy ?? policy.groupPolicy;
        const override = rule?.allowFrom ?? defaults?.allowFrom;
        const blocked =
          !enabled ||
          mode === "disabled" ||
          (mode === "allowlist" &&
            !override?.length &&
            !policy.groupAllowFrom.length &&
            !policy.allowFrom.length);
        return (
          <SettingRow
            key={id}
            label={label}
            leading={
              other ? (
                <Icon icon={UserGroupIcon} size={16} />
              ) : (
                <BotAvatar name={label} src={avatars.data?.[id]} />
              )
            }
            description={t(
              blocked
                ? m.botBlocked
                : mention
                  ? m.botMentionRequired
                  : m.botMentionOptional,
            )}
          >
            <Button
              size="compact"
              aria-label={t(m.botEditRule, { name: label })}
              onClick={() => onEdit(id)}
            >
              {t(common.edit)}
            </Button>
          </SettingRow>
        );
      })}
      {last > 0 ? (
        <div className="flex justify-end p-3">
          <BotPager current={current} last={last} onPage={setPage} />
        </div>
      ) : null}
    </SettingsCard>
  );
}

function Rules({
  policy,
  onChange,
}: {
  policy: WakePolicy;
  onChange: (policy: WakePolicy) => void;
}) {
  const { client } = useTeamHubRuntime();
  const t = useT();
  const [editor, setEditor] = useState<Editor>();
  const instance = useId();
  const directory = useQuery({
    queryKey: ["teamhub", "wechat-bot-directory", instance],
    queryFn: async ({ signal }) => {
      const response = await requestBot(
        client.api,
        { action: "directory" },
        signal,
      );
      if (!response.available || !response.items) throw new Error();
      return response.items;
    },
    gcTime: 0,
    retry: false,
  });
  const items = directory.data ?? [];
  const names = new Map(items.map((item) => [item.id, item.name]));
  function pick(next: Editor) {
    setEditor(next);
    void directory.refetch();
  }
  function close() {
    setEditor(undefined);
  }
  function saveGroup(id: string, rule?: GroupRule) {
    const groups = { ...policy.groups };
    if (rule) groups[id] = rule;
    else delete groups[id];
    onChange({ ...policy, groups });
    close();
  }
  function editGroup(group: string) {
    setEditor({
      group,
      rule: policy.groups[group] ?? (group === "*" ? {} : { enabled: true }),
    });
  }
  function finish(ids: string[]) {
    if (editor === "group-picker" && ids[0]) editGroup(ids[0]);
    else if (typeof editor === "object")
      setEditor({
        ...editor,
        choosing: false,
        rule: { ...editor.rule, allowFrom: ids },
      });
    else {
      onChange(
        editor === "private"
          ? { ...policy, allowFrom: ids }
          : { ...policy, groupAllowFrom: ids },
      );
      close();
    }
  }
  return (
    <>
      <SettingsSection title={t(m.travelSettings)}>
        <SettingsCard>
          <SettingRow
            label={t(m.botPrivate)}
            footer={
              <BotMembers
                names={names}
                ids={policy.allowFrom}
                label={t(m.botChoosePrivate)}
                onEdit={() => pick("private")}
              />
            }
          >
            <AccessMode
              label={t(m.botPrivate)}
              mode={policy.dmPolicy}
              onChange={(mode) => {
                if (mode) onChange({ ...policy, dmPolicy: mode });
              }}
            />
          </SettingRow>
          <SettingRow
            label={t(m.botGroupMembers)}
            description={t(m.botGroupHint)}
            footer={
              <BotMembers
                names={names}
                ids={policy.groupAllowFrom}
                label={t(m.botChooseMembers)}
                onEdit={() => pick("senders")}
              />
            }
          >
            <AccessMode
              label={t(m.botGroupMembers)}
              mode={policy.groupPolicy}
              onChange={(mode) => {
                if (mode) onChange({ ...policy, groupPolicy: mode });
              }}
            />
          </SettingRow>
        </SettingsCard>
      </SettingsSection>
      <SettingsSection
        title={t(m.botGroupRules)}
        actions={
          <Button size="compact" onClick={() => pick("group-picker")}>
            <Icon icon={Add01Icon} size={14} />
            {t(m.botAddGroup)}
          </Button>
        }
      >
        <GroupRows policy={policy} names={names} onEdit={editGroup} />
      </SettingsSection>
      {editor && (typeof editor === "string" || editor.choosing) ? (
        <BotPicker
          kind={editor === "group-picker" ? "group" : "contact"}
          items={items}
          selected={
            editor === "private"
              ? policy.allowFrom
              : editor === "senders"
                ? policy.groupAllowFrom
                : editor === "group-picker"
                  ? Object.keys(policy.groups)
                  : (editor.rule.allowFrom ?? [])
          }
          loading={directory.isFetching}
          failed={directory.isError}
          onRefresh={() => {
            void directory.refetch();
          }}
          onDone={finish}
          onClose={() =>
            typeof editor === "object"
              ? setEditor({ ...editor, choosing: false })
              : close()
          }
        />
      ) : editor ? (
        <GroupEditor
          group={editor.group}
          rule={editor.rule}
          names={names}
          onChange={(rule) => setEditor({ ...editor, rule })}
          onChoose={() => pick({ ...editor, choosing: true })}
          onApply={() => saveGroup(editor.group, editor.rule)}
          onRemove={
            editor.group !== "*" && policy.groups[editor.group]
              ? () => saveGroup(editor.group)
              : undefined
          }
          onClose={close}
        />
      ) : null}
    </>
  );
}

interface Draft {
  revision: string;
  policy: WakePolicy;
}

export function WeChatBotSettings({
  state,
  ready,
  saving,
  reload,
  onBack,
  onSave,
}: {
  state: BotState;
  ready: boolean;
  saving: boolean;
  reload: () => void;
  onBack: () => void;
  onSave: (revision: string, policy: WakePolicy) => Promise<void>;
}) {
  const t = useT();
  const [draft, setDraft] = useState<Draft>();
  const [discard, setDiscard] = useState(false);
  const [refresh, setRefresh] = useState(0);
  const [error, setError] = useState<"conflict" | "failed">();
  const policy = draft?.policy ?? state.policy;
  const stale =
    error === "conflict" || (draft && draft.revision !== state.revision);
  async function save() {
    if (!draft || !ready || saving || stale) return;
    try {
      await onSave(draft.revision, draft.policy);
      setDraft(undefined);
      setError(undefined);
    } catch (reason) {
      setError(
        reason instanceof TeamHubError && reason.status === 409
          ? "conflict"
          : "failed",
      );
    }
  }
  return (
    <SettingsPage>
      <div className="mb-3">
        <Button
          tone="ghost"
          size="compact"
          disabled={saving}
          onClick={() => (draft ? setDiscard(true) : onBack())}
        >
          <Icon icon={ArrowLeft01Icon} size={14} />
          {t(m.botBack)}
        </Button>
      </div>
      <div className="flex flex-col gap-6">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex min-w-0 items-center gap-3">
            <ChannelBrandIcon channel="wechat" size={32} />
            <h1 className="text-2xl text-foreground">{t(m.travelName)}</h1>
            {!state.enabled ? (
              <SettingsStatusBadge>
                {t(m.statusDisconnected)}
              </SettingsStatusBadge>
            ) : null}
          </div>
          <div className="flex gap-2">
            <Button
              data-voice-risk="never"
              disabled={saving}
              onClick={() => {
                setDraft(undefined);
                setError(undefined);
                setRefresh((value) => value + 1);
                reload();
              }}
            >
              {t(draft ? m.botReset : m.botReload)}
            </Button>
            <Button
              tone="primary"
              data-voice-risk="confirm"
              loading={saving}
              disabled={!draft || !ready || !!stale}
              onClick={() => void save()}
            >
              {t(common.save)}
            </Button>
          </div>
        </div>
        {stale || error || !ready || !policy ? (
          <FormFeedback tone="danger">
            {t(
              stale
                ? m.botConflict
                : error
                  ? m.actionFailed
                  : m.botControlUnavailable,
            )}
          </FormFeedback>
        ) : null}
        {state.healthy === false ? (
          <FormFeedback tone="warning">{t(m.botOffline)}</FormFeedback>
        ) : null}
        {policy && state.revision ? (
          <fieldset disabled={saving} className="flex min-w-0 flex-col gap-6">
            <Rules
              key={[draft?.revision ?? state.revision, refresh].join("/")}
              policy={policy}
              onChange={(next) =>
                setDraft({
                  revision: draft?.revision ?? state.revision!,
                  policy: next,
                })
              }
            />
          </fieldset>
        ) : null}
      </div>
      {discard ? (
        <ModalDialog
          title={t(m.botDiscard)}
          size="sm"
          onClose={() => setDiscard(false)}
          footer={
            <>
              <Button onClick={() => setDiscard(false)}>
                {t(common.cancel)}
              </Button>
              <Button tone="danger" data-voice-risk="never" onClick={onBack}>
                {t(m.botReset)}
              </Button>
            </>
          }
        >
          <p className="px-5 py-4 text-sm text-app-body">
            {t(m.botDiscardHint)}
          </p>
        </ModalDialog>
      ) : null}
    </SettingsPage>
  );
}
