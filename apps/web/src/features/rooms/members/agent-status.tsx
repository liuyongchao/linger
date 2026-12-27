import type { TeamHubTenantAgentAvailabilitySnapshot } from "@/features/teamhub/teamhub-types";
import { type Translate, translate } from "@/i18n/language";
import { useT } from "@/i18n/use-translation";

import { agentInfoMessages } from "./agent-info.messages";
import {
  availabilityLabel,
  availabilitySummary,
} from "./agent-availability-text";
import { AgentStatusDot } from "./agent-status-dot";

export { AgentStatusDot } from "./agent-status-dot";

type AgentAvailability = TeamHubTenantAgentAvailabilitySnapshot["availability"];

function agentStatusDetail(
  availability: AgentAvailability,
  t: Translate = translate,
) {
  const activeTaskCount = availability.active_task_count ?? 0;
  return activeTaskCount > 0
    ? t(agentInfoMessages.tasksInProgress, { count: activeTaskCount })
    : availability.status !== "online"
      ? availabilitySummary(availability, t)
      : undefined;
}

export function AgentStatus({
  availability,
  showDetails = false,
}: {
  availability: AgentAvailability;
  showDetails?: boolean;
}) {
  const t = useT();
  const label = availabilityLabel(availability, t);
  const detail = agentStatusDetail(availability, t);
  return (
    <span className="inline-flex min-w-0 items-center gap-1.5">
      <AgentStatusDot availability={availability} variant="inline" />
      <span className="min-w-0 truncate">
        <span className="font-medium text-app-body">{label}</span>
        {showDetails && detail ? (
          <span className="text-app-subtle">
            {" · "}
            {detail}
          </span>
        ) : null}
      </span>
    </span>
  );
}
