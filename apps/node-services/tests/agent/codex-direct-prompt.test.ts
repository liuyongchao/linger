import { describe, expect, it } from "vitest";

import { renderCompactMetaInstructions } from "../../src/agent/prompt/compact-meta-instructions.js";
import {
  type MetaInstructionsInput,
  renderMetaInstructions,
} from "../../src/agent/prompt/meta-instructions.js";
import { renderMinimalMetaInstructions } from "../../src/agent/prompt/minimal-meta-instructions.js";

const direct: MetaInstructionsInput = {
  agentName: "Research Partner",
  agentActorId: "actor:agent",
  agentType: "anotherme",
  representedHuman: { actorId: "actor:owner", displayName: "Alex" },
  roomId: "room-1",
  roomKind: "direct",
  connectedApps: false,
  connectedAppKeys: [],
  connectableAppKeys: [],
};

describe.each([
  ["full", renderMetaInstructions],
  ["compact", renderCompactMetaInstructions],
  ["minimal", renderMinimalMetaInstructions],
] as const)("%s Codex direct instructions", (_, render) => {
  it.each(["anotherme", "general"] as const)(
    "keeps delivery and authority while allowing %s to finish work directly",
    (agentType) => {
      const input = { ...direct, agentType };
      const legacy = render(input);
      expect(render({ ...input, codexDirect: false })).toEqual(legacy);
      const result = render({ ...input, codexDirect: true });
      const text = [result.static, result.dynamic].join("\n");
      expect(text).toContain("Work directly in this conversation by default");
      expect(text).toContain("check each requested outcome");
      expect(text).toContain("Use a Task only when");
      expect(text).toContain("teamhub task create");
      expect(text).toContain("teamhub message send");
      expect(text).toContain('"presentation":"card"');
      const windows = render({
        ...input,
        codexDirect: true,
        shellDialect: "windows",
      });
      expect(windows.static).toContain("--message-file");
      expect(text).toContain("stop on any error");
      expect(text).not.toMatch(
        /100 words|keep (?:your own )?turns short|delegate (?:any )?(?:multi-step|non-trivial)/i,
      );
      expect(result.dynamic).toContain(
        agentType === "anotherme" ? "teamhub room handoff" : "Don't create",
      );
      expect(result.dynamic).toContain("widen your authority");
    },
  );

  it.each([
    { ...direct, roomKind: "collaboration" },
    { ...direct, roomChannel: "imessage" },
    { ...direct, roomChannel: "wechat" },
  ] as const)("leaves other conversations unchanged", (input) => {
    expect(render({ ...input, codexDirect: true })).toEqual(render(input));
  });
});
