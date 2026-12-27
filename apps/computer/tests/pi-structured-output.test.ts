import { copyFileSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

const source = path.resolve(
  import.meta.dirname,
  "../local-daemon/internal/provider/native/pi_structured_output.mjs",
);

type Hook = (event: Record<string, unknown>) => unknown;

let directory = "";

afterEach(() => {
  vi.unstubAllEnvs();
  rmSync(directory, { recursive: true, force: true });
});

beforeEach(() => {
  directory = mkdtempSync(path.join(os.tmpdir(), "pi-structured-"));
  copyFileSync(source, path.join(directory, "pi_structured_output.mjs"));
  writeFileSync(path.join(directory, "structured.json"), '{"type":"object"}');
});

/** Loads the module anew, as Pi does for every session of one process. */
async function loadHooks(session = 1) {
  const file = pathToFileURL(path.join(directory, "pi_structured_output.mjs"));
  const extension = (await import(`${file.href}?session=${session}`)) as {
    default: (pi: { on: (name: string, hook: Hook) => void }) => void;
  };
  const hooks = new Map<string, Hook>();
  extension.default({
    on: (name, hook) => hooks.set(name, hook),
  });
  return (name: string, event: Record<string, unknown> = {}) =>
    hooks.get(name)?.(event);
}

const recovery = { reason: "overflow", willRetry: true };
const lengthStop = {
  role: "assistant",
  stopReason: "length",
  usage: { output: 1 },
};

it("cuts only a warm-up's own request to one output token", async () => {
  vi.stubEnv("LINGER_PI_WARMUP_READ_ONLY", "1");
  const emit = await loadHooks();
  const payload = { messages: [], max_completion_tokens: 8192 };

  const warmup = emit("before_provider_request", { payload });
  expect(warmup).toMatchObject({
    max_tokens: 1,
    response_format: { json_schema: { schema: { type: "object" } } },
  });
  expect(warmup).not.toHaveProperty("max_completion_tokens");

  emit("message_end", { message: lengthStop });
  expect(emit("session_before_compact", recovery)).toEqual({ cancel: true });
  expect(emit("session_before_compact", recovery)).toBeUndefined();
  emit("agent_settled");

  const next = await loadHooks(2);
  const firstTurn = next("before_provider_request", { payload });
  expect(firstTurn).toMatchObject({ max_completion_tokens: 8192 });
  expect(firstTurn).not.toHaveProperty("max_tokens");
  next("message_end", { message: lengthStop });
  expect(next("session_before_compact", recovery)).toBeUndefined();
});

it.each([
  { ...lengthStop, stopReason: "error" },
  { ...lengthStop, usage: { output: 0 } },
])("preserves recovery for unexpected warm-up results %o", async (message) => {
  vi.stubEnv("LINGER_PI_WARMUP_READ_ONLY", "1");
  const emit = await loadHooks();
  emit("before_provider_request", { payload: {} });
  emit("message_end", { message });
  expect(emit("session_before_compact", recovery)).toBeUndefined();
  emit("before_provider_request", { payload: {} });
  emit("message_end", { message: lengthStop });
  expect(emit("session_before_compact", recovery)).toBeUndefined();
});

it("forgets a capped response on settlement even when Pi skips recovery", async () => {
  vi.stubEnv("LINGER_PI_WARMUP_READ_ONLY", "1");
  const emit = await loadHooks();
  emit("before_provider_request", { payload: {} });
  emit("message_end", { message: lengthStop });
  expect(emit("session_before_compact", { reason: "manual" })).toBeUndefined();
  expect(
    emit("session_before_compact", { ...recovery, willRetry: false }),
  ).toBeUndefined();
  emit("agent_settled");
  expect(emit("session_before_compact", recovery)).toBeUndefined();
});

it("does not cap the next session when a warm-up settles without a request", async () => {
  vi.stubEnv("LINGER_PI_WARMUP_READ_ONLY", "1");
  (await loadHooks())("agent_settled");

  const next = await loadHooks(2);
  const payload = { messages: [], max_completion_tokens: 8192 };
  const firstTurn = next("before_provider_request", { payload });
  expect(firstTurn).toMatchObject({ max_completion_tokens: 8192 });
  expect(firstTurn).not.toHaveProperty("max_tokens");
});

it("leaves the output limit alone without a warm-up", async () => {
  vi.stubEnv("LINGER_PI_WARMUP_READ_ONLY", "");
  const emit = await loadHooks();
  expect(
    emit("before_provider_request", {
      payload: { messages: [], max_completion_tokens: 8192 },
    }),
  ).toMatchObject({ max_completion_tokens: 8192 });
  emit("message_end", { message: lengthStop });
  expect(emit("session_before_compact", recovery)).toBeUndefined();
});
