import { readFileSync } from "node:fs";

const schema = JSON.parse(
  readFileSync(new URL("./structured.json", import.meta.url), "utf8"),
);

export default function registerStructuredOutputExtension(pi) {
  let warmup;
  pi.on("before_provider_request", (event) => {
    warmup = undefined;
    if (!event?.payload || typeof event.payload !== "object") {
      return undefined;
    }
    const payload = { ...event.payload };
    // A warm-up only needs the model to read the prompt. It starts this
    // process, so its request is the first one. The environment holds the mark
    // because Pi reloads this module for every new session.
    if (process.env.LINGER_PI_WARMUP_READ_ONLY === "1") {
      delete process.env.LINGER_PI_WARMUP_READ_ONLY;
      delete payload.max_completion_tokens;
      payload.max_tokens = 1;
      warmup = "capped";
    }
    return {
      ...payload,
      response_format: {
        type: "json_schema",
        json_schema: {
          name: "structured_output",
          strict: true,
          schema,
        },
      },
    };
  });

  // Pi can mistake a length stop below the model's output limit for context
  // overflow. Only the intentional one-token stop should skip its retry.
  pi.on("message_end", ({ message }) => {
    if (warmup !== "capped" || message?.role !== "assistant") return;
    warmup =
      message.stopReason === "length" && message.usage?.output === 1
        ? "truncated"
        : undefined;
  });
  pi.on("session_before_compact", ({ reason, willRetry }) => {
    if (warmup === "truncated" && reason === "overflow" && willRetry) {
      warmup = undefined;
      return { cancel: true };
    }
    return undefined;
  });
  pi.on("agent_settled", () => {
    warmup = undefined;
    // A warm-up can settle without a request. Its mark must not cap a real turn.
    delete process.env.LINGER_PI_WARMUP_READ_ONLY;
  });
}
