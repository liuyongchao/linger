import { describe, expect, it } from "vitest";

import { memoryOutputSchema } from "../src/agent/agent-features/agent-memory/prompts.js";
import { buildVoiceLiveTurnOutputSchema } from "../src/agent/executor/http/voice-live-llm-http.js";
import { PERSONAL_WIKI_NODE_TYPES } from "../src/llm-wiki/personal-wiki-node-types.js";
import { strictWikiPageSchema } from "../src/llm-wiki/wiki-page-template.js";
import { agentStepSchema, type AgentTask } from "../src/memory-agent.js";
import { dailyReportSchema } from "../src/memory/daily-report.js";
import { userMemoryEditSchema } from "../src/memory/user-memory.js";
import { weeklyReportSchema } from "../src/memory/weekly-report.js";

/**
 * Constrained decoders (XGrammar, llama.cpp, OpenAI strict json_schema) treat
 * JSON Schema `pattern` as a full-string match, reject `oneOf`/`uniqueItems`,
 * and require every object property to be listed in `required` with
 * `additionalProperties: false`. Audit every exported model-facing schema so
 * grammar-hostile constructs stay in local validation only.
 */
function assertGrammarSafeSchema(node: unknown, path: string): void {
  if (Array.isArray(node)) {
    node.forEach((entry, index) =>
      assertGrammarSafeSchema(entry, `${path}[${index}]`),
    );
    return;
  }
  if (!node || typeof node !== "object") return;
  const record = node as Record<string, unknown>;

  expect(record, `${path} must not use oneOf`).not.toHaveProperty("oneOf");
  expect(record, `${path} must not use uniqueItems`).not.toHaveProperty(
    "uniqueItems",
  );

  if (typeof record.pattern === "string") {
    expect(
      record.pattern.startsWith("^") && record.pattern.endsWith("$"),
      `${path}.pattern (${JSON.stringify(record.pattern)}) must be full-string anchored (^...$) for constrained decoders`,
    ).toBe(true);
  }

  if (record.properties && typeof record.properties === "object") {
    const propertyKeys = Object.keys(record.properties);
    expect(
      record.additionalProperties,
      `${path} must set additionalProperties: false`,
    ).toBe(false);
    expect(
      Array.isArray(record.required) ? [...record.required].sort() : [],
      `${path} must require every declared property`,
    ).toEqual([...propertyKeys].sort());
  }

  for (const [key, value] of Object.entries(record)) {
    if (key === "properties" && value && typeof value === "object") {
      for (const [prop, propSchema] of Object.entries(
        value as Record<string, unknown>,
      )) {
        assertGrammarSafeSchema(propSchema, `${path}.properties.${prop}`);
      }
      continue;
    }
    assertGrammarSafeSchema(value, `${path}.${key}`);
  }
}

describe("model-facing structured JSON schemas", () => {
  it("keep every exported model schema grammar-safe for constrained decoders", () => {
    const schemas: Array<readonly [string, unknown]> = [
      ["dailyReportSchema()", dailyReportSchema()],
      ["weeklyReportSchema()", weeklyReportSchema()],
      ["userMemoryEditSchema()", userMemoryEditSchema()],
      ["memoryOutputSchema(extract)", memoryOutputSchema("extract")],
      ["memoryOutputSchema(consolidate)", memoryOutputSchema("consolidate")],
      [
        "buildVoiceLiveTurnOutputSchema()",
        buildVoiceLiveTurnOutputSchema(["search"]),
      ],
    ];

    for (const definition of PERSONAL_WIKI_NODE_TYPES.values()) {
      for (const existing of [false, true]) {
        const label = `strictWikiPageSchema(${definition.id}, existing=${existing})`;
        const payloadSchema = strictWikiPageSchema(definition, { existing });
        schemas.push([label, payloadSchema]);

        const task: AgentTask = {
          name: `wiki.${definition.id}`,
          instructions: "test",
          objects: [
            {
              type: `wiki.${definition.id}`,
              instructions: "test",
              payloadSchema,
            },
          ],
          tools: [],
          maxSteps: 1,
          maxActions: 2,
          maxResultChars: 1_000,
          effort: "low",
          timeoutMs: 1_000,
        };
        const stepSchema = agentStepSchema(task);
        schemas.push([`agentStepSchema(${label})`, stepSchema]);
        expect(
          (stepSchema.properties as Record<string, { type?: string }>).actions
            ?.type,
        ).toBe("array");
      }
    }

    for (const [name, schema] of schemas) {
      assertGrammarSafeSchema(schema, name);
    }
  });
});
