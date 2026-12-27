import type { TeamHubTenantAgentAvailabilitySnapshot } from "@/features/teamhub/teamhub-types";

type AgentAvailability = TeamHubTenantAgentAvailabilitySnapshot["availability"];

const dotClasses: Record<AgentAvailability["status"], string> = {
  online: "bg-[var(--app-status-success-text)]",
  error: "bg-[var(--app-status-danger-text)]",
  offline: "bg-app-subtle",
  unknown: "bg-[var(--app-status-warning-text)]",
};

/**
 * The status as a dot alone, kept free of Agent info copy so initial Room
 * surfaces do not pull the full Agent info message catalog onto the critical
 * JavaScript graph.
 */
export function AgentStatusDot({
  availability,
  className = "",
  variant = "badge",
}: {
  availability: AgentAvailability;
  className?: string;
  variant?: "badge" | "inline";
}) {
  const baseClass =
    variant === "inline"
      ? "size-2 shrink-0 rounded-full"
      : "block size-2.5 rounded-full ring-2 ring-card";
  return (
    <span
      aria-hidden="true"
      className={`${baseClass} ${dotClasses[availability.status]}${className ? ` ${className}` : ""}`}
    />
  );
}
