import type {
  DesktopUpdateFailureCode,
  DesktopUpdateFailurePhase,
  DesktopUpdateState,
} from "@/features/auth/desktop-update";

export type FailedDesktopUpdateState = Extract<
  DesktopUpdateState,
  { readonly kind: "failed" }
>;

export function resolveDesktopUpdateFailurePhase(
  state: FailedDesktopUpdateState,
): DesktopUpdateFailurePhase {
  return state.phase === "check" ? "check" : "install";
}

export function resolveDesktopUpdateFailureCode(
  state: FailedDesktopUpdateState,
): DesktopUpdateFailureCode {
  if (
    state.errorCode === "network" ||
    state.errorCode === "server" ||
    state.errorCode === "unknown"
  ) {
    return state.errorCode;
  }
  // Older Desktop shells that omit structured classification fall back to
  // generic localized copy without ever parsing or displaying raw error prose.
  return "unknown";
}
