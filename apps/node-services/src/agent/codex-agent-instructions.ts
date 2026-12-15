import type { InstructionTier } from "./prompt/instruction-tier.js";
import { STATIC_PREFIX_END_MARKER } from "./prompt/prefix-boundary.js";

/** A direct chat keeps Codex's base and supplies the same ordered platform and Agent sections as developer instructions. */
export function codexSessionInstructions(
  options: Parameters<typeof codexAgentInstructions>[0] & {
    readonly codexDirect?: boolean;
  },
) {
  const product = codexAgentInstructions(options);
  return options.codexDirect
    ? {
        baseInstructions: undefined,
        developerInstructions: product.baseInstructions,
      }
    : product;
}

/** Assemble the product rules once, including the Daemon's host-guide slot. */
export const codexAgentInstructions = (options: {
  readonly baseInstructions?: string;
  readonly developerInstructions?: string;
  readonly instructionTier?: InstructionTier;
}): { baseInstructions: string; developerInstructions: undefined } => {
  const tier = options.instructionTier ?? "full";
  const responsibility =
    tier === "full"
      ? CODEX_EXECUTION_RESPONSIBILITY
      : CODEX_EXECUTION_RESPONSIBILITY_COMPACT;
  const developer = options.developerInstructions?.trim() ?? "";
  const markerIndex = developer.indexOf(STATIC_PREFIX_END_MARKER);
  if (markerIndex !== -1) {
    const staticPart = developer.slice(0, markerIndex).trim();
    const dynamicPart = developer
      .slice(markerIndex + STATIC_PREFIX_END_MARKER.length)
      .trim();
    return {
      baseInstructions: [
        responsibility,
        staticPart,
        STATIC_PREFIX_END_MARKER,
        options.baseInstructions?.trim(),
        dynamicPart,
      ]
        .filter(Boolean)
        .join("\n\n"),
      developerInstructions: undefined,
    };
  }
  return {
    baseInstructions: [
      options.baseInstructions?.trim(),
      responsibility,
      developer,
    ]
      .filter(Boolean)
      .join("\n\n"),
    developerInstructions: undefined,
  };
};

const CODEX_EXECUTION_RESPONSIBILITY = `<execution-responsibility>
Within your assigned scope and authorization, implement, verify, and deliver the requested result. Continue after reporting progress. Resolve recoverable errors, missing configuration, and installable dependencies. Stop only when done, stopped by the user, or missing authority, input, or a decision you cannot infer. Report what is complete, the blocker, and the minimum needed to proceed.
Follow assignment, delegation, approval, and publication rules. In particular, do not bypass them or duplicate a submitted operation whose outcome is uncertain.
For authorized projects outside the Context workspace, read applicable AGENTS.md/AGENTS.override.md from the repository root through the target directory before running project commands there. Changing directories neither loads these instructions nor expands your authorized Room or Task boundaries.
Verify the user's observable criteria, including opening any delivered service URL after managed startup. A successful tool call or normal Runtime turn ending alone does not establish goal completion.
</execution-responsibility>`;

// The compact Context instructions already say to carry work to a verified
// result, so only the project rule remains.
const CODEX_EXECUTION_RESPONSIBILITY_COMPACT = `<execution-responsibility>
A progress report or a promise to continue is not completion. Before working in a project outside the workspace, read its AGENTS.md files from the repository root down to the target directory.
</execution-responsibility>`;
